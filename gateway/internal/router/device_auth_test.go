package router

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/auth"
	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/storage"
	"github.com/augstar/macprovider-gateway/internal/storage/sqlite"
)

// SPEC-006-R040 (malibu-core#300): RFC 8628 device authorization.

type deviceTestClock struct{ ns atomic.Int64 }

func newDeviceTestClock() *deviceTestClock {
	c := &deviceTestClock{}
	c.ns.Store(fixedNow().UnixNano())
	return c
}
func (c *deviceTestClock) now() time.Time          { return time.Unix(0, c.ns.Load()).UTC() }
func (c *deviceTestClock) advance(d time.Duration) { c.ns.Add(int64(d)) }

type deviceHarness struct {
	t      *testing.T
	h      http.Handler
	store  *sqlite.Store
	dbPath string
	cfg    config.Config
	clock  *deviceTestClock
	// budgets is the coordinator key-budget list the stub serves; when
	// budgetsDown is set the stub answers 500 (budgets unavailable).
	budgetMu    sync.Mutex
	budgets     map[string]int64
	budgetsDown bool
}

func newDeviceHarness(t *testing.T, mutate func(*config.Config)) *deviceHarness {
	t.Helper()
	d := &deviceHarness{t: t, clock: newDeviceTestClock(), budgets: map[string]int64{}}
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		jsonHeader := http.Header{"Content-Type": []string{"application/json"}}
		if r.URL.Path == "/internal/prepaid/key-budgets" && r.Method == http.MethodGet {
			d.budgetMu.Lock()
			defer d.budgetMu.Unlock()
			if d.budgetsDown {
				return responseWithBody(http.StatusInternalServerError, jsonHeader, `{}`), nil
			}
			data := []map[string]any{}
			for k, b := range d.budgets {
				data = append(data, map[string]any{"key_id": k, "budget_credits": b, "spent_credits": 0})
			}
			out, _ := json.Marshal(map[string]any{"data": data})
			return responseWithBody(http.StatusOK, jsonHeader, string(out)), nil
		}
		return responseWithBody(http.StatusNotFound, jsonHeader, `{}`), nil
	})}
	d.h, d.store, d.dbPath, d.cfg = newTestHarnessConfig(t, nil, func(c *config.Config) {
		c.Features.DeviceAuth.Enabled = true
		if mutate != nil {
			mutate(c)
		}
	}, WithNow(d.clock.now), WithHTTPClient(client))
	return d
}

func (d *deviceHarness) do(path, bearer, ip, contentType, body string) *httptest.ResponseRecorder {
	d.t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.RemoteAddr = "192.0.2.10:4000"
	if ip != "" {
		req.Header.Set("X-Real-IP", ip)
	}
	if contentType == "" {
		contentType = "application/json"
	}
	req.Header.Set("Content-Type", contentType)
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	rec := httptest.NewRecorder()
	d.h.ServeHTTP(rec, req)
	return rec
}

type deviceStartResponse struct {
	DeviceCode              string `json:"device_code"`
	UserCode                string `json:"user_code"`
	VerificationURI         string `json:"verification_uri"`
	VerificationURIComplete string `json:"verification_uri_complete"`
	ExpiresIn               int    `json:"expires_in"`
	Interval                int    `json:"interval"`
}

func (d *deviceHarness) start(client string) deviceStartResponse {
	d.t.Helper()
	rec := d.do("/v1/auth/device/start", "", "", "", `{"client_name":`+jsonString(client)+`}`)
	if rec.Code != http.StatusOK {
		d.t.Fatalf("start = %d %s", rec.Code, rec.Body.String())
	}
	var out deviceStartResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		d.t.Fatal(err)
	}
	return out
}

func (d *deviceHarness) poll(deviceCode string) (int, map[string]any) {
	d.t.Helper()
	rec := d.do("/v1/auth/device/poll", "", "", "", `{"device_code":`+jsonString(deviceCode)+`}`)
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		d.t.Fatalf("poll body %q: %v", rec.Body.String(), err)
	}
	return rec.Code, out
}

func (d *deviceHarness) decide(bearer, userCode, decision string) *httptest.ResponseRecorder {
	d.t.Helper()
	return d.do("/v1/auth/device/approve", bearer, "", "", `{"user_code":`+jsonString(userCode)+`,"decision":`+jsonString(decision)+`}`)
}

func jsonString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func wantDeviceError(t *testing.T, code int, body map[string]any, wantStatus int, wantErr string) {
	t.Helper()
	if code != wantStatus || body["error"] != wantErr {
		t.Fatalf("poll = %d %v, want %d error=%s", code, body, wantStatus, wantErr)
	}
}

