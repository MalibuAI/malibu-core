package handoff

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/replica"
	"github.com/augstar/macprovider-gateway/internal/storage"
	"github.com/augstar/macprovider-gateway/internal/storage/sqlite"
)

const (
	oldOwner = "pair-00000000000000aa"
	newOwner = "pair-00000000000000bb"
	database = "db-identity"
)

func openStore(t *testing.T) *sqlite.Store {
	t.Helper()
	s, err := sqlite.Open(context.Background(), filepath.Join(t.TempDir(), "gateway.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

// fill sets every field to a value of its own, so that a lost or swapped one
// shows. It fails on anything JSON would drop.
func fill(t *testing.T, v reflect.Value, n *int, path string) {
	t.Helper()
	*n++
	if v.Type() == timeType {
		v.Set(reflect.ValueOf(time.Unix(1_700_000_000+int64(*n), 123456789).UTC()))
		return
	}
	switch v.Kind() {
	case reflect.String:
		v.SetString(fmt.Sprintf("s%d <&>\x00é", *n))
	case reflect.Bool:
		v.SetBool(true)
	case reflect.Int, reflect.Int32, reflect.Int64:
		v.SetInt(int64(*n))
		if v.Kind() == reflect.Int64 {
			v.SetInt(1<<62 + int64(*n)) // more than a float64 can hold
		}
	case reflect.Uint, reflect.Uint8, reflect.Uint32, reflect.Uint64:
		v.SetUint(uint64(*n % 200))
	case reflect.Float64:
		v.SetFloat(float64(*n) + 0.1)
	case reflect.Pointer:
		v.Set(reflect.New(v.Type().Elem()))
		fill(t, v.Elem(), n, path)
	case reflect.Slice:
		v.Set(reflect.MakeSlice(v.Type(), 2, 2))
		for i := range 2 {
			fill(t, v.Index(i), n, path+"[]")
		}
	case reflect.Map:
		v.Set(reflect.MakeMap(v.Type()))
		key, elem := reflect.New(v.Type().Key()).Elem(), reflect.New(v.Type().Elem()).Elem()
		fill(t, key, n, path+"[key]")
		fill(t, elem, n, path+"[elem]")
		v.SetMapIndex(key, elem)
	case reflect.Struct:
		for i := range v.NumField() {
			f := v.Type().Field(i)
			if !f.IsExported() || f.Tag.Get("json") == "-" {
				t.Errorf("%s.%s would be lost on the way to the peer", path, f.Name)
				continue
			}
			fill(t, v.Field(i), n, path+"."+f.Name)
		}
	default:
		t.Errorf("%s: %s cannot be sent to the peer", path, v.Type())
	}
}

func contractTypes() map[reflect.Type]bool {
	out := map[reflect.Type]bool{}
	for _, iface := range []reflect.Type{answersType, sellerType} {
		for i := range iface.NumMethod() {
			m := iface.Method(i).Type
			for j := 1; j < m.NumIn(); j++ {
				out[m.In(j)] = true
			}
			for j := range m.NumOut() - 1 {
				out[m.Out(j)] = true
			}
		}
	}
	return out
}

func TestEverythingInTheContractSurvivesTheWire(t *testing.T) {
	n := 0
	for typ := range contractTypes() {
		for _, filled := range []bool{true, false} {
			in := reflect.New(typ)
			if filled {
				fill(t, in.Elem(), &n, typ.String())
			}
			raw, err := json.Marshal(in.Interface())
			if err != nil {
				t.Fatalf("%s: %v", typ, err)
			}
			out := reflect.New(typ)
			if err := json.Unmarshal(raw, out.Interface()); err != nil {
				t.Fatalf("%s: %v", typ, err)
			}
			if !reflect.DeepEqual(in.Interface(), out.Interface()) {
				t.Errorf("%s (filled %t) changed on the wire:\n%+v\n%+v", typ, filled, in.Elem(), out.Elem())
			}
		}
	}
}

// Every method of the Store sends its own name and arguments in order, and
// returns the results in order.
func TestStoreCallsThePeerAfterTheHandover(t *testing.T) {
	var want wireCall
	var reply wireResult
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var got wireCall
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			t.Error(err)
		}
		if len(got.ID) != 32 || got.Owner != oldOwner || got.Database != database || r.URL.Path != replica.AnswersPath {
			t.Errorf("call = %+v on %s", got, r.URL.Path)
		}
		if got.ID = ""; !reflect.DeepEqual(got, want) {
			t.Errorf("got  %s %s\nwant %s %s", got.Method, got.Args, want.Method, want.Args)
		}
		_ = json.NewEncoder(w).Encode(reply)
	}))
	defer srv.Close()
	db := openStore(t)
	h := New(db, NewClient(srv.URL, nil, oldOwner, database), Wait, SettleWait)
	h.HandOver()
	store := reflect.ValueOf(h.Store(db))
	n := 0
	for i := range answersType.NumMethod() {
		m := answersType.Method(i)
		want, reply = wireCall{Owner: oldOwner, Database: database, Contract: Contract, Method: m.Name, Args: []json.RawMessage{}}, wireResult{}
		in := []reflect.Value{reflect.ValueOf(context.Background())}
		for j := 1; j < m.Type.NumIn(); j++ {
			arg := reflect.New(m.Type.In(j)).Elem()
			fill(t, arg, &n, m.Name)
			raw, _ := json.Marshal(arg.Interface())
			want.Args = append(want.Args, raw)
			in = append(in, arg)
		}
		var results []any
		for j := range m.Type.NumOut() - 1 {
			out := reflect.New(m.Type.Out(j)).Elem()
			fill(t, out, &n, m.Name)
			results = append(results, out.Interface())
			raw, _ := json.Marshal(out.Interface())
			reply.Results = append(reply.Results, raw)
		}
		out := store.MethodByName(m.Name).Call(in)
		for j, r := range results {
			if !reflect.DeepEqual(out[j].Interface(), r) {
				t.Errorf("%s: result %d = %v, want %v", m.Name, j, out[j], r)
			}
		}
		if err := out[len(out)-1].Interface(); err != nil {
			t.Errorf("%s: %v", m.Name, err)
		}
		reply.Error = toWireError(storage.ErrNotFound)
		out = store.MethodByName(m.Name).Call(in)
		if err, _ := out[len(out)-1].Interface().(error); !errors.Is(err, storage.ErrNotFound) {
			t.Errorf("%s: error %v", m.Name, err)
		}
	}
}

// nonAnswerSentinels lists auth/signup-only storage errors that are never
// returned by Answers or SellerWrites. They stay out of wire.go:sentinels
// because contractHash hashes sentinels into handoff.Contract, so keeping them
// excluded preserves live zero-wait handoff parity.
var nonAnswerSentinels = map[string]bool{
	"ErrAccountDeletionStarted": true,
	"ErrDeletionTicketInvalid":  true,
	"ErrAccountInactive":        true,
	"ErrAccountLinkAmbiguous":   true,
	"ErrAppleTokenReused":       true,
	"ErrEmailCodeInvalid":       true,
	"ErrEmailCodeExpired":       true,
	"ErrEmailCodeLocked":        true,
}

