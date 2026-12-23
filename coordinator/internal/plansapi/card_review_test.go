package plansapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/billing"
	"github.com/rs/zerolog"
)

func TestCardReviewAdminRoutes(t *testing.T) {
	store := openTestBillingStore(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	for _, account := range []string{"acct_x", "acct_y"} {
		if _, err := store.CreditStripeDeposit(ctx, billing.StripeDepositInput{
			EventID: "evt_" + account, EventType: "payment_intent.succeeded", PaymentIntentID: "pi_" + account, AccountID: account,
			StripeCustomerID: "cus_" + account, AmountCredits: 20_000_000, CardFingerprint: "fpShared1",
		}, now); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := store.ApplyStripeDisputeCreated(ctx, "evt_d", "dp_1", "pi_acct_x", 20_000_000, now); err != nil {
		t.Fatal(err)
	}
	h := NewCardReviewHandler(AdminDeps{OperatorKey: "op-secret", Store: store, Logger: zerolog.Nop(), Now: func() time.Time { return now }})
	do := func(method, target, key, idem, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, target, strings.NewReader(body))
		if key != "" {
			req.Header.Set("Authorization", "Bearer "+key)
		}
		if idem != "" {
			req.Header.Set("Idempotency-Key", idem)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	card := `{"account_id":"acct_y","card_fingerprint":"fpShared1","dispute_ids":["dp_1"],"confirm":true,"reason":"own card"}`
	credits := `{"account_id":"acct_x","action":"void","provider_credits":0,"hold_version":1,"confirm":true,"reason":"r"}`
	for _, tc := range []struct {
		method, target, key, idem, body string
		want                            int
		code                            string
	}{
		{http.MethodPost, AdminCardReviewCardPath, "", "k", card, http.StatusUnauthorized, "unauthorized"},
		{http.MethodGet, AdminCardReviewPath, "wrong", "", "", http.StatusUnauthorized, "unauthorized"},
		{http.MethodPost, AdminCardReviewPath, "op-secret", "k", card, http.StatusMethodNotAllowed, "method_not_allowed"},
		{http.MethodGet, AdminCardReviewCardPath, "op-secret", "", "", http.StatusMethodNotAllowed, "method_not_allowed"},
		{http.MethodPost, AdminCardReviewPath + "/other", "op-secret", "k", card, http.StatusNotFound, "not_found"},
		{http.MethodPost, AdminCardReviewCardPath, "op-secret", "", card, http.StatusBadRequest, "missing_field"},
		{http.MethodPost, AdminCardReviewCardPath, "op-secret", "k", strings.Replace(card, `"confirm":true,`, "", 1), http.StatusBadRequest, "missing_field"},
		{http.MethodPost, AdminCardReviewCardPath, "op-secret", "k", strings.Replace(card, "own card", " ", 1), http.StatusBadRequest, "missing_field"},
		{http.MethodPost, AdminCardReviewCardPath, "op-secret", "k", strings.Replace(card, "fpShared1", "fpOther22", 1), http.StatusConflict, "card_not_blocked"},
		{http.MethodPost, AdminCardReviewCardPath, "op-secret", "k", strings.Replace(card, "dp_1", "dp_0", 1), http.StatusConflict, "hold_changed"},
		{http.MethodPost, AdminCardReviewCardPath, "op-secret", "k", strings.Replace(card, `"dispute_ids":["dp_1"],`, "", 1), http.StatusBadRequest, "missing_field"},
		{http.MethodPost, AdminCardReviewCreditsPath, "op-secret", "k", credits, http.StatusConflict, "dispute_open"},
		{http.MethodPost, AdminCardReviewCreditsPath, "op-secret", "k", strings.Replace(credits, `"hold_version":1`, `"hold_version":9`, 1), http.StatusConflict, "hold_changed"},
		{http.MethodPost, AdminCardReviewCreditsPath, "op-secret", "k", strings.Replace(credits, `"hold_version":1,`, "", 1), http.StatusBadRequest, "missing_field"},
		{http.MethodPost, AdminCardReviewCreditsPath, "op-secret", "k", strings.Replace(credits, `"confirm"`, `"limit_provider_credits":0,"confirm"`, 1), http.StatusBadRequest, "missing_field"},
		{http.MethodPost, AdminCardReviewCreditsPath, "op-secret", "k", strings.Replace(credits, "void", "release", 1), http.StatusConflict, "nothing_held"},
		{http.MethodPost, AdminCardReviewCreditsPath, "op-secret", "k", strings.Replace(credits, "void", "pay", 1), http.StatusBadRequest, "missing_field"},
		{http.MethodPost, AdminCardReviewCreditsPath, "op-secret", "k", strings.Replace(credits, `"provider_credits":0,`, "", 1), http.StatusBadRequest, "missing_field"},
		{http.MethodPost, AdminCardReviewCardPath, "op-secret", "k1", card, http.StatusOK, `"action":"release_card"`},
		{http.MethodPost, AdminCardReviewCardPath, "op-secret", "k1", card, http.StatusOK, `"action":"release_card"`},
		{http.MethodPost, AdminCardReviewCardPath, "op-secret", "k1", strings.Replace(card, "own card", "other", 1), http.StatusConflict, "idempotency_key_reused"},
	} {
		if rec := do(tc.method, tc.target, tc.key, tc.idem, tc.body); rec.Code != tc.want || !strings.Contains(rec.Body.String(), tc.code) {
			t.Fatalf("%s %s %s: %d %s, want %d %s", tc.method, tc.target, tc.body, rec.Code, rec.Body, tc.want, tc.code)
		}
	}
	var list struct {
		Accounts []billing.CardReviewAccount `json:"accounts"`
	}
	rec := do(http.MethodGet, AdminCardReviewPath, "op-secret", "", "")
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil || len(list.Accounts) != 1 || list.Accounts[0].AccountID != "acct_x" ||
		list.Accounts[0].HoldVersion == 0 || len(list.Accounts[0].Reasons) == 0 || list.Accounts[0].Reasons[0].Kind != "dispute" || !strings.Contains(rec.Body.String(), `"held_payouts":[]`) {
		t.Fatalf("list %s err %v", rec.Body, err)
	}
	var one billing.CardReviewAccount
	rec = do(http.MethodGet, AdminCardReviewPath+"?account_id=acct_y", "op-secret", "", "")
	if err := json.Unmarshal(rec.Body.Bytes(), &one); err != nil || one.OnHold || len(one.BlockedCards) != 0 || len(one.Decisions) != 1 {
		t.Fatalf("account %s err %v", rec.Body, err)
	}
}
