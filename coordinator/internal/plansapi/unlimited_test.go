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

func TestPlansHandlerUnlimitedPlan(t *testing.T) {
	store := openTestBillingStore(t)
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	h := NewHandler(Deps{
		GatewayServiceToken: "gw-secret-token",
		Store:               store,
		Logger:              zerolog.Nop(),
		Now:                 func() time.Time { return now },
	})
	do := func(method, route, body, idem string) *httptest.ResponseRecorder {
		var rdr *bytes.Reader
		if body != "" {
			rdr = bytes.NewReader([]byte(body))
		} else {
			rdr = bytes.NewReader(nil)
		}
		req := httptest.NewRequest(method, PlansPrefix+route, rdr)
		req.Header.Set("Authorization", "Bearer gw-secret-token")
		req.Header.Set(AccountIDHeader, "acct_unl")
		if idem != "" {
			req.Header.Set("Idempotency-Key", idem)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	cat := do(http.MethodGet, "catalog", "", "")
	var catResp struct {
		Plans     []billing.PlanSpec        `json:"plans"`
		Unlimited billing.UnlimitedPlanSpec `json:"unlimited"`
	}
	if err := json.Unmarshal(cat.Body.Bytes(), &catResp); err != nil || cat.Code != http.StatusOK {
		t.Fatalf("catalog: %d %s %v", cat.Code, cat.Body.String(), err)
	}
	if len(catResp.Plans) != 4 || catResp.Plans[0].BillingMode != "credit_deposit" {
		t.Fatalf("deposit plans must say credit_deposit: %+v", catResp.Plans)
	}
	u := catResp.Unlimited
	if u.Tier != "unlimited" || u.BillingMode != "subscription_fee" || u.PriceCredits != 25_000_000 ||
		u.MaxConcurrentSlots != 2 || u.MaxAgents != 2 || u.FairUseUnitsPerDay != 15_000_000 ||
		u.SlowLaneStartUnitsPerHour != 0 || u.SlowLaneFloorUnitsPerHour != 0 || len(u.CoveredModels) != 1 || u.SalesEnabled || u.SoldOut || u.AutoRenew ||
		u.TrialEnabled || u.AnnualEnabled {
		t.Fatalf("unexpected default unlimited catalog entry (want sales_enabled=false): %+v", u)
	}
	// Sales closed by default -> 503 plan_sales_closed.
	if rec := do(http.MethodPost, "subscribe", `{"tier":"unlimited"}`, ""); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("sales closed subscribe: expected 503, got %d %s", rec.Code, rec.Body.String())
	}

	cfg := config.DefaultUnlimitedPlanConfig()
	cfg.SalesEnabled = true
	cfg.FairUseUnitsPerDay = 1_750_000
	cfg.SlowLaneStartUnitsPerHour = 100_000
	cfg.SlowLaneFloorUnitsPerHour = 18_000
	store.SetUnlimitedPlanConfig(cfg)

	catOn := do(http.MethodGet, "catalog", "", "")
	_ = json.Unmarshal(catOn.Body.Bytes(), &catResp)
	if !catResp.Unlimited.SalesEnabled || catResp.Unlimited.FairUseUnitsPerDay != 1_750_000 ||
		catResp.Unlimited.SlowLaneStartUnitsPerHour != 100_000 || catResp.Unlimited.SlowLaneFloorUnitsPerHour != 18_000 {
		t.Fatalf("expected sales_enabled=true and slow-lane config in catalog: %+v", catResp.Unlimited)
	}

	if rec := do(http.MethodPost, "subscribe", `{"tier":"unlimited"}`, ""); rec.Code != http.StatusPaymentRequired {
		t.Fatalf("unfunded subscribe: expected 402, got %d %s", rec.Code, rec.Body.String())
	}
	if rec := do(http.MethodPost, "subscribe", `{"tier":"unlimited","auto_renew":true}`, ""); rec.Code != http.StatusBadRequest {
		t.Fatalf("auto_renew must be refused, got %d", rec.Code)
	}

	for _, body := range []string{`{"tier":"unlimited","agents":0}`, `{"tier":"unlimited","agents":3}`, `{"tier":"starter","agents":1}`} {
		if rec := do(http.MethodPost, "subscribe", body, ""); rec.Code != http.StatusBadRequest || !bytes.Contains(rec.Body.Bytes(), []byte("invalid_agents")) {
			t.Fatalf("%s: expected 400 invalid_agents, got %d %s", body, rec.Code, rec.Body.String())
		}
	}

	seedDeposit(t, store, "acct_unl", "n1", billing.UnlimitedPriceFor(2), now)
	rec := do(http.MethodPost, "subscribe", `{"tier":"unlimited","agents":2}`, "k1")
	if rec.Code != http.StatusOK {
		t.Fatalf("subscribe: %d %s", rec.Code, rec.Body.String())
	}
	var summary billing.PlanAccountSummary
	if err := json.Unmarshal(rec.Body.Bytes(), &summary); err != nil {
		t.Fatal(err)
	}
	if summary.Active || summary.Unlimited == nil || !summary.Unlimited.Active || summary.Unlimited.Agents != 2 || summary.Unlimited.MaxConcurrentSlots != 4 ||
		summary.Unlimited.FairUseUnitsPerDay != 3_500_000 {
		t.Fatalf("unexpected summary after subscribe: %+v", summary)
	}
	// Idempotent retry returns 200 without a second charge.
	if rec := do(http.MethodPost, "subscribe", `{"tier":"unlimited"}`, "k1"); rec.Code != http.StatusOK {
		t.Fatalf("idempotent retry: %d %s", rec.Code, rec.Body.String())
	}
	// Cross-tier idempotency key conflict returns 409.
	if rec := do(http.MethodPost, "subscribe", `{"tier":"starter"}`, "k1"); rec.Code != http.StatusConflict {
		t.Fatalf("cross-tier idempotency key: expected 409, got %d %s", rec.Code, rec.Body.String())
	}
	if rec := do(http.MethodPost, "subscribe", `{"tier":"unlimited"}`, "k2"); rec.Code != http.StatusConflict {
		t.Fatalf("early renewal: expected 409, got %d %s", rec.Code, rec.Body.String())
	}
	// Cap reached -> 409 plan_sold_out.
	cfg.MaxActiveSubscribers = 1
	store.SetUnlimitedPlanConfig(cfg)
	seedDeposit(t, store, "acct_unl_2", "n2", billing.UnlimitedPriceCredits, now)
	req2 := httptest.NewRequest(http.MethodPost, PlansPrefix+"subscribe", bytes.NewReader([]byte(`{"tier":"unlimited"}`)))
	req2.Header.Set("Authorization", "Bearer gw-secret-token")
	req2.Header.Set(AccountIDHeader, "acct_unl_2")
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusConflict {
		t.Fatalf("sold out: expected 409, got %d %s", rec2.Code, rec2.Body.String())
	}
	me := do(http.MethodGet, "me", "", "")
	if me.Code != http.StatusOK || !bytes.Contains(me.Body.Bytes(), []byte(`"fair_use_exceeded":false`)) {
		t.Fatalf("me: %d %s", me.Code, me.Body.String())
	}

	// Renewal within the renewal window omitting agents inherits the current period's agent count (2),
	// whereas a fresh subscriber with agents=1 gets 1 agent (2 concurrent slots).
	now = now.Add(time.Duration(billing.PlanDurationDays-2) * 24 * time.Hour)
	seedDeposit(t, store, "acct_unl", "n-renew", billing.UnlimitedPriceFor(2), now)
	if rec := do(http.MethodPost, "subscribe", `{"tier":"unlimited"}`, "k-renew"); rec.Code != http.StatusOK {
		t.Fatalf("omitted-agents renewal: %d %s", rec.Code, rec.Body.String())
	} else {
		var renewed billing.PlanAccountSummary
		if err := json.Unmarshal(rec.Body.Bytes(), &renewed); err != nil {
			t.Fatal(err)
		}
		if renewed.Unlimited == nil || renewed.Unlimited.Agents != 2 || renewed.Unlimited.MaxConcurrentSlots != 4 {
			t.Fatalf("omitted-agents renewal must inherit 2 agents: %+v", renewed.Unlimited)
		}
	}

	cfg.MaxActiveSubscribers = 10
	store.SetUnlimitedPlanConfig(cfg)
	seedDeposit(t, store, "acct_unl_1", "n-1", billing.UnlimitedPriceFor(1), now)
	req1 := httptest.NewRequest(http.MethodPost, PlansPrefix+"subscribe", bytes.NewReader([]byte(`{"tier":"unlimited","agents":1}`)))
	req1.Header.Set("Authorization", "Bearer gw-secret-token")
	req1.Header.Set(AccountIDHeader, "acct_unl_1")
	req1.Header.Set("Idempotency-Key", "k-1seat")
	rec1 := httptest.NewRecorder()
	h.ServeHTTP(rec1, req1)
	if rec1.Code != http.StatusOK {
		t.Fatalf("1-seat subscribe: %d %s", rec1.Code, rec1.Body.String())
	}
	var oneSeat billing.PlanAccountSummary
	if err := json.Unmarshal(rec1.Body.Bytes(), &oneSeat); err != nil {
		t.Fatal(err)
	}
	if oneSeat.Unlimited == nil || oneSeat.Unlimited.Agents != 1 || oneSeat.Unlimited.MaxConcurrentSlots != 2 {
		t.Fatalf("1-seat subscribe summary: %+v", oneSeat.Unlimited)
	}
}

func TestPlansSubscribeRejectsLiveCardSubscription(t *testing.T) {
	store := openTestBillingStore(t)
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	cfg := config.DefaultUnlimitedPlanConfig()
	cfg.SalesEnabled, cfg.TrialEnabled, cfg.AnnualEnabled = true, true, true
	store.SetUnlimitedPlanConfig(cfg)
	const accountID = "acct_card"
	if err := store.UpsertUnlimitedSubscription(context.Background(), billing.UnlimitedSubscriptionWrite{
		AccountID: accountID, StripeSubscriptionID: "sub_live_1", Mode: "monthly", Agents: 1, Status: "active",
		PeriodEndMs: now.Add(30 * 24 * time.Hour).UnixMilli(), CancelAtPeriodEnd: true,
	}, now); err != nil {
		t.Fatal(err)
	}
	h := NewHandler(Deps{
		GatewayServiceToken: "gw-secret-token",
		Store:               store,
		Logger:              zerolog.Nop(),
		Now:                 func() time.Time { return now },
	})
	get := func(route string, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, PlansPrefix+route, nil)
		if body != "" {
			r = httptest.NewRequest(http.MethodPost, PlansPrefix+route, bytes.NewReader([]byte(body)))
		}
		r.Header.Set("Authorization", "Bearer gw-secret-token")
		r.Header.Set(AccountIDHeader, accountID)
		r.Header.Set("Idempotency-Key", "k-card-block")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	var cat struct {
		Unlimited billing.UnlimitedPlanSpec `json:"unlimited"`
	}
	if err := json.Unmarshal(get("catalog", "").Body.Bytes(), &cat); err != nil || !cat.Unlimited.TrialEnabled || !cat.Unlimited.AnnualEnabled {
		t.Fatalf("catalog: %+v %v", cat.Unlimited, err)
	}
	var me billing.PlanAccountSummary
	if err := json.Unmarshal(get("me", "").Body.Bytes(), &me); err != nil || me.Unlimited == nil ||
		me.Unlimited.SubscriptionStatus != "active" || !me.Unlimited.CancelAtPeriodEnd ||
		me.Unlimited.RenewalDateUTC == "" || !me.Unlimited.TrialEligible || me.Unlimited.TrialActive {
		t.Fatalf("me: %+v %v", me.Unlimited, err)
	}
	rec := get("subscribe", `{"tier":"unlimited","agents":1}`)
	if rec.Code != http.StatusConflict || !bytes.Contains(rec.Body.Bytes(), []byte("plan_already_active")) {
		t.Fatalf("live card subscription: %d %s", rec.Code, rec.Body.String())
	}
}

func TestPlansCatalogDegradesWhenUnlimitedCountFails(t *testing.T) {
	rl, err := requestlog.OpenStore(filepath.Join(t.TempDir(), "billing.db"))
	if err != nil {
		t.Fatalf("open requestlog store: %v", err)
	}
	store, err := billing.NewStore(rl.DB())
	if err != nil {
		t.Fatalf("open billing store: %v", err)
	}
	h := NewHandler(Deps{
		GatewayServiceToken: "gw-secret-token",
		Store:               store,
		Logger:              zerolog.Nop(),
		Now:                 func() time.Time { return time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC) },
	})
	// A closed database makes the subscriber count fail.
	_ = rl.Close()

	req := httptest.NewRequest(http.MethodGet, PlansPrefix+"catalog", nil)
	req.Header.Set("Authorization", "Bearer gw-secret-token")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("catalog status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	var body struct {
		Plans     []map[string]any          `json:"plans"`
		Unlimited billing.UnlimitedPlanSpec `json:"unlimited"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode catalog: %v", err)
	}
	if len(body.Plans) != len(billing.PlanCatalog()) {
		t.Fatalf("deposit plans = %d, want %d", len(body.Plans), len(billing.PlanCatalog()))
	}
	if !body.Unlimited.SoldOut || body.Unlimited.Tier != billing.UnlimitedTier || body.Unlimited.PriceCredits != billing.UnlimitedPriceCredits {
		t.Fatalf("unlimited entry = %+v, want static entry reported sold out", body.Unlimited)
	}
}

func TestAdminUnlimitedRevoke(t *testing.T) {
	store := openTestBillingStore(t)
	cfg := config.DefaultUnlimitedPlanConfig()
	cfg.SalesEnabled = true
	cfg.MaxActiveSubscribers = 1
	store.SetUnlimitedPlanConfig(cfg)
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	seedDeposit(t, store, "acct_adm", "n1", billing.UnlimitedPriceCredits, now)
	seedDeposit(t, store, "acct_adm2", "n2", billing.UnlimitedPriceCredits, now)
	if _, err := store.SubscribeUnlimited(context.Background(), "acct_adm", "", now); err != nil {
		t.Fatal(err)
	}
	at := now.Add(time.Hour)
	h := NewAdminHandler(AdminDeps{OperatorKey: "op-secret", Store: store, Logger: zerolog.Nop(), Now: func() time.Time { return at }})
	do := func(method, path, bearer, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, bytes.NewReader([]byte(body)))
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	body := `{"account_id":"acct_adm","reason":"operator_refund","restore_credits":false,"idempotency_key":"adm-1"}`

	if rec := do(http.MethodPost, AdminUnlimitedRevokePath, "", body); rec.Code != http.StatusUnauthorized {
		t.Fatalf("missing key: %d", rec.Code)
	}
	if rec := do(http.MethodPost, AdminUnlimitedRevokePath, "wrong", body); rec.Code != http.StatusUnauthorized {
		t.Fatalf("wrong key: %d", rec.Code)
	}
	noKey := NewAdminHandler(AdminDeps{Store: store, Logger: zerolog.Nop()})
	req := httptest.NewRequest(http.MethodPost, AdminUnlimitedRevokePath, bytes.NewReader([]byte(body)))
	req.Header.Set("Authorization", "Bearer ")
	rec := httptest.NewRecorder()
	noKey.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("empty configured key must deny: %d", rec.Code)
	}
	if rec := do(http.MethodGet, AdminUnlimitedRevokePath, "op-secret", ""); rec.Code != http.StatusMethodNotAllowed || rec.Header().Get("Allow") != http.MethodPost {
		t.Fatalf("GET: %d allow=%q", rec.Code, rec.Header().Get("Allow"))
	}
	for name, bad := range map[string]string{
		"unknown field":  `{"account_id":"acct_adm","reason":"operator_refund","extra":1}`,
		"trailing json":  body + `{}`,
		"bad account":    `{"account_id":"bad acct","reason":"operator_refund"}`,
		"stripe reason":  `{"account_id":"acct_adm","reason":"stripe_dispute"}`,
		"missing reason": `{"account_id":"acct_adm"}`,
	} {
		if rec := do(http.MethodPost, AdminUnlimitedRevokePath, "op-secret", bad); rec.Code != http.StatusBadRequest {
			t.Fatalf("%s: expected 400, got %d %s", name, rec.Code, rec.Body.String())
		}
	}
	if rec := do(http.MethodPost, AdminUnlimitedRevokePath, "op-secret", `{"account_id":"acct_adm","reason":"`+strings.Repeat("x", 20<<10)+`"}`); rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized body: %d", rec.Code)
	}

	if rec := do(http.MethodPost, AdminUnlimitedRevokePath, "op-secret", body); rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "revocation_disabled") {
		t.Fatalf("revocation disabled by default: %d %s", rec.Code, rec.Body.String())
	}
	cfg.RevocationEnabled = true
	store.SetUnlimitedPlanConfig(cfg)

	rec = do(http.MethodPost, AdminUnlimitedRevokePath, "op-secret", body)
	if rec.Code != http.StatusOK {
		t.Fatalf("revoke: %d %s", rec.Code, rec.Body.String())
	}
	var resp billing.RevokeUnlimitedResult
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.AccountID != "acct_adm" || resp.RevokedCount != 1 || resp.RestoredCredits != 0 || resp.Unlimited.Active {
		t.Fatalf("revoke response: %+v", resp)
	}
	// Retry with the same key returns the same result.
	rec = do(http.MethodPost, AdminUnlimitedRevokePath, "op-secret", body)
	if rec.Code != http.StatusOK {
		t.Fatalf("idempotent retry: %d %s", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil || resp.RevokedCount != 1 {
		t.Fatalf("retry response: %+v %v", resp, err)
	}
	if rec := do(http.MethodPost, AdminUnlimitedRevokePath, "op-secret",
		`{"account_id":"acct_adm","reason":"operator_refund","restore_credits":true,"idempotency_key":"adm-1"}`); rec.Code != http.StatusConflict {
		t.Fatalf("key reuse with restore: expected 409, got %d", rec.Code)
	}
	if rec := do(http.MethodPost, AdminUnlimitedRevokePath, "op-secret",
		`{"account_id":"acct_adm","reason":"operator_refund","idempotency_key":"adm-2"}`); rec.Code != http.StatusNotFound {
		t.Fatalf("nothing to revoke: expected 404, got %d", rec.Code)
	}
	// The seat is free again.
	if _, err := store.SubscribeUnlimited(context.Background(), "acct_adm2", "", at); err != nil {
		t.Fatalf("freed seat: %v", err)
	}
	// Restore converts the fee to PAYG balance.
	rec = do(http.MethodPost, AdminUnlimitedRevokePath, "op-secret",
		`{"account_id":"acct_adm2","reason":"operator_convert_payg","restore_credits":true,"idempotency_key":"adm-3"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("restore revoke: %d %s", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil || resp.RestoredCredits != billing.UnlimitedPriceCredits {
		t.Fatalf("restore response: %+v %v", resp, err)
	}
	bal, err := store.PrepaidBalanceFor(context.Background(), "acct_adm2")
	if err != nil || bal.USDCAvailable() != billing.UnlimitedPriceCredits {
		t.Fatalf("restored PAYG balance: %+v %v", bal, err)
	}
}