func TestSentinelsAreComplete(t *testing.T) {
	files, err := filepath.Glob("../*.go")
	if err != nil || len(files) == 0 {
		t.Fatal(files, err)
	}
	found := 0
	for _, name := range files {
		f, err := parser.ParseFile(token.NewFileSet(), name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(f, func(n ast.Node) bool {
			spec, ok := n.(*ast.ValueSpec)
			if !ok || len(spec.Values) != 1 || !strings.HasPrefix(spec.Names[0].Name, "Err") {
				return true
			}
			call, ok := spec.Values[0].(*ast.CallExpr)
			if !ok || len(call.Args) != 1 {
				return true
			}
			lit, ok := call.Args[0].(*ast.BasicLit)
			if !ok {
				return true
			}
			found++
			text := strings.Trim(lit.Value, `"`)
			if nonAnswerSentinels[spec.Names[0].Name] {
				if sentinels[text] != nil {
					t.Errorf("%s is in nonAnswerSentinels and must not be in sentinels", spec.Names[0].Name)
				}
				return true
			}
			if sentinels[text] == nil {
				t.Errorf("%s is not in sentinels; add auth/admin/non-answer errors to nonAnswerSentinels in handoff_test.go instead of wire.go:sentinels (only add to sentinels if reachable from Answers/SellerWrites, because changing sentinels changes handoff.Contract)", spec.Names[0].Name)
			}
			return true
		})
	}
	if found < 30 {
		t.Fatalf("only %d errors found", found)
	}
}

// TestNonAnswerSentinelsUnreachableFromWire checks that no sentinel excluded in
// nonAnswerSentinels can be returned by Answers (including transitively via
// helpers in internal/storage/sqlite) or by the SellerWrites implementation.
func TestNonAnswerSentinelsUnreachableFromWire(t *testing.T) {
	const storageImport = "github.com/augstar/macprovider-gateway/internal/storage"

	type fnInfo struct {
		name      string
		calls     map[string]bool
		sentinels map[string]bool
	}
	funcsByName := map[string][]*fnInfo{}
	storeMethods := map[string][]*fnInfo{}

	files, err := filepath.Glob("../sqlite/*.go")
	if err != nil || len(files) == 0 {
		t.Fatalf("glob sqlite files: %v %v", files, err)
	}
	fset := token.NewFileSet()
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		storageAliases := map[string]bool{}
		for _, imp := range f.Imports {
			path, err := strconv.Unquote(imp.Path.Value)
			if err != nil || path != storageImport {
				continue
			}
			alias := "storage"
			if imp.Name != nil {
				alias = imp.Name.Name
			}
			storageAliases[alias] = true
		}
		for _, decl := range f.Decls {
			fd, ok := decl.(*ast.FuncDecl)
			if !ok || fd.Body == nil {
				continue
			}
			info := &fnInfo{
				name:      fd.Name.Name,
				calls:     map[string]bool{},
				sentinels: map[string]bool{},
			}
			ast.Inspect(fd.Body, func(n ast.Node) bool {
				switch node := n.(type) {
				case *ast.CallExpr:
					switch fun := node.Fun.(type) {
					case *ast.Ident:
						info.calls[fun.Name] = true
					case *ast.SelectorExpr:
						info.calls[fun.Sel.Name] = true
					}
				case *ast.SelectorExpr:
					if ident, ok := node.X.(*ast.Ident); ok && storageAliases[ident.Name] && nonAnswerSentinels[node.Sel.Name] {
						info.sentinels[node.Sel.Name] = true
					}
				case *ast.Ident:
					if storageAliases["."] && nonAnswerSentinels[node.Name] {
						info.sentinels[node.Name] = true
					}
				}
				return true
			})
			funcsByName[fd.Name.Name] = append(funcsByName[fd.Name.Name], info)
			if fd.Recv != nil && len(fd.Recv.List) > 0 {
				if isStoreReceiver(fd.Recv.List[0].Type) {
					storeMethods[fd.Name.Name] = append(storeMethods[fd.Name.Name], info)
				}
			}
		}
	}

	queue := make([]*fnInfo, 0, answersType.NumMethod())
	seen := map[*fnInfo]bool{}
	for i := range answersType.NumMethod() {
		name := answersType.Method(i).Name
		impls := storeMethods[name]
		if len(impls) == 0 {
			t.Fatalf("Answers method %s not found on sqlite.Store", name)
		}
		for _, fn := range impls {
			if !seen[fn] {
				seen[fn] = true
				queue = append(queue, fn)
			}
		}
	}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for sentinel := range cur.sentinels {
			t.Errorf("nonAnswerSentinel %s is reachable from Answers via sqlite.%s", sentinel, cur.name)
		}
		for callee := range cur.calls {
			for _, next := range funcsByName[callee] {
				if !seen[next] {
					seen[next] = true
					queue = append(queue, next)
				}
			}
		}
	}

	// Verify SellerWrites implementation files do not reference nonAnswerSentinels.
	sellerFiles := []string{"../../router/answer_handoff.go"}
	marketFiles, err := filepath.Glob("../../sellermarket/*.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, mf := range marketFiles {
		if !strings.HasSuffix(mf, "_test.go") {
			sellerFiles = append(sellerFiles, mf)
		}
	}
	for _, sf := range sellerFiles {
		f, err := parser.ParseFile(fset, sf, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		storageAliases := map[string]bool{}
		for _, imp := range f.Imports {
			path, err := strconv.Unquote(imp.Path.Value)
			if err != nil || path != storageImport {
				continue
			}
			alias := "storage"
			if imp.Name != nil {
				alias = imp.Name.Name
			}
			storageAliases[alias] = true
		}
		if len(storageAliases) == 0 {
			continue
		}
		ast.Inspect(f, func(n ast.Node) bool {
			if sel, ok := n.(*ast.SelectorExpr); ok {
				if ident, ok := sel.X.(*ast.Ident); ok && storageAliases[ident.Name] && nonAnswerSentinels[sel.Sel.Name] {
					t.Errorf("nonAnswerSentinel %s is referenced in SellerWrites path %s", sel.Sel.Name, sf)
				}
			}
			return true
		})
	}
}

func isStoreReceiver(expr ast.Expr) bool {
	if star, ok := expr.(*ast.StarExpr); ok {
		expr = star.X
	}
	ident, ok := expr.(*ast.Ident)
	return ok && ident.Name == "Store"
}

func TestErrorsOnTheWire(t *testing.T) {
	round := func(err error) error {
		raw, _ := json.Marshal(toWireError(err))
		var w *wireError
		if err := json.Unmarshal(raw, &w); err != nil {
			t.Fatal(err)
		}
		return w.err()
	}
	if err := round(nil); err != nil {
		t.Fatal(err)
	}
	if err := round(storage.ErrQuotaExceeded); err != storage.ErrQuotaExceeded { //nolint:errorlint // identity is the point
		t.Fatal(err)
	}
	wrapped := fmt.Errorf("settle: %w", errors.Join(storage.ErrReservationTerminal, sql.ErrNoRows))
	got := round(wrapped)
	if got.Error() != wrapped.Error() || !errors.Is(got, storage.ErrReservationTerminal) || !errors.Is(got, sql.ErrNoRows) || errors.Is(got, storage.ErrNotFound) {
		t.Fatalf("%v", got)
	}
	if got := round(errors.New("disk")); got.Error() != "disk" {
		t.Fatal(got)
	}
}

