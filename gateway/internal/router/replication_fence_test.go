package router

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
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
	if st["role"] != "off" || st["fenced"] != false || st["drained"] != false {
		t.Fatalf("unexpected status payload: %+v", st)
	}
}

func TestReplicationFenceValidation(t *testing.T) {
	h, _ := newReadinessHarness(t, func(cfg *config.Config) {
		cfg.Coordinator.OperatorKey = "op_secret"
	}, WithReplicationFence(ReplicationFenceHooks{Role: "primary"}))

	for _, body := range []string{
		`{"drain_timeout_seconds":0}`,
		`{"drain_timeout_seconds":-1}`,
		`{"drain_timeout_seconds":301}`,
		`{"drain_timeout_seconds":10}{"extra":1}`,
		`{"unknown":true}`,
	} {
		req := httptest.NewRequest(http.MethodPost, "/admin/replication/fence", bytes.NewBufferString(body))
		req.Header.Set("Authorization", "Bearer op_secret")
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		if rr.Code != http.StatusBadRequest {
			t.Fatalf("body %s = %d (%s), want 400", body, rr.Code, rr.Body.String())
		}
	}
}

func TestReplicationFenceDrainsInFlightAndPreservesBuyerHold(t *testing.T) {
	var hookFenced atomic.Bool
	h, srv := newReadinessHarness(t, func(cfg *config.Config) {
		cfg.Coordinator.OperatorKey = "op_secret"
		cfg.Features.AnthropicMessagesEnabled = true
	}, WithReplicationFence(ReplicationFenceHooks{
		Role:      "primary",
		SetFenced: func(f bool) { hookFenced.Store(f) },
		Generations: func() map[string]string {
			return map[string]string{"gateway": "abcd1234/5"}
		},
	}))

	// Simulate an active buyer hold AFTER the middleware fence response checks;
	// unfence must preserve an independent buyerHold.

	// Enter an in-flight buyer request and a background writer pass.
	leave, held := srv.enterReplicationFence(httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil))
	if held {
		t.Fatal("expected request admitted before fence")
	}
	leaveBG, okBG := srv.EnterBackgroundWriter()
	if !okBG {
		t.Fatal("expected background writer admitted before fence")
	}
	if srv.InFlightBuyerRequests() != 1 || srv.BackgroundWritersInFlight() != 1 {
		t.Fatalf("in_flight=%d bg=%d, want 1/1", srv.InFlightBuyerRequests(), srv.BackgroundWritersInFlight())
	}

	// Fence with 1s timeout while in-flight request is still running: returns 409, STAYS fenced, drained=false.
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
	if !srv.ReplicationFenced() || srv.ReplicationFenceDrained() {
		t.Fatalf("expected fenced=true drained=false after timeout, got fenced=%v drained=%v", srv.ReplicationFenced(), srv.ReplicationFenceDrained())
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

	// Full middleware path returns 503 replication_fenced with retryable=true and Retry-After: 2.
	chatRR := httptest.NewRecorder()
	h.ServeHTTP(chatRR, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil))
	if chatRR.Code != http.StatusServiceUnavailable || chatRR.Header().Get("Retry-After") != "2" {
		t.Fatalf("buyer chat while fenced: code=%d retry-after=%q body=%s", chatRR.Code, chatRR.Header().Get("Retry-After"), chatRR.Body.String())
	}
	var errEnv struct {
		Error struct {
			Code      string `json:"code"`
			Retryable bool   `json:"retryable"`
		} `json:"error"`
	}
	if err := json.Unmarshal(chatRR.Body.Bytes(), &errEnv); err != nil {
		t.Fatal(err)
	}
	if errEnv.Error.Code != "replication_fenced" || !errEnv.Error.Retryable {
		t.Fatalf("unexpected error envelope: %+v", errEnv)
	}

	// Anthropic /v1/messages returns 503 replication_fenced.
	msgRR := httptest.NewRecorder()
	h.ServeHTTP(msgRR, httptest.NewRequest(http.MethodPost, "/v1/messages", nil))
	if msgRR.Code != http.StatusServiceUnavailable || msgRR.Header().Get("Retry-After") != "2" {
		t.Fatalf("anthropic messages while fenced: code=%d retry-after=%q body=%s", msgRR.Code, msgRR.Header().Get("Retry-After"), msgRR.Body.String())
	}

	// POST /v1/notifications/unsubscribe and mutating /admin/* are blocked while fenced.
	for _, tc := range []struct{ method, path string }{
		{http.MethodPost, "/v1/notifications/unsubscribe"},
		{http.MethodPost, "/admin/settlement/reconcile"},
	} {
		rec := httptest.NewRecorder()
		r := httptest.NewRequest(tc.method, tc.path, nil)
		r.Header.Set("Authorization", "Bearer op_secret")
		h.ServeHTTP(rec, r)
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("%s %s while fenced = %d, want 503", tc.method, tc.path, rec.Code)
		}
	}

	// Audit persistence disabled while fenced (even for /admin/* with spoofed header).
	auditReq := httptest.NewRequest(http.MethodGet, "/admin/replication/status", nil)
	auditReq.Header.Set("Authorization", "Bearer op_secret")
	if srv.shouldPersistInternalHeaderAudit(auditReq) {
		t.Fatal("shouldPersistInternalHeaderAudit must return false while fenced")
	}

	// Background writers are refused while fenced.
	if _, ok := srv.EnterBackgroundWriter(); ok {
		t.Fatal("EnterBackgroundWriter must refuse while fenced")
	}

	// Releasing buyer request alone is not enough while background writer is active.
	leave()
	fenceReqBG := httptest.NewRequest(http.MethodPost, "/admin/replication/fence", bytes.NewBufferString(`{"drain_timeout_seconds":1}`))
	fenceReqBG.Header.Set("Authorization", "Bearer op_secret")
	rrBG := httptest.NewRecorder()
	h.ServeHTTP(rrBG, fenceReqBG)
	if rrBG.Code != http.StatusConflict || srv.ReplicationFenceDrained() {
		t.Fatalf("expected fence blocked by background writer, got %d (%s)", rrBG.Code, rrBG.Body.String())
	}

	// Release background writer and retry fence: succeeds 200, drained=true, hook SetFenced(true).
	leaveBG()
	fenceReq2 := httptest.NewRequest(http.MethodPost, "/admin/replication/fence", bytes.NewBufferString(`{"drain_timeout_seconds":2}`))
	fenceReq2.Header.Set("Authorization", "Bearer op_secret")
	rr2 := httptest.NewRecorder()
	h.ServeHTTP(rr2, fenceReq2)
	if rr2.Code != http.StatusOK || !hookFenced.Load() || !srv.ReplicationFenceDrained() {
		t.Fatalf("expected fence 200 + drained=true + hookFenced=true, got %d (%s) hook=%v drained=%v",
			rr2.Code, rr2.Body.String(), hookFenced.Load(), srv.ReplicationFenceDrained())
	}

	// Unfence clears fence/drained/hook, restores /readyz 200, and preserves buyerHold.
	srv.buyerHold.mu.Lock()
	srv.buyerHold.active = true
	srv.buyerHold.mu.Unlock()
	unfenceReq := httptest.NewRequest(http.MethodPost, "/admin/replication/unfence", nil)
	unfenceReq.Header.Set("Authorization", "Bearer op_secret")
	rr3 := httptest.NewRecorder()
	h.ServeHTTP(rr3, unfenceReq)
	if rr3.Code != http.StatusOK || srv.ReplicationFenced() || srv.ReplicationFenceDrained() || hookFenced.Load() {
		t.Fatalf("expected unfence 200, got %d fenced=%v drained=%v hook=%v",
			rr3.Code, srv.ReplicationFenced(), srv.ReplicationFenceDrained(), hookFenced.Load())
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

func TestReplicationUnfenceAbortsActiveDrainImmediately(t *testing.T) {
	var hookFenced atomic.Bool
	h, srv := newReadinessHarness(t, func(cfg *config.Config) {
		cfg.Coordinator.OperatorKey = "op_secret"
	}, WithReplicationFence(ReplicationFenceHooks{
		Role:      "primary",
		SetFenced: func(f bool) { hookFenced.Store(f) },
	}))

	leave, held := srv.enterReplicationFence(httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil))
	if held {
		t.Fatal("expected request admitted")
	}
	defer leave()

	fenceDone := make(chan int, 1)
	go func() {
		req := httptest.NewRequest(http.MethodPost, "/admin/replication/fence", bytes.NewBufferString(`{"drain_timeout_seconds":30}`))
		req.Header.Set("Authorization", "Bearer op_secret")
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		fenceDone <- rr.Code
	}()

	deadline := time.Now().Add(2 * time.Second)
	for !srv.ReplicationFenced() && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if !srv.ReplicationFenced() {
		t.Fatal("fence never activated")
	}

	start := time.Now()
	unfenceReq := httptest.NewRequest(http.MethodPost, "/admin/replication/unfence", nil)
	unfenceReq.Header.Set("Authorization", "Bearer op_secret")
	unfenceRR := httptest.NewRecorder()
	h.ServeHTTP(unfenceRR, unfenceReq)
	if unfenceRR.Code != http.StatusOK {
		t.Fatalf("unfence during active drain = %d (%s), want 200", unfenceRR.Code, unfenceRR.Body.String())
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("unfence blocked behind drain for %v", elapsed)
	}

	select {
	case code := <-fenceDone:
		if code != http.StatusConflict {
			t.Fatalf("aborted fence returned %d, want 409", code)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("fence handler did not exit promptly after unfence")
	}
	if srv.ReplicationFenced() || srv.ReplicationFenceDrained() || hookFenced.Load() {
		t.Fatalf("unexpected fence state after abort: fenced=%v drained=%v hook=%v",
			srv.ReplicationFenced(), srv.ReplicationFenceDrained(), hookFenced.Load())
	}

	// Flushing unstarted telemetry / seller queues is a clean no-op.
	if err := srv.FlushDemandTelemetry(context.Background()); err != nil {
		t.Fatalf("FlushDemandTelemetry failed: %v", err)
	}
	if err := srv.FlushSellerRouting(context.Background()); err != nil {
		t.Fatalf("FlushSellerRouting failed: %v", err)
	}

	// FlushSellerRouting still drains even when kill_switch.seller_marketplace_off is true.
	srv.mu.Lock()
	srv.cfg.KillSwitch.SellerMarketplaceOff = true
	srv.mu.Unlock()
	if err := srv.FlushSellerRouting(context.Background()); err != nil {
		t.Fatalf("FlushSellerRouting with kill switch failed: %v", err)
	}

	// pruneDemandTelemetryRetention is skipped cleanly while fenced.
	srv.SetReplicationFenced(true)
	srv.pruneDemandTelemetryRetention(context.Background(), time.Second)
	srv.SetReplicationFenced(false)
}

func TestReplicationDemoteResetGuardrailsAndIdempotency(t *testing.T) {
	var demoteCalls atomic.Int32
	var shutdownCalls atomic.Int32
	h, srv := newReadinessHarness(t, func(cfg *config.Config) {
		cfg.Coordinator.OperatorKey = "op_secret"
	}, WithReplicationFence(ReplicationFenceHooks{
		Role: "primary",
		Generations: func() map[string]string {
			return map[string]string{"gateway": "abcd1234/5", "seller": "ef001122/3"}
		},
		DemoteReset: func(ctx context.Context) ([]string, error) {
			demoteCalls.Add(1)
			return []string{"/var/lib/malibu-gateway/gateway.db"}, nil
		},
		TriggerShutdown: func() {
			shutdownCalls.Add(1)
		},
	}))

	post := func(path, auth, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewBufferString(body))
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		return rr
	}

	validBody := `{"confirm":"reset-fenced-primary","expected_generations":{"gateway":"abcd1234/5","seller":"ef001122/3"}}`
	if rr := post("/admin/replication/demote-reset", "", validBody); rr.Code != http.StatusUnauthorized {
		t.Fatalf("no auth = %d, want 401", rr.Code)
	}
	if rr := post("/admin/replication/demote-reset", "Bearer op_secret", `{"confirm":"wrong","expected_generations":{"gateway":"abcd1234/5"}}`); rr.Code != http.StatusBadRequest {
		t.Fatalf("bad confirm = %d, want 400", rr.Code)
	}
	if rr := post("/admin/replication/demote-reset", "Bearer op_secret", validBody); rr.Code != http.StatusConflict {
		t.Fatalf("unfenced demote = %d, want 409", rr.Code)
	}

	// Fence + drain cleanly first.
	if rr := post("/admin/replication/fence", "Bearer op_secret", `{"drain_timeout_seconds":2}`); rr.Code != http.StatusOK {
		t.Fatalf("fence = %d (%s), want 200", rr.Code, rr.Body.String())
	}
	// Generation mismatch refused.
	if rr := post("/admin/replication/demote-reset", "Bearer op_secret", `{"confirm":"reset-fenced-primary","expected_generations":{"gateway":"abcd1234/4","seller":"ef001122/3"}}`); rr.Code != http.StatusConflict {
		t.Fatalf("gen mismatch = %d, want 409", rr.Code)
	}
	// Exact match succeeds and triggers shutdown.
	rr := post("/admin/replication/demote-reset", "Bearer op_secret", validBody)
	if rr.Code != http.StatusOK {
		t.Fatalf("demote-reset = %d (%s), want 200", rr.Code, rr.Body.String())
	}
	if demoteCalls.Load() != 1 {
		t.Fatalf("demoteCalls = %d, want 1", demoteCalls.Load())
	}
	// Idempotent retry with mismatched generations fails with 409.
	if rr := post("/admin/replication/demote-reset", "Bearer op_secret", `{"confirm":"reset-fenced-primary","expected_generations":{"gateway":"abcd1234/9","seller":"ef001122/3"}}`); rr.Code != http.StatusConflict {
		t.Fatalf("idempotent retry mismatch = %d, want 409", rr.Code)
	}
	// Idempotent retry returns 200 without calling hook again.
	rr2 := post("/admin/replication/demote-reset", "Bearer op_secret", validBody)
	if rr2.Code != http.StatusOK || !bytes.Contains(rr2.Body.Bytes(), []byte(`"already_demoted":true`)) {
		t.Fatalf("idempotent retry = %d (%s), want 200 already_demoted", rr2.Code, rr2.Body.String())
	}
	if demoteCalls.Load() != 1 {
		t.Fatalf("demoteCalls after retry = %d, want 1", demoteCalls.Load())
	}
	// Unfence and fence are permanently refused after demote.
	if rr := post("/admin/replication/unfence", "Bearer op_secret", `{}`); rr.Code != http.StatusConflict {
		t.Fatalf("unfence after demote = %d, want 409", rr.Code)
	}
	if rr := post("/admin/replication/fence", "Bearer op_secret", `{}`); rr.Code != http.StatusConflict {
		t.Fatalf("fence after demote = %d, want 409", rr.Code)
	}
	if !srv.NotReady() {
		t.Fatal("demote-reset must mark server not ready")
	}
	deadline := time.Now().Add(time.Second)
	for shutdownCalls.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if shutdownCalls.Load() != 1 {
		t.Fatalf("shutdownCalls = %d, want 1", shutdownCalls.Load())
	}
}

