package handoff

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"reflect"
	"runtime/debug"
	"slices"
	"sync"
	"time"

	"github.com/augstar/macprovider-gateway/internal/storage"
	"github.com/augstar/macprovider-gateway/internal/storage/sqlite"
)

const (
	// callTimeout bounds one call on this gateway's database.
	callTimeout = 20 * time.Second
	// rememberFor is how long the result of a write is kept for a repeat. The
	// peer repeats a call for at most SettleWait.
	rememberFor = SettleWait + 5*time.Minute
	// rememberMax bounds the kept results. Beyond it calls wait.
	rememberMax = 200_000
	// callsMax bounds the calls that run or wait for the database.
	callsMax = 512
)

// Target is the store that the calls run on.
type Target interface {
	Answers
	ReleasePairOwner(ctx context.Context, owner string, now time.Time) (quota, concurrency int64, err error)
}

// ServerOptions configures a Server.
type ServerOptions struct {
	// Enter admits one call while this gateway serves as the primary.
	Enter func() (leave func(), ok bool)
	// Seller takes the calls of SellerWrites.
	Seller SellerWrites
	// Owner is this gateway's own name on reservations.
	Owner string
	// Database is the identity of this gateway's database.
	Database string
}

// Server runs the store calls of the former primary.
type Server struct {
	target  Target
	opts    ServerOptions
	methods map[string]reflect.Value
	slots   chan struct{}
	now     func() time.Time

	mu    sync.Mutex
	calls map[string]*storedCall
	order []*storedCall // by start
}

type storedCall struct {
	id      string
	started time.Time
	done    chan struct{}
	result  []byte
}

