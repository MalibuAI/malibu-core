package router

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/augstar/macprovider-ehbp"
	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/storage"
	"github.com/augstar/macprovider-relayblind/appattest/appattesttest"
)

const testGuestAppID = "ABCDE12345.tech.malibu.ios"

// guestHarness is the gated TEE harness with the App Attest guest block on
// and a fixture App Attest root.
type guestHarness struct {
	*gatedTEEHarness
	fx *appattesttest.Fixture
}

func newGuestHarness(t *testing.T, mutate func(*config.AppAttestGuestConfig)) *guestHarness {
	t.Helper()
	g := newGatedTEEHarnessFull(t, nil, func(c *config.Config) {
		gc := config.AppAttestGuestDefaults()
		gc.Enabled = true
		gc.UnfundedAccounts = true
		gc.AppIDs = testGuestAppID
		gc.Model = gatedTestModel
		if mutate != nil {
			mutate(&gc)
		}
		c.Features.AppAttestGuest = gc
	})
	fx, err := appattesttest.NewFixtureAt(fixedNow())
	if err != nil {
		t.Fatal(err)
	}
	g.srv.appAttest.root = fx.Root
	return &guestHarness{gatedTEEHarness: g, fx: fx}
}

type guestDevice struct {
	keyID   string
	key     *ecdsa.PrivateKey
	counter uint32
	new     bool
}

