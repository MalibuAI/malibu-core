package plansapi

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/billing"
	"github.com/augstar/macprovider-coordinator/internal/config"
	"github.com/augstar/macprovider-coordinator/internal/requestlog"
	"github.com/rs/zerolog"
)

func openTestBillingStore(t *testing.T) *billing.Store {
	t.Helper()
	rl, err := requestlog.OpenStore(filepath.Join(t.TempDir(), "billing.db"))
	if err != nil {
		t.Fatalf("open requestlog store: %v", err)
	}
	t.Cleanup(func() { _ = rl.Close() })
	store, err := billing.NewStore(rl.DB())
	if err != nil {
		t.Fatalf("open billing store: %v", err)
	}
	return store
}

func seedDeposit(t *testing.T, store *billing.Store, accountID, nonce string, credits int64, now time.Time) {
	t.Helper()
	ctx := context.Background()
	payer := "0xpayer-" + accountID
	if _, err := store.BeginPrepaidPayment(ctx, billing.PrepaidPayment{
		Payer:         payer,
		Nonce:         nonce,
		AccountID:     accountID,
		PayTo:         "0xrecipient",
		AmountCredits: credits,
		FromBlock:     1,
		ValidBefore:   now.Add(time.Hour).Unix(),
	}, now); err != nil {
		t.Fatalf("BeginPrepaidPayment: %v", err)
	}
	if err := store.CreditPrepaidPayment(ctx, payer, nonce, "0xtx-"+nonce, now); err != nil {
		t.Fatalf("CreditPrepaidPayment: %v", err)
	}
}

