package plansapi

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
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

type stubRenewalLocker struct {
	store *billing.Store
	now   time.Time
	err   error
}

func (s stubRenewalLocker) LockPlanRenewal(ctx context.Context, accountID, plan, note string) (bool, error) {
	if s.err != nil {
		return false, s.err
	}
	return s.store.RefusePlan(ctx, accountID, plan, note, s.now)
}

func (s stubRenewalLocker) UndoPassNonstopNonRenewal(ctx context.Context, accountID string, exemptUntil time.Time, note string) (bool, error) {
	if s.err != nil {
		return true, s.err
	}
	out, err := s.store.UndoPassNonstopNonRenewal(ctx, accountID, exemptUntil, note, time.Now())
	return out.Changed, err
}

func (s stubRenewalLocker) BanSubscriptions(ctx context.Context, accountID, _, note string) (bool, error) {
	if s.err != nil {
		return false, s.err
	}
	return s.store.BanSubscriptions(ctx, accountID, note, s.now)
}

func TestSubscriptionRefusalRoutes(t *testing.T) {
	store := openTestBillingStore(t)
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	locker := stubRenewalLocker{store: store, now: now}
	do := func(locker PlanRenewalLocker, method, target, key, body string) *httptest.ResponseRecorder {
		h := NewPlanNonRenewalHandler(AdminDeps{OperatorKey: "op-secret", Store: store, RenewalLocker: locker, Logger: zerolog.Nop(), Now: func() time.Time { return now }})
		req := httptest.NewRequest(method, target, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+key)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	const refuse, allow, match, k = AdminSubscriptionRefusalPath, AdminSubscriptionRefusalClearPath, AdminSubscriptionRefusalMatchPath, "op-secret"
	const pass, all = `{"account_id":"acct_x","plan":"pass","note":"terms"}`, `{"account_id":"acct_x","plan":"all","mode":"now","note":"terms"}`
	failing := func(err error) PlanRenewalLocker { return stubRenewalLocker{err: err} }
	for _, tc := range []struct {
		name                      string
		locker                    PlanRenewalLocker
		method, target, key, body string
		want                      int
		code                      string
	}{
		{"no key", locker, http.MethodPost, refuse, "", pass, 401, "unauthorized"},
		{"wrong key", locker, http.MethodPost, allow, "wrong", pass, 401, "unauthorized"},
		{"method", locker, http.MethodDelete, refuse, k, "", 405, "method_not_allowed"},
		{"get clear", locker, http.MethodGet, allow, k, "", 405, "method_not_allowed"},
		{"path", locker, http.MethodPost, refuse + "/other", k, pass, 404, "not_found"},
		{"old path", locker, http.MethodPost, "/admin/plans/non-renewal", k, pass, 404, "not_found"},
		{"no plan", locker, http.MethodPost, refuse, k, `{"account_id":"acct_x","note":"x"}`, 400, "invalid_plan"},
		{"no plan with mode", locker, http.MethodPost, refuse, k, `{"account_id":"acct_x","mode":"now","note":"x"}`, 400, "invalid_plan"},
		{"no plan on clear", locker, http.MethodPost, allow, k, `{"account_id":"acct_x","note":"x"}`, 400, "invalid_plan"},
		{"plan null", locker, http.MethodPost, refuse, k, `{"account_id":"acct_x","plan":null,"note":"x"}`, 400, "invalid_plan"},
		{"plan empty", locker, http.MethodPost, refuse, k, `{"account_id":"acct_x","plan":"","note":"x"}`, 400, "invalid_plan"},
		{"plan list", locker, http.MethodPost, refuse, k, `{"account_id":"acct_x","plan":["pass"],"note":"x"}`, 400, "invalid_plan"},
		{"unknown plan", locker, http.MethodPost, refuse, k, `{"account_id":"acct_x","plan":"pass_plus","note":"x"}`, 400, "invalid_plan"},
		{"plan on match release", locker, http.MethodPost, match, k, pass, 400, "invalid_plan"},
		{"all without mode", locker, http.MethodPost, refuse, k, `{"account_id":"acct_x","plan":"all","note":"x"}`, 400, "invalid_mode"},
		{"all with bad mode", locker, http.MethodPost, refuse, k, `{"account_id":"acct_x","plan":"all","mode":"later","note":"x"}`, 400, "invalid_mode"},
		{"all with null mode", locker, http.MethodPost, refuse, k, `{"account_id":"acct_x","plan":"all","mode":null,"note":"x"}`, 400, "invalid_mode"},
		{"one plan with mode", locker, http.MethodPost, refuse, k, `{"account_id":"acct_x","plan":"pass","mode":"period_end","note":"x"}`, 400, "invalid_mode"},
		{"mode on clear", locker, http.MethodPost, allow, k, all, 400, "invalid_mode"},
		{"ban is no field", locker, http.MethodPost, refuse, k, `{"account_id":"acct_x","plan":"pass","note":"x","ban":false}`, 400, "invalid_json"},
		{"empty body", locker, http.MethodPost, refuse, k, ``, 400, "invalid_json"},
		{"trailing json", locker, http.MethodPost, refuse, k, pass + `{}`, 400, "invalid_json"},
		{"account", locker, http.MethodPost, refuse, k, `{"account_id":"bad id","plan":"pass","note":"x"}`, 400, "invalid_account"},
		{"get bad account", locker, http.MethodGet, refuse + "?account_id=", k, "", 400, "invalid_account"},
		{"no note", locker, http.MethodPost, refuse, k, `{"account_id":"acct_x","plan":"pass"}`, 400, "invalid_note"},
		{"no note on clear", locker, http.MethodPost, allow, k, `{"account_id":"acct_x","plan":"pass"}`, 400, "invalid_note"},
		{"note is checked first", failing(billing.ErrUnlimitedRevocationDisabled), http.MethodPost, refuse, k, `{"account_id":"acct_x","plan":"all","mode":"now","note":"bad\nnote"}`, 400, "invalid_note"},
		{"too large", locker, http.MethodPost, refuse, k, `{"note":"` + strings.Repeat("x", 20<<10) + `"}`, 413, "request_too_large"},
		{"stripe", failing(prepaid.ErrStripeUpstream), http.MethodPost, refuse, k, pass, 502, "stripe_upstream_error"},
		{"stripe, all", failing(prepaid.ErrStripeUpstream), http.MethodPost, refuse, k, all, 502, "stripe_upstream_error"},
		{"revocation off", failing(billing.ErrUnlimitedRevocationDisabled), http.MethodPost, refuse, k, all, 503, "revocation_disabled"},
		{"store unavailable", failing(prepaid.ErrRenewalLockStoreUnavailable), http.MethodPost, refuse, k, pass, 503, "subscription_refusal_failed"},
		{"no service", nil, http.MethodPost, refuse, k, pass, 503, "subscription_refusal_unavailable"},
	} {
		if rec := do(tc.locker, tc.method, tc.target, tc.key, tc.body); rec.Code != tc.want || !strings.Contains(rec.Body.String(), `"`+tc.code+`"`) {
			t.Fatalf("%s: %d want %d %s: %s", tc.name, rec.Code, tc.want, tc.code, rec.Body)
		}
	}
	unlimited := strings.Replace(pass, "pass", "unlimited", 1)
	clearAll := strings.Replace(pass, "pass", "all", 1)
	for i, step := range []struct {
		target, body string
		want         int
		contains     []string
	}{
		{refuse, pass, 200, []string{`"changed":true`, `"refused":["pass"]`, `"all_subscriptions_refused":false`}},
		{refuse, pass, 200, []string{`"changed":false`, `"refused":["pass"]`}},
		{refuse, unlimited, 200, []string{`"changed":true`, `"refused":["unlimited","pass"]`}},
		{allow, pass, 200, []string{`"changed":true`, `"refused":["unlimited"]`}},
		{allow, pass, 200, []string{`"changed":false`, `"refused":["unlimited"]`}},
		{refuse, all, 200, []string{`"changed":true`, `"refused":["all","unlimited"]`, `"all_subscriptions_refused":true`}},
		{refuse, all, 200, []string{`"changed":false`}},
		{refuse, pass, 409, []string{`"all_subscriptions_refused"`, "Nothing was changed"}},
		{allow, unlimited, 409, []string{`"all_subscriptions_refused"`, "Nothing was changed"}},
		{allow, clearAll, 200, []string{`"changed":true`, `"refused":["unlimited"]`}},
		{allow, clearAll, 200, []string{`"changed":false`, `"refused":["unlimited"]`}},
		{allow, unlimited, 200, []string{`"changed":true`, `"refused":[]`}},
	} {
		rec := do(locker, http.MethodPost, step.target, k, step.body)
		if rec.Code != step.want || strings.Contains(rec.Body.String(), "ban") {
			t.Fatalf("step %d: %d %s", i, rec.Code, rec.Body)
		}
		for _, c := range step.contains {
			if !strings.Contains(rec.Body.String(), c) {
				t.Fatalf("step %d: no %s in %s", i, c, rec.Body)
			}
		}
	}
	if rec := do(locker, http.MethodGet, refuse, k, ""); strings.TrimSpace(rec.Body.String()) != `{"refusals":[]}` {
		t.Fatalf("empty list %d %s", rec.Code, rec.Body)
	}
	if rec := do(locker, http.MethodGet, refuse+"?account_id=acct_x", k, ""); rec.Code != 200 || !strings.Contains(rec.Body.String(), `"release_note":"terms"`) {
		t.Fatalf("history %d %s", rec.Code, rec.Body)
	}
	do(locker, http.MethodPost, refuse, k, pass)
	now = now.Add(time.Minute)
	locker.now = now
	do(locker, http.MethodPost, refuse, k, strings.Replace(all, "acct_x", "acct_y", 1))
	// Not listed: a lock that came with "all", and an automatic one.
	for acct, source := range map[string]string{"acct_y": billing.RenewalLockSourceOperator, "acct_z": billing.RenewalLockSourceAutomatic} {
		if changed, err := store.LockPlanRenewal(context.Background(), acct, "pass", source, billing.RenewalLockModePeriodEnd, "sub_z", "terms", now); err != nil || !changed {
			t.Fatalf("lock %s: %v %v", acct, changed, err)
		}
	}
	want := `{"refusals":[{"account_id":"acct_y","plan":"all","note":"terms","refused_at_utc":"2026-12-30T12:01:00Z"},{"account_id":"acct_x","plan":"pass","note":"terms","refused_at_utc":"2026-12-30T12:00:00Z"}]}`
	if rec := do(locker, http.MethodGet, refuse, k, ""); strings.TrimSpace(rec.Body.String()) != want {
		t.Fatalf("list %d %s", rec.Code, rec.Body)
	}
}

// An ID without any records is accepted, but every answer says so.
func TestRefusalOfUnknownAccount(t *testing.T) {
	store := openTestBillingStore(t)
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	if err := store.SyncAccountGoogle(context.Background(), "acct_real", "8001", now); err != nil {
		t.Fatal(err)
	}
	h := NewPlanNonRenewalHandler(AdminDeps{OperatorKey: "k", Store: store, RenewalLocker: stubRenewalLocker{store: store, now: now}, Logger: zerolog.Nop()})
	for acct, known := range map[string]bool{"acct_real": true, "acct_typo": false} {
		for _, body := range []string{`"plan":"pass"`, `"plan":"all","mode":"now"`, ""} {
			req := httptest.NewRequest(http.MethodPost, AdminSubscriptionRefusalPath, strings.NewReader(`{"account_id":"`+acct+`","note":"x",`+body+`}`))
			if body == "" {
				req = httptest.NewRequest(http.MethodGet, AdminSubscriptionRefusalPath+"?account_id="+acct, nil)
			}
			req.Header.Set("Authorization", "Bearer k")
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if got := rec.Body.String(); rec.Code != 200 || !strings.Contains(got, fmt.Sprintf(`"account_known":%t`, known)) || strings.Contains(got, `"warning"`) == known {
				t.Fatalf("%s %s: %d %s", acct, body, rec.Code, got)
			}
		}
	}
}

func TestSubscriptionBanSignIns(t *testing.T) {
	store := openTestBillingStore(t)
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	cfg := config.DefaultUnlimitedPlanConfig()
	cfg.SalesEnabled = true
	store.SetUnlimitedPlanConfig(cfg)
	bans := NewSubscriptionBanSignInsHandler(UnlimitedNudgeDeps{GatewayServiceToken: "gw-tok", Store: store, Logger: zerolog.Nop(), Now: clock})
	plans := NewHandler(Deps{GatewayServiceToken: "gw-tok", Store: store, Logger: zerolog.Nop(), Now: clock})
	do := func(h http.Handler, method, path, key, acct, hashes, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set(AccountIDHeader, acct)
		req.Header.Set(prepaid.SignInHashesHeader, hashes)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	hash := strings.Repeat("a", 64)
	if _, err := store.BanSubscriptions(context.Background(), "acct_x", "terms", now); err != nil {
		t.Fatal(err)
	}
	const path, subscribe = SubscriptionBanSignInsPath, PlansPrefix + "subscribe"
	const body = `{"tier":"unlimited"}`
	// Off, whatever the gateway sends is not read, kept or answered with a 403.
	if rec := do(bans, http.MethodGet, path, "gw-tok", "", "", ""); rec.Code != 200 || !strings.Contains(rec.Body.String(), `"account_ids":[]`) {
		t.Fatalf("list while off %d %s", rec.Code, rec.Body)
	}
	for _, hashes := range []string{hash, "x"} {
		do(bans, http.MethodPost, path, "gw-tok", "acct_x", hashes, "")
		if rec := do(plans, http.MethodPost, subscribe, "gw-tok", "acct_y", hashes, body); rec.Code == 403 || rec.Code == 503 {
			t.Fatalf("purchase while off %d %s", rec.Code, rec.Body)
		}
	}
	if err := store.SetSubscriptionBanMatching(context.Background(), true, now); err != nil {
		t.Fatal(err)
	}
	if rec := do(bans, http.MethodGet, path, "gw-tok", "", "", ""); rec.Code != 200 || !strings.Contains(rec.Body.String(), `["acct_x"]`) {
		t.Fatalf("list %d %s", rec.Code, rec.Body)
	}
	for name, tc := range map[string]struct {
		method, key, hashes string
		want                int
	}{"key": {http.MethodPost, "wrong", hash, 401}, "none": {http.MethodPost, "gw-tok", "", 400}, "bad": {http.MethodPost, "gw-tok", "x", 400}, "method": {http.MethodPut, "gw-tok", hash, 405}, "ok": {http.MethodPost, "gw-tok", hash, 200}} {
		if rec := do(bans, tc.method, path, tc.key, "acct_x", tc.hashes, ""); rec.Code != tc.want {
			t.Fatalf("%s: %d %s", name, rec.Code, rec.Body)
		}
	}
	if rec := do(bans, http.MethodGet, path, "gw-tok", "", "", ""); !strings.Contains(rec.Body.String(), `"account_ids":[]`) {
		t.Fatalf("list after the answer %s", rec.Body)
	}
	if rec := do(plans, http.MethodPost, subscribe, "gw-tok", "acct_y", hash, body); rec.Code != 403 || !strings.Contains(rec.Body.String(), `"subscriptions_unavailable"`) {
		t.Fatalf("same sign-in %d %s", rec.Code, rec.Body)
	}
	if rec := do(plans, http.MethodPost, subscribe, "gw-tok", "acct_z", "x", body); rec.Code != 503 {
		t.Fatalf("a purchase that cannot be checked %d %s", rec.Code, rec.Body)
	}
	if rec := do(plans, http.MethodGet, PlansPrefix+"me", "gw-tok", "acct_z", "x", ""); rec.Code != 200 {
		t.Fatalf("a read that cannot be checked %d %s", rec.Code, rec.Body)
	}
	if rec := do(plans, http.MethodPost, PlansPrefix+"cancel", "gw-tok", "acct_z", "x", `{}`); rec.Code == 503 {
		t.Fatalf("cancel blocked by sign-in check %d %s", rec.Code, rec.Body)
	}
	for _, tc := range []struct {
		h    http.Handler
		url  string
		acct string
		want int
	}{{bans, path, "acct_x", 400}, {plans, subscribe, "acct_y", 503}} {
		r := httptest.NewRequest(http.MethodPost, tc.url, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer gw-tok")
		r.Header.Set(AccountIDHeader, tc.acct)
		r.Header.Add(prepaid.SignInHashesHeader, "")
		r.Header.Add(prepaid.SignInHashesHeader, hash)
		w := httptest.NewRecorder()
		tc.h.ServeHTTP(w, r)
		if w.Code != tc.want {
			t.Fatalf("dup header %s: %d %s", tc.url, w.Code, w.Body)
		}
	}
	release := NewPlanNonRenewalHandler(AdminDeps{OperatorKey: "op-secret", Store: store, Logger: zerolog.Nop(), Now: clock})
	req := httptest.NewRequest(http.MethodPost, AdminSubscriptionRefusalMatchPath, strings.NewReader(`{"account_id":"acct_y","note":"other person"}`))
	req.Header.Set("Authorization", "Bearer op-secret")
	rec := httptest.NewRecorder()
	release.ServeHTTP(rec, req)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"changed":true`) || !strings.Contains(rec.Body.String(), `"subscriptions_matched":false`) {
		t.Fatalf("release %d %s", rec.Code, rec.Body)
	}
}

// The customer routes answer a refused plan with one code each.
func TestPlanNotRenewedCode(t *testing.T) {
	h := &Handler{deps: Deps{Logger: zerolog.Nop()}}
	for name, write := range map[string]func(http.ResponseWriter, string, string, error){"card": h.writeCardError, "pass": h.writePassError} {
		rec := httptest.NewRecorder()
		write(rec, "acct_x", "resume", billing.ErrPlanNotRenewed)
		if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), `"plan_not_renewed"`) {
			t.Fatalf("%s: %d %s", name, rec.Code, rec.Body)
		}
		rec = httptest.NewRecorder()
		write(rec, "acct_x", "resume", billing.ErrSubscriptionsUnavailable)
		if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), `"subscriptions_unavailable"`) {
			t.Fatalf("%s: %d %s", name, rec.Code, rec.Body)
		}
	}
}

// Both grant routes refuse a stopped account with a status that the gateway
// passes on to support staff.
func TestGrantRoutesRefuseStoppedAccount(t *testing.T) {
	store := openTestBillingStore(t)
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	ctx := context.Background()
	store.SetUnlimitedPlanConfig(config.UnlimitedPlanConfig{MaxActiveSubscribers: 20, RevocationEnabled: true})
	for i, acct := range []string{"acct_ban", "acct_lock"} {
		if err := store.SyncAccountGoogle(ctx, acct, fmt.Sprintf("800%d", i), now); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := store.BanSubscriptions(ctx, "acct_ban", "terms", now); err != nil {
		t.Fatal(err)
	}
	if _, err := store.LockPlanRenewal(ctx, "acct_lock", "unlimited", billing.RenewalLockSourceOperator, billing.RenewalLockModePeriodEnd, "", "terms", now); err != nil {
		t.Fatal(err)
	}
	const token = "gw-service-token-1234567890abcdef"
	clock := func() time.Time { return now }
	for path, h := range map[string]http.Handler{
		AdminUnlimitedGrantPath:           NewUnlimitedGrantHandler(AdminDeps{OperatorKey: token, Store: store, Logger: zerolog.Nop(), Now: clock}),
		InternalSupportUnlimitedGrantPath: NewSupportGrantsHandler(SupportGrantsDeps{GatewayServiceToken: token, Store: store, Logger: zerolog.Nop(), Now: clock}),
	} {
		for acct, code := range map[string]string{"acct_ban": "subscriptions_unavailable", "acct_lock": "plan_not_renewed"} {
			req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"account_id":"`+acct+`","note":"n","idempotency_key":"k"}`))
			req.Header.Set("Authorization", "Bearer "+token)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), `"`+code+`"`) {
				t.Fatalf("%s %s: %d %s", path, acct, rec.Code, rec.Body)
			}
		}
	}
}