func TestDeviceAuthDisabledByDefault(t *testing.T) {
	if config.Default().Features.DeviceAuth.Enabled {
		t.Fatal("features.device_auth must default off")
	}
	h, _, _, _ := newTestHarness(t, nil)
	for _, path := range []string{"/v1/auth/device/start", "/v1/auth/device/poll", "/v1/auth/device/lookup", "/v1/auth/device/approve"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{}`)))
		if rec.Code != http.StatusNotFound {
			t.Fatalf("%s with feature off = %d, want 404", path, rec.Code)
		}
	}
}

func TestDeviceAuthFullFlowMintsKeyOnce(t *testing.T) {
	d := newDeviceHarness(t, nil)
	buyerKey := createAccountAndKey(t, d.store, d.cfg, "acct_device")

	st := d.start("Hermes")
	if !strings.HasPrefix(st.DeviceCode, deviceCodePrefix) || len(st.UserCode) != 9 || st.UserCode[4] != '-' {
		t.Fatalf("start shape: %+v", st)
	}
	if st.VerificationURI != "https://malibu.tech/console/connect" || st.ExpiresIn != 600 || st.Interval != 5 {
		t.Fatalf("start fields: %+v", st)
	}
	if st.VerificationURIComplete != st.VerificationURI+"?code="+url.QueryEscape(st.UserCode) {
		t.Fatalf("verification_uri_complete = %q", st.VerificationURIComplete)
	}

	// Before approval: pending, then slow_down for polling too fast.
	code, body := d.poll(st.DeviceCode)
	wantDeviceError(t, code, body, http.StatusBadRequest, "authorization_pending")
	d.clock.advance(time.Second)
	code, body = d.poll(st.DeviceCode)
	wantDeviceError(t, code, body, http.StatusBadRequest, "slow_down")
	if body["interval"] != float64(10) {
		t.Fatalf("slow_down interval = %v, want 10", body["interval"])
	}
	d.clock.advance(10 * time.Second)
	code, body = d.poll(st.DeviceCode)
	wantDeviceError(t, code, body, http.StatusBadRequest, "authorization_pending")

	// Console shows the client, then approves. Lowercase and no dash also match.
	lookup := d.do("/v1/auth/device/lookup", buyerKey, "", "", `{"user_code":`+jsonString(strings.ToLower(strings.ReplaceAll(st.UserCode, "-", "")))+`}`)
	if lookup.Code != http.StatusOK || !strings.Contains(lookup.Body.String(), `"client_name":"hermes"`) ||
		!strings.Contains(lookup.Body.String(), `"requested_from_network":"192.0.2.0/24"`) || strings.Contains(lookup.Body.String(), "192.0.2.10") || !strings.Contains(lookup.Body.String(), `"requested_at":"`) {
		t.Fatalf("lookup = %d %s", lookup.Code, lookup.Body.String())
	}
	if rec := d.decide(buyerKey, st.UserCode, "approve"); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"status":"approved"`) {
		t.Fatalf("approve = %d %s", rec.Code, rec.Body.String())
	}
	if rec := d.decide(buyerKey, st.UserCode, "approve"); rec.Code != http.StatusNotFound {
		t.Fatalf("second approve = %d, want 404", rec.Code)
	}

	d.clock.advance(10 * time.Second)
	code, body = d.poll(st.DeviceCode)
	if code != http.StatusOK {
		t.Fatalf("approved poll = %d %v", code, body)
	}
	minted, _ := body["access_token"].(string)
	if !strings.HasPrefix(minted, d.cfg.Auth.KeyPrefix) || body["api_key"] != minted || body["token_type"] != "Bearer" || body["client_name"] != "hermes" {
		t.Fatalf("approved body: %v", body)
	}
	keyID, _ := body["key_id"].(string)

	// Single use: the same device code never yields a second key.
	code, body = d.poll(st.DeviceCode)
	wantDeviceError(t, code, body, http.StatusBadRequest, "invalid_grant")

	// The minted key belongs to the approving account and is listed (so the
	// buyer can revoke it in Console).
	v, err := d.store.ValidateAPIKeyHash(context.Background(), auth.NewKeyManager(d.cfg.Auth.KeyPrefix, d.cfg.Auth.KeyHash, d.cfg.Auth.KeyHashSecret).Hash(minted))
	if err != nil || v.AccountID != "acct_device" || v.KeyID != keyID {
		t.Fatalf("minted key validation = %+v, %v", v, err)
	}
	keys, err := d.store.ListAPIKeys(context.Background(), "acct_device")
	if err != nil || len(keys) != 2 {
		t.Fatalf("ListAPIKeys = %d, %v; want buyer key + device key", len(keys), err)
	}

	// No secret is at rest and the audit trail names the client, not the key.
	db := openDeviceTestDB(t, d.dbPath)
	var rows int
	if err := db.QueryRow(`SELECT COUNT(*) FROM device_authorizations`).Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("device_authorizations rows = %d, %v; want 0 after collection", rows, err)
	}
	var payloads []string
	r, err := db.Query(`SELECT event_type, payload_json FROM audit_events WHERE event_type IN ('device_authorization_decided', 'api_key_minted_via_device')`)
	if err != nil {
		t.Fatal(err)
	}
	for r.Next() {
		var typ, payload string
		if err := r.Scan(&typ, &payload); err != nil {
			t.Fatal(err)
		}
		payloads = append(payloads, typ+" "+payload)
	}
	_ = r.Close()
	if len(payloads) != 2 {
		t.Fatalf("audit events = %v, want decided + minted", payloads)
	}
	for _, p := range payloads {
		if strings.Contains(p, minted) || strings.Contains(p, st.DeviceCode) || strings.Contains(p, buyerKey) {
			t.Fatalf("audit payload leaks a secret: %s", p)
		}
	}
}

func TestDeviceAuthStoresOnlyDeviceCodeHash(t *testing.T) {
	d := newDeviceHarness(t, nil)
	st := d.start("")
	db := openDeviceTestDB(t, d.dbPath)
	var hash []byte
	var userCode, client string
	if err := db.QueryRow(`SELECT device_code_hash, user_code, client_name FROM device_authorizations`).Scan(&hash, &userCode, &client); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(hash, hashDeviceCode(st.DeviceCode)) || bytes.Contains(hash, []byte(st.DeviceCode)) {
		t.Fatal("device code must be stored only as its SHA-256")
	}
	if formatDeviceUserCode(userCode) != st.UserCode || client != "cli" {
		t.Fatalf("row = %q %q", userCode, client)
	}
}

func TestDeviceAuthDenyAndExpiry(t *testing.T) {
	d := newDeviceHarness(t, nil)
	buyerKey := createAccountAndKey(t, d.store, d.cfg, "acct_device")

	denied := d.start("agent")
	if rec := d.decide(buyerKey, denied.UserCode, "deny"); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"status":"denied"`) {
		t.Fatalf("deny = %d %s", rec.Code, rec.Body.String())
	}
	code, body := d.poll(denied.DeviceCode)
	wantDeviceError(t, code, body, http.StatusBadRequest, "access_denied")
	code, body = d.poll(denied.DeviceCode)
	wantDeviceError(t, code, body, http.StatusBadRequest, "invalid_grant")

	expired := d.start("agent")
	d.clock.advance(deviceAuthTTL)
	if rec := d.decide(buyerKey, expired.UserCode, "approve"); rec.Code != http.StatusNotFound {
		t.Fatalf("approve after expiry = %d, want 404", rec.Code)
	}
	code, body = d.poll(expired.DeviceCode)
	wantDeviceError(t, code, body, http.StatusBadRequest, "expired_token")
	code, body = d.poll(expired.DeviceCode)
	wantDeviceError(t, code, body, http.StatusBadRequest, "invalid_grant")

	// Approved but collected too late: expired, and no key minted.
	late := d.start("agent")
	if rec := d.decide(buyerKey, late.UserCode, "approve"); rec.Code != http.StatusOK {
		t.Fatalf("approve = %d", rec.Code)
	}
	d.clock.advance(deviceAuthTTL)
	code, body = d.poll(late.DeviceCode)
	wantDeviceError(t, code, body, http.StatusBadRequest, "expired_token")
	if keys, _ := d.store.ListAPIKeys(context.Background(), "acct_device"); len(keys) != 1 {
		t.Fatalf("keys after late collection = %d, want only the buyer key", len(keys))
	}
}