func TestReplicationDemoteResetRetryAfterTransientError(t *testing.T) {
	var attempts atomic.Int32
	h, _ := newReadinessHarness(t, func(cfg *config.Config) {
		cfg.Coordinator.OperatorKey = "op_secret"
	}, WithReplicationFence(ReplicationFenceHooks{
		Role: "primary",
		Generations: func() map[string]string {
			return map[string]string{"gateway": "abcd1234/5"}
		},
		DemoteReset: func(ctx context.Context) ([]string, error) {
			if attempts.Add(1) == 1 {
				return nil, context.DeadlineExceeded
			}
			return []string{"/var/lib/malibu-gateway/gateway.db"}, nil
		},
	}))
	post := func(path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewBufferString(body))
		req.Header.Set("Authorization", "Bearer op_secret")
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		return rr
	}
	if rr := post("/admin/replication/fence", `{"drain_timeout_seconds":2}`); rr.Code != http.StatusOK {
		t.Fatalf("fence = %d", rr.Code)
	}
	body := `{"confirm":"reset-fenced-primary","expected_generations":{"gateway":"abcd1234/5"}}`
	if rr := post("/admin/replication/demote-reset", body); rr.Code != http.StatusInternalServerError {
		t.Fatalf("first attempt = %d, want 500", rr.Code)
	}
	// Unfence must remain permanently blocked after partial/failed demote.
	if rr := post("/admin/replication/unfence", `{}`); rr.Code != http.StatusConflict {
		t.Fatalf("unfence after failed demote = %d, want 409", rr.Code)
	}
	// Retry with mismatched generations must be rejected.
	if rr := post("/admin/replication/demote-reset", `{"confirm":"reset-fenced-primary","expected_generations":{"gateway":"abcd1234/6"}}`); rr.Code != http.StatusConflict {
		t.Fatalf("mismatched retry = %d, want 409", rr.Code)
	}
	// Retry with exact same generations succeeds.
	if rr := post("/admin/replication/demote-reset", body); rr.Code != http.StatusOK {
		t.Fatalf("second attempt = %d (%s), want 200", rr.Code, rr.Body.String())
	}
	if attempts.Load() != 2 {
		t.Fatalf("attempts = %d, want 2", attempts.Load())
	}
}