func getNotices(store *billing.Store, clock func() time.Time, method, key, query string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, PlanNonRenewalNoticesPath+query, nil)
	req.Header.Set("Authorization", "Bearer "+key)
	rec := httptest.NewRecorder()
	NewPlanNonRenewalNoticesHandler(UnlimitedNudgeDeps{GatewayServiceToken: "gw-tok", Store: store, Logger: zerolog.Nop(), Now: clock}).ServeHTTP(rec, req)
	return rec
}

func TestPlanNonRenewalNoticesRoute(t *testing.T) {
	store := openTestBillingStore(t)
	clock := func() time.Time { return time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC) }
	for _, tc := range []struct {
		method, key, query string
		want               int
	}{
		{http.MethodGet, "wrong", "", 401}, {http.MethodPost, "gw-tok", "", 405}, {http.MethodGet, "gw-tok", "?limit=0", 400},
		{http.MethodGet, "gw-tok", "?limit=501", 400}, {http.MethodGet, "gw-tok", "?after_id=-1", 400}, {http.MethodGet, "gw-tok", "", 200},
	} {
		if rec := getNotices(store, clock, tc.method, tc.key, tc.query); rec.Code != tc.want || (tc.want == 200 && !strings.Contains(rec.Body.String(), `"notices":[]`)) {
			t.Fatalf("%+v: %d %s", tc, rec.Code, rec.Body)
		}
	}
}

