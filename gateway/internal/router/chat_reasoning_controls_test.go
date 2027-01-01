package router

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/augstar/macprovider-gateway/internal/config"
)

func TestChatReasoningControlsDefaultedPrecedence(t *testing.T) {
	modelCfg := config.RouterBackendModelConfig{
		ID:                        "deepseek/deepseek-v4.1-flash",
		UpstreamID:                "deepseek/deepseek-v4.1-flash",
		Aliases:                   []string{"deepseek-v4.1-flash"},
		MaxOutputTokens:           32768,
		ContextWindow:             131072,
		Tools:                     true,
		Reasoning:                 true,
		SupportedReasoningEfforts: []string{"none", "low", "medium", "high"},
	}

	t.Run("explicit non-none effort overrides defaulted toggle", func(t *testing.T) {
		cases := []struct {
			name          string
			extra         string
			wantEffort    string
			wantSource    string
			wantDefaulted bool
		}{
			{
				name:          "reasoning_effort high with thinking adaptive",
				extra:         `,"reasoning_effort":"high","thinking":{"type":"adaptive"}`,
				wantEffort:    "high",
				wantSource:    "reasoning_effort",
				wantDefaulted: false,
			},
			{
				name:          "reasoning_effort low with thinking true",
				extra:         `,"reasoning_effort":"low","thinking":true`,
				wantEffort:    "low",
				wantSource:    "reasoning_effort",
				wantDefaulted: false,
			},
			{
				name:          "reasoning_effort high with bare thinking enabled",
				extra:         `,"reasoning_effort":"high","thinking":{"type":"enabled"}`,
				wantEffort:    "high",
				wantSource:    "reasoning_effort",
				wantDefaulted: false,
			},
			{
				name:          "reasoning_effort high with thinking enabled null budget",
				extra:         `,"reasoning_effort":"high","thinking":{"type":"enabled","budget_tokens":null}`,
				wantEffort:    "high",
				wantSource:    "reasoning_effort",
				wantDefaulted: false,
			},
			{
				name:          "reasoning_effort high with reasoning true",
				extra:         `,"reasoning_effort":"high","reasoning":true`,
				wantEffort:    "high",
				wantSource:    "reasoning_effort",
				wantDefaulted: false,
			},
			{
				name:          "reasoning_effort high with bare reasoning enabled",
				extra:         `,"reasoning_effort":"high","reasoning":{"enabled":true}`,
				wantEffort:    "high",
				wantSource:    "reasoning_effort",
				wantDefaulted: false,
			},
			{
				name:          "reasoning_effort high with reasoning enabled null max_tokens",
				extra:         `,"reasoning_effort":"high","reasoning":{"enabled":true,"max_tokens":null}`,
				wantEffort:    "high",
				wantSource:    "reasoning_effort",
				wantDefaulted: false,
			},
			{
				name:          "order independence thinking adaptive then reasoning effort high",
				extra:         `,"thinking":{"type":"adaptive"},"reasoning":{"effort":"high"}`,
				wantEffort:    "high",
				wantSource:    "reasoning",
				wantDefaulted: false,
			},
			{
				name:          "order independence thinking true then reasoning max_tokens high",
				extra:         `,"thinking":true,"reasoning":{"max_tokens":20000}`,
				wantEffort:    "high",
				wantSource:    "reasoning",
				wantDefaulted: false,
			},
			{
				name:          "defaulted toggles agree on medium and stay defaulted",
				extra:         `,"thinking":{"type":"adaptive"},"reasoning":{"enabled":true}`,
				wantEffort:    "medium",
				wantSource:    "thinking",
				wantDefaulted: true,
			},
			{
				name:          "defaulted thinking then explicit reasoning medium clears defaulted",
				extra:         `,"thinking":{"type":"adaptive"},"reasoning":{"effort":"medium"}`,
				wantEffort:    "medium",
				wantSource:    "reasoning",
				wantDefaulted: false,
			},
			{
				name:          "explicit reasoning_effort medium then defaulted thinking clears defaulted",
				extra:         `,"reasoning_effort":"medium","thinking":{"type":"adaptive"}`,
				wantEffort:    "medium",
				wantSource:    "reasoning_effort",
				wantDefaulted: false,
			},
			{
				name:          "explicit thinking high with defaulted reasoning enabled",
				extra:         `,"thinking":{"type":"enabled","budget_tokens":20000},"reasoning":{"enabled":true}`,
				wantEffort:    "high",
				wantSource:    "thinking",
				wantDefaulted: false,
			},
			{
				name:          "explicit reasoning_effort low with thinking adaptive and reasoning enabled",
				extra:         `,"reasoning_effort":"low","thinking":{"type":"adaptive"},"reasoning":true`,
				wantEffort:    "low",
				wantSource:    "reasoning_effort",
				wantDefaulted: false,
			},
			{
				name:          "thinking adaptive alone remains defaulted medium",
				extra:         `,"thinking":{"type":"adaptive"}`,
				wantEffort:    "medium",
				wantSource:    "thinking",
				wantDefaulted: true,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				raw := []byte(`{"model":"` + modelCfg.ID + `","messages":[{"role":"user","content":"hi"}]` + tc.extra + `}`)
				var rawMap map[string]json.RawMessage
				if err := json.Unmarshal(raw, &rawMap); err != nil {
					t.Fatalf("unmarshal raw: %v", err)
				}
				ctrl, err := extractChatReasoningEffortControls(rawMap)
				if err != nil {
					t.Fatalf("extractChatReasoningEffortControls unexpected error: %v", err)
				}
				if !ctrl.present || ctrl.effort != tc.wantEffort || ctrl.source != tc.wantSource || ctrl.defaulted != tc.wantDefaulted {
					t.Fatalf("got ctrl=%+v, want {effort:%q source:%q present:true defaulted:%v}", ctrl, tc.wantEffort, tc.wantSource, tc.wantDefaulted)
				}

				outBytes, _, err := buildRoutedRequestPayloadDetailed(raw, chatRequest{Model: modelCfg.ID}, modelCfg, modelCfg.UpstreamID, 256, "", nil, "")
				if err != nil {
					t.Fatalf("buildRoutedRequestPayloadDetailed unexpected error: %v", err)
				}
				var out map[string]any
				if err := json.Unmarshal(outBytes, &out); err != nil {
					t.Fatalf("unmarshal outbound payload: %v", err)
				}
				if out["reasoning_effort"] != tc.wantEffort {
					t.Fatalf("outbound reasoning_effort=%v, want %q (payload=%s)", out["reasoning_effort"], tc.wantEffort, outBytes)
				}
				if _, leaked := out["thinking"]; leaked {
					t.Fatalf("raw thinking leaked onto outbound payload: %s", outBytes)
				}
				if _, leaked := out["reasoning"]; leaked {
					t.Fatalf("raw reasoning leaked onto outbound payload: %s", outBytes)
				}
				if !spilloverBodyCompatible(modelCfg, 10, raw) {
					t.Fatalf("expected spilloverBodyCompatible to accept %s", tc.extra)
				}
			})
		}
	})

	t.Run("true conflicts still return 400 invalid_request", func(t *testing.T) {
		conflictCases := []struct {
			name        string
			extra       string
			wantContain string
		}{
			{
				name:        "reasoning_effort none vs thinking adaptive",
				extra:       `,"reasoning_effort":"none","thinking":{"type":"adaptive"}`,
				wantContain: `reasoning_effort "none" conflicts with thinking "medium"`,
			},
			{
				name:        "reasoning_effort none vs thinking true",
				extra:       `,"reasoning_effort":"none","thinking":true`,
				wantContain: `reasoning_effort "none" conflicts with thinking "medium"`,
			},
			{
				name:        "thinking adaptive vs reasoning false",
				extra:       `,"thinking":{"type":"adaptive"},"reasoning":false`,
				wantContain: `thinking "medium" conflicts with reasoning "none"`,
			},
			{
				name:        "thinking adaptive vs reasoning effort off",
				extra:       `,"thinking":{"type":"adaptive"},"reasoning":{"effort":"off"}`,
				wantContain: `thinking "medium" conflicts with reasoning "none"`,
			},
			{
				name:        "thinking adaptive vs reasoning max_tokens 0",
				extra:       `,"thinking":{"type":"adaptive"},"reasoning":{"max_tokens":0}`,
				wantContain: `thinking "medium" conflicts with reasoning "none"`,
			},
			{
				name:        "reasoning_effort high vs thinking disabled",
				extra:       `,"reasoning_effort":"high","thinking":{"type":"disabled"}`,
				wantContain: `reasoning_effort "high" conflicts with thinking "none"`,
			},
			{
				name:        "reasoning_effort high vs thinking false",
				extra:       `,"reasoning_effort":"high","thinking":false`,
				wantContain: `reasoning_effort "high" conflicts with thinking "none"`,
			},
			{
				name:        "reasoning_effort high vs thinking enabled budget 0",
				extra:       `,"reasoning_effort":"high","thinking":{"type":"enabled","budget_tokens":0}`,
				wantContain: `reasoning_effort "high" conflicts with thinking "none"`,
			},
			{
				name:        "reasoning_effort high vs thinking enabled budget 4096",
				extra:       `,"reasoning_effort":"high","thinking":{"type":"enabled","budget_tokens":4096}`,
				wantContain: `reasoning_effort "high" conflicts with thinking "medium"`,
			},
			{
				name:        "reasoning_effort low vs thinking enabled budget 20000",
				extra:       `,"reasoning_effort":"low","thinking":{"type":"enabled","budget_tokens":20000}`,
				wantContain: `reasoning_effort "low" conflicts with thinking "high"`,
			},
			{
				name:        "reasoning_effort high vs reasoning max_tokens 4096",
				extra:       `,"reasoning_effort":"high","reasoning":{"max_tokens":4096}`,
				wantContain: `reasoning_effort "high" conflicts with reasoning "medium"`,
			},
			{
				name:        "reasoning_effort high vs reasoning effort low",
				extra:       `,"reasoning_effort":"high","reasoning":{"effort":"low"}`,
				wantContain: `reasoning_effort "high" conflicts with reasoning "low"`,
			},
			{
				name:        "three-way conflict high + adaptive + low",
				extra:       `,"reasoning_effort":"high","thinking":{"type":"adaptive"},"reasoning":{"effort":"low"}`,
				wantContain: `reasoning_effort "high" conflicts with reasoning "low"`,
			},
			{
				name:        "three-way conflict explicit medium + adaptive + low",
				extra:       `,"reasoning_effort":"medium","thinking":{"type":"adaptive"},"reasoning":{"effort":"low"}`,
				wantContain: `reasoning_effort "medium" conflicts with reasoning "low"`,
			},
		}

		for _, tc := range conflictCases {
			t.Run(tc.name, func(t *testing.T) {
				raw := []byte(`{"model":"` + modelCfg.ID + `","messages":[{"role":"user","content":"hi"}]` + tc.extra + `}`)
				var rawMap map[string]json.RawMessage
				if err := json.Unmarshal(raw, &rawMap); err != nil {
					t.Fatalf("unmarshal raw: %v", err)
				}
				_, err := extractChatReasoningEffortControls(rawMap)
				var reqErr *routedClientRequestError
				if !errors.As(err, &reqErr) || reqErr.code != "invalid_request" {
					t.Fatalf("expected routedClientRequestError(invalid_request), got %#v", err)
				}
				if !strings.Contains(reqErr.message, tc.wantContain) {
					t.Fatalf("error message %q does not contain %q", reqErr.message, tc.wantContain)
				}
				_, _, buildErr := buildRoutedRequestPayloadDetailed(raw, chatRequest{Model: modelCfg.ID}, modelCfg, modelCfg.UpstreamID, 256, "", nil, "")
				if !errors.As(buildErr, &reqErr) || reqErr.code != "invalid_request" {
					t.Fatalf("buildRoutedRequestPayloadDetailed expected invalid_request, got %#v", buildErr)
				}
				if spilloverBodyCompatible(modelCfg, 10, raw) {
					t.Fatalf("expected spilloverBodyCompatible to reject %s", tc.extra)
				}
			})
		}
	})

	t.Run("model alias interaction with defaulted controls", func(t *testing.T) {
		okCases := []struct {
			name       string
			body       string
			aliasEff   string
			wantEffort string
		}{
			{
				name:       "high alias with thinking adaptive",
				body:       `{"model":"deepseek-v4.1-flash-high","thinking":{"type":"adaptive"},"messages":[{"role":"user","content":"hi"}]}`,
				aliasEff:   "high",
				wantEffort: "high",
			},
			{
				name:       "high alias with thinking true",
				body:       `{"model":"deepseek-v4.1-flash-high","thinking":true,"messages":[{"role":"user","content":"hi"}]}`,
				aliasEff:   "high",
				wantEffort: "high",
			},
			{
				name:       "low alias with bare thinking enabled",
				body:       `{"model":"deepseek-v4.1-flash-low","thinking":{"type":"enabled"},"messages":[{"role":"user","content":"hi"}]}`,
				aliasEff:   "low",
				wantEffort: "low",
			},
			{
				name:       "high alias with defaulted thinking adaptive and reasoning enabled",
				body:       `{"model":"deepseek-v4.1-flash-high","thinking":{"type":"adaptive"},"reasoning":{"enabled":true},"messages":[{"role":"user","content":"hi"}]}`,
				aliasEff:   "high",
				wantEffort: "high",
			},
			{
				name:       "high alias with matching reasoning_effort high and thinking adaptive",
				body:       `{"model":"deepseek-v4.1-flash-high","reasoning_effort":"high","thinking":{"type":"adaptive"},"messages":[{"role":"user","content":"hi"}]}`,
				aliasEff:   "high",
				wantEffort: "high",
			},
		}
		for _, tc := range okCases {
			t.Run(tc.name, func(t *testing.T) {
				rewritten, err := rewriteBodyForCandidateModelWithReasoning([]byte(tc.body), modelCfg.ID, tc.aliasEff, false)
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				var obj map[string]any
				if err := json.Unmarshal(rewritten, &obj); err != nil {
					t.Fatalf("unmarshal rewritten: %v", err)
				}
				if obj["reasoning_effort"] != tc.wantEffort {
					t.Fatalf("reasoning_effort=%v, want %q (body=%s)", obj["reasoning_effort"], tc.wantEffort, rewritten)
				}
				if _, leaked := obj["thinking"]; leaked {
					t.Fatalf("raw thinking leaked: %s", rewritten)
				}
				if _, leaked := obj["reasoning"]; leaked {
					t.Fatalf("raw reasoning leaked: %s", rewritten)
				}
			})
		}

		badCases := []struct {
			name        string
			body        string
			aliasEff    string
			wantContain string
		}{
			{
				name:        "none alias vs thinking adaptive",
				body:        `{"model":"deepseek-v4.1-flash-none","thinking":{"type":"adaptive"},"messages":[{"role":"user","content":"hi"}]}`,
				aliasEff:    "none",
				wantContain: `model alias reasoning effort "none" conflicts with explicit thinking "medium"`,
			},
			{
				name:        "high alias vs thinking enabled budget 4096",
				body:        `{"model":"deepseek-v4.1-flash-high","thinking":{"type":"enabled","budget_tokens":4096},"messages":[{"role":"user","content":"hi"}]}`,
				aliasEff:    "high",
				wantContain: `model alias reasoning effort "high" conflicts with explicit thinking "medium"`,
			},
			{
				name:        "low alias vs thinking adaptive plus explicit reasoning medium",
				body:        `{"model":"deepseek-v4.1-flash-low","thinking":{"type":"adaptive"},"reasoning":{"effort":"medium"},"messages":[{"role":"user","content":"hi"}]}`,
				aliasEff:    "low",
				wantContain: `model alias reasoning effort "low" conflicts with explicit reasoning "medium"`,
			},
			{
				name:        "high alias vs thinking adaptive plus explicit reasoning_effort low",
				body:        `{"model":"deepseek-v4.1-flash-high","thinking":{"type":"adaptive"},"reasoning_effort":"low","messages":[{"role":"user","content":"hi"}]}`,
				aliasEff:    "high",
				wantContain: `model alias reasoning effort "high" conflicts with explicit reasoning_effort "low"`,
			},
			{
				name:        "high alias vs reasoning_effort none plus thinking adaptive",
				body:        `{"model":"deepseek-v4.1-flash-high","reasoning_effort":"none","thinking":{"type":"adaptive"},"messages":[{"role":"user","content":"hi"}]}`,
				aliasEff:    "high",
				wantContain: `reasoning_effort "none" conflicts with thinking "medium"`,
			},
		}
		for _, tc := range badCases {
			t.Run(tc.name, func(t *testing.T) {
				_, err := rewriteBodyForCandidateModelWithReasoning([]byte(tc.body), modelCfg.ID, tc.aliasEff, false)
				var reqErr *routedClientRequestError
				if !errors.As(err, &reqErr) || reqErr.code != "invalid_request" {
					t.Fatalf("expected routedClientRequestError(invalid_request), got %#v", err)
				}
				if !strings.Contains(reqErr.message, tc.wantContain) {
					t.Fatalf("error message %q does not contain %q", reqErr.message, tc.wantContain)
				}
			})
		}
	})
}
