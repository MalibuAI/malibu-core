package router

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/storage"
)

type usageBreakdownBody struct {
	Window      string `json:"window"`
	WindowStart string `json:"window_start"`
	Quota       struct {
		DailyTokensLimit     int64  `json:"daily_tokens_limit"`
		ResetsAt             string `json:"resets_at"`
		ConcurrencyLimit     int    `json:"concurrency_limit"`
		RequestRatePerSecond int    `json:"request_rate_per_second"`
	} `json:"quota"`
	Models []struct {
		Model            string `json:"model"`
		Requests         int64  `json:"requests"`
		FailedRequests   int64  `json:"failed_requests"`
		CompletionTokens int64  `json:"completion_tokens"`
		TotalTokens      int64  `json:"total_tokens"`
	} `json:"models"`
	RecentRequests []map[string]any `json:"recent_requests"`
	Timeseries     []struct {
		BucketStart        string `json:"bucket_start"`
		Requests           int64  `json:"requests"`
		FailedRequests     int64  `json:"failed_requests"`
		PromptTokens       int64  `json:"prompt_tokens"`
		CachedPromptTokens int64  `json:"cached_prompt_tokens"`
		CompletionTokens   int64  `json:"completion_tokens"`
		TotalTokens        int64  `json:"total_tokens"`
		Models             []struct {
			Model              string `json:"model"`
			Requests           int64  `json:"requests"`
			FailedRequests     int64  `json:"failed_requests"`
			PromptTokens       int64  `json:"prompt_tokens"`
			CachedPromptTokens int64  `json:"cached_prompt_tokens"`
			CompletionTokens   int64  `json:"completion_tokens"`
			TotalTokens        int64  `json:"total_tokens"`
		} `json:"models"`
	} `json:"timeseries"`
	Keys []map[string]any `json:"keys"`
}

func decodeUsageBreakdown(t *testing.T, raw []byte) usageBreakdownBody {
	t.Helper()
	var body usageBreakdownBody
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatalf("usage json: %v: %s", err, raw)
	}
	return body
}