func TestPlansHandlerLifecycle(t *testing.T) {
	store := openTestBillingStore(t)
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	h := NewHandler(Deps{
		GatewayServiceToken: "gw-secret-token",
		Store:               store,
		Logger:              zerolog.Nop(),
		Now:                 func() time.Time { return now },
	})

	// Unauthorized request rejected.
	unauthRec := httptest.NewRecorder()
	h.ServeHTTP(unauthRec, httptest.NewRequest(http.MethodGet, PlansPrefix+"catalog", nil))
	if unauthRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without bearer, got %d", unauthRec.Code)
	}

	// GET /internal/plans/catalog returns 4 v3 tiers.
	catReq := httptest.NewRequest(http.MethodGet, PlansPrefix+"catalog", nil)
	catReq.Header.Set("Authorization", "Bearer gw-secret-token")
	catRec := httptest.NewRecorder()
	h.ServeHTTP(catRec, catReq)
	if catRec.Code != http.StatusOK {
		t.Fatalf("catalog status=%d body=%s", catRec.Code, catRec.Body.String())
	}
	var catResp struct {
		Plans []billing.PlanSpec `json:"plans"`
	}
	if err := json.Unmarshal(catRec.Body.Bytes(), &catResp); err != nil {
		t.Fatalf("unmarshal catalog: %v", err)
	}
	if len(catResp.Plans) != 4 || catResp.Plans[0].Tier != "starter" || catResp.Plans[3].Tier != "max" {
		t.Fatalf("unexpected catalog: %+v", catResp.Plans)
	}

	// GET /internal/plans/me with no plan yet.
	meReq := httptest.NewRequest(http.MethodGet, PlansPrefix+"me", nil)
	meReq.Header.Set("Authorization", "Bearer gw-secret-token")
	meReq.Header.Set(AccountIDHeader, "acct_plans_1")
	meRec := httptest.NewRecorder()
	h.ServeHTTP(meRec, meReq)
	if meRec.Code != http.StatusOK {
		t.Fatalf("me status=%d body=%s", meRec.Code, meRec.Body.String())
	}
	var meResp billing.PlanAccountSummary
	if err := json.Unmarshal(meRec.Body.Bytes(), &meResp); err != nil {
		t.Fatalf("unmarshal me: %v", err)
	}
	if meResp.Active || meResp.PaidCredits != 0 {
		t.Fatalf("expected inactive empty summary, got %+v", meResp)
	}

	// POST /internal/plans/subscribe without deposit -> 402.
	subReq := httptest.NewRequest(http.MethodPost, PlansPrefix+"subscribe", bytes.NewBufferString(`{"tier":"builder"}`))
	subReq.Header.Set("Authorization", "Bearer gw-secret-token")
	subReq.Header.Set(AccountIDHeader, "acct_plans_1")
	subRec := httptest.NewRecorder()
	h.ServeHTTP(subRec, subReq)
	if subRec.Code != http.StatusPaymentRequired {
		t.Fatalf("expected 402 insufficient deposit, got %d body=%s", subRec.Code, subRec.Body.String())
	}
	if !bytes.Contains(subRec.Body.Bytes(), []byte("Stripe card")) {
		t.Fatalf("expected 402 body to mention Stripe card top-up rail, got %s", subRec.Body.String())
	}

	// Deposit $19 and subscribe builder -> 200.
	seedDeposit(t, store, "acct_plans_1", "nonce_1", 19_000_000, now)
	subReq2 := httptest.NewRequest(http.MethodPost, PlansPrefix+"subscribe", bytes.NewBufferString(`{"tier":"builder"}`))
	subReq2.Header.Set("Authorization", "Bearer gw-secret-token")
	subReq2.Header.Set(AccountIDHeader, "acct_plans_1")
	subRec2 := httptest.NewRecorder()
	h.ServeHTTP(subRec2, subReq2)
	if subRec2.Code != http.StatusOK {
		t.Fatalf("subscribe status=%d body=%s", subRec2.Code, subRec2.Body.String())
	}
	var subSummary billing.PlanAccountSummary
	if err := json.Unmarshal(subRec2.Body.Bytes(), &subSummary); err != nil {
		t.Fatalf("unmarshal subscribe summary: %v", err)
	}
	if !subSummary.Active || subSummary.Subscription == nil || subSummary.Subscription.Tier != "builder" || subSummary.Subscription.AutoRenew {
		t.Fatalf("unexpected subscribe summary (expected default auto_renew=false): %+v", subSummary)
	}

	// POST /internal/plans/cancel -> 200, auto_renew=false, still active.
	cancelReq := httptest.NewRequest(http.MethodPost, PlansPrefix+"cancel", nil)
	cancelReq.Header.Set("Authorization", "Bearer gw-secret-token")
	cancelReq.Header.Set(AccountIDHeader, "acct_plans_1")
	cancelRec := httptest.NewRecorder()
	h.ServeHTTP(cancelRec, cancelReq)
	if cancelRec.Code != http.StatusOK {
		t.Fatalf("cancel status=%d body=%s", cancelRec.Code, cancelRec.Body.String())
	}
	var cancelSummary billing.PlanAccountSummary
	if err := json.Unmarshal(cancelRec.Body.Bytes(), &cancelSummary); err != nil {
		t.Fatalf("unmarshal cancel summary: %v", err)
	}
	if !cancelSummary.Active || cancelSummary.Subscription == nil || cancelSummary.Subscription.AutoRenew {
		t.Fatalf("expected active subscription with auto_renew=false, got %+v", cancelSummary)
	}

	// POST /internal/plans/cancel on account without plan -> 404.
	cancelMissingReq := httptest.NewRequest(http.MethodPost, PlansPrefix+"cancel", nil)
	cancelMissingReq.Header.Set("Authorization", "Bearer gw-secret-token")
	cancelMissingReq.Header.Set(AccountIDHeader, "acct_no_plan")
	cancelMissingRec := httptest.NewRecorder()
	h.ServeHTTP(cancelMissingRec, cancelMissingReq)
	if cancelMissingRec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for cancel without active plan, got %d", cancelMissingRec.Code)
	}
}

