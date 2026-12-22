package router

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/augstar/macprovider-gateway/internal/config"
)

// SPEC-006 §5.4.6 item 5 (#424): routing preferences the gateway does not
// apply are refused, not dropped, before any dispatch or charge.
func TestTopLevelProviderFieldRefusedBeforeDispatch(t *testing.T) {
	endpoints := []struct{ path, prefix string }{
		{"/v1/chat/completions", `"messages":[{"role":"user","content":"hi"}]`},
		{"/v1/responses", `"input":"hi","store":false`},
		{"/v1/messages", `"max_tokens":16,"messages":[{"role":"user","content":"hi"}]`},
	}
	endpoints = append(endpoints, struct{ path, prefix string }{"/v1/messages/count_tokens", `"messages":[{"role":"user","content":"hi"}]`})
	var calls atomic.Int64
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls.Add(1)
		return responseWithBody(http.StatusOK, nil, `{}`), nil
	})}
	const routed = "deepseek/deepseek-v4.1-flash-uncensored"
	h, store, dbPath, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
		testRouterBackendConfig("http://127.0.0.1:1", "http://127.0.0.1:1")(c)
		c.Features.AnthropicMessagesEnabled = true
		c.Features.ResponsesAPIEnabled = true
	}, WithHTTPClient(client))
	acct := "acct_provider_field"
	seq := 0

	// One account per request keeps the account request-rate limit out of it.
	post := func(path, body string) *httptest.ResponseRecorder {
		seq++
		key := createAccountAndKey(t, store, cfg, fmt.Sprintf("%s_%d", acct, seq))
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	for _, ep := range endpoints {
		for _, model := range []string{routed, "llama"} {
			for _, stream := range []string{"false", "true"} {
				for _, value := range []string{
					`{"data_collection":"deny"}`, `{"only":["a"]}`, `{"allow_fallbacks":false}`, `"a"`, `["a"]`,
				} {
					body := `{"model":"` + model + `","stream":` + stream + `,` + ep.prefix + `,"provider":` + value + `}`
					rec := post(ep.path, body)
					if rec.Code != http.StatusBadRequest {
						t.Fatalf("%s %s -> status=%d body=%s, want 400", ep.path, body, rec.Code, rec.Body.String())
					}
					var got struct {
						Type  string `json:"type"`
						Error struct {
							Type      string `json:"type"`
							Code      string `json:"code"`
							Message   string `json:"message"`
							Param     string `json:"param"`
							Retryable *bool  `json:"retryable"`
						} `json:"error"`
					}
					if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
						t.Fatalf("%s: decode %s: %v", ep.path, rec.Body.String(), err)
					}
					if got.Error.Code != "unsupported_parameter" || got.Error.Type != "invalid_request_error" ||
						got.Error.Message != providerFieldUnsupportedMessage ||
						got.Error.Retryable == nil || *got.Error.Retryable {
						t.Fatalf("%s %s -> unexpected error %s", ep.path, value, rec.Body.String())
					}
					if strings.HasPrefix(ep.path, "/v1/messages") {
						if got.Type != "error" {
							t.Fatalf("not an Anthropic error object: %s", rec.Body.String())
						}
					} else if got.Error.Param != "provider" {
						t.Fatalf("%s param=%q, want provider", ep.path, got.Error.Param)
					}
				}
			}
		}
		// A repeated or case-variant name cannot hide a preference.
		for _, field := range []string{`"Provider":{"zdr":true}`, `"provider":{"zdr":true},"provider":null`} {
			rec := post(ep.path, `{"model":"`+routed+`",`+ep.prefix+`,`+field+`}`)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("%s %s -> status=%d, want 400", ep.path, field, rec.Code)
			}
		}
	}
	if n := calls.Load(); n != 0 {
		t.Fatalf("refused requests made %d upstream or billing calls", n)
	}
	for i := 1; i <= seq; i++ {
		got := gatewaySettlementSnapshot(t, dbPath, fmt.Sprintf("%s_%d", acct, i))
		if got.usageRows != 0 || got.activeRows != 0 || got.settledRows != 0 {
			t.Fatalf("settlement after refused request %d=%+v, want empty", i, got)
		}
	}
}

