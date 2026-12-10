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
	if resp.BaseURL != "https://api.malibu.tech/v1" || resp.FreeDailyTokens != 1_000_000 ||
		resp.DefaultModel != "qwen/qwen3.6-27b" || resp.ConsoleURL != "https://malibu.tech/console" || len(resp.NextSteps) == 0 {
		t.Fatalf("unexpected response %+v", resp)
	}

	// The key authenticates, and its account is free tier, instant-signup bounded.
	validation := validateKeyForTest(t, store, resp.APIKey)
	if validation.QuotaClass != "default" || validation.ConcurrencyClass != instantSignupConcurrency || validation.KeyStatus != "active" {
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
	if got := srv.concurrencyLimitForAccount("acct_regular"); got != q.AccountConcurrency {
		t.Fatalf("non-instant account concurrency=%d", got)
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

	// /v1/usage reports the bound in force.
	usageReq := httptest.NewRequest(http.MethodGet, "/v1/usage", nil)
	usageReq.Header.Set("Authorization", "Bearer "+resp.APIKey)
	usageRec := httptest.NewRecorder()
	h.ServeHTTP(usageRec, usageReq)
	var usage struct {
		Quota struct {
			ConcurrencyLimit     int `json:"concurrency_limit"`
			RequestRatePerSecond int `json:"request_rate_per_second"`
		} `json:"quota"`
	}
	if err := json.Unmarshal(usageRec.Body.Bytes(), &usage); err != nil || usageRec.Code != http.StatusOK {
		t.Fatalf("usage status=%d err=%v body=%s", usageRec.Code, err, usageRec.Body.String())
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

// TestInstantSignupBoundsAdmissionAcrossEndpoints drives real requests: an
// unfunded instant-signup key gets quotas.instant_signup_request_rate_per_second
// (2) request starts per second, shared by Chat Completions, Messages and
// Responses; the same traffic on a regular account is admitted.
func TestInstantSignupBoundsAdmissionAcrossEndpoints(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, retryChatSuccessBody), nil
	})}
	h, store, _, cfg := newRetryHarness(t, client, func(c *config.Config) {
		c.Features.ResponsesAPIEnabled = true
		c.Features.AnthropicMessagesEnabled = true
	})
	rec := postInstantSignup(t, h, "203.0.113.80", `{"email":"rate@mail-box.io","agent":"claude-code"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("signup status=%d body=%s", rec.Code, rec.Body.String())
	}
	var signup struct {
		APIKey string `json:"api_key"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &signup); err != nil {
		t.Fatal(err)
	}
	send := func(key, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Content-Type", "application/json")
		out := httptest.NewRecorder()
		h.ServeHTTP(out, req)
		return out
	}
	messagesBody := `{"model":"test-model","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`
	responsesBody := `{"model":"test-model","input":"hi","max_output_tokens":16}`

	for i, step := range []struct{ path, body string }{
		{"/v1/chat/completions", chatBody(false)},
		{"/v1/messages", messagesBody},
	} {
		if out := send(signup.APIKey, step.path, step.body); out.Code == http.StatusTooManyRequests {
			t.Fatalf("request %d (%s) refused early: %s", i+1, step.path, out.Body.String())
		}
	}
	out := send(signup.APIKey, "/v1/responses", responsesBody)
	if out.Code != http.StatusTooManyRequests || !strings.Contains(out.Body.String(), "account_request_rate_exceeded") {
		t.Fatalf("3rd request start in one second: status=%d body=%s", out.Code, out.Body.String())
	}

	regular := createAccountAndKey(t, store, cfg, "acct_regular_rate")
	for i := 0; i < 3; i++ {
		if out := send(regular, "/v1/chat/completions", chatBody(false)); out.Code == http.StatusTooManyRequests {
			t.Fatalf("regular account request %d limited: %s", i+1, out.Body.String())
		}
	}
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

func TestInstantSignupFundingNeedsConfirmedBalance(t *testing.T) {
	var balance = `{"paid":"0.000000","available":"0.000000"}`
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		jsonHeader := http.Header{"Content-Type": []string{"application/json"}}
		switch r.URL.Path {
		case "/internal/prepaid/deposit-intent":
			return responseWithBody(http.StatusCreated, jsonHeader, `{"rail":"base_usdc","deposit_address":"0x0000000000000000000000000000000000000001","status":"open"}`), nil
		case "/internal/prepaid/topup":
			return responseWithBody(http.StatusPaymentRequired, jsonHeader, `{"error":{"code":"payment_invalid"}}`), nil
		default:
			return responseWithBody(http.StatusOK, jsonHeader, balance), nil
		}
	})}
	h, _, _, cfg := newRetryHarness(t, client, nil)
	rec := postInstantSignup(t, h, "203.0.113.81", `{"email":"fund@mail-box.io","agent":"codex"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("signup status=%d body=%s", rec.Code, rec.Body.String())
	}
	var signup struct {
		APIKey string `json:"api_key"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &signup); err != nil {
		t.Fatal(err)
	}
	do := func(method, path, body string, header map[string]string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+signup.APIKey)
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		for k, v := range header {
			req.Header.Set(k, v)
		}
		out := httptest.NewRecorder()
		h.ServeHTTP(out, req)
		return out
	}
	usageConcurrency := func() int {
		out := do(http.MethodGet, "/v1/usage", "", nil)
		var usage struct {
			Quota struct {
				ConcurrencyLimit int `json:"concurrency_limit"`
			} `json:"quota"`
		}
		if err := json.Unmarshal(out.Body.Bytes(), &usage); err != nil {
			t.Fatalf("usage: %d %s", out.Code, out.Body.String())
		}
		return usage.Quota.ConcurrencyLimit
	}
	bounded := cfg.Quotas.InstantSignupConcurrency
	if cfg.Quotas.AccountConcurrency < bounded {
		bounded = cfg.Quotas.AccountConcurrency
	}
	do(http.MethodPost, "/v1/balance/deposit-intent", `{"amount":"1"}`, nil)
	do(http.MethodPost, "/v1/balance/topup?amount=5", "", map[string]string{"PAYMENT-SIGNATURE": "forged"})
	if got := usageConcurrency(); got != bounded {
		t.Fatalf("deposit intent + forged payment lifted the bound: concurrency=%d want %d", got, bounded)
	}
	balance = `{"paid":"5.000000","available":"5.000000"}`
	if out := do(http.MethodGet, "/v1/balance", "", nil); out.Code != http.StatusOK {
		t.Fatalf("balance status=%d", out.Code)
	}
	if got := usageConcurrency(); got != cfg.Quotas.AccountConcurrency {
		t.Fatalf("confirmed balance did not lift the bound: concurrency=%d", got)
	}
}

