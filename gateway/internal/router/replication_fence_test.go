package router

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
)

func TestReplicationFenceAuthAndRole(t *testing.T) {
	h, _ := newReadinessHarness(t, func(cfg *config.Config) {
		cfg.Coordinator.OperatorKey = "op_secret"
	})

	// Unauthorized calls get 401.
	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, "/admin/replication/status"},
		{http.MethodPost, "/admin/replication/fence"},
		{http.MethodPost, "/admin/replication/unfence"},
	} {
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, httptest.NewRequest(tc.method, tc.path, nil))
		if rr.Code != http.StatusUnauthorized {
			t.Fatalf("%s %s without auth = %d, want 401", tc.method, tc.path, rr.Code)
		}
	}

	// Non-primary rejects fence/unfence with 409; status reports role=off.
	for _, path := range []string{"/admin/replication/fence", "/admin/replication/unfence"} {
		req := httptest.NewRequest(http.MethodPost, path, nil)
		req.Header.Set("Authorization", "Bearer op_secret")
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		if rr.Code != http.StatusConflict {
			t.Fatalf("%s on role=off = %d, want 409", path, rr.Code)
		}
	}
	req := httptest.NewRequest(http.MethodGet, "/admin/replication/status", nil)
	req.Header.Set("Authorization", "Bearer op_secret")
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rr.Code)
	}
	var st map[string]any
	if err := json.Unmarshal(rr.Body.Bytes(), &st); err != nil {
		t.Fatal(err)
	}
	if st["role"] != "off" || st["fenced"] != false {
		t.Fatalf("unexpected status payload: %+v", st)
	}
}

func TestReplicationFenceDrainsInFlightAndPreservesBuyerHold(t *testing.T) {
	var hookFenced atomic.Bool
	h, srv := newReadinessHarness(t, func(cfg *config.Config) {
		cfg.Coordinator.OperatorKey = "op_secret"
	}, WithReplicationFence(ReplicationFenceHooks{
		Role:      "primary",
		SetFenced: func(f bool) { hookFenced.Store(f) },
		Generations: func() map[string]string {
			return map[string]string{"gateway": "abcd1234/5"}
		},
	}))

	// Simulate an active buyer hold before fencing; unfence must preserve it.
	srv.buyerHold.mu.Lock()
	srv.buyerHold.active = true
	srv.buyerHold.mu.Unlock()

	// Enter an in-flight buyer request past the fence directly to test drain + timeout.
	leave, held := srv.enterReplicationFence(httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil))
	if held {
		t.Fatal("expected request admitted before fence")
	}
	if srv.InFlightBuyerRequests() != 1 {
		t.Fatalf("in_flight = %d, want 1", srv.InFlightBuyerRequests())
	}

	// Fence with 1s timeout while in-flight request is still running: returns 409 and STAYS fenced.
	fenceReq := httptest.NewRequest(http.MethodPost, "/admin/replication/fence", bytes.NewBufferString(`{"drain_timeout_seconds":1}`))
	fenceReq.Header.Set("Authorization", "Bearer op_secret")
	rr := httptest.NewRecorder()
	start := time.Now()
	h.ServeHTTP(rr, fenceReq)
	if rr.Code != http.StatusConflict {
		t.Fatalf("fence during in-flight = %d (%s), want 409", rr.Code, rr.Body.String())
	}
	if time.Since(start) < 900*time.Millisecond {
		t.Fatalf("fence timed out too fast (%v)", time.Since(start))
	}
	if !srv.ReplicationFenced() {
		t.Fatal("expected fence to stay active after drain timeout")
	}
	if hookFenced.Load() {
		t.Fatal("source SetFenced must not flip true while in-flight > 0")
	}

	// /readyz reports 503 fenced.
	rz := httptest.NewRecorder()
	h.ServeHTTP(rz, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if rz.Code != http.StatusServiceUnavailable {
		t.Fatalf("/readyz while fenced = %d, want 503", rz.Code)
	}
	var rzBody map[string]any
	_ = json.Unmarshal(rz.Body.Bytes(), &rzBody)
	if rzBody["status"] != "fenced" {
		t.Fatalf("expected readyz status=fenced, got %+v", rzBody)
	}

	// New buyer request is refused with 503 replication_fenced.
	if _, blocked := srv.enterReplicationFence(httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)); !blocked {
		t.Fatal("expected new buyer request blocked while fenced")
	}

	// Release in-flight request and retry fence: succeeds 200 and calls hook SetFenced(true).
	leave()
	fenceReq2 := httptest.NewRequest(http.MethodPost, "/admin/replication/fence", bytes.NewBufferString(`{"drain_timeout_seconds":2}`))
	fenceReq2.Header.Set("Authorization", "Bearer op_secret")
	rr2 := httptest.NewRecorder()
	h.ServeHTTP(rr2, fenceReq2)
	if rr2.Code != http.StatusOK || !hookFenced.Load() {
		t.Fatalf("expected fence 200 + hookFenced=true, got %d (%s) hook=%v", rr2.Code, rr2.Body.String(), hookFenced.Load())
	}

	// Unfence clears fence & hook, restores /readyz 200, and preserves buyerHold.
	unfenceReq := httptest.NewRequest(http.MethodPost, "/admin/replication/unfence", nil)
	unfenceReq.Header.Set("Authorization", "Bearer op_secret")
	rr3 := httptest.NewRecorder()
	h.ServeHTTP(rr3, unfenceReq)
	if rr3.Code != http.StatusOK || srv.ReplicationFenced() || hookFenced.Load() {
		t.Fatalf("expected unfence 200, got %d fenced=%v hook=%v", rr3.Code, srv.ReplicationFenced(), hookFenced.Load())
	}
	if !srv.buyerHoldActive() {
		t.Fatal("unfence must preserve independent buyerHold state")
	}
	rz2 := httptest.NewRecorder()
	h.ServeHTTP(rz2, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if rz2.Code != http.StatusOK {
		t.Fatalf("/readyz after unfence = %d, want 200", rz2.Code)
	}
}
