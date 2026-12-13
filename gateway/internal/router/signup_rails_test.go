package router

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/auth"
	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/storage"
	"github.com/decred/dcrd/dcrec/secp256k1/v4"
)

// countingOAuth returns a new GitHub identity on every exchange.
type countingOAuth struct {
	n   atomic.Int64
	err error
}

func (c *countingOAuth) Exchange(context.Context, string, string) (auth.OAuthIdentity, error) {
	if c.err != nil {
		return auth.OAuthIdentity{}, c.err
	}
	return auth.OAuthIdentity{ProviderUserID: fmt.Sprintf("gh-%d", c.n.Add(1)), Scopes: []string{"read:user"}}, nil
}

func assertOAuthReturnError(t *testing.T, resp *httptest.ResponseRecorder, code string) {
	t.Helper()
	if resp.Code != http.StatusFound {
		t.Fatalf("callback status=%d want 302 body=%s", resp.Code, resp.Body.String())
	}
	loc, err := url.Parse(resp.Header().Get("Location"))
	if err != nil {
		t.Fatalf("parse location: %v", err)
	}
	want, _ := url.Parse(testReturnTo)
	if loc.Scheme != want.Scheme || loc.Host != want.Host || loc.Path != want.Path {
		t.Fatalf("redirect to %s, want %s", loc, testReturnTo)
	}
	if got := loc.Query().Get("error"); got != code {
		t.Fatalf("redirect error=%q want %q (location %s)", got, code, loc)
	}
	if loc.Query().Get("handoff") != "" {
		t.Fatalf("error redirect carries a handoff: %s", loc)
	}
}

// githubSignupFrom runs a full GitHub sign-in from remoteIP.
func githubSignupFrom(t *testing.T, h http.Handler, remoteIP string) *httptest.ResponseRecorder {
	t.Helper()
	state, cookie := startOAuth(t, h, "https://api.malibu.tech/auth/github/callback")
	req := httptest.NewRequest(http.MethodGet, "/auth/github/callback?code=ok&state="+url.QueryEscape(state), nil)
	req.AddCookie(cookie)
	req.RemoteAddr = remoteIP + ":4444"
	resp := httptest.NewRecorder()
	h.ServeHTTP(resp, req)
	return resp
}

func githubSignupOK(t *testing.T, resp *httptest.ResponseRecorder) {
	t.Helper()
	if resp.Code != http.StatusFound {
		t.Fatalf("github signup status=%d body=%s", resp.Code, resp.Body.String())
	}
	loc, _ := url.Parse(resp.Header().Get("Location"))
	if loc.Query().Get("error") != "" || loc.Query().Get("handoff") == "" {
		t.Fatalf("github signup did not hand off: %s", loc)
	}
}

// walletSignup creates a new EVM wallet account; doWalletJSON sends from
// 198.51.100.42.
func walletSignup(t *testing.T, h http.Handler) *httptest.ResponseRecorder {
	t.Helper()
	priv, err := secp256k1.GeneratePrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	addr, _ := signRouterEVMMessage(t, priv, "probe")
	chRec := doWalletJSON(t, h, http.MethodPost, "/v1/auth/wallet/challenge", "", `{"chain":"evm","address":"`+addr+`"}`)
	if chRec.Code != http.StatusOK {
		t.Fatalf("challenge status=%d body=%s", chRec.Code, chRec.Body.String())
	}
	var ch struct {
		Nonce   string `json:"nonce"`
		Message string `json:"message"`
	}
	_ = json.Unmarshal(chRec.Body.Bytes(), &ch)
	_, sig := signRouterEVMMessage(t, priv, ch.Message)
	body, _ := json.Marshal(map[string]string{"chain": "evm", "address": addr, "nonce": ch.Nonce, "signature": sig})
	return doWalletJSON(t, h, http.MethodPost, "/v1/auth/wallet/verify", "", string(body))
}

const sharedEgressIP = "198.51.100.42"

