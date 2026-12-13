package router

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
)

func TestFunnelMetricsBoundedLabelsAndAccessControl(t *testing.T) {
	m := newFunnelRejectMetrics()
	m.record(http.StatusNotFound, "model_not_found", "Secret-Custom/Model-v99?token=abc")
	// Plain non-catalog model strings (without special characters) must still map to
	// unknown_model_id via sanitizeDemandModelID and never leak into metrics labels.
	m.record(http.StatusNotFound, "model_not_found", "attacker-model-name")
	m.record(http.StatusNotFound, "model_not_found", "custom-user-model-123")
	m.record(http.StatusPaymentRequired, "insufficient_balance", "zai-org/glm-5.3-flash")
	// Mixed-case/prefix permutations of a known model MUST collapse into one canonical label.
	m.record(http.StatusPaymentRequired, "insufficient_balance", "zAi-OrG/gLm-5.3-fLaSh")
	m.record(http.StatusPaymentRequired, "insufficient_balance", "MaLiBu/zAi-OrG/gLm-5.3-fLaSh-FrEe")
	m.record(http.StatusTooManyRequests, "quota_exhausted", "")
	m.record(http.StatusTooManyRequests, "unexpected_arbitrary_code", "bad\nmodel")
	m.record(http.StatusBadRequest, "invalid_request", "gpt-6.2-astra") // Ignored (not 402/404/429).

	out := m.prometheus()
	if !strings.Contains(out, "do not sum counts across services") {
		t.Fatalf("missing edge superset HELP note in:\n%s", out)
	}
	if strings.Contains(out, "Secret-Custom") || strings.Contains(out, "attacker-model-name") || strings.Contains(out, "custom-user-model-123") || strings.Contains(out, "unexpected_arbitrary_code") || strings.Contains(out, "invalid_request") || strings.Contains(out, "zAi-OrG") || strings.Contains(out, "MaLiBu/") {
		t.Fatalf("unvetted or uncanonicalized value leaked into prometheus metrics:\n%s", out)
	}
	for _, want := range []string{
		`gateway_buyer_funnel_rejections_total{status="402",code="insufficient_balance",model_category="glm-5.3-flash"} 3`,
		`gateway_buyer_funnel_rejections_total{status="404",code="model_not_found",model_category="unknown_model_id"} 2`,
		`gateway_buyer_funnel_rejections_total{status="404",code="model_not_found",model_category="invalid_model_id"} 1`,
		`gateway_buyer_funnel_rejections_total{status="429",code="other",model_category="invalid_model_id"} 1`,
		`gateway_buyer_funnel_rejections_total{status="429",code="quota_exhausted",model_category="none"} 1`,
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing metric line %q in:\n%s", want, out)
		}
	}

	// Cardinality cap prevents unbounded map growth strictly <= maxFunnelMetricsEntries.
	capped := newFunnelRejectMetrics()
	for i := range maxFunnelMetricsEntries + 5 {
		capped.mu.Lock()
		if len(capped.counts) < maxFunnelPrimaryEntries {
			capped.counts[[3]string{"404", "model_not_found", fmt.Sprintf("synthetic-%d", i)}] = 1
		}
		capped.mu.Unlock()
		if i >= maxFunnelPrimaryEntries {
			capped.record(http.StatusNotFound, "model_not_found", fmt.Sprintf("synthetic-%d", i))
		}
	}
	// Additional non-registry attacker strings also collapse strictly without adding series.
	for _, atk := range []string{"evil/custom-1", "gpt-99-unlisted", "tenant-secret"} {
		capped.record(http.StatusNotFound, "model_not_found", atk)
	}
	capped.mu.Lock()
	totalSeries := len(capped.counts)
	overCapVal := capped.counts[[3]string{"404", "other", "other"}]
	capped.mu.Unlock()
	if totalSeries > maxFunnelMetricsEntries {
		t.Fatalf("series count %d exceeded hard cap %d", totalSeries, maxFunnelMetricsEntries)
	}
	if overCapVal != 11 {
		t.Fatalf("expected 11 overflow events in [404, other, other], got %d", overCapVal)
	}

	// /metrics endpoint gates funnel metrics behind privacyMetricsAllowed (loopback or operator key).
	coordSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/internal/prepaid/balance":
			writeJSON(w, http.StatusOK, map[string]any{"paid": "0.000000", "available": "0.000000"})
		default:
			writeJSON(w, http.StatusNotFound, map[string]any{"error": map[string]any{"type": "invalid_request_error", "code": "model_not_found", "message": "not found"}})
		}
	}))
	defer coordSrv.Close()

	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
		c.Coordinator.BuyerURL = coordSrv.URL
		c.Coordinator.OperatorKey = "op-secret"
		c.Quotas.AccountDailyTokens = 10
	})
	key := createAccountAndKey(t, store, cfg, "acct_metrics_test")
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"zai-org/glm-5.3-flash-uncensored","messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("status=%d body=%s, want 429", rec.Code, rec.Body.String())
	}

	// Forwarded request without operator key must NOT see funnel metrics.
	proxyScrape := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	proxyScrape.Header.Set("X-Forwarded-For", "198.51.100.1")
	proxyRec := httptest.NewRecorder()
	h.ServeHTTP(proxyRec, proxyScrape)
	if strings.Contains(proxyRec.Body.String(), "gateway_buyer_funnel_rejections_total") {
		t.Fatalf("forwarded unauthenticated /metrics exposed funnel counter:\n%s", proxyRec.Body.String())
	}

	// Authorized operator scrape sees exact count.
	opScrape := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	opScrape.Header.Set("Authorization", "Bearer op-secret")
	opScrape.Header.Set("X-Forwarded-For", "198.51.100.1")
	opRec := httptest.NewRecorder()
	h.ServeHTTP(opRec, opScrape)
	if !strings.Contains(opRec.Body.String(), `gateway_buyer_funnel_rejections_total{status="429",code="quota_exhausted",model_category="glm-5.3-flash-uncensored"} 1`) {
		t.Fatalf("operator /metrics missing expected funnel count:\n%s", opRec.Body.String())
	}

	// Media image/video 404 rejections increment gateway_buyer_funnel_rejections_total cleanly once.
	imgReq := httptest.NewRequest(http.MethodPost, "/v1/images/generations", strings.NewReader(`{"model":"unknown-img-model"}`))
	imgReq.Header.Set("Authorization", "Bearer "+key)
	imgRec := httptest.NewRecorder()
	h.ServeHTTP(imgRec, imgReq)
	if imgRec.Code != http.StatusNotFound {
		t.Fatalf("image 404 expected, got %d", imgRec.Code)
	}
	opScrape2 := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	opScrape2.Header.Set("Authorization", "Bearer op-secret")
	opRec2 := httptest.NewRecorder()
	h.ServeHTTP(opRec2, opScrape2)
	for _, want := range []string{
		`gateway_buyer_funnel_rejections_total{status="429",code="quota_exhausted",model_category="glm-5.3-flash-uncensored"} 1`,
		`gateway_buyer_funnel_rejections_total{status="404",code="image_model_not_found",model_category="none"} 1`,
	} {
		if !strings.Contains(opRec2.Body.String(), want) {
			t.Fatalf("operator /metrics missing expected count=1 line %q:\n%s", want, opRec2.Body.String())
		}
	}
}

