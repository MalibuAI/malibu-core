package router

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/augstar/macprovider-gateway/internal/auth"
	"github.com/augstar/macprovider-gateway/internal/config"
)

// malibu-core#40: clean X-Malibu-* wire branding with backward compatibility.

func TestNormalizeMalibuAliasRequestHeadersFoldsAliases(t *testing.T) {
	for _, pair := range malibuRequestHeaderAliases {
		malibuKey, legacyKey := pair[0], pair[1]
		h := http.Header{}
		h.Set(malibuKey, " v1 ")
		if conflict := normalizeMalibuAliasRequestHeaders(h); conflict != "" {
			t.Fatalf("%s: unexpected conflict %q", malibuKey, conflict)
		}
		if got := h.Values(legacyKey); len(got) != 1 || got[0] != " v1 " {
			t.Fatalf("%s: legacy %s=%q", malibuKey, legacyKey, got)
		}
		if got := h.Values(malibuKey); len(got) != 0 {
			t.Fatalf("%s: alias kept after fold: %q", malibuKey, got)
		}
	}
}

func TestNormalizeMalibuAliasRequestHeadersIdenticalValuesKeepLegacy(t *testing.T) {
	h := http.Header{}
	h.Set(privacyModeHeader, "strict")
	h.Set("X-Malibu-Privacy-Mode", " strict ")
	if conflict := normalizeMalibuAliasRequestHeaders(h); conflict != "" {
		t.Fatalf("unexpected conflict %q", conflict)
	}
	if got := h.Values(privacyModeHeader); len(got) != 1 || got[0] != "strict" {
		t.Fatalf("legacy=%q", got)
	}
	if h.Get("X-Malibu-Privacy-Mode") != "" {
		t.Fatal("alias kept after fold")
	}
}

func TestNormalizeMalibuAliasRequestHeadersFailsClosed(t *testing.T) {
	for _, pair := range malibuRequestHeaderAliases {
		malibuKey, legacyKey := pair[0], pair[1]
		cases := map[string]func(http.Header){
			"conflicting values": func(h http.Header) {
				h.Set(legacyKey, "a")
				h.Set(malibuKey, "b")
			},
			"repeated alias": func(h http.Header) {
				h.Add(malibuKey, "a")
				h.Add(malibuKey, "a")
			},
			"repeated legacy with alias": func(h http.Header) {
				h.Add(legacyKey, "a")
				h.Add(legacyKey, "a")
				h.Set(malibuKey, "a")
			},
		}
		for name, setup := range cases {
			h := http.Header{}
			setup(h)
			if conflict := normalizeMalibuAliasRequestHeaders(h); conflict != malibuKey {
				t.Fatalf("%s %s: conflict=%q, want %q", malibuKey, name, conflict, malibuKey)
			}
		}
	}
	if conflict := normalizeMalibuAliasRequestHeaders(nil); conflict != "" {
		t.Fatalf("nil header conflict=%q", conflict)
	}
}

func TestNormalizeMalibuAliasRequestHeadersLegacyOnlyUntouched(t *testing.T) {
	h := http.Header{}
	h.Add(poolSelectHeader, "a")
	h.Add(poolSelectHeader, "b")
	if conflict := normalizeMalibuAliasRequestHeaders(h); conflict != "" {
		t.Fatalf("legacy-only conflict=%q", conflict)
	}
	if got := h.Values(poolSelectHeader); len(got) != 2 {
		t.Fatalf("legacy-only values changed: %q", got)
	}
}

