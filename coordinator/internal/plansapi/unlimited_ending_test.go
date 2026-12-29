package plansapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/billing"
	"github.com/augstar/macprovider-coordinator/internal/config"
	"github.com/rs/zerolog"
)

func TestUnlimitedEndingPeriods(t *testing.T) {
	store := openTestBillingStore(t)
	cfg := config.DefaultUnlimitedPlanConfig()
	cfg.SalesEnabled, cfg.WalletEnabled, cfg.RevocationEnabled = true, true, true
	store.SetUnlimitedPlanConfig(cfg)
	start := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	ctx := context.Background()
	for _, acct := range []string{"acct_ends", "acct_renewed"} {
		if _, err := store.CreditStripeDeposit(ctx, billing.StripeDepositInput{EventID: "evt_" + acct, EventType: "t", PaymentIntentID: "pi_" + acct, AccountID: acct, StripeCustomerID: "cus_" + acct, AmountCredits: 116_000_000}, start); err != nil {
			t.Fatal(err)
		}
		if _, err := store.SubscribeUnlimitedAgents(ctx, acct, 2, "k1", start); err != nil {
			t.Fatal(err)
		}
	}
	now := start.Add(26 * 24 * time.Hour)
	if _, err := store.SubscribeUnlimitedAgents(ctx, "acct_renewed", 0, "k2", now); err != nil {
		t.Fatal(err)
	}
	h := NewUnlimitedEndingHandler(UnlimitedNudgeDeps{GatewayServiceToken: "tok", Store: store, Logger: zerolog.Nop(), Now: func() time.Time { return now }})
	get := func(query, bearer string) (int, []billing.UnlimitedEndingPeriod) {
		req := httptest.NewRequest(http.MethodGet, UnlimitedEndingPeriodsPath+query, nil)
		req.Header.Set("Authorization", "Bearer "+bearer)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		var out struct {
			Periods []billing.UnlimitedEndingPeriod `json:"periods"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return rec.Code, out.Periods
	}
	if code, _ := get("", "wrong"); code != http.StatusUnauthorized {
		t.Fatalf("wrong token: %d", code)
	}
	for _, q := range []string{"?within_minutes=0", "?within_minutes=10081", "?limit=0", "?after_id=-1"} {
		if code, _ := get(q, "tok"); code != http.StatusBadRequest {
			t.Errorf("%s: %d", q, code)
		}
	}
	if code, got := get("", "tok"); code != http.StatusOK || len(got) != 0 {
		t.Fatalf("four days before the end: %d %+v", code, got)
	}
	now = now.Add(48 * time.Hour)
	_, got := get("", "tok")
	if len(got) != 1 || got[0].AccountID != "acct_ends" || got[0].PriceCredits != billing.UnlimitedPriceFor(2) || got[0].PeriodEndUTC != "2026-12-31T12:00:00Z" {
		t.Fatalf("ending periods: %+v", got)
	}
	cfg.SalesEnabled = false
	store.SetUnlimitedPlanConfig(cfg)
	if _, got := get("", "tok"); len(got) != 0 {
		t.Fatalf("sales closed: %+v", got)
	}
	cfg.SalesEnabled, cfg.WalletEnabled = true, false
	store.SetUnlimitedPlanConfig(cfg)
	if _, got := get("", "tok"); len(got) != 0 {
		t.Fatalf("wallet payment off: %+v", got)
	}
}
