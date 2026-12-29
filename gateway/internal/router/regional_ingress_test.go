package router

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-ehbp"
	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/storage"
)

func createTestRegionalKey(t *testing.T, s *Server, accountID, keyLabel string) (rawKey string, keyID string) {
	t.Helper()
	ctx := context.Background()
	err := s.store.CreateAccount(ctx, storage.Account{
		AccountID:        accountID,
		QuotaClass:       "default",
		ConcurrencyClass: "default",
		Status:           "active",
		CreatedAt:        time.Now().UTC(),
	})
	if err != nil {
		t.Fatalf("create account %s: %v", accountID, err)
	}
	rawKey, keyRow, err := s.keyMgr.Generate(accountID)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	keyRow.KeyID = "key_" + keyLabel
	err = s.store.CreateAPIKey(ctx, keyRow)
	if err != nil {
		t.Fatalf("create key %s: %v", keyLabel, err)
	}
	return rawKey, keyRow.KeyID
}

func newRegionalTestServer(t *testing.T, upstreamURL string) (*Server, http.Handler) {
	t.Helper()
	h, s := newReadinessHarness(t, func(c *config.Config) {
		c.Proxy.TrustedCIDRs = []string{"172.30.250.2/32"}
		c.Coordinator.BuyerURL = upstreamURL
		c.Coordinator.OperatorURL = upstreamURL
		c.Features.EHBP = config.EHBPConfig{Enabled: true, MaxRequestBytes: 4 << 20}
		c.RouterBackend = config.RouterBackendConfig{
			Enabled:             true,
			BaseURL:             upstreamURL,
			APIKey:              "tee-secret",
			TimeoutSeconds:      10,
			MaxConcurrency:      4,
			PerModelConcurrency: 2,
			Models: []config.RouterBackendModelConfig{{
				ID:              "tee-model-a",
				UpstreamID:      "tee-upstream",
				MaxOutputTokens: 1024,
				ContextWindow:   65536,
				EHBPEnabled:     true,
				EHBPUpstreamURL: upstreamURL,
			}},
		}
	})
	return s, h
}

func makeRegionalReq(method, path, remoteAddr, realIP, ingress, bearer string) *http.Request {
	r := httptest.NewRequest(method, path, nil)
	r.RemoteAddr = remoteAddr
	if realIP != "" {
		r.Header.Set("X-Real-IP", realIP)
	}
	if ingress != "" {
		r.Header.Set(malibuIngressHeader, ingress)
	}
	if bearer != "" {
		r.Header.Set("Authorization", "Bearer "+bearer)
	}
	return r
}

func assertRetryAfterInt(t *testing.T, rec *httptest.ResponseRecorder) {
	t.Helper()
	ra := rec.Header().Get("Retry-After")
	n, err := strconv.Atoi(ra)
	if err != nil || n < 1 {
		t.Fatalf("expected positive integer Retry-After on 429, got %q (err=%v)", ra, err)
	}
}

func TestRegionalIngressHeaderTrust(t *testing.T) {
	up := newAttestationUpstream(t, http.StatusOK, "application/json", testAttestationBody)
	s, h := newRegionalTestServer(t, up.srv.URL)

	// Forged X-Malibu-Ingress: regional from a non-Caddy peer must be ignored
	// and fall back to the 60 RPM per-IP limit.
	for i := 0; i < publicStatsRPM; i++ {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, makeRegionalReq(http.MethodGet, ehbpAttestationPath, "198.51.100.7:12345", "198.51.100.7", "regional", ""))
		if rec.Code != http.StatusOK {
			t.Fatalf("forged req %d status=%d body=%s", i, rec.Code, rec.Body.String())
		}
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, makeRegionalReq(http.MethodGet, ehbpAttestationPath, "198.51.100.7:12345", "198.51.100.7", "regional", ""))
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("forged header bypassed 60 RPM limit: status=%d", rec.Code)
	}
	assertRetryAfterInt(t, rec)

	// Non-exact values and multiple header values from trusted Caddy must be ignored.
	for _, tc := range []struct {
		name string
		vals []string
	}{
		{"uppercase", []string{"Regional"}},
		{"trailing_space", []string{"regional "}},
		{"multi_value", []string{"other", "regional"}},
		{"duplicate_regional", []string{"regional", "regional"}},
	} {
		r := httptest.NewRequest(http.MethodGet, ehbpAttestationPath, nil)
		r.RemoteAddr = "172.30.250.2:443"
		for _, v := range tc.vals {
			r.Header.Add(malibuIngressHeader, v)
		}
		if s.isTrustedRegionalIngress(r) {
			t.Fatalf("case %s should not be trusted as regional ingress", tc.name)
		}
	}

	// Exact single header from trusted Caddy peer is trusted.
	okReq := makeRegionalReq(http.MethodGet, ehbpAttestationPath, "172.30.250.2:443", "203.0.113.10", "regional", "")
	if !s.isTrustedRegionalIngress(okReq) {
		t.Fatal("expected trusted Caddy request with exact X-Malibu-Ingress: regional to be trusted")
	}
}