func TestMiddlewareRejectsConflictingMalibuAlias(t *testing.T) {
	h, _, _, _ := newTestHarness(t, fakeOAuth{})
	for _, path := range []string{"/v1/chat/completions", "/v1/models"} {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{}`))
		if path == "/v1/models" {
			req = httptest.NewRequest(http.MethodGet, path, nil)
		}
		req.Header.Set(privacyModeHeader, "standard")
		req.Header.Set("X-Malibu-Privacy-Mode", "strict")
		resp := httptest.NewRecorder()
		h.ServeHTTP(resp, req)
		if resp.Code != http.StatusBadRequest {
			t.Fatalf("%s status=%d body=%s", path, resp.Code, resp.Body.String())
		}
		var body struct {
			Error struct {
				Type    string `json:"type"`
				Code    string `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal(resp.Body.Bytes(), &body); err != nil {
			t.Fatalf("%s json: %v", path, err)
		}
		if body.Error.Type != "invalid_request_error" || body.Error.Code != "conflicting_header_alias" || !strings.Contains(body.Error.Message, "X-Malibu-Privacy-Mode") {
			t.Fatalf("%s error=%+v", path, body.Error)
		}
		if resp.Header().Get("X-Request-ID") == "" {
			t.Fatalf("%s missing X-Request-ID", path)
		}
	}
}

func TestInternalHeaderStripCoversMalibuNamespace(t *testing.T) {
	for _, key := range []string{
		"X-Malibu-Internal-Conv",
		"X-Malibu-Internal-Engine",
		"x-malibu-internal-anything",
		"X-Malibu-Prepaid-Reservation",
		"X-Malibu-Traffic-Class",
		"X-MacProvider-Internal-Conv",
		"X-MacProvider-Prepaid-Hold",
	} {
		if !isInternalMacProviderHeader(key) {
			t.Fatalf("%s must be stripped at ingress", key)
		}
	}
	for _, key := range []string{"X-Malibu-Trust", "X-Malibu-Sort", "X-Malibu-Privacy-Mode", "X-Malibu-Pool-Select", "X-Malibu-Swarm-Id"} {
		if isInternalMacProviderHeader(key) {
			t.Fatalf("%s is buyer-facing and must not be stripped", key)
		}
	}
	h := http.Header{}
	h.Set("X-Malibu-Internal-Conv", "conv:attacker")
	h.Set("X-Malibu-Traffic-Class", "unlimited")
	h.Set("X-Malibu-Trust", "tee")
	stripped := stripInternalMacProviderHeaders(h)
	if len(stripped) != 2 || h.Get("X-Malibu-Internal-Conv") != "" || h.Get("X-Malibu-Traffic-Class") != "" || h.Get("X-Malibu-Trust") != "tee" {
		t.Fatalf("stripped=%v header=%v", stripped, h)
	}
}

func TestMirrorMalibuResponseHeadersIsAuthoritative(t *testing.T) {
	h := http.Header{}
	for i, pair := range malibuResponseHeaderMirrors {
		h.Set(pair[0], "legacy-value-"+strconv.Itoa(i))
	}
	h.Set(routeTraceResponseHeader, "v=1; phase=interactive; basis=measured; evidence=fresh; engine=vllm_cuda; latency=low")
	h.Set(engineResponseHeader, "mlx_cache")
	h.Set("X-Malibu-Privacy-Class", "spoofed")
	// Upstream-supplied mirrors must never survive: present ones are
	// overwritten from the legacy header, orphan ones removed.
	h.Set("X-Malibu-Engine", "spoofed")
	h.Set("X-Malibu-Route-Trace", "spoofed")
	mirrorMalibuResponseHeaders(h)
	for _, pair := range malibuResponseHeaderMirrors {
		if got, want := h.Get(pair[1]), h.Get(pair[0]); got != want || got == "" {
			t.Fatalf("%s=%q, want %q", pair[1], got, want)
		}
	}

	orphan := http.Header{}
	for _, pair := range malibuResponseHeaderMirrors {
		orphan.Set(pair[1], "spoofed")
	}
	mirrorMalibuResponseHeaders(orphan)
	if len(orphan) != 0 {
		t.Fatalf("orphan mirrors kept: %v", orphan)
	}
	mirrorMalibuResponseHeaders(nil)
}