func TestDeviceAuthBlockedAccountAfterApprovalGetsNoKey(t *testing.T) {
	d := newDeviceHarness(t, nil)
	buyerKey := createAccountAndKey(t, d.store, d.cfg, "acct_device")
	st := d.start("agent")
	if rec := d.decide(buyerKey, st.UserCode, "approve"); rec.Code != http.StatusOK {
		t.Fatalf("approve = %d", rec.Code)
	}
	db := openDeviceTestDB(t, d.dbPath)
	if _, err := db.Exec(`UPDATE accounts SET status = 'blocked' WHERE account_id = 'acct_device'`); err != nil {
		t.Fatal(err)
	}
	code, body := d.poll(st.DeviceCode)
	wantDeviceError(t, code, body, http.StatusBadRequest, "access_denied")
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM api_keys WHERE account_id = 'acct_device'`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("api_keys = %d, %v; want no new key", n, err)
	}
}

func TestDeviceAuthApproveRequiresBearerAndValidCode(t *testing.T) {
	d := newDeviceHarness(t, nil)
	buyerKey := createAccountAndKey(t, d.store, d.cfg, "acct_device")
	st := d.start("agent")
	if rec := d.decide("", st.UserCode, "approve"); rec.Code != http.StatusUnauthorized {
		t.Fatalf("approve without bearer = %d, want 401", rec.Code)
	}
	if rec := d.decide("mp_not_a_real_key", st.UserCode, "approve"); rec.Code != http.StatusUnauthorized {
		t.Fatalf("approve with bad bearer = %d, want 401", rec.Code)
	}
	if rec := d.do("/v1/auth/device/lookup", "", "", "", `{"user_code":`+jsonString(st.UserCode)+`}`); rec.Code != http.StatusUnauthorized {
		t.Fatalf("lookup without bearer = %d, want 401", rec.Code)
	}
	for _, bad := range []string{"", "AAAA-AAAA", "BCDF-GHJ", "BCDF-GHJKL", "ＢCDF-GHJK"} {
		if rec := d.decide(buyerKey, bad, "approve"); rec.Code != http.StatusNotFound {
			t.Fatalf("approve %q = %d, want 404", bad, rec.Code)
		}
	}
	if rec := d.decide(buyerKey, st.UserCode, "maybe"); rec.Code != http.StatusBadRequest {
		t.Fatalf("approve with bad decision = %d, want 400", rec.Code)
	}
	// Still pending after all the refusals.
	code, body := d.poll(st.DeviceCode)
	wantDeviceError(t, code, body, http.StatusBadRequest, "authorization_pending")
}

func TestDeviceAuthPollValidation(t *testing.T) {
	d := newDeviceHarness(t, nil)
	buyerKey := createAccountAndKey(t, d.store, d.cfg, "acct_device")
	code, body := d.poll("")
	wantDeviceError(t, code, body, http.StatusBadRequest, "invalid_request")
	for _, junk := range []string{"abc", deviceCodePrefix + "short", "mdc_" + strings.Repeat("A", 43) + "!"} {
		code, body := d.poll(junk)
		wantDeviceError(t, code, body, http.StatusBadRequest, "invalid_grant")
	}
	unknown, _, err := newDeviceCode()
	if err != nil {
		t.Fatal(err)
	}
	code, body = d.poll(unknown)
	wantDeviceError(t, code, body, http.StatusBadRequest, "invalid_grant")

	// RFC 8628 form body with the device grant type works end to end.
	st := d.start("agent")
	if rec := d.decide(buyerKey, st.UserCode, "approve"); rec.Code != http.StatusOK {
		t.Fatalf("approve = %d", rec.Code)
	}
	form := url.Values{"grant_type": {"refresh_token"}, "device_code": {st.DeviceCode}}
	rec := d.do("/v1/auth/device/poll", "", "", "application/x-www-form-urlencoded", form.Encode())
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), `"unsupported_grant_type"`) {
		t.Fatalf("wrong grant_type = %d %s", rec.Code, rec.Body.String())
	}
	form.Set("grant_type", deviceGrantType)
	rec = d.do("/v1/auth/device/poll", "", "", "application/x-www-form-urlencoded; charset=utf-8", form.Encode())
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"access_token":"`+d.cfg.Auth.KeyPrefix) {
		t.Fatalf("form poll = %d %s", rec.Code, rec.Body.String())
	}
	if cc := rec.Header().Get("Cache-Control"); !strings.Contains(cc, "no-store") {
		t.Fatalf("key response Cache-Control = %q, want no-store", cc)
	}
}

func TestDeviceAuthConcurrentPollsMintOneKey(t *testing.T) {
	d := newDeviceHarness(t, func(c *config.Config) { c.Features.DeviceAuth.PollPerIPPerMinute = 1000 })
	buyerKey := createAccountAndKey(t, d.store, d.cfg, "acct_device")
	st := d.start("agent")
	if rec := d.decide(buyerKey, st.UserCode, "approve"); rec.Code != http.StatusOK {
		t.Fatalf("approve = %d", rec.Code)
	}
	const n = 8
	var wg sync.WaitGroup
	var ok atomic.Int32
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req := httptest.NewRequest(http.MethodPost, "/v1/auth/device/poll", strings.NewReader(`{"device_code":`+jsonString(st.DeviceCode)+`}`))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			d.h.ServeHTTP(rec, req)
			if rec.Code == http.StatusOK {
				ok.Add(1)
			}
		}()
	}
	wg.Wait()
	if ok.Load() != 1 {
		t.Fatalf("successful polls = %d, want exactly 1", ok.Load())
	}
	if keys, _ := d.store.ListAPIKeys(context.Background(), "acct_device"); len(keys) != 2 {
		t.Fatalf("keys = %d, want buyer key + one device key", len(keys))
	}
}

func TestDeviceAuthRateLimitsAndCapacity(t *testing.T) {
	d := newDeviceHarness(t, func(c *config.Config) {
		c.Features.DeviceAuth.StartPerIPPerMinute = 2
		c.Features.DeviceAuth.PollPerIPPerMinute = 2
		c.Features.DeviceAuth.DecidePerAccountPerMinute = 2
		c.Features.DeviceAuth.MaxLive = 3
	})
	buyerKey := createAccountAndKey(t, d.store, d.cfg, "acct_device")
	for i := 0; i < 2; i++ {
		if rec := d.do("/v1/auth/device/start", "", "198.51.100.1", "", `{}`); rec.Code != http.StatusOK {
			t.Fatalf("start %d = %d", i, rec.Code)
		}
	}
	rec := d.do("/v1/auth/device/start", "", "198.51.100.1", "", `{}`)
	if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") == "" {
		t.Fatalf("third start from one IP = %d (Retry-After %q), want 429", rec.Code, rec.Header().Get("Retry-After"))
	}
	// Another network gets the last live slot, then capacity refuses.
	if rec := d.do("/v1/auth/device/start", "", "203.0.113.2", "", `{}`); rec.Code != http.StatusOK {
		t.Fatalf("start from second network = %d", rec.Code)
	}
	if rec := d.do("/v1/auth/device/start", "", "192.0.2.77", "", `{}`); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("start over max_live = %d, want 503", rec.Code)
	}
	// Expired rows free capacity.
	d.clock.advance(deviceAuthTTL + time.Minute)
	if rec := d.do("/v1/auth/device/start", "", "192.0.2.77", "", `{}`); rec.Code != http.StatusOK {
		t.Fatalf("start after expiry = %d, want 200", rec.Code)
	}

	for i := 0; i < 2; i++ {
		d.do("/v1/auth/device/poll", "", "198.51.100.9", "", `{"device_code":"x"}`)
	}
	rec = d.do("/v1/auth/device/poll", "", "198.51.100.9", "", `{"device_code":"x"}`)
	if rec.Code != http.StatusTooManyRequests || !strings.Contains(rec.Body.String(), `"slow_down"`) {
		t.Fatalf("poll over IP limit = %d %s", rec.Code, rec.Body.String())
	}

	for i := 0; i < 2; i++ {
		d.decide(buyerKey, "BCDF-GHJK", "approve")
	}
	if rec := d.decide(buyerKey, "BCDF-GHJK", "approve"); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("decide over account limit = %d, want 429", rec.Code)
	}
}

