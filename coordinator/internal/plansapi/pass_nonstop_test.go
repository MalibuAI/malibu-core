package plansapi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/billing"
	"github.com/augstar/macprovider-coordinator/internal/config"
	"github.com/augstar/macprovider-coordinator/internal/prepaid"
	"github.com/rs/zerolog"
)

func TestPassNonstopRoutes(t *testing.T) {
	ctx, day0 := context.Background(), time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC)
	store := openTestBillingStore(t)
	cfg := store.PassPlanConfig()
	cfg.SalesEnabled, cfg.AbusePacing.Enabled = true, true
	// One request a day is enough here; the rule itself is tested in billing.
	cfg.AbusePacing.Nonstop = config.PassNonstopConfig{Mode: config.PassNonstopEnforce, MinRequestsPerHour: 1, MinActiveHours: 1, ConsecutiveDays: 1, MinUnitsPerDay: config.PassUnitsByTier{Pass: 1, PassPlus: 1}, ReleaseDays: 1, RepeatWindowDays: 1}
	store.SetPassPlanConfig(cfg)
	if _, _, err := store.CheckAndMintPassInvoice(ctx, billing.PassInvoiceInput{
		InvoiceID: "in_ns", SubscriptionID: "sub_ns", AccountID: "acct_ns", CustomerID: "cus_ns",
		Tier: billing.PassTierPlus, PaymentIntentID: "pi_ns", AmountCents: cfg.Tiers.PassPlus.PriceCents,
		PeriodStartMs: day0.UnixMilli(), PeriodEndMs: day0.AddDate(0, 0, 30).UnixMilli(),
		Card: billing.PassCardTelemetry{Fingerprint: "fp_ns"},
	}, day0); err != nil {
		t.Fatal(err)
	}
	admit := day0.Add(time.Hour)
	hold, err := store.AdmitRoutedHold(ctx, billing.RoutedHoldAdmission{
		AccountID: "acct_ns", RequestID: "req_ns", Model: cfg.Model, NormalizedModel: cfg.Model, Funding: billing.RoutedFundingAuto,
		MaxPromptTokens: 10, MaxOutputTokens: 10, PromptRatePerMtok: 1000, CompletionRateMtok: 1000, GlobalMultiplierPPM: 1_000_000, Now: admit,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.CloseRoutedHold(ctx, billing.RoutedCloseInput{HoldID: hold.HoldID, PromptTokens: 5, CompletionTokens: 5, SettleReason: "ok", Now: admit}); err != nil {
		t.Fatal(err)
	}
	now := day0.Add(25 * time.Hour)
	if _, err := store.RunPassNonstop(ctx, now); err != nil {
		t.Fatal(err)
	}
	clock := func() time.Time { return now }
	list := NewPassNonstopNoticesHandler(UnlimitedNudgeDeps{GatewayServiceToken: "gw-tok", Store: store, Logger: zerolog.Nop(), Now: clock})
	admin := NewPassAdminHandler(AdminDeps{OperatorKey: "op-tok", Store: store, Logger: zerolog.Nop(), Now: clock})
	call := func(h http.Handler, method, path, key, body string) (int, string) {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+key)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code, strings.TrimSpace(rec.Body.String())
	}
	const notice = `{"notices":[{"id":1,"account_id":"acct_ns","tier":"pass_plus","slowed_at_utc":"2026-11-03T01:00:00Z","payg_fallback":false,"consecutive_days":1,"release_days":1}],"object":"list"}`
	if code, body := call(list, http.MethodGet, PassNonstopNoticesPath, "gw-tok", ""); code != http.StatusOK || body != notice {
		t.Fatalf("notices: %d %s", code, body)
	}
	if code, body := call(list, http.MethodGet, PassNonstopNoticesPath+"?after_id=1", "gw-tok", ""); code != http.StatusOK || !strings.Contains(body, `"notices":[]`) {
		t.Fatalf("after_id: %d %s", code, body)
	}
	const ok = `{"account_id":"acct_ns","until_utc":"2026-12-01T00:00:00Z","note":"reviewed"}`
	for _, tc := range []struct {
		h                       http.Handler
		method, path, key, body string
		want                    int
	}{
		{list, http.MethodGet, PassNonstopNoticesPath, "op-tok", "", http.StatusUnauthorized},
		{list, http.MethodPut, PassNonstopNoticesPath, "gw-tok", "", http.StatusMethodNotAllowed},
		{list, http.MethodPost, PassNonstopNoticesPath, "op-tok", `{"id":1}`, http.StatusUnauthorized},
		{list, http.MethodPost, PassNonstopNoticesPath, "gw-tok", `{`, http.StatusBadRequest},
		{list, http.MethodPost, PassNonstopNoticesPath, "gw-tok", `{"id":99}`, http.StatusBadRequest},
		{list, http.MethodGet, PassNonstopNoticesPath + "?limit=501", "gw-tok", "", http.StatusBadRequest},
		{admin, http.MethodPost, AdminPassNonstopExemptionPath, "gw-tok", ok, http.StatusUnauthorized},
		{admin, http.MethodGet, AdminPassNonstopExemptionPath, "op-tok", "", http.StatusMethodNotAllowed},
		{admin, http.MethodPost, AdminPassNonstopExemptionPath, "op-tok", `{"account_id":"acct_ns","note":"reviewed"}`, http.StatusBadRequest},
		{admin, http.MethodPost, AdminPassNonstopExemptionPath, "op-tok", `{"account_id":"acct_ns","until_utc":"2026-12-01T00:00:00Z"}`, http.StatusBadRequest},
		{admin, http.MethodPost, AdminPassNonstopExemptionPath, "op-tok", `{"account_id":"acct_ns","until_utc":"2028-12-01T00:00:00Z","note":"reviewed"}`, http.StatusBadRequest},
	} {
		if code, body := call(tc.h, tc.method, tc.path, tc.key, tc.body); code != tc.want {
			t.Fatalf("%s %s: %d %s, want %d", tc.method, tc.path, code, body, tc.want)
		}
	}
	// The answer shows that the Pass is still slowed: the exemption does not clear it.
	if code, body := call(admin, http.MethodPost, AdminPassNonstopExemptionPath, "op-tok", ok); code != http.StatusOK || !strings.Contains(body, `"exempt":true`) || !strings.Contains(body, `"pace":"soft"`) {
		t.Fatalf("exemption: %d %s", code, body)
	}
	if code, body := call(admin, http.MethodPost, AdminPassPacePath, "op-tok", `{"account_id":"acct_ns","tier":"none","note":"reviewed"}`); code != http.StatusOK {
		t.Fatalf("clear: %d %s", code, body)
	}
	if _, body := call(list, http.MethodGet, PassNonstopNoticesPath, "gw-tok", ""); !strings.Contains(body, `"notices":[]`) {
		t.Fatalf("a cleared Pass must not be listed: %s", body)
	}
}

