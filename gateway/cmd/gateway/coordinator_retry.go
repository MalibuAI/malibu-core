package main

import (
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/augstar/macprovider-gateway/internal/router"
)

// coordinatorRetryBudget bounds how long one coordinator call may spend
// waiting between retries of transport failures (an attempt that starts
// inside the budget may still take up to the connect timeout). It covers a fast coordinator restart (the
// zero-downtime deploy restarts the coordinator in place while gateway
// streams stay up) without turning a real outage into a long hang.
const coordinatorRetryBudget = 3 * time.Second

// coordinatorIdempotentPaths are POST endpoints whose server side is
// idempotent per request body, so a call that may already have been
// processed can be re-sent. /internal/routed-billing/close returns the
// persisted charge for a hold that is already closed;
// /internal/routed-billing/late-admit returns the stored hold for a hold_id
// it already recorded for the same request. ADMIT IS NOT HERE: a
// replayed admit fails closed with a hold conflict, so admit (like every
// other call) is retried only when the request provably never reached the
// coordinator (dial failure).
var coordinatorIdempotentPaths = map[string]bool{
	"/internal/routed-billing/close":      true,
	"/internal/routed-billing/late-admit": true,
}

// coordinatorRetryTransport retries coordinator-bound requests on transport
// failures within coordinatorRetryBudget:
//
//   - connection never established (dial error / connection refused): any
//     request — nothing reached the coordinator;
//   - connection broken before a response (EOF / reset): only GET/HEAD/
//     OPTIONS and coordinatorIdempotentPaths.
//
// Requests to any other host (router-backend upstreams, public feeds) and
// any request that already has a response are passed through untouched; a
// response, whatever its status, is never retried here.
//
// With fastFailAdmitWhenDown (routed offline admit on), once one call has
// used its whole budget on dial failures the coordinator is marked down: a
// routed admit then gets a single attempt until any call connects again, so
// every request of a longer outage reaches offline admit at once instead
// of after the full budget. Other calls keep the budget; a restart shorter
// than the budget is still ridden through by the calls that started first.
type coordinatorRetryTransport struct {
	base   http.RoundTripper
	hosts  map[string]bool
	budget time.Duration
	now    func() time.Time
	sleep  func(<-chan struct{}, time.Duration) bool

	fastFailAdmitWhenDown bool
	// connected counts calls that reached the coordinator; downAt is
	// connected+1 as seen by the call that spent its budget, so the
	// coordinator is down only until (and unless) any call connects.
	connected atomic.Uint64
	downAt    atomic.Uint64
}

// coordinatorRoutedAdmitPath is the one call with an offline fallback.
const coordinatorRoutedAdmitPath = "/internal/routed-billing/admit"

func newCoordinatorRetryTransport(base http.RoundTripper, coordinatorURLs ...string) *coordinatorRetryTransport {
	hosts := make(map[string]bool)
	for _, raw := range coordinatorURLs {
		if u, err := url.Parse(strings.TrimSpace(raw)); err == nil && u.Host != "" {
			hosts[strings.ToLower(u.Host)] = true
		}
	}
	return &coordinatorRetryTransport{
		base:   base,
		hosts:  hosts,
		budget: coordinatorRetryBudget,
		now:    time.Now,
		sleep:  sleepOrDone,
	}
}

// sleepOrDone waits d, returning false if done closes first.
func sleepOrDone(done <-chan struct{}, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-done:
		return false
	case <-timer.C:
		return true
	}
}

func (t *coordinatorRetryTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if !t.hosts[strings.ToLower(req.URL.Host)] {
		return t.base.RoundTrip(req)
	}
	deadline := t.now().Add(t.budget)
	backoff := 100 * time.Millisecond
	current := req
	connectedAtStart := t.connected.Load()
	singleAttempt := t.fastFailAdmitWhenDown && t.isDown() && req.URL.Path == coordinatorRoutedAdmitPath
	for {
		resp, err := t.base.RoundTrip(current)
		if err == nil {
			t.connected.Add(1)
			return resp, nil
		}
		if !coordinatorRetryable(req, err) || req.Context().Err() != nil || singleAttempt {
			return resp, err
		}
		if t.now().Add(backoff).After(deadline) {
			if coordinatorNeverConnected(err) {
				// Keep the newest mark: an older call must not clear it.
				for v := connectedAtStart + 1; ; {
					cur := t.downAt.Load()
					if v <= cur || t.downAt.CompareAndSwap(cur, v) {
						break
					}
				}
			}
			return resp, err
		}
		next := req.Clone(req.Context())
		if req.Body != nil && req.Body != http.NoBody {
			if req.GetBody == nil {
				return resp, err
			}
			body, bodyErr := req.GetBody()
			if bodyErr != nil {
				return resp, err
			}
			next.Body = body
		}
		if !t.sleep(req.Context().Done(), backoff) {
			if next.Body != nil {
				_ = next.Body.Close()
			}
			return resp, err
		}
		current = next
		if backoff *= 2; backoff > time.Second {
			backoff = time.Second
		}
	}
}

func coordinatorRetryable(req *http.Request, err error) bool {
	if coordinatorNeverConnected(err) {
		return true
	}
	if !coordinatorConnectionBroken(err) {
		return false
	}
	switch req.Method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return true
	}
	return coordinatorIdempotentPaths[req.URL.Path]
}

// coordinatorNeverConnected reports a failure before any byte of the request
// could reach the coordinator on THIS attempt. One caveat: net/http may itself
// re-send a request it considers replayable (GET, or a POST carrying an
// Idempotency-Key, which buyer chat completions forward) after a first send on
// a reused connection; if that internal re-dial fails we see a dial error and
// send again. That is safe only because such requests are idempotent at the
// coordinator (GET, or Idempotency-Key dedupe). Routed-billing admit carries
// no Idempotency-Key, so net/http never re-sends it and this classification
// holds for it.
func coordinatorNeverConnected(err error) bool {
	return router.CoordinatorDialFailed(err)
}

// coordinatorConnectionBroken reports a connection lost before a response:
// the request may or may not have been processed. net/http reports a
// keep-alive connection the server closed while the request was being
// assigned to it as an unexported, unwrapped "server closed idle connection"
// error; it is just as ambiguous, so it is classified here by its text.
func coordinatorConnectionBroken(err error) bool {
	return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE) ||
		strings.Contains(err.Error(), "server closed idle connection")
}

func (t *coordinatorRetryTransport) isDown() bool {
	return t.downAt.Load() == t.connected.Load()+1
}