// malibu-core#338: a repeated legacy header mirrors every value, in order,
// and an empty legacy value clears the mirror.
func TestMirrorMalibuResponseHeadersCopiesEveryValue(t *testing.T) {
	h := http.Header{}
	h.Add(privacyClassHeader, "c1")
	h.Add(privacyClassHeader, "c2")
	h.Set(idlessDedupeHeader, "")
	h.Set("X-Malibu-Dedupe", "spoofed")
	mirrorMalibuResponseHeaders(h)
	if got := h.Values("X-Malibu-Privacy-Class"); len(got) != 2 || got[0] != "c1" || got[1] != "c2" {
		t.Fatalf("X-Malibu-Privacy-Class=%q", got)
	}
	if h.Values("X-Malibu-Dedupe") != nil {
		t.Fatalf("empty legacy kept a mirror: %v", h)
	}
	// The mirror is a copy: changing it leaves the legacy values alone.
	h["X-Malibu-Privacy-Class"][0] = "changed"
	if h.Get(privacyClassHeader) != "c1" {
		t.Fatal("mirror aliases the legacy slice")
	}
	// An empty first value does not hide a later one.
	e := http.Header{}
	e.Add(privacyAssuranceHeader, "")
	e.Add(privacyAssuranceHeader, "a2")
	mirrorMalibuResponseHeaders(e)
	if got := e.Values("X-Malibu-Privacy-Assurance"); len(got) != 2 || got[1] != "a2" {
		t.Fatalf("X-Malibu-Privacy-Assurance=%q", got)
	}
	// The receipt is never mirrored (SPEC-015 AC-15 header budget).
	r := http.Header{}
	r.Set("X-MacProvider-Receipt", "receipt")
	mirrorMalibuResponseHeaders(r)
	if len(r) != 1 {
		t.Fatalf("receipt mirrored: %v", r)
	}
}

// Every mirror is the legacy name with X-MacProvider- swapped for X-Malibu-,
// mirrors no name twice, and stays inside the gateway-owned namespace.
func TestMalibuResponseHeaderMirrorsNaming(t *testing.T) {
	seen := map[string]bool{}
	for _, pair := range malibuResponseHeaderMirrors {
		legacy, mirror := pair[0], pair[1]
		if !strings.HasPrefix(legacy, "X-MacProvider-") {
			t.Fatalf("legacy %q", legacy)
		}
		if want := "X-Malibu-" + strings.TrimPrefix(legacy, "X-MacProvider-"); mirror != want {
			t.Fatalf("mirror %q, want %q", mirror, want)
		}
		if seen[strings.ToLower(legacy)] {
			t.Fatalf("duplicate %q", legacy)
		}
		seen[strings.ToLower(legacy)] = true
		if !isUpstreamMalibuResponseHeaderDropped(mirror) {
			t.Fatalf("%s is not dropped from upstream responses", mirror)
		}
	}
	if seen["x-macprovider-receipt"] {
		t.Fatal("X-MacProvider-Receipt must not be mirrored (SPEC-015 AC-15 header budget)")
	}
	for _, name := range []string{"X-MacProvider-Streaming-Mode", "X-MacProvider-Model-Disclosure", "X-MacProvider-Pool-Manifest-Core-Digest", "X-MacProvider-Privacy-Class", "X-MacProvider-Privacy-Assurance", "X-MacProvider-Response-Encryption", "X-MacProvider-Requested-Privacy-Mode", "X-MacProvider-Effective-Privacy-Outcome", "X-MacProvider-Request-Encryption-Scope", "X-MacProvider-Relay-Blind-Retry-Action", "X-MacProvider-Dedupe", "X-MacProvider-Gateway-FirstByte-Unix-Ms"} {
		if !seen[strings.ToLower(name)] {
			t.Fatalf("%s has no mirror", name)
		}
	}
}

