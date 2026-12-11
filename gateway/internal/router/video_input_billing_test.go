package router

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/settlement/journal"
)

func TestRequestHasVideoInputPartsAndVerifiedMeterValidation(t *testing.T) {
	// Non-video request returns false, nil.
	has, err := requestHasVideoInputParts([]byte(`{"model":"m","messages":[{"role":"user","content":"hello"}]}`))
	if err != nil || has {
		t.Fatalf("non-video = (%v, %v), want (false, nil)", has, err)
	}

	// Chat completions video_url part detected.
	has, err = requestHasVideoInputParts([]byte(`{"model":"m","messages":[{"role":"user","content":[{"type":"video_url","video_url":{"url":"https://cdn.example/a.mp4"}}]}]}`))
	if err != nil || !has {
		t.Fatalf("video_url = (%v, %v), want (true, nil)", has, err)
	}

	// Responses API input_video part detected.
	has, err = requestHasVideoInputParts([]byte(`{"model":"m","input":[{"role":"user","content":[{"type":"input_video","video_url":"https://cdn.example/a.mp4"}]}]}`))
	if err != nil || !has {
		t.Fatalf("input_video = (%v, %v), want (true, nil)", has, err)
	}

	// Nested/malformed video_url without type is still detected fail-closed.
	has, err = requestHasVideoInputParts([]byte(`{"model":"m","messages":[{"role":"user","content":[{"type":"text","text":"hi","video_url":{"url":"https://cdn.example/a.mp4"}}]}]}`))
	if err != nil || !has {
		t.Fatalf("nested video_url without type = (%v, %v), want (true, nil)", has, err)
	}

	// JSON Unicode-escaped video_url / input_video keys cannot bypass detection.
	has, err = requestHasVideoInputParts([]byte(`{"model":"m","messages":[{"role":"user","content":[{"type":"video\u005furl","video\u005furl":{"url":"https://cdn.example/a.mp4"}}]}]}`))
	if err != nil || !has {
		t.Fatalf("unicode-escaped video_url = (%v, %v), want (true, nil)", has, err)
	}

	// Tool/function schemas with a "video_url" or "input_video" parameter name must NOT trigger video rejection.
	toolsBody := []byte(`{
		"model":"m",
		"messages":[{"role":"user","content":"call the downloader"}],
		"tools":[{"type":"function","function":{"name":"fetch_clip","parameters":{"type":"object","properties":{"video_url":{"type":"string"},"input_video":{"type":"string"}}}}}]
	}`)
	has, err = requestHasVideoInputParts(toolsBody)
	if err != nil || has {
		t.Fatalf("tools schema with video_url param = (%v, %v), want (false, nil)", has, err)
	}

	// Server-verified context round-trip + defensive copy.
	inc := true
	orig := &routedVideoInputPayload{DurationSeconds: 15, Frames: 30, VisualTokensIncludedInPrompt: &inc}
	ctx := withVerifiedVideoInputMeter(context.Background(), orig)
	orig.DurationSeconds = 1 // mutate caller copy
	got := verifiedVideoInputMeterFromContext(ctx)
	if got == nil || got.DurationSeconds != 15 || got.Frames != 30 {
		t.Fatalf("verified meter round-trip failed: %+v", got)
	}
	if err := validateVerifiedVideoInputMeter(got); err != nil {
		t.Fatalf("valid verified meter rejected: %v", err)
	}

	// Fail-closed validation on empty, negative, or over-cap verified meters.
	badMeters := []*routedVideoInputPayload{
		{},
		{DurationSeconds: -1},
		{Frames: -1},
		{VisualTokens: -1},
		{DurationSeconds: maxGatewayVideoInputDurationSeconds + 1},
		{Frames: maxGatewayVideoInputFrames + 1},
		{VisualTokens: maxGatewayVideoInputVisualTokens + 1},
	}
	for _, bm := range badMeters {
		if err := validateVerifiedVideoInputMeter(bm); err == nil {
			t.Errorf("expected error for invalid verified meter %+v", bm)
		}
	}
}

