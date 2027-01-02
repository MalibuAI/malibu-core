package router

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/auth"
	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/notifications"
	"github.com/augstar/macprovider-gateway/internal/storage"
)

var unsubscribeTestSecret = strings.Repeat("u", 40)

func withUnsubscribeSecret(cfg *config.Config) {
	cfg.Notifications.UnsubscribeHMACSecret = unsubscribeTestSecret
}

func unsubscribeToken(t *testing.T, accountID string, issued time.Time) string {
	t.Helper()
	signer, err := notifications.NewTokenSigner(unsubscribeTestSecret)
	if err != nil {
		t.Fatal(err)
	}
	token, err := signer.Sign(accountID, issued)
	if err != nil {
		t.Fatal(err)
	}
	return token
}

func TestNotificationsUnsubscribeGetConfirmsAndPostUnsubscribes(t *testing.T) {
	ctx := context.Background()
	h, store, _, _ := newTestHarnessConfig(t, fakeOAuth{}, withUnsubscribeSecret)
	token := unsubscribeToken(t, "acct_unsub", fixedNow())

	// GET (footer link, or a link scanner) shows the confirm page and
	// changes nothing.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/notifications/unsubscribe?token="+token, nil))
	body := rec.Body.String()
	if rec.Code != http.StatusOK || !strings.Contains(body, "Stop Malibu email reminders?") || !strings.Contains(body, `<form method="post" action="/v1/notifications/unsubscribe?token=`) {
		t.Fatalf("GET status=%d body=%s", rec.Code, body)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
		t.Fatalf("content-type = %q", ct)
	}
	csp := rec.Header().Get("Content-Security-Policy")
	if !strings.Contains(csp, "form-action 'self'") || !strings.Contains(rec.Header().Get("Cache-Control"), "no-store") {
		t.Fatalf("headers: %v", rec.Header())
	}
	if !strings.Contains(body, "#143A45") || !strings.Contains(body, "logo-mark-white.png") {
		t.Fatal("page lost its brand card")
	}
	if prefs, _ := store.GetEmailNotificationPrefs(ctx, "acct_unsub"); !prefs.QuotaRefillEnabled {
		t.Fatal("GET unsubscribed")
	}

	// The page's button: a browser form POST gets the HTML result, twice.
	for i := 0; i < 2; i++ {
		req := httptest.NewRequest(http.MethodPost, "/v1/notifications/unsubscribe?token="+token, strings.NewReader(""))
		req.Header.Set("Accept", "text/html,application/xhtml+xml")
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "unsubscribed") || strings.Contains(rec.Body.String(), "<form") {
			t.Fatalf("form POST %d status=%d body=%s", i, rec.Code, rec.Body.String())
		}
	}
	if prefs, _ := store.GetEmailNotificationPrefs(ctx, "acct_unsub"); prefs.QuotaRefillEnabled {
		t.Fatal("form POST did not unsubscribe")
	}

	// RFC 8058 POST from the mail client: plain text.
	token2 := unsubscribeToken(t, "acct_post", fixedNow())
	req := httptest.NewRequest(http.MethodPost, "/v1/notifications/unsubscribe?token="+token2, strings.NewReader("List-Unsubscribe=One-Click"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.HasPrefix(rec.Header().Get("Content-Type"), "text/plain") {
		t.Fatalf("POST status=%d ct=%q", rec.Code, rec.Header().Get("Content-Type"))
	}
	if prefs, _ := store.GetEmailNotificationPrefs(ctx, "acct_post"); prefs.QuotaRefillEnabled {
		t.Fatal("POST did not unsubscribe")
	}
}

func TestNotificationsUnsubscribeRejectsBadTokensGenerically(t *testing.T) {
	ctx := context.Background()
	h, store, _, _ := newTestHarnessConfig(t, fakeOAuth{}, withUnsubscribeSecret)
	good := unsubscribeToken(t, "acct_x", fixedNow())
	expired := unsubscribeToken(t, "acct_x", fixedNow().Add(-91*24*time.Hour))
	bodies := map[string]bool{}
	for _, tok := range []string{"", "garbage", good[:len(good)-2] + "AA", expired} {
		for _, method := range []string{http.MethodGet, http.MethodPost} {
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(method, "/v1/notifications/unsubscribe?token="+tok, nil))
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("%s token=%q status=%d", method, tok, rec.Code)
			}
			bodies[method+rec.Body.String()] = true
		}
	}
	if len(bodies) != 2 {
		t.Fatalf("bad-token responses differ by token: %d variants", len(bodies))
	}
	if prefs, _ := store.GetEmailNotificationPrefs(ctx, "acct_x"); !prefs.QuotaRefillEnabled {
		t.Fatal("rejected token changed settings")
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodDelete, "/v1/notifications/unsubscribe?token="+good, nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("DELETE status=%d", rec.Code)
	}
}