// pair is a former primary with its database and the new primary's.
type pair struct {
	oldDB, newDB *sqlite.Store
	h            *Handoff
	store        *Store
	serving      atomic.Bool
	server       *Server
	loseN        atomic.Int32 // answers to lose
}

func newPair(t *testing.T) *pair {
	p := &pair{oldDB: openStore(t), newDB: openStore(t)}
	for _, s := range []*sqlite.Store{p.oldDB, p.newDB} {
		if err := s.CreateAccount(context.Background(), storage.Account{AccountID: "acct", Status: "active", CreatedAt: time.Now().UTC()}); err != nil {
			t.Fatal(err)
		}
	}
	if err := p.oldDB.SetPairOwner(oldOwner); err != nil {
		t.Fatal(err)
	}
	if err := p.newDB.SetPairOwner(newOwner); err != nil {
		t.Fatal(err)
	}
	p.server = NewServer(p.newDB, ServerOptions{Owner: newOwner, Database: database, Enter: func() (func(), bool) {
		return func() {}, p.serving.Load()
	}})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if p.loseN.Add(-1) >= 0 {
			p.server.ServeHTTP(httptest.NewRecorder(), r)
			panic(http.ErrAbortHandler)
		}
		p.server.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	p.h = New(p.oldDB, NewClient(srv.URL, nil, oldOwner, database), 3*time.Second, 5*time.Second)
	p.store = p.h.Store(p.oldDB)
	return p
}

func reservation(id string) storage.ReservationRequest {
	now := time.Now().UTC()
	return storage.ReservationRequest{
		RequestID: id, AccountID: "acct", WindowDate: now.Format(time.DateOnly), RequestedTokens: 10,
		DailyQuota: 1000, CreatedAt: now, ExpiresAt: now.Add(time.Hour),
	}
}

func reserved(t *testing.T, s *sqlite.Store, id string) bool {
	t.Helper()
	ok, err := s.HasQuotaReservation(context.Background(), "acct", id)
	if err != nil {
		t.Fatal(err)
	}
	return ok
}

func TestWritesWaitForTheNewPrimary(t *testing.T) {
	p := newPair(t)
	ctx := context.Background()
	if _, err := p.store.ReserveQuota(ctx, reservation("before")); err != nil {
		t.Fatal(err)
	}
	if err := p.h.Freeze(ctx); err != nil {
		t.Fatal(err)
	}
	if ok, err := p.store.HasQuotaReservation(ctx, "acct", "before"); err != nil || !ok {
		t.Fatalf("a read during the freeze: %t %v", ok, err)
	}
	if err := p.oldDB.InsertAuditEvent(ctx, storage.AuditEvent{EventID: "e", Type: "t", Payload: "{}", CreatedAt: time.Now()}); err == nil {
		t.Fatal("the frozen database took a write")
	}
	done := make(chan error, 2)
	go func() {
		// The caller's deadline passes while it waits.
		short, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
		defer cancel()
		_, err := p.store.ReserveQuota(short, reservation("during"))
		done <- err
	}()
	gone, leave := context.WithCancel(ctx)
	go func() {
		_, err := p.store.ReserveQuota(gone, reservation("gone"))
		done <- err
	}()
	for p.h.Waiting() < 2 {
		time.Sleep(time.Millisecond)
	}
	leave()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond)
	p.h.HandOver()
	time.Sleep(50 * time.Millisecond) // the peer does not serve yet
	p.serving.Store(true)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if reserved(t, p.oldDB, "during") || !reserved(t, p.newDB, "during") || reserved(t, p.newDB, "gone") {
		t.Fatal("the write went to the wrong database")
	}
	if err := p.h.Thaw(ctx); !errors.Is(err, ErrHandedOver) {
		t.Fatal(err)
	}
	if n, _, err := p.newDB.ReleaseOrphanedReservations(ctx, time.Now().Add(time.Hour), time.Now()); err != nil || n != 0 {
		t.Fatalf("a start of the new primary released %d of the old one's (%v)", n, err)
	}
	if err := p.h.Finish(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := p.newDB.ReserveQuota(ctx, reservation("during")); err == nil {
		t.Fatal("the released reservation must stay on record")
	}
}

func TestThawServesTheWaitingWritesLocally(t *testing.T) {
	p := newPair(t)
	ctx := context.Background()
	if err := p.h.Freeze(ctx); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		short, cancel := context.WithTimeout(ctx, 10*time.Millisecond)
		defer cancel()
		_, err := p.store.ReserveQuota(short, reservation("r"))
		done <- err
	}()
	for p.h.Waiting() < 1 {
		time.Sleep(time.Millisecond)
	}
	time.Sleep(20 * time.Millisecond)
	if err := p.h.Thaw(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil || !reserved(t, p.oldDB, "r") {
		t.Fatal(err)
	}
}