func TestCheckVideoInputFreeTierGate(t *testing.T) {
	// Demo session blocked.
	if status, _, code, _, blocked := checkVideoInputFreeTierGate(usageSubject{DemoIdentity: "demo-1"}, "google/gemini-2.5-pro"); !blocked || status != http.StatusForbidden || code != "video_input_requires_paid_account" {
		t.Fatalf("demo session gate = (%d, %q, %v)", status, code, blocked)
	}
	// Declared $0 free SKU blocked (SPEC-005 §2.1a D1a).
	if status, _, code, _, blocked := checkVideoInputFreeTierGate(usageSubject{AccountID: "acct-1"}, "mlx-community/llama-3.2-3b-instruct-4bit-free"); !blocked || status != http.StatusForbidden || code != "video_input_requires_paid_account" {
		t.Fatalf("declared free SKU gate = (%d, %q, %v)", status, code, blocked)
	}
	// Non-declared -free model ID (bills as paid model per D1a) is NOT blocked by free-SKU check.
	if _, _, _, _, blocked := checkVideoInputFreeTierGate(usageSubject{AccountID: "acct-1"}, "google/gemini-2.5-pro-free"); blocked {
		t.Fatal("non-declared -free paid model should not be blocked by free-SKU gate")
	}
	// Funded paid account + paid model allowed.
	if _, _, _, _, blocked := checkVideoInputFreeTierGate(usageSubject{AccountID: "acct-1"}, "google/gemini-2.5-pro"); blocked {
		t.Fatal("paid account on paid model should not be blocked")
	}
}

func TestScrubRoutedUsageDetailedAndHeaders(t *testing.T) {
	out, p, cached, visual, c, ok := scrubRoutedUsageDetailed(json.RawMessage(`{
		"prompt_tokens": 2650,
		"completion_tokens": 120,
		"prompt_tokens_details": {"cached_tokens": 50, "video_tokens": 2600}
	}`))
	if !ok || p != 2650 || cached != 50 || visual != 2600 || c != 120 {
		t.Fatalf("scrubRoutedUsageDetailed = (%d,%d,%d,%d,%v)", p, cached, visual, c, ok)
	}
	details, _ := out["prompt_tokens_details"].(map[string]any)
	if details["video_tokens"] != int64(2600) {
		t.Fatalf("expected prompt_tokens_details.video_tokens=2600, got %+v", details)
	}

	h := http.Header{}
	writeVideoInputUsageHeaders(h, "per_second", 12, 6000)
	if h.Get(videoPricingModeHeader) != "per_second" || h.Get(videoBilledUnitsHeader) != "12" || h.Get(videoCreditsHeader) != "6000" {
		t.Fatalf("unexpected video headers: %+v", h)
	}
}

func TestRedriveRoutedCloseEffectCarriesVideoInput(t *testing.T) {
	var gotCloseBody []byte
	coord := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == routedBillingClosePath {
			gotCloseBody, _ = io.ReadAll(r.Body)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"charge_id":1,"hold_id":"rh_vid_1","request_id":"req_vid_1","gross_credits":4000,"video_pricing_mode":"per_second","video_billed_units":8,"video_credits":4000}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer coord.Close()

	srv := newCoordinatorTLSServer(t, func(cfg *config.Config) {
		cfg.Coordinator.BuyerURL = coord.URL
	})

	included := true
	rec := journal.Record{
		Version:                    journal.RecordVersion,
		Kind:                       journal.KindEffect,
		AccountID:                  "acct_vid",
		RequestID:                  "req_vid_1",
		Effect:                     journal.EffectRoutedClose,
		RoutedHoldID:               "rh_vid_1",
		PromptTokens:               1000,
		CompletionTokens:           200,
		RoutedSettleReason:         "completed",
		RoutedVideoDurationSeconds: 8,
		RoutedVideoVisualTokens:    800,
		RoutedVideoVisualIncluded:  &included,
	}
	outcome, err := srv.redriveRoutedCloseEffect(context.Background(), srv.journal, rec)
	if err != nil || outcome != journal.RecoveredSettled {
		t.Fatalf("redriveRoutedCloseEffect = (%q, %v)", outcome, err)
	}
	var decoded routedBillingCloseRequest
	if err := json.Unmarshal(gotCloseBody, &decoded); err != nil {
		t.Fatalf("decode close body: %v", err)
	}
	if decoded.VideoInput == nil || decoded.VideoInput.DurationSeconds != 8 || decoded.VideoInput.VisualTokens != 800 || decoded.VideoInput.VisualTokensIncludedInPrompt == nil || !*decoded.VideoInput.VisualTokensIncludedInPrompt {
		t.Fatalf("unexpected redriven video_input: %+v", decoded.VideoInput)
	}
}