func TestPlansHandlerIdempotencyConflictsAndBodyLimits(t *testing.T) {
	store := openTestBillingStore(t)
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	h := NewHandler(Deps{
		GatewayServiceToken: "gw-secret-token",
		Store:               store,
		Logger:              zerolog.Nop(),
		Now:                 func() time.Time { return now },
	})

	seedDeposit(t, store, "acct_h2", "nonce_h2", 60_000_000, now)

	// 1. Subscribe with Idempotency-Key -> 200; retry with same key -> 200 without double-commit.
	for i := 0; i < 2; i++ {
		req := httptest.NewRequest(http.MethodPost, PlansPrefix+"subscribe", bytes.NewBufferString(`{"tier":"builder"}`))
		req.Header.Set("Authorization", "Bearer gw-secret-token")
		req.Header.Set(AccountIDHeader, "acct_h2")
		req.Header.Set("Idempotency-Key", "idem-key-abc")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("attempt %d status=%d body=%s", i, rec.Code, rec.Body.String())
		}
		var sum billing.PlanAccountSummary
		if err := json.Unmarshal(rec.Body.Bytes(), &sum); err != nil {
			t.Fatalf("unmarshal summary: %v", err)
		}
		if sum.CommittedCredits != 19_000_000 {
			t.Fatalf("attempt %d expected committed=19_000_000, got %d", i, sum.CommittedCredits)
		}
	}

	// 2. Same-tier early renewal without matching idempotency key -> 409 plan_already_active.
	earlyReq := httptest.NewRequest(http.MethodPost, PlansPrefix+"subscribe", bytes.NewBufferString(`{"tier":"builder"}`))
	earlyReq.Header.Set("Authorization", "Bearer gw-secret-token")
	earlyReq.Header.Set(AccountIDHeader, "acct_h2")
	earlyRec := httptest.NewRecorder()
	h.ServeHTTP(earlyRec, earlyReq)
	if earlyRec.Code != http.StatusConflict || !strings.Contains(earlyRec.Body.String(), "plan_already_active") {
		t.Fatalf("expected 409 plan_already_active, got %d body=%s", earlyRec.Code, earlyRec.Body.String())
	}

	// 3. Downgrade -> 409 plan_downgrade_not_allowed.
	downReq := httptest.NewRequest(http.MethodPost, PlansPrefix+"subscribe", bytes.NewBufferString(`{"tier":"starter"}`))
	downReq.Header.Set("Authorization", "Bearer gw-secret-token")
	downReq.Header.Set(AccountIDHeader, "acct_h2")
	downRec := httptest.NewRecorder()
	h.ServeHTTP(downRec, downReq)
	if downRec.Code != http.StatusConflict || !strings.Contains(downRec.Body.String(), "plan_downgrade_not_allowed") {
		t.Fatalf("expected 409 plan_downgrade_not_allowed, got %d body=%s", downRec.Code, downRec.Body.String())
	}

	// 4. Oversized body on subscribe and cancel -> 413.
	oversized := `{"tier":"` + strings.Repeat("a", maxRequestBodyBytes+100) + `"}`
	for _, route := range []string{"subscribe", "cancel"} {
		req := httptest.NewRequest(http.MethodPost, PlansPrefix+route, strings.NewReader(oversized))
		req.Header.Set("Authorization", "Bearer gw-secret-token")
		req.Header.Set(AccountIDHeader, "acct_h2")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("%s oversized expected 413, got %d body=%s", route, rec.Code, rec.Body.String())
		}
	}

	// 5. Cancel rejects unknown fields / malformed JSON with 400, accepts {} with 200.
	badCancel := httptest.NewRequest(http.MethodPost, PlansPrefix+"cancel", strings.NewReader(`{"extra":true}`))
	badCancel.Header.Set("Authorization", "Bearer gw-secret-token")
	badCancel.Header.Set(AccountIDHeader, "acct_h2")
	badCancelRec := httptest.NewRecorder()
	h.ServeHTTP(badCancelRec, badCancel)
	if badCancelRec.Code != http.StatusBadRequest {
		t.Fatalf("cancel unknown field expected 400, got %d body=%s", badCancelRec.Code, badCancelRec.Body.String())
	}

	okCancel := httptest.NewRequest(http.MethodPost, PlansPrefix+"cancel", strings.NewReader(`{}`))
	okCancel.Header.Set("Authorization", "Bearer gw-secret-token")
	okCancel.Header.Set(AccountIDHeader, "acct_h2")
	okCancelRec := httptest.NewRecorder()
	h.ServeHTTP(okCancelRec, okCancel)
	if okCancelRec.Code != http.StatusOK {
		t.Fatalf("cancel {} expected 200, got %d body=%s", okCancelRec.Code, okCancelRec.Body.String())
	}
}