// The new mirrors reach the buyer through the boundary writer like the
// original four: a gateway-set relay-blind success and a validated upstream
// streaming mode both arrive under both names.
func TestScrubWriterMirrorsRemainingLegacyHeaders(t *testing.T) {
	rec := httptest.NewRecorder()
	w := &scrubProviderIdentityWriter{ResponseWriter: rec}
	relayBlindHeaders(w.Header(), true)
	w.Header().Set(privacyClassHeader, privacyClassV1)
	src := http.Header{}
	src.Set(streamingModeResponseHeader, streamingModeValues[0])
	src.Set("X-Malibu-Streaming-Mode", "spoofed")
	copyCleanHeaders(w.Header(), src)
	w.WriteHeader(http.StatusOK)
	got := rec.Result().Header
	for legacy, mirror := range map[string]string{
		relayBlindRequestedHeader:                "X-Malibu-Requested-Privacy-Mode",
		relayBlindEffectiveHeader:                "X-Malibu-Effective-Privacy-Outcome",
		"X-MacProvider-Request-Encryption-Scope": "X-Malibu-Request-Encryption-Scope",
		privacyClassHeader:                       "X-Malibu-Privacy-Class",
	} {
		if v := got.Get(legacy); v == "" || got.Get(mirror) != v {
			t.Fatalf("%s=%q %s=%q", legacy, v, mirror, got.Get(mirror))
		}
	}
	if got.Get(streamingModeResponseHeader) != streamingModeValues[0] || got.Get("X-Malibu-Streaming-Mode") != streamingModeValues[0] {
		t.Fatalf("streaming mode legacy=%q mirror=%q", got.Get(streamingModeResponseHeader), got.Get("X-Malibu-Streaming-Mode"))
	}
}

func TestScrubWriterMirrorsMalibuHeadersOnEveryWritePath(t *testing.T) {
	paths := map[string]func(w http.ResponseWriter){
		"WriteHeader": func(w http.ResponseWriter) { w.WriteHeader(http.StatusTooManyRequests) },
		"Write":       func(w http.ResponseWriter) { _, _ = w.Write([]byte("data: x\n\n")) },
		"Flush":       func(w http.ResponseWriter) { w.(http.Flusher).Flush() },
	}
	for name, write := range paths {
		rec := httptest.NewRecorder()
		w := &scrubProviderIdentityWriter{ResponseWriter: rec}
		w.Header().Set(engineResponseHeader, "vllm_loopback")
		w.Header().Set(privacyModeHeader, "standard")
		w.Header().Set("X-Malibu-Route-Trace", "spoofed")
		w.Header().Set("X-MacProvider-Provider", "provider-secret")
		write(w)
		got := rec.Result().Header
		if got.Get("X-Malibu-Engine") != "vllm_loopback" || got.Get(engineResponseHeader) != "vllm_loopback" {
			t.Fatalf("%s: engine headers=%v", name, got)
		}
		if got.Get("X-Malibu-Privacy-Mode") != "standard" || got.Get(privacyModeHeader) != "standard" {
			t.Fatalf("%s: privacy headers=%v", name, got)
		}
		if got.Get("X-Malibu-Route-Trace") != "" || got.Get("X-MacProvider-Provider") != "" {
			t.Fatalf("%s: spoofed/identity header leaked: %v", name, got)
		}
	}
}

func TestSanitizeModelEntryOwnedByNormalizesToMalibu(t *testing.T) {
	for _, in := range []string{"macprovider", "malibu"} {
		got, ok := sanitizeModelEntryValue("owned_by", in)
		if !ok || got != "malibu" {
			t.Fatalf("owned_by %q -> %v ok=%v", in, got, ok)
		}
	}
	for _, in := range []any{"openai", "", float64(1), nil} {
		if _, ok := sanitizeModelEntryValue("owned_by", in); ok {
			t.Fatalf("owned_by %#v must be dropped", in)
		}
	}
	// malibu-core#338: an explicit legacy "macprovider" in static routed or
	// media config reports "malibu"; any other operator value is kept.
	for in, want := range map[string]string{"": "malibu", "  ": "malibu", "macprovider": "malibu", " MacProvider ": "malibu", "malibu": "malibu", "zai": "zai", " openai ": "openai", "macprovider-labs": "macprovider-labs"} {
		if got := publicOwnedBy(in); got != want {
			t.Fatalf("publicOwnedBy(%q)=%q, want %q", in, got, want)
		}
		img := imageModelEntry(config.RouterBackendImageModelConfig{ID: "img", OwnedBy: in}, 1, nil)
		if img["owned_by"] != want {
			t.Fatalf("image owned_by %q -> %v, want %q", in, img["owned_by"], want)
		}
	}
	s := &Server{}
	for in, want := range map[string]string{"MACPROVIDER": "malibu", "": "malibu", "qwen": "qwen"} {
		e := s.buildRoutedModelEntry(config.RouterBackendModelConfig{ID: "m", OwnedBy: in}, 1, false, map[string]bool{})
		if e["owned_by"] != want {
			t.Fatalf("routed owned_by %q -> %v, want %q", in, e["owned_by"], want)
		}
	}
}