// ADR-002 drift lock: declaredFreeVideoModels in gateway must stay identical to
// wholesaleFreeModels in coordinator/internal/billing/formula.go.
func TestDeclaredFreeVideoModelsMatchCoordinatorWholesaleFreeModels(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "coordinator", "internal", "billing", "formula.go"))
	if err != nil {
		t.Fatal(err)
	}
	src := string(raw)
	start := strings.Index(src, "var wholesaleFreeModels = map[string]struct{}{")
	if start < 0 {
		t.Fatal("wholesaleFreeModels not found in coordinator billing")
	}
	end := strings.Index(src[start:], "\n}\n")
	if end < 0 {
		t.Fatal("wholesaleFreeModels block not terminated")
	}
	coordModels := map[string]struct{}{}
	for _, m := range regexp.MustCompile(`"([^"]+)":\s*\{\}`).FindAllStringSubmatch(src[start:start+end], -1) {
		coordModels[m[1]] = struct{}{}
	}
	if len(coordModels) != len(declaredFreeVideoModels) {
		t.Fatalf("declaredFreeVideoModels=%v != coordinator wholesaleFreeModels=%v", declaredFreeVideoModels, coordModels)
	}
	for k := range coordModels {
		if _, ok := declaredFreeVideoModels[k]; !ok {
			t.Fatalf("missing coordinator free model %q in declaredFreeVideoModels", k)
		}
	}
}

