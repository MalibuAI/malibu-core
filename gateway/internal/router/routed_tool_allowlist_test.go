package router

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/augstar/macprovider-gateway/internal/config"
)

func TestRoutedToolsRefuseNonFunctionTypes(t *testing.T) {
	for name, raw := range map[string]string{
		"web_search":          `[{"type":"web_search"}]`,
		"dated web search":    `[{"type":"web_search_20250305","name":"web_search","max_uses":5}]`,
		"code execution":      `[{"type":"code_execution"}]`,
		"file search":         `[{"type":"file_search","vector_store_ids":["vs_1"]}]`,
		"google search shape": `[{"google_search":{}}]`,
		"vendor search":       `[{"type":"vendor:web_search"}]`,
		"after a function":    `[{"type":"function","function":{"name":"f"}},{"type":"web_search_preview"}]`,
		"empty type":          `[{"type":"","function":{"name":"f"}}]`,
	} {
		t.Run(name, func(t *testing.T) {
			var tools any
			if err := json.Unmarshal([]byte(raw), &tools); err != nil {
				t.Fatal(err)
			}
			_, _, _, err := validateAndNormalizeRoutedToolsWithEmulation(tools, false, true)
			var cre *routedClientRequestError
			if !errors.As(err, &cre) || cre.code != "unsupported_tool_type" {
				t.Fatalf("err=%v, want unsupported_tool_type", err)
			}
		})
	}
	var tools any
	_ = json.Unmarshal([]byte(`["web_search"]`), &tools)
	_, _, _, err := validateAndNormalizeRoutedToolsWithEmulation(tools, false, true)
	var cre *routedClientRequestError
	if !errors.As(err, &cre) || cre.code != "invalid_tools" {
		t.Fatalf("scalar tool: err=%v, want invalid_tools", err)
	}
	var nonStrType any
	_ = json.Unmarshal([]byte(`[{"type":123,"function":{"name":"f"}}]`), &nonStrType)
	_, _, _, err = validateAndNormalizeRoutedToolsWithEmulation(nonStrType, false, true)
	if !errors.As(err, &cre) || cre.code != "invalid_tools" {
		t.Fatalf("non-string type: err=%v, want invalid_tools", err)
	}
}

func TestRoutedFunctionToolsRebuiltFromAllowlist(t *testing.T) {
	var tools any
	if err := json.Unmarshal([]byte(`[
		{"type":"function","function":{"name":"lookup","description":"d","parameters":{"type":"object"},"strict":true,"cache_control":{"type":"ephemeral"},"x_extra":1},"web_search_options":{},"cache_control":{"type":"ephemeral"}},
		{"type":"Function","name":"flat","parameters":{"type":"object"}},
		{"function":{"name":"typeless"}},
		{"type":null,"function":{"name":"nulltype"}},
		{"name":"flat_typeless","parameters":{"type":"object"},"max_uses":3}
	]`), &tools); err != nil {
		t.Fatal(err)
	}
	out, _, declared, err := validateAndNormalizeRoutedToolsWithEmulation(tools, false, true)
	if err != nil {
		t.Fatalf("err=%v", err)
	}
	got, _ := json.Marshal(out)
	want := `[{"function":{"description":"d","name":"lookup","parameters":{"type":"object"},"strict":true},"type":"function"},{"function":{"name":"flat","parameters":{"type":"object"}},"type":"function"},{"function":{"name":"typeless"},"type":"function"},{"function":{"name":"nulltype"},"type":"function"},{"function":{"name":"flat_typeless","parameters":{"type":"object"}},"type":"function"}]`
	if string(got) != want {
		t.Fatalf("tools=%s\nwant %s", got, want)
	}
	if !declared["lookup"] || !declared["flat"] || !declared["typeless"] || !declared["nulltype"] || !declared["flat_typeless"] {
		t.Fatalf("declared=%v", declared)
	}
	for name, raw := range map[string]string{
		"no name":        `[{"type":"function","function":{"parameters":{}}}]`,
		"bad parameters": `[{"type":"function","function":{"name":"f","parameters":"object"}}]`,
		"bad strict":     `[{"type":"function","function":{"name":"f","strict":"yes"}}]`,
		"bad function":   `[{"type":"function","function":"f"}]`,
	} {
		var bad any
		_ = json.Unmarshal([]byte(raw), &bad)
		_, _, _, err := validateAndNormalizeRoutedToolsWithEmulation(bad, false, true)
		var cre *routedClientRequestError
		if !errors.As(err, &cre) || cre.code != "invalid_tools" {
			t.Fatalf("%s: err=%v, want invalid_tools", name, err)
		}
	}
}