// #2536: /v1/usage reports the SPEC-006 §5.5 limits, the per-model breakdown
// and the buyer's newest requests, failures included, for that buyer only.
func TestUsageReportsLimitsModelsAndRecentRequestsForTheCallerOnly(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != "/v1/chat/completions" {
			return responseWithBody(http.StatusNotFound, nil, `{}`), nil
		}
		return responseWithBody(http.StatusServiceUnavailable, markedNoProviderHeaders(), noProviderBody()), nil
	})}
	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Coordinator.BuyerURL = "http://coordinator.test"
	}, WithHTTPClient(client))
	key := createAccountAndKey(t, store, cfg, "acct_usage_breakdown")
	other := createAccountAndKey(t, store, cfg, "acct_usage_breakdown_other")

	for i := 0; i < 2; i++ {
		resp := postChat(t, h, key, `{"model":"llama","max_tokens":20,"messages":[{"role":"user","content":"secret prompt"}]}`, nil)
		if resp.Code != http.StatusServiceUnavailable {
			t.Fatalf("status=%d want 503 body=%s", resp.Code, resp.Body.String())
		}
	}

	resp := assertStatus(t, h, http.MethodGet, "/v1/usage", key, "", "1.2.3.4", http.StatusOK)
	body := decodeUsageBreakdown(t, resp.Body.Bytes())
	deadline := time.Now().Add(2 * time.Second)
	for len(body.Models) == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
		resp = assertStatus(t, h, http.MethodGet, "/v1/usage", key, "", "1.2.3.4", http.StatusOK)
		body = decodeUsageBreakdown(t, resp.Body.Bytes())
	}
	if body.Window != "today" || body.WindowStart != "2026-05-29T00:00:00Z" {
		t.Fatalf("window = %q from %q, want today from the UTC day", body.Window, body.WindowStart)
	}
	if body.Quota.ResetsAt != "2026-05-30T00:00:00Z" {
		t.Fatalf("resets_at = %q, want the next UTC midnight", body.Quota.ResetsAt)
	}
	if body.Quota.ConcurrencyLimit != cfg.Quotas.FreeAccountConcurrency || body.Quota.RequestRatePerSecond != cfg.Quotas.AccountRequestRatePerSecond {
		t.Fatalf("limits = %+v, want the configured free-tier concurrency (%d) and account rate (%d)", body.Quota, cfg.Quotas.FreeAccountConcurrency, cfg.Quotas.AccountRequestRatePerSecond)
	}
	if len(body.Models) != 1 || body.Models[0].Model != "llama" || body.Models[0].Requests != 2 || body.Models[0].FailedRequests != 2 {
		t.Fatalf("models = %+v, want two failed llama requests", body.Models)
	}
	if len(body.RecentRequests) != 2 {
		t.Fatalf("recent_requests = %+v, want 2", body.RecentRequests)
	}
	first := body.RecentRequests[0]
	if first["model"] != "llama" || first["result"] != "failure" || first["failure_reason"] != "all_providers_busy" {
		t.Fatalf("recent request = %+v, want the failed llama attempt with its reason", first)
	}
	for _, field := range []string{"request_id", "provider_id", "buyer_hash", "routed_model", "pool_id"} {
		if _, ok := first[field]; ok {
			t.Fatalf("recent request leaks %q: %+v", field, first)
		}
	}
	if len(body.Keys) != 1 {
		t.Fatalf("keys = %+v, want the one key", body.Keys)
	}
	prefix, _ := body.Keys[0]["prefix"].(string)
	keyID, _ := body.Keys[0]["key_id"].(string)
	createdAt, _ := body.Keys[0]["created_at"].(string)
	if body.Keys[0]["status"] != "active" || prefix == "" || !strings.HasPrefix(key, prefix) || keyID == "" || createdAt == "" {
		t.Fatalf("keys = %+v, want the one active key in the §5.5 shape", body.Keys)
	}
	if _, ok := body.Keys[0]["KeyHashPrefix"]; ok {
		t.Fatalf("keys use the storage field names: %+v", body.Keys)
	}
	if strings.Contains(resp.Body.String(), key) {
		t.Fatalf("usage echoes the full API key")
	}
	if strings.Contains(resp.Body.String(), "secret prompt") {
		t.Fatalf("usage echoes prompt text: %s", resp.Body.String())
	}

	otherBody := decodeUsageBreakdown(t, assertStatus(t, h, http.MethodGet, "/v1/usage", other, "", "1.2.3.4", http.StatusOK).Body.Bytes())
	if len(otherBody.Models) != 0 || len(otherBody.RecentRequests) != 0 {
		t.Fatalf("another account sees this buyer's rows: %+v", otherBody)
	}
}

func TestUsageWindowParameter(t *testing.T) {
	h, store, _, cfg := newTestHarness(t, fakeOAuth{})
	key := createAccountAndKey(t, store, cfg, "acct_usage_window")
	week := decodeUsageBreakdown(t, assertStatus(t, h, http.MethodGet, "/v1/usage?window=7d", key, "", "1.2.3.4", http.StatusOK).Body.Bytes())
	if week.Window != "7d" || week.WindowStart != fixedNow().Add(-demandTelemetryRetention).Format(time.RFC3339) {
		t.Fatalf("7d window = %q from %q, want it clamped to the kept demand rows", week.Window, week.WindowStart)
	}
	month := decodeUsageBreakdown(t, assertStatus(t, h, http.MethodGet, "/v1/usage?window=30d", key, "", "1.2.3.4", http.StatusOK).Body.Bytes())
	if month.Window != "30d" || month.WindowStart != fixedNow().Add(-demandTelemetryRetention).Format(time.RFC3339) {
		t.Fatalf("30d window = %q from %q, want it clamped to the kept demand rows", month.Window, month.WindowStart)
	}
	for _, bad := range []string{"1h", "yesterday", "7D"} {
		assertStatus(t, h, http.MethodGet, "/v1/usage?window="+bad, key, "", "1.2.3.4", http.StatusBadRequest)
	}
}