func TestCapacityPauseKeepsInstantSignupOff(t *testing.T) {
	_, store, _, _ := newTestHarnessConfig(t, nil, nil)
	srv := New(config.Default(), store, nil)
	srv.mu.Lock()
	srv.cfg.KillSwitch.InstantSignupOff = true
	srv.mu.Unlock()
	if err := srv.setAllPublicPaused(context.Background(), true, "test"); err != nil {
		t.Fatal(err)
	}
	state, err := store.GetKillSwitch(context.Background())
	if err != nil || !state.InstantSignupOff || !state.AllPublicAPI {
		t.Fatalf("persisted state=%+v err=%v", state, err)
	}
}

func TestInstantSignupConcurrencyBoundAtAdmission(t *testing.T) {
	entered := make(chan struct{}, 4)
	release := make(chan struct{})
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		entered <- struct{}{}
		<-release
		return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, retryChatSuccessBody), nil
	})}
	h, _, _, _ := newRetryHarness(t, client, func(c *config.Config) {
		c.Quotas.InstantSignupConcurrency = 1
		c.Quotas.InstantSignupRequestRatePerSecond = 100
		c.Retry503.Enabled = false
	})
	rec := postInstantSignup(t, h, "203.0.113.82", `{"email":"conc@mail-box.io","agent":"opencode"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("signup status=%d body=%s", rec.Code, rec.Body.String())
	}
	var signup struct {
		APIKey string `json:"api_key"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &signup); err != nil {
		t.Fatal(err)
	}
	done := make(chan int, 1)
	go func() {
		done <- postChat(t, h, signup.APIKey, chatBody(false), map[string]string{"X-Request-ID": "00000000-0000-4000-8000-000000000a01"}).Code
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		close(release)
		t.Fatal("first request never reached the upstream")
	}
	secondCh := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		secondCh <- postChat(t, h, signup.APIKey, chatBody(false), map[string]string{"X-Request-ID": "00000000-0000-4000-8000-000000000a02"})
	}()
	var second *httptest.ResponseRecorder
	select {
	case second = <-secondCh:
	case <-time.After(5 * time.Second):
		close(release)
		t.Fatal("second concurrent request was neither admitted nor refused")
	}
	close(release)
	if second.Code != http.StatusTooManyRequests || !strings.Contains(second.Body.String(), "account_concurrency_exceeded") {
		t.Fatalf("second concurrent request: status=%d body=%s", second.Code, second.Body.String())
	}
	if code := <-done; code != http.StatusOK {
		t.Fatalf("first request status=%d", code)
	}
}

func TestInstantFundingProbeFollowsSpendableBalance(t *testing.T) {
	balance := `{"paid":"5.000000","available":"0.400000"}`
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, balance), nil
	})}
	_, store, _, cfg := newRetryHarness(t, client, nil)
	srv := New(cfg, store, nil, WithHTTPClient(client))
	if strings.TrimSpace(cfg.Coordinator.UpstreamCoordinatorBearer()) == "" {
		t.Fatal("harness has no coordinator bearer")
	}
	account := "acct_inst_probe_test"
	srv.noteInstantFunding(account, true)

	// Credit left after a 402 for one large request: still funded.
	srv.probePrepaidBalanceAndNote(context.Background(), account)
	if srv.isInstantSignupBounded(account) {
		t.Fatal("an account with spendable credit was re-bounded")
	}
	// Spent down: lifetime paid credits alone do not keep it funded.
	balance = `{"paid":"5.000000","available":"0.000000"}`
	srv.prepaidZeroProbeMu.Lock()
	delete(srv.prepaidZeroProbe, account)
	srv.prepaidZeroProbeMu.Unlock()
	srv.probePrepaidBalanceAndNote(context.Background(), account)
	if !srv.isInstantSignupBounded(account) {
		t.Fatal("an emptied account kept its funded limits")
	}
}
