package router

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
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