// TestReplicationFencePreparesBeforeFencing: BeforeFence runs while the primary
// still serves. If it fails, or the primary is unfenced meanwhile, nothing is
// fenced; a retry on a fenced primary does not run it again.
func TestReplicationFencePreparesBeforeFencing(t *testing.T) {
	var srv *Server
	var calls int
	var prepare func() error
	h, s := newReadinessHarness(t, func(cfg *config.Config) {
		cfg.Coordinator.OperatorKey = "op_secret"
	}, WithReplicationFence(ReplicationFenceHooks{
		Role: "primary",
		BeforeFence: func(_ context.Context, skip bool) ([]string, error) {
			if skip {
				return []string{"gateway: not tracked"}, nil
			}
			calls++
			if srv.ReplicationFenced() {
				t.Error("fenced while preparing")
			}
			return nil, prepare()
		},
	}))
	srv = s
	body := ""
	fence := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/admin/replication/fence", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer op_secret")
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		return rr
	}
	prepare = func() error { return errors.New("no hash") }
	if rr := fence(); rr.Code != http.StatusConflict || !strings.Contains(rr.Body.String(), "replication_fence_prepare_failed") || srv.ReplicationFenced() {
		t.Fatalf("failed preparation: %d %s, fenced=%v", rr.Code, rr.Body.String(), srv.ReplicationFenced())
	}
	prepare = func() error { srv.SetReplicationFenced(false); return nil }
	if rr := fence(); rr.Code != http.StatusConflict || srv.ReplicationFenced() {
		t.Fatalf("unfenced while preparing: %d %s, fenced=%v", rr.Code, rr.Body.String(), srv.ReplicationFenced())
	}
	prepare = func() error { return nil }
	body = `{"prepare_only":true}`
	if rr := fence(); rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), `"prepared":true`) || srv.ReplicationFenced() || calls != 3 {
		t.Fatalf("prepare only: %d %s, fenced=%v, prepared %d times", rr.Code, rr.Body.String(), srv.ReplicationFenced(), calls)
	}
	body = `{"prepare_only":true,"skip_full_hash":true}`
	if rr := fence(); rr.Code != http.StatusOK || srv.ReplicationFenced() || calls != 3 || !strings.Contains(rr.Body.String(), "not tracked") {
		t.Fatalf("prepare without a hash: %d %s, prepared %d times", rr.Code, rr.Body.String(), calls)
	}
	body = ""
	for i := 0; i < 2; i++ {
		if rr := fence(); rr.Code != http.StatusOK || !srv.ReplicationFenceDrained() {
			t.Fatalf("fence %d: %d %s", i, rr.Code, rr.Body.String())
		}
	}
	if calls != 4 {
		t.Fatalf("prepared %d times, want 4", calls)
	}
	body = `{"prepare_only":true}`
	if rr := fence(); rr.Code != http.StatusConflict || !srv.ReplicationFenceDrained() {
		t.Fatalf("prepare while fenced: %d %s", rr.Code, rr.Body.String())
	}
	srv.SetReplicationFenced(false)
	body = `{"skip_full_hash":true}`
	if rr := fence(); rr.Code != http.StatusOK || calls != 4 || !strings.Contains(rr.Body.String(), `"warnings":["gateway: not tracked"]`) {
		t.Fatalf("skipped preparation: %d %s, prepared %d times", rr.Code, rr.Body.String(), calls)
	}
}