func TestNotificationsUnsubscribeRouteNeedsSecret(t *testing.T) {
	h, _, _, _ := newTestHarness(t, fakeOAuth{})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/notifications/unsubscribe?token=x", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status=%d without a secret", rec.Code)
	}
}

func TestAccountNotificationsGetPatch(t *testing.T) {
	ctx := context.Background()
	h, store, _, cfg := newTestHarness(t, fakeOAuth{})
	key := createAccountAndKey(t, store, cfg, "acct_settings")
	if err := store.AddAccountIdentity(ctx, storage.AccountIdentity{AccountID: "acct_settings", Provider: "github", ProviderUserID: "gh-settings", Email: "me@example.com", CreatedAt: fixedNow()}); err != nil {
		t.Fatal(err)
	}
	do := func(method, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "/v1/account/notifications", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+key)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	rec := do(http.MethodGet, "")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"quota_refill_enabled":true`) || !strings.Contains(rec.Body.String(), `"email_on_file":true`) {
		t.Fatalf("GET status=%d body=%s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "me@example.com") {
		t.Fatal("settings response leaked the email address")
	}
	rec = do(http.MethodPatch, `{"quota_refill_enabled":false}`)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"quota_refill_enabled":false`) {
		t.Fatalf("PATCH status=%d body=%s", rec.Code, rec.Body.String())
	}
	for _, bad := range []string{``, `{}`, `{"quota_refill_enabled":"no"}`, `{"quota_refill_enabled":true,"email":"x@y.z"}`} {
		if rec := do(http.MethodPatch, bad); rec.Code != http.StatusBadRequest {
			t.Fatalf("PATCH %q status=%d", bad, rec.Code)
		}
	}
	rec = do(http.MethodPatch, `{"quota_refill_enabled":true}`)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"quota_refill_enabled":true`) {
		t.Fatalf("re-enable status=%d body=%s", rec.Code, rec.Body.String())
	}
	unauth := httptest.NewRecorder()
	h.ServeHTTP(unauth, httptest.NewRequest(http.MethodGet, "/v1/account/notifications", nil))
	if unauth.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated status=%d", unauth.Code)
	}
}

func TestGitHubCallbackBackfillsReturningUserEmail(t *testing.T) {
	ctx := context.Background()
	identity := auth.OAuthIdentity{ProviderUserID: "returning-gh", Email: "verified@example.com", Scopes: []string{"read:user", "user:email"}}
	h, store, _, _ := newTestHarness(t, fakeOAuth{identity: identity})
	if err := store.CreateAccount(ctx, storage.Account{AccountID: "acct_returning", Status: "active", QuotaClass: "default", ConcurrencyClass: "default", CreatedAt: fixedNow()}); err != nil {
		t.Fatal(err)
	}
	if err := store.AddAccountIdentity(ctx, storage.AccountIdentity{AccountID: "acct_returning", Provider: "github", ProviderUserID: "returning-gh", CreatedAt: fixedNow()}); err != nil {
		t.Fatal(err)
	}
	completeOAuth(t, h, "mint", "https://api.malibu.tech/auth/github/callback")
	got, err := store.LookupAccountIdentityByProvider(ctx, "acct_returning", "github")
	if err != nil || got.Email != "verified@example.com" {
		t.Fatalf("email=%q err=%v", got.Email, err)
	}
}

func TestGitHubCallbackBackfillNeverOverwritesOrStoresNoreply(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct{ stored, incoming, want string }{
		{"keep@example.com", "new@example.com", "keep@example.com"},
		{"", "1+me@users.noreply.github.com", ""},
	} {
		identity := auth.OAuthIdentity{ProviderUserID: "gh-" + tc.want + tc.incoming, Email: tc.incoming, Scopes: []string{"read:user"}}
		h, store, _, _ := newTestHarness(t, fakeOAuth{identity: identity})
		if err := store.CreateAccount(ctx, storage.Account{AccountID: "acct_b", Status: "active", QuotaClass: "default", ConcurrencyClass: "default", CreatedAt: fixedNow()}); err != nil {
			t.Fatal(err)
		}
		if err := store.AddAccountIdentity(ctx, storage.AccountIdentity{AccountID: "acct_b", Provider: "github", ProviderUserID: identity.ProviderUserID, Email: tc.stored, CreatedAt: fixedNow()}); err != nil {
			t.Fatal(err)
		}
		completeOAuth(t, h, "mint", "https://api.malibu.tech/auth/github/callback")
		got, _ := store.LookupAccountIdentityByProvider(ctx, "acct_b", "github")
		if got.Email != tc.want {
			t.Fatalf("stored=%q incoming=%q => %q, want %q", tc.stored, tc.incoming, got.Email, tc.want)
		}
	}
}

// A GitHub identity stored before provider_email_verified existed must pass the
// Pass reputation gate after its owner signs in with GitHub again.
func TestGitHubCallbackMarksReturningUserEmailVerified(t *testing.T) {
	ctx := context.Background()
	created := fixedNow().Add(-3 * 365 * 24 * time.Hour)
	for _, tc := range []struct {
		name, stored string
		verified     []string
		want         bool
	}{
		{"stored is the primary", "dev@example.com", []string{"dev@example.com"}, true},
		{"stored is a secondary, other case", "Public@Example.com", []string{"dev@example.com", "public@example.com"}, true},
		{"stored not confirmed by GitHub", "someone@example.com", []string{"dev@example.com"}, false},
		{"stored plus-tag variant not confirmed", "dev+x@example.com", []string{"dev@example.com"}, false},
		{"GitHub returned no emails", "dev@example.com", nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			identity := auth.OAuthIdentity{ProviderUserID: "old-gh", VerifiedEmails: tc.verified, Scopes: []string{"read:user", "user:email"}, ProviderCreatedAt: created}
			if len(tc.verified) > 0 {
				identity.Email = tc.verified[0]
			}
			h, store, _, _ := newTestHarness(t, fakeOAuth{identity: identity})
			if err := store.CreateAccount(ctx, storage.Account{AccountID: "acct_old", Status: "active", QuotaClass: "default", ConcurrencyClass: "default", CreatedAt: fixedNow()}); err != nil {
				t.Fatal(err)
			}
			if err := store.AddAccountIdentity(ctx, storage.AccountIdentity{AccountID: "acct_old", Provider: "github", ProviderUserID: "old-gh", Email: tc.stored, CreatedAt: fixedNow()}); err != nil {
				t.Fatal(err)
			}
			completeOAuth(t, h, "mint", "https://api.malibu.tech/auth/github/callback")
			got, err := store.LookupAccountIdentityByProvider(ctx, "acct_old", "github")
			if err != nil || got.Email != tc.stored || got.ProviderEmailVerified != tc.want {
				t.Fatalf("identity=%+v err=%v, want email %q verified=%v", got, err, tc.stored, tc.want)
			}

			coord := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_ = json.NewEncoder(w).Encode(passReputationResponse{MinGitHubAgeDays: 180, MinSettledPAYGCredits: 5_000_000, MinAccountAgeDays: 14})
			}))
			defer coord.Close()
			cfg := config.Default()
			cfg.Coordinator.BuyerURL = coord.URL
			cfg.Coordinator.ServiceToken = "tok"
			s := &Server{cfg: cfg, client: coord.Client(), store: store, now: fixedNow}
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, "/v1/plans/pass/checkout", nil)
			if allowed := s.passReputationGate(ctx, rec, req, "acct_old", []byte(`{"tier":"pass"}`)); allowed != tc.want {
				t.Fatalf("gate allowed=%v want %v (code=%d body=%s)", allowed, tc.want, rec.Code, rec.Body.String())
			}
		})
	}
}

func TestAccountHasPaidFundingFailsClosed(t *testing.T) {
	cases := []struct {
		name    string
		status  int
		body    string
		want    bool
		wantErr bool
	}{
		{"never paid", http.StatusOK, `{"paid":"0","available":"0","credit_balance":"0"}`, false, false},
		{"paid before", http.StatusOK, `{"paid":"9.00","available":"0"}`, true, false},
		{"credit", http.StatusOK, `{"paid":"0","available":"1.5"}`, true, false},
		{"held credit", http.StatusOK, `{"paid":"0","available":"0","held":"0.4"}`, true, false},
		{"disputed", http.StatusOK, `{"paid":"0","available":"0","stripe_dispute_frozen":true}`, true, false},
		{"clawback owed", http.StatusOK, `{"paid":"0","available":"0","stripe_clawback_owed_usd":"3"}`, true, false},
		{"unreadable", http.StatusOK, `not json`, false, true},
		{"bad paid field", http.StatusOK, `{"paid":{"x":1},"available":"0"}`, false, true},
		{"coordinator error", http.StatusBadGateway, `{}`, false, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				return responseWithBody(tc.status, http.Header{"Content-Type": []string{"application/json"}}, tc.body), nil
			})}
			_, store, _, cfg := newTestHarness(t, fakeOAuth{})
			s := New(cfg, store, fakeOAuth{}, WithNow(fixedNow), WithHTTPClient(client))
			paid, err := s.accountHasPaidFunding(context.Background(), "acct_free")
			if paid != tc.want || (err != nil) != tc.wantErr {
				t.Fatalf("paid=%v err=%v", paid, err)
			}
		})
	}
	_, store, _, cfg := newTestHarness(t, fakeOAuth{})
	s := New(cfg, store, fakeOAuth{}, WithNow(fixedNow))
	for _, id := range []string{"acct_inst_x", "prepaid_x"} {
		if paid, err := s.accountHasPaidFunding(context.Background(), id); !paid || err != nil {
			t.Fatalf("%s paid=%v err=%v", id, paid, err)
		}
	}
}

func TestNotificationsUnsubscribeWorksDuringPause(t *testing.T) {
	ctx := context.Background()
	cases := map[string]struct {
		mutate func(*config.Config)
		opts   []Option
	}{
		"kill switch": {mutate: func(c *config.Config) { withUnsubscribeSecret(c); c.KillSwitch.AllPublicAPI = true }},
		"buyer hold":  {mutate: withUnsubscribeSecret, opts: []Option{WithBuyerHoldAtStart(true)}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			h, store, _, _ := newTestHarnessConfig(t, fakeOAuth{}, tc.mutate, tc.opts...)
			token := unsubscribeToken(t, "acct_paused", fixedNow())
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/notifications/unsubscribe?token="+token, strings.NewReader("List-Unsubscribe=One-Click")))
			if rec.Code != http.StatusOK {
				t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
			}
			if prefs, _ := store.GetEmailNotificationPrefs(ctx, "acct_paused"); prefs.QuotaRefillEnabled {
				t.Fatal("not unsubscribed")
			}
			// Other buyer routes stay paused.
			other := httptest.NewRecorder()
			h.ServeHTTP(other, httptest.NewRequest(http.MethodGet, "/v1/account/notifications", nil))
			if other.Code != http.StatusServiceUnavailable {
				t.Fatalf("settings route during pause status=%d", other.Code)
			}
		})
	}
}

func TestFetchZeroUsageUnlimitedTrialsAndRecipientLookup(t *testing.T) {
	var gotPath, gotQuery, gotAuth string
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		gotPath = r.URL.Path
		gotQuery = r.URL.RawQuery
		gotAuth = r.Header.Get("Authorization")
		return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, `{"object":"list","trials":[{"id":42,"account_id":"acct_1","stripe_subscription_id":"sub_1","created_at_utc":"2026-12-21T10:00:00Z","trial_end_ms":1799000000000}]}`), nil
	})}
	_, store, _, cfg := newTestHarness(t, fakeOAuth{})
	s := New(cfg, store, fakeOAuth{}, WithNow(fixedNow), WithHTTPClient(client))

	trials, err := s.fetchZeroUsageUnlimitedTrials(context.Background(), 120, 1080, 10, 100)
	if err != nil {
		t.Fatalf("fetch err=%v", err)
	}
	if gotPath != "/internal/plans/unlimited/zero-usage-trials" || !strings.Contains(gotQuery, "after_id=10") || gotAuth != "Bearer "+cfg.Coordinator.UpstreamCoordinatorBearer() {
		t.Fatalf("unexpected request: path=%q query=%q auth=%q", gotPath, gotQuery, gotAuth)
	}
	if len(trials) != 1 || trials[0].ID != 42 || trials[0].AccountID != "acct_1" {
		t.Fatalf("trials = %+v", trials)
	}

	// Non-200 status returns error cleanly.
	errClient := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return responseWithBody(http.StatusBadGateway, http.Header{}, `boom`), nil
	})}
	sErr := New(cfg, store, fakeOAuth{}, WithNow(fixedNow), WithHTTPClient(errClient))
	if _, err := sErr.fetchZeroUsageUnlimitedTrials(context.Background(), 120, 1080, 0, 100); err == nil {
		t.Fatal("expected error on 502")
	}

	// Missing account -> ineligible, no error.
	ctx := context.Background()
	if rec, err := s.lookupUnlimitedTrialRecipient(ctx, "acct_missing", true); err != nil || rec.Eligible {
		t.Fatalf("missing=%+v err=%v", rec, err)
	}

	// Active account with GitHub deliverable email -> default prefs enabled and eligible.
	if err := store.CreateAccount(ctx, storage.Account{AccountID: "acct_nudge_ok", Status: "active", QuotaClass: "default", ConcurrencyClass: "default", CreatedAt: fixedNow()}); err != nil {
		t.Fatal(err)
	}
	if defPrefs, err := store.GetEmailNotificationPrefs(ctx, "acct_nudge_ok"); err != nil || !defPrefs.QuotaRefillEnabled {
		t.Fatalf("new account default prefs = %+v err=%v, want QuotaRefillEnabled=true", defPrefs, err)
	}
	if err := store.AddAccountIdentity(ctx, storage.AccountIdentity{AccountID: "acct_nudge_ok", Provider: "github", ProviderUserID: "u1", Email: "dev@example.com", CreatedAt: fixedNow()}); err != nil {
		t.Fatal(err)
	}
	rec, err := s.lookupUnlimitedTrialRecipient(ctx, "acct_nudge_ok", true)
	if err != nil || !rec.Eligible || rec.Email != "dev@example.com" {
		t.Fatalf("eligible=%+v err=%v", rec, err)
	}

	// Unsubscribed -> ineligible.
	if err := store.SetQuotaRefillEnabled(ctx, "acct_nudge_ok", false, fixedNow()); err != nil {
		t.Fatal(err)
	}
	if rec, err := s.lookupUnlimitedTrialRecipient(ctx, "acct_nudge_ok", true); err != nil || rec.Eligible {
		t.Fatalf("unsubscribed=%+v err=%v", rec, err)
	}
}

func TestFetchUnlimitedLongWaits(t *testing.T) {
	var gotPath, gotQuery, gotAuth string
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		gotPath, gotQuery, gotAuth = r.URL.Path, r.URL.RawQuery, r.Header.Get("Authorization")
		return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, `{"object":"list","waits":[{"id":42,"account_id":"acct_1","last_wait_utc":"2026-12-29T03:33:10Z"}]}`), nil
	})}
	_, store, _, cfg := newTestHarness(t, fakeOAuth{})
	s := New(cfg, store, fakeOAuth{}, WithNow(fixedNow), WithHTTPClient(client))
	waits, err := s.fetchUnlimitedLongWaits(context.Background(), 10, 100)
	if err != nil || len(waits) != 1 || waits[0].ID != 42 || waits[0].AccountID != "acct_1" || waits[0].LastWaitUTC != "2026-12-29T03:33:10Z" {
		t.Fatalf("waits=%+v err=%v", waits, err)
	}
	if gotPath != "/internal/plans/unlimited/long-waits" || gotQuery != "after_id=10&limit=100&within_minutes=1440" || gotAuth != "Bearer "+cfg.Coordinator.UpstreamCoordinatorBearer() {
		t.Fatalf("request path=%q query=%q", gotPath, gotQuery)
	}
}

func TestFetchPlanNonRenewalNotices(t *testing.T) {
	var gotURL, gotAuth string
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		gotURL, gotAuth = r.URL.RequestURI(), r.Header.Get("Authorization")
		return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, `{"object":"list","notices":[{"id":7,"account_id":"acct_1","tier":"unlimited","period_end_utc":"2027-01-28T15:04:00Z","locked_at_utc":"2026-12-30T11:00:00Z","subscriptions_banned":true,"source":"operator"}]}`), nil
	})}
	_, store, _, cfg := newTestHarness(t, fakeOAuth{})
	s := New(cfg, store, fakeOAuth{}, WithNow(fixedNow), WithHTTPClient(client))
	got, err := s.fetchPlanNonRenewalNotices(context.Background(), 3, 100)
	if err != nil || len(got) != 1 || got[0].ID != 7 || !got[0].Banned || got[0].Tier != "unlimited" || got[0].PeriodEndUTC != "2027-01-28T15:04:00Z" {
		t.Fatalf("notices=%+v err=%v", got, err)
	}
	if gotURL != "/internal/plans/non-renewal-notices?after_id=3&limit=100" || gotAuth != "Bearer "+cfg.Coordinator.UpstreamCoordinatorBearer() {
		t.Fatalf("request %q", gotURL)
	}
}

// Without the switch the poller runs until its context ends.
func TestPlanNonRenewalNotifierSwitch(t *testing.T) {
	_, store, _, cfg := newTestHarness(t, fakeOAuth{})
	cfg.Notifications.Enabled, cfg.Notifications.DryRun = true, true
	for _, off := range []bool{false, true} {
		cfg.Notifications.PlanNonRenewalDisabled = off
		s := New(cfg, store, fakeOAuth{}, WithNow(fixedNow))
		ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
		s.RunPlanNonRenewalNotifier(ctx)
		if ran := ctx.Err() != nil; ran == off {
			t.Fatalf("plan_non_renewal_disabled %v: ran %v", off, ran)
		}
		cancel()
	}
}

func TestFetchPassNonstopNotices(t *testing.T) {
	var gotURL string
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		gotURL = r.URL.RequestURI()
		return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, `{"object":"list","notices":[{"id":7,"account_id":"acct_1","tier":"pass_plus","slowed_at_utc":"2026-11-03T01:00:00Z","payg_fallback":true}]}`), nil
	})}
	_, store, _, cfg := newTestHarness(t, fakeOAuth{})
	s := New(cfg, store, fakeOAuth{}, WithNow(fixedNow), WithHTTPClient(client))
	got, err := s.fetchPassNonstopNotices(context.Background(), 3, 100)
	want := notifications.PassNonstopNotice{ID: 7, AccountID: "acct_1", Tier: "pass_plus", SlowedAtUTC: "2026-11-03T01:00:00Z", PaygFallback: true}
	if err != nil || len(got) != 1 || got[0] != want || gotURL != "/internal/plans/pass-nonstop-notices?after_id=3&limit=100" {
		t.Fatalf("notices=%+v url=%q err=%v", got, gotURL, err)
	}
}

func TestReportPassNonstopWarning(t *testing.T) {
	var got string
	status := http.StatusOK
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		body, _ := io.ReadAll(r.Body)
		got = r.Method + " " + r.URL.RequestURI() + " " + string(body)
		return responseWithBody(status, http.Header{}, `{}`), nil
	})}
	_, store, _, cfg := newTestHarness(t, fakeOAuth{})
	s := New(cfg, store, fakeOAuth{}, WithNow(fixedNow), WithHTTPClient(client))
	if err := s.reportPassNonstopWarning(context.Background(), 7); err != nil || got != `POST /internal/plans/pass-nonstop-notices {"id":7}` {
		t.Fatalf("%q %v", got, err)
	}
	status = http.StatusServiceUnavailable
	if err := s.reportPassNonstopWarning(context.Background(), 7); err == nil {
		t.Fatal("a failed report must be repeated")
	}
}

func TestFetchPassWaitlistNotices(t *testing.T) {
	var gotURL string
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		gotURL = r.URL.RequestURI()
		return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, `{"object":"list","notices":[{"id":7,"account_id":"acct_1","kind":"friend","tier":"pass","position":54,"friends":1,"places_per_friend":10,"max_friends":5,"buy_until_utc":"2027-01-03T09:00:00Z","price_cents":499,"keeps_place":true,"email":"a@example.com","reminder":true,"referral_code":"abc","created_at_utc":"2027-01-02T09:00:00Z"}]}`), nil
	})}
	_, store, _, cfg := newTestHarness(t, fakeOAuth{})
	s := New(cfg, store, fakeOAuth{}, WithNow(fixedNow), WithHTTPClient(client))
	got, err := s.passWaitlistNoticesFetcher("sale")(context.Background(), 3, 100)
	want := notifications.PassWaitlistNotice{ID: 7, AccountID: "acct_1", Kind: "friend", Tier: "pass", Position: 54, Friends: 1, PlacesPerFriend: 10, MaxFriends: 5, BuyUntilUTC: "2027-01-03T09:00:00Z", PriceCents: 499, KeepsPlace: true, Email: "a@example.com", Reminder: true, ReferralCode: "abc", CreatedAtUTC: "2027-01-02T09:00:00Z"}
	if err != nil || len(got) != 1 || got[0] != want || gotURL != "/internal/plans/pass-waitlist-notices?after_id=3&kind=sale&limit=100" {
		t.Fatalf("notices=%+v url=%q err=%v", got, gotURL, err)
	}
}

func TestCheckPassWaitlistAllReadsEveryPage(t *testing.T) {
	var asked []string
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		body := `{}`
		if r.URL.Path == passWaitlistNoticesPath {
			asked = append(asked, r.URL.Query().Get("kind")+":"+r.URL.Query().Get("after_id"))
			var list []string
			if r.URL.Query().Get("after_id") != "100" {
				for i := 1; i <= 100; i++ {
					list = append(list, fmt.Sprintf(`{"id":%d,"account_id":"acct_%d","kind":"check"}`, i, i))
				}
			}
			body = `{"notices":[` + strings.Join(list, ",") + `]}`
		}
		return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, body), nil
	})}
	_, store, _, cfg := newTestHarness(t, fakeOAuth{})
	s := New(cfg, store, fakeOAuth{}, WithNow(fixedNow), WithHTTPClient(client))
	if n, err := s.checkPassWaitlistAll(context.Background(), 0); err != nil || n != 100 || strings.Join(asked, " ") != "check:0 check:100" && strings.Join(asked, " ") != "check: check:100" {
		t.Fatalf("%d %v %v", n, asked, err)
	}
}

func TestPassWaitlistCheckWait(t *testing.T) {
	if passWaitlistCheckWait(5, nil) != passWaitlistCheckEvery || passWaitlistCheckWait(0, nil) != passWaitlistCheckRetry || passWaitlistCheckWait(5, context.Canceled) != passWaitlistCheckRetry {
		t.Fatal("wrong wait between two rounds")
	}
}