func TestRoutedToolChoiceAllowlist(t *testing.T) {
	for _, ok := range []string{`null`, `"auto"`, `"none"`, `"required"`, `"Auto"`, `{"function":{"name":"f"}}`, `{"type":null,"function":{"name":"f"}}`, `{"name":"flat_choice"}`} {
		var v any
		_ = json.Unmarshal([]byte(ok), &v)
		if _, _, err := validateAndNormalizeRoutedToolChoiceWithEmulation(v, false, true); err != nil {
			t.Fatalf("%s: %v", ok, err)
		}
	}
	var named any
	_ = json.Unmarshal([]byte(`{"type":"function","function":{"name":"lookup","extra":1},"web_search_options":{}}`), &named)
	out, _, err := validateAndNormalizeRoutedToolChoiceWithEmulation(named, false, true)
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := json.Marshal(out); string(got) != `{"function":{"name":"lookup"},"type":"function"}` {
		t.Fatalf("named choice=%s", got)
	}
	for raw, code := range map[string]string{
		`{"type":"web_search"}`:                "unsupported_tool_type",
		`{"type":"allowed_tools","tools":[]}`:  "unsupported_tool_type",
		`{"type":"function"}`:                  "invalid_tool_choice",
		`{"type":123,"function":{"name":"f"}}`: "invalid_tool_choice",
		`{"custom_x":{}}`:                      "invalid_tool_choice",
		`"any"`:                                "invalid_tool_choice",
		`7`:                                    "invalid_tool_choice",
		`{"type":"function","function":{"name":7}}`: "invalid_tool_choice",
	} {
		var v any
		_ = json.Unmarshal([]byte(raw), &v)
		_, _, err := validateAndNormalizeRoutedToolChoiceWithEmulation(v, false, true)
		var cre *routedClientRequestError
		if !errors.As(err, &cre) || cre.code != code {
			t.Fatalf("%s: err=%v, want %s", raw, err, code)
		}
	}
}

func TestRoutedChatRefusesHostedToolBeforeAdmit(t *testing.T) {
	var admits, closes, upstream atomic.Int64
	coordSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/poolz":
			writeJSON(w, http.StatusOK, map[string]any{"pool": []any{}})
		case routedBillingAdmitPath:
			admits.Add(1)
			writeJSON(w, http.StatusOK, routedBillingAdmitResponse{HoldID: "h1", BoundCredits: 1000})
		case routedBillingClosePath:
			closes.Add(1)
			writeJSON(w, http.StatusOK, map[string]any{"gross_credits": 1})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(coordSrv.Close)
	upstreamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstream.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(upstreamSrv.Close)
	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
		c.Coordinator.BuyerURL = coordSrv.URL
		c.Coordinator.OperatorURL = coordSrv.URL
		c.Coordinator.ServiceToken = "svc-tok"
		c.RouterBackend = config.RouterBackendConfig{
			Enabled:                 true,
			BaseURL:                 upstreamSrv.URL,
			APIKey:                  "sk-test-upstream",
			TimeoutSeconds:          10,
			MaxConcurrency:          8,
			PerModelConcurrency:     4,
			CacheKeySecret:          "router-cache-secret-ta",
			BreakerFailureThreshold: 10,
			BreakerCooldownSeconds:  30,
			Models: []config.RouterBackendModelConfig{
				{ID: "deepseek/deepseek-v4.1-flash-uncensored", UpstreamID: "deepseek/deepseek-v4.1-flash-uncensored", Tools: true, ContextWindow: 128000, MaxOutputTokens: 4096, BaseURL: upstreamSrv.URL, APIKey: "sk-test-upstream"},
			},
		}
	})
	key := createAccountAndKey(t, store, cfg, "acct_tool_allowlist")
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"deepseek/deepseek-v4.1-flash-uncensored","max_tokens":64,"messages":[{"role":"user","content":"hi"}],"tools":[{"type":"web_search"}]}`))
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), `"unsupported_tool_type"`) {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if admits.Load() != 0 || closes.Load() != 0 || upstream.Load() != 0 {
		t.Fatalf("refused request reached billing or upstream: admits=%d closes=%d upstream=%d", admits.Load(), closes.Load(), upstream.Load())
	}
}

func TestAnthropicTranslatedToolChoicePassesRoutedAllowlist(t *testing.T) {
	for _, tc := range []struct {
		in   map[string]any
		want string
	}{
		{map[string]any{}, `"auto"`},
		{map[string]any{"type": "auto"}, `"auto"`},
		{map[string]any{"type": "any"}, `"required"`},
		{map[string]any{"type": "none"}, `"none"`},
		{map[string]any{"type": "tool", "name": "lookup"}, `{"function":{"name":"lookup"},"type":"function"}`},
	} {
		chatChoice, _, err := anthropicToolChoiceToChatToolChoice(tc.in)
		if err != nil {
			t.Fatalf("translate %v: %v", tc.in, err)
		}
		out, _, err := validateAndNormalizeRoutedToolChoiceWithEmulation(chatChoice, false, true)
		if err != nil {
			t.Fatalf("allowlist %v -> %v: %v", tc.in, chatChoice, err)
		}
		got, _ := json.Marshal(out)
		if string(got) != tc.want {
			t.Fatalf("%v: got %s, want %s", tc.in, got, tc.want)
		}
	}
}