func TestPublicPausedCopyNamesMalibu(t *testing.T) {
	h, _, _, _ := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.KillSwitch.AllPublicAPI = true
	})
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{}`))
	resp := httptest.NewRecorder()
	h.ServeHTTP(resp, req)
	if resp.Code != http.StatusServiceUnavailable {
		t.Fatalf("status=%d body=%s", resp.Code, resp.Body.String())
	}
	body := resp.Body.String()
	if !strings.Contains(body, "public_api_paused") || !strings.Contains(body, "Malibu") || strings.Contains(strings.ToLower(body), "macprovider") {
		t.Fatalf("paused body=%s", body)
	}
}

func TestCopyCleanHeadersDropsUpstreamInternalMalibuHeaders(t *testing.T) {
	src := http.Header{}
	src.Set("X-Malibu-Internal-Conv", "conv:x")
	src.Set("X-Malibu-Prepaid-Hold", "h")
	src.Set("X-Malibu-Traffic-Class", "unlimited")
	src.Set("Content-Type", "application/json")
	dst := http.Header{}
	copyCleanHeaders(dst, src)
	for _, key := range []string{"X-Malibu-Internal-Conv", "X-Malibu-Prepaid-Hold", "X-Malibu-Traffic-Class"} {
		if dst.Get(key) != "" {
			t.Fatalf("%s forwarded to buyer: %v", key, dst)
		}
	}
	if dst.Get("Content-Type") != "application/json" {
		t.Fatalf("content-type dropped: %v", dst)
	}
}

func TestDiscoveredModelOwnedByMacProviderNormalizes(t *testing.T) {
	for _, raw := range []upstreamDiscoveredModel{
		{ID: "model-a", OwnedBy: "macprovider"},
		{ID: "model-b", OwnedBy: "MacProvider"},
		{ID: "model-c"},
	} {
		m, _ := convertDiscoveredModelWithPresence(raw, config.RouterBackendDiscoverySourceConfig{}, config.RouterBackendDiscoveryConfig{})
		if m.OwnedBy != "malibu" {
			t.Fatalf("%s owned_by=%q", raw.ID, m.OwnedBy)
		}
	}
	m, _ := convertDiscoveredModelWithPresence(upstreamDiscoveredModel{ID: "qwen/qwen3"}, config.RouterBackendDiscoverySourceConfig{}, config.RouterBackendDiscoveryConfig{})
	if m.OwnedBy != "qwen" {
		t.Fatalf("vendor owned_by=%q", m.OwnedBy)
	}
}

func TestCopyCleanHeadersDropsUpstreamMalibuMirrors(t *testing.T) {
	src := http.Header{}
	for _, pair := range malibuResponseHeaderMirrors {
		src.Set(pair[1], "spoofed")
	}
	for _, copyFn := range []func(dst, src http.Header){copyCleanHeaders, copyCleanHeadersWithoutPoolModelDisclosure} {
		dst := http.Header{}
		copyFn(dst, src)
		for _, pair := range malibuResponseHeaderMirrors {
			if dst.Get(pair[1]) != "" {
				t.Fatalf("upstream %s copied to buyer: %v", pair[1], dst)
			}
		}
	}
}

// An aliased conversation tag goes through the same validation as the legacy
// header: a whitespace-only X-Malibu-Conversation is refused exactly like a
// whitespace-only X-MacProvider-Conversation.
func TestMalibuConversationAliasValidatedLikeLegacy(t *testing.T) {
	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Coordinator.BuyerURL = "http://coordinator.test"
		cfg.Coordinator.OperatorURL = "http://operator.test"
		cfg.Routing.StickyEnabled = true
	})
	fullKey := createAccountAndKey(t, store, cfg, "acct_malibu_conv_alias")
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"llama","max_tokens":20,"messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer "+fullKey)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Malibu-Conversation", "   ")
	resp := httptest.NewRecorder()
	h.ServeHTTP(resp, req)
	if resp.Code != http.StatusBadRequest {
		t.Fatalf("status=%d body=%s, want 400", resp.Code, resp.Body.String())
	}
	assertErrorCode(t, resp.Body.String(), "invalid_conversation_tag")
}

// Only buyer routes (/v1/ and wallet-session management) fold or reject
// aliases; other routes never see a conflicting_header_alias 400.
func TestMalibuAliasScopedToBuyerRoutes(t *testing.T) {
	for path, want := range map[string]bool{
		"/v1/chat/completions":             true,
		"/v1/models":                       true,
		"/auth/wallet-sessions":            true,
		"/auth/wallet-sessions/ws_1":       true,
		"/auth/wallet-sessions/ws_1/usage": true,
		"/healthz":                         false,
		"/metrics":                         false,
		"/auth/github/callback":            false,
		"/admin/policy":                    false,
		"/v1":                              false,
	} {
		if got := malibuAliasRoute(path); got != want {
			t.Fatalf("malibuAliasRoute(%q)=%v want %v", path, got, want)
		}
	}
	h, _, _, _ := newTestHarness(t, fakeOAuth{})
	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	req.Header.Add("X-Malibu-Retry", "1")
	req.Header.Add("X-Malibu-Retry", "2")
	resp := httptest.NewRecorder()
	h.ServeHTTP(resp, req)
	if strings.Contains(resp.Body.String(), "conflicting_header_alias") {
		t.Fatalf("non-buyer route rejected alias: %d %s", resp.Code, resp.Body.String())
	}
}

func TestCopyCleanHeadersStillDropsLegacyInternalHeaders(t *testing.T) {
	src := http.Header{}
	for _, key := range []string{"X-MacProvider-Internal-Conv", "X-MacProvider-Prepaid-Hold", "X-MacProvider-Affiliate-Account-Id", "X-MacProvider-Github-User-Id", "X-MacProvider-Privacy-Posture-Verified-At"} {
		src.Set(key, "v")
	}
	dst := http.Header{}
	copyCleanHeaders(dst, src)
	if len(dst) != 0 {
		t.Fatalf("legacy internal headers copied to buyer: %v", dst)
	}
}

// Wallet-session signatures cover the semantic headers under their legacy
// names. A request that sends X-Malibu-Conversation / X-Malibu-Retry hashes
// identically, after the fold, to the same request with the legacy spelling,
// so an alias neither bypasses nor changes the signed headers.
func TestMalibuAliasSemanticHeadersHashMatchesLegacy(t *testing.T) {
	for _, route := range []string{"/v1/chat/completions", "/v1/responses", "/v1/messages"} {
		legacy := http.Header{}
		legacy.Set("Accept", "application/json")
		legacy.Set("X-MacProvider-Conversation", "conv-1")
		legacy.Set("X-MacProvider-Retry", "1")
		want, err := auth.SemanticHeadersSHA256Base64URL(route, legacy)
		if err != nil {
			t.Fatalf("%s legacy hash: %v", route, err)
		}
		alias := http.Header{}
		alias.Set("Accept", "application/json")
		alias.Set("X-Malibu-Conversation", " conv-1 ")
		alias.Set("X-Malibu-Retry", "1")
		unfolded, err := auth.SemanticHeadersSHA256Base64URL(route, alias)
		if err != nil {
			t.Fatalf("%s unfolded hash: %v", route, err)
		}
		if unfolded == want {
			t.Fatalf("%s: unfolded alias must not already match the legacy hash", route)
		}
		if conflict := normalizeMalibuAliasRequestHeaders(alias); conflict != "" {
			t.Fatalf("%s conflict %q", route, conflict)
		}
		got, err := auth.SemanticHeadersSHA256Base64URL(route, alias)
		if err != nil {
			t.Fatalf("%s folded hash: %v", route, err)
		}
		if got != want {
			t.Fatalf("%s: folded alias hash %s != legacy %s", route, got, want)
		}
	}
}

// malibu-core#338: every upstream X-Malibu-* response header is dropped on the
// buyer path unless allowlisted, so an upstream cannot pose as a gateway-set
// trust, privacy or billing claim. Gateway-set values already on dst survive.
func TestCopyCleanHeadersDropsUpstreamMalibuNamespace(t *testing.T) {
	spoofed := []string{
		"X-Malibu-Trust", "X-Malibu-TEE", "X-Malibu-Privacy-Mode", "X-Malibu-EHBP-Boundary",
		"X-Malibu-Video-Credits", "X-Malibu-Usage-Prompt-Tokens", "X-Malibu-Unserved-Tools",
		"X-Malibu-Made-Up-Claim", "x-malibu-lowercase",
	}
	src := http.Header{}
	for _, k := range spoofed {
		src[k] = []string{"spoofed"}
	}
	src.Set("Content-Type", "application/json")
	src.Set("X-Upstream-Other", "kept")
	for _, copyFn := range []func(dst, src http.Header){copyCleanHeaders, copyCleanHeadersWithoutPoolModelDisclosure, copyReceiptEligibleHeaders, copyReceiptEligibleHeadersWithoutPoolModelDisclosure} {
		dst := http.Header{}
		dst.Set(malibuTrustHeader, "tee")
		copyFn(dst, src)
		for _, k := range spoofed {
			if k == malibuTrustHeader {
				continue
			}
			if v := dst.Values(k); len(v) != 0 {
				t.Fatalf("upstream %s reached buyer: %v", k, v)
			}
		}
		if v := dst.Values(malibuTrustHeader); len(v) != 1 || v[0] != "tee" {
			t.Fatalf("gateway-set %s changed: %v", malibuTrustHeader, v)
		}
		if dst.Get("Content-Type") != "application/json" || dst.Get("X-Upstream-Other") != "kept" {
			t.Fatalf("non-Malibu headers dropped: %v", dst)
		}
	}
	if !isUpstreamMalibuResponseHeaderDropped("X-Malibu-Anything") || isUpstreamMalibuResponseHeaderDropped("X-MalibuX") {
		t.Fatal("namespace match wrong")
	}
}

// malibu-core#338: the mirrors republish only values the gateway set or
// validated. Every mirrored legacy header that has no validator is
// gateway-set only: an upstream copy of it never survives either header copy
// path, so it can never reach a mirror.
func TestGatewayOnlyMirroredHeadersNeverCopiedFromUpstream(t *testing.T) {
	validated := map[string]bool{
		strings.ToLower(privacyModeHeader):                    true, // set by the gateway; listed for completeness
		strings.ToLower(routeTraceResponseHeader):             true,
		strings.ToLower(engineResponseHeader):                 true,
		strings.ToLower(streamingModeResponseHeader):          true,
		strings.ToLower(poolModelDisclosureResponseHeader):    true,
		strings.ToLower(poolManifestCoreDigestResponseHeader): true,
	}
	src := http.Header{}
	for _, pair := range malibuResponseHeaderMirrors {
		src.Set(pair[0], "upstream-spoof")
		src.Set(pair[1], "upstream-spoof")
	}
	copies := map[string]func(dst, src http.Header){
		"copyCleanHeaders":                           copyCleanHeaders,
		"copyCleanHeadersWithoutPoolModelDisclosure": copyCleanHeadersWithoutPoolModelDisclosure,
		"copySanitizedErrorHeaders":                  func(dst, src http.Header) { copySanitizedErrorHeaders(dst, src, true) },
	}
	for name, copyFn := range copies {
		dst := http.Header{}
		copyFn(dst, src)
		for _, pair := range malibuResponseHeaderMirrors {
			if dst.Get(pair[1]) != "" {
				t.Fatalf("%s: upstream %s copied", name, pair[1])
			}
			if v := dst.Get(pair[0]); v != "" && !validated[strings.ToLower(pair[0])] {
				t.Fatalf("%s: unvalidated upstream %s=%q copied", name, pair[0], v)
			}
			// A validated header only survives with a value its validator
			// accepts; "upstream-spoof" is in no closed vocabulary.
			if v := dst.Get(pair[0]); v == "upstream-spoof" {
				t.Fatalf("%s: invalid upstream %s survived", name, pair[0])
			}
		}
	}
}

// SPEC-006-R038 item 5 (malibu-core#338): CORS exposes only the original four
// mirrors; none of the later mirrors becomes readable by browser scripts.
func TestCORSExposesOnlyOriginalMalibuMirrors(t *testing.T) {
	rec := httptest.NewRecorder()
	setCORSHeaders(rec.Header(), "https://console.malibu.tech")
	exposed := map[string]bool{}
	for _, name := range strings.Split(rec.Header().Get("Access-Control-Expose-Headers"), ",") {
		exposed[strings.ToLower(strings.TrimSpace(name))] = true
	}
	original := map[string]bool{"x-malibu-privacy-mode": true, "x-malibu-privacy-mode-disclosure": true, "x-malibu-route-trace": true, "x-malibu-engine": true}
	for _, pair := range malibuResponseHeaderMirrors {
		m := strings.ToLower(pair[1])
		if exposed[m] != original[m] {
			t.Fatalf("%s exposed=%v, want %v", pair[1], exposed[m], original[m])
		}
	}
}

// malibu-core#338: a mirror republishes only gateway-set or validated values
// because upstream response headers reach the buyer only through the
// filtering helpers (copyCleanHeadersFiltered, copySanitizedErrorHeaders,
// copyPublicUpstreamHeaders). This guard fails if code starts iterating an
// upstream response's headers, or copies one of its values onto a response,
// anywhere else in the package. It is a line-level check: a copy split
// across lines or through an alias of the request variable can slip past it,
// which TestGatewayOnlyMirroredHeadersNeverCopiedFromUpstream and the mirror
// table review cover.
func TestUpstreamResponseHeadersOnlyCopiedThroughFilters(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	// Any "range X.Header {" or "Header().Set/Add(..., X.Header.Get/Values("
	// where X is not the inbound request (r, req) is flagged; the filtering
	// helpers range over a plain http.Header parameter (src, h), not .Header.
	iterate := regexp.MustCompile(`range\s+([A-Za-z_][A-Za-z0-9_.]*)\.Header\s*\{`)
	direct := regexp.MustCompile(`Header\(\)\.(Set|Add)\([^)]*,\s*([A-Za-z_][A-Za-z0-9_.]*)\.Header\.(Get|Values)\(`)
	isRequest := func(ident string) bool { return ident == "r" || ident == "req" }
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for i, line := range strings.Split(string(b), "\n") {
			flagged := false
			if m := iterate.FindStringSubmatch(line); m != nil && !isRequest(m[1]) {
				flagged = true
			}
			if m := direct.FindStringSubmatch(line); m != nil && !isRequest(m[2]) {
				flagged = true
			}
			if flagged {
				t.Errorf("%s:%d copies upstream response headers outside the filtering helpers: %s", f, i+1, strings.TrimSpace(line))
			}
		}
	}
}