func TestEmptyProviderFieldAccepted(t *testing.T) {
	for _, value := range []string{`null`, `{}`, `[]`} {
		if _, err := parseChatRequest([]byte(`{"model":"m","messages":[{"role":"user","content":"hi"}],"provider":` + value + `}`)); err != nil {
			t.Errorf("chat provider=%s: %v", value, err)
		}
		if out, err := new(responsesAdapter).translateRequest([]byte(`{"model":"m","input":"hi","provider":` + value + `}`)); err != nil || strings.Contains(string(out), "provider") {
			t.Errorf("responses provider=%s: out=%s err=%v", value, out, err)
		}
		if out, err := new(anthropicMessagesAdapter).translateRequest(nil, []byte(`{"model":"m","max_tokens":16,"messages":[{"role":"user","content":"hi"}],"provider":`+value+`}`)); err != nil || strings.Contains(string(out), "provider") {
			t.Errorf("messages provider=%s: out=%s err=%v", value, out, err)
		}
	}
	// Only the top level is a routing preference: tools and metadata may use the name.
	if _, err := parseChatRequest([]byte(`{"model":"m","messages":[{"role":"user","content":"hi"}],"metadata":{"provider":"x"}}`)); err != nil {
		t.Errorf("nested provider refused: %v", err)
	}
}

// Both swarm endpoints refuse the field too, at the top level and per agent,
// before any seat runs (SPEC-006-R029).
func TestSwarmProviderFieldRefusedBeforeAnySeat(t *testing.T) {
	var calls atomic.Int64
	client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		calls.Add(1)
		return responseWithBody(http.StatusOK, http.Header{"Content-Type": {"application/json"}},
			`{"id":"c","usage":{"prompt_tokens":3,"completion_tokens":1,"total_tokens":4},"choices":[{"message":{"content":"ok"}}]}`), nil
	})}
	h, store, dbPath, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
		c.Coordinator.BuyerURL = "http://coordinator.test"
	}, WithHTTPClient(client))
	const acct = "acct_swarm_provider"
	key := createAccountAndKey(t, store, cfg, acct)

	endpoints := []struct{ path, task string }{
		{"/v1/swarm/completions", `"task":"hi"`},
		{"/v1/swarm/batch/completions", `"tasks":["hi"]`},
	}
	body := func(task, top, agent string) string {
		return `{"swarm_type":"SequentialWorkflow",` + task + `,"agents":[{"agent_name":"a","model_name":"llama"` + agent + `}]` + top + `}`
	}
	for _, ep := range endpoints {
		for _, field := range []string{
			`,"provider":{"data_collection":"deny"}`, `,"provider":"a"`, `,"Provider":{"zdr":true}`,
			`,"provider":{"zdr":true},"provider":null`,
		} {
			for _, req := range []string{body(ep.task, field, ""), body(ep.task, "", field)} {
				resp := postSwarmJSON(t, h, ep.path, key, req, http.StatusBadRequest)
				assertErrorCode(t, resp.Body.String(), "unsupported_parameter")
				if !strings.Contains(resp.Body.String(), `"param":"provider"`) {
					t.Fatalf("%s %s: no param in %s", ep.path, req, resp.Body.String())
				}
			}
		}
	}
	if n := calls.Load(); n != 0 {
		t.Fatalf("refused swarms made %d upstream calls", n)
	}
	if got := gatewaySettlementSnapshot(t, dbPath, acct); got.usageRows != 0 || got.activeRows != 0 || got.settledRows != 0 {
		t.Fatalf("settlement after refused swarms=%+v, want empty", got)
	}
	for _, ep := range endpoints {
		for _, field := range []string{`,"provider":null`, `,"provider":{}`, `,"provider":[]`} {
			postSwarmJSON(t, h, ep.path, key, body(ep.task, field, field), http.StatusOK)
		}
	}
}
