package router

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/storage"
)

const (
	testGrantTok    = "grant-token-0123456789abcdef0123456789"
	testApproverTok = "approver-token-0123456789abcdef0123456"
	testAdminOpTok  = "admin-op-token-0123456789abcdef0123456"
)

func TestSupportGrantsAuthValidationAndProxy(t *testing.T) {
	var seenPaths []string
	var seenBodies []string
	var seenAuths []string
	var upstreamStatus int = http.StatusOK
	var upstreamBody string = `{"account_id":"acct_1","grant_id":42,"replayed":false}`

	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if strings.HasPrefix(r.URL.Path, "/internal/plans/support-grants/") {
			b, _ := io.ReadAll(r.Body)
			seenPaths = append(seenPaths, r.URL.Path)
			seenBodies = append(seenBodies, string(b))
			seenAuths = append(seenAuths, r.Header.Get("Authorization"))
			return &http.Response{
				StatusCode: upstreamStatus,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(upstreamBody)),
			}, nil
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"data":[]}`)),
		}, nil
	})}

	// Unset grant token fails closed 401.
	hUnset, _, _, _ := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
		c.Support.AgentToken = hardeningAgentTok
		c.Support.ApproverToken = testApproverTok
		c.Admin.OperatorKey = testAdminOpTok
		c.Support.GrantToken = ""
	}, WithHTTPClient(client))
	reqUnset := httptest.NewRequest(http.MethodPost, adminSupportCreditGrantPath, strings.NewReader(`{"account_id":"acct_1","amount_usd":5,"note":"n","idempotency_key":"k1"}`))
	reqUnset.Header.Set("Authorization", "Bearer "+testAdminOpTok)
	recUnset := httptest.NewRecorder()
	hUnset.ServeHTTP(recUnset, reqUnset)
	if recUnset.Code != http.StatusUnauthorized {
		t.Fatalf("unset grant token = %d %s", recUnset.Code, recUnset.Body.String())
	}

	var nowNanos = fixedNow().UnixNano()
	h, _, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
		c.Support.AgentToken = hardeningAgentTok
		c.Support.ApproverToken = testApproverTok
		c.Admin.OperatorKey = testAdminOpTok
		c.Support.GrantToken = testGrantTok
	}, WithHTTPClient(client), WithNow(func() time.Time { return time.Unix(0, nowNanos).UTC() }))

	do := func(method, path, tok, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, bytes.NewBufferString(body))
		if tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	validCredit := `{"account_id":"acct_1","amount_usd":25,"note":"outage","idempotency_key":"tgop:abc"}`
	// Other credentials are strictly rejected.
	for _, badTok := range []string{"", hardeningAgentTok, testApproverTok, testAdminOpTok, cfg.Coordinator.OperatorKey} {
		if rec := do(http.MethodPost, adminSupportCreditGrantPath, badTok, validCredit); rec.Code != http.StatusUnauthorized {
			t.Fatalf("expected 401 for wrong token, got %d %s", rec.Code, rec.Body.String())
		}
	}

	// Bad inputs fail before hitting Coordinator.
	if rec := do(http.MethodPost, adminSupportCreditGrantPath, testGrantTok, `{"account_id":"acct_1","amount_usd":26,"note":"x","idempotency_key":"k"}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("$26 = %d %s", rec.Code, rec.Body.String())
	}
	if rec := do(http.MethodPost, adminSupportCreditGrantPath, testGrantTok, `{"account_id":"acct_1","amount_usd":0,"note":"x","idempotency_key":"k"}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("$0 = %d %s", rec.Code, rec.Body.String())
	}
	if rec := do(http.MethodPost, adminSupportCreditGrantPath, testGrantTok, `{"account_id":"acct_1","amount_usd":5,"note":"x","idempotency_key":"k","extra":true}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown field = %d %s", rec.Code, rec.Body.String())
	}
	if len(seenPaths) != 0 {
		t.Fatalf("expected no upstream calls for invalid inputs, got %v", seenPaths)
	}

	// Valid credit and unlimited calls forward cleanly.
	rec1 := do(http.MethodPost, adminSupportCreditGrantPath, testGrantTok, validCredit)
	if rec1.Code != http.StatusOK || rec1.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("credit = %d cc=%q %s", rec1.Code, rec1.Header().Get("Cache-Control"), rec1.Body.String())
	}
	validUnlim := `{"account_id":"acct_1","note":"vip","idempotency_key":"tgop:def"}`
	rec2 := do(http.MethodPost, adminSupportUnlimitedGrantPath, testGrantTok, validUnlim)
	if rec2.Code != http.StatusOK {
		t.Fatalf("unlimited = %d %s", rec2.Code, rec2.Body.String())
	}
	if len(seenPaths) != 2 || seenPaths[0] != internalSupportCreditGrantPath || seenPaths[1] != internalSupportUnlimitedGrantPath {
		t.Fatalf("seenPaths = %v", seenPaths)
	}
	wantUpstreamAuth := "Bearer " + cfg.Coordinator.UpstreamCoordinatorBearer()
	if seenAuths[0] != wantUpstreamAuth || seenAuths[0] == "Bearer "+testGrantTok {
		t.Fatalf("expected upstream Authorization to use coordinator bearer, got %q", seenAuths[0])
	}
	var forwarded map[string]any
	if err := json.Unmarshal([]byte(seenBodies[0]), &forwarded); err != nil || forwarded["amount_usd"] != float64(25) {
		t.Fatalf("forwarded = %s err=%v", seenBodies[0], err)
	}

	// Advance past the 1-minute limiter window to verify upstream 429 passthrough and 500 masking.
	nowNanos += int64(2 * time.Minute)
	upstreamStatus = http.StatusTooManyRequests
	upstreamBody = `{"error":{"type":"rate_limit_error","code":"daily_limit_exceeded","message":"Daily limit"}}`
	rec3 := do(http.MethodPost, adminSupportCreditGrantPath, testGrantTok, validCredit)
	if rec3.Code != http.StatusTooManyRequests || !strings.Contains(rec3.Body.String(), "daily_limit_exceeded") {
		t.Fatalf("upstream 429 = %d %s", rec3.Code, rec3.Body.String())
	}
	for _, unexpected := range []int{http.StatusUnauthorized, http.StatusInternalServerError, http.StatusBadGateway, http.StatusGatewayTimeout} {
		upstreamStatus = unexpected
		upstreamBody = `{"error":{"message":"internal detail"}}`
		recU := do(http.MethodPost, adminSupportCreditGrantPath, testGrantTok, validCredit)
		if recU.Code != http.StatusBadGateway || strings.Contains(recU.Body.String(), "internal detail") {
			t.Fatalf("unexpected status %d = %d %s", unexpected, recU.Code, recU.Body.String())
		}
	}

	// Exhaust 5/min global gateway rate limit in a fresh minute.
	nowNanos += int64(2 * time.Minute)
	upstreamStatus = http.StatusOK
	upstreamBody = `{"account_id":"acct_1","grant_id":43,"replayed":false}`
	for i := 0; i < supportGrantLimitRPM; i++ {
		if rec := do(http.MethodPost, adminSupportCreditGrantPath, testGrantTok, validCredit); rec.Code != http.StatusOK {
			t.Fatalf("req %d before limit = %d %s", i, rec.Code, rec.Body.String())
		}
	}
	recRL := do(http.MethodPost, adminSupportCreditGrantPath, testGrantTok, validCredit)
	if recRL.Code != http.StatusTooManyRequests || recRL.Header().Get("Retry-After") == "" {
		t.Fatalf("rate limit = %d retry=%q %s", recRL.Code, recRL.Header().Get("Retry-After"), recRL.Body.String())
	}
}

