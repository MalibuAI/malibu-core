package router

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/augstar/macprovider-gateway/internal/config"
)

func TestInflightRouteClasses(t *testing.T) {
	cases := map[string]string{
		"/v1/chat/completions":         inflightClassChat,
		"/v1/messages":                 inflightClassMessages,
		"/v1/messages/count_tokens":    inflightClassMessages,
		"/v1/responses":                inflightClassResponses,
		"/v1/completions":              inflightClassCompletions,
		"/v1/images/generations":       inflightClassMedia,
		"/v1/videos":                   inflightClassMedia,
		"/v1/videos/vid_1/content":     inflightClassMedia,
		"/v1/models":                   inflightClassModels,
		"/auth/api-keys":               inflightClassAuth,
		"/v1/auth/wallet/verify":       inflightClassAuth,
		"/admin/router-backend/status": inflightClassAdmin,
		"/healthz":                     inflightClassOther,
		"/v1/messagesX":                inflightClassOther,
		"/" + strings.Repeat("x", 500): inflightClassOther,
	}
	for path, want := range cases {
		if got := inflightClasses[inflightClassIndex(path)]; got != want {
			t.Errorf("%s: class %q, want %q", path, got, want)
		}
	}
}

func TestInflightGaugeCountsConcurrentRequests(t *testing.T) {
	var g inflightGauges
	var wg sync.WaitGroup
	ends := make(chan func(), 50)
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ends <- g.begin("/v1/chat/completions")
		}()
	}
	wg.Wait()
	close(ends)
	if got := g.snapshot()[inflightClassChat]; got != 50 {
		t.Fatalf("chat in flight %d, want 50", got)
	}
	for end := range ends {
		end()
	}
	if got := g.snapshot()[inflightClassChat]; got != 0 {
		t.Fatalf("chat in flight %d after all ended, want 0", got)
	}
	var nilGauges *inflightGauges
	nilGauges.begin("/v1/chat/completions")()
}

func TestInflightGaugeTracksAStreamUntilItEnds(t *testing.T) {
	srv := &Server{}
	release := make(chan struct{})
	entered := make(chan struct{})
	h := srv.middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(entered)
		<-release
	}))
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/v1/responses", nil))
	}()
	<-entered
	if got := srv.inflight.snapshot()[inflightClassResponses]; got != 1 {
		t.Fatalf("responses in flight %d while the handler runs, want 1", got)
	}
	close(release)
	<-done
	if got := srv.inflight.snapshot()[inflightClassResponses]; got != 0 {
		t.Fatalf("responses in flight %d after the handler returned, want 0", got)
	}
}

func TestInflightGaugePrometheusHasEveryClass(t *testing.T) {
	var g inflightGauges
	end := g.begin("/v1/messages")
	defer end()
	out := g.prometheus()
	for _, c := range inflightClasses {
		if !strings.Contains(out, `gateway_inflight_requests{class="`+c+`"}`) {
			t.Fatalf("missing class %q:\n%s", c, out)
		}
	}
	if !strings.Contains(out, `gateway_inflight_requests{class="messages"} 1`) {
		t.Fatalf("messages gauge not 1:\n%s", out)
	}
}

func TestRoutedSlotUsageAndStatus(t *testing.T) {
	mgr := newRouterBackendManager(config.RouterBackendConfig{
		Enabled:             true,
		BaseURL:             "https://upstream.example/v1",
		APIKey:              "test-key",
		MaxConcurrency:      3,
		PerModelConcurrency: 1,
		Models:              []config.RouterBackendModelConfig{{ID: "vendor/model-a", UpstreamID: "vendor/model-a"}},
	}, "test-secret", 0)
	srv := &Server{routerBackend: mgr}
	release, reason, ok, _ := mgr.acquireSlots(context.Background(), "vendor/model-a", "", 0, routedSlotWait{})
	if !ok {
		t.Fatalf("acquire: %s", reason)
	}
	global, perModel := mgr.slotUsage()
	if global != (RouterSlotUsage{InUse: 1, Capacity: 3}) || perModel["vendor/model-a"] != (RouterSlotUsage{InUse: 1, Capacity: 1}) {
		t.Fatalf("usage global=%+v model=%+v", global, perModel)
	}
	prom := srv.routedSlotsPrometheus()
	for _, want := range []string{"gateway_routed_slots_in_use 1", "gateway_routed_slots_capacity 3", "gateway_routed_models_saturated 1"} {
		if !strings.Contains(prom, want) {
			t.Fatalf("missing %q:\n%s", want, prom)
		}
	}
	raw, err := json.Marshal(srv.routerBackendStatusWithLoad())
	if err != nil {
		t.Fatal(err)
	}
	var body map[string]any
	_ = json.Unmarshal(raw, &body)
	for _, key := range []string{"enabled", "models_count", "global_slots", "model_slots", "in_flight"} {
		if _, ok := body[key]; !ok {
			t.Fatalf("status missing %q: %s", key, raw)
		}
	}
	release()
	if global, _ := mgr.slotUsage(); global.InUse != 0 {
		t.Fatalf("global in use %d after release", global.InUse)
	}
	if (&Server{}).routedSlotsPrometheus() != "" {
		t.Fatal("no routed backend must print no routed slot metrics")
	}
}

func TestMetricsGatesLoadGauges(t *testing.T) {
	h, _, _, _ := newTestHarness(t, fakeOAuth{})
	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	req.RemoteAddr = "203.0.113.9:4000"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if strings.Contains(rec.Body.String(), "gateway_inflight_requests") {
		t.Fatal("public /metrics exposed in-flight load")
	}
	req = httptest.NewRequest(http.MethodGet, "/metrics", nil)
	req.RemoteAddr = "203.0.113.9:4000"
	req.Header.Set("Authorization", "Bearer operator-key")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if !strings.Contains(rec.Body.String(), `gateway_inflight_requests{class="other"} 1`) {
		t.Fatalf("operator /metrics missing in-flight gauge (the /metrics request itself counts as other):\n%s", rec.Body.String())
	}
}

func TestRoutedSlotsInUsePrintedOnceWithQueue(t *testing.T) {
	for _, queue := range []bool{false, true} {
		cfg := config.RouterBackendConfig{
			Enabled:             true,
			BaseURL:             "https://upstream.example/v1",
			APIKey:              "test-key",
			MaxConcurrency:      2,
			PerModelConcurrency: 1,
			Models:              []config.RouterBackendModelConfig{{ID: "vendor/model-a", UpstreamID: "vendor/model-a"}},
		}
		if queue {
			cfg.SlotQueueMaxWaitMs, cfg.SlotQueueMaxDepth = 1000, 4
		}
		mgr := newRouterBackendManager(cfg, "test-secret", 0)
		srv := &Server{routerBackend: mgr}
		release, reason, ok, _ := mgr.acquireSlots(context.Background(), "vendor/model-a", "", 0, routedSlotWait{})
		if !ok {
			t.Fatalf("queue=%v acquire: %s", queue, reason)
		}
		// The order /metrics writes them in.
		out := srv.routedSlotsPrometheus() + mgr.slots.prometheus()
		if n := strings.Count(out, "# TYPE gateway_routed_slots_in_use gauge"); n != 1 {
			t.Fatalf("queue=%v: %d TYPE lines for gateway_routed_slots_in_use, want 1:\n%s", queue, n, out)
		}
		if n := strings.Count(out, "\ngateway_routed_slots_in_use 1\n"); n != 1 {
			t.Fatalf("queue=%v: %d samples of gateway_routed_slots_in_use 1, want 1:\n%s", queue, n, out)
		}
		release()
	}
}