func TestDeviceAuthStartRejectsBadClientName(t *testing.T) {
	d := newDeviceHarness(t, nil)
	for _, bad := range []string{"-x", "a b", "a/b", strings.Repeat("a", 65), "héllo", `x"y`} {
		rec := d.do("/v1/auth/device/start", "", "", "", `{"client_name":`+jsonString(bad)+`}`)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("client_name %q = %d, want 400", bad, rec.Code)
		}
	}
	if rec := d.do("/v1/auth/device/start", "", "", "", `not json`); rec.Code != http.StatusBadRequest {
		t.Fatalf("bad JSON = %d, want 400", rec.Code)
	}
	rec := httptest.NewRecorder()
	d.h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/auth/device/start", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET start = %d, want 405", rec.Code)
	}
}

func TestDeviceUserCodeShape(t *testing.T) {
	seen := map[byte]bool{}
	for i := 0; i < 2000; i++ {
		code, err := newDeviceUserCode()
		if err != nil {
			t.Fatal(err)
		}
		if len(code) != deviceUserCodeLen {
			t.Fatalf("code %q length", code)
		}
		norm, ok := normalizeDeviceUserCode(strings.ToLower(formatDeviceUserCode(code)))
		if !ok || norm != code {
			t.Fatalf("normalize(%q) = %q %v", code, norm, ok)
		}
		for j := 0; j < len(code); j++ {
			seen[code[j]] = true
		}
	}
	if len(seen) != len(deviceUserCodeAlphabet) {
		t.Fatalf("saw %d distinct characters, want all %d", len(seen), len(deviceUserCodeAlphabet))
	}
}

func openDeviceTestDB(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func TestDeviceAuthRestrictedKeyCannotApprove(t *testing.T) {
	d := newDeviceHarness(t, nil)
	buyerKey := createAccountAndKey(t, d.store, d.cfg, "acct_device")
	db := openDeviceTestDB(t, d.dbPath)
	for name, update := range map[string]string{
		"model allowlist": `UPDATE api_key_allowed_models SET allowed_models_json = '["some-model"]'`,
		"trust tier":      `UPDATE api_key_allowed_models SET allowed_models_json = '[]', default_trust_tier = 'tee'`,
	} {
		if _, err := db.Exec(update); err != nil {
			t.Fatal(err)
		}
		st := d.start("agent")
		rec := d.decide(buyerKey, st.UserCode, "approve")
		if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "device_approve_restricted_key") {
			t.Fatalf("%s: approve with restricted key = %d %s, want 403", name, rec.Code, rec.Body.String())
		}
		// Still pending; a restricted key may deny it.
		if rec := d.decide(buyerKey, st.UserCode, "deny"); rec.Code != http.StatusOK {
			t.Fatalf("%s: deny with restricted key = %d", name, rec.Code)
		}
	}
	if keys, _ := d.store.ListAPIKeys(context.Background(), "acct_device"); len(keys) != 1 {
		t.Fatalf("keys = %d, want only the restricted key", len(keys))
	}
}

func TestDeviceAuthRevokingApproverWithdrawsApproval(t *testing.T) {
	d := newDeviceHarness(t, nil)
	buyerKey, buyer := issueKeyForNewAccount(t, d, "acct_device")
	st := d.start("agent")
	if rec := d.decide(buyerKey, st.UserCode, "approve"); rec.Code != http.StatusOK {
		t.Fatalf("approve = %d", rec.Code)
	}
	if err := d.store.RevokeAPIKeyForAccount(context.Background(), "acct_device", buyer.KeyID, "test", "req-revoke"); err != nil {
		t.Fatal(err)
	}
	code, body := d.poll(st.DeviceCode)
	wantDeviceError(t, code, body, http.StatusBadRequest, "access_denied")
	if keys, _ := d.store.ListAPIKeys(context.Background(), "acct_device"); len(keys) != 1 {
		t.Fatalf("keys = %d, want only the revoked approver", len(keys))
	}
	// A revoked key cannot approve either.
	again := d.start("agent")
	if rec := d.decide(buyerKey, again.UserCode, "approve"); rec.Code != http.StatusUnauthorized && rec.Code != http.StatusForbidden {
		t.Fatalf("approve with revoked key = %d, want 401/403", rec.Code)
	}
}

func TestDeviceAuthActiveKeyCapAndLabel(t *testing.T) {
	d := newDeviceHarness(t, func(c *config.Config) { c.Features.DeviceAuth.MaxActiveKeysPerAccount = 2 })
	buyerKey := createAccountAndKey(t, d.store, d.cfg, "acct_device")
	first := d.start("claude-code")
	second := d.start("hermes")
	for _, st := range []deviceStartResponse{first, second} {
		if rec := d.decide(buyerKey, st.UserCode, "approve"); rec.Code != http.StatusOK {
			t.Fatalf("approve = %d %s", rec.Code, rec.Body.String())
		}
	}
	d.clock.advance(10 * time.Second)
	if code, body := d.poll(first.DeviceCode); code != http.StatusOK {
		t.Fatalf("first poll = %d %v", code, body)
	}
	// The account is now at its cap: the second approval mints nothing and
	// a new approval is refused up front.
	code, body := d.poll(second.DeviceCode)
	wantDeviceError(t, code, body, http.StatusBadRequest, "access_denied")
	third := d.start("agent")
	if rec := d.decide(buyerKey, third.UserCode, "approve"); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "too_many_api_keys") {
		t.Fatalf("approve at cap = %d %s, want 409", rec.Code, rec.Body.String())
	}

	// GET /v1/keys labels the device key with its client.
	req := httptest.NewRequest(http.MethodGet, "/v1/keys", nil)
	req.Header.Set("Authorization", "Bearer "+buyerKey)
	rec := httptest.NewRecorder()
	d.h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || strings.Count(rec.Body.String(), `"label":"claude-code"`) != 1 {
		t.Fatalf("GET /v1/keys = %d %s, want one key labelled claude-code", rec.Code, rec.Body.String())
	}
}

func TestDeviceAuthStartLimitGroupsIPv6By64(t *testing.T) {
	d := newDeviceHarness(t, func(c *config.Config) { c.Features.DeviceAuth.StartPerIPPerMinute = 2 })
	for i, ip := range []string{"2001:db8:1:2::1", "2001:db8:1:2::2"} {
		if rec := d.do("/v1/auth/device/start", "", ip, "", `{}`); rec.Code != http.StatusOK {
			t.Fatalf("start %d = %d", i, rec.Code)
		}
	}
	if rec := d.do("/v1/auth/device/start", "", "2001:db8:1:2::3", "", `{}`); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("third start from one /64 = %d, want 429", rec.Code)
	}
	if rec := d.do("/v1/auth/device/start", "", "2001:db8:1:3::1", "", `{}`); rec.Code != http.StatusOK {
		t.Fatalf("start from another /64 = %d, want 200", rec.Code)
	}
}

func issueKeyForNewAccount(t *testing.T, d *deviceHarness, accountID string) (string, storage.APIKey) {
	t.Helper()
	if err := d.store.CreateAccount(context.Background(), storage.Account{
		AccountID: accountID, Status: "active", QuotaClass: "default", ConcurrencyClass: "default", CreatedAt: fixedNow(),
	}); err != nil {
		t.Fatal(err)
	}
	return issueKey(t, d.store, d.cfg, accountID)
}

