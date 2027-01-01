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

func (s stubRenewalLocker) LockPlanRenewal(ctx context.Context, accountID, plan, note string, ban bool) (bool, error) {
	if s.err != nil {
		return false, s.err
	}
	if ban {
		return s.store.BanSubscriptions(ctx, accountID, note, s.now)
	}
	return s.store.LockPlanRenewal(ctx, accountID, plan, billing.RenewalLockSourceOperator, billing.RenewalLockModePeriodEnd, "", note, s.now)
}

func (s stubRenewalLocker) BanSubscriptions(ctx context.Context, accountID, _, note string) (bool, error) {
	if s.err != nil {
		return false, s.err
	}
	return s.store.BanSubscriptions(ctx, accountID, note, s.now)
}

func TestPlanNonRenewalAdminRoutes(t *testing.T) {
	store := openTestBillingStore(t)
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	deps := AdminDeps{OperatorKey: "op-secret", Store: store, RenewalLocker: stubRenewalLocker{store: store, now: now}, Logger: zerolog.Nop(), Now: func() time.Time { return now }}
	do := func(deps AdminDeps, method, target, key, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, target, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+key)
		rec := httptest.NewRecorder()
		NewPlanNonRenewalHandler(deps).ServeHTTP(rec, req)
		return rec
	}
	const set, clearPath, good = AdminPlanNonRenewalPath, AdminPlanNonRenewalClearPath, `{"account_id":"acct_x","plan":"unlimited","note":"terms","ban":false}`
	failing := func(err error) AdminDeps {
		d := deps
		d.RenewalLocker = stubRenewalLocker{err: err}
		return d
	}
	noLocker, noKey := deps, deps
	noLocker.RenewalLocker, noKey.OperatorKey = nil, ""
	for _, tc := range []struct {
		name                      string
		deps                      AdminDeps
		method, target, key, body string
		want                      int
	}{
		{"no key", deps, http.MethodPost, set, "", good, 401},
		{"wrong key", deps, http.MethodPost, clearPath, "wrong", good, 401},
		{"key not configured", noKey, http.MethodPost, set, "", good, 401},
		{"method", deps, http.MethodDelete, set, "op-secret", "", 405},
		{"get clear", deps, http.MethodGet, clearPath, "op-secret", "", 405},
		{"path", deps, http.MethodPost, set + "/other", "op-secret", good, 404},
		{"plan", deps, http.MethodPost, set, "op-secret", `{"account_id":"acct_x","plan":"pro","note":"x"}`, 400},
		{"account", deps, http.MethodPost, set, "op-secret", `{"account_id":"bad id","plan":"pass","note":"x"}`, 400},
		{"no note", deps, http.MethodPost, set, "op-secret", `{"account_id":"acct_x","plan":"pass"}`, 400},
		{"clear without note", deps, http.MethodPost, clearPath, "op-secret", `{"account_id":"acct_x","plan":"pass"}`, 400},
		{"unknown field", deps, http.MethodPost, set, "op-secret", `{"account_id":"acct_x","plan":"pass","note":"x","extra":1}`, 400},
		{"ban null", deps, http.MethodPost, set, "op-secret", `{"account_id":"acct_x","plan":"pass","note":"x","ban":null}`, 400},
		{"mode null on set", deps, http.MethodPost, set, "op-secret", `{"account_id":"acct_x","plan":"pass","note":"x","mode":null}`, 400},
		{"plan null on set", deps, http.MethodPost, set, "op-secret", `{"account_id":"acct_x","plan":null,"note":"x"}`, 400},
		{"mode on set", deps, http.MethodPost, set, "op-secret", `{"account_id":"acct_x","plan":"pass","note":"x","mode":"now"}`, 400},
		{"ban on clear", deps, http.MethodPost, clearPath, "op-secret", `{"account_id":"acct_x","plan":"pass","note":"x","ban":false}`, 400},
		{"mode on clear", deps, http.MethodPost, clearPath, "op-secret", `{"account_id":"acct_x","plan":"pass","note":"x","mode":"period_end"}`, 400},
		{"empty body", deps, http.MethodPost, set, "op-secret", ``, 400},
		{"trailing json", deps, http.MethodPost, set, "op-secret", good + `{}`, 400},
		{"bad note beats no plan", failing(prepaid.ErrRenewalLockNoPlan), http.MethodPost, set, "op-secret", `{"account_id":"acct_x","plan":"unlimited","note":"bad\nnote","ban":false}`, 400},
		{"empty note beats revocation off", failing(billing.ErrUnlimitedRevocationDisabled), http.MethodPost, AdminAccountSubscriptionBanPath, "op-secret", `{"account_id":"acct_x","mode":"now","note":"   "}`, 400},
		{"too large", deps, http.MethodPost, set, "op-secret", `{"note":"` + strings.Repeat("x", 20<<10) + `"}`, 413},
		{"get bad account", deps, http.MethodGet, set + "?account_id=", "op-secret", "", 400},
		{"no plan", failing(prepaid.ErrRenewalLockNoPlan), http.MethodPost, set, "op-secret", good, 404},
		{"stripe", failing(prepaid.ErrStripeUpstream), http.MethodPost, set, "op-secret", good, 502},
		{"store unavailable", failing(prepaid.ErrRenewalLockStoreUnavailable), http.MethodPost, set, "op-secret", good, 503},
		{"no stripe service", noLocker, http.MethodPost, set, "op-secret", good, 503},
	} {
		if rec := do(tc.deps, tc.method, tc.target, tc.key, tc.body); rec.Code != tc.want {
			t.Fatalf("%s: %d want %d: %s", tc.name, rec.Code, tc.want, rec.Body)
		}
	}
	const goodClear = `{"account_id":"acct_x","plan":"unlimited","note":"terms"}`
	post := func(path string, wantChanged, wantLocked bool) {
		t.Helper()
		body := good
		if path == clearPath {
			body = goodClear
		}
		rec := do(deps, http.MethodPost, path, "op-secret", body)
		var out struct {
			Changed bool `json:"changed"`
			billing.RenewalLockStatus
		}
		if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &out) != nil || out.Changed != wantChanged || out.Plans[0].Locked != wantLocked {
			t.Fatalf("%s: %d %s", path, rec.Code, rec.Body)
		}
	}
	post(set, true, true)
	post(set, false, true)
	if rec := do(deps, http.MethodGet, set, "op-secret", ""); rec.Code != 200 || !strings.Contains(rec.Body.String(), `"account_id":"acct_x"`) {
		t.Fatalf("list %d %s", rec.Code, rec.Body)
	}
	post(clearPath, true, false)
	if rec := do(deps, http.MethodGet, set, "op-secret", ""); strings.TrimSpace(rec.Body.String()) != `{"locks":[]}` {
		t.Fatalf("empty list %s", rec.Body)
	}
	if rec := do(deps, http.MethodGet, set+"?account_id=acct_x", "op-secret", ""); rec.Code != 200 || !strings.Contains(rec.Body.String(), `"released_at_utc"`) {
		t.Fatalf("history %d %s", rec.Code, rec.Body)
	}
}