func TestRegionalAttestationPerKeyIsolationAndKeylessBudget(t *testing.T) {
	up := newAttestationUpstream(t, http.StatusOK, "application/json", testAttestationBody)
	s, h := newRegionalTestServer(t, up.srv.URL)

	keyA, _ := createTestRegionalKey(t, s, "acct_reg_a", "reg_a")
	keyB, _ := createTestRegionalKey(t, s, "acct_reg_b", "reg_b")

	// Key A exhausts its own 60 RPM bucket behind the shared regional proxy IP.
	for i := 0; i < publicStatsRPM; i++ {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, makeRegionalReq(http.MethodGet, ehbpAttestationPath, "172.30.250.2:443", "203.0.113.1", "regional", keyA))
		if rec.Code != http.StatusOK {
			t.Fatalf("keyA req %d status=%d body=%s", i, rec.Code, rec.Body.String())
		}
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, makeRegionalReq(http.MethodGet, ehbpAttestationPath, "172.30.250.2:443", "203.0.113.1", "regional", keyA))
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("keyA expected 429, got %d", rec.Code)
	}
	assertRetryAfterInt(t, rec)

	// Key B on the same regional proxy IP is completely unaffected.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, makeRegionalReq(http.MethodGet, ehbpAttestationPath, "172.30.250.2:443", "203.0.113.1", "regional", keyB))
	if rec.Code != http.StatusOK {
		t.Fatalf("keyB should not be blocked by keyA, got %d body=%s", rec.Code, rec.Body.String())
	}

	// Fake/unverified bearer tokens share the single keyless bucket and never
	// bloat publicStatsLimits.buckets with per-token entries.
	s.publicStatsLimits.mu.Lock()
	bucketsBefore := len(s.publicStatsLimits.buckets)
	s.publicStatsLimits.mu.Unlock()

	for i := 0; i < regionalAttestationKeylessRPM; i++ {
		bearer := ""
		if i%2 == 0 {
			bearer = "mp_fake_token_" + strconv.Itoa(i)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, makeRegionalReq(http.MethodGet, ehbpAttestationPath, "172.30.250.2:443", "203.0.113.1", "regional", bearer))
		if rec.Code != http.StatusOK {
			t.Fatalf("keyless/fake req %d status=%d body=%s", i, rec.Code, rec.Body.String())
		}
	}
	s.publicStatsLimits.mu.Lock()
	bucketsAfter := len(s.publicStatsLimits.buckets)
	s.publicStatsLimits.mu.Unlock()
	if bucketsAfter != bucketsBefore+1 {
		t.Fatalf("expected fake bearers to share 1 keyless bucket (delta=1), before=%d after=%d", bucketsBefore, bucketsAfter)
	}

	// Next keyless request trips 429 with integer Retry-After.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, makeRegionalReq(http.MethodGet, ehbpAttestationPath, "172.30.250.2:443", "203.0.113.1", "regional", ""))
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("keyless regional attestation expected 429 after %d, got %d", regionalAttestationKeylessRPM, rec.Code)
	}
	assertRetryAfterInt(t, rec)

	// Key B still succeeds even after keyless regional bucket is drained.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, makeRegionalReq(http.MethodGet, ehbpAttestationPath, "172.30.250.2:443", "203.0.113.1", "regional", keyB))
	if rec.Code != http.StatusOK {
		t.Fatalf("keyB should remain unaffected when keyless bucket is exhausted, got %d", rec.Code)
	}
	// Never forward client Authorization upstream.
	if up.sawAuth.Load() {
		t.Fatal("upstream attestation endpoint unexpectedly received client Authorization header")
	}
}