// NewServer returns the handler for replica.AnswersPath. It must be mounted only on the peer
// listener: whoever reaches it can write to the database.
func NewServer(target Target, opts ServerOptions) *Server {
	s := &Server{
		target: target, opts: opts, methods: make(map[string]reflect.Value),
		slots: make(chan struct{}, callsMax), now: time.Now, calls: make(map[string]*storedCall),
	}
	add := func(t reflect.Type, v reflect.Value) {
		for i := range t.NumMethod() {
			s.methods[t.Method(i).Name] = v.MethodByName(t.Method(i).Name)
		}
	}
	add(answersType, reflect.ValueOf(target))
	if opts.Seller != nil {
		add(sellerType, reflect.ValueOf(opts.Seller))
	}
	return s
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var call wireCall
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxCallBytes)).Decode(&call); err != nil {
		var syntax *json.SyntaxError
		var shape *json.UnmarshalTypeError
		var size *http.MaxBytesError
		if errors.As(err, &syntax) || errors.As(err, &shape) || errors.As(err, &size) {
			http.Error(w, "unreadable call", http.StatusBadRequest)
			return
		}
		http.Error(w, "incomplete call", http.StatusRequestTimeout)
		return
	}
	if call.Contract != Contract {
		// Not for good: the peer may take calls again after its next restart.
		http.Error(w, "another version of the calls", http.StatusServiceUnavailable)
		return
	}
	run, err := s.prepare(call)
	if err != nil {
		slog.Error("handoff: a call of the peer was refused", "method", call.Method, "error", err)
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	c, first := s.remember(call.ID)
	if c == nil {
		http.Error(w, "too many calls", http.StatusServiceUnavailable)
		return
	}
	if first {
		leave, ok := s.enter()
		if !ok {
			s.forget(c)
			http.Error(w, "not serving", http.StatusServiceUnavailable)
			return
		}
		// Without the request: the caller cannot take a call back that it sent.
		go func() {
			defer leave()
			defer close(c.done)
			c.result = s.run(call, run)
		}()
	}
	select {
	case <-c.done:
	case <-r.Context().Done():
		return
	}
	if c.result == nil {
		http.Error(w, "not serving", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(c.result)
}

func (s *Server) enter() (func(), bool) {
	select {
	case s.slots <- struct{}{}:
	default:
		return nil, false
	}
	leave := func() {}
	if s.opts.Enter != nil {
		var ok bool
		if leave, ok = s.opts.Enter(); !ok {
			<-s.slots
			return nil, false
		}
	}
	return func() { leave(); <-s.slots }, true
}

// remember returns the call with this id, and whether it is new.
func (s *Server) remember(id string) (*storedCall, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	for len(s.order) > 0 && now.Sub(s.order[0].started) > rememberFor {
		delete(s.calls, s.order[0].id)
		s.order[0] = nil
		s.order = s.order[1:]
	}
	if c := s.calls[id]; c != nil {
		return c, false
	}
	if len(s.order) >= rememberMax {
		return nil, false
	}
	c := &storedCall{id: id, started: now, done: make(chan struct{})}
	s.calls[id] = c
	s.order = append(s.order, c)
	return c, true
}

// forget drops a call that did not run. A repeat that already waits for it is
// told to come again.
func (s *Server) forget(c *storedCall) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.calls[c.id] == c {
		delete(s.calls, c.id)
		if i := slices.Index(s.order, c); i >= 0 {
			s.order = slices.Delete(s.order, i, i+1)
		}
	}
	close(c.done)
}

// prepare checks a call and returns what runs it.
func (s *Server) prepare(call wireCall) (func(ctx context.Context) wireResult, error) {
	if len(call.ID) != 32 {
		return nil, errors.New("invalid call id")
	}
	if !sqlite.ValidPairOwner(call.Owner) || call.Owner == s.opts.Owner {
		return nil, errors.New("invalid owner")
	}
	if call.Database != s.opts.Database {
		return nil, errors.New("another database")
	}
	if call.Method == methodFinished {
		return func(ctx context.Context) wireResult {
			quota, concurrency, err := s.target.ReleasePairOwner(ctx, call.Owner, s.now().UTC())
			slog.Info("handoff: the former primary has finished its answers", "quota_released", quota, "concurrency_released", concurrency, "error", err)
			return wireResult{Error: toWireError(err)}
		}, nil
	}
	method, ok := s.methods[call.Method]
	if !ok {
		return nil, fmt.Errorf("unknown method %q", call.Method)
	}
	t := method.Type()
	if len(call.Args) != t.NumIn()-1 {
		return nil, errors.New("wrong number of arguments")
	}
	in := make([]reflect.Value, t.NumIn())
	for i, raw := range call.Args {
		arg := reflect.New(t.In(i + 1))
		if err := json.Unmarshal(raw, arg.Interface()); err != nil {
			return nil, fmt.Errorf("argument %d: %w", i, err)
		}
		in[i+1] = arg.Elem()
	}
	return func(ctx context.Context) wireResult {
		in[0] = reflect.ValueOf(&ctx).Elem()
		out := method.Call(in)
		last := len(out) - 1
		err, _ := out[last].Interface().(error)
		res := wireResult{Error: toWireError(err)}
		for _, v := range out[:last] {
			raw, err := json.Marshal(v.Interface())
			if err != nil {
				// The call is done, so it must not be repeated.
				return wireResult{Error: toWireError(fmt.Errorf("the result cannot be sent: %w", err))}
			}
			res.Results = append(res.Results, raw)
		}
		return res
	}, nil
}

func (s *Server) run(call wireCall, run func(context.Context) wireResult) (raw []byte) {
	defer func() {
		if p := recover(); p != nil {
			slog.Error("handoff: a call of the peer panicked", "method", call.Method, "panic", p, "stack", string(debug.Stack()))
			raw, _ = json.Marshal(wireResult{Error: &wireError{Message: "internal error"}})
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), callTimeout)
	defer cancel()
	raw, err := json.Marshal(run(storage.WithReservationOwner(ctx, call.Owner)))
	if err != nil {
		raw, _ = json.Marshal(wireResult{Error: &wireError{Message: err.Error()}})
	}
	return raw
}