func TestFlushDemandTelemetryRecordsFunnelOnce(t *testing.T) {
	srv := &Server{funnelMetrics: newFunnelRejectMetrics(), now: time.Now}
	state := newDemandTelemetryState(time.Now().UTC(), "req-funnel-once")
	state.setFunnelRequestedModel("zai-org/glm-5.3-flash-uncensored")
	state.markGatewayFailure(http.StatusTooManyRequests, "quota_exhausted")
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	srv.flushDemandTelemetry(req, nil, http.StatusTooManyRequests)
	srv.flushDemandTelemetry(req, nil, http.StatusTooManyRequests)
	// Non-funnel intermediate status (503) must NOT arm funnelRecorded.
	srv.flushDemandTelemetry(req, state, http.StatusServiceUnavailable)
	srv.flushDemandTelemetry(req, state, http.StatusTooManyRequests)
	srv.flushDemandTelemetry(req, state, http.StatusTooManyRequests)
	// Spillover reset does NOT re-arm an already recorded request-scoped funnel counter.
	state.resetForRoutedSpillover()
	state.setFunnelRequestedModel("zai-org/glm-5.3-flash-uncensored")
	state.markGatewayFailure(http.StatusTooManyRequests, "quota_exhausted")
	srv.flushDemandTelemetry(req, state, http.StatusTooManyRequests)
	got := srv.funnelMetrics.prometheus()
	if strings.Contains(got, `code="other",model_category="none"`) {
		t.Fatalf("nil telemetry state polluted funnel metrics:\n%s", got)
	}
	if !strings.Contains(got, `gateway_buyer_funnel_rejections_total{status="429",code="quota_exhausted",model_category="glm-5.3-flash-uncensored"} 1`) {
		t.Fatalf("expected count=1 after 503->429->429->reset->429, got:\n%s", got)
	}

	// Leg1 429 spillover -> Leg2 200 records zero rejections on terminal 200; Leg1 429 -> Leg2 429 records 1.
	srv2 := &Server{funnelMetrics: newFunnelRejectMetrics(), now: time.Now}
	s200 := newDemandTelemetryState(time.Now().UTC(), "req-spill-200")
	s200.setFunnelRequestedModel("zai-org/glm-5.3-flash-uncensored")
	s200.markGatewayFailure(http.StatusTooManyRequests, "routed_backend_busy")
	s200.resetForRoutedSpillover()
	srv2.flushDemandTelemetry(req, s200, http.StatusOK)
	if strings.Contains(srv2.funnelMetrics.prometheus(), `status="429"`) {
		t.Fatalf("leg1 429 -> leg2 200 must record zero 429 funnel counts:\n%s", srv2.funnelMetrics.prometheus())
	}
	s429 := newDemandTelemetryState(time.Now().UTC(), "req-spill-429")
	s429.setFunnelRequestedModel("zai-org/glm-5.3-flash-uncensored")
	s429.markGatewayFailure(http.StatusTooManyRequests, "routed_backend_busy")
	s429.resetForRoutedSpillover()
	s429.setFunnelRequestedModel("zai-org/glm-5.3-flash-uncensored")
	s429.markGatewayFailure(http.StatusTooManyRequests, "routed_backend_busy")
	srv2.flushDemandTelemetry(req, s429, http.StatusTooManyRequests)
	if !strings.Contains(srv2.funnelMetrics.prometheus(), `gateway_buyer_funnel_rejections_total{status="429",code="routed_backend_busy",model_category="glm-5.3-flash-uncensored"} 1`) {
		t.Fatalf("leg1 429 -> leg2 429 should record count=1:\n%s", srv2.funnelMetrics.prometheus())
	}
}

