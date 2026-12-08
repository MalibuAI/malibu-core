package plansapi

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/billing"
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
	if !subSummary.Active || subSummary.Subscription == nil || subSummary.Subscription.Tier != "builder" || !subSummary.Subscription.AutoRenew {
		t.Fatalf("unexpected subscribe summary: %+v", subSummary)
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
