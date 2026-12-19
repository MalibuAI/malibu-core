package router

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/auth"
	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/storage"
)

func postInstantSignup(t *testing.T, h http.Handler, remoteIP, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/v1/signup/instant", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.RemoteAddr = remoteIP + ":5555"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func instantSignupErrCode(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var env struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("decode error envelope: %v body=%s", err, rec.Body.String())
	}
	return env.Error.Code
}

func TestInstantSignupMintsWorkingFreeTierKey(t *testing.T) {
	h, store, dbPath, _ := newTestHarnessConfig(t, nil, func(c *config.Config) {
		c.Public.BaseURL = "https://api.malibu.tech"
		c.Features.InstantSignup.DefaultModel = "qwen/qwen3.6-27b"
	})
	rec := postInstantSignup(t, h, "203.0.113.7", `{"email":"Dev.Person+agent@Example-Mail.io","agent":"claude-code"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if cc := rec.Header().Get("Cache-Control"); !strings.Contains(cc, "no-store") {
		t.Fatalf("Cache-Control=%q want no-store", cc)
	}
	var resp struct {
		APIKey          string   `json:"api_key"`
		KeyID           string   `json:"key_id"`
		BaseURL         string   `json:"base_url"`
		FreeDailyTokens int64    `json:"free_daily_tokens"`
		DefaultModel    string   `json:"default_model"`
		ConsoleURL      string   `json:"console_url"`
		NextSteps       []string `json:"next_steps"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(resp.APIKey, "mp_") || resp.KeyID == "" {
		t.Fatalf("api_key=%q key_id=%q", resp.APIKey, resp.KeyID)
	}
	if resp.BaseURL != "https://api.malibu.tech/v1" || resp.FreeDailyTokens != 0 ||
		resp.DefaultModel != "qwen/qwen3.6-27b" || resp.ConsoleURL != "https://malibu.tech/console" || len(resp.NextSteps) == 0 {
		t.Fatalf("unexpected response %+v", resp)
	}
	if !strings.Contains(strings.Join(resp.NextSteps, " "), "0 free daily tokens") {
		t.Fatalf("next_steps missing zero free daily tokens note: %+v", resp.NextSteps)
	}
	if strings.Contains(strings.Join(resp.NextSteps, " "), "Google") {
		t.Fatalf("next_steps should omit Google when GoogleOAuthEnabled is false: %+v", resp.NextSteps)
	}

	// The key authenticates, and its account is prepaid, instant-signup bounded.
	validation := validateKeyForTest(t, store, resp.APIKey)
	if validation.QuotaClass != "prepaid" || validation.ConcurrencyClass != instantSignupConcurrency || validation.KeyStatus != "active" {
		t.Fatalf("validation=%+v", validation)
	}
	if !isInstantSignupAccount(validation.AccountID) {
		t.Fatalf("account id %q lacks the instant-signup prefix", validation.AccountID)
	}
	// A fresh server (a restart, another replica, or a wallet-session path
	// that never validated the key) bounds the account from its id alone.
	srv := New(config.Default(), store, nil)
	q := srv.cfg.Quotas
	if got := srv.concurrencyLimitForAccount(validation.AccountID); got != q.InstantSignupConcurrency {
		t.Fatalf("bounded concurrency=%d want %d", got, q.InstantSignupConcurrency)
	}
	if got := srv.chatStartRateForAccount(validation.AccountID); got != q.InstantSignupRequestRatePerSecond {
		t.Fatalf("bounded request rate=%d want %d", got, q.InstantSignupRequestRatePerSecond)
	}
	if got := srv.concurrencyLimitForAccount("acct_regular"); got != q.FreeAccountConcurrency {
		t.Fatalf("unfunded regular account concurrency=%d want %d", got, q.FreeAccountConcurrency)
	}
	if got := srv.chatStartRateForAccount("acct_regular"); got != q.AccountRequestRatePerSecond {
		t.Fatalf("regular account request rate=%d want %d", got, q.AccountRequestRatePerSecond)
	}
	// The optimistic prepaid marker (deposit intent, unverified payment header)
	// is not funding.
	srv.notePrepaid(context.Background(), validation.AccountID)
	if srv.concurrencyLimitForAccount(validation.AccountID) != q.InstantSignupConcurrency {
		t.Fatal("the optimistic prepaid marker must not lift the bounds")
	}
	// A coordinator-confirmed positive balance is funding, and another
	// server instance reads it from the shared table.
	srv.noteInstantFunding(validation.AccountID, true)
	other := New(config.Default(), store, nil)
	if other.concurrencyLimitForAccount(validation.AccountID) != q.AccountConcurrency || other.chatStartRateForAccount(validation.AccountID) != q.AccountRequestRatePerSecond {
		t.Fatal("a funded instant-signup account must run under the account defaults")
	}
	// A balance read that reports none restores the bounds.
	other.noteInstantFunding(validation.AccountID, false)
	if other.concurrencyLimitForAccount(validation.AccountID) != q.InstantSignupConcurrency {
		t.Fatal("an emptied balance must restore the bounds")
	}

	// /v1/usage reports prepaid billing class, zero daily quota, and the bound in force.
	usageReq := httptest.NewRequest(http.MethodGet, "/v1/usage", nil)
	usageReq.Header.Set("Authorization", "Bearer "+resp.APIKey)
	usageRec := httptest.NewRecorder()
	h.ServeHTTP(usageRec, usageReq)
	var usage struct {
		BillingClass string `json:"billing_class"`
		Quota        struct {
			DailyTokensLimit     int64 `json:"daily_tokens_limit"`
			DailyTokensRemaining int64 `json:"daily_tokens_remaining"`
			ConcurrencyLimit     int   `json:"concurrency_limit"`
			RequestRatePerSecond int   `json:"request_rate_per_second"`
		} `json:"quota"`
	}
	if err := json.Unmarshal(usageRec.Body.Bytes(), &usage); err != nil || usageRec.Code != http.StatusOK {
		t.Fatalf("usage status=%d err=%v body=%s", usageRec.Code, err, usageRec.Body.String())
	}
	if usage.BillingClass != "prepaid" || usage.Quota.DailyTokensLimit != 0 || usage.Quota.DailyTokensRemaining != 0 {
		t.Fatalf("usage billing/quota=%s %+v", usage.BillingClass, usage.Quota)
	}
	if usage.Quota.ConcurrencyLimit != q.InstantSignupConcurrency || usage.Quota.RequestRatePerSecond != q.InstantSignupRequestRatePerSecond {
		t.Fatalf("usage reports %+v", usage.Quota)
	}

	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var provider, providerUserID, email string
	if err := db.QueryRow(`SELECT provider, provider_user_id, email FROM account_identities WHERE account_id = ?`, validation.AccountID).
		Scan(&provider, &providerUserID, &email); err != nil {
		t.Fatal(err)
	}
	if provider != instantSignupProvider || providerUserID != "dev.person@example-mail.io" || email != "dev.person+agent@example-mail.io" {
		t.Fatalf("identity=(%q,%q,%q)", provider, providerUserID, email)
	}
	var payload string
	if err := db.QueryRow(`SELECT payload_json FROM audit_events WHERE event_type = 'api_key_minted_via_instant_signup'`).Scan(&payload); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(payload, "@") || !strings.Contains(payload, `"agent":"claude-code"`) {
		t.Fatalf("audit payload must name the agent and never the email: %s", payload)
	}
	var stored int
	if err := db.QueryRow(`SELECT COUNT(*) FROM public_issuance_events WHERE client_ip LIKE '%@%'`).Scan(&stored); err != nil || stored != 0 {
		t.Fatalf("issuance table must not hold raw emails: count=%d err=%v", stored, err)
	}
}

func TestInstantSignupNeverMintsForExistingEmail(t *testing.T) {
	h, store, _, _ := newTestHarness(t, nil)
	ctx := context.Background()
	if err := store.CreateAccount(ctx, storage.Account{AccountID: "acct_owner", Status: "active", QuotaClass: "default", ConcurrencyClass: "default", CreatedAt: fixedNow()}); err != nil {
		t.Fatal(err)
	}
	if err := store.AddAccountIdentity(ctx, storage.AccountIdentity{AccountID: "acct_owner", Provider: "github", ProviderUserID: "42", Email: "Owner@Corp-Mail.io", CreatedAt: fixedNow()}); err != nil {
		t.Fatal(err)
	}
	for _, body := range []string{
		`{"email":"owner@corp-mail.io","agent":"cursor"}`,
		`{"email":"OWNER@CORP-MAIL.IO","agent":"codex"}`,
	} {
		rec := postInstantSignup(t, h, "198.51.100.9", body)
		if rec.Code != http.StatusConflict || instantSignupErrCode(t, rec) != "email_sign_in_required" {
			t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), "mp_") || strings.Contains(rec.Body.String(), "acct_owner") || strings.Contains(rec.Body.String(), "github") {
			t.Fatalf("refusal leaks account material: %s", rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), "https://malibu.tech/console/keys") {
			t.Fatalf("refusal must point at the console: %s", rec.Body.String())
		}
	}
	keys, err := store.ListAPIKeys(ctx, "acct_owner")
	if err != nil || len(keys) != 0 {
		t.Fatalf("existing account gained keys: %v %v", keys, err)
	}

	// Canonical variants of addresses other sign-in methods carry are refused too.
	if err := store.CreateAccount(ctx, storage.Account{AccountID: "acct_gh2", Status: "active", QuotaClass: "default", ConcurrencyClass: "default", CreatedAt: fixedNow()}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []storage.AccountIdentity{
		{AccountID: "acct_gh2", Provider: "github", ProviderUserID: "43", Email: "JohnDoe@gmail.com", CreatedAt: fixedNow()},
		{AccountID: "acct_gh2", Provider: "github", ProviderUserID: "44", Email: "alice+gh@corp-mail.io", CreatedAt: fixedNow()},
	} {
		if err := store.AddAccountIdentity(ctx, id); err != nil {
			t.Fatal(err)
		}
	}
	for i, email := range []string{"john.doe@gmail.com", "johndoe+x@googlemail.com", "J.O.H.N.D.O.E@GMAIL.COM", "alice@corp-mail.io", "alice+other@corp-mail.io"} {
		rec := postInstantSignup(t, h, "198.51.100."+[]string{"20", "21", "22", "23", "24"}[i], `{"email":"`+email+`","agent":"cursor"}`)
		if rec.Code != http.StatusConflict {
			t.Fatalf("%s: status=%d body=%s", email, rec.Code, rec.Body.String())
		}
	}

	// Gmail dot and +tag variants of an instant-signup email hit the same identity.
	if rec := postInstantSignup(t, h, "198.51.100.10", `{"email":"first.last@gmail.com","agent":"pi"}`); rec.Code != http.StatusCreated {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec := postInstantSignup(t, h, "198.51.100.11", `{"email":"FirstLast+x@googlemail.com","agent":"pi"}`)
	if rec.Code != http.StatusConflict || instantSignupErrCode(t, rec) != "email_sign_in_required" {
		t.Fatalf("variant status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestInstantSignupCaps(t *testing.T) {
	t.Run("per IP", func(t *testing.T) {
		h, _, _, _ := newTestHarness(t, nil)
		for i := 0; i < 3; i++ {
			rec := postInstantSignup(t, h, "203.0.113.20", `{"email":"ip`+string(rune('a'+i))+`@mail-box.io","agent":"other"}`)
			if rec.Code != http.StatusCreated {
				t.Fatalf("signup %d status=%d body=%s", i, rec.Code, rec.Body.String())
			}
		}
		rec := postInstantSignup(t, h, "203.0.113.20", `{"email":"ipz@mail-box.io","agent":"other"}`)
		if rec.Code != http.StatusTooManyRequests || instantSignupErrCode(t, rec) != "signup_rate_limited" {
			t.Fatalf("4th from one IP status=%d body=%s", rec.Code, rec.Body.String())
		}
	})
	t.Run("per subnet", func(t *testing.T) {
		h, _, _, _ := newTestHarnessConfig(t, nil, func(c *config.Config) { c.Quotas.InstantSignupPerSubnetPerDay = 2 })
		for i, ip := range []string{"203.0.113.30", "203.0.113.31"} {
			if rec := postInstantSignup(t, h, ip, `{"email":"sn`+string(rune('a'+i))+`@mail-box.io","agent":"hermes"}`); rec.Code != http.StatusCreated {
				t.Fatalf("signup %d status=%d body=%s", i, rec.Code, rec.Body.String())
			}
		}
		rec := postInstantSignup(t, h, "203.0.113.99", `{"email":"snz@mail-box.io","agent":"hermes"}`)
		if rec.Code != http.StatusTooManyRequests {
			t.Fatalf("3rd from one /24 status=%d body=%s", rec.Code, rec.Body.String())
		}
		if rec := postInstantSignup(t, h, "192.0.2.1", `{"email":"other-subnet@mail-box.io","agent":"hermes"}`); rec.Code != http.StatusCreated {
			t.Fatalf("other /24 status=%d body=%s", rec.Code, rec.Body.String())
		}
	})
	t.Run("per email, counted before the existence check", func(t *testing.T) {
		h, _, _, _ := newTestHarnessConfig(t, nil, func(c *config.Config) { c.Quotas.InstantSignupPerEmailPerDay = 2 })
		if rec := postInstantSignup(t, h, "192.0.2.10", `{"email":"probe@mail-box.io","agent":"codex"}`); rec.Code != http.StatusCreated {
			t.Fatalf("status=%d", rec.Code)
		}
		if rec := postInstantSignup(t, h, "192.0.2.80", `{"email":"probe+1@mail-box.io","agent":"codex"}`); rec.Code != http.StatusConflict {
			t.Fatalf("status=%d", rec.Code)
		}
		rec := postInstantSignup(t, h, "198.18.0.1", `{"email":"Probe+2@Mail-Box.io","agent":"codex"}`)
		if rec.Code != http.StatusTooManyRequests {
			t.Fatalf("3rd attempt for one email from fresh IPs status=%d body=%s", rec.Code, rec.Body.String())
		}
	})
	t.Run("capacity tier closes signup", func(t *testing.T) {
		h, store, _, _ := newTestHarness(t, nil)
		if err := store.SetCapacityTier(context.Background(), storage.CapacityTier{Tier: 1, UpdatedAt: fixedNow()}); err != nil {
			t.Fatal(err)
		}
		rec := postInstantSignup(t, h, "203.0.113.40", `{"email":"closed@mail-box.io","agent":"codex"}`)
		if rec.Code != http.StatusServiceUnavailable || instantSignupErrCode(t, rec) != "capacity_signup_closed" {
			t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
		}
	})
}

func TestInstantSignupConcurrentSameEmailMintsOnce(t *testing.T) {
	h, _, _, _ := newTestHarnessConfig(t, nil, func(c *config.Config) {
		c.Quotas.SignupAccountsPerIPPerDay = 50
		c.Quotas.InstantSignupPerSubnetPerDay = 50
		c.Quotas.InstantSignupPerEmailPerDay = 50
	})
	const n = 8
	var wg sync.WaitGroup
	codes := make([]int, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			codes[i] = postInstantSignup(t, h, "203.0.113.50", `{"email":"race@mail-box.io","agent":"opencode"}`).Code
		}(i)
	}
	wg.Wait()
	created := 0
	for _, code := range codes {
		switch code {
		case http.StatusCreated:
			created++
		case http.StatusConflict:
		default:
			t.Fatalf("unexpected status %d in %v", code, codes)
		}
	}
	if created != 1 {
		t.Fatalf("created=%d want exactly 1 (codes=%v)", created, codes)
	}
}

func TestInstantSignupRejectsBadInput(t *testing.T) {
	h, _, _, _ := newTestHarness(t, nil)
	cases := []struct {
		name, body, contentType string
		status                  int
		code                    string
	}{
		{"form content type", `{"email":"a@mail-box.io","agent":"codex"}`, "text/plain", http.StatusUnsupportedMediaType, "invalid_request_body"},
		{"unknown field", `{"email":"a@mail-box.io","agent":"codex","plan":"max"}`, "application/json", http.StatusBadRequest, "invalid_request_body"},
		{"trailing object", `{"email":"a@mail-box.io","agent":"codex"}{}`, "application/json", http.StatusBadRequest, "invalid_request_body"},
		{"unknown agent", `{"email":"a@mail-box.io","agent":"bot"}`, "application/json", http.StatusBadRequest, "invalid_agent"},
		{"display name", `{"email":"Eve <a@mail-box.io>","agent":"codex"}`, "application/json", http.StatusBadRequest, "invalid_email"},
		{"ip literal", `{"email":"a@[127.0.0.1]","agent":"codex"}`, "application/json", http.StatusBadRequest, "invalid_email"},
		{"no tld", `{"email":"a@localhost","agent":"codex"}`, "application/json", http.StatusBadRequest, "invalid_email"},
		{"non-ascii", `{"email":"ä@mail-box.io","agent":"codex"}`, "application/json", http.StatusBadRequest, "invalid_email"},
		{"only a tag", `{"email":"+x@mail-box.io","agent":"codex"}`, "application/json", http.StatusBadRequest, "invalid_email"},
		{"disposable", `{"email":"a@mailinator.com","agent":"codex"}`, "application/json", http.StatusBadRequest, "email_not_accepted"},
		{"disposable subdomain", `{"email":"a@x.yopmail.com","agent":"codex"}`, "application/json", http.StatusBadRequest, "email_not_accepted"},
		{"reserved", `{"email":"a@example.com","agent":"codex"}`, "application/json", http.StatusBadRequest, "email_not_accepted"},
		{"reserved tld", `{"email":"a@corp.internal","agent":"codex"}`, "application/json", http.StatusBadRequest, "email_not_accepted"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/v1/signup/instant", bytes.NewBufferString(tc.body))
			req.Header.Set("Content-Type", tc.contentType)
			req.RemoteAddr = "203.0.113.60:5555"
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != tc.status || instantSignupErrCode(t, rec) != tc.code {
				t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
			}
		})
	}
	// Refused input spends no signup slot.
	for i := 0; i < 3; i++ {
		if rec := postInstantSignup(t, h, "203.0.113.60", `{"email":"ok`+string(rune('a'+i))+`@mail-box.io","agent":"codex"}`); rec.Code != http.StatusCreated {
			t.Fatalf("signup %d after refusals status=%d body=%s", i, rec.Code, rec.Body.String())
		}
	}
	get := httptest.NewRequest(http.MethodGet, "/v1/signup/instant", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, get)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET status=%d", rec.Code)
	}
}

func TestInstantSignupDisabled(t *testing.T) {
	h, _, _, _ := newTestHarnessConfig(t, nil, func(c *config.Config) { c.Features.InstantSignup.Enabled = false })
	rec := postInstantSignup(t, h, "203.0.113.70", `{"email":"a@mail-box.io","agent":"codex"}`)
	if rec.Code != http.StatusServiceUnavailable || instantSignupErrCode(t, rec) != "instant_signup_disabled" {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestInstantSignupOffWithoutKeyHashSecret(t *testing.T) {
	h, _, _, _ := newTestHarnessConfig(t, nil, func(c *config.Config) { c.Auth.KeyHashSecret = "" })
	rec := postInstantSignup(t, h, "203.0.113.71", `{"email":"a@mail-box.io","agent":"codex"}`)
	if rec.Code != http.StatusServiceUnavailable || instantSignupErrCode(t, rec) != "instant_signup_disabled" {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestSignupSubnetKey(t *testing.T) {
	for ip, want := range map[string]string{
		"203.0.113.7":          "v4:203.0.113.0/24",
		"::ffff:203.0.113.200": "v4:203.0.113.0/24",
		"2001:db8:abcd:12::1":  "v6:2001:db8:abcd::/48",
		"not-an-ip":            "raw:not-an-ip",
	} {
		if got := signupSubnetKey(ip); got != want {
			t.Errorf("signupSubnetKey(%q)=%q want %q", ip, got, want)
		}
	}
}

func validateKeyForTest(t *testing.T, store interface {
	ValidateAPIKeyHash(context.Context, []byte) (storage.KeyValidation, error)
}, fullKey string) storage.KeyValidation {
	t.Helper()
	cfg := config.Default()
	hash := auth.NewKeyManager(cfg.Auth.KeyPrefix, cfg.Auth.KeyHash, "test-key-hash-secret").Hash(fullKey)
	v, err := store.ValidateAPIKeyHash(context.Background(), hash)
	if err != nil {
		t.Fatalf("ValidateAPIKeyHash: %v", err)
	}
	return v
}

func TestInstantSignupRuntimeKillSwitch(t *testing.T) {
	h, _, _, _ := newTestHarness(t, nil)
	req := httptest.NewRequest(http.MethodPost, "/admin/kill-switch", strings.NewReader(`{"instant_signup_off":true,"version":0}`))
	req.Header.Set("Authorization", "Bearer operator-key")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("kill switch status=%d body=%s", rec.Code, rec.Body.String())
	}
	out := postInstantSignup(t, h, "203.0.113.81", `{"email":"off@mail-box.io","agent":"codex"}`)
	if out.Code != http.StatusServiceUnavailable || instantSignupErrCode(t, out) != "instant_signup_disabled" {
		t.Fatalf("status=%d body=%s", out.Code, out.Body.String())
	}
}

func TestInstantSignupZeroFreeQuotaAndPrepaidFunding(t *testing.T) {
	var balanceBody atomic.Value
	balanceBody.Store(`{"paid":"0.000000","available":"0.000000"}`)
	var chatCalls atomic.Int32
	var sawAllowanceRequired atomic.Bool

	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		jsonHeader := http.Header{"Content-Type": []string{"application/json"}}
		switch r.URL.Path {
		case prepaidUpstreamPrefix + "balance":
			return responseWithBody(http.StatusOK, jsonHeader, balanceBody.Load().(string)), nil
		case "/v1/chat/completions":
			chatCalls.Add(1)
			if r.Header.Get(allowanceRequiredHeader) == "1" {
				sawAllowanceRequired.Store(true)
			}
			hdr := http.Header{}
			hdr.Set("Content-Type", "application/json")
			hdr.Set(allowanceFundingHeader, allowanceFundingAllowance)
			hdr.Set(allowanceActiveHeader, "0")
			return responseWithBody(http.StatusOK, hdr, retryChatSuccessBody), nil
		default:
			return responseWithBody(http.StatusNotFound, jsonHeader, `{}`), nil
		}
	})}
	h, store, dbPath, cfg := newRetryHarness(t, client, func(c *config.Config) {
		c.Public.BaseURL = "https://api.malibu.tech"
		c.Quotas.InstantSignupConcurrency = 2
		c.Quotas.InstantSignupRequestRatePerSecond = 20
		c.Quotas.AccountConcurrency = 10
		c.Quotas.AccountRequestRatePerSecond = 50
	})

	// 1. Mint a new instant-signup account.
	rec := postInstantSignup(t, h, "203.0.113.91", `{"email":"prepaid@example-mail.io","agent":"claude-code"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("signup status=%d body=%s", rec.Code, rec.Body.String())
	}
	var signup struct {
		APIKey          string `json:"api_key"`
		FreeDailyTokens int64  `json:"free_daily_tokens"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &signup); err != nil {
		t.Fatal(err)
	}
	if signup.FreeDailyTokens != 0 {
		t.Fatalf("free_daily_tokens=%d want 0", signup.FreeDailyTokens)
	}

	// 2. Unfunded instant-signup call is refused with 429 quota_exhausted and never reaches chat upstream.
	out := postChat(t, h, signup.APIKey, chatBody(false), map[string]string{"X-Request-ID": "00000000-0000-4000-8000-00000000b101"})
	if out.Code != http.StatusTooManyRequests || !strings.Contains(out.Body.String(), "quota_exhausted") {
		t.Fatalf("unfunded chat status=%d body=%s", out.Code, out.Body.String())
	}
	if got := out.Header().Get("X-RateLimit-Limit"); got != "0" {
		t.Fatalf("X-RateLimit-Limit=%q want 0", got)
	}
	if chatCalls.Load() != 0 {
		t.Fatalf("unfunded chat reached upstream %d times", chatCalls.Load())
	}

	// 3. Once coordinator confirms spendable balance, chat succeeds via allowance-required and bounds lift.
	balanceBody.Store(`{"paid":"5.000000","available":"5.000000"}`)
	balReq := httptest.NewRequest(http.MethodGet, "/v1/balance", nil)
	balReq.Header.Set("Authorization", "Bearer "+signup.APIKey)
	balRec := httptest.NewRecorder()
	h.ServeHTTP(balRec, balReq)
	if balRec.Code != http.StatusOK {
		t.Fatalf("balance status=%d body=%s", balRec.Code, balRec.Body.String())
	}
	v := validateKeyForTest(t, store, signup.APIKey)
	if active, err := store.AllowanceDayActive(context.Background(), v.AccountID, instantFundedMarker); err != nil || !active {
		t.Fatalf("after /v1/balance: instant_funded=(%v, %v) balBody=%s", active, err, balRec.Body.String())
	}
	out = postChat(t, h, signup.APIKey, chatBody(false), map[string]string{"X-Request-ID": "00000000-0000-4000-8000-00000000b102"})
	if out.Code != http.StatusOK {
		t.Fatalf("funded chat status=%d body=%s", out.Code, out.Body.String())
	}
	if active, err := store.AllowanceDayActive(context.Background(), v.AccountID, instantFundedMarker); err != nil || !active {
		t.Fatalf("after funded chat: instant_funded=(%v, %v)", active, err)
	}
	if chatCalls.Load() != 1 || !sawAllowanceRequired.Load() {
		t.Fatalf("chatCalls=%d sawAllowanceRequired=%v", chatCalls.Load(), sawAllowanceRequired.Load())
	}
	usageReq := httptest.NewRequest(http.MethodGet, "/v1/usage", nil)
	usageReq.Header.Set("Authorization", "Bearer "+signup.APIKey)
	usageRec := httptest.NewRecorder()
	h.ServeHTTP(usageRec, usageReq)
	var usage struct {
		BillingClass string `json:"billing_class"`
		Quota        struct {
			DailyTokensLimit     int64 `json:"daily_tokens_limit"`
			ConcurrencyLimit     int   `json:"concurrency_limit"`
			RequestRatePerSecond int   `json:"request_rate_per_second"`
		} `json:"quota"`
	}
	if err := json.Unmarshal(usageRec.Body.Bytes(), &usage); err != nil || usageRec.Code != http.StatusOK {
		t.Fatalf("usage status=%d err=%v body=%s", usageRec.Code, err, usageRec.Body.String())
	}
	if usage.BillingClass != "prepaid" || usage.Quota.DailyTokensLimit != 0 ||
		usage.Quota.ConcurrencyLimit != cfg.Quotas.AccountConcurrency || usage.Quota.RequestRatePerSecond != cfg.Quotas.AccountRequestRatePerSecond {
		t.Fatalf("funded usage=%+v", usage)
	}

	// 4. A pre-existing acct_inst_* row migrated from default -> prepaid is refused when unfunded.
	balanceBody.Store(`{"paid":"0.000000","available":"0.000000"}`)
	legacyKey := createAccountAndKey(t, store, cfg, "acct_inst_migrated_legacy")
	// Clear the migration marker and re-run Migrate to simulate upgrading a pre-change DB.
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`DELETE FROM runtime_config WHERE key = 'migration.instant_signup_prepaid_quota.v1'`); err != nil {
		t.Fatal(err)
	}
	if err := store.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	out = postChat(t, h, legacyKey, chatBody(false), map[string]string{"X-Request-ID": "00000000-0000-4000-8000-00000000b103"})
	if out.Code != http.StatusTooManyRequests || !strings.Contains(out.Body.String(), "quota_exhausted") {
		t.Fatalf("migrated unfunded chat status=%d body=%s", out.Code, out.Body.String())
	}
	if got := out.Header().Get("X-RateLimit-Limit"); got != "0" {
		t.Fatalf("migrated X-RateLimit-Limit=%q want 0", got)
	}
	migratedAcct, err := store.LookupAccount(context.Background(), "acct_inst_migrated_legacy")
	if err != nil || migratedAcct.QuotaClass != "prepaid" {
		t.Fatalf("migrated account=(%+v, %v), want quota_class=prepaid", migratedAcct, err)
	}
	if chatCalls.Load() != 1 {
		t.Fatalf("migrated unfunded chat reached upstream: chatCalls=%d", chatCalls.Load())
	}
}