// The automatic Pass non-renewal is announced, once, and only when the
// customer had not cancelled already.
func TestPassAutomaticNonRenewalNotice(t *testing.T) {
	ctx, now := context.Background(), time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	end := now.Add(30 * 24 * time.Hour)
	for _, cancelledFirst := range []bool{false, true} {
		store := openTestBillingStore(t)
		cfg := store.PassPlanConfig()
		cfg.SalesEnabled, cfg.RevocationEnabled = true, true
		cfg.AbusePacing.Enabled, cfg.AbusePacing.AutoNonRenewOnDeep = true, true
		store.SetPassPlanConfig(cfg)
		if _, _, err := store.CheckAndMintPassInvoice(ctx, billing.PassInvoiceInput{
			InvoiceID: "in_n", SubscriptionID: "sub_n", AccountID: "acct_n", CustomerID: "cus_n", Tier: billing.PassTierStandard,
			PaymentIntentID: "pi_n", AmountCents: cfg.Tiers.Pass.PriceCents, PeriodStartMs: now.UnixMilli(), PeriodEndMs: end.UnixMilli(),
			Card: billing.PassCardTelemetry{Fingerprint: "fp_n"},
		}, now); err != nil {
			t.Fatal(err)
		}
		renewalOff := func() {
			t.Helper()
			if _, err := store.SetPassSubscriptionStatus(ctx, "sub_n", "active", true, now.UnixMilli(), end.UnixMilli(), 0, now); err != nil {
				t.Fatal(err)
			}
		}
		if cancelledFirst {
			renewalOff()
		}
		clock := func() time.Time { return now }
		h := NewHandler(Deps{GatewayServiceToken: "gw-tok", Store: store, PassCard: &stubPassCard{}, Logger: zerolog.Nop(), Now: clock})
		for range 2 {
			req := httptest.NewRequest(http.MethodPost, "/internal/plans/pass/pace", bytes.NewReader([]byte(`{"tier":"deep"}`)))
			req.Header.Set("Authorization", "Bearer gw-tok")
			req.Header.Set(AccountIDHeader, "acct_n")
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("pace %d %s", rec.Code, rec.Body)
			}
			renewalOff()
		}
		rec := getNotices(store, clock, http.MethodGet, "gw-tok", "")
		var out struct {
			Notices []billing.PlanNonRenewalNotice `json:"notices"`
		}
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &out) != nil || strings.Contains(rec.Body.String(), passNonRenewNote) {
			t.Fatalf("notices %d %s", rec.Code, rec.Body)
		}
		if want := !cancelledFirst; (len(out.Notices) == 1) != want || (want && (out.Notices[0].Tier != "pass" || out.Notices[0].Mode != billing.RenewalLockModePeriodEnd || out.Notices[0].Source != billing.RenewalLockSourceAutomatic || out.Notices[0].PeriodEndUTC != end.Format(time.RFC3339))) {
			t.Fatalf("cancelledFirst=%v notices %+v", cancelledFirst, out.Notices)
		}
	}
}