// End-to-end integration test showing the #63 handoff contract:
// withVerifiedVideoInputMeter attaches server-probed dimensions to the request
// context, dispatchRoutedChat forwards video_input on admit & close, stamps
// X-Malibu-Video-* headers on completion, and settles at bound when upstream
// omits usage (completed_without_usage).
func TestDispatchRoutedChatWithVerifiedVideoInputMeter(t *testing.T) {
	var (
		admitReqs []routedBillingAdmitRequest
		closeReqs []routedBillingCloseRequest
		omitUsage bool
	)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if omitUsage {
			_, _ = w.Write([]byte(`{"id":"up-2","object":"chat.completion","model":"gemini","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"id":"up-1","object":"chat.completion","model":"gemini","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":2650,"completion_tokens":20,"prompt_tokens_details":{"cached_tokens":0,"video_tokens":2600}}}`))
	}))
	defer upstream.Close()

	coord := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case routedBillingAdmitPath:
			var req routedBillingAdmitRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			admitReqs = append(admitReqs, req)
			_ = json.NewEncoder(w).Encode(routedBillingAdmitResponse{
				HoldID:                      "rh_vid_int",
				AccountID:                   req.AccountID,
				RequestID:                   req.RequestID,
				Model:                       req.Model,
				NormalizedModel:             req.Model,
				Funding:                     "prepaid",
				Day:                         req.Day,
				BoundCredits:                10_000,
				PromptRatePerMtok:           100_000,
				CompletionRateMtok:          200_000,
				GlobalMultiplierPPM:         1_000_000,
				VideoPricingMode:            "per_second",
				VideoMaxUnits:               10,
				VideoUnitRate:               500,
				VideoBoundCredits:           5_000,
				VideoVisualIncludedInPrompt: true,
			})
		case routedBillingClosePath:
			var req routedBillingCloseRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			closeReqs = append(closeReqs, req)
			billed := int64(10)
			if req.VideoInput != nil && req.VideoInput.DurationSeconds > 0 {
				billed = req.VideoInput.DurationSeconds
			}
			_ = json.NewEncoder(w).Encode(routedBillingCloseResponse{
				ChargeID:         1,
				HoldID:           req.HoldID,
				RequestID:        "req-vid-int",
				VideoPricingMode: "per_second",
				VideoBilledUnits: billed,
				VideoCredits:     billed * 500,
				GrossCredits:     billed*500 + 100,
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer coord.Close()

	modelCfg := config.RouterBackendModelConfig{
		ID:              "google/gemini-2.5-pro",
		UpstreamID:      "gemini",
		BaseURL:         upstream.URL,
		APIKey:          "test-key",
		ContextWindow:   65536,
		MaxOutputTokens: 4096,
	}
	srv := newCoordinatorTLSServer(t, func(cfg *config.Config) {
		cfg.Coordinator.BuyerURL = coord.URL
		cfg.RouterBackend.Enabled = true
		cfg.RouterBackend.Models = []config.RouterBackendModelConfig{modelCfg}
	})

	rawBody := []byte(`{"model":"google/gemini-2.5-pro","max_tokens":64,"messages":[{"role":"user","content":"describe video"}]}`)
	var chat chatRequest
	if err := json.Unmarshal(rawBody, &chat); err != nil {
		t.Fatal(err)
	}
	subject := usageSubject{AccountID: "acct_vid_int", KeyID: "key_vid_int"}

	// Case 1: completed with usage (includes upstream video_tokens=2600).
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	req = req.WithContext(withVerifiedVideoInputMeter(req.Context(), &routedVideoInputPayload{DurationSeconds: 10}))
	rec := httptest.NewRecorder()
	handled := srv.dispatchRoutedChat(rec, req, modelCfg, subject, rawBody, chat, &demandTelemetryState{}, false, false, nil)
	if !handled || rec.Code != http.StatusOK {
		t.Fatalf("case 1: handled=%v code=%d body=%s", handled, rec.Code, rec.Body.String())
	}
	if rec.Header().Get(videoPricingModeHeader) != "per_second" || rec.Header().Get(videoBilledUnitsHeader) != "10" || rec.Header().Get(videoCreditsHeader) != "5000" {
		t.Fatalf("case 1 headers = %+v", rec.Header())
	}
	if len(admitReqs) != 1 || admitReqs[0].VideoInput == nil || admitReqs[0].VideoInput.DurationSeconds != 10 {
		t.Fatalf("case 1 admitReqs = %+v", admitReqs)
	}
	if len(closeReqs) != 1 || closeReqs[0].VideoInput == nil || closeReqs[0].VideoInput.DurationSeconds != 10 || closeReqs[0].VideoInput.VisualTokens != 2600 || closeReqs[0].UseBound {
		t.Fatalf("case 1 closeReqs = %+v", closeReqs)
	}

	// Case 2: completed_without_usage settles with UseBound=true (full text+video bound).
	omitUsage = true
	req2 := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	req2 = req2.WithContext(withVerifiedVideoInputMeter(req2.Context(), &routedVideoInputPayload{DurationSeconds: 10}))
	rec2 := httptest.NewRecorder()
	handled2 := srv.dispatchRoutedChat(rec2, req2, modelCfg, subject, rawBody, chat, &demandTelemetryState{}, false, false, nil)
	if !handled2 || rec2.Code != http.StatusOK {
		t.Fatalf("case 2: handled=%v code=%d body=%s", handled2, rec2.Code, rec2.Body.String())
	}
	if len(closeReqs) != 2 || !closeReqs[1].UseBound || closeReqs[1].SettleReason != "completed_without_usage" {
		t.Fatalf("case 2 expected UseBound=true completed_without_usage, got %+v", closeReqs)
	}

	// Case 3: Demo session with video_url part and NO meter still hits free-tier gate (403) before meter check.
	demoBody := []byte(`{"model":"google/gemini-2.5-pro","max_tokens":64,"messages":[{"role":"user","content":[{"type":"video_url","video_url":{"url":"https://cdn.example/v.mp4"}}]}]}`)
	req3 := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	rec3 := httptest.NewRecorder()
	handled3 := srv.dispatchRoutedChat(rec3, req3, modelCfg, usageSubject{DemoIdentity: "demo-1"}, demoBody, chat, &demandTelemetryState{}, false, false, nil)
	if !handled3 || rec3.Code != http.StatusForbidden || !strings.Contains(rec3.Body.String(), "video_input_requires_paid_account") {
		t.Fatalf("case 3 demo+no-meter: handled=%v code=%d body=%s", handled3, rec3.Code, rec3.Body.String())
	}
}