func TestRegionalUpstreamEvidencePerKeyIsolation(t *testing.T) {
	evidenceBody := `{"evidence":"ok"}`
	sum := sha256.Sum256([]byte(evidenceBody))
	digest := "sha256:" + hex.EncodeToString(sum[:])

	id, err := ehbp.NewIdentity()
	if err != nil {
		t.Fatal(err)
	}
	cfgBytes, err := id.MarshalConfig()
	if err != nil {
		t.Fatal(err)
	}
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == upstreamEvidencePathPrefix+digest:
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, evidenceBody)
		case r.URL.Path == ehbp.KeysPath:
			w.Header().Set("Content-Type", ehbp.KeysMediaType)
			_, _ = w.Write(cfgBytes)
		default:
			writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": []any{}})
		}
	}))
	t.Cleanup(up.Close)

	s, h := newRegionalTestServer(t, up.URL)
	keyA, _ := createTestRegionalKey(t, s, "acct_ev_a", "ev_a")
	keyB, _ := createTestRegionalKey(t, s, "acct_ev_b", "ev_b")

	path := upstreamEvidencePathPrefix + digest
	for i := 0; i < publicStatsRPM; i++ {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, makeRegionalReq(http.MethodGet, path, "172.30.250.2:443", "203.0.113.2", "regional", keyA))
		if rec.Code != http.StatusOK {
			t.Fatalf("keyA evidence req %d status=%d body=%s", i, rec.Code, rec.Body.String())
		}
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, makeRegionalReq(http.MethodGet, path, "172.30.250.2:443", "203.0.113.2", "regional", keyA))
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("keyA evidence expected 429, got %d", rec.Code)
	}
	assertRetryAfterInt(t, rec)

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, makeRegionalReq(http.MethodGet, path, "172.30.250.2:443", "203.0.113.2", "regional", keyB))
	if rec.Code != http.StatusOK {
		t.Fatalf("keyB evidence should not be drained by keyA, got %d body=%s", rec.Code, rec.Body.String())
	}
}

func TestRegionalModelsBudgetAndMainSiteUnchanged(t *testing.T) {
	up := newAttestationUpstream(t, http.StatusOK, "application/json", testAttestationBody)
	s, h := newRegionalTestServer(t, up.srv.URL)
	keyA, _ := createTestRegionalKey(t, s, "acct_mod_a", "mod_a")

	// Main site (no X-Malibu-Ingress header from trusted Caddy) stays at 60 RPM per IP.
	for i := 0; i < publicStatsRPM; i++ {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, makeRegionalReq(http.MethodGet, "/v1/models", "172.30.250.2:443", "198.51.100.55", "", ""))
		if rec.Code != http.StatusOK {
			t.Fatalf("main /v1/models req %d status=%d body=%s", i, rec.Code, rec.Body.String())
		}
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, makeRegionalReq(http.MethodGet, "/v1/models", "172.30.250.2:443", "198.51.100.55", "", ""))
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("main /v1/models expected 429 at %d, got %d", publicStatsRPM+1, rec.Code)
	}
	assertRetryAfterInt(t, rec)

	// Regional keyless /v1/models uses dedicated higher budget (600 RPM).
	for i := 0; i < regionalPublicModelsKeylessRPM; i++ {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, makeRegionalReq(http.MethodGet, "/v1/models", "172.30.250.2:443", "203.0.113.9", "regional", ""))
		if rec.Code != http.StatusOK {
			t.Fatalf("regional /v1/models req %d status=%d body=%s", i, rec.Code, rec.Body.String())
		}
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, makeRegionalReq(http.MethodGet, "/v1/models", "172.30.250.2:443", "203.0.113.9", "regional", ""))
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("regional /v1/models expected 429 after %d, got %d", regionalPublicModelsKeylessRPM, rec.Code)
	}
	assertRetryAfterInt(t, rec)

	// Authenticated regional /v1/models bypasses the exhausted keyless bucket.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, makeRegionalReq(http.MethodGet, "/v1/models", "172.30.250.2:443", "203.0.113.9", "regional", keyA))
	if rec.Code != http.StatusOK {
		t.Fatalf("authenticated regional /v1/models should bypass keyless bucket, got %d body=%s", rec.Code, rec.Body.String())
	}
}

