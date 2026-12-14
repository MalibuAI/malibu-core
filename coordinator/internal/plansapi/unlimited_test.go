package plansapi

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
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
		u.MaxConcurrentSlots != 2 || len(u.CoveredModels) != 1 || u.SalesEnabled || u.SoldOut || u.AutoRenew {
		t.Fatalf("unexpected default unlimited catalog entry (want sales_enabled=false): %+v", u)
	}
	// Sales closed by default -> 503 plan_sales_closed.
	if rec := do(http.MethodPost, "subscribe", `{"tier":"unlimited"}`, ""); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("sales closed subscribe: expected 503, got %d %s", rec.Code, rec.Body.String())
	}

	cfg := config.DefaultUnlimitedPlanConfig()
	cfg.SalesEnabled = true
	store.SetUnlimitedPlanConfig(cfg)

	catOn := do(http.MethodGet, "catalog", "", "")
	_ = json.Unmarshal(catOn.Body.Bytes(), &catResp)
	if !catResp.Unlimited.SalesEnabled {
		t.Fatalf("expected sales_enabled=true after config enable: %+v", catResp.Unlimited)
	}

	if rec := do(http.MethodPost, "subscribe", `{"tier":"unlimited"}`, ""); rec.Code != http.StatusPaymentRequired {
		t.Fatalf("unfunded subscribe: expected 402, got %d %s", rec.Code, rec.Body.String())
	}
	if rec := do(http.MethodPost, "subscribe", `{"tier":"unlimited","auto_renew":true}`, ""); rec.Code != http.StatusBadRequest {
		t.Fatalf("auto_renew must be refused, got %d", rec.Code)
	}

	seedDeposit(t, store, "acct_unl", "n1", 25_000_000, now)
	rec := do(http.MethodPost, "subscribe", `{"tier":"unlimited"}`, "k1")
	if rec.Code != http.StatusOK {
		t.Fatalf("subscribe: %d %s", rec.Code, rec.Body.String())
	}
	var summary billing.PlanAccountSummary
	if err := json.Unmarshal(rec.Body.Bytes(), &summary); err != nil {
		t.Fatal(err)
	}
	if summary.Active || summary.Unlimited == nil || !summary.Unlimited.Active || summary.Unlimited.MaxConcurrentSlots != 2 {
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
	seedDeposit(t, store, "acct_unl_2", "n2", 25_000_000, now)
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