func TestNoPrimaryEndsTheWait(t *testing.T) {
	p := newPair(t)
	p.h.wait = 300 * time.Millisecond
	ctx := context.Background()
	if err := p.h.Freeze(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := p.store.ReserveQuota(ctx, reservation("r")); !errors.Is(err, ErrNoPrimary) {
		t.Fatal(err)
	}
	p.h.HandOver()
	if _, err := p.store.ReserveQuota(ctx, reservation("r")); !errors.Is(err, ErrNoPrimary) {
		t.Fatal(err)
	}
}

func TestFreezeWaitsForRunningWrites(t *testing.T) {
	p := newPair(t)
	release := make(chan struct{})
	started := make(chan struct{})
	go func() {
		_ = p.h.do(context.Background(), "x", false, func(context.Context) error { close(started); <-release; return nil }, nil)
	}()
	<-started
	short, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := p.h.Freeze(short); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	if _, err := p.store.ReserveQuota(context.Background(), reservation("r")); err != nil {
		t.Fatalf("a failed freeze must leave the database open: %v", err)
	}
	frozen := make(chan error, 1)
	go func() { frozen <- p.h.Freeze(context.Background()) }()
	select {
	case err := <-frozen:
		t.Fatalf("frozen while a write runs: %v", err)
	case <-time.After(30 * time.Millisecond):
	}
	close(release)
	if err := <-frozen; err != nil {
		t.Fatal(err)
	}
}

// An answer that was lost is asked for again, and the call runs once.
func TestLostAnswersRunOnce(t *testing.T) {
	p := newPair(t)
	p.serving.Store(true)
	p.h.HandOver()
	p.loseN.Store(2)
	d, err := p.store.ReserveQuota(context.Background(), reservation("r"))
	if err != nil {
		t.Fatalf("%+v %v", d, err) // a second run would say ErrReservationExists
	}
	if _, err := p.store.ReserveQuota(context.Background(), reservation("r")); !errors.Is(err, storage.ErrReservationExists) {
		t.Fatalf("a second call of its own: %v", err)
	}
}

func TestRepeatsJoinTheRunningCall(t *testing.T) {
	s := &Server{calls: map[string]*storedCall{}, now: time.Now}
	a, first := s.remember("x")
	b, second := s.remember("x")
	if !first || second || a != b {
		t.Fatal("the repeat is a call of its own")
	}
	s.forget(a)
	if len(s.order) != 0 {
		t.Fatal("a call that did not run still counts")
	}
	if c, first := s.remember("x"); !first || c == a {
		t.Fatal("a call that did not run must be possible again")
	}
	s.now = func() time.Time { return time.Now().Add(rememberFor + time.Second) }
	s.remember("y")
	if len(s.calls) != 1 || len(s.order) != 1 {
		t.Fatalf("%d calls, %d in order", len(s.calls), len(s.order))
	}
}

func TestServerRefusesWhatIsNotAnAnswersCall(t *testing.T) {
	p := newPair(t)
	p.serving.Store(true)
	post := func(change func(*wireCall)) int {
		c := wireCall{ID: strings.Repeat("a", 32), Owner: oldOwner, Database: database, Contract: Contract, Method: "LookupAccount", Args: []json.RawMessage{json.RawMessage(`"acct"`)}}
		change(&c)
		raw, _ := json.Marshal(c)
		w := httptest.NewRecorder()
		p.server.ServeHTTP(w, httptest.NewRequest(http.MethodPost, replica.AnswersPath, strings.NewReader(string(raw))))
		return w.Code
	}
	if code := post(func(*wireCall) {}); code != 200 {
		t.Fatal(code)
	}
	for name, change := range map[string]func(*wireCall){
		"a method outside the contract": func(c *wireCall) { c.Method = "SetKillSwitch" },
		"no method":                     func(c *wireCall) { c.Method = "" },
		"another database":              func(c *wireCall) { c.Database = "other" },
		"this gateway's own name":       func(c *wireCall) { c.Owner = newOwner },
		"a malformed owner":             func(c *wireCall) { c.Owner = "a" },
		"no id":                         func(c *wireCall) { c.ID = "" },
		"missing arguments":             func(c *wireCall) { c.Args = nil },
		"wrong arguments":               func(c *wireCall) { c.Args = []json.RawMessage{json.RawMessage(`5`)} },
	} {
		if code := post(change); code != http.StatusBadRequest {
			t.Errorf("%s: %d", name, code)
		}
	}
	if code := post(func(c *wireCall) { c.Contract = "older" }); code != http.StatusServiceUnavailable {
		t.Errorf("another contract: %d", code)
	}
	p.serving.Store(false)
	if code := post(func(c *wireCall) { c.ID = strings.Repeat("b", 32) }); code != http.StatusServiceUnavailable {
		t.Errorf("not serving: %d", code)
	}
}

func TestManyCallsDuringAHandover(t *testing.T) {
	p := newPair(t)
	p.h.wait = 20 * time.Second
	ctx := context.Background()
	const n = 200
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			time.Sleep(time.Duration(i) * time.Millisecond / 2)
			req := reservation(fmt.Sprintf("r%d", i))
			req.RequestedTokens = 1
			_, err := p.store.ReserveQuota(ctx, req)
			errs <- err
		}()
	}
	time.Sleep(30 * time.Millisecond)
	if err := p.h.Freeze(ctx); err != nil {
		t.Fatal(err)
	}
	local := 0
	for i := range n {
		if reserved(t, p.oldDB, fmt.Sprintf("r%d", i)) {
			local++
		}
	}
	p.serving.Store(true)
	p.h.HandOver()
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	remote := 0
	for i := range n {
		id := fmt.Sprintf("r%d", i)
		here, there := reserved(t, p.oldDB, id), reserved(t, p.newDB, id)
		if here == there {
			t.Fatalf("%s: old %t, new %t", id, here, there)
		}
		if there {
			remote++
		}
	}
	if local+remote != n || remote == 0 {
		t.Fatalf("%d local, %d remote", local, remote)
	}
}

// Calls that share a context with one that waited must not fail when the
// handoff is undone: the caller would refund an answer that was delivered.
func TestUndoneHandoffKeepsTheChargeOfAnAnswer(t *testing.T) {
	p := newPair(t)
	ctx := context.Background()
	req := reservation("r")
	if _, err := p.store.ReserveQuota(ctx, req); err != nil {
		t.Fatal(err)
	}
	if err := p.h.Freeze(ctx); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		shared, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
		defer cancel()
		first := p.store.InsertAuditEvent(shared, storage.AuditEvent{EventID: "e", Type: "t", Payload: "{}", CreatedAt: time.Now()})
		done <- errors.Join(first, p.store.MarkReservationSettlementHold(shared, "acct", "r"))
	}()
	for p.h.Waiting() < 1 {
		time.Sleep(time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond)
	if err := p.h.Thaw(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	// Later, an expired context counts again.
	p.h.thawed = time.Now().Add(-time.Minute)
	late, cancel := context.WithTimeout(ctx, 0)
	defer cancel()
	if err := p.store.MarkReservationSettlementHold(late, "acct", "r"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
}

// The hold of an answer whose charge is unknown is in no journal, so it waits
// longer for a new primary that is away.
func TestSettlementHoldsWaitLonger(t *testing.T) {
	p := newPair(t)
	p.h.wait, p.h.settleWait = 200*time.Millisecond, 10*time.Second
	ctx := context.Background()
	if _, err := p.newDB.ReserveQuota(ctx, reservation("r")); err != nil {
		t.Fatal(err)
	}
	p.h.HandOver()
	done := make(chan error, 1)
	go func() { done <- p.store.MarkReservationSettlementHold(ctx, "acct", "r") }()
	if _, err := p.store.ReserveQuota(ctx, reservation("x")); !errors.Is(err, ErrNoPrimary) {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond)
	p.serving.Store(true)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	for name := range settleCalls {
		if _, ok := answersType.MethodByName(name); !ok {
			t.Errorf("%s is no store call", name)
		}
	}
	if rememberFor <= SettleWait {
		t.Error("a result is forgotten while its call is still repeated")
	}
}

func TestAppAttestSentinelsOnTheWire(t *testing.T) {
	round := func(err error) error {
		raw, mErr := json.Marshal(toWireError(err))
		if mErr != nil {
			t.Fatal(mErr)
		}
		var w *wireError
		if uErr := json.Unmarshal(raw, &w); uErr != nil {
			t.Fatal(uErr)
		}
		return w.err()
	}
	cases := []struct {
		name string
		err  error
	}{
		{"ErrAppAttestReplay", storage.ErrAppAttestReplay},
		{"ErrAppAttestBlocked", storage.ErrAppAttestBlocked},
		{"ErrAppAttestLimit", storage.ErrAppAttestLimit},
		{"ErrAppFreeDeviceLimit", storage.ErrAppFreeDeviceLimit},
		{"ErrAppFreeGlobalLimit", storage.ErrAppFreeGlobalLimit},
		{"ErrAppFreeDuplicate", storage.ErrAppFreeDuplicate},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := round(tc.err); got != tc.err { //nolint:errorlint // exact sentinel identity is required
				t.Fatalf("round-trip %s: got %v, want %v", tc.name, got, tc.err)
			}
			wrapped := fmt.Errorf("%w: newdev", tc.err)
			got := round(wrapped)
			if got.Error() != wrapped.Error() || !errors.Is(got, tc.err) {
				t.Fatalf("wrapped %s: got %v (is=%t), want %v", tc.name, got, errors.Is(got, tc.err), wrapped)
			}
		})
	}
}