func TestDeviceAuthBudgetedKeyCannotApproveAndFailsClosed(t *testing.T) {
	d := newDeviceHarness(t, nil)
	buyerKey, buyer := issueKeyForNewAccount(t, d, "acct_device")
	st := d.start("agent")

	d.budgetMu.Lock()
	d.budgetsDown = true
	d.budgetMu.Unlock()
	if rec := d.decide(buyerKey, st.UserCode, "approve"); rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "key_budgets_unavailable") {
		t.Fatalf("approve with budgets unavailable = %d %s, want 503", rec.Code, rec.Body.String())
	}

	d.budgetMu.Lock()
	d.budgetsDown = false
	d.budgets[buyer.KeyID] = 500
	d.budgetMu.Unlock()
	if rec := d.decide(buyerKey, st.UserCode, "approve"); rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "device_approve_restricted_key") {
		t.Fatalf("approve with budgeted key = %d %s, want 403", rec.Code, rec.Body.String())
	}

	d.budgetMu.Lock()
	delete(d.budgets, buyer.KeyID)
	d.budgetMu.Unlock()
	if rec := d.decide(buyerKey, st.UserCode, "approve"); rec.Code != http.StatusOK {
		t.Fatalf("approve with unrestricted key = %d %s", rec.Code, rec.Body.String())
	}
}

func TestDeviceAuthLiveCapPerSubnet(t *testing.T) {
	d := newDeviceHarness(t, func(c *config.Config) {
		c.Features.DeviceAuth.MaxLivePerSubnet = 2
		c.Features.DeviceAuth.StartPerSubnetPerMinute = 100
	})
	for i, ip := range []string{"198.51.100.1", "198.51.100.2"} {
		if rec := d.do("/v1/auth/device/start", "", ip, "", `{}`); rec.Code != http.StatusOK {
			t.Fatalf("start %d = %d", i, rec.Code)
		}
	}
	// A third live code from the same /24 is refused even from a fresh IP
	// and after the per-minute window.
	d.clock.advance(2 * time.Minute)
	rec := d.do("/v1/auth/device/start", "", "198.51.100.3", "", `{}`)
	if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") == "" {
		t.Fatalf("third live start from one /24 = %d, want 429", rec.Code)
	}
	if rec := d.do("/v1/auth/device/start", "", "203.0.113.1", "", `{}`); rec.Code != http.StatusOK {
		t.Fatalf("start from another /24 = %d, want 200", rec.Code)
	}
	d.clock.advance(deviceAuthTTL)
	if rec := d.do("/v1/auth/device/start", "", "198.51.100.3", "", `{}`); rec.Code != http.StatusOK {
		t.Fatalf("start after the /24's codes expired = %d, want 200", rec.Code)
	}
}

func TestDeviceAuthApproverRestrictedAfterApprovalGetsNoKey(t *testing.T) {
	d := newDeviceHarness(t, nil)
	buyerKey := createAccountAndKey(t, d.store, d.cfg, "acct_device")
	st := d.start("agent")
	if rec := d.decide(buyerKey, st.UserCode, "approve"); rec.Code != http.StatusOK {
		t.Fatalf("approve = %d", rec.Code)
	}
	db := openDeviceTestDB(t, d.dbPath)
	if _, err := db.Exec(`UPDATE api_key_allowed_models SET allowed_models_json = '["some-model"]'`); err != nil {
		t.Fatal(err)
	}
	code, body := d.poll(st.DeviceCode)
	wantDeviceError(t, code, body, http.StatusBadRequest, "access_denied")
	if keys, _ := d.store.ListAPIKeys(context.Background(), "acct_device"); len(keys) != 1 {
		t.Fatalf("keys = %d, want only the approver", len(keys))
	}
}

func TestDeviceAuthDeniedThenExpiredAndSlowDownGrace(t *testing.T) {
	d := newDeviceHarness(t, nil)
	buyerKey := createAccountAndKey(t, d.store, d.cfg, "acct_device")
	denied := d.start("agent")
	if rec := d.decide(buyerKey, denied.UserCode, "deny"); rec.Code != http.StatusOK {
		t.Fatalf("deny = %d", rec.Code)
	}
	d.clock.advance(deviceAuthTTL)
	code, body := d.poll(denied.DeviceCode)
	wantDeviceError(t, code, body, http.StatusBadRequest, "expired_token")

	// A poll up to one second early is not slow_down; more than that is.
	st := d.start("agent")
	code, body = d.poll(st.DeviceCode)
	wantDeviceError(t, code, body, http.StatusBadRequest, "authorization_pending")
	d.clock.advance(4 * time.Second)
	code, body = d.poll(st.DeviceCode)
	wantDeviceError(t, code, body, http.StatusBadRequest, "authorization_pending")
	d.clock.advance(3900 * time.Millisecond)
	code, body = d.poll(st.DeviceCode)
	wantDeviceError(t, code, body, http.StatusBadRequest, "slow_down")
}

func TestDeviceAuthBudgetAddedAfterApprovalWithdrawsIt(t *testing.T) {
	d := newDeviceHarness(t, nil)
	buyerKey, buyer := issueKeyForNewAccount(t, d, "acct_device")
	st := d.start("agent")
	if rec := d.decide(buyerKey, st.UserCode, "approve"); rec.Code != http.StatusOK {
		t.Fatalf("approve = %d", rec.Code)
	}
	// Budgets unreadable at collection: nothing is minted, the client keeps
	// polling, and the authorization survives.
	d.budgetMu.Lock()
	d.budgetsDown = true
	d.budgetMu.Unlock()
	code, body := d.poll(st.DeviceCode)
	wantDeviceError(t, code, body, http.StatusBadRequest, "authorization_pending")

	d.budgetMu.Lock()
	d.budgetsDown = false
	d.budgets[buyer.KeyID] = 500
	d.budgetMu.Unlock()
	d.clock.advance(10 * time.Second)
	code, body = d.poll(st.DeviceCode)
	wantDeviceError(t, code, body, http.StatusBadRequest, "access_denied")
	code, body = d.poll(st.DeviceCode)
	wantDeviceError(t, code, body, http.StatusBadRequest, "invalid_grant")
	if keys, _ := d.store.ListAPIKeys(context.Background(), "acct_device"); len(keys) != 1 {
		t.Fatalf("keys = %d, want only the approver", len(keys))
	}
}