func TestPlansHandlerIdempotencyConflict(t *testing.T) {
	store := openTestBillingStore(t)
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	h := NewHandler(Deps{
		GatewayServiceToken: "gw-secret-token",
		Store:               store,
		Logger:              zerolog.Nop(),
		Now:                 func() time.Time { return now },
	})

	seedDeposit(t, store, "acct_h_idem", "nonce_h_idem", 200_000_000, now)

	// Initial subscribe: starter with default auto_renew=false and Idempotency-Key: K.
	firstReq := httptest.NewRequest(http.MethodPost, PlansPrefix+"subscribe", bytes.NewBufferString(`{"tier":"starter"}`))
	firstReq.Header.Set("Authorization", "Bearer gw-secret-token")
	firstReq.Header.Set(AccountIDHeader, "acct_h_idem")
	firstReq.Header.Set("Idempotency-Key", "K")
	firstRec := httptest.NewRecorder()
	h.ServeHTTP(firstRec, firstReq)
	if firstRec.Code != http.StatusOK {
		t.Fatalf("first subscribe expected 200, got %d body=%s", firstRec.Code, firstRec.Body.String())
	}

	// Replay Idempotency-Key: K with different tier (max) -> 409 plan_idempotency_conflict.
	tierConflictReq := httptest.NewRequest(http.MethodPost, PlansPrefix+"subscribe", bytes.NewBufferString(`{"tier":"max"}`))
	tierConflictReq.Header.Set("Authorization", "Bearer gw-secret-token")
	tierConflictReq.Header.Set(AccountIDHeader, "acct_h_idem")
	tierConflictReq.Header.Set("Idempotency-Key", "K")
	tierConflictRec := httptest.NewRecorder()
	h.ServeHTTP(tierConflictRec, tierConflictReq)
	if tierConflictRec.Code != http.StatusConflict || !strings.Contains(tierConflictRec.Body.String(), "plan_idempotency_conflict") {
		t.Fatalf("tier mismatch expected 409 plan_idempotency_conflict, got %d body=%s", tierConflictRec.Code, tierConflictRec.Body.String())
	}

	// Replay Idempotency-Key: K with same tier (starter) but different auto_renew (true) -> 409 plan_idempotency_conflict.
	renewConflictReq := httptest.NewRequest(http.MethodPost, PlansPrefix+"subscribe", bytes.NewBufferString(`{"tier":"starter","auto_renew":true}`))
	renewConflictReq.Header.Set("Authorization", "Bearer gw-secret-token")
	renewConflictReq.Header.Set(AccountIDHeader, "acct_h_idem")
	renewConflictReq.Header.Set("Idempotency-Key", "K")
	renewConflictRec := httptest.NewRecorder()
	h.ServeHTTP(renewConflictRec, renewConflictReq)
	if renewConflictRec.Code != http.StatusConflict || !strings.Contains(renewConflictRec.Body.String(), "plan_idempotency_conflict") {
		t.Fatalf("auto_renew mismatch expected 409 plan_idempotency_conflict, got %d body=%s", renewConflictRec.Code, renewConflictRec.Body.String())
	}

	// Verify active plan is still starter with auto_renew=false and committed_credits=9_000_000.
	meReq := httptest.NewRequest(http.MethodGet, PlansPrefix+"me", nil)
	meReq.Header.Set("Authorization", "Bearer gw-secret-token")
	meReq.Header.Set(AccountIDHeader, "acct_h_idem")
	meRec := httptest.NewRecorder()
	h.ServeHTTP(meRec, meReq)
	if meRec.Code != http.StatusOK {
		t.Fatalf("me expected 200, got %d body=%s", meRec.Code, meRec.Body.String())
	}
	var sum billing.PlanAccountSummary
	if err := json.Unmarshal(meRec.Body.Bytes(), &sum); err != nil {
		t.Fatalf("unmarshal me: %v", err)
	}
	if !sum.Active || sum.Subscription == nil || sum.Subscription.Tier != "starter" || sum.Subscription.AutoRenew || sum.CommittedCredits != 9_000_000 {
		t.Fatalf("unexpected summary after idempotency conflicts: %+v", sum)
	}
}

