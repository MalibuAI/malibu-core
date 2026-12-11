package router

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
)

// A TEE-routed model stays on its TEE route even when a pool provider
// advertises the same id: plain and EHBP routing never fall back to the
// coordinator for it, and the pool-select header does not spill it over.
func TestTEERoutedModelIgnoresPoolProvidersAdvertisingItsID(t *testing.T) {
	const teeID = "deepseek/deepseek-v4.1-flash-uncensored-tee"
	coordSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/poolz" {
			writeJSON(w, http.StatusOK, map[string]any{
				"pool": []any{
					map[string]any{"provider_id": "p-1", "model_id": teeID, "available": true, "routing_eligible": true, "slots_free": 1, "slots_total": 1},
					map[string]any{"provider_id": "p-2", "model_id": "openai/gpt-6.2-astra", "available": true, "routing_eligible": true, "slots_free": 1, "slots_total": 1},
				},
			})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": []any{}})
	}))
	defer coordSrv.Close()

	_, _, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		testRouterBackendConfig(coordSrv.URL, "http://127.0.0.1:1")(cfg)
		cfg.RouterBackend.Models = []config.RouterBackendModelConfig{
			{ID: teeID, UpstreamID: "tee-upstream", AllowSpillover: true, EHBPEnabled: true, EHBPUpstreamURL: "https://tee.example.test"},
			{ID: "openai/gpt-6.2-astra", UpstreamID: "openai/gpt-6.2-astra", AllowSpillover: true},
		}
	})
	s := &Server{
		cfg:           cfg,
		client:        coordSrv.Client(),
		now:           time.Now,
		routerBackend: newRouterBackendManager(cfg.RouterBackend, cfg.Auth.KeyHashSecret, cfg.NonStreamRequestTimeout()),
	}

	for _, model := range []string{teeID, "DeepSeek/DeepSeek-V4.1-Flash-Uncensored-TEE", "deepseek-v4.1-flash-uncensored-tee", "malibu/deepseek-v4.1-flash-uncensored-tee"} {
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		m, routed, err := s.willDispatchRouted(req.Context(), req, model)
		if err != nil || !routed || m.ID != teeID {
			t.Fatalf("plain %q: routed=%v id=%q err=%v, want TEE route", model, routed, m.ID, err)
		}
		req.Header.Set(poolSelectHeader, "fast")
		if m, routed, err = s.willDispatchRouted(req.Context(), req, model); err != nil || !routed || m.ID != teeID {
			t.Fatalf("plain %q with pool select: routed=%v id=%q err=%v, want TEE route", model, routed, m.ID, err)
		}
		tm, isTEE, err := s.matchEHBPTEEModel(req.Context(), model)
		if err != nil || !isTEE || tm.ID != teeID {
			t.Fatalf("EHBP %q: isTEE=%v id=%q err=%v, want TEE route", model, isTEE, tm.ID, err)
		}
	}

	// Non-TEE routed models keep their pool fallback.
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	if _, routed, err := s.willDispatchRouted(req.Context(), req, "openai/gpt-6.2-astra"); err != nil || routed {
		t.Fatalf("non-TEE model served by the pool: routed=%v err=%v, want coordinator", routed, err)
	}
	if _, isTEE, _ := s.matchEHBPTEEModel(req.Context(), "openai/gpt-6.2-astra"); isTEE {
		t.Fatal("non-TEE model must not take the TEE route")
	}
}