func TestLockPassAutomaticNonRenewalGuards(t *testing.T) {
	ctx, now := context.Background(), time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	end := now.Add(30 * 24 * time.Hour)
	store := openTestBillingStore(t)
	cfg := store.PassPlanConfig()
	cfg.SalesEnabled, cfg.RevocationEnabled = true, true
	store.SetPassPlanConfig(cfg)
	if _, _, err := store.CheckAndMintPassInvoice(ctx, billing.PassInvoiceInput{
		InvoiceID: "in_g", SubscriptionID: "sub_g", AccountID: "acct_g", CustomerID: "cus_g", Tier: billing.PassTierStandard,
		PaymentIntentID: "pi_g", AmountCents: cfg.Tiers.Pass.PriceCents, PeriodStartMs: now.UnixMilli(), PeriodEndMs: end.UnixMilli(),
		Card: billing.PassCardTelemetry{Fingerprint: "fp_g"},
	}, now); err != nil {
		t.Fatal(err)
	}
	// Wrong account or missing subscription returns false without locking.
	for _, tc := range []struct{ acct, sub string }{{"acct_other", "sub_g"}, {"acct_g", "sub_missing"}} {
		if ok, err := store.LockPassAutomaticNonRenewal(ctx, tc.acct, tc.sub, passNonRenewNote, now); err != nil || ok {
			t.Fatalf("guard %+v: ok=%v err=%v", tc, ok, err)
		}
	}
	// Active operator lock blocks automatic lock creation (so unban won't leave an automatic lock behind).
	if _, err := store.LockPlanRenewal(ctx, "acct_g", billing.RenewalLockPlanPass, billing.RenewalLockSourceOperator, billing.RenewalLockModePeriodEnd, "sub_g", "op", now); err != nil {
		t.Fatal(err)
	}
	if ok, err := store.LockPassAutomaticNonRenewal(ctx, "acct_g", "sub_g", passNonRenewNote, now); err != nil || ok {
		t.Fatalf("operator lock should block automatic: ok=%v err=%v", ok, err)
	}
	if _, err := store.UnlockPlanRenewal(ctx, "acct_g", billing.RenewalLockPlanPass, "cleared", now); err != nil {
		t.Fatal(err)
	}
	// Eligible live Pass gets an automatic lock, and retries return shouldStop=true.
	for range 2 {
		if ok, err := store.LockPassAutomaticNonRenewal(ctx, "acct_g", "sub_g", passNonRenewNote, now); err != nil || !ok {
			t.Fatalf("expected eligible lock: ok=%v err=%v", ok, err)
		}
	}
	// Once cancel_at_period_end is true, automatic lock reports shouldStop=false.
	if _, err := store.SetPassSubscriptionStatus(ctx, "sub_g", "active", true, now.UnixMilli(), end.UnixMilli(), 0, now); err != nil {
		t.Fatal(err)
	}
	if ok, err := store.LockPassAutomaticNonRenewal(ctx, "acct_g", "sub_g", passNonRenewNote, now); err != nil || ok {
		t.Fatalf("cancelled pass should skip: ok=%v err=%v", ok, err)
	}
}