func (g *guestHarness) post(path, bearer string, body any) (int, map[string]any) {
	g.t.Helper()
	raw, _ := json.Marshal(body)
	req, _ := http.NewRequest(http.MethodPost, g.gw.URL+path, bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	return g.do(req)
}

func (g *guestHarness) get(path, bearer string) (int, map[string]any) {
	g.t.Helper()
	req, _ := http.NewRequest(http.MethodGet, g.gw.URL+path, nil)
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	return g.do(req)
}

func (g *guestHarness) do(req *http.Request) (int, map[string]any) {
	g.t.Helper()
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		g.t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	out := map[string]any{}
	_ = json.Unmarshal(raw, &out)
	out["_raw"] = string(raw)
	return resp.StatusCode, out
}

func guestErrCode(body map[string]any) string {
	e, _ := body["error"].(map[string]any)
	c, _ := e["code"].(string)
	return c
}

func (g *guestHarness) challenge() []byte {
	g.t.Helper()
	code, body := g.post("/v1/auth/appattest/challenge", "", map[string]any{})
	if code != http.StatusOK {
		g.t.Fatalf("challenge = %d %v", code, body["_raw"])
	}
	raw, err := appAttestB64.DecodeString(body["challenge"].(string))
	if err != nil {
		g.t.Fatal(err)
	}
	return raw
}

// proof builds a guest or link proof for dev: an attestation the first
// time, an assertion with the next counter after that.
func (g *guestHarness) proof(dev *guestDevice, purpose string, challenge []byte) map[string]any {
	g.t.Helper()
	cdh := appAttestClientDataHash(purpose, challenge)
	if dev.key == nil {
		att, err := g.fx.Attest(appattesttest.AttestOptions{AppID: testGuestAppID, ClientDataHash: cdh})
		if err != nil {
			g.t.Fatal(err)
		}
		dev.key, dev.keyID, dev.new = att.Key, appAttestB64.EncodeToString(att.KeyID), true
		return map[string]any{"key_id": dev.keyID, "challenge": appAttestB64.EncodeToString(challenge), "attestation": appAttestB64.EncodeToString(att.Object)}
	}
	dev.counter++
	dev.new = false
	a, err := appattesttest.Assert(dev.key, testGuestAppID, dev.counter, cdh)
	if err != nil {
		g.t.Fatal(err)
	}
	return map[string]any{"key_id": dev.keyID, "challenge": appAttestB64.EncodeToString(challenge), "assertion": appAttestB64.EncodeToString(a)}
}

func (g *guestHarness) mint(dev *guestDevice) string {
	g.t.Helper()
	code, body := g.post("/v1/auth/appattest/guest", "", g.proof(dev, appAttestPurposeGuest, g.challenge()))
	if code != http.StatusOK {
		g.t.Fatalf("mint = %d %v", code, body["_raw"])
	}
	key, _ := body["api_key"].(string)
	if !strings.HasPrefix(key, "mp_gatedkey1") {
		g.t.Fatalf("guest key is not gated: %q", key)
	}
	return key
}

func TestAppAttestDisabledByDefault(t *testing.T) {
	g := newGatedTEEHarness(t)
	for _, path := range []string{"/v1/auth/appattest/challenge", "/v1/auth/appattest/guest"} {
		req, _ := http.NewRequest(http.MethodPost, g.gw.URL+path, strings.NewReader(`{}`))
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusServiceUnavailable || !strings.Contains(string(raw), "appattest_disabled") {
			t.Fatalf("%s = %d %s; want 503 appattest_disabled", path, resp.StatusCode, raw)
		}
	}
	if config.Default().Features.AppAttestGuest.Enabled {
		t.Fatal("app_attest_guest must be off by default")
	}
}

func TestAppAttestGuestMintChatAndDailyLimit(t *testing.T) {
	g := newGuestHarness(t, func(c *config.AppAttestGuestConfig) { c.PerDeviceDailyMessages = 3 })
	dev := &guestDevice{}
	key := g.mint(dev)

	admits := g.admits.Load()
	for i := 0; i < 3; i++ {
		code, body := g.sealedChat(key, gatedTestModel)
		if code != http.StatusOK || !bytes.Contains(body, []byte("GATED-OK")) {
			t.Fatalf("guest chat %d = %d %s", i, code, body)
		}
	}
	if g.admits.Load() != admits {
		t.Fatal("a guest request reached the coordinator admit")
	}
	code, body := g.sealedChat(key, gatedTestModel)
	if code != http.StatusTooManyRequests || !bytes.Contains(body, []byte("app_free_device_limit")) {
		t.Fatalf("4th guest message = %d %s; want 429 app_free_device_limit", code, body)
	}
	code, q := g.get("/v1/app/free-quota", key)
	if code != http.StatusOK || q["used"].(float64) != 3 || q["remaining"].(float64) != 0 || q["limit"].(float64) != 3 {
		t.Fatalf("free-quota = %d %v", code, q["_raw"])
	}
	// The cost row counts the three written requests with their tokens.
	days, err := g.store.AppFreeSummary(context.Background(), 1, fixedNow())
	if err != nil || len(days) != 1 || days[0].Requests != 3 || days[0].Messages != 3 || days[0].CompletionTokens != 9 {
		t.Fatalf("summary = %+v %v", days, err)
	}
	// A guest key has no account to show.
	for _, path := range []string{"/v1/balance", "/v1/plans/me"} {
		code, body := g.get(path, key)
		if code != http.StatusForbidden || guestErrCode(body) != "app_guest_no_account" {
			t.Fatalf("%s = %d %v", path, code, body["_raw"])
		}
	}
	// A guest key cannot link.
	code, body2 := g.post("/v1/auth/appattest/link", key, g.proof(dev, appAttestPurposeLink, g.challenge()))
	if code != http.StatusForbidden || guestErrCode(body2) != "app_guest_no_account" {
		t.Fatalf("guest link = %d %v", code, body2["_raw"])
	}
}

func TestAppAttestChallengeSingleUseAndCounter(t *testing.T) {
	g := newGuestHarness(t, nil)
	dev := &guestDevice{}
	ch := g.challenge()
	p := g.proof(dev, appAttestPurposeGuest, ch)
	if code, body := g.post("/v1/auth/appattest/guest", "", p); code != http.StatusOK {
		t.Fatalf("mint = %d %v", code, body["_raw"])
	}
	// The same challenge again is refused, whatever the proof.
	code, body := g.post("/v1/auth/appattest/guest", "", g.proof(dev, appAttestPurposeGuest, ch))
	if code != http.StatusBadRequest || guestErrCode(body) != "appattest_challenge_invalid" {
		t.Fatalf("reused challenge = %d %v", code, body["_raw"])
	}
	// A tampered challenge fails its HMAC.
	bad := g.challenge()
	bad[0] ^= 1
	code, body = g.post("/v1/auth/appattest/guest", "", g.proof(dev, appAttestPurposeGuest, bad))
	if code != http.StatusBadRequest || guestErrCode(body) != "appattest_challenge_invalid" {
		t.Fatalf("tampered challenge = %d %v", code, body["_raw"])
	}
	// An assertion whose counter does not grow is refused.
	dev.counter = 0
	code, body = g.post("/v1/auth/appattest/guest", "", g.proof(dev, appAttestPurposeGuest, g.challenge()))
	if code != http.StatusOK {
		t.Fatalf("assertion mint = %d %v", code, body["_raw"])
	}
	first := body["api_key"].(string)
	dev.counter = 0
	code, body = g.post("/v1/auth/appattest/guest", "", g.proof(dev, appAttestPurposeGuest, g.challenge()))
	if code != http.StatusUnauthorized || guestErrCode(body) != "appattest_invalid" {
		t.Fatalf("replayed counter = %d %v", code, body["_raw"])
	}
	// A later assertion mints again and supersedes the earlier key.
	dev.counter = 5
	second := g.mint(dev)
	if code, _ := g.get("/v1/app/free-quota", first); code != http.StatusForbidden && code != http.StatusUnauthorized {
		t.Fatalf("superseded guest key still works: %d", code)
	}
	if code, _ := g.get("/v1/app/free-quota", second); code != http.StatusOK {
		t.Fatalf("current guest key = %d", code)
	}
	// An attestation for a key id already registered is refused.
	ch2 := g.challenge()
	att, err := g.fx.Attest(appattesttest.AttestOptions{AppID: testGuestAppID, ClientDataHash: appAttestClientDataHash(appAttestPurposeGuest, ch2), Key: dev.key})
	if err != nil {
		t.Fatal(err)
	}
	code, body = g.post("/v1/auth/appattest/guest", "", map[string]any{"key_id": dev.keyID, "challenge": appAttestB64.EncodeToString(ch2), "attestation": appAttestB64.EncodeToString(att.Object)})
	if code != http.StatusUnauthorized || guestErrCode(body) != "appattest_invalid" {
		t.Fatalf("second attestation = %d %v", code, body["_raw"])
	}
}

func TestAppAttestUnknownKeyAndWrongApp(t *testing.T) {
	g := newGuestHarness(t, nil)
	stranger := &guestDevice{}
	att, err := g.fx.Attest(appattesttest.AttestOptions{AppID: testGuestAppID, ClientDataHash: make([]byte, 32)})
	if err != nil {
		t.Fatal(err)
	}
	stranger.key, stranger.keyID = att.Key, appAttestB64.EncodeToString(att.KeyID)
	code, body := g.post("/v1/auth/appattest/guest", "", g.proof(stranger, appAttestPurposeGuest, g.challenge()))
	if code != http.StatusUnauthorized || guestErrCode(body) != "appattest_unknown_key" {
		t.Fatalf("unknown key = %d %v", code, body["_raw"])
	}
	ch := g.challenge()
	other, _ := g.fx.Attest(appattesttest.AttestOptions{AppID: "ZZZZZ99999.other.app", ClientDataHash: appAttestClientDataHash(appAttestPurposeGuest, ch)})
	code, body = g.post("/v1/auth/appattest/guest", "", map[string]any{"key_id": appAttestB64.EncodeToString(other.KeyID), "challenge": appAttestB64.EncodeToString(ch), "attestation": appAttestB64.EncodeToString(other.Object)})
	if code != http.StatusUnauthorized || guestErrCode(body) != "appattest_invalid" {
		t.Fatalf("other app = %d %v", code, body["_raw"])
	}
	ch = g.challenge()
	devAAGUID := appattesttest.DevelopmentAAGUID
	dv, _ := g.fx.Attest(appattesttest.AttestOptions{AppID: testGuestAppID, ClientDataHash: appAttestClientDataHash(appAttestPurposeGuest, ch), AAGUID: &devAAGUID})
	code, body = g.post("/v1/auth/appattest/guest", "", map[string]any{"key_id": appAttestB64.EncodeToString(dv.KeyID), "challenge": appAttestB64.EncodeToString(ch), "attestation": appAttestB64.EncodeToString(dv.Object)})
	if code != http.StatusUnauthorized || guestErrCode(body) != "appattest_invalid" {
		t.Fatalf("development key with allow_development off = %d %v", code, body["_raw"])
	}
}

func TestAppAttestGlobalCapAndBlock(t *testing.T) {
	g := newGuestHarness(t, func(c *config.AppAttestGuestConfig) {
		c.GlobalDailyMessages = 1
		c.NewDeviceSharePercent = 100
	})
	a, b := &guestDevice{}, &guestDevice{}
	ka, kb := g.mint(a), g.mint(b)
	if code, body := g.sealedChat(ka, gatedTestModel); code != http.StatusOK {
		t.Fatalf("first = %d %s", code, body)
	}
	code, body := g.sealedChat(kb, gatedTestModel)
	if code != http.StatusTooManyRequests || !bytes.Contains(body, []byte("app_free_global_limit")) {
		t.Fatalf("global cap = %d %s", code, body)
	}
	// Operator block: the device's key stops at once and it cannot mint.
	req, _ := http.NewRequest(http.MethodPost, g.gw.URL+"/admin/app-attest/block", strings.NewReader(`{"key_id":"`+a.keyID+`"}`))
	req.Header.Set("Authorization", "Bearer operator-key")
	if code, body := g.do(req); code != http.StatusOK {
		t.Fatalf("block = %d %v", code, body["_raw"])
	}
	code, body = g.sealedChat(ka, gatedTestModel)
	if code == http.StatusOK {
		t.Fatalf("blocked device still chats: %s", body)
	}
	code2, body2 := g.post("/v1/auth/appattest/guest", "", g.proof(a, appAttestPurposeGuest, g.challenge()))
	if code2 != http.StatusForbidden || guestErrCode(body2) != "appattest_device_blocked" {
		t.Fatalf("blocked mint = %d %v", code2, body2["_raw"])
	}
	// Override can switch the block off; the routes then answer 503.
	req, _ = http.NewRequest(http.MethodPost, g.gw.URL+"/admin/app-attest/override", strings.NewReader(`{"disabled":true}`))
	req.Header.Set("Authorization", "Bearer operator-key")
	if code, body := g.do(req); code != http.StatusOK {
		t.Fatalf("override = %d %v", code, body["_raw"])
	}
	if code, body := g.post("/v1/auth/appattest/challenge", "", map[string]any{}); code != http.StatusServiceUnavailable || guestErrCode(body) != "appattest_disabled" {
		t.Fatalf("challenge after override = %d %v", code, body["_raw"])
	}
	if code, body := g.sealedChat(kb, gatedTestModel); code != http.StatusServiceUnavailable || !bytes.Contains(body, []byte("app_free_unavailable")) {
		t.Fatalf("guest chat after override = %d %s", code, body)
	}
}

func TestAppAttestGuestKeyExpires(t *testing.T) {
	g := newGuestHarness(t, nil)
	key := g.mint(&guestDevice{})
	now := fixedNow()
	g.srv.now = func() time.Time { return now.Add(25 * time.Hour) }
	defer func() { g.srv.now = fixedNow }()
	code, body := g.sealedChat(key, gatedTestModel)
	if code != http.StatusUnauthorized || !bytes.Contains(body, []byte("app_guest_key_expired")) {
		t.Fatalf("expired guest key = %d %s", code, body)
	}
}

func TestAppAttestLinkedUnfundedAccountServedFree(t *testing.T) {
	g := newGuestHarness(t, nil)
	account := createAccountAndKeyID(t, g.store, g.cfg, "acct-gated")
	acctKey, _ := issueGatedKey(t, g.store, g.cfg, account)
	dev := &guestDevice{}
	guest := g.mint(dev)

	// Before the link: the paid refusal stands.
	g.admitStatus.Store(http.StatusPaymentRequired)
	code, body := g.sealedChat(acctKey, gatedTestModel)
	if code != http.StatusPaymentRequired {
		t.Fatalf("unlinked unfunded = %d %s", code, body)
	}
	if c, b := g.get("/v1/app/free-quota", acctKey); c != http.StatusNotFound || guestErrCode(b) != "app_free_not_linked" {
		t.Fatalf("free-quota before link = %d %v", c, b["_raw"])
	}
	// Link: the guest key is revoked, the account key gets the lane.
	if c, b := g.post("/v1/auth/appattest/link", acctKey, g.proof(dev, appAttestPurposeLink, g.challenge())); c != http.StatusOK {
		t.Fatalf("link = %d %v", c, b["_raw"])
	}
	if c, _ := g.sealedChat(guest, gatedTestModel); c == http.StatusOK {
		t.Fatal("guest key still works after the link")
	}
	teeCalls := g.teeCalls.Load()
	code, body = g.sealedChat(acctKey, gatedTestModel)
	if code != http.StatusOK || !bytes.Contains(body, []byte("GATED-OK")) {
		t.Fatalf("linked unfunded = %d %s", code, body)
	}
	if g.teeCalls.Load() != teeCalls+1 {
		t.Fatal("free request did not reach tee-router once")
	}
	if c, q := g.get("/v1/app/free-quota", acctKey); c != http.StatusOK || q["used"].(float64) != 1 {
		t.Fatalf("free-quota after = %d %v", c, q["_raw"])
	}
	// A funded admit is paid, never free.
	g.admitStatus.Store(0)
	closeCount := func() int { g.closesMu.Lock(); defer g.closesMu.Unlock(); return len(g.closes) }
	closes := closeCount()
	if c, b := g.sealedChat(acctKey, gatedTestModel); c != http.StatusOK {
		t.Fatalf("funded = %d %s", c, b)
	}
	if closeCount() != closes+1 {
		t.Fatal("funded request was not billed")
	}
	if _, q := g.get("/v1/app/free-quota", acctKey); q["used"].(float64) != 1 {
		t.Fatalf("funded request used a free message: %v", q["_raw"])
	}
}

// resetBreakers closes every tee-router breaker (threshold 1 here).
func (g *guestHarness) resetBreakers() {
	m := g.srv.routerBackend
	m.breakerMu.Lock()
	clear(m.breakers)
	m.breakerMu.Unlock()
}

func (g *guestHarness) freeUsed(key string) float64 {
	g.t.Helper()
	code, q := g.get("/v1/app/free-quota", key)
	if code != http.StatusOK {
		g.t.Fatalf("free-quota = %d %v", code, q["_raw"])
	}
	return q["used"].(float64)
}

// Issue #675: a free message counts only once tee-router answered. A
// Malibu-side outage (5xx, a dropped connection, the safety check
// unavailable, a refusal that is not about the request), an open breaker or
// a 200 cut off before any content gives it back.
func TestAppAttestFreeLaneGiveBackWhenNoAnswer(t *testing.T) {
	g := newGuestHarness(t, func(c *config.AppAttestGuestConfig) {
		c.PerDeviceDailyMessages = 1
		c.MaxGiveBacksPerDevice = 10
	})
	key := g.mint(&guestDevice{})
	for _, tc := range []struct {
		mode     string
		wantCode int
		wantErr  string
	}{
		{"plain500", http.StatusBadGateway, "routed_backend_unavailable"},
		{"other503", http.StatusBadGateway, "routed_backend_unavailable"},
		{"safety503", http.StatusServiceUnavailable, "safety_check_unavailable"},
		{"drop", http.StatusBadGateway, "routed_backend_unavailable"},
		{"cutbefore", http.StatusOK, ""},
		{"code400:model_not_allowed", http.StatusBadRequest, ""},
	} {
		g.mode.Store(tc.mode)
		code, body := g.sealedChat(key, gatedTestModel)
		if code != tc.wantCode || (tc.wantErr != "" && !bytes.Contains(body, []byte(tc.wantErr))) {
			t.Fatalf("%s = %d %s; want %d %s", tc.mode, code, body, tc.wantCode, tc.wantErr)
		}
		if used := g.freeUsed(key); used != 0 {
			t.Fatalf("%s used a free message (used %v)", tc.mode, used)
		}
		if tc.mode == "other503" {
			// The open breaker answers before any message is reserved.
			g.mode.Store("ok")
			if code, body := g.sealedChat(key, gatedTestModel); code != http.StatusServiceUnavailable || !bytes.Contains(body, []byte("routed_backend_unavailable")) {
				t.Fatalf("open breaker = %d %s", code, body)
			}
			if used := g.freeUsed(key); used != 0 {
				t.Fatalf("open breaker used a free message (used %v)", used)
			}
		}
		g.resetBreakers()
	}
	// The one message of the day is still there, and an answer uses it.
	g.mode.Store("ok")
	if code, body := g.sealedChat(key, gatedTestModel); code != http.StatusOK || !bytes.Contains(body, []byte("GATED-OK")) {
		t.Fatalf("success = %d %s", code, body)
	}
	if used := g.freeUsed(key); used != 1 {
		t.Fatalf("an answered message was not counted (used %v)", used)
	}
	if code, body := g.sealedChat(key, gatedTestModel); code != http.StatusTooManyRequests || !bytes.Contains(body, []byte("app_free_device_limit")) {
		t.Fatalf("after the day's message = %d %s", code, body)
	}
	// Every written request is in the cost row, answered or not.
	days, err := g.store.AppFreeSummary(context.Background(), 1, fixedNow())
	if err != nil || len(days) != 1 || days[0].Messages != 1 || days[0].GiveBacks != 6 {
		t.Fatalf("summary = %+v %v", days, err)
	}
}

// An answer that delivered content counts even if the stream then failed,
// and so does tee-router's refusal of the request itself.
func TestAppAttestFreeLaneCountsAnswers(t *testing.T) {
	g := newGuestHarness(t, func(c *config.AppAttestGuestConfig) { c.PerDeviceDailyMessages = 3 })
	key := g.mint(&guestDevice{})
	for i, tc := range []struct {
		mode string
		code int
	}{{"cutafter", http.StatusOK}, {"block", http.StatusBadRequest}, {"ok", http.StatusOK}} {
		mode := tc.mode
		g.mode.Store(mode)
		if code, body := g.sealedChat(key, gatedTestModel); code != tc.code {
			t.Fatalf("%s = %d %s", mode, code, body)
		}
		g.resetBreakers()
		if used := g.freeUsed(key); used != float64(i+1) {
			t.Fatalf("%s: used %v, want %d", mode, used, i+1)
		}
	}
}

// The same rule holds for an unfunded linked account on the free lane.
func TestAppAttestLinkedUnfundedGiveBackOnOutage(t *testing.T) {
	g := newGuestHarness(t, nil)
	account := createAccountAndKeyID(t, g.store, g.cfg, "acct-gated")
	acctKey, _ := issueGatedKey(t, g.store, g.cfg, account)
	dev := &guestDevice{}
	g.mint(dev)
	if c, b := g.post("/v1/auth/appattest/link", acctKey, g.proof(dev, appAttestPurposeLink, g.challenge())); c != http.StatusOK {
		t.Fatalf("link = %d %v", c, b["_raw"])
	}
	g.admitStatus.Store(http.StatusPaymentRequired)
	g.mode.Store("plain500")
	if code, body := g.sealedChat(acctKey, gatedTestModel); code != http.StatusBadGateway {
		t.Fatalf("linked outage = %d %s", code, body)
	}
	if used := g.freeUsed(acctKey); used != 0 {
		t.Fatalf("outage used a linked account's free message (used %v)", used)
	}
	g.resetBreakers()
	g.mode.Store("ok")
	if code, _ := g.sealedChat(acctKey, gatedTestModel); code != http.StatusOK {
		t.Fatalf("linked success = %d", code)
	}
	if used := g.freeUsed(acctKey); used != 1 {
		t.Fatalf("linked answer not counted (used %v)", used)
	}
}

func TestAppFreeStoreReserveSettle(t *testing.T) {
	_, store, _, _ := newTestHarness(t, fakeOAuth{})
	ctx := context.Background()
	lim := storage.AppFreeLimits{PerDevice: 2, Global: 10, NewDeviceGlobal: 10}
	res := func(tok string) error {
		_, err := store.ReserveAppFreeMessage(ctx, storage.AppFreeReserve{Day: "2026-05-29", Token: tok, DeviceKeyID: "dev1", Limits: lim, Now: fixedNow()})
		return err
	}
	if err := res("t1"); err != nil {
		t.Fatal(err)
	}
	if err := res("t1"); err != storage.ErrAppFreeDuplicate {
		t.Fatalf("same token twice = %v", err)
	}
	if err := res("t2"); err != nil {
		t.Fatal(err)
	}
	if err := res("t3"); err != storage.ErrAppFreeDeviceLimit {
		t.Fatalf("over the device limit = %v", err)
	}
	settle := func(tok string, back bool) {
		if err := store.SettleAppFreeMessage(ctx, storage.AppFreeSettle{Day: "2026-05-29", Token: tok, DeviceKeyID: "dev1", GiveBack: back, MaxGiveBacks: 1}); err != nil {
			t.Fatal(err)
		}
	}
	settle("t1", true)
	settle("t1", true) // once only
	u, _ := store.AppFreeUsageFor(ctx, "2026-05-29", "dev1")
	if u.DeviceUsed != 1 || u.GlobalUsed != 1 {
		t.Fatalf("after one give-back = %+v", u)
	}
	if err := res("t4"); err != nil {
		t.Fatal(err)
	}
	settle("t4", true) // over MaxGiveBacks: stays used
	u, _ = store.AppFreeUsageFor(ctx, "2026-05-29", "dev1")
	if u.DeviceUsed != 2 {
		t.Fatalf("give-back cap not applied: %+v", u)
	}
}

func TestSignInKeyMinterGatedForIPhone(t *testing.T) {
	_, store, _, cfg := newTestHarness(t, fakeOAuth{})
	srv := New(cfg, store, fakeOAuth{})
	defer srv.StopBackgroundLoops()
	for name, gated := range map[string]bool{"malibu-iphone": true, " Malibu-iPhone ": true, "": false, "hermes": false} {
		full, _, err := srv.signInKeyMinter(name)("acct")
		if err != nil {
			t.Fatal(err)
		}
		if strings.HasPrefix(full, "mp_gatedkey1") != gated {
			t.Fatalf("client_name %q: key %q gated=%v", name, full[:12], gated)
		}
	}
}

func TestAppAttestAppIDRemovalAndQuotaExpiry(t *testing.T) {
	g := newGuestHarness(t, nil)
	key := g.mint(&guestDevice{})
	// The free-quota route checks the guest key's life too.
	now := fixedNow()
	g.srv.now = func() time.Time { return now.Add(25 * time.Hour) }
	if c, b := g.get("/v1/app/free-quota", key); c != http.StatusUnauthorized || guestErrCode(b) != "app_guest_key_expired" {
		t.Fatalf("expired free-quota = %d %v", c, b["_raw"])
	}
	g.srv.now = fixedNow
	// Removing the App ID from the deployed list ends the lane for keys
	// made before.
	g.srv.cfg.Features.AppAttestGuest.AppIDs = "OTHERTEAM.tech.example.app"
	code, body := g.sealedChat(key, gatedTestModel)
	if code != http.StatusForbidden || !bytes.Contains(body, []byte("appattest_device_blocked")) {
		t.Fatalf("removed App ID = %d %s", code, body)
	}
}

// The free lane's own time limit is not a tee-router failure: it never
// opens the shared breaker (threshold 1 in this harness) and the written
// message stays counted: a caller can make a request run that long.
func TestAppFreeDeadlineSkipsBreaker(t *testing.T) {
	g := newGuestHarness(t, func(c *config.AppAttestGuestConfig) {
		c.PerDeviceDailyMessages = 3
		c.FreeMaxSeconds = 1
	})
	key := g.mint(&guestDevice{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(g.block) }) }
	t.Cleanup(release)
	g.mode.Store("slow")
	if code, _ := g.sealedChat(key, gatedTestModel); code != http.StatusBadGateway {
		t.Fatalf("free deadline = %d; want 502", code)
	}
	release()
	g.mode.Store("ok")
	if code, body := g.sealedChat(key, gatedTestModel); code != http.StatusOK {
		t.Fatalf("after a free deadline = %d %s; the breaker opened", code, body)
	}
	if _, q := g.get("/v1/app/free-quota", key); q["used"].(float64) != 2 {
		t.Fatalf("written message after the deadline was given back: %v", q["_raw"])
	}
}