func TestAppAttestContractSurface(t *testing.T) {
	included := []string{
		"AppAttestOverride",
		"AppGuestDeviceForAccount",
		"AppLinkedDeviceForKey",
		"ReserveAppFreeMessage",
		"SettleAppFreeMessage",
	}
	for _, name := range included {
		if _, ok := answersType.MethodByName(name); !ok {
			t.Errorf("%s must be in handoff.Answers", name)
		}
	}
	// Auth, quota, admin, and pruner calls are not answer-path calls and stay
	// off the peer RPC surface.
	excluded := []string{
		"ConsumeAppAttestChallenge",
		"LookupAppAttestDevice",
		"MintAppAttestGuest",
		"LinkAppAttestDevice",
		"AppFreeUsageFor",
		"BlockAppAttestDevice",
		"AppFreeSummary",
		"SetAppAttestOverride",
		"PruneAppAttest",
	}
	for _, name := range excluded {
		if _, ok := answersType.MethodByName(name); ok {
			t.Errorf("%s must stay out of handoff.Answers", name)
		}
	}
}

func TestAppAttestFreeLaneThroughHandover(t *testing.T) {
	p := newPair(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	day := now.Format("2006-01-02")

	// Seed a different override value on oldDB vs newDB so we can verify reads
	// move to newDB once handed over.
	if err := p.oldDB.SetAppAttestOverride(ctx, `{"disabled":false}`, now); err != nil {
		t.Fatal(err)
	}
	if err := p.newDB.SetAppAttestOverride(ctx, `{"disabled":true}`, now); err != nil {
		t.Fatal(err)
	}

	// Seed a guest device and a linked device on both oldDB and newDB with
	// distinct key IDs so we can prove pre-freeze/frozen reads hit oldDB and
	// post-handover reads route to newDB.
	pubKey := make([]byte, 65)
	pubKey[0] = 0x04
	oldKeyHash := make([]byte, 32)
	oldKeyHash[0] = 0x02
	newKeyHash := make([]byte, 32)
	newKeyHash[0] = 0x01
	seedDevice := func(db *sqlite.Store, devID, acctID, keyID string, keyHash []byte, ipKey string) {
		t.Helper()
		mint := storage.AppAttestMint{
			Device:  storage.AppAttestDevice{KeyID: devID, PublicKey: pubKey, AppID: "TEAM.com.malibu.app"},
			New:     true,
			IPKey:   ipKey,
			Day:     day,
			Limits:  storage.AppAttestLimits{NewDevicesGlobal: 10, NewDevicesPerIP: 5, MintsPerDevice: 5},
			Account: storage.Account{AccountID: acctID, QuotaClass: "prepaid", ConcurrencyClass: "app_guest"},
			Key:     storage.APIKey{KeyID: keyID, KeyHash: keyHash, KeyHashPrefix: "mb_g1"},
			Now:     now,
		}
		if _, err := db.MintAppAttestGuest(ctx, mint); err != nil {
			t.Fatal(err)
		}
	}
	seedDevice(p.oldDB, "dev-guest-old", "acct-guest-shared", "key-guest-old", oldKeyHash, "ip-hash-old")
	seedDevice(p.newDB, "dev-guest-1", "acct-guest-shared", "key-guest-new", newKeyHash, "ip-hash-1")

	seedLink := func(db *sqlite.Store, devID, acctID, keyID, ipKey string) {
		t.Helper()
		if err := db.CreateAccount(ctx, storage.Account{AccountID: acctID, Status: "active", CreatedAt: now}); err != nil {
			t.Fatal(err)
		}
		link := storage.AppAttestLink{
			Device:       storage.AppAttestDevice{KeyID: devID, PublicKey: pubKey, AppID: "TEAM.com.malibu.app"},
			New:          true,
			AccountID:    acctID,
			AccountKeyID: keyID,
			IPKey:        ipKey,
			Day:          day,
			Limits:       storage.AppAttestLimits{NewDevicesGlobal: 10, NewDevicesPerIP: 5, MintsPerDevice: 5},
			Now:          now,
		}
		if _, err := db.LinkAppAttestDevice(ctx, link); err != nil {
			t.Fatal(err)
		}
	}
	seedLink(p.oldDB, "dev-linked-old", "acct-linked", "key-linked-1", "ip-hash-old-2")
	seedLink(p.newDB, "dev-linked-1", "acct-linked", "key-linked-1", "ip-hash-2")

	// Pre-freeze reads hit oldDB.
	ov, err := p.store.AppAttestOverride(ctx)
	if err != nil || ov != `{"disabled":false}` {
		t.Fatalf("pre-freeze override = %q, %v", ov, err)
	}
	if dev, err := p.store.AppGuestDeviceForAccount(ctx, "acct-guest-shared"); err != nil || dev.KeyID != "dev-guest-old" {
		t.Fatalf("pre-freeze guest lookup = %+v, %v", dev, err)
	}
	if dev, err := p.store.AppLinkedDeviceForKey(ctx, "key-linked-1"); err != nil || dev.KeyID != "dev-linked-old" {
		t.Fatalf("pre-freeze linked lookup = %+v, %v", dev, err)
	}

	// Pre-seed an open reservation on newDB so a frozen SettleAppFreeMessage
	// queued during Freeze can settle it on newDB right after HandOver.
	preOpenReq := storage.AppFreeReserve{
		Day:         day,
		Token:       "afr-tok-pre",
		DeviceKeyID: "dev-guest-1",
		NewToday:    true,
		Limits:      storage.AppFreeLimits{PerDevice: 5, Global: 10, NewDeviceGlobal: 10},
		Now:         now,
	}
	if _, err := p.newDB.ReserveAppFreeMessage(ctx, preOpenReq); err != nil {
		t.Fatal(err)
	}

	if err := p.h.Freeze(ctx); err != nil {
		t.Fatal(err)
	}
	// Reads during freeze still hit oldDB.
	if ov, err := p.store.AppAttestOverride(ctx); err != nil || ov != `{"disabled":false}` {
		t.Fatalf("frozen override = %q, %v", ov, err)
	}
	if dev, err := p.store.AppGuestDeviceForAccount(ctx, "acct-guest-shared"); err != nil || dev.KeyID != "dev-guest-old" {
		t.Fatalf("frozen guest lookup = %+v, %v", dev, err)
	}
	if dev, err := p.store.AppLinkedDeviceForKey(ctx, "key-linked-1"); err != nil || dev.KeyID != "dev-linked-old" {
		t.Fatalf("frozen linked lookup = %+v, %v", dev, err)
	}

	// Queue a ReserveAppFreeMessage and a SettleAppFreeMessage while frozen;
	// both must wait and then run on newDB once HandOver happens.
	resReq := storage.AppFreeReserve{
		Day:         day,
		Token:       "afr-tok-1",
		DeviceKeyID: "dev-guest-1",
		NewToday:    true,
		Limits:      storage.AppFreeLimits{PerDevice: 2, Global: 10, NewDeviceGlobal: 10},
		Now:         now,
	}
	reserveDone := make(chan error, 1)
	var reservedUsage storage.AppFreeUsage
	go func() {
		var rErr error
		reservedUsage, rErr = p.store.ReserveAppFreeMessage(ctx, resReq)
		reserveDone <- rErr
	}()
	frozenSettleDone := make(chan error, 1)
	go func() {
		frozenSettleDone <- p.store.SettleAppFreeMessage(ctx, storage.AppFreeSettle{
			Day:          day,
			Token:        "afr-tok-pre",
			DeviceKeyID:  "dev-guest-1",
			NewToday:     true,
			GiveBack:     true,
			MaxGiveBacks: 2,
		})
	}()
	waitDeadline := time.Now().Add(2 * time.Second)
	for p.h.Waiting() < 2 {
		if time.Now().After(waitDeadline) {
			t.Fatalf("timed out waiting for frozen writes; waiting=%d", p.h.Waiting())
		}
		time.Sleep(time.Millisecond)
	}

	p.h.HandOver()
	p.serving.Store(true)

	if err := <-reserveDone; err != nil {
		t.Fatalf("reserve after handover: %v", err)
	}
	if err := <-frozenSettleDone; err != nil {
		t.Fatalf("frozen settle after handover: %v", err)
	}
	// After pre-open (1) + afr-tok-1 (1) - afr-tok-pre giveback (1), usage is 1.
	if reservedUsage.DeviceUsed < 1 || reservedUsage.DeviceUsed > 2 || reservedUsage.GlobalUsed != reservedUsage.DeviceUsed {
		t.Fatalf("reserved usage = %+v", reservedUsage)
	}
	if u, err := p.oldDB.AppFreeUsageFor(ctx, day, "dev-guest-1"); err != nil || u.DeviceUsed != 0 || u.GlobalUsed != 0 {
		t.Fatalf("oldDB must stay untouched: %+v, %v", u, err)
	}
	if u, err := p.newDB.AppFreeUsageFor(ctx, day, "dev-guest-1"); err != nil || u.DeviceUsed != 1 || u.GlobalUsed != 1 {
		t.Fatalf("newDB after frozen reserve+settle = %+v, %v", u, err)
	}

	// Post-handover reads hit newDB.
	if ov, err := p.store.AppAttestOverride(ctx); err != nil || ov != `{"disabled":true}` {
		t.Fatalf("post-handover override = %q, %v", ov, err)
	}
	if dev, err := p.store.AppGuestDeviceForAccount(ctx, "acct-guest-shared"); err != nil || dev.KeyID != "dev-guest-1" || dev.GuestKeyID != "key-guest-new" || len(dev.PublicKey) != 65 {
		t.Fatalf("post-handover guest lookup = %+v, %v", dev, err)
	}
	if _, err := p.store.AppGuestDeviceForAccount(ctx, "missing"); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("missing guest lookup err = %v, want ErrNotFound", err)
	}
	if dev, err := p.store.AppLinkedDeviceForKey(ctx, "key-linked-1"); err != nil || dev.KeyID != "dev-linked-1" || dev.LinkedAccountID != "acct-linked" {
		t.Fatalf("post-handover linked lookup = %+v, %v", dev, err)
	}

	// Verify all sentinel error-plus-result calls below run over the peer wire
	// (not locally) after handover.
	if !p.h.HandedOver() {
		t.Fatal("expected handoff to be handed over before wire error-plus-result checks")
	}

	// Duplicate token returns ErrAppFreeDuplicate with usage populated.
	dupUsage, err := p.store.ReserveAppFreeMessage(ctx, resReq)
	if !errors.Is(err, storage.ErrAppFreeDuplicate) || dupUsage.DeviceUsed != 1 || dupUsage.GlobalUsed != 1 {
		t.Fatalf("duplicate reserve = %+v, %v", dupUsage, err)
	}

	// Device limit error round-trips over the wire.
	devLimitReq := resReq
	devLimitReq.Token = "afr-tok-2"
	devLimitReq.Limits.PerDevice = 1
	if u, err := p.store.ReserveAppFreeMessage(ctx, devLimitReq); !errors.Is(err, storage.ErrAppFreeDeviceLimit) || u.DeviceUsed != 1 {
		t.Fatalf("device limit reserve = %+v, %v", u, err)
	}

	// Global limit error round-trips over the wire.
	globalLimitReq := resReq
	globalLimitReq.Token = "afr-tok-3"
	globalLimitReq.Limits.PerDevice = 5
	globalLimitReq.Limits.Global = 1
	if u, err := p.store.ReserveAppFreeMessage(ctx, globalLimitReq); !errors.Is(err, storage.ErrAppFreeGlobalLimit) || u.GlobalUsed != 1 {
		t.Fatalf("global limit reserve = %+v, %v", u, err)
	}

	// New-device share limit error round-trips over the wire as ErrAppFreeGlobalLimit.
	newDevLimitReq := resReq
	newDevLimitReq.Token = "afr-tok-3b"
	newDevLimitReq.Limits = storage.AppFreeLimits{PerDevice: 5, Global: 10, NewDeviceGlobal: 1}
	newDevLimitReq.NewToday = true
	if u, err := p.store.ReserveAppFreeMessage(ctx, newDevLimitReq); !errors.Is(err, storage.ErrAppFreeGlobalLimit) || u.GlobalUsed != 1 {
		t.Fatalf("new-device limit reserve = %+v, %v", u, err)
	}

	// Settle with GiveBack runs on newDB and is idempotent on replay.
	settleReq := storage.AppFreeSettle{
		Day:          day,
		Token:        "afr-tok-1",
		DeviceKeyID:  "dev-guest-1",
		NewToday:     true,
		GiveBack:     true,
		MaxGiveBacks: 2,
		Reached:      false,
	}
	if err := p.store.SettleAppFreeMessage(ctx, settleReq); err != nil {
		t.Fatalf("settle giveback: %v", err)
	}
	if err := p.store.SettleAppFreeMessage(ctx, settleReq); err != nil {
		t.Fatalf("settle replay: %v", err)
	}
	if u, err := p.newDB.AppFreeUsageFor(ctx, day, "dev-guest-1"); err != nil || u.DeviceUsed != 0 || u.GlobalUsed != 0 {
		t.Fatalf("newDB after giveback = %+v, %v", u, err)
	}

	// Reserve and settle a reached request to verify cost row updates on newDB,
	// and replay the exact same reached settle to prove idempotency on (day, token).
	reachedReq := resReq
	reachedReq.Token = "afr-tok-4"
	if _, err := p.store.ReserveAppFreeMessage(ctx, reachedReq); err != nil {
		t.Fatalf("reserve reached: %v", err)
	}
	reachedSettle := storage.AppFreeSettle{
		Day:              day,
		Token:            "afr-tok-4",
		DeviceKeyID:      "dev-guest-1",
		NewToday:         true,
		Reached:          true,
		PromptTokens:     123,
		CompletionTokens: 45,
	}
	if err := p.store.SettleAppFreeMessage(ctx, reachedSettle); err != nil {
		t.Fatalf("settle reached: %v", err)
	}
	if err := p.store.SettleAppFreeMessage(ctx, reachedSettle); err != nil {
		t.Fatalf("settle reached replay: %v", err)
	}
	days, err := p.newDB.AppFreeSummary(ctx, 1, now)
	if err != nil || len(days) != 1 || days[0].Requests != 1 || days[0].PromptTokens != 123 || days[0].CompletionTokens != 45 || days[0].GiveBacks != 2 {
		t.Fatalf("newDB summary = %+v, %v", days, err)
	}
	if oldDays, err := p.oldDB.AppFreeSummary(ctx, 1, now); err != nil || len(oldDays) != 1 || oldDays[0].Requests != 0 || oldDays[0].Messages != 0 || oldDays[0].GiveBacks != 0 || oldDays[0].PromptTokens != 0 || oldDays[0].CompletionTokens != 0 || oldDays[0].NewDevices != 2 {
		t.Fatalf("oldDB summary must record no free-lane traffic (only the 2 seeded devices): %+v, %v", oldDays, err)
	}
}