func TestDeviceAuthWrongCodesLockOut(t *testing.T) {
	d := newDeviceHarness(t, func(c *config.Config) { c.Features.DeviceAuth.DecidePerAccountPerMinute = 1000 })
	buyerKey := createAccountAndKey(t, d.store, d.cfg, "acct_device")
	st := d.start("agent")
	for i := 0; i < deviceFailedCodeLimit; i++ {
		if rec := d.decide(buyerKey, "BCDF-GHJK", "approve"); rec.Code != http.StatusNotFound {
			t.Fatalf("wrong code %d = %d, want 404", i, rec.Code)
		}
	}
	// Even the right code is refused while locked out, for lookup too.
	rec := d.decide(buyerKey, st.UserCode, "approve")
	if rec.Code != http.StatusTooManyRequests || !strings.Contains(rec.Body.String(), "device_code_attempts_exceeded") || rec.Header().Get("Retry-After") == "" {
		t.Fatalf("approve while locked out = %d %s", rec.Code, rec.Body.String())
	}
	if rec := d.do("/v1/auth/device/lookup", buyerKey, "", "", `{"user_code":`+jsonString(st.UserCode)+`}`); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("lookup while locked out = %d, want 429", rec.Code)
	}
	// Another account behind the same address is not locked out by one
	// account's failures, until the address itself reaches its higher limit
	// with well-formed codes (malformed ones count against the account only).
	otherKey := createAccountAndKey(t, d.store, d.cfg, "acct_other")
	if rec := d.do("/v1/auth/device/lookup", otherKey, "", "", `{"user_code":`+jsonString(st.UserCode)+`}`); rec.Code != http.StatusOK {
		t.Fatalf("other account from the same client = %d, want 200", rec.Code)
	}
	for i := 0; i < deviceFailedCodeIPLimit-deviceFailedCodeLimit; i++ {
		acct := "acct_ip_" + strconv.Itoa(i/9)
		if i%9 == 0 {
			createAccountAndKey(t, d.store, d.cfg, acct)
		}
	}
	for i := 0; i < deviceFailedCodeIPLimit-deviceFailedCodeLimit; i++ {
		k, _ := issueKey(t, d.store, d.cfg, "acct_ip_"+strconv.Itoa(i/9))
		if rec := d.decide(k, "BCDF-GHJK", "deny"); rec.Code != http.StatusNotFound {
			t.Fatalf("filler wrong code %d = %d", i, rec.Code)
		}
	}
	if rec := d.decide(otherKey, st.UserCode, "deny"); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("other account after the address reached its limit = %d, want 429", rec.Code)
	}
	d.clock.advance(deviceFailedCodeWindow)
	if rec := d.decide(buyerKey, st.UserCode, "deny"); rec.Code != http.StatusNotFound {
		// The code expired during the lockout; the lockout itself is over.
		t.Fatalf("after the window = %d, want 404 (code expired)", rec.Code)
	}
}