// A caller that leaves after the request was written keeps the message
// used (issue #675): only Malibu-side failures give it back.
func TestAppFreeClientDisconnectAfterWriteCounts(t *testing.T) {
	g := newGuestHarness(t, func(c *config.AppAttestGuestConfig) { c.PerDeviceDailyMessages = 3 })
	key := g.mint(&guestDevice{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(g.block) }) }
	t.Cleanup(release)
	g.mode.Store("slow")
	tr, err := ehbp.NewTransport(g.gw.URL, ehbp.WithKeysQuery("model="+gatedTestModel))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, g.gw.URL+"/v1/chat/completions",
		strings.NewReader(`{"model":"`+gatedTestModel+`","messages":[{"role":"user","content":"hello"}]}`))
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(ehbpModelHeader, gatedTestModel)
	done := make(chan struct{})
	go func() {
		defer close(done)
		if resp, err := (&http.Client{Transport: tr}).Do(req); err == nil {
			resp.Body.Close()
		}
	}()
	deadline := time.Now().Add(5 * time.Second)
	for g.inFlight.Load() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("request never reached tee-router")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	<-done
	// A reserved message already shows as used, so wait for the settle (it
	// releases the in-flight slot) before reading the count.
	settled := func() bool {
		g.srv.appAttest.mu.Lock()
		defer g.srv.appAttest.mu.Unlock()
		return g.srv.appAttest.inFlight == 0
	}
	for !settled() {
		if time.Now().After(deadline) {
			t.Fatal("the free message was never settled")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if used := g.freeUsed(key); used != 1 {
		t.Fatalf("disconnect after the write: used %v, want 1", used)
	}
	days, err := g.store.AppFreeSummary(context.Background(), 1, fixedNow())
	if err != nil || len(days) != 1 || days[0].GiveBacks != 0 || days[0].Requests != 1 {
		t.Fatalf("summary = %+v %v", days, err)
	}
	release()
}

// A gated answer in which tee-router released no checked text, because the
// upstream stream failed or the safety check was unavailable, gives the
// free message back even though keep-alive frames reached the guest. A cut
// or a stream that released text counts.
func TestAppAttestFreeLaneGatedNoReleaseGivesBack(t *testing.T) {
	g := newGuestHarness(t, func(c *config.AppAttestGuestConfig) {
		c.PerDeviceDailyMessages = 5
		c.MaxGiveBacksPerDevice = 10
	})
	key := g.mint(&guestDevice{})
	for _, tc := range []struct {
		mode string
		used float64
	}{
		{"gatedend:unavailable:0:u", 0},
		{"gatedend:stream_error:0:-", 0},
		{"gatedend:stream_error:0:u", 0},
		{"gatedend:stream_error:1:u", 1},
		{"gatedend:cut:0:u", 2},
		{"gatedend:unavailable:1:u", 3},
	} {
		g.mode.Store(tc.mode)
		if code, body := g.sealedChat(key, gatedTestModel); code != http.StatusOK {
			t.Fatalf("%s = %d %s", tc.mode, code, body)
		}
		if used := g.freeUsed(key); used != tc.used {
			t.Fatalf("%s: used %v, want %v", tc.mode, used, tc.used)
		}
	}
}