func issuanceRows(t *testing.T, dbPath, surface, key string) int {
	t.Helper()
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM public_issuance_events WHERE surface = ? AND client_ip = ?`, surface, key).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestInstantSignupFloodSparesGitHubAndWalletSlots(t *testing.T) {
	h, _, dbPath, _ := newTestHarnessConfig(t, &countingOAuth{}, func(c *config.Config) {
		c.Quotas.InstantSignupGlobalPerDay = 2
		c.Quotas.GitHubSignupAccountsPerIPPerDay = 2
		c.Quotas.WalletSignupAccountsPerIPPerDay = 1
	})
	// Two accounts from elsewhere fill the global cap.
	for i, ip := range []string{"192.0.2.10", "203.0.113.10"} {
		if rec := postInstantSignup(t, h, ip, fmt.Sprintf(`{"email":"fill%d@mail-box.io","agent":"other"}`, i)); rec.Code != http.StatusCreated {
			t.Fatalf("fill %d status=%d body=%s", i, rec.Code, rec.Body.String())
		}
	}
	// A bot flood from the shared egress address is refused at the global cap.
	for i := 0; i < 25; i++ {
		rec := postInstantSignup(t, h, sharedEgressIP, fmt.Sprintf(`{"email":"bot%d@mail-box.io","agent":"other"}`, i))
		if rec.Code != http.StatusTooManyRequests || instantSignupErrCode(t, rec) != "signup_rate_limited" {
			t.Fatalf("flood %d status=%d body=%s", i, rec.Code, rec.Body.String())
		}
	}
	for _, surface := range []string{storage.SignupSurfaceInstant, storage.SignupSurfaceShared, storage.SignupSurfaceGitHub, storage.SignupSurfaceWallet} {
		if n := issuanceRows(t, dbPath, surface, sharedEgressIP); n != 0 {
			t.Fatalf("refused flood left %d %s rows for the shared IP", n, surface)
		}
	}
	if n := issuanceRows(t, dbPath, storage.SignupSurfaceInstantSubnet, "v4:198.51.100.0/24"); n != 0 {
		t.Fatalf("refused flood left %d subnet rows", n)
	}
	if n := issuanceRows(t, dbPath, storage.SignupSurfaceInstantGlobal, "all"); n != 2 {
		t.Fatalf("global rows=%d want 2", n)
	}
	// Real people behind the same address still sign up with GitHub and a wallet.
	githubSignupOK(t, githubSignupFrom(t, h, sharedEgressIP))
	githubSignupOK(t, githubSignupFrom(t, h, sharedEgressIP))
	if rec := walletSignup(t, h); rec.Code != http.StatusOK {
		t.Fatalf("wallet signup after flood status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestSignupRailsHaveIndependentPerIPLimits(t *testing.T) {
	h, _, _, _ := newTestHarnessConfig(t, &countingOAuth{}, func(c *config.Config) {
		c.Quotas.SignupAccountsPerIPPerDay = 1
		c.Quotas.GitHubSignupAccountsPerIPPerDay = 2
		c.Quotas.WalletSignupAccountsPerIPPerDay = 3
	})
	if rec := postInstantSignup(t, h, sharedEgressIP, `{"email":"first@mail-box.io","agent":"other"}`); rec.Code != http.StatusCreated {
		t.Fatalf("instant status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := postInstantSignup(t, h, sharedEgressIP, `{"email":"second@mail-box.io","agent":"other"}`); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("2nd instant status=%d body=%s", rec.Code, rec.Body.String())
	}
	githubSignupOK(t, githubSignupFrom(t, h, sharedEgressIP))
	githubSignupOK(t, githubSignupFrom(t, h, sharedEgressIP))
	assertOAuthReturnError(t, githubSignupFrom(t, h, sharedEgressIP), "signup_rate_limited")
	for i := 0; i < 3; i++ {
		if rec := walletSignup(t, h); rec.Code != http.StatusOK {
			t.Fatalf("wallet %d status=%d body=%s", i, rec.Code, rec.Body.String())
		}
	}
	rec := walletSignup(t, h)
	if rec.Code != http.StatusTooManyRequests || !strings.Contains(rec.Body.String(), "signup_rate_limited") {
		t.Fatalf("4th wallet status=%d body=%s", rec.Code, rec.Body.String())
	}
	// Keyless prepaid accounts keep the shared bucket, untouched by the rails above.
	req := httptest.NewRequest(http.MethodPost, "/v1/balance/account", nil)
	req.RemoteAddr = sharedEgressIP + ":5555"
	prepaid := httptest.NewRecorder()
	h.ServeHTTP(prepaid, req)
	if prepaid.Code == http.StatusTooManyRequests {
		t.Fatalf("prepaid account refused by another rail's slots: %s", prepaid.Body.String())
	}
}

func TestInstantSignupExistingEmailSpendsOnlyProbeSlots(t *testing.T) {
	h, store, dbPath, _ := newTestHarnessConfig(t, nil, func(c *config.Config) {
		c.Quotas.SignupAccountsPerIPPerDay = 2
	})
	if err := store.CreateAccount(context.Background(), storage.Account{AccountID: "acct_gh", Status: "active", CreatedAt: fixedNow()}); err != nil {
		t.Fatal(err)
	}
	if err := store.AddAccountIdentity(context.Background(), storage.AccountIdentity{AccountID: "acct_gh", Provider: "github", ProviderUserID: "7", Email: "taken@mail-box.io", CreatedAt: fixedNow()}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		rec := postInstantSignup(t, h, sharedEgressIP, fmt.Sprintf(`{"email":"taken+%d@mail-box.io","agent":"other"}`, i))
		if rec.Code != http.StatusConflict {
			t.Fatalf("probe %d status=%d body=%s", i, rec.Code, rec.Body.String())
		}
	}
	// Past the probe budget an existing email answers 429, not 409.
	if rec := postInstantSignup(t, h, sharedEgressIP, `{"email":"taken+9@mail-box.io","agent":"other"}`); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("probe past budget status=%d body=%s", rec.Code, rec.Body.String())
	}
	if n := issuanceRows(t, dbPath, storage.SignupSurfaceInstant, sharedEgressIP); n != 0 {
		t.Fatalf("probes spent %d creation slots", n)
	}
	// Creation slots are intact.
	for i := 0; i < 2; i++ {
		if rec := postInstantSignup(t, h, sharedEgressIP, fmt.Sprintf(`{"email":"new%d@mail-box.io","agent":"other"}`, i)); rec.Code != http.StatusCreated {
			t.Fatalf("create %d after probes status=%d body=%s", i, rec.Code, rec.Body.String())
		}
	}
}

func TestGitHubCallbackRedirectsBrowserErrors(t *testing.T) {
	t.Run("signup_rate_limited", func(t *testing.T) {
		h, _, _, _ := newTestHarnessConfig(t, &countingOAuth{}, func(c *config.Config) { c.Quotas.GitHubSignupAccountsPerIPPerDay = 1 })
		githubSignupOK(t, githubSignupFrom(t, h, sharedEgressIP))
		assertOAuthReturnError(t, githubSignupFrom(t, h, sharedEgressIP), "signup_rate_limited")
	})
	t.Run("capacity_signup_closed", func(t *testing.T) {
		h, store, _, _ := newTestHarness(t, &countingOAuth{})
		if err := store.SetCapacityTier(context.Background(), storage.CapacityTier{Tier: 1, UpdatedAt: fixedNow()}); err != nil {
			t.Fatal(err)
		}
		assertOAuthReturnError(t, githubSignupFrom(t, h, sharedEgressIP), "capacity_signup_closed")
	})
	t.Run("oauth_exchange_failed", func(t *testing.T) {
		h, _, _, _ := newTestHarness(t, &countingOAuth{err: errors.New("github down")})
		assertOAuthReturnError(t, githubSignupFrom(t, h, sharedEgressIP), "oauth_exchange_failed")
	})
	t.Run("invalid state stays a 400", func(t *testing.T) {
		h, _, _, _ := newTestHarness(t, &countingOAuth{})
		_, cookie := startOAuth(t, h, "https://api.malibu.tech/auth/github/callback")
		req := httptest.NewRequest(http.MethodGet, "/auth/github/callback?code=ok&state=forged", nil)
		req.AddCookie(cookie)
		resp := httptest.NewRecorder()
		h.ServeHTTP(resp, req)
		if resp.Code != http.StatusBadRequest || resp.Header().Get("Location") != "" {
			t.Fatalf("forged state status=%d location=%q", resp.Code, resp.Header().Get("Location"))
		}
		assertErrorCode(t, resp.Body.String(), "oauth_state_invalid")
	})
}

func TestAdminSignupMetrics(t *testing.T) {
	h, _, _, _ := newTestHarnessConfig(t, &countingOAuth{}, func(c *config.Config) {
		c.Quotas.GitHubSignupAccountsPerIPPerDay = 1
		c.Quotas.InstantSignupGlobalPerDay = 4
	})
	githubSignupOK(t, githubSignupFrom(t, h, sharedEgressIP))
	assertOAuthReturnError(t, githubSignupFrom(t, h, sharedEgressIP), "signup_rate_limited")
	if rec := postInstantSignup(t, h, "203.0.113.77", `{"email":"metrics@mail-box.io","agent":"other"}`); rec.Code != http.StatusCreated {
		t.Fatalf("instant status=%d", rec.Code)
	}

	for _, bearer := range []string{"", "wrong"} {
		req := httptest.NewRequest(http.MethodGet, "/admin/signup-metrics", nil)
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		resp := httptest.NewRecorder()
		h.ServeHTTP(resp, req)
		if resp.Code != http.StatusUnauthorized {
			t.Fatalf("bearer %q status=%d", bearer, resp.Code)
		}
	}

	req := httptest.NewRequest(http.MethodGet, "/admin/signup-metrics", nil)
	req.Header.Set("Authorization", "Bearer operator-key")
	resp := httptest.NewRecorder()
	h.ServeHTTP(resp, req)
	if resp.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", resp.Code, resp.Body.String())
	}
	body := resp.Body.String()
	for _, leak := range []string{sharedEgressIP, "203.0.113", "metrics@", "mail-box", "acct_", "gh-1"} {
		if strings.Contains(body, leak) {
			t.Fatalf("metrics leak %q: %s", leak, body)
		}
	}
	var out struct {
		Created24h map[string]int `json:"signups_created_24h"`
		Surfaces   map[string]struct {
			Active int     `json:"active_24h"`
			Limit  int     `json:"limit"`
			Sat    float64 `json:"saturation_pct"`
		} `json:"issuance_surfaces"`
		Denials      map[string]map[string]int `json:"signup_rate_limited"`
		CapacityTier int                       `json:"capacity_tier"`
	}
	if err := json.Unmarshal(resp.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out.Created24h["github"] != 1 || out.Created24h["instant_email"] != 1 || out.Created24h["evm"] != 0 {
		t.Fatalf("created=%v", out.Created24h)
	}
	if g := out.Surfaces[storage.SignupSurfaceInstantGlobal]; g.Active != 1 || g.Limit != 4 || g.Sat != 25 {
		t.Fatalf("global surface=%+v", g)
	}
	if out.Surfaces[storage.SignupSurfaceGitHub].Active != 1 {
		t.Fatalf("github surface=%+v", out.Surfaces[storage.SignupSurfaceGitHub])
	}
	if out.Denials["github"]["15m"] != 1 || out.Denials["github"]["24h"] != 1 || out.Denials["wallet"]["24h"] != 0 {
		t.Fatalf("denials=%v", out.Denials)
	}
	if out.CapacityTier != 0 {
		t.Fatalf("capacity_tier=%d", out.CapacityTier)
	}
}

func TestGitHubSignupSubnetAndGlobalCaps(t *testing.T) {
	t.Run("subnet", func(t *testing.T) {
		h, _, dbPath, _ := newTestHarnessConfig(t, &countingOAuth{}, func(c *config.Config) {
			c.Quotas.GitHubSignupAccountsPerSubnetPerDay = 2
		})
		githubSignupOK(t, githubSignupFrom(t, h, "203.0.113.1"))
		githubSignupOK(t, githubSignupFrom(t, h, "203.0.113.2"))
		assertOAuthReturnError(t, githubSignupFrom(t, h, "203.0.113.3"), "signup_rate_limited")
		// The refusal spent no per-IP or global slot.
		if n := issuanceRows(t, dbPath, storage.SignupSurfaceGitHub, "203.0.113.3"); n != 0 {
			t.Fatalf("refused signup wrote %d per-IP rows", n)
		}
		if n := issuanceRows(t, dbPath, storage.SignupSurfaceGitHubGlobal, "all"); n != 2 {
			t.Fatalf("global rows=%d want 2", n)
		}
		githubSignupOK(t, githubSignupFrom(t, h, "192.0.2.7"))
	})
	t.Run("global", func(t *testing.T) {
		h, _, _, _ := newTestHarnessConfig(t, &countingOAuth{}, func(c *config.Config) {
			c.Quotas.GitHubSignupGlobalPerDay = 1
		})
		githubSignupOK(t, githubSignupFrom(t, h, "203.0.113.1"))
		assertOAuthReturnError(t, githubSignupFrom(t, h, "192.0.2.7"), "signup_rate_limited")
	})
}

func TestWalletSignupSubnetAndGlobalCaps(t *testing.T) {
	t.Run("subnet", func(t *testing.T) {
		h, _, _, _ := newTestHarnessConfig(t, nil, func(c *config.Config) {
			c.Quotas.WalletSignupAccountsPerSubnetPerDay = 1
		})
		if rec := walletSignup(t, h); rec.Code != http.StatusOK {
			t.Fatalf("1st wallet status=%d body=%s", rec.Code, rec.Body.String())
		}
		if rec := walletSignup(t, h); rec.Code != http.StatusTooManyRequests {
			t.Fatalf("2nd wallet in /24 status=%d body=%s", rec.Code, rec.Body.String())
		}
	})
	t.Run("global", func(t *testing.T) {
		h, _, _, _ := newTestHarnessConfig(t, nil, func(c *config.Config) {
			c.Quotas.WalletSignupGlobalPerDay = 1
		})
		if rec := walletSignup(t, h); rec.Code != http.StatusOK {
			t.Fatalf("1st wallet status=%d", rec.Code)
		}
		if rec := walletSignup(t, h); rec.Code != http.StatusTooManyRequests {
			t.Fatalf("2nd wallet status=%d body=%s", rec.Code, rec.Body.String())
		}
	})
	t.Run("default per-IP is 10", func(t *testing.T) {
		if got := config.Default().Quotas.WalletSignupAccountsPerIPPerDay; got != 10 {
			t.Fatalf("default wallet per-IP=%d want 10", got)
		}
	})
}

func TestSignupIPKeyFoldsMappedIPv4(t *testing.T) {
	if signupIPKey("::ffff:1.2.3.4") != signupIPKey("1.2.3.4") {
		t.Fatalf("mapped %q vs plain %q", signupIPKey("::ffff:1.2.3.4"), signupIPKey("1.2.3.4"))
	}
	if signupIPKey("") != "unknown" {
		t.Fatalf("empty ip key=%q", signupIPKey(""))
	}
	if got := signupIPKey("2001:db8:1:2:3:4:5:6"); got != "2001:db8:1:2::/64" {
		t.Fatalf("v6 key=%q", got)
	}
}

func TestSignupDenialCounterWindows(t *testing.T) {
	var c signupDenialCounter
	base := time.Date(2026, 12, 13, 0, 0, 30, 0, time.UTC)
	c.record("github", base)
	c.record("github", base.Add(14*time.Minute))
	c.record("github", base.Add(50*time.Minute))
	at := base.Add(50 * time.Minute)
	if got := c.counts("github", at, 15*time.Minute); got != 1 {
		t.Fatalf("15m=%d want 1", got)
	}
	if got := c.counts("github", at, time.Hour); got != 3 {
		t.Fatalf("1h=%d want 3", got)
	}
	// The bucket base used is reused exactly a day later and starts from zero.
	next := base.Add(24 * time.Hour)
	c.record("github", next)
	if got := c.counts("github", next, time.Minute); got != 1 {
		t.Fatalf("reused bucket=%d want 1", got)
	}
	if got := c.counts("github", next, 24*time.Hour); got != 3 {
		t.Fatalf("24h after wrap=%d want 3 (14m, 50m, now)", got)
	}
	if got := c.counts("wallet", next, 24*time.Hour); got != 0 {
		t.Fatalf("other rail=%d", got)
	}
}
