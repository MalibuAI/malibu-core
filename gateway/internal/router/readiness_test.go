package router

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/storage/sqlite"
)

func newReadinessHarness(t *testing.T, mutate func(*config.Config), opts ...Option) (http.Handler, *Server) {
	t.Helper()
	var srv *Server
	opts = append(opts, func(s *Server) { srv = s })
	h, _, _, _ := newTestHarnessConfig(t, fakeOAuth{}, mutate, opts...)
	if srv == nil {
		t.Fatal("server not captured")
	}
	return h, srv
}

func readyzStatus(t *testing.T, h http.Handler, method string) (int, string) {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(method, "/readyz", nil))
	if method != http.MethodGet {
		return rec.Code, rec.Body.String()
	}
	var body struct {
		Status string `json:"status"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("/readyz body %q: %v", rec.Body.String(), err)
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("/readyz Cache-Control=%q want no-store", got)
	}
	return rec.Code, body.Status
}

func TestReadyzFlipsToDrainingAndStays(t *testing.T) {
	h, srv := newReadinessHarness(t, nil)
	if code, status := readyzStatus(t, h, http.MethodGet); code != http.StatusOK || status != "ready" {
		t.Fatalf("before drain: %d %q, want 200 ready", code, status)
	}
	// The real server drops a HEAD body; the recorder does not, so only the
	// status is checked here.
	if code, _ := readyzStatus(t, h, http.MethodHead); code != http.StatusOK {
		t.Fatalf("HEAD before drain: %d, want 200", code)
	}
	if code, _ := readyzStatus(t, h, http.MethodPost); code != http.StatusMethodNotAllowed {
		t.Fatalf("POST: %d, want 405", code)
	}
	if srv.NotReady() {
		t.Fatal("not ready before MarkNotReady")
	}
	srv.MarkNotReady()
	srv.MarkNotReady() // idempotent
	for i := 0; i < 2; i++ {
		if code, status := readyzStatus(t, h, http.MethodGet); code != http.StatusServiceUnavailable || status != "draining" {
			t.Fatalf("after drain: %d %q, want 503 draining", code, status)
		}
	}
	if code, _ := readyzStatus(t, h, http.MethodHead); code != http.StatusServiceUnavailable {
		t.Fatalf("HEAD after drain: %d, want 503", code)
	}
	// Liveness is unaffected: a draining gateway is alive and still serving.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("/healthz while draining: %d %s", rec.Code, rec.Body.String())
	}
}

// A paused or held gateway is still up: readiness must not report it gone,
// or a health gate would move (or, with every instance paused, fail open)
// traffic for an operator pause.
func TestReadyzIgnoresKillSwitchAndBuyerHold(t *testing.T) {
	h, _ := newReadinessHarness(t, func(cfg *config.Config) { cfg.KillSwitch.AllPublicAPI = true })
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/models", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("kill switch not active in harness: /v1/models %d", rec.Code)
	}
	if code, status := readyzStatus(t, h, http.MethodGet); code != http.StatusOK || status != "ready" {
		t.Fatalf("kill switch on: /readyz %d %q, want 200 ready", code, status)
	}

	h, _ = newReadinessHarness(t, nil, WithBuyerHoldAtStart(true))
	if code, status := readyzStatus(t, h, http.MethodGet); code != http.StatusOK || status != "ready" {
		t.Fatalf("buyer hold on: /readyz %d %q, want 200 ready", code, status)
	}
}

func TestNilServerMarkNotReadyIsSafe(t *testing.T) {
	var s *Server
	s.MarkNotReady()
	if s.NotReady() {
		t.Fatal("nil server reports draining")
	}
}

// pingCountingReadStore records readiness pings on the read-only handle and
// can fail them.
type pingCountingReadStore struct {
	*sqlite.Store
	pings atomic.Int64
	fail  atomic.Bool
}

func (p *pingCountingReadStore) Ping(ctx context.Context) error {
	p.pings.Add(1)
	if p.fail.Load() {
		return errors.New("read pool down")
	}
	return p.Store.Ping(ctx)
}

// /readyz pings the read-only pool, not the single writer connection, and
// reports "unavailable" when that ping fails.
func TestReadyzPingsReadPool(t *testing.T) {
	var ro *pingCountingReadStore
	h, _ := newReadinessHarness(t, nil, func(s *Server) {
		readOnly, err := sqlite.OpenReadOnly(context.Background(), s.cfg.Storage.DBPath)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = readOnly.Close() })
		ro = &pingCountingReadStore{Store: readOnly}
		s.readOnlyStore = ro
	})
	if code, status := readyzStatus(t, h, http.MethodGet); code != http.StatusOK || status != "ready" {
		t.Fatalf("ready: %d %q", code, status)
	}
	if ro.pings.Load() != 1 {
		t.Fatalf("read pool pings=%d, want 1", ro.pings.Load())
	}
	ro.fail.Store(true)
	if code, status := readyzStatus(t, h, http.MethodGet); code != http.StatusServiceUnavailable || status != "unavailable" {
		t.Fatalf("read pool down: %d %q, want 503 unavailable", code, status)
	}
}