func TestDeviceAuthPollsPerCodeAnsweredFromMemory(t *testing.T) {
	d := newDeviceHarness(t, func(c *config.Config) { c.Features.DeviceAuth.PollPerIPPerMinute = 1000 })
	st := d.start("agent")
	db := openDeviceTestDB(t, d.dbPath)
	lastPolled := func() string {
		var v string
		if err := db.QueryRow(`SELECT last_polled_at FROM device_authorizations`).Scan(&v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	for i := 0; i < devicePollsPerCodePerMinute; i++ {
		d.poll(st.DeviceCode)
		d.clock.advance(time.Millisecond)
	}
	before := lastPolled()
	code, body := d.poll(st.DeviceCode)
	wantDeviceError(t, code, body, http.StatusBadRequest, "slow_down")
	if after := lastPolled(); after != before {
		t.Fatalf("over-limit poll wrote the row: last_polled_at %s -> %s", before, after)
	}
}

func TestDeviceAuthRefIntentAndAccountStatus(t *testing.T) {
	var plansStatus atomic.Int32
	var plansBody atomic.Value
	plansStatus.Store(http.StatusOK)
	plansBody.Store(`{"active":false,"paid_credits":0,"unlimited":{"active":false}}`)

	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		jsonHeader := http.Header{"Content-Type": []string{"application/json"}}
		switch {
		case r.URL.Path == "/internal/prepaid/key-budgets" && r.Method == http.MethodGet:
			return responseWithBody(http.StatusOK, jsonHeader, `{"data":[]}`), nil
		case r.URL.Path == "/internal/plans/me" && r.Method == http.MethodGet:
			if got := r.Header.Get(affiliateAccountHeader); got != "acct_dev_status" {
				t.Errorf("/internal/plans/me %s = %q, want %q", affiliateAccountHeader, got, "acct_dev_status")
			}
			if got := r.Header.Get("Authorization"); got == "" {
				t.Errorf("/internal/plans/me missing Authorization header")
			}
			return responseWithBody(int(plansStatus.Load()), jsonHeader, plansBody.Load().(string)), nil
		default:
			return responseWithBody(http.StatusNotFound, jsonHeader, `{}`), nil
		}
	})}
	clock := newDeviceTestClock()
	h, store, _, cfg := newTestHarnessConfig(t, nil, func(c *config.Config) {
		c.Features.DeviceAuth.Enabled = true
	}, WithNow(clock.now), WithHTTPClient(client))
	d := &deviceHarness{t: t, h: h, store: store, cfg: cfg, clock: clock}

	// Valid ref + intent appear in verification_uri_complete while verification_uri stays unchanged.
	rec := d.do("/v1/auth/device/start", "", "198.51.100.1", "", `{"client_name":"bot","ref":"Bot_Co","intent":"UNLIMITED"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("start valid ref/intent = %d %s", rec.Code, rec.Body.String())
	}
	var st deviceStartResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &st); err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(st.VerificationURIComplete)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(st.VerificationURI, "ref=") || strings.Contains(st.VerificationURI, "intent=") {
		t.Fatalf("verification_uri must stay unchanged: %q", st.VerificationURI)
	}
	if u.Query().Get("ref") != "bot_co" || u.Query().Get("intent") != "unlimited" {
		t.Fatalf("unexpected complete URI query: %s", st.VerificationURIComplete)
	}

	// Reserved/malformed ref and invalid intent are silently omitted without failing /start.
	for _, tc := range []struct {
		ref, intent string
	}{
		{"admin", "bad"},
		{"a", "payg"},
		{"bad--slug", "plans"},
		{"ok-slug", "enterprise"},
	} {
		r := d.do("/v1/auth/device/start", "", "198.51.100.2", "", `{"client_name":"bot","ref":`+jsonString(tc.ref)+`,"intent":`+jsonString(tc.intent)+`}`)
		if r.Code != http.StatusOK {
			t.Fatalf("start(%q,%q) = %d %s", tc.ref, tc.intent, r.Code, r.Body.String())
		}
		var out deviceStartResponse
		if err := json.Unmarshal(r.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		parsed, err := url.Parse(out.VerificationURIComplete)
		if err != nil {
			t.Fatal(err)
		}
		if tc.ref == "ok-slug" && parsed.Query().Get("ref") != "ok-slug" {
			t.Fatalf("expected valid ref kept: %s", out.VerificationURIComplete)
		}
		if tc.ref != "ok-slug" && parsed.Query().Has("ref") {
			t.Fatalf("expected invalid/reserved ref omitted: %s", out.VerificationURIComplete)
		}
		if tc.intent == "payg" || tc.intent == "plans" {
			if parsed.Query().Get("intent") != tc.intent {
				t.Fatalf("expected valid intent %q kept: %s", tc.intent, out.VerificationURIComplete)
			}
		} else if parsed.Query().Has("intent") {
			t.Fatalf("expected invalid intent omitted: %s", out.VerificationURIComplete)
		}
	}

	// Poll returns non-PII account_status for zero-available (even with lifetime paid_credits), funded, and omits on upstream failure.
	buyerKey := createAccountAndKey(t, store, cfg, "acct_dev_status")
	// 1. Spent-to-zero state (lifetime paid_credits > 0 but available_credits == 0).
	plansBody.Store(`{"active":false,"paid_credits":9000000,"available_credits":0,"uncommitted_deposit_credits":0,"unlimited":{"active":false}}`)
	rec = d.decide(buyerKey, st.UserCode, "approve")
	if rec.Code != http.StatusOK {
		t.Fatalf("approve = %d %s", rec.Code, rec.Body.String())
	}
	code, body := d.poll(st.DeviceCode)
	if code != http.StatusOK {
		t.Fatalf("poll zero = %d %v", code, body)
	}
	as, ok := body["account_status"].(map[string]any)
	if !ok || as["funded"] != false || as["plan_tier"] != "" || as["unlimited_active"] != false {
		t.Fatalf("unexpected zero account_status: %#v", body["account_status"])
	}

	// 2. Funded plan + unlimited state.
	plansBody.Store(`{"active":true,"paid_credits":9000000,"available_credits":500000,"uncommitted_deposit_credits":0,"subscription":{"tier":"starter"},"unlimited":{"active":true}}`)
	st2 := d.start("bot2")
	if rec := d.decide(buyerKey, st2.UserCode, "approve"); rec.Code != http.StatusOK {
		t.Fatalf("approve 2 = %d %s", rec.Code, rec.Body.String())
	}
	code, body = d.poll(st2.DeviceCode)
	if code != http.StatusOK {
		t.Fatalf("poll funded = %d %v", code, body)
	}
	as, ok = body["account_status"].(map[string]any)
	if !ok || as["funded"] != true || as["plan_tier"] != "starter" || as["unlimited_active"] != true {
		t.Fatalf("unexpected funded account_status: %#v", body["account_status"])
	}

	// 3. Coordinator failure must never block key delivery.
	plansStatus.Store(http.StatusInternalServerError)
	st3 := d.start("bot3")
	if rec := d.decide(buyerKey, st3.UserCode, "approve"); rec.Code != http.StatusOK {
		t.Fatalf("approve 3 = %d %s", rec.Code, rec.Body.String())
	}
	code, body = d.poll(st3.DeviceCode)
	if code != http.StatusOK || body["api_key"] == "" {
		t.Fatalf("poll on coordinator error failed: %d %v", code, body)
	}
	if _, present := body["account_status"]; present {
		t.Fatalf("expected account_status omitted on upstream error, got %#v", body["account_status"])
	}
}

func TestDeviceRefGrammarMatchesCoordinatorAuthority(t *testing.T) {
	// Parse coordinator/internal/billing/affiliate.go directly across the
	// monorepo module boundary so ADR-002 single-owner parity is enforced
	// without duplicating a fixture or skipping the check.
	const affiliatePath = "../../../coordinator/internal/billing/affiliate.go"
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, affiliatePath, nil, 0)
	if err != nil {
		t.Fatalf("parse %s: %v", affiliatePath, err)
	}

	var coordPattern string
	coordReserved := map[string]bool{}
	var foundPattern, foundReserved, foundNormFunc bool
	var foundDoubleDash, foundDoubleUnderscore bool

	for _, decl := range file.Decls {
		switch d := decl.(type) {
		case *ast.GenDecl:
			if d.Tok != token.VAR {
				continue
			}
			for _, spec := range d.Specs {
				vs, ok := spec.(*ast.ValueSpec)
				if !ok || len(vs.Names) != 1 || len(vs.Values) != 1 {
					continue
				}
				switch vs.Names[0].Name {
				case "referralCodePattern":
					call, ok := vs.Values[0].(*ast.CallExpr)
					if !ok || len(call.Args) != 1 {
						t.Fatalf("referralCodePattern must be regexp.MustCompile(literal)")
					}
					lit, ok := call.Args[0].(*ast.BasicLit)
					if !ok || lit.Kind != token.STRING {
						t.Fatalf("referralCodePattern argument must be a string literal")
					}
					val, err := strconv.Unquote(lit.Value)
					if err != nil {
						t.Fatalf("unquote referralCodePattern: %v", err)
					}
					coordPattern = val
					foundPattern = true
				case "reservedReferralSlugs":
					cl, ok := vs.Values[0].(*ast.CompositeLit)
					if !ok {
						t.Fatalf("reservedReferralSlugs must be a composite map literal")
					}
					for _, elt := range cl.Elts {
						kv, ok := elt.(*ast.KeyValueExpr)
						if !ok {
							t.Fatalf("reservedReferralSlugs element must be key:value")
						}
						kLit, ok := kv.Key.(*ast.BasicLit)
						if !ok || kLit.Kind != token.STRING {
							t.Fatalf("reservedReferralSlugs key must be a string literal")
						}
						key, err := strconv.Unquote(kLit.Value)
						if err != nil {
							t.Fatalf("unquote reservedReferralSlugs key: %v", err)
						}
						id, ok := kv.Value.(*ast.Ident)
						if !ok || id.Name != "true" {
							t.Fatalf("reservedReferralSlugs[%q] must be true", key)
						}
						coordReserved[key] = true
					}
					foundReserved = true
				}
			}
		case *ast.FuncDecl:
			if d.Name.Name != "NormalizeReferralCode" {
				continue
			}
			foundNormFunc = true
			ast.Inspect(d.Body, func(n ast.Node) bool {
				lit, ok := n.(*ast.BasicLit)
				if !ok || lit.Kind != token.STRING {
					return true
				}
				val, err := strconv.Unquote(lit.Value)
				if err != nil {
					return true
				}
				if val == "--" {
					foundDoubleDash = true
				}
				if val == "__" {
					foundDoubleUnderscore = true
				}
				return true
			})
		}
	}

	if !foundPattern {
		t.Fatalf("referralCodePattern not found in %s", affiliatePath)
	}
	if deviceRefPattern.String() != coordPattern {
		t.Fatalf("deviceRefPattern %q != coordinator referralCodePattern %q", deviceRefPattern.String(), coordPattern)
	}
	if !foundReserved {
		t.Fatalf("reservedReferralSlugs not found in %s", affiliatePath)
	}
	var missing, extra []string
	for slug := range coordReserved {
		if !deviceReservedRefSlugs[slug] {
			missing = append(missing, slug)
		}
	}
	for slug := range deviceReservedRefSlugs {
		if !coordReserved[slug] {
			extra = append(extra, slug)
		}
	}
	sort.Strings(missing)
	sort.Strings(extra)
	if len(missing) > 0 || len(extra) > 0 {
		t.Fatalf("deviceReservedRefSlugs drift vs coordinator: missing=%v extra=%v", missing, extra)
	}
	if !foundNormFunc || !foundDoubleDash || !foundDoubleUnderscore {
		t.Fatalf("NormalizeReferralCode separator check mismatch: func=%v dash=%v underscore=%v", foundNormFunc, foundDoubleDash, foundDoubleUnderscore)
	}
}

func TestDeviceAuthConcurrentPollsCallPlansMeAtMostOnce(t *testing.T) {
	var plansCalls atomic.Int32
	var budgetMu sync.Mutex
	budgets := map[string]int64{}

	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		jsonHeader := http.Header{"Content-Type": []string{"application/json"}}
		switch {
		case r.URL.Path == "/internal/prepaid/key-budgets" && r.Method == http.MethodGet:
			budgetMu.Lock()
			data := make([]map[string]any, 0, len(budgets))
			for id, capCredits := range budgets {
				data = append(data, map[string]any{"key_id": id, "budget_credits": capCredits, "spent_credits": 0})
			}
			budgetMu.Unlock()
			raw, _ := json.Marshal(map[string]any{"data": data})
			return responseWithBody(http.StatusOK, jsonHeader, string(raw)), nil
		case r.URL.Path == "/internal/plans/me" && r.Method == http.MethodGet:
			plansCalls.Add(1)
			time.Sleep(10 * time.Millisecond)
			return responseWithBody(http.StatusOK, jsonHeader, `{"active":true,"paid_credits":9000000,"available_credits":500000,"uncommitted_deposit_credits":0,"subscription":{"tier":"starter"},"unlimited":{"active":true}}`), nil
		default:
			return responseWithBody(http.StatusNotFound, jsonHeader, `{}`), nil
		}
	})}
	clock := newDeviceTestClock()
	h, store, _, cfg := newTestHarnessConfig(t, nil, func(c *config.Config) {
		c.Features.DeviceAuth.Enabled = true
	}, WithNow(clock.now), WithHTTPClient(client))
	d := &deviceHarness{t: t, h: h, store: store, cfg: cfg, clock: clock}

	buyerKey, buyer := issueKeyForNewAccount(t, d, "acct_dev_conc")
	st := d.start("bot-conc")
	if rec := d.decide(buyerKey, st.UserCode, "approve"); rec.Code != http.StatusOK {
		t.Fatalf("approve = %d %s", rec.Code, rec.Body.String())
	}

	const workers = 8
	start := make(chan struct{})
	var wg sync.WaitGroup
	var wins atomic.Int32
	var gotStatus atomic.Bool
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			code, body := d.poll(st.DeviceCode)
			if code == http.StatusOK {
				wins.Add(1)
				if body["api_key"] != "" && body["account_status"] != nil {
					gotStatus.Store(true)
				}
			}
		}()
	}
	close(start)
	wg.Wait()

	if wins.Load() != 1 {
		t.Fatalf("wins = %d, want 1", wins.Load())
	}
	if !gotStatus.Load() {
		t.Fatalf("winning poll missing api_key or account_status")
	}
	if calls := plansCalls.Load(); calls != 1 {
		t.Fatalf("plans/me calls = %d, want 1", calls)
	}

	// A withdrawn approval must issue zero /internal/plans/me calls.
	st2 := d.start("bot-withdrawn")
	if rec := d.decide(buyerKey, st2.UserCode, "approve"); rec.Code != http.StatusOK {
		t.Fatalf("approve 2 = %d %s", rec.Code, rec.Body.String())
	}
	budgetMu.Lock()
	budgets[buyer.KeyID] = 500
	budgetMu.Unlock()
	code, body := d.poll(st2.DeviceCode)
	wantDeviceError(t, code, body, http.StatusBadRequest, "access_denied")
	if calls := plansCalls.Load(); calls != 1 {
		t.Fatalf("plans/me calls after withdrawn approval = %d, want 1", calls)
	}
}

func TestDeviceAccountStatusMatchesCoordinatorPlansMeContract(t *testing.T) {
	// Parse coordinator's authoritative /internal/plans/me handler and response
	// structs directly across the monorepo module boundary so field names,
	// route prefix, and account identity header cannot drift silently.
	parseConstStrings := func(path string) map[string]string {
		t.Helper()
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", path, err)
		}
		out := map[string]string{}
		for _, decl := range file.Decls {
			gd, ok := decl.(*ast.GenDecl)
			if !ok || gd.Tok != token.CONST {
				continue
			}
			for _, spec := range gd.Specs {
				vs, ok := spec.(*ast.ValueSpec)
				if !ok || len(vs.Names) != 1 || len(vs.Values) != 1 {
					continue
				}
				lit, ok := vs.Values[0].(*ast.BasicLit)
				if !ok || lit.Kind != token.STRING {
					continue
				}
				val, err := strconv.Unquote(lit.Value)
				if err != nil {
					t.Fatalf("unquote const %s in %s: %v", vs.Names[0].Name, path, err)
				}
				out[vs.Names[0].Name] = val
			}
		}
		return out
	}

	parseStructJSONTags := func(path, structName string) map[string]bool {
		t.Helper()
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", path, err)
		}
		for _, decl := range file.Decls {
			gd, ok := decl.(*ast.GenDecl)
			if !ok || gd.Tok != token.TYPE {
				continue
			}
			for _, spec := range gd.Specs {
				ts, ok := spec.(*ast.TypeSpec)
				if !ok || ts.Name.Name != structName {
					continue
				}
				st, ok := ts.Type.(*ast.StructType)
				if !ok {
					t.Fatalf("%s in %s is not a struct", structName, path)
				}
				tags := map[string]bool{}
				for _, field := range st.Fields.List {
					if field.Tag == nil {
						continue
					}
					rawTag, err := strconv.Unquote(field.Tag.Value)
					if err != nil {
						t.Fatalf("unquote tag in %s.%s: %v", structName, path, err)
					}
					jsonTag := reflect.StructTag(rawTag).Get("json")
					if jsonTag == "" || jsonTag == "-" {
						continue
					}
					name, _, _ := strings.Cut(jsonTag, ",")
					if name != "" {
						tags[name] = true
					}
				}
				return tags
			}
		}
		t.Fatalf("struct %s not found in %s", structName, path)
		return nil
	}

	consts := parseConstStrings("../../../coordinator/internal/plansapi/handler.go")
	if got := consts["PlansPrefix"]; got != plansUpstreamPrefix {
		t.Fatalf("coordinator PlansPrefix %q != gateway plansUpstreamPrefix %q", got, plansUpstreamPrefix)
	}
	if got := consts["AccountIDHeader"]; got != affiliateAccountHeader {
		t.Fatalf("coordinator AccountIDHeader %q != gateway affiliateAccountHeader %q", got, affiliateAccountHeader)
	}

	summaryTags := parseStructJSONTags("../../../coordinator/internal/billing/plans.go", "PlanAccountSummary")
	for _, want := range []string{"active", "available_credits", "uncommitted_deposit_credits", "subscription", "unlimited"} {
		if !summaryTags[want] {
			t.Fatalf("PlanAccountSummary missing json tag %q", want)
		}
	}

	subTags := parseStructJSONTags("../../../coordinator/internal/billing/plans.go", "PlanSubscription")
	if !subTags["tier"] {
		t.Fatalf("PlanSubscription missing json tag %q", "tier")
	}

	unlimTags := parseStructJSONTags("../../../coordinator/internal/billing/unlimited_plan.go", "UnlimitedStatus")
	if !unlimTags["active"] {
		t.Fatalf("UnlimitedStatus missing json tag %q", "active")
	}
}