func TestRegionalSwitchHoldIsolationAndKeylessCap(t *testing.T) {
	up := newAttestationUpstream(t, http.StatusOK, "application/json", testAttestationBody)
	s, _ := newRegionalTestServer(t, up.srv.URL)
	s.replicationFence.hooks.Peer = &SwitchPeer{Serving: func(context.Context) bool { return false }}

	keyA, _ := createTestRegionalKey(t, s, "acct_sw_a", "sw_a")
	keyB, _ := createTestRegionalKey(t, s, "acct_sw_b", "sw_b")

	// Add a second API key to acct_sw_a to verify same-account keys share the cap.
	rawKeyA2, rowA2, err := s.keyMgr.Generate("acct_sw_a")
	if err != nil {
		t.Fatal(err)
	}
	rowA2.KeyID = "key_sw_a2"
	if err := s.store.CreateAPIKey(context.Background(), rowA2); err != nil {
		t.Fatal(err)
	}

	reqA := makeRegionalReq(http.MethodPost, "/v1/chat/completions", "172.30.250.2:443", "203.0.113.99", "regional", keyA)
	reqA2 := makeRegionalReq(http.MethodPost, "/v1/chat/completions", "172.30.250.2:443", "203.0.113.99", "regional", rawKeyA2)
	reqB := makeRegionalReq(http.MethodPost, "/v1/chat/completions", "172.30.250.2:443", "203.0.113.99", "regional", keyB)
	reqKeyless := makeRegionalReq(http.MethodPost, "/v1/chat/completions", "172.30.250.2:443", "203.0.113.99", "regional", "")
	reqFake := makeRegionalReq(http.MethodPost, "/v1/chat/completions", "172.30.250.2:443", "203.0.113.99", "regional", "mp_invalid")
	reqForged := makeRegionalReq(http.MethodPost, "/v1/chat/completions", "198.51.100.88:5555", "203.0.113.99", "regional", keyA)

	clientA := s.switchClientKey(reqA)
	clientA2 := s.switchClientKey(reqA2)
	clientB := s.switchClientKey(reqB)
	clientKeyless := s.switchClientKey(reqKeyless)
	clientFake := s.switchClientKey(reqFake)
	clientForged := s.switchClientKey(reqForged)

	if clientA != clientA2 {
		t.Fatalf("same account should share switch-hold key: %q vs %q", clientA, clientA2)
	}
	if clientA == clientB {
		t.Fatalf("distinct regional accounts must not share switch-hold key: %q", clientA)
	}
	if clientKeyless != switchRegionalKeylessClientKey || clientFake != switchRegionalKeylessClientKey {
		t.Fatalf("keyless/fake must use bounded regional keyless key, got %q / %q", clientKeyless, clientFake)
	}
	if clientForged != signupIPKey("198.51.100.88") {
		t.Fatalf("forged regional header from untrusted peer should use peer IP key, got %q", clientForged)
	}

	// Verify bounded keyless limits cannot exhaust the global caps.
	kHeld, kFwd, kBytes := switchClientLimits(clientKeyless)
	if kHeld >= switchClientMaxHeld || kFwd >= switchClientMaxForwards || kBytes >= switchClientMaxBodies {
		t.Fatalf("expected regional keyless caps strictly below standard client caps, got held=%d fwd=%d bytes=%d", kHeld, kFwd, kBytes)
	}
	aHeld, aFwd, aBytes := switchClientLimits(clientA)
	if aHeld != switchClientMaxHeld || aFwd != switchClientMaxForwards || aBytes != switchClientMaxBodies {
		t.Fatalf("expected standard caps for authenticated account, got held=%d fwd=%d bytes=%d", aHeld, aFwd, aBytes)
	}

	// Saturate account A's held and forward caps; account B must still be allowed.
	s.replicationFence.fenced.Store(true)
	s.switchHold.begin(30 * time.Second)
	s.switchHold.mu.Lock()
	s.switchHold.clientLocked(clientA).held = switchClientMaxHeld
	s.switchHold.clientLocked(clientKeyless).held = kHeld
	s.switchHold.mu.Unlock()

	if ans, _ := s.awaitSwitch(httptest.NewRecorder(), reqA); ans != switchRefuse {
		t.Fatalf("expected saturated account A to be refused, got %v", ans)
	}
	if ans, _ := s.awaitSwitch(httptest.NewRecorder(), reqKeyless); ans != switchRefuse {
		t.Fatalf("expected saturated keyless regional bucket to be refused, got %v", ans)
	}

	// Turn forwarding on: account A saturated at max forwards, account B still forwards
	// and leaves its exact forward slot cleanly.
	s.switchHold.mu.Lock()
	s.switchHold.forwarding = true
	s.switchHold.clientLocked(clientA).forwards = switchClientMaxForwards
	s.switchHold.clientLocked(clientKeyless).forwards = kFwd
	s.switchHold.mu.Unlock()

	if ans, _ := s.awaitSwitch(httptest.NewRecorder(), reqA); ans != switchRefuse {
		t.Fatalf("expected saturated account A forward to be refused, got %v", ans)
	}
	if ans, _ := s.awaitSwitch(httptest.NewRecorder(), reqKeyless); ans != switchRefuse {
		t.Fatalf("expected saturated keyless forward to be refused, got %v", ans)
	}
	ansB, keyUsedB := s.awaitSwitch(httptest.NewRecorder(), reqB)
	if ansB != switchForward || keyUsedB != clientB {
		t.Fatalf("expected account B to forward with its own key, got ans=%v key=%q want=%q", ansB, keyUsedB, clientB)
	}
	// Simulate key B being revoked before forward completes; leaveForward must still
	// release the exact bucket returned by awaitSwitch.
	if err := s.store.RevokeAPIKey(context.Background(), "key_sw_b", "acct_sw_b", "req_revoke_b"); err != nil {
		t.Fatalf("revoke key_sw_b: %v", err)
	}
	s.leaveForward(keyUsedB)
	s.switchHold.mu.Lock()
	remForwards := s.switchHold.forwards
	_, exists := s.switchHold.clients[clientB]
	s.switchHold.mu.Unlock()
	if remForwards != 0 || exists {
		t.Fatalf("expected forward slot to be cleanly released after revoke, forwards=%d exists=%v", remForwards, exists)
	}

	// Verify PeerForwardHandler strips X-Malibu-Ingress before calling buyers.
	var sawIngress string
	pf := s.PeerForwardHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawIngress = r.Header.Get(malibuIngressHeader)
		w.WriteHeader(http.StatusOK)
	}), func() bool { return true })
	fwdReq := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{}`))
	fwdReq.Header.Set(PeerClientIPHeader, "203.0.113.5")
	fwdReq.Header.Set(malibuIngressHeader, "regional")
	fwdRec := httptest.NewRecorder()
	s.replicationFence.fenced.Store(false)
	pf.ServeHTTP(fwdRec, fwdReq)
	if fwdRec.Code != http.StatusOK || sawIngress != "" {
		t.Fatalf("expected PeerForwardHandler to strip X-Malibu-Ingress, code=%d saw=%q", fwdRec.Code, sawIngress)
	}
}
