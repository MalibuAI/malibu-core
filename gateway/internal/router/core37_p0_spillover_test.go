package router

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/augstar/macprovider-gateway/internal/config"
)

func TestSpilloverBodyCompatibleEnforcesCapabilitiesAndContext(t *testing.T) {
	t.Parallel()

	baseCfg := config.RouterBackendModelConfig{
		ID:                        "model-a",
		AllowSpillover:            true,
		ContextWindow:             32768,
		Tools:                     false,
		ResponseFormat:            false,
		Reasoning:                 false,
		Vision:                    false,
		SupportedReasoningEfforts: []string{"low", "medium"},
	}

	// Plain chat within context fits.
	if !spilloverBodyCompatible(baseCfg, 1000, []byte(`{"model":"model-a","messages":[{"role":"user","content":"hi"}]}`)) {
		t.Fatal("plain chat within context should be spillover-compatible")
	}

	// tools rejected when modelCfg.Tools == false.
	toolsBody := []byte(`{"model":"model-a","tools":[{"type":"function","function":{"name":"f"}}],"messages":[{"role":"user","content":"hi"}]}`)
	if spilloverBodyCompatible(baseCfg, 1000, toolsBody) {
		t.Fatal("tools request must not spill into model without Tools capability")
	}
	withTools := baseCfg
	withTools.Tools = true
	if !spilloverBodyCompatible(withTools, 1000, toolsBody) {
		t.Fatal("tools request should spill when modelCfg.Tools is true")
	}

	// tool_choice != none rejected when modelCfg.Tools == false.
	if spilloverBodyCompatible(baseCfg, 1000, []byte(`{"model":"model-a","tool_choice":"required","messages":[{"role":"user","content":"hi"}]}`)) {
		t.Fatal("tool_choice=required must not spill into model without Tools capability")
	}
	if !spilloverBodyCompatible(baseCfg, 1000, []byte(`{"model":"model-a","tool_choice":"none","messages":[{"role":"user","content":"hi"}]}`)) {
		t.Fatal("tool_choice=none should remain compatible without Tools capability")
	}

	// response_format rejected when modelCfg.ResponseFormat == false.
	rfBody := []byte(`{"model":"model-a","response_format":{"type":"json_object"},"messages":[{"role":"user","content":"hi"}]}`)
	if spilloverBodyCompatible(baseCfg, 1000, rfBody) {
		t.Fatal("response_format request must not spill into model without ResponseFormat capability")
	}
	withRF := baseCfg
	withRF.ResponseFormat = true
	if !spilloverBodyCompatible(withRF, 1000, rfBody) {
		t.Fatal("response_format request should spill when modelCfg.ResponseFormat is true")
	}

	// reasoning_effort rejected when modelCfg.Reasoning == false or effort unsupported.
	reHigh := []byte(`{"model":"model-a","reasoning_effort":"high","messages":[{"role":"user","content":"hi"}]}`)
	reMed := []byte(`{"model":"model-a","reasoning_effort":"medium","messages":[{"role":"user","content":"hi"}]}`)
	if spilloverBodyCompatible(baseCfg, 1000, reMed) {
		t.Fatal("reasoning_effort must not spill into model without Reasoning capability")
	}
	withReasoning := baseCfg
	withReasoning.Reasoning = true
	if !spilloverBodyCompatible(withReasoning, 1000, reMed) {
		t.Fatal("supported reasoning_effort should spill when modelCfg.Reasoning is true")
	}
	if spilloverBodyCompatible(withReasoning, 1000, reHigh) {
		t.Fatal("unsupported reasoning_effort level must not spill")
	}

	// Context window check reserves max_tokens / max_completion_tokens.
	if spilloverBodyCompatible(baseCfg, 30000, []byte(`{"model":"model-a","max_tokens":8192,"messages":[{"role":"user","content":"hi"}]}`)) {
		t.Fatal("30k prompt + 8192 max_tokens must not spill into 32k context window")
	}
	if spilloverBodyCompatible(baseCfg, 30000, []byte(`{"model":"model-a","max_completion_tokens":8192,"messages":[{"role":"user","content":"hi"}]}`)) {
		t.Fatal("30k prompt + 8192 max_completion_tokens must not spill into 32k context window")
	}
	if !spilloverBodyCompatible(baseCfg, 20000, []byte(`{"model":"model-a","max_tokens":8192,"messages":[{"role":"user","content":"hi"}]}`)) {
		t.Fatal("20k prompt + 8192 max_tokens should fit in 32k context window")
	}

	// Malformed JSON fails closed.
	if spilloverBodyCompatible(baseCfg, 100, []byte(`{not json`)) {
		t.Fatal("malformed JSON must fail closed")
	}
}

func TestSpilloverHeaderAndPrivacyGates(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		values []string
		want   bool
	}{
		{"absent", nil, true},
		{"true", []string{"true"}, true},
		{"1", []string{"1"}, true},
		{"allow", []string{"allow"}, true},
		{"false", []string{"false"}, false},
		{"0", []string{"0"}, false},
		{"deny", []string{"deny"}, false},
		{"duplicate", []string{"true", "true"}, false},
	} {
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		for _, v := range tc.values {
			req.Header.Add(spilloverOptInHeader, v)
		}
		if got := spilloverHeaderAllows(req); got != tc.want {
			t.Errorf("%s: spilloverHeaderAllows = %v, want %v", tc.name, got, tc.want)
		}
	}
}