func TestPassNonstopNonRenewalRoutes(t *testing.T) {
	ctx, day0 := context.Background(), time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC)
	store := openTestBillingStore(t)
	cfg := store.PassPlanConfig()
	cfg.SalesEnabled, cfg.AbusePacing.Enabled = true, true
	cfg.AbusePacing.Nonstop = config.PassNonstopConfig{
		Mode: config.PassNonstopEnforce, MinRequestsPerHour: 1, MinActiveHours: 1, ConsecutiveDays: 1, MinUnitsPerDay: config.PassUnitsByTier{Pass: 1, PassPlus: 1}, ReleaseDays: 1, RepeatWindowDays: 9,
		NonRenewal: config.PassNonstopNonRenewalConfig{Mode: config.PassNonstopEnforce, TermsFrom: "2026-11-01T00:00:00Z", EarlierPassesFrom: "2026-11-01T00:00:00Z"},
	}
	store.SetPassPlanConfig(cfg)
	if _, _, err := store.CheckAndMintPassInvoice(ctx, billing.PassInvoiceInput{
		InvoiceID: "in_ns", SubscriptionID: "sub_ns", AccountID: "acct_ns", CustomerID: "cus_ns",
		Tier: billing.PassTierStandard, PaymentIntentID: "pi_ns", AmountCents: cfg.Tiers.Pass.PriceCents,
		PeriodStartMs: day0.UnixMilli(), PeriodEndMs: day0.AddDate(0, 0, 30).UnixMilli(),
		Card: billing.PassCardTelemetry{Fingerprint: "fp_ns"},
	}, day0); err != nil {
		t.Fatal(err)
	}
	now := day0
	clock := func() time.Time { return now }
	list := NewPassNonstopNoticesHandler(UnlimitedNudgeDeps{GatewayServiceToken: "gw-tok", Store: store, Logger: zerolog.Nop(), Now: clock})
	admin := func(err error) http.Handler {
		return NewPassAdminHandler(AdminDeps{OperatorKey: "op-tok", Store: store, Logger: zerolog.Nop(), Now: clock, RenewalLocker: stubRenewalLocker{store: store, now: now, err: err}})
	}
	call := func(h http.Handler, method, path, key, body string) (int, string) {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+key)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code, strings.TrimSpace(rec.Body.String())
	}
	day := func(n int, used bool) {
		t.Helper()
		if used {
			at := day0.AddDate(0, 0, n).Add(time.Hour)
			hold, err := store.AdmitRoutedHold(ctx, billing.RoutedHoldAdmission{
				AccountID: "acct_ns", RequestID: "req_" + at.Format("0102"), Model: cfg.Model, NormalizedModel: cfg.Model, Funding: billing.RoutedFundingAuto,
				MaxPromptTokens: 10, MaxOutputTokens: 10, PromptRatePerMtok: 1000, CompletionRateMtok: 1000, GlobalMultiplierPPM: 1_000_000, Now: at,
			})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := store.CloseRoutedHold(ctx, billing.RoutedCloseInput{HoldID: hold.HoldID, PromptTokens: 5, CompletionTokens: 5, SettleReason: "ok", Now: at}); err != nil {
				t.Fatal(err)
			}
		}
		now = day0.AddDate(0, 0, n+1).Add(time.Hour)
		if _, err := store.RunPassNonstop(ctx, now); err != nil {
			t.Fatal(err)
		}
	}
	undo := `{"account_id":"acct_ns","exempt_until_utc":"` + time.Now().AddDate(0, 0, 30).UTC().Format(time.RFC3339) + `","note":"believable"}`
	day(0, true)
	if code, body := call(list, http.MethodPost, PassNonstopNoticesPath, "gw-tok", `{"id":1}`); code != http.StatusOK {
		t.Fatalf("report: %d %s", code, body)
	}
	if code, body := call(admin(nil), http.MethodPost, AdminPassNonstopUndoPath, "op-tok", undo); code != http.StatusNotFound {
		t.Fatalf("nothing to undo: %d %s", code, body)
	}
	day(1, false)
	day(2, true)
	code, body := call(admin(nil), http.MethodGet, AdminPassNonstopNonRenewalsPath, "op-tok", "")
	if code != http.StatusOK || !strings.Contains(body, `"mode":"enforce"`) || !strings.Contains(body, `"account_id":"acct_ns"`) || !strings.Contains(body, `"active":true`) || strings.Contains(body, `"use"`) {
		t.Fatalf("list: %d %s", code, body)
	}
	if code, body = call(admin(nil), http.MethodGet, AdminPassNonstopNonRenewalsPath+"?account_id=acct_ns", "op-tok", ""); code != http.StatusOK || !strings.Contains(body, `"use":[{"day":`) {
		t.Fatalf("one account: %d %s", code, body)
	}
	for _, tc := range []struct {
		err                     error
		method, path, key, body string
		want                    int
	}{
		{nil, http.MethodGet, AdminPassNonstopNonRenewalsPath, "gw-tok", "", http.StatusUnauthorized},
		{nil, http.MethodPost, AdminPassNonstopNonRenewalsPath, "op-tok", "", http.StatusMethodNotAllowed},
		{nil, http.MethodGet, AdminPassNonstopNonRenewalsPath + "?account_id=", "op-tok", "", http.StatusBadRequest},
		{nil, http.MethodPost, AdminPassNonstopUndoPath, "gw-tok", undo, http.StatusUnauthorized},
		{nil, http.MethodGet, AdminPassNonstopUndoPath, "op-tok", "", http.StatusMethodNotAllowed},
		{nil, http.MethodPost, AdminPassNonstopUndoPath, "op-tok", `{"account_id":"acct_ns","note":"x"}`, http.StatusBadRequest},
		{prepaid.ErrStripeUpstream, http.MethodPost, AdminPassNonstopUndoPath, "op-tok", undo, http.StatusBadGateway},
		{billing.ErrPassDeepPace, http.MethodPost, AdminPassNonstopUndoPath, "op-tok", undo, http.StatusConflict},
		{billing.ErrPlanNotRenewed, http.MethodPost, AdminPassNonstopUndoPath, "op-tok", undo, http.StatusConflict},
		{billing.ErrAllSubscriptionsRefused, http.MethodPost, AdminPassNonstopUndoPath, "op-tok", undo, http.StatusConflict},
	} {
		if code, body := call(admin(tc.err), tc.method, tc.path, tc.key, tc.body); code != tc.want {
			t.Fatalf("%s %s: %d %s, want %d", tc.method, tc.path, code, body, tc.want)
		}
	}
	if code, body := call(admin(prepaid.ErrPassNotResumable), http.MethodPost, AdminPassNonstopUndoPath, "op-tok", undo); code != http.StatusOK || !strings.Contains(body, "this Pass will not renew") {
		t.Fatalf("not resumable: %d %s", code, body)
	}
	if code, body := call(admin(nil), http.MethodPost, AdminPassNonstopUndoPath, "op-tok", undo); code != http.StatusOK || !strings.Contains(body, `"changed":true`) || !strings.Contains(body, `"active":false`) {
		t.Fatalf("undo: %d %s", code, body)
	}
}