func TestSubscriptionBanAdminRoutes(t *testing.T) {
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
	const ban, unban, k = AdminAccountSubscriptionBanPath, AdminAccountSubscriptionUnbanPath, "op-secret"
	const goodBan, goodUnban = `{"account_id":"acct_x","mode":"now","note":"terms"}`, `{"account_id":"acct_x","note":"reviewed"}`
	for _, tc := range []struct {
		name                      string
		locker                    PlanRenewalLocker
		method, target, key, body string
		want                      int
	}{
		{"wrong key", locker, http.MethodPost, ban, "wrong", goodBan, 401},
		{"wrong key unban", locker, http.MethodPost, unban, "wrong", goodUnban, 401},
		{"get unban", locker, http.MethodGet, unban, k, "", 405},
		{"no mode", locker, http.MethodPost, ban, k, goodUnban, 400},
		{"bad mode", locker, http.MethodPost, ban, k, `{"account_id":"acct_x","mode":"later","note":"x"}`, 400},
		{"plan on a ban", locker, http.MethodPost, ban, k, `{"account_id":"acct_x","mode":"now","plan":"pass","note":"x"}`, 400},
		{"plan null on a ban", locker, http.MethodPost, ban, k, `{"account_id":"acct_x","mode":"now","plan":null,"note":"x"}`, 400},
		{"ban null on a ban", locker, http.MethodPost, ban, k, `{"account_id":"acct_x","mode":"now","ban":null,"note":"x"}`, 400},
		{"mode null on a ban", locker, http.MethodPost, ban, k, `{"account_id":"acct_x","mode":null,"note":"x"}`, 400},
		{"plan on unban", locker, http.MethodPost, unban, k, `{"account_id":"acct_x","plan":"pass","note":"x"}`, 400},
		{"ban on unban", locker, http.MethodPost, unban, k, `{"account_id":"acct_x","ban":false,"note":"x"}`, 400},
		{"no note", locker, http.MethodPost, ban, k, `{"account_id":"acct_x","mode":"now"}`, 400},
		{"mode on an unban", locker, http.MethodPost, unban, k, goodBan, 400},
		{"revocation off", stubRenewalLocker{err: billing.ErrUnlimitedRevocationDisabled}, http.MethodPost, ban, k, goodBan, 503},
		{"stripe", stubRenewalLocker{err: prepaid.ErrStripeUpstream}, http.MethodPost, ban, k, goodBan, 502},
	} {
		if rec := do(tc.locker, tc.method, tc.target, tc.key, tc.body); rec.Code != tc.want {
			t.Fatalf("%s: %d want %d: %s", tc.name, rec.Code, tc.want, rec.Body)
		}
	}
	for _, step := range []struct{ target, body, changed, banned string }{
		{ban, goodBan, `"changed":true`, `"subscriptions_banned":true`},
		{ban, goodBan, `"changed":false`, `"subscriptions_banned":true`},
		{unban, goodUnban, `"changed":true`, `"subscriptions_banned":false`},
		// A non-renewal bans unless the operator says otherwise.
		{AdminPlanNonRenewalPath, `{"account_id":"acct_x","plan":"pass","note":"terms"}`, `"changed":true`, `"subscriptions_banned":true`},
	} {
		if rec := do(locker, http.MethodPost, step.target, k, step.body); rec.Code != 200 || !strings.Contains(rec.Body.String(), step.changed) || !strings.Contains(rec.Body.String(), step.banned) {
			t.Fatalf("%s: %d %s", step.target, rec.Code, rec.Body)
		}
	}
	if rec := do(locker, http.MethodGet, ban, k, ""); rec.Code != 200 || !strings.Contains(rec.Body.String(), `{"bans":[{`) {
		t.Fatalf("list %d %s", rec.Code, rec.Body)
	}
	if rec := do(locker, http.MethodGet, ban+"?account_id=acct_x", k, ""); rec.Code != 200 || !strings.Contains(rec.Body.String(), `"release_note":"reviewed"`) {
		t.Fatalf("history %d %s", rec.Code, rec.Body)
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
		t.Fatalf("cancel must not be blocked by sign-in check %d %s", rec.Code, rec.Body)
	}
	// Duplicate Sign-In-Hashes headers must fail closed on bans and purchases,
	// never silently dropping the second header.
	dupReq := httptest.NewRequest(http.MethodPost, path, nil)
	dupReq.Header.Set("Authorization", "Bearer gw-tok")
	dupReq.Header.Set(AccountIDHeader, "acct_x")
	dupReq.Header.Add(prepaid.SignInHashesHeader, "")
	dupReq.Header.Add(prepaid.SignInHashesHeader, hash)
	dupRec := httptest.NewRecorder()
	bans.ServeHTTP(dupRec, dupReq)
	if dupRec.Code != 400 {
		t.Fatalf("duplicate sign-in header on bans: %d %s", dupRec.Code, dupRec.Body)
	}
	dupSub := httptest.NewRequest(http.MethodPost, subscribe, strings.NewReader(body))
	dupSub.Header.Set("Authorization", "Bearer gw-tok")
	dupSub.Header.Set(AccountIDHeader, "acct_y")
	dupSub.Header.Add(prepaid.SignInHashesHeader, "")
	dupSub.Header.Add(prepaid.SignInHashesHeader, hash)
	dupSubRec := httptest.NewRecorder()
	plans.ServeHTTP(dupSubRec, dupSub)
	if dupSubRec.Code != 503 {
		t.Fatalf("duplicate sign-in header on subscribe: %d %s", dupSubRec.Code, dupSubRec.Body)
	}
	release := NewPlanNonRenewalHandler(AdminDeps{OperatorKey: "op-secret", Store: store, Logger: zerolog.Nop(), Now: clock})
	req := httptest.NewRequest(http.MethodPost, AdminAccountSubscriptionMatchPath, strings.NewReader(`{"account_id":"acct_y","note":"other person"}`))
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