func TestSupportGrantsEmailLookup(t *testing.T) {
	var nowNanos = fixedNow().UnixNano()
	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
		c.Support.AgentToken = hardeningAgentTok
		c.Support.ApproverToken = testApproverTok
		c.Admin.OperatorKey = testAdminOpTok
		c.Support.GrantToken = testGrantTok
	}, WithNow(func() time.Time { return time.Unix(0, nowNanos).UTC() }))

	now := fixedNow().UTC()
	if err := store.CreateSignupAccount(t.Context(),
		storage.Account{AccountID: "acct_old", Status: "active", QuotaClass: "default", ConcurrencyClass: "default", CreatedAt: now},
		storage.AccountIdentity{AccountID: "acct_old", Provider: "google", ProviderUserID: "g-1", Email: "User@Example.com", CreatedAt: now},
		storage.SignupEvent{EventID: "signup_old", AccountID: "acct_old", ClientIP: "203.0.113.10", Provider: "google", CreatedAt: now}); err != nil {
		t.Fatalf("create old account: %v", err)
	}
	if err := store.CreateSignupAccount(t.Context(),
		storage.Account{AccountID: "acct_new", Status: "active", QuotaClass: "default", ConcurrencyClass: "default", CreatedAt: now.Add(time.Minute)},
		storage.AccountIdentity{AccountID: "acct_new", Provider: "github", ProviderUserID: "gh-1", Email: "user@example.com", CreatedAt: now.Add(time.Minute)},
		storage.SignupEvent{EventID: "signup_new", AccountID: "acct_new", ClientIP: "203.0.113.11", Provider: "github", CreatedAt: now.Add(time.Minute)}); err != nil {
		t.Fatalf("create new account: %v", err)
	}
	if err := store.CreateSignupAccount(t.Context(),
		storage.Account{AccountID: "acct_unverified", Status: "active", QuotaClass: "default", ConcurrencyClass: "default", CreatedAt: now.Add(2 * time.Minute)},
		storage.AccountIdentity{AccountID: "acct_unverified", Provider: "instant_email", ProviderUserID: "ie-1", Email: "user@example.com", CreatedAt: now.Add(2 * time.Minute)},
		storage.SignupEvent{EventID: "signup_unv", AccountID: "acct_unverified", ClientIP: "203.0.113.12", Provider: "instant_email", CreatedAt: now.Add(2 * time.Minute)}); err != nil {
		t.Fatalf("create unverified account: %v", err)
	}

	do := func(method, path, tok, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, bytes.NewBufferString(body))
		if tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	validBody := `{"email":"USER@example.com"}`
	// Wrong / other credentials strictly rejected.
	for _, badTok := range []string{"", hardeningAgentTok, testApproverTok, testAdminOpTok, cfg.Coordinator.OperatorKey} {
		if rec := do(http.MethodPost, adminSupportLookupPath, badTok, validBody); rec.Code != http.StatusUnauthorized {
			t.Fatalf("expected 401 for wrong token, got %d %s", rec.Code, rec.Body.String())
		}
	}
	// GET rejected 405.
	if rec := do(http.MethodGet, adminSupportLookupPath, testGrantTok, ""); rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET = %d %s", rec.Code, rec.Body.String())
	}
	// Bad JSON, duplicate/case-variant keys, trailing data, invalid/bidi/dot emails rejected 400.
	for _, bad := range []string{
		`{`,
		`{"email":"a@b.com","extra":true}`,
		`{"email":"a@b.com","email":"c@d.com"}`,
		`{"EMAIL":"a@b.com"}`,
		`{"email":"a@b.com"}{}`,
		`{"email":""}`,
		`{"email":"not-an-email"}`,
		`{"email":"a@localhost"}`,
		`{"email":"a@b..com"}`,
		`{"email":"a\u200b@b.com"}`,
		`{"email":"a@b.com\n"}`,
	} {
		if rec := do(http.MethodPost, adminSupportLookupPath, testGrantTok, bad); rec.Code != http.StatusBadRequest {
			t.Fatalf("bad body %q = %d %s", bad, rec.Code, rec.Body.String())
		}
	}

	// Exact case-insensitive lookup sorts verified active accounts ahead of unverified instant_email.
	rec := do(http.MethodPost, adminSupportLookupPath, testGrantTok, validBody)
	if rec.Code != http.StatusOK || rec.Header().Get("Cache-Control") != "no-store" || rec.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("lookup = %d cc=%q nosniff=%q %s", rec.Code, rec.Header().Get("Cache-Control"), rec.Header().Get("X-Content-Type-Options"), rec.Body.String())
	}
	var out struct {
		Matches []struct {
			AccountID  string   `json:"account_id"`
			Status     string   `json:"status"`
			Providers  []string `json:"providers"`
			Unverified bool     `json:"unverified"`
		} `json:"matches"`
		HasMore bool `json:"has_more"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode: %v %s", err, rec.Body.String())
	}
	if len(out.Matches) != 3 || out.HasMore {
		t.Fatalf("unexpected matches = %+v has_more=%v", out.Matches, out.HasMore)
	}
	if out.Matches[0].AccountID != "acct_new" || out.Matches[1].AccountID != "acct_old" || out.Matches[2].AccountID != "acct_unverified" {
		t.Fatalf("expected [acct_new acct_old acct_unverified], got %+v", out.Matches)
	}
	if out.Matches[0].Unverified || out.Matches[1].Unverified || !out.Matches[2].Unverified {
		t.Fatalf("unexpected unverified flags = %+v", out.Matches)
	}

	// No match returns empty array, not null.
	recEmpty := do(http.MethodPost, adminSupportLookupPath, testGrantTok, `{"email":"missing@example.com"}`)
	if recEmpty.Code != http.StatusOK || !strings.Contains(recEmpty.Body.String(), `"matches":[]`) {
		t.Fatalf("empty lookup = %d %s", recEmpty.Code, recEmpty.Body.String())
	}

	// Rate limit 20/min triggers 429 with Retry-After.
	nowNanos += int64(2 * time.Minute)
	for i := 0; i < supportGrantLookupLimitRPM; i++ {
		if r := do(http.MethodPost, adminSupportLookupPath, testGrantTok, validBody); r.Code != http.StatusOK {
			t.Fatalf("req %d before lookup limit = %d %s", i, r.Code, r.Body.String())
		}
	}
	recRL := do(http.MethodPost, adminSupportLookupPath, testGrantTok, validBody)
	if recRL.Code != http.StatusTooManyRequests || recRL.Header().Get("Retry-After") == "" {
		t.Fatalf("lookup rate limit = %d retry=%q %s", recRL.Code, recRL.Header().Get("Retry-After"), recRL.Body.String())
	}
}