func TestPlansHandlerStripeDepositActivatesStarterPlan(t *testing.T) {
	store := openTestBillingStore(t)
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	h := NewHandler(Deps{
		GatewayServiceToken: "gw-secret-token",
		Store:               store,
		Logger:              zerolog.Nop(),
		Now:                 func() time.Time { return now },
	})

	if _, err := store.BindStripeCustomer(context.Background(), "acct_stripe_plan", "cus_test_starter", now); err != nil {
		t.Fatalf("bind stripe customer: %v", err)
	}
	res, err := store.CreditStripeDeposit(context.Background(), billing.StripeDepositInput{
		EventID:           "evt_starter_9",
		EventType:         "checkout.session.completed",
		PaymentIntentID:   "pi_starter_9",
		AccountID:         "acct_stripe_plan",
		StripeCustomerID:  "cus_test_starter",
		CheckoutSessionID: "cs_starter_9",
		Source:            "checkout",
		AmountCredits:     9_000_000,
	}, now)
	if err != nil || res.NetPaidCredits != 9_000_000 {
		t.Fatalf("credit stripe deposit: res=%+v err=%v", res, err)
	}

	req := httptest.NewRequest(http.MethodPost, PlansPrefix+"subscribe", bytes.NewBufferString(`{"tier":"starter"}`))
	req.Header.Set("Authorization", "Bearer gw-secret-token")
	req.Header.Set(AccountIDHeader, "acct_stripe_plan")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 subscribing starter plan from $9 Stripe deposit, got %d body=%s", rec.Code, rec.Body.String())
	}
	var sum billing.PlanAccountSummary
	if err := json.Unmarshal(rec.Body.Bytes(), &sum); err != nil {
		t.Fatalf("unmarshal summary: %v", err)
	}
	if !sum.Active || sum.Subscription == nil || sum.Subscription.Tier != "starter" || sum.CommittedCredits != 9_000_000 {
		t.Fatalf("unexpected summary after Stripe plan activation: %+v", sum)
	}
}