func TestSettleAppFreeMessageWaitsLonger(t *testing.T) {
	p := newPair(t)
	p.h.wait, p.h.settleWait = 200*time.Millisecond, 10*time.Second
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	day := now.Format("2006-01-02")
	p.h.HandOver()
	done := make(chan error, 1)
	go func() {
		done <- p.store.SettleAppFreeMessage(ctx, storage.AppFreeSettle{
			Day:          day,
			Token:        "afr-wait-1",
			DeviceKeyID:  "dev-wait-1",
			GiveBack:     true,
			MaxGiveBacks: 1,
		})
	}()
	if _, err := p.store.ReserveQuota(ctx, reservation("x")); !errors.Is(err, ErrNoPrimary) {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond)
	p.serving.Store(true)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

const contractLockFile = "contract.lock"

const contractLockHeader = `# handoff.Contract drift lock.
# Changing handoff.Contract disables zero-downtime answer handoff (answers_go_on: false)
# during gateway rolls and forces a hard drain or lockstep deploy.
#
# Common accidental breaks:
# - Auth, admin, and other non-answer storage.Err* errors belong in
#   handoff_test.go:nonAnswerSentinels, NOT wire.go:sentinels.
# - Read-only pre-admission methods stay off handoff.Answers (call them on the
#   embedded *sqlite.Store instead).
#
# Only update this lock when a post-handoff answer/settlement path intentionally
# requires a wire contract change:
#   UPDATE_HANDOFF_CONTRACT_LOCK=1 go test ./internal/storage/handoff -run TestContractMatchesLock
`

func formatContractLock(hash, spec string) string {
	return fmt.Sprintf("%scontract=%s\n---\n%s", contractLockHeader, hash, spec)
}

func contractLockGuidance(lockHash, gotHash string) string {
	return fmt.Sprintf(
		"handoff.Contract drift detected:\n  lock: %s\n  got:  %s\n"+
			"Changing handoff.Contract disables zero-downtime answer handoff (answers_go_on: false) and forces a hard drain or lockstep deploy.\n"+
			"If unintended:\n"+
			"  - Put auth/admin/non-answer storage.Err* errors in handoff_test.go:nonAnswerSentinels (NOT wire.go:sentinels).\n"+
			"  - Keep read-only pre-admission methods off handoff.Answers (call them via embedded *sqlite.Store).\n"+
			"If intentional and justified in the PR with rollout/drain impact:\n"+
			"  UPDATE_HANDOFF_CONTRACT_LOCK=1 go test ./internal/storage/handoff -run TestContractMatchesLock",
		lockHash, gotHash,
	)
}

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func checkContractLock(lockText, gotHash, gotSpec string) error {
	header, lockSpec, foundDelim := strings.Cut(lockText, "\n---\n")
	if !foundDelim {
		return fmt.Errorf("%s: missing '---' delimiter separating header from contract spec", contractLockFile)
	}
	var lockHash string
	for lineNum, raw := range strings.Split(header, "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		val, ok := strings.CutPrefix(line, "contract=")
		if !ok {
			return fmt.Errorf("%s: unexpected header line %d: %q", contractLockFile, lineNum+1, line)
		}
		if lockHash != "" {
			return fmt.Errorf("%s: duplicate contract= line at line %d", contractLockFile, lineNum+1)
		}
		lockHash = val
	}
	if lockHash == "" {
		return fmt.Errorf("%s: missing 'contract=<sha256>' line in header", contractLockFile)
	}
	if computedGot := sha256Hex(gotSpec); computedGot != gotHash {
		return fmt.Errorf("internal error: provided gotHash %s does not match sha256(gotSpec) %s", gotHash, computedGot)
	}
	if specHash := sha256Hex(lockSpec); specHash != lockHash {
		return fmt.Errorf("%s: corrupted lock file: contract=%s does not match sha256(spec)=%s\n%s",
			contractLockFile, lockHash, specHash, contractLockGuidance(lockHash, gotHash))
	}
	if lockHash != gotHash || lockSpec != gotSpec {
		const maxDiffLines = 12
		wantLines := strings.Split(strings.TrimSuffix(lockSpec, "\n"), "\n")
		gotLines := strings.Split(strings.TrimSuffix(gotSpec, "\n"), "\n")
		limit := max(len(wantLines), len(gotLines))
		var diffs []string
		omitted := 0
		for i := range limit {
			var wantLine, gotLine string
			hasWant, hasGot := i < len(wantLines), i < len(gotLines)
			if hasWant {
				wantLine = wantLines[i]
			}
			if hasGot {
				gotLine = gotLines[i]
			}
			if hasWant == hasGot && wantLine == gotLine {
				continue
			}
			if len(diffs) >= maxDiffLines {
				omitted++
				continue
			}
			switch {
			case !hasWant:
				diffs = append(diffs, fmt.Sprintf("  line %d: + %s", i+1, gotLine))
			case !hasGot:
				diffs = append(diffs, fmt.Sprintf("  line %d: - %s", i+1, wantLine))
			default:
				diffs = append(diffs, fmt.Sprintf("  line %d:\n    - %s\n    + %s", i+1, wantLine, gotLine))
			}
		}
		var b strings.Builder
		b.WriteString(contractLockGuidance(lockHash, gotHash))
		if len(diffs) > 0 {
			b.WriteString("\nFirst differing contract spec lines:\n")
			b.WriteString(strings.Join(diffs, "\n"))
			if omitted > 0 {
				fmt.Fprintf(&b, "\n  ... (%d more differing lines omitted)", omitted)
			}
		}
		return errors.New(b.String())
	}
	return nil
}

func TestContractMatchesLock(t *testing.T) {
	gotSpec := contractSpec(answersType, sellerType)
	gotHash := contractHash(answersType, sellerType)
	if gotHash != Contract {
		t.Fatalf("contractHash(answersType, sellerType) = %s, Contract = %s", gotHash, Contract)
	}
	if os.Getenv("UPDATE_HANDOFF_CONTRACT_LOCK") == "1" {
		if os.Getenv("CI") != "" {
			t.Fatal("UPDATE_HANDOFF_CONTRACT_LOCK=1 is not allowed when CI is set")
		}
		if err := os.WriteFile(contractLockFile, []byte(formatContractLock(gotHash, gotSpec)), 0o644); err != nil {
			t.Fatalf("write %s: %v", contractLockFile, err)
		}
	}
	raw, err := os.ReadFile(contractLockFile)
	if err != nil {
		t.Fatalf("read %s: %v", contractLockFile, err)
	}
	if err := checkContractLock(string(raw), gotHash, gotSpec); err != nil {
		t.Fatal(err)
	}
}

func TestContractLockDetectsDrift(t *testing.T) {
	gotSpec := contractSpec(answersType, sellerType)
	gotHash := contractHash(answersType, sellerType)
	if gotHash != Contract {
		t.Fatalf("contractHash(answersType, sellerType) = %s, Contract = %s", gotHash, Contract)
	}

	validLock := formatContractLock(gotHash, gotSpec)
	if err := checkContractLock(validLock, gotHash, gotSpec); err != nil {
		t.Fatalf("expected valid lock to pass, got: %v", err)
	}

	t.Run("mutated contract hash", func(t *testing.T) {
		badHash := strings.Repeat("0", 64)
		mutated := strings.Replace(validLock, "contract="+gotHash, "contract="+badHash, 1)
		err := checkContractLock(mutated, gotHash, gotSpec)
		if err == nil {
			t.Fatal("expected error for mutated contract= hash")
		}
		msg := err.Error()
		if !strings.Contains(msg, badHash) || !strings.Contains(msg, gotHash) {
			t.Fatalf("expected both hashes in error, got:\n%s", msg)
		}
	})

	t.Run("added method", func(t *testing.T) {
		newSpec := gotSpec + "ExtraMethod\n->\n0 interface error\n"
		newHash := sha256Hex(newSpec)
		err := checkContractLock(validLock, newHash, newSpec)
		if err == nil {
			t.Fatal("expected error for added method")
		}
		msg := err.Error()
		for _, want := range []string{"ExtraMethod", "nonAnswerSentinels", "UPDATE_HANDOFF_CONTRACT_LOCK=1", gotHash, newHash} {
			if !strings.Contains(msg, want) {
				t.Errorf("error missing %q:\n%s", want, msg)
			}
		}
	})

	t.Run("modified struct field", func(t *testing.T) {
		if !strings.Contains(gotSpec, `.RequestID `) {
			t.Fatal("expected .RequestID field in contract spec")
		}
		newSpec := strings.Replace(gotSpec, `.RequestID `, `.RequestIDMutated `, 1)
		newHash := sha256Hex(newSpec)
		err := checkContractLock(validLock, newHash, newSpec)
		if err == nil {
			t.Fatal("expected error for modified struct field")
		}
		if !strings.Contains(err.Error(), "RequestIDMutated") {
			t.Fatalf("expected mutated field in diff, got:\n%s", err.Error())
		}
	})

	t.Run("added sentinel", func(t *testing.T) {
		lines := strings.Split(strings.TrimSuffix(gotSpec, "\n"), "\n")
		lines[len(lines)-1] = strings.TrimSuffix(lines[len(lines)-1], "]") + " synthetic_sentinel]"
		newSpec := strings.Join(lines, "\n") + "\n"
		newHash := sha256Hex(newSpec)
		err := checkContractLock(validLock, newHash, newSpec)
		if err == nil {
			t.Fatal("expected error for added sentinel")
		}
		msg := err.Error()
		if !strings.Contains(msg, "synthetic_sentinel") || !strings.Contains(msg, "nonAnswerSentinels") {
			t.Fatalf("expected sentinel and nonAnswerSentinels guidance in error, got:\n%s", msg)
		}
	})

	t.Run("corrupted hash vs spec mismatch", func(t *testing.T) {
		corruptedSpec := gotSpec + "corrupted line\n"
		corruptedLock := formatContractLock(gotHash, corruptedSpec)
		err := checkContractLock(corruptedLock, gotHash, gotSpec)
		if err == nil {
			t.Fatal("expected error for contract= vs sha256(spec) mismatch")
		}
		msg := err.Error()
		if !strings.Contains(msg, "corrupted lock file") || !strings.Contains(msg, sha256Hex(corruptedSpec)) {
			t.Fatalf("expected corruption diagnostic in error, got:\n%s", msg)
		}
	})

	t.Run("malformed header", func(t *testing.T) {
		if err := checkContractLock("contract="+gotHash+"\n"+gotSpec, gotHash, gotSpec); err == nil {
			t.Fatal("expected error for missing delimiter")
		}
		if err := checkContractLock("# comment\n---\n"+gotSpec, gotHash, gotSpec); err == nil {
			t.Fatal("expected error for missing contract= line")
		}
	})
}

func TestGetAPIKeyResellerMetaFailsClosedAfterHandOver(t *testing.T) {
	db := openStore(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	if err := db.CreateAccount(ctx, storage.Account{
		AccountID: "acct_ho_meta", Status: "active", QuotaClass: "prepaid", ConcurrencyClass: "default", CreatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	hsum := sha256.Sum256([]byte("mp_std_ho"))
	if err := db.CreateAPIKey(ctx, storage.APIKey{
		KeyID: "key_ho_meta", AccountID: "acct_ho_meta", KeyHash: hsum[:], KeyHashPrefix: "mp_std_ho",
		Status: "active", CreatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	ho := New(db, NewClient("http://127.0.0.1:0", nil, oldOwner, database), Wait, SettleWait)
	hs := ho.Store(db)
	meta, err := hs.GetAPIKeyResellerMeta(ctx, "key_ho_meta")
	if err != nil || meta.KeyKind != storage.KeyKindStandard {
		t.Fatalf("local GetAPIKeyResellerMeta: meta=%+v err=%v", meta, err)
	}
	ho.HandOver()
	if _, err := hs.GetAPIKeyResellerMeta(ctx, "key_ho_meta"); !errors.Is(err, ErrHandedOver) {
		t.Fatalf("after HandOver: got %v want ErrHandedOver", err)
	}
}