// A wholesale (SPEC-005 D1a) account is shown the limit chat admission
// enforces for it and its billing class, never the public donation cap.
func TestUsageReportsTheWholesaleAccountsOwnLimitAndBillingClass(t *testing.T) {
	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Auth.WholesaleAccountIDs = []string{"acct_usage_wholesale"}
	})
	wholesale := createAccountAndKey(t, store, cfg, "acct_usage_wholesale")
	public := createAccountAndKey(t, store, cfg, "acct_usage_public")

	var body struct {
		BillingClass string `json:"billing_class"`
		Quota        struct {
			DailyTokensLimit int64 `json:"daily_tokens_limit"`
		} `json:"quota"`
	}
	raw := assertStatus(t, h, http.MethodGet, "/v1/usage", wholesale, "", "1.2.3.4", http.StatusOK).Body.Bytes()
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatal(err)
	}
	if body.BillingClass != "wholesale_postpaid" || body.Quota.DailyTokensLimit != wholesaleAccountDailyQuota {
		t.Fatalf("wholesale usage = %+v, want wholesale_postpaid with the wholesale limit", body)
	}
	raw = assertStatus(t, h, http.MethodGet, "/v1/usage", public, "", "1.2.3.4", http.StatusOK).Body.Bytes()
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatal(err)
	}
	if body.BillingClass != "donation" || body.Quota.DailyTokensLimit != int64(cfg.Quotas.AccountDailyTokens) {
		t.Fatalf("public usage = %+v, want donation with the public cap", body)
	}
}

// Reads are capped per account: each one scans that account's demand rows.
func TestUsageReadsAreRateLimitedPerAccount(t *testing.T) {
	h, store, _, cfg := newTestHarness(t, fakeOAuth{})
	key := createAccountAndKey(t, store, cfg, "acct_usage_rate")
	other := createAccountAndKey(t, store, cfg, "acct_usage_rate_other")
	for i := 0; i < usageReadsPerMinute; i++ {
		assertStatus(t, h, http.MethodGet, "/v1/usage", key, "", "1.2.3.4", http.StatusOK)
	}
	resp := assertStatus(t, h, http.MethodGet, "/v1/usage", key, "", "1.2.3.4", http.StatusTooManyRequests)
	assertErrorCode(t, resp.Body.String(), "usage_rate_limited")
	assertStatus(t, h, http.MethodGet, "/v1/usage", other, "", "1.2.3.4", http.StatusOK)
}

// The coordinator's spent-allowance refusal is the buyer's own limit, not a
// capacity shortage, in the demand row /v1/usage shows.
func TestAllowanceExhaustedIsABuyerLimitInDemandRows(t *testing.T) {
	if got := normalizeDemandFailureReason(http.StatusTooManyRequests, "allowance_exhausted"); got != "quota_exhausted" {
		t.Fatalf("allowance_exhausted -> %q, want quota_exhausted", got)
	}
	if got := normalizeProviderFailureReason(http.StatusTooManyRequests, "allowance_exhausted"); got != "quota_exhausted" {
		t.Fatalf("provider path allowance_exhausted -> %q, want quota_exhausted", got)
	}
}