func TestInstantSignupNextStepsIncludesGoogleWhenEnabled(t *testing.T) {
	h, _, _, _ := newTestHarnessConfig(t, nil, func(c *config.Config) {
		c.Auth.GoogleOAuthEnabled = true
	})
	rec := postInstantSignup(t, h, "203.0.113.95", `{"email":"g-enabled@example-mail.io","agent":"claude-code"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "GitHub or Google") {
		t.Fatalf("expected Google sign-in mention when enabled: %s", rec.Body.String())
	}
}

func TestInstantSignupProbeSaturationFailsClosedAndIsolatesPayingProbes(t *testing.T) {
	var balanceCalls atomic.Int32
	var chatCalls atomic.Int32
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		jsonHeader := http.Header{"Content-Type": []string{"application/json"}}
		switch r.URL.Path {
		case prepaidUpstreamPrefix + "balance":
			balanceCalls.Add(1)
			return responseWithBody(http.StatusOK, jsonHeader, `{"paid":"5.000000","available":"5.000000"}`), nil
		case prepaidUpstreamPrefix + "deposit-tx":
			return responseWithBody(http.StatusOK, jsonHeader, `{"status":"credited","available":"5.000000"}`), nil
		case "/v1/chat/completions":
			chatCalls.Add(1)
			return responseWithBody(http.StatusOK, jsonHeader, retryChatSuccessBody), nil
		default:
			return responseWithBody(http.StatusNotFound, jsonHeader, `{}`), nil
		}
	})}
	_, store, _, cfg := newRetryHarness(t, client, func(c *config.Config) {
		c.Limits.ModelSharedConcurrency = map[string]config.ModelSharedConcurrency{
			"llama": {MaxInFlight: 1},
		}
	})
	srv := New(cfg, store, nil, WithHTTPClient(client))
	h := srv.Handler()

	// Sign up through the real endpoint so quota_class='prepaid'.
	rec := postInstantSignup(t, h, "203.0.113.97", `{"email":"sat@example-mail.io","agent":"claude-code"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("signup status=%d body=%s", rec.Code, rec.Body.String())
	}
	var signup struct {
		APIKey string `json:"api_key"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &signup); err != nil {
		t.Fatal(err)
	}

	// Fill only the instant-signup probe semaphore (cap 2), leaving syncFundingProbeSem open.
	for range cap(srv.instantFundingProbeSem) {
		srv.instantFundingProbeSem <- struct{}{}
	}
	defer func() {
		for len(srv.instantFundingProbeSem) > 0 {
			<-srv.instantFundingProbeSem
		}
	}()

	// Unfunded instant-signup chat must fail closed locally without hitting chat or balance upstream.
	out := postChat(t, h, signup.APIKey, chatBody(false), map[string]string{"X-Request-ID": "00000000-0000-4000-8000-00000000c101"})
	if out.Code != http.StatusTooManyRequests || !strings.Contains(out.Body.String(), "quota_exhausted") {
		t.Fatalf("saturated instant chat status=%d body=%s", out.Code, out.Body.String())
	}
	if got := out.Header().Get("X-RateLimit-Limit"); got != "0" {
		t.Fatalf("saturated X-RateLimit-Limit=%q want 0", got)
	}
	if chatCalls.Load() != 0 || balanceCalls.Load() != 0 {
		t.Fatalf("saturated instant probe leaked upstream: chatCalls=%d balanceCalls=%d", chatCalls.Load(), balanceCalls.Load())
	}

	// Self-minting optimistic prepaidMarker (deposit-intent / unverified
	// PAYMENT-SIGNATURE) must not bypass instant-signup saturation fail-closed.
	v := validateKeyForTest(t, store, signup.APIKey)
	srv.notePrepaid(context.Background(), v.AccountID)
	out = postChat(t, h, signup.APIKey, chatBody(false), map[string]string{"X-Request-ID": "00000000-0000-4000-8000-00000000c102"})
	if out.Code != http.StatusTooManyRequests || !strings.Contains(out.Body.String(), "quota_exhausted") {
		t.Fatalf("prepaidMarker-primed saturated instant chat status=%d body=%s", out.Code, out.Body.String())
	}
	if got := out.Header().Get("X-RateLimit-Limit"); got != "0" {
		t.Fatalf("prepaidMarker-primed X-RateLimit-Limit=%q want 0", got)
	}
	if chatCalls.Load() != 0 || balanceCalls.Load() != 0 {
		t.Fatalf("prepaidMarker-primed saturated instant probe leaked upstream: chatCalls=%d balanceCalls=%d", chatCalls.Load(), balanceCalls.Load())
	}

	// A credited deposit (/v1/balance/deposit-tx) persists instant_funded, so
	// the instant-signup account is admitted immediately even while
	// instantFundingProbeSem is saturated.
	depReq := httptest.NewRequest(http.MethodPost, "/v1/balance/deposit-tx", strings.NewReader(`{"tx_hash":"0xabc"}`))
	depReq.Header.Set("Authorization", "Bearer "+signup.APIKey)
	depReq.Header.Set("Content-Type", "application/json")
	depRec := httptest.NewRecorder()
	h.ServeHTTP(depRec, depReq)
	if depRec.Code != http.StatusOK {
		t.Fatalf("deposit-tx status=%d body=%s", depRec.Code, depRec.Body.String())
	}
	out = postChat(t, h, signup.APIKey, chatBody(false), map[string]string{"X-Request-ID": "00000000-0000-4000-8000-00000000c103"})
	if out.Code != http.StatusOK || chatCalls.Load() != 1 || balanceCalls.Load() != 0 {
		t.Fatalf("funded instant chat under saturation: status=%d chatCalls=%d balanceCalls=%d body=%s", out.Code, chatCalls.Load(), balanceCalls.Load(), out.Body.String())
	}
	srv.noteAccountFunding(v.AccountID, false)

	// Shared-slot model bypass: an unfunded instant-signup account bypasses the
	// shared model slot queue immediately when instantFundingProbeSem is saturated.
	holdSlot, err := srv.acquireModelSlot(context.Background(), "llama", "acct_holder", 1)
	if err != nil {
		t.Fatalf("acquireModelSlot holder: %v", err)
	}
	defer holdSlot()
	bypassStart := time.Now()
	out = postChat(t, h, signup.APIKey, chatBody(false), map[string]string{"X-Request-ID": "00000000-0000-4000-8000-00000000c104"})
	if out.Code != http.StatusTooManyRequests || !strings.Contains(out.Body.String(), "quota_exhausted") {
		t.Fatalf("shared-slot saturated instant chat status=%d body=%s", out.Code, out.Body.String())
	}
	if elapsed := time.Since(bypassStart); elapsed >= time.Second {
		t.Fatalf("shared-slot saturated instant chat waited %s in slot queue", elapsed)
	}

	// Paying prepaid_* accounts still have full access to syncFundingProbeSem.
	funded, _, semSat := srv.probePrepaidBalanceStatus(context.Background(), "prepaid_paying_ok")
	if !funded || semSat {
		t.Fatalf("paying probe blocked by instant saturation: funded=%v semSat=%v", funded, semSat)
	}

	// Live context cancelling during semaphore wait returns cleanly in <150ms without setting semSaturated.
	waitCtx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	start := time.Now()
	funded, confirmedZero, semSat := srv.probePrepaidBalanceStatus(waitCtx, "acct_inst_cancel_test")
	if funded || confirmedZero || semSat {
		t.Fatalf("cancelled instant probe = (%v,%v,%v), want (false,false,false)", funded, confirmedZero, semSat)
	}
	if elapsed := time.Since(start); elapsed >= 150*time.Millisecond {
		t.Fatalf("cancelled instant probe waited %s, want <150ms", elapsed)
	}
}

func TestProbeLeaderCancelRetriesLiveWaiter(t *testing.T) {
	var balanceCalls atomic.Int32
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == prepaidUpstreamPrefix+"balance" {
			balanceCalls.Add(1)
			return responseWithBody(http.StatusOK, http.Header{"Content-Type": {"application/json"}}, `{"paid":"5.000000","available":"5.000000"}`), nil
		}
		return responseWithBody(http.StatusNotFound, nil, `{}`), nil
	})}
	_, store, _, cfg := newRetryHarness(t, client, nil)
	srv := New(cfg, store, nil, WithHTTPClient(client))

	for range cap(srv.instantFundingProbeSem) {
		srv.instantFundingProbeSem <- struct{}{}
	}
	acct := "acct_inst_leader_cancel"
	leaderCtx, cancelLeader := context.WithCancel(context.Background())
	leaderDone := make(chan struct{})
	go func() {
		defer close(leaderDone)
		srv.probePrepaidBalanceStatus(leaderCtx, acct)
	}()
	// Wait until the leader has registered its flight.
	var flight *syncProbeFlight
	for deadline := time.Now().Add(time.Second); time.Now().Before(deadline); time.Sleep(2 * time.Millisecond) {
		srv.prepaidZeroProbeMu.Lock()
		flight = srv.syncProbeFlights[acct]
		srv.prepaidZeroProbeMu.Unlock()
		if flight != nil {
			break
		}
	}
	if flight == nil {
		t.Fatal("timed out waiting for probe leader flight registration")
	}
	waiterDone := make(chan struct {
		funded, confirmedZero, semSat bool
	}, 1)
	go func() {
		f, z, s := srv.probePrepaidBalanceStatus(context.Background(), acct)
		waiterDone <- struct{ funded, confirmedZero, semSat bool }{f, z, s}
	}()
	// Wait until the waiter joins the flight, then cancel the leader and release a slot.
	joined := false
	for deadline := time.Now().Add(time.Second); time.Now().Before(deadline); time.Sleep(2 * time.Millisecond) {
		srv.prepaidZeroProbeMu.Lock()
		joined = flight.joinedWaiters > 0
		srv.prepaidZeroProbeMu.Unlock()
		if joined {
			break
		}
	}
	if !joined {
		t.Fatal("timed out waiting for live waiter to join probe flight")
	}
	cancelLeader()
	<-leaderDone
	srv.prepaidZeroProbeMu.Lock()
	canceled := flight.leaderCanceled
	_, hasZero := srv.prepaidZeroProbe[acct]
	srv.prepaidZeroProbeMu.Unlock()
	if !canceled {
		t.Fatal("expected flight.leaderCanceled=true after leader cancel")
	}
	if hasZero {
		t.Fatal("canceled leader must not record prepaidZeroProbe cooldown")
	}
	<-srv.instantFundingProbeSem
	res := <-waiterDone
	<-srv.instantFundingProbeSem
	if !res.funded || res.semSat || balanceCalls.Load() != 1 {
		t.Fatalf("live waiter after leader cancel = %+v balanceCalls=%d, want funded=true semSat=false balanceCalls=1", res, balanceCalls.Load())
	}
}

func TestProbeExhaustedLeaderCancelsAndNoInstantSlotLeak(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return responseWithBody(http.StatusOK, http.Header{"Content-Type": {"application/json"}}, `{"paid":"5.000000","available":"5.000000"}`), nil
	})}
	_, store, _, cfg := newRetryHarness(t, client, nil)
	srv := New(cfg, store, nil, WithHTTPClient(client))

	// 1. Holding instantFundingProbeSem then timing out on syncFundingProbeSem
	// must always release the instantFundingProbeSem slot.
	for range cap(srv.syncFundingProbeSem) {
		srv.syncFundingProbeSem <- struct{}{}
	}
	funded, confirmedZero, semSat := srv.probePrepaidBalanceStatus(context.Background(), "acct_inst_no_leak")
	for len(srv.syncFundingProbeSem) > 0 {
		<-srv.syncFundingProbeSem
	}
	if funded || confirmedZero || !semSat {
		t.Fatalf("sync-sem timeout = (%v,%v,%v), want (false,false,true)", funded, confirmedZero, semSat)
	}
	if got := len(srv.instantFundingProbeSem); got != 0 {
		t.Fatalf("instantFundingProbeSem leaked %d slot(s)", got)
	}

	// 2. A non-instant prepaid_* account whose waiter sees 3 consecutive
	// leaderCanceled flights returns semSaturated=true (never false zero).
	acct := "prepaid_exhaust_cancel"
	flights := make([]*syncProbeFlight, 3)
	for i := range flights {
		flights[i] = &syncProbeFlight{done: make(chan struct{}), leaderCanceled: true}
	}
	srv.prepaidZeroProbeMu.Lock()
	if srv.syncProbeFlights == nil {
		srv.syncProbeFlights = make(map[string]*syncProbeFlight)
	}
	srv.syncProbeFlights[acct] = flights[0]
	srv.prepaidZeroProbeMu.Unlock()

	resCh := make(chan struct{ funded, confirmedZero, semSat bool }, 1)
	go func() {
		f, z, s := srv.probePrepaidBalanceStatus(context.Background(), acct)
		resCh <- struct{ funded, confirmedZero, semSat bool }{f, z, s}
	}()
	for i, fl := range flights {
		joined := false
		for deadline := time.Now().Add(time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
			srv.prepaidZeroProbeMu.Lock()
			joined = fl.joinedWaiters > 0
			srv.prepaidZeroProbeMu.Unlock()
			if joined {
				break
			}
		}
		if !joined {
			t.Fatalf("flight %d: timed out waiting for waiter to join", i)
		}
		srv.prepaidZeroProbeMu.Lock()
		if i+1 < len(flights) {
			srv.syncProbeFlights[acct] = flights[i+1]
		} else {
			delete(srv.syncProbeFlights, acct)
		}
		srv.prepaidZeroProbeMu.Unlock()
		close(fl.done)
	}
	select {
	case res := <-resCh:
		if res.funded || res.confirmedZero || !res.semSat {
			t.Fatalf("non-instant exhausted leader cancels = %+v, want funded=false confirmedZero=false semSat=true", res)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for probePrepaidBalanceStatus after 3 canceled leaders")
	}
}

func TestInstantSignupPrepaidMarkerProbesAndClearsWhenNotSaturated(t *testing.T) {
	var balanceCalls atomic.Int32
	var chatCalls atomic.Int32
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		jsonHeader := http.Header{"Content-Type": []string{"application/json"}}
		switch r.URL.Path {
		case prepaidUpstreamPrefix + "balance":
			balanceCalls.Add(1)
			return responseWithBody(http.StatusOK, jsonHeader, `{"paid":"0.000000","available":"0.000000"}`), nil
		case "/v1/chat/completions":
			chatCalls.Add(1)
			return responseWithBody(http.StatusOK, jsonHeader, retryChatSuccessBody), nil
		default:
			return responseWithBody(http.StatusNotFound, jsonHeader, `{}`), nil
		}
	})}
	_, store, _, cfg := newRetryHarness(t, client, nil)
	srv := New(cfg, store, nil, WithHTTPClient(client))
	h := srv.Handler()

	rec := postInstantSignup(t, h, "203.0.113.99", `{"email":"marker-clear@example-mail.io","agent":"claude-code"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("signup status=%d body=%s", rec.Code, rec.Body.String())
	}
	var signup struct {
		APIKey string `json:"api_key"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &signup); err != nil {
		t.Fatal(err)
	}
	v := validateKeyForTest(t, store, signup.APIKey)

	// Simulate an unpaid deposit-intent / unverified PAYMENT-SIGNATURE setting
	// prepaidMarker while instantFundingProbeSem is NOT saturated.
	srv.notePrepaid(context.Background(), v.AccountID)
	if !srv.allowanceActive(context.Background(), v.AccountID, prepaidMarker) {
		t.Fatal("precondition: expected prepaidMarker to be set")
	}

	out := postChat(t, h, signup.APIKey, chatBody(false), map[string]string{"X-Request-ID": "00000000-0000-4000-8000-00000000d101"})
	if out.Code != http.StatusTooManyRequests || !strings.Contains(out.Body.String(), "quota_exhausted") {
		t.Fatalf("unconfirmed instant chat status=%d body=%s", out.Code, out.Body.String())
	}
	if got := out.Header().Get("X-RateLimit-Limit"); got != "0" {
		t.Fatalf("X-RateLimit-Limit=%q want 0", got)
	}
	if balanceCalls.Load() != 1 || chatCalls.Load() != 0 {
		t.Fatalf("expected 1 balance probe and 0 chat calls, got balance=%d chat=%d", balanceCalls.Load(), chatCalls.Load())
	}
	if srv.allowanceActive(context.Background(), v.AccountID, prepaidMarker) {
		t.Fatal("expected confirmed $0 balance probe to clear prepaidMarker for instant-signup account")
	}
}
