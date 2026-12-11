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

func TestExtractVideoInputMeterFromBody(t *testing.T) {
	// Non-video request returns nil, nil.
	m, err := extractVideoInputMeterFromBody([]byte(`{"model":"m","messages":[{"role":"user","content":"hello"}]}`))
	if err != nil || m != nil {
		t.Fatalf("non-video = (%+v, %v), want (nil, nil)", m, err)
	}

	// Chat completions with two video_url parts sums duration and frames.
	body := []byte(`{
		"model":"google/gemini-2.5-pro",
		"messages":[{"role":"user","content":[
			{"type":"text","text":"summarize"},
			{"type":"video_url","video_url":{"url":"https://cdn.example/a.mp4","duration_seconds":12,"frames":24}},
			{"type":"video_url","duration_seconds":8,"video_url":{"url":"https://cdn.example/b.mp4","visual_tokens":4096}}
		]}]
	}`)
	m, err = extractVideoInputMeterFromBody(body)
	if err != nil || m == nil {
		t.Fatalf("valid video_url = (%+v, %v)", m, err)
	}
	if m.DurationSeconds != 20 || m.Frames != 24 || m.VisualTokens != 4096 {
		t.Fatalf("unexpected summed meter: %+v", m)
	}

	// Responses API input_video part.
	respBody := []byte(`{"model":"m","input":[{"role":"user","content":[{"type":"input_video","duration_seconds":5}]}]}`)
	m, err = extractVideoInputMeterFromBody(respBody)
	if err != nil || m == nil || m.DurationSeconds != 5 {
		t.Fatalf("input_video = (%+v, %v)", m, err)
	}

	// Equal top-level and nested duration_seconds on same part is not double-counted.
	samePart := []byte(`{"messages":[{"role":"user","content":[{"type":"video_url","duration_seconds":10,"video_url":{"url":"https://cdn.example/a.mp4","duration_seconds":10}}]}]}`)
	m, err = extractVideoInputMeterFromBody(samePart)
	if err != nil || m == nil || m.DurationSeconds != 10 {
		t.Fatalf("equal top/nested = (%+v, %v), want duration=10", m, err)
	}

	// Fail-closed cases: negative, float, overflow, conflicting, over-cap.
	badBodies := []string{
		`{"messages":[{"role":"user","content":[{"type":"video_url","duration_seconds":-1}]}]}`,
		`{"messages":[{"role":"user","content":[{"type":"video_url","frames":1.5}]}]}`,
		`{"messages":[{"role":"user","content":[{"type":"video_url","duration_seconds":999999999999999999999999}]}]}`,
		`{"messages":[{"role":"user","content":[{"type":"video_url","duration_seconds":10,"video_url":{"duration_seconds":12}}]}]}`,
		`{"messages":[{"role":"user","content":[{"type":"video_url","duration_seconds":3601}]}]}`,
		`{"messages":[{"role":"user","content":[{"type":"video_url","frames":3601}]}]}`,
		`{"messages":[{"role":"user","content":[{"type":"video_url","visual_tokens":10000001}]}]}`,
	}
	for _, b := range badBodies {
		if got, err := extractVideoInputMeterFromBody([]byte(b)); err == nil {
			t.Errorf("expected error for %s, got %+v", b, got)
		}
	}
}

func TestCheckVideoInputFreeTierGate(t *testing.T) {
	// Demo session blocked.
	if status, _, code, _, blocked := checkVideoInputFreeTierGate(usageSubject{DemoIdentity: "demo-1"}, "google/gemini-2.5-pro"); !blocked || status != http.StatusForbidden || code != "video_input_requires_paid_account" {
		t.Fatalf("demo session gate = (%d, %q, %v)", status, code, blocked)
	}
	// Free SKU blocked.
	if status, _, code, _, blocked := checkVideoInputFreeTierGate(usageSubject{AccountID: "acct-1"}, "meta-llama/llama-3.2-3b-instruct-free"); !blocked || status != http.StatusForbidden || code != "video_input_requires_paid_account" {
		t.Fatalf("free SKU gate = (%d, %q, %v)", status, code, blocked)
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
