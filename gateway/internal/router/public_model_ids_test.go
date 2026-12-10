package router

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/augstar/macprovider-gateway/internal/config"
)

// #117: a routed model is reachable by its public ID, the malibu/-prefixed
// public ID, and its legacy ID on all three buyer endpoints. Each spelling
// reaches the same upstream model and is admitted for billing under the same
// catalog key, and GET /v1/models is unchanged while public IDs are
// accept-only.
func TestRoutedPublicModelIDsResolveOnAllEndpoints(t *testing.T) {
	const canonical = "deepseek/deepseek-v4.1-flash-uncensored"
	var (
		mu             sync.Mutex
		upstreamModels []string
		admitModels    []string
	)
	upstreamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		mu.Lock()
		upstreamModels = append(upstreamModels, body["model"].(string))
		mu.Unlock()
		writeJSON(w, http.StatusOK, map[string]any{
			"id": "up-1", "object": "chat.completion", "created": 1700000000, "model": "up-model",
			"choices": []any{map[string]any{"index": 0, "message": map[string]any{"role": "assistant", "content": "ok"}, "finish_reason": "stop"}},
			"usage":   map[string]any{"prompt_tokens": 5, "completion_tokens": 1, "total_tokens": 6},
		})
	}))
	defer upstreamSrv.Close()
	coordSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/poolz":
			writeJSON(w, http.StatusOK, map[string]any{"pool": []any{}})
		case "/v1/models":
			writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": []any{}})
		case routedBillingAdmitPath:
			var req routedBillingAdmitRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			mu.Lock()
			admitModels = append(admitModels, req.Model)
			mu.Unlock()
			writeJSON(w, http.StatusOK, routedBillingAdmitResponse{
				HoldID: "hold-" + req.RequestID, AccountID: req.AccountID, RequestID: req.RequestID,
				Model: req.Model, Funding: "prepaid", Day: req.Day, BoundCredits: 1000,
			})
		case routedBillingClosePath:
			writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		default:
			http.NotFound(w, r)
		}
	}))
	defer coordSrv.Close()

	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
		testRouterBackendConfig(coordSrv.URL, upstreamSrv.URL)(c)
	})
	key := createAccountAndKey(t, store, cfg, "acct-public-ids")

	send := func(path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		if path == "/v1/messages" {
			req.Header.Set("X-Api-Key", key)
			req.Header.Set("Anthropic-Version", "2023-06-01")
		} else {
			req.Header.Set("Authorization", "Bearer "+key)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	spellings := []string{"deepseek-v4.1-flash-uncensored", "malibu/deepseek-v4.1-flash-uncensored", "Malibu/DeepSeek-V4.1-Flash-Uncensored", canonical}
	requests := 0
	for _, model := range spellings {
		for path, body := range map[string]string{
			"/v1/chat/completions": `{"model":"` + model + `","messages":[{"role":"user","content":"hi"}]}`,
			"/v1/messages":         `{"model":"` + model + `","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`,
			"/v1/responses":        `{"model":"` + model + `","store":false,"input":"hi"}`,
		} {
			if rec := send(path, body); rec.Code != http.StatusOK {
				t.Fatalf("%s model=%q status=%d body=%s", path, model, rec.Code, rec.Body.String())
			}
			requests++
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if len(upstreamModels) != requests || len(admitModels) != requests {
		t.Fatalf("upstream=%d admits=%d, want %d each", len(upstreamModels), len(admitModels), requests)
	}
	for i := range upstreamModels {
		if upstreamModels[i] != canonical || admitModels[i] != canonical {
			t.Fatalf("request %d: upstream model %q, admitted as %q; want %q", i, upstreamModels[i], admitModels[i], canonical)
		}
	}

	if rec := send("/v1/chat/completions", `{"model":"deepseek-v4.1-flash","messages":[{"role":"user","content":"hi"}]}`); rec.Code == http.StatusOK {
		t.Fatalf("an unconfigured model's public ID must not resolve to a configured sibling: %s", rec.Body.String())
	}

	req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	req.Header.Set("Authorization", "Bearer "+key)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var models struct {
		Data []struct {
			ID      string   `json:"id"`
			Aliases []string `json:"aliases"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &models); err != nil {
		t.Fatalf("decode /v1/models: %v body=%s", err, rec.Body.String())
	}
	found := false
	for _, m := range models.Data {
		if m.ID == canonical {
			found = true
			if slices.Contains(m.Aliases, "deepseek-v4.1-flash-uncensored") {
				t.Fatalf("public ID advertised before the /v1/models flip: %v", m.Aliases)
			}
		}
	}
	if !found {
		t.Fatalf("routed model missing from /v1/models: %s", rec.Body.String())
	}
}
