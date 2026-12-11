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
		if m.ID == "deepseek-v4.1-flash-uncensored" {
			found = true
			if len(m.Aliases) == 0 || m.Aliases[0] != canonical {
				t.Fatalf("expected previous id %q as aliases[0], got %v", canonical, m.Aliases)
			}
			if slices.Contains(m.Aliases, "deepseek-v4.1-flash-uncensored") {
				t.Fatalf("public ID must not be duplicated in aliases: %v", m.Aliases)
			}
		}
	}
	if !found {
		t.Fatalf("routed model missing clean public ID from /v1/models: %s", rec.Body.String())
	}
}

// #117: setting features.public_model_ids_enabled: false restores the legacy
// GET /v1/models IDs while public IDs continue to resolve on inference.
func TestPublicModelIDsFlagOffRestoresLegacyModelsOutput(t *testing.T) {
	const canonical = "deepseek/deepseek-v4.1-flash-uncensored"
	coordSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/poolz":
			writeJSON(w, http.StatusOK, map[string]any{"pool": []any{}})
		case "/v1/models":
			writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": []any{
				map[string]any{"id": "Solstice-AI/GLM-5.3-Flash-UNCENSORED-mlx-oQ4e-DFlash2", "object": "model", "owned_by": "macprovider", "aliases": []string{"glm-5.3-flash-uncensored"}},
			}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer coordSrv.Close()

	disabled := false
	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
		testRouterBackendConfig(coordSrv.URL, coordSrv.URL)(c)
		c.Features.PublicModelIDsEnabled = &disabled
	})
	key := createAccountAndKey(t, store, cfg, "acct-public-ids-flag-off")

	req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	req.Header.Set("Authorization", "Bearer "+key)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("/v1/models status=%d body=%s", rec.Code, rec.Body.String())
	}
	var models struct {
		Data []struct {
			ID      string   `json:"id"`
			Aliases []string `json:"aliases"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &models); err != nil {
		t.Fatalf("decode /v1/models: %v", err)
	}
	var ids []string
	for _, m := range models.Data {
		ids = append(ids, m.ID)
		if m.ID == canonical && slices.Contains(m.Aliases, "deepseek-v4.1-flash-uncensored") {
			t.Fatalf("flag-off /v1/models must not advertise public ID alias: %v", m.Aliases)
		}
	}
	if !slices.Contains(ids, canonical) || !slices.Contains(ids, "Solstice-AI/GLM-5.3-Flash-UNCENSORED-mlx-oQ4e-DFlash2") {
		t.Fatalf("flag-off /v1/models did not restore legacy IDs: %v", ids)
	}
}

// #117: GET /v1/models rewrites coordinator HF slugs and routed vendor slugs
// to clean public IDs, preserves previous ID at aliases[0], deduplicates,
// remaps operator_constrained_privacy.models keys, and leaves unknown/pool IDs
// intact.
func TestModelsPublishesCleanPublicIDsAndRemapsPrivacyDisclosure(t *testing.T) {
	const (
		hfGLM  = "Solstice-AI/GLM-5.3-Flash-UNCENSORED-mlx-oQ4e-DFlash2"
		hfQwen = "mlx-community/Qwen3-8B-4bit"
	)
	body := map[string]any{
		"object": "list",
		"data": []any{
			map[string]any{
				"id":      hfGLM,
				"object":  "model",
				"aliases": []any{"glm-5.3-flash-uncensored", "zai-org/glm-5.3-flash-uncensored"},
			},
			map[string]any{
				"id":      hfQwen,
				"object":  "model",
				"aliases": []any{"qwen3-8b"},
			},
			map[string]any{
				"id":      "custom/unregistered-model",
				"object":  "model",
				"aliases": []any{"qwen3-8b", "custom-alias"},
			},
			map[string]any{
				"id":     "pool/p1/Solstice-AI/GLM-5.3-Flash-UNCENSORED-mlx-oQ4e-DFlash2",
				"object": "model",
			},
		},
	}
	disclosure := tier1Disclosure{
		OperatorConstrainedPrivacy: &operatorConstrainedPrivacyDisclosure{
			Models: map[string]privacyProviderCounts{
				hfGLM:  {CapableProviderCount: 1, IncapableProviderCount: 0},
				hfQwen: {CapableProviderCount: 0, IncapableProviderCount: 1},
			},
		},
	}

	publishPublicModelIDs(body, &disclosure)

	data := body["data"].([]any)
	glm := data[0].(map[string]any)
	if glm["id"] != "glm-5.3-flash-uncensored" {
		t.Fatalf("glm id = %v, want glm-5.3-flash-uncensored", glm["id"])
	}
	glmAliases := glm["aliases"].([]string)
	if len(glmAliases) != 2 || glmAliases[0] != hfGLM || glmAliases[1] != "zai-org/glm-5.3-flash-uncensored" {
		t.Fatalf("glm aliases = %v, want [%s zai-org/glm-5.3-flash-uncensored]", glmAliases, hfGLM)
	}

	qwen := data[1].(map[string]any)
	if qwen["id"] != "qwen3-8b" {
		t.Fatalf("qwen id = %v, want qwen3-8b", qwen["id"])
	}
	qwenAliases := qwen["aliases"].([]string)
	if len(qwenAliases) != 1 || qwenAliases[0] != hfQwen {
		t.Fatalf("qwen aliases = %v, want [%s]", qwenAliases, hfQwen)
	}

	custom := data[2].(map[string]any)
	if custom["id"] != "custom/unregistered-model" {
		t.Fatalf("unregistered id changed: %v", custom["id"])
	}
	customAliases := custom["aliases"].([]string)
	if len(customAliases) != 1 || customAliases[0] != "custom-alias" {
		t.Fatalf("custom alias shadowing listed public ID must be stripped: %v", customAliases)
	}

	poolEntry := data[3].(map[string]any)
	if poolEntry["id"] != "pool/p1/Solstice-AI/GLM-5.3-Flash-UNCENSORED-mlx-oQ4e-DFlash2" {
		t.Fatalf("pool entry id must never be rewritten: %v", poolEntry["id"])
	}

	pm := disclosure.OperatorConstrainedPrivacy.Models
	if pm["glm-5.3-flash-uncensored"].CapableProviderCount != 1 || pm["qwen3-8b"].IncapableProviderCount != 1 {
		t.Fatalf("operator_constrained_privacy.models not remapped: %+v", pm)
	}
	if _, stale := pm[hfGLM]; stale {
		t.Fatalf("stale HF key remained in operator_constrained_privacy.models: %+v", pm)
	}
}