func TestPlansHandlerMeIncludesFreeAccessSummary(t *testing.T) {
	store := openTestBillingStore(t)
	store.SetFreeAccessConfig(config.FreeAccessConfig{
		Enabled:             true,
		GlobalDailyRequests: 1000,
		Models: []config.FreeAccessModelConfig{
			{Model: "gpt-6-luna-free", PaidModel: "gpt-6-luna", MinTier: config.FreeAccessTierTestDrive, GlobalDailyRequests: 500},
		},
	})
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	h := NewHandler(Deps{
		GatewayServiceToken: "gw-secret-token",
		Store:               store,
		Logger:              zerolog.Nop(),
		Now:                 func() time.Time { return now },
	})

	callMe := func(accountID string, verifiedVals ...string) billing.PlanAccountSummary {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, PlansPrefix+"me", nil)
		req.Header.Set("Authorization", "Bearer gw-secret-token")
		req.Header.Set(AccountIDHeader, accountID)
		for _, v := range verifiedVals {
			req.Header.Add(AccountVerifiedHeader, v)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET me status=%d body=%s", rec.Code, rec.Body.String())
		}
		var sum billing.PlanAccountSummary
		if err := json.Unmarshal(rec.Body.Bytes(), &sum); err != nil {
			t.Fatalf("unmarshal me: %v", err)
		}
		if sum.FreeAccess == nil {
			t.Fatalf("expected free_access in /me response")
		}
		return sum
	}

	if fa := callMe("acct_fa_1").FreeAccess; !fa.Enabled || fa.Tier != "none" || fa.Entitled {
		t.Fatalf("expected none without verified header, got %+v", fa)
	}
	if fa := callMe("acct_fa_1", "true", "false").FreeAccess; fa.Tier != "none" || fa.Entitled {
		t.Fatalf("expected ambiguous duplicate headers rejected to none, got %+v", fa)
	}
	if fa := callMe("acct_fa_1", "true", "true").FreeAccess; fa.Tier != "none" || fa.Entitled {
		t.Fatalf("expected duplicate true headers rejected to none, got %+v", fa)
	}
	if fa := callMe("acct_fa_1", " TRUE ").FreeAccess; fa.Tier != config.FreeAccessTierTestDrive || !fa.Entitled || fa.DailyLimit != 25 || fa.RemainingToday != 25 {
		t.Fatalf("expected test_drive for trimmed uppercase true header, got %+v", fa)
	}
	seedDeposit(t, store, "acct_fa_ep", "nonce_ep", 5_000_000, now)
	if fa := callMe("acct_fa_ep", "false").FreeAccess; fa.Tier != config.FreeAccessTierEntryPaid || !fa.Entitled || fa.DailyLimit != 100 {
		t.Fatalf("expected entry_paid for $5 deposit, got %+v", fa)
	}

	// Graceful degradation: a free_access query failure omits free_access
	// rather than failing the core /internal/plans/me response with 503.
	degradeRL, err := requestlog.OpenStore(filepath.Join(t.TempDir(), "degrade.db"))
	if err != nil {
		t.Fatalf("open degrade requestlog store: %v", err)
	}
	t.Cleanup(func() { _ = degradeRL.Close() })
	degradeStore, err := billing.NewStore(degradeRL.DB())
	if err != nil {
		t.Fatalf("open degrade billing store: %v", err)
	}
	degradeStore.SetFreeAccessConfig(config.FreeAccessConfig{
		Enabled:             true,
		GlobalDailyRequests: 1000,
		Models: []config.FreeAccessModelConfig{
			{Model: "gpt-6-luna-free", PaidModel: "gpt-6-luna", MinTier: config.FreeAccessTierTestDrive, GlobalDailyRequests: 500},
		},
	})
	if _, err := degradeRL.DB().ExecContext(context.Background(), `DROP TABLE free_access_usage`); err != nil {
		t.Fatalf("drop free_access_usage: %v", err)
	}
	degradeHandler := NewHandler(Deps{
		GatewayServiceToken: "gw-secret-token",
		Store:               degradeStore,
		Logger:              zerolog.Nop(),
		Now:                 func() time.Time { return now },
	})
	degReq := httptest.NewRequest(http.MethodGet, PlansPrefix+"me", nil)
	degReq.Header.Set("Authorization", "Bearer gw-secret-token")
	degReq.Header.Set(AccountIDHeader, "acct_deg")
	degRec := httptest.NewRecorder()
	degradeHandler.ServeHTTP(degRec, degReq)
	if degRec.Code != http.StatusOK {
		t.Fatalf("expected 200 degraded /me, got %d body=%s", degRec.Code, degRec.Body.String())
	}
	var degSum billing.PlanAccountSummary
	if err := json.Unmarshal(degRec.Body.Bytes(), &degSum); err != nil {
		t.Fatalf("unmarshal degraded me: %v", err)
	}
	if degSum.FreeAccess != nil {
		t.Fatalf("expected free_access omitted on lookup error, got %+v", degSum.FreeAccess)
	}
}