type readerFromRecorder struct {
	*httptest.ResponseRecorder
	readFromCalls int
}

func (w *readerFromRecorder) ReadFrom(r io.Reader) (int64, error) {
	w.readFromCalls++
	return io.Copy(w.ResponseRecorder, r)
}

func TestFunnelCaptureWriterReadFromAndCoordinator402(t *testing.T) {
	okRec := &readerFromRecorder{ResponseRecorder: httptest.NewRecorder()}
	okCW := newFunnelCaptureWriter(okRec)
	okCW.WriteHeader(http.StatusOK)
	if _, err := io.Copy(okCW, struct{ io.Reader }{strings.NewReader("video-bytes")}); err != nil {
		t.Fatalf("200 ReadFrom err: %v", err)
	}
	if okRec.readFromCalls != 1 || okRec.Body.String() != "video-bytes" {
		t.Fatalf("expected ReadFrom delegation on 200 OK, calls=%d body=%q", okRec.readFromCalls, okRec.Body.String())
	}

	errRec := &readerFromRecorder{ResponseRecorder: httptest.NewRecorder()}
	errCW := newFunnelCaptureWriter(errRec)
	errCW.WriteHeader(http.StatusNotFound)
	if _, err := io.Copy(errCW, struct{ io.Reader }{strings.NewReader(`{"error":{"code":"video_not_found"}}`)}); err != nil {
		t.Fatalf("404 ReadFrom err: %v", err)
	}
	if errRec.readFromCalls != 0 || errCW.errorCode() != "video_not_found" {
		t.Fatalf("404 ReadFrom should capture error code without bypassing Write: calls=%d code=%q", errRec.readFromCalls, errCW.errorCode())
	}

	// Coordinator-originated 402/404/429 responses on /v1/chat/completions preserve upstream error codes cleanly (count=1 each).
	upStatus, upCode := http.StatusPaymentRequired, "insufficient_balance"
	coordSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/internal/prepaid/balance":
			writeJSON(w, http.StatusOK, map[string]any{"paid": "1.000000", "available": "1.000000"})
		default:
			writeJSON(w, upStatus, map[string]any{"error": map[string]any{"type": "api_error", "code": upCode, "message": upCode}})
		}
	}))
	defer coordSrv.Close()
	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
		c.Coordinator.BuyerURL = coordSrv.URL
		c.Coordinator.OperatorKey = "op-secret"
	})
	key := createAccountAndKey(t, store, cfg, "prepaid_funnel_402")
	for _, tc := range []struct {
		status int
		code   string
	}{
		{http.StatusPaymentRequired, "insufficient_balance"},
		{http.StatusNotFound, "model_not_found"},
		{http.StatusTooManyRequests, "capacity_shed"},
		{http.StatusTooManyRequests, "provisional_quota_exceeded"},
	} {
		upStatus, upCode = tc.status, tc.code
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"zai-org/glm-5.3-flash","messages":[{"role":"user","content":"hi"}]}`))
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != tc.status {
			t.Fatalf("expected %d (%s), got %d body=%s", tc.status, tc.code, rec.Code, rec.Body.String())
		}
	}
	opScrape := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	opScrape.Header.Set("Authorization", "Bearer op-secret")
	opRec := httptest.NewRecorder()
	h.ServeHTTP(opRec, opScrape)
	for _, want := range []string{
		`gateway_buyer_funnel_rejections_total{status="402",code="insufficient_balance",model_category="glm-5.3-flash"} 1`,
		`gateway_buyer_funnel_rejections_total{status="404",code="model_not_found",model_category="glm-5.3-flash"} 1`,
		`gateway_buyer_funnel_rejections_total{status="429",code="capacity_shed",model_category="glm-5.3-flash"} 1`,
		`gateway_buyer_funnel_rejections_total{status="429",code="provisional_quota_exceeded",model_category="glm-5.3-flash"} 1`,
	} {
		if !strings.Contains(opRec.Body.String(), want) {
			t.Fatalf("missing expected count=1 line %q:\n%s", want, opRec.Body.String())
		}
	}
}

type deadlineCaptureWriter struct {
	*httptest.ResponseRecorder
	deadlines int
}

func (w *deadlineCaptureWriter) SetWriteDeadline(_ time.Time) error {
	w.deadlines++
	return nil
}

func TestVideoContentStreamingThroughFunnelCaptureWriter(t *testing.T) {
	vr := newVideoRig(t)
	v := vr.mustCreate(t)
	vr.up.set("vup_b", map[string]any{"status": "completed", "progress": 100})
	vr.poll()

	rec := &deadlineCaptureWriter{ResponseRecorder: httptest.NewRecorder()}
	req := httptest.NewRequest(http.MethodGet, "/v1/videos/"+v.ID+"/content", nil)
	req.Header.Set("Authorization", "Bearer "+vr.key)
	vr.srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || rec.Body.Len() == 0 {
		t.Fatalf("video content stream status=%d len=%d", rec.Code, rec.Body.Len())
	}
	if rec.deadlines == 0 {
		t.Fatalf("ResponseController.SetWriteDeadline did not unwrap funnelCaptureWriter")
	}

	// Missing video /content records 404 video_not_found in funnel metrics.
	missingRec := httptest.NewRecorder()
	missingReq := httptest.NewRequest(http.MethodGet, "/v1/videos/vid_missing/content", nil)
	missingReq.Header.Set("Authorization", "Bearer "+vr.key)
	vr.srv.Handler().ServeHTTP(missingRec, missingReq)
	if missingRec.Code != http.StatusNotFound {
		t.Fatalf("missing video status=%d, want 404", missingRec.Code)
	}
	if out := vr.srv.funnelMetrics.prometheus(); !strings.Contains(out, `gateway_buyer_funnel_rejections_total{status="404",code="video_not_found",model_category="none"} 1`) {
		t.Fatalf("missing video 404 not recorded in funnel metrics:\n%s", out)
	}
}

func TestFlushDemandTelemetrySkipsFunnelWhenSuppressed(t *testing.T) {
	fm := newFunnelRejectMetrics()
	s := &Server{funnelMetrics: fm, now: time.Now}
	d := newDemandTelemetryState(time.Now().UTC(), "zai-org/glm-5.3-flash-uncensored")
	d.setFunnelFailureCode("rate_limited")
	d.suppress()
	s.flushDemandTelemetry(httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil), d, http.StatusTooManyRequests)
	if out := fm.prometheus(); strings.Contains(out, "gateway_buyer_funnel_rejections_total{") {
		t.Fatalf("expected suppressed demand state not to record funnel metric, got:\n%s", out)
	}
}