// MalibuAI/malibu#245: when >20 newest requests have 0 tokens (e.g. 402/503 bursts),
// GET /v1/usage timeseries still returns earlier buckets with real token/spend activity.
func TestUsageTimeseriesBeyondRecentLimitAndZeroTokenBursts(t *testing.T) {
	h, store, _, cfg := newTestHarness(t, fakeOAuth{})
	key := createAccountAndKey(t, store, cfg, "acct_usage_ts")
	buyerHash := demandBuyerHash(cfg.Auth.KeyHashSecret, "acct_usage_ts")
	now := fixedNow().UTC()

	// Seed an earlier request 2 days ago with real tokens, plus 25 newest 0-token failures today.
	if err := store.InsertDemandEvent(t.Context(), storage.DemandEvent{
		RequestID:        "earlier-paid",
		BuyerHash:        buyerHash,
		TrafficClass:     "paid",
		RequestedModel:   "zai-org/glm-5.3-flash",
		TerminalResult:   "success",
		PromptTokens:     1200,
		CompletionTokens: 400,
		TotalTokens:      1600,
		CreatedAt:        now.Add(-2 * 24 * time.Hour),
	}); err != nil {
		t.Fatalf("InsertDemandEvent: %v", err)
	}
	for i := 0; i < 25; i++ {
		if err := store.InsertDemandEvent(t.Context(), storage.DemandEvent{
			RequestID:      "burst-err-" + string(rune('a'+i)),
			BuyerHash:      buyerHash,
			TrafficClass:   "paid",
			RequestedModel: "zai-org/glm-5.3-flash",
			TerminalResult: "failure",
			FailureReason:  "quota_exhausted",
			CreatedAt:      now,
		}); err != nil {
			t.Fatalf("InsertDemandEvent burst %d: %v", i, err)
		}
	}

	// today: burst lands in the current UTC hour bucket
	today := decodeUsageBreakdown(t, assertStatus(t, h, http.MethodGet, "/v1/usage?window=today", key, "", "1.2.3.4", http.StatusOK).Body.Bytes())
	if len(today.RecentRequests) != usageRecentRequestsLimit {
		t.Fatalf("recent_requests=%d, want %d", len(today.RecentRequests), usageRecentRequestsLimit)
	}
	wantHour := now.Truncate(time.Hour).Format(time.RFC3339)
	foundTodayBucket := false
	for _, b := range today.Timeseries {
		if b.BucketStart == wantHour {
			foundTodayBucket = true
			if b.Requests != 25 {
				t.Fatalf("today bucket %s requests=%d, want 25", wantHour, b.Requests)
			}
		}
	}
	if !foundTodayBucket {
		t.Fatalf("today timeseries missing bucket %s: %+v", wantHour, today.Timeseries)
	}

	// 7d: clamped to 3-day demandTelemetryRetention (4 dense daily buckets: -3..0).
	// recent_requests only has the 20 newest 0-token failures, while timeseries
	// retains the earlier 2d-ago bucket with 1600 tokens and per-model breakdown.
	week := decodeUsageBreakdown(t, assertStatus(t, h, http.MethodGet, "/v1/usage?window=7d", key, "", "1.2.3.4", http.StatusOK).Body.Bytes())
	if len(week.Timeseries) != 4 {
		t.Fatalf("7d timeseries len=%d, want 4 dense daily buckets (clamped to 3d retention): %+v", len(week.Timeseries), week.Timeseries)
	}
	// day -2 is index 1 (days: -3, -2, -1, 0)
	if week.Timeseries[1].TotalTokens != 1600 || len(week.Timeseries[1].Models) != 1 || week.Timeseries[1].Models[0].Model != "zai-org/glm-5.3-flash" || week.Timeseries[1].Models[0].TotalTokens != 1600 {
		t.Fatalf("7d earlier bucket lost tokens/models: %+v", week.Timeseries[1])
	}
	if week.Timeseries[3].Requests != 25 || week.Timeseries[3].FailedRequests != 25 || week.Timeseries[3].Models[0].FailedRequests != 25 || week.Timeseries[3].Models[0].CachedPromptTokens != 0 {
		t.Fatalf("7d burst bucket=%+v, want 25 failed requests", week.Timeseries[3])
	}

	// 30d: clamped to 3-day demandTelemetryRetention (4 dense daily buckets: -3..0).
	month := decodeUsageBreakdown(t, assertStatus(t, h, http.MethodGet, "/v1/usage?window=30d", key, "", "1.2.3.4", http.StatusOK).Body.Bytes())
	if len(month.Timeseries) != 4 {
		t.Fatalf("30d timeseries len=%d, want 4 (clamped to 3d retention)", len(month.Timeseries))
	}
}
