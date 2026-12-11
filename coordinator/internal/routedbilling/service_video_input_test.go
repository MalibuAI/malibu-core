package routedbilling

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/billing"
	"github.com/augstar/macprovider-coordinator/internal/config"
)

func TestRoutedBillingServiceVideoInputAdmitAndClose(t *testing.T) {
	rateCard := map[string]config.RateCardEntry{
		"default":               {PromptCreditsPerMtok: 13_500, CompletionCreditsPerMtok: 27_000},
		"google/gemini-2.5-pro": {PromptCreditsPerMtok: 100_000, CompletionCreditsPerMtok: 200_000},
		"qwen3.5-27b":           {PromptCreditsPerMtok: 100_000, CompletionCreditsPerMtok: 200_000},
		"openai/gpt-5-vision":   {PromptCreditsPerMtok: 100_000, CompletionCreditsPerMtok: 200_000},
	}
	svc, store := newTestService(t, rateCard)
	ctx := context.Background()
	now := time.Date(2026, 12, 11, 15, 0, 0, 0, time.UTC)
	if _, err := store.BeginPrepaidPayment(ctx, billing.PrepaidPayment{
		Payer:         "0xpayer-svc",
		Nonce:         "0xnonce-svc",
		AccountID:     "acct_svc",
		PayTo:         "0xpayto",
		AmountCredits: 100_000,
		FromBlock:     1,
		ValidBefore:   now.Add(time.Hour).Unix(),
	}, now); err != nil {
		t.Fatalf("BeginPrepaidPayment: %v", err)
	}
	if err := store.CreditPrepaidPayment(ctx, "0xpayer-svc", "0xnonce-svc", "0xtx-svc", now); err != nil {
		t.Fatalf("CreditPrepaidPayment: %v", err)
	}
	store.SetVideoInputRateCard(config.VideoInputRateCard{
		"google/gemini-2.5-pro": {
			PricingMode:        config.VideoInputPricingModePerSecond,
			CreditsPerSecond:   500,
			MaxDurationSeconds: 120,
		},
		"qwen3.5-27b": {
			PricingMode:     config.VideoInputPricingModePerFrame,
			CreditsPerFrame: 100,
			MaxFrames:       60,
		},
		"openai/gpt-5-vision": {
			PricingMode:     config.VideoInputPricingModeVisualTokens,
			CreditsPerMtok:  200_000,
			MaxVisualTokens: 1_000_000,
		},
	})

	post := func(path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewBufferString(body))
		req.Header.Set("Authorization", "Bearer svc-token-test")
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		svc.ServeHTTP(rec, req)
		return rec
	}

	// 1. Unpriced model fails closed with 400 video_input_unpriced.
	rec := post(Prefix+"admit", `{"account_id":"acct_svc","request_id":"vid-unpriced","model":"default","max_prompt_tokens_bound":1000,"max_output_tokens_bound":100,"video_input":{"duration_seconds":10}}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("unpriced expected 400, got %d %s", rec.Code, rec.Body.String())
	}

	// 2. Over-cap duration fails closed with 400 invalid_video_input.
	rec = post(Prefix+"admit", `{"account_id":"acct_svc","request_id":"vid-overcap","model":"google/gemini-2.5-pro","max_prompt_tokens_bound":1000,"max_output_tokens_bound":100,"video_input":{"duration_seconds":999}}`)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "invalid_video_input") {
		t.Fatalf("overcap expected 400 invalid_video_input, got %d %s", rec.Code, rec.Body.String())
	}

	// 2b. Insufficient prepaid balance (acct-1 has only 1,000 credits) fails closed with 402.
	rec = post(Prefix+"admit", `{"account_id":"acct-1","request_id":"vid-short","model":"google/gemini-2.5-pro","max_prompt_tokens_bound":50000,"max_output_tokens_bound":5000,"video_input":{"duration_seconds":10}}`)
	if rec.Code != http.StatusPaymentRequired || !strings.Contains(rec.Body.String(), "insufficient_balance") {
		t.Fatalf("short balance expected 402 insufficient_balance, got %d %s", rec.Code, rec.Body.String())
	}

	// 3. Valid per_second admit + close with visual token deduction (zero double-billing).
	rec = post(Prefix+"admit", `{"account_id":"acct_svc","request_id":"vid-sec-1","model":"google/gemini-2.5-pro","max_prompt_tokens_bound":50000,"max_output_tokens_bound":5000,"video_input":{"duration_seconds":10}}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("per_second admit failed: %d %s", rec.Code, rec.Body.String())
	}
	var admit admitResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &admit); err != nil {
		t.Fatalf("decode admit: %v", err)
	}
	if admit.VideoPricingMode != config.VideoInputPricingModePerSecond || admit.VideoMaxUnits != 10 || admit.VideoUnitRate != 500 || admit.VideoBoundCredits != 5000 || admit.BoundCredits != 11000 {
		t.Fatalf("unexpected admit response: %+v", admit)
	}

	closeBody, _ := json.Marshal(map[string]any{
		"hold_id":           admit.HoldID,
		"prompt_tokens":     25_000,
		"completion_tokens": 2_000,
		"video_input": map[string]any{
			"duration_seconds": 6,
			"visual_tokens":    20_000,
		},
		"settle_reason": "completed",
	})
	rec = post(Prefix+"close", string(closeBody))
	if rec.Code != http.StatusOK {
		t.Fatalf("per_second close failed: %d %s", rec.Code, rec.Body.String())
	}
	var closed closeResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &closed); err != nil {
		t.Fatalf("decode close: %v", err)
	}
	// Billable text prompt = 25,000 - 20,000 = 5,000 @ 100k/mtok = 500;
	// Completion = 2,000 @ 200k/mtok = 400;
	// Video = 6 * 500 = 3,000;
	// Gross = 3,900.
	if closed.PromptTokens != 5_000 || closed.VideoVisualTokensDeducted != 20_000 || closed.VideoBilledUnits != 6 || closed.VideoCredits != 3_000 || closed.GrossCredits != 3_900 {
		t.Fatalf("unexpected close response: %+v", closed)
	}

	// 4. Valid visual_tokens admit + close (ceiling rounding).
	rec = post(Prefix+"admit", `{"account_id":"acct_svc","request_id":"vid-tok-1","model":"openai/gpt-5-vision","max_prompt_tokens_bound":10000,"max_output_tokens_bound":1000,"video_input":{"visual_tokens":10000}}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("visual_tokens admit failed: %d %s", rec.Code, rec.Body.String())
	}
	var admitTok admitResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &admitTok); err != nil {
		t.Fatalf("decode admitTok: %v", err)
	}
	if admitTok.VideoPricingMode != config.VideoInputPricingModeVisualTokens || admitTok.VideoBoundCredits != 2_000 {
		t.Fatalf("unexpected admitTok: %+v", admitTok)
	}
	closeTokBody, _ := json.Marshal(map[string]any{
		"hold_id":           admitTok.HoldID,
		"prompt_tokens":     5_000,
		"completion_tokens": 1_000,
		"video_input":       map[string]any{"visual_tokens": 4_001},
		"settle_reason":     "completed",
	})
	rec = post(Prefix+"close", string(closeTokBody))
	if rec.Code != http.StatusOK {
		t.Fatalf("visual_tokens close failed: %d %s", rec.Code, rec.Body.String())
	}
	var closedTok closeResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &closedTok); err != nil {
		t.Fatalf("decode closedTok: %v", err)
	}
	// ceil(4001 * 200_000 / 1_000_000) = ceil(800.2) = 801 video credits.
	// billable text prompt = 5000 - 4001 = 999 @ 100k/mtok = ceil(99.9) = 100; completion = 1000 @ 200k/mtok = 200 -> text 300.
	// gross = 1101.
	if closedTok.VideoCredits != 801 || closedTok.PromptTokens != 999 || closedTok.GrossCredits != 1_101 {
		t.Fatalf("unexpected visual_tokens close: %+v", closedTok)
	}
}
