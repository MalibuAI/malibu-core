package router

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/auth"
	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/storage"
)

func TestParseMalibuTrustHeader(t *testing.T) {
	cases := []struct {
		vals     []string
		wantTier string
		wantErr  bool
	}{
		{nil, trustTierStandard, false},
		{[]string{"standard"}, trustTierStandard, false},
		{[]string{" ZDR "}, trustTierZDR, false},
		{[]string{"relay-blind"}, trustTierRelayBlind, false},
		{[]string{"Tee"}, trustTierTEE, false},
		{[]string{""}, "", true},
		{[]string{"relay_blind"}, "", true},
		{[]string{"tee", "tee"}, "", true},
		{[]string{"tee,zdr"}, "", true},
	}
	for _, tc := range cases {
		r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		for _, v := range tc.vals {
			r.Header.Add(malibuTrustHeader, v)
		}
		tier, code, _ := parseMalibuTrustHeader(r)
		if tc.wantErr {
			if code != invalidTrustHeader || tier != "" {
				t.Fatalf("%q: tier=%q code=%q, want invalid_trust_header", tc.vals, tier, code)
			}
			continue
		}
		if code != "" || tier != tc.wantTier {
			t.Fatalf("%q: tier=%q code=%q, want %q", tc.vals, tier, code, tc.wantTier)
		}
	}
}

func TestReconcileTrustWithPrivacyMode(t *testing.T) {
	req := func(mode string) *http.Request {
		r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		if mode != "" {
			r.Header.Set(privacyModeHeader, mode)
		}
		return r
	}
	got, code, _ := reconcileTrustWithPrivacyMode(req(""), trustTierRelayBlind, "")
	if code != "" || got.Header.Get(privacyModeHeader) != privacyModeRelayBlindRequired {
		t.Fatalf("relay-blind maps to relay_blind_required: code=%q mode=%q", code, got.Header.Get(privacyModeHeader))
	}
	for _, tc := range []struct{ tier, mode, sort string }{
		{trustTierRelayBlind, "owned_provider", ""},
		{trustTierRelayBlind, "", sortModePrivacy},
		{trustTierTEE, privacyModeRelayBlindRequired, ""},
		{trustTierZDR, "owned_provider", ""},
	} {
		if _, code, _ := reconcileTrustWithPrivacyMode(req(tc.mode), tc.tier, tc.sort); code != invalidTrustHeader {
			t.Fatalf("%+v: code=%q, want invalid_trust_header", tc, code)
		}
	}
	for _, tier := range []string{trustTierStandard, trustTierTEE, trustTierZDR} {
		if _, code, _ := reconcileTrustWithPrivacyMode(req(privacyModePool), tier, ""); code != "" {
			t.Fatalf("%s with pool mode: code=%q", tier, code)
		}
	}
}

func trustTEEHarness(t *testing.T, ehbpEnabled bool) (*fallbackBillingHarness, *atomic.Int64, *atomic.Int64, *atomic.Int64) {
	t.Helper()
	var teeHits, otherHits, baseHits atomic.Int64
	tee := okUpstream(t, "from-tee", &teeHits)
	other := okUpstream(t, "leaked", &otherHits)
	base := okUpstream(t, "from-base", &baseHits)
	fh := newFallbackBillingHarness(t, "acct-trust-tee", func(cfg *config.Config) {
		cfg.Features.EHBP.Enabled = ehbpEnabled
		cfg.RouterBackend.Models = []config.RouterBackendModelConfig{
			{ID: "secure", UpstreamID: "secure", MaxOutputTokens: 1024, ContextWindow: 32768, BaseURL: base.URL},
			{
				ID: "secure-tee", UpstreamID: "secure", MaxOutputTokens: 1024, ContextWindow: 32768,
				EHBPEnabled: true, EHBPUpstreamURL: tee.URL,
				Upstreams: []config.RouterBackendUpstreamConfig{
					{BaseURL: tee.URL},
					{BaseURL: other.URL, VerifiedEquivalent: ptrBool(true)},
				},
			},
			{ID: "plain-only", UpstreamID: "plain-only", MaxOutputTokens: 1024, ContextWindow: 32768, BaseURL: other.URL},
		}
	})
	return fh, &teeHits, &otherHits, &baseHits
}

func TestMalibuTrustTEEResolvesBaseModelToTEERouteOnly(t *testing.T) {
	fh, teeHits, otherHits, baseHits := trustTEEHarness(t, true)
	rec := fh.send(t, `{"model":"secure","messages":[{"role":"user","content":"secret"}]}`, map[string]string{malibuTrustHeader: "tee"})
	if rec.Code != http.StatusOK || teeHits.Load() != 1 || otherHits.Load() != 0 || baseHits.Load() != 0 {
		t.Fatalf("tee: status=%d tee=%d other=%d base=%d body=%s", rec.Code, teeHits.Load(), otherHits.Load(), baseHits.Load(), rec.Body.String())
	}
	if got := rec.Header().Get(malibuTrustHeader); got != trustTierTEE {
		t.Fatalf("response %s = %q, want tee", malibuTrustHeader, got)
	}
	admitted, _ := fh.snapshot()
	if len(admitted) != 1 || admitted[0] != "secure-tee" {
		t.Fatalf("admitted = %v, want the -tee route billed", admitted)
	}
	// Without the header the base model is served as before.
	rec = fh.send(t, `{"model":"secure","messages":[{"role":"user","content":"hi"}]}`, nil)
	if rec.Code != http.StatusOK || baseHits.Load() != 1 || rec.Header().Get(malibuTrustHeader) != "" {
		t.Fatalf("standard: status=%d base=%d trust=%q", rec.Code, baseHits.Load(), rec.Header().Get(malibuTrustHeader))
	}
}

func TestMalibuTrustTEENeverFailsOverToNonTEELeg(t *testing.T) {
	var otherHits atomic.Int64
	teeFail := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "down"})
	}))
	t.Cleanup(teeFail.Close)
	other := okUpstream(t, "leaked", &otherHits)
	fh := newFallbackBillingHarness(t, "acct-trust-tee-legs", func(cfg *config.Config) {
		cfg.Features.EHBP.Enabled = true
		cfg.RouterBackend.Models = []config.RouterBackendModelConfig{{
			ID: "secure-tee", UpstreamID: "secure-tee", MaxOutputTokens: 1024, ContextWindow: 32768,
			EHBPEnabled: true, EHBPUpstreamURL: teeFail.URL,
			Upstreams: []config.RouterBackendUpstreamConfig{
				{BaseURL: teeFail.URL},
				{BaseURL: other.URL, VerifiedEquivalent: ptrBool(true), ZDR: true},
			},
		}}
	})
	rec := fh.send(t, `{"model":"secure-tee","messages":[{"role":"user","content":"secret"}]}`, map[string]string{malibuTrustHeader: "tee"})
	if rec.Code == http.StatusOK || otherHits.Load() != 0 {
		t.Fatalf("tee request reached a non-TEE leg: status=%d hits=%d body=%s", rec.Code, otherHits.Load(), rec.Body.String())
	}
	// Backward compatibility: an explicit -tee SKU without the header keeps
	// its configured failover.
	rec = fh.send(t, `{"model":"secure-tee","messages":[{"role":"user","content":"hi"}]}`, nil)
	if rec.Code != http.StatusOK || otherHits.Load() != 1 {
		t.Fatalf("explicit -tee without header: status=%d hits=%d body=%s", rec.Code, otherHits.Load(), rec.Body.String())
	}
}

func TestMalibuTrustTEEFailsClosedWithoutAttestedRoute(t *testing.T) {
	assertUnsatisfied := func(t *testing.T, fh *fallbackBillingHarness, body string, hits ...*atomic.Int64) {
		t.Helper()
		rec := fh.send(t, body, map[string]string{malibuTrustHeader: "tee"})
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), privacyModeUnsatisfied) {
			t.Fatalf("status=%d body=%s, want 400 privacy_mode_unsatisfied", rec.Code, rec.Body.String())
		}
		for _, h := range hits {
			if h.Load() != 0 {
				t.Fatalf("an upstream was reached: %d", h.Load())
			}
		}
		if admitted, _ := fh.snapshot(); len(admitted) != 0 {
			t.Fatalf("billing admitted %v", admitted)
		}
	}
	t.Run("no tee sibling", func(t *testing.T) {
		fh, tee, other, base := trustTEEHarness(t, true)
		assertUnsatisfied(t, fh, `{"model":"plain-only","messages":[{"role":"user","content":"x"}]}`, tee, other, base)
	})
	t.Run("ehbp disabled", func(t *testing.T) {
		fh, tee, other, base := trustTEEHarness(t, false)
		assertUnsatisfied(t, fh, `{"model":"secure","messages":[{"role":"user","content":"x"}]}`, tee, other, base)
	})
	t.Run("fleet model", func(t *testing.T) {
		fh, tee, other, base := trustTEEHarness(t, true)
		assertUnsatisfied(t, fh, `{"model":"qwen/qwen3.8-27b","messages":[{"role":"user","content":"x"}]}`, tee, other, base)
	})
	t.Run("models fallback drops non-tee candidates", func(t *testing.T) {
		fh, tee, other, base := trustTEEHarness(t, true)
		assertUnsatisfied(t, fh, `{"models":["plain-only","qwen/qwen3.8-27b"],"messages":[{"role":"user","content":"x"}]}`, tee, other, base)
	})
}

func TestMalibuTrustZDRUsesOnlyFlaggedLegs(t *testing.T) {
	var zdrHits, plainHits atomic.Int64
	zdr := okUpstream(t, "zdr", &zdrHits)
	plain := okUpstream(t, "plain", &plainHits)
	fh := newFallbackBillingHarness(t, "acct-trust-zdr", func(cfg *config.Config) {
		cfg.RouterBackend.Models = []config.RouterBackendModelConfig{
			{
				ID: "mixed", UpstreamID: "mixed", MaxOutputTokens: 1024, ContextWindow: 32768,
				Upstreams: []config.RouterBackendUpstreamConfig{
					{BaseURL: plain.URL},
					{BaseURL: zdr.URL, ZDR: true, VerifiedEquivalent: ptrBool(true)},
				},
			},
			{ID: "single-zdr", UpstreamID: "single-zdr", MaxOutputTokens: 1024, ContextWindow: 32768, BaseURL: zdr.URL, ZDR: true},
			{ID: "unflagged", UpstreamID: "unflagged", MaxOutputTokens: 1024, ContextWindow: 32768, BaseURL: plain.URL},
		}
	})
	for i, model := range []string{"mixed", "single-zdr", "mixed"} {
		rec := fh.send(t, `{"model":"`+model+`","messages":[{"role":"user","content":"x"}]}`, map[string]string{malibuTrustHeader: "zdr"})
		if rec.Code != http.StatusOK || zdrHits.Load() != int64(i+1) || plainHits.Load() != 0 {
			t.Fatalf("%s: status=%d zdr=%d plain=%d body=%s", model, rec.Code, zdrHits.Load(), plainHits.Load(), rec.Body.String())
		}
		if rec.Header().Get(malibuTrustHeader) != trustTierZDR {
			t.Fatalf("%s: missing trust response header", model)
		}
	}
	rec := fh.send(t, `{"model":"unflagged","messages":[{"role":"user","content":"x"}]}`, map[string]string{malibuTrustHeader: "zdr"})
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), privacyModeUnsatisfied) || plainHits.Load() != 0 {
		t.Fatalf("unflagged: status=%d plain=%d body=%s", rec.Code, plainHits.Load(), rec.Body.String())
	}
}

func TestMalibuTrustZDRAcceptsTEERoute(t *testing.T) {
	fh, teeHits, otherHits, baseHits := trustTEEHarness(t, true)
	rec := fh.send(t, `{"model":"secure","messages":[{"role":"user","content":"x"}]}`, map[string]string{malibuTrustHeader: "zdr"})
	if rec.Code != http.StatusOK || teeHits.Load() != 1 || otherHits.Load() != 0 || baseHits.Load() != 0 {
		t.Fatalf("zdr via tee: status=%d tee=%d other=%d base=%d body=%s", rec.Code, teeHits.Load(), otherHits.Load(), baseHits.Load(), rec.Body.String())
	}
}

func TestMalibuTrustRelayBlindRefusesPlaintext(t *testing.T) {
	fh, teeHits, otherHits, baseHits := trustTEEHarness(t, true)
	rec := fh.send(t, `{"model":"secure","messages":[{"role":"user","content":"x"}]}`, map[string]string{malibuTrustHeader: "relay-blind"})
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), privacyModeUnsatisfied) {
		t.Fatalf("relay-blind plaintext: status=%d body=%s", rec.Code, rec.Body.String())
	}
	if teeHits.Load()+otherHits.Load()+baseHits.Load() != 0 {
		t.Fatal("relay-blind plaintext reached an upstream")
	}
	rec = fh.send(t, `{"model":"secure","messages":[{"role":"user","content":"x"}]}`, map[string]string{malibuTrustHeader: "relay-blind", privacyModeHeader: "owned_provider"})
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), invalidTrustHeader) {
		t.Fatalf("conflict: status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestMalibuTrustAcrossEndpoints(t *testing.T) {
	fh, teeHits, otherHits, _ := trustTEEHarness(t, true)
	send := func(path, body, tier string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+fh.key)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(malibuTrustHeader, tier)
		rec := httptest.NewRecorder()
		fh.h.ServeHTTP(rec, req)
		return rec
	}
	rec := send("/v1/messages", `{"model":"secure","max_tokens":16,"messages":[{"role":"user","content":"x"}]}`, "tee")
	if rec.Code != http.StatusOK || teeHits.Load() != 1 {
		t.Fatalf("/v1/messages tee: status=%d tee=%d body=%s", rec.Code, teeHits.Load(), rec.Body.String())
	}
	rec = send("/v1/responses", `{"model":"secure","input":"x"}`, "tee")
	if rec.Code != http.StatusOK || teeHits.Load() != 2 {
		t.Fatalf("/v1/responses tee: status=%d tee=%d body=%s", rec.Code, teeHits.Load(), rec.Body.String())
	}
	rec = send("/v1/messages", `{"model":"plain-only","max_tokens":16,"messages":[{"role":"user","content":"x"}]}`, "tee")
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), `"type":"error"`) || !strings.Contains(rec.Body.String(), privacyModeUnsatisfied) {
		t.Fatalf("/v1/messages refusal must be Anthropic-shaped: status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = send("/v1/responses", `{"model":"secure","input":"x"}`, "bogus")
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), invalidTrustHeader) {
		t.Fatalf("/v1/responses invalid header: status=%d body=%s", rec.Code, rec.Body.String())
	}
	if otherHits.Load() != 0 {
		t.Fatal("a tee request reached the non-TEE leg")
	}
}

func TestRefuseMediaTrustTier(t *testing.T) {
	s := &Server{}
	for _, tc := range []struct {
		val  string
		ok   bool
		code string
	}{{"", true, ""}, {"standard", true, ""}, {"tee", false, privacyModeUnsatisfied}, {"zdr", false, privacyModeUnsatisfied}, {"relay-blind", false, privacyModeUnsatisfied}, {"nope", false, invalidTrustHeader}} {
		r := httptest.NewRequest(http.MethodPost, "/v1/images/generations", nil)
		if tc.val != "" {
			r.Header.Set(malibuTrustHeader, tc.val)
		}
		rec := httptest.NewRecorder()
		if got := s.refuseMediaTrustTier(rec, r, nil); got != tc.ok {
			t.Fatalf("%q: ok=%v", tc.val, got)
		}
		if !tc.ok && (rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), tc.code)) {
			t.Fatalf("%q: status=%d body=%s", tc.val, rec.Code, rec.Body.String())
		}
	}
}

func TestValidateSwarmPolicyHeadersTrustTier(t *testing.T) {
	for val, want := range map[string]string{"": "", "standard": "", "tee": privacyModeUnsatisfied, "zdr": privacyModeUnsatisfied, "relay-blind": privacyModeUnsatisfied, "bogus": invalidTrustHeader} {
		r := httptest.NewRequest(http.MethodPost, "/v1/swarm/completions", nil)
		if val != "" {
			r.Header.Set(malibuTrustHeader, val)
		}
		if code, _ := validateSwarmPolicyHeaders(r); code != want {
			t.Fatalf("%q: code=%q want %q", val, code, want)
		}
	}
}

func TestRefuseTrustTierForFleet(t *testing.T) {
	for val, ok := range map[string]bool{"": true, "standard": true, "relay-blind": true, "tee": false, "zdr": false, "x": false} {
		r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		if val != "" {
			r.Header.Set(malibuTrustHeader, val)
		}
		rec := httptest.NewRecorder()
		if got := refuseTrustTierForFleet(rec, r); got != ok {
			t.Fatalf("%q: ok=%v", val, got)
		}
		if !ok && rec.Code != http.StatusBadRequest {
			t.Fatalf("%q: status=%d", val, rec.Code)
		}
	}
}

func TestMalibuTrustRefusesRelayBlindEnvelope(t *testing.T) {
	fh, tee, other, base := trustTEEHarness(t, true)
	for _, tier := range []string{"tee", "zdr"} {
		rec := fh.send(t, `{"version":"relay-blind-request-v1","mode":"required","model":"secure"}`, map[string]string{malibuTrustHeader: tier})
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), privacyModeUnsatisfied) {
			t.Fatalf("%s envelope: status=%d body=%s", tier, rec.Code, rec.Body.String())
		}
		rec = fh.send(t, `{"model":"secure","messages":[{"role":"user","content":"x"}]}`, map[string]string{malibuTrustHeader: tier, privacyClassHeader: "relay_blind"})
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("%s privacy class: status=%d body=%s", tier, rec.Code, rec.Body.String())
		}
	}
	if tee.Load()+other.Load()+base.Load() != 0 {
		t.Fatal("an upstream was reached")
	}
}

func TestMalibuTrustTEEWithSortPrivacyResolvesBaseModel(t *testing.T) {
	fh, teeHits, otherHits, _ := trustTEEHarness(t, true)
	rec := fh.send(t, `{"model":"secure","messages":[{"role":"user","content":"x"}]}`, map[string]string{malibuTrustHeader: "tee", malibuSortHeader: "privacy"})
	if rec.Code != http.StatusOK || teeHits.Load() != 1 || otherHits.Load() != 0 {
		t.Fatalf("tee+privacy: status=%d tee=%d other=%d body=%s", rec.Code, teeHits.Load(), otherHits.Load(), rec.Body.String())
	}
}

func TestTrustEquivalentTargets(t *testing.T) {
	s := &Server{}
	cfg := config.RouterBackendModelConfig{ID: "big", UpstreamID: "big-up"}
	primary := routedUpstreamTarget{baseURL: "https://a.example", upstreamID: "big-up", equivalentGroup: "g70"}
	got := s.trustEquivalentTargets(trustTierTEE, cfg, []routedUpstreamTarget{
		primary,
		{baseURL: "https://b.example", upstreamID: "small-up", equivalentGroup: "g8", zdr: true},
		{baseURL: "https://c.example", upstreamID: "small-up", verifiedEquiv: ptrBool(false), zdr: true},
		{baseURL: "https://d.example", upstreamID: "other-up", equivalentGroup: "g70"},
		{baseURL: "https://e.example", upstreamID: "big-up", equivalentGroup: "g70", zdr: true},
		{baseURL: "https://f.example", upstreamID: "renamed", equivalentGroup: "g70", verifiedEquiv: ptrBool(true)},
	})
	var hosts []string
	for _, tg := range got {
		hosts = append(hosts, tg.baseURL)
	}
	if strings.Join(hosts, ",") != "https://a.example,https://e.example" {
		t.Fatalf("tee equivalent legs = %v", hosts)
	}
}

func TestMalibuTrustZDRRefusesNonEquivalentFlaggedLeg(t *testing.T) {
	var canonHits, smallHits atomic.Int64
	canon := okUpstream(t, "canon", &canonHits)
	small := okUpstream(t, "small", &smallHits)
	fh := newFallbackBillingHarness(t, "acct-trust-zdr-equiv", func(cfg *config.Config) {
		cfg.RouterBackend.Models = []config.RouterBackendModelConfig{{
			ID: "big-model", UpstreamID: "big-up", MaxOutputTokens: 1024, ContextWindow: 32768,
			Upstreams: []config.RouterBackendUpstreamConfig{
				{BaseURL: canon.URL, UpstreamID: "big-up", EquivalentGroup: "g70"},
				{BaseURL: small.URL, UpstreamID: "small-up", EquivalentGroup: "g8", ZDR: true},
			},
		}}
	})
	rec := fh.send(t, `{"model":"big-model","messages":[{"role":"user","content":"x"}]}`, map[string]string{malibuTrustHeader: "zdr"})
	if rec.Code != http.StatusBadRequest || smallHits.Load()+canonHits.Load() != 0 {
		t.Fatalf("status=%d small=%d canon=%d body=%s", rec.Code, smallHits.Load(), canonHits.Load(), rec.Body.String())
	}
}

func TestTrustEquivalentTargetsZDRAcceptsSameGroupLeg(t *testing.T) {
	s := &Server{}
	cfg := config.RouterBackendModelConfig{ID: "big", UpstreamID: "big-up"}
	got := s.trustEquivalentTargets(trustTierZDR, cfg, []routedUpstreamTarget{
		{baseURL: "https://a.example", upstreamID: "big-up", equivalentGroup: "g70"},
		{baseURL: "https://b.example", upstreamID: "vendor/big", equivalentGroup: "g70", zdr: true},
		{baseURL: "https://c.example", upstreamID: "small-up", equivalentGroup: "g8", zdr: true},
	})
	var hosts []string
	for _, tg := range got {
		hosts = append(hosts, tg.baseURL)
	}
	if strings.Join(hosts, ",") != "https://a.example,https://b.example" {
		t.Fatalf("zdr equivalent legs = %v", hosts)
	}
}

func TestMalibuTrustZDRUnflaggedTEEHostLegNeedsSameUpstream(t *testing.T) {
	s := &Server{}
	s.cfg.Features.EHBP.Enabled = true
	cfg := config.RouterBackendModelConfig{ID: "m-tee", UpstreamID: "m-up", EHBPEnabled: true, EHBPUpstreamURL: "https://tee.example/v1"}
	got, ok := s.trustTargets(trustTierZDR, cfg, []routedUpstreamTarget{
		{baseURL: "https://tee.example/v1", upstreamID: "m-up", equivalentGroup: "g"},
		{baseURL: "https://tee.example/v1", upstreamID: "renamed", equivalentGroup: "g"},
		{baseURL: "https://zdr.example/v1", upstreamID: "vendor/m", equivalentGroup: "g", zdr: true},
	})
	var ids []string
	for _, tg := range got {
		ids = append(ids, tg.upstreamID)
	}
	if !ok || strings.Join(ids, ",") != "m-up,vendor/m" {
		t.Fatalf("zdr legs = %v ok=%v", ids, ok)
	}
}

func TestKeyDefaultTrustTierRoutingAndOverride(t *testing.T) {
	var teeHits, baseHits atomic.Int64
	tee := okUpstream(t, "from-tee", &teeHits)
	base := okUpstream(t, "from-base", &baseHits)
	coordSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": []any{}})
		case "/internal/routing":
			writeJSON(w, http.StatusOK, map[string]any{"sticky": map[string]any{"enabled": false, "ttl_seconds": 1800}})
		case "/poolz":
			writeJSON(w, http.StatusOK, map[string]any{"pool": []any{}})
		case routedBillingAdmitPath:
			writeJSON(w, http.StatusOK, routedBillingAdmitResponse{
				HoldID: "h1", BoundCredits: 100, Funding: "prepaid", Day: "2026-04-17",
			})
		case routedBillingClosePath:
			writeJSON(w, http.StatusOK, map[string]any{"closed": true})
		default:
			http.NotFound(w, r)
		}
	}))
	defer coordSrv.Close()

	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
		c.Features.EHBP.Enabled = true
		c.Coordinator.BuyerURL = coordSrv.URL
		c.Coordinator.OperatorURL = coordSrv.URL
		c.RouterBackend.Enabled = true
		c.RouterBackend.TimeoutSeconds = 5
		c.RouterBackend.BreakerFailureThreshold = 10
		c.RouterBackend.ImageModels = []config.RouterBackendImageModelConfig{
			{ID: "img-test", UpstreamID: "img-test", BaseURL: base.URL},
		}
		c.RouterBackend.VideoModels = []config.RouterBackendVideoModelConfig{
			{ID: "vid-test", UpstreamID: "vid-test", BaseURL: base.URL},
		}
		c.RouterBackend.Models = []config.RouterBackendModelConfig{
			{ID: "secure", UpstreamID: "secure", MaxOutputTokens: 1024, ContextWindow: 32768, BaseURL: base.URL},
			{
				ID: "secure-tee", UpstreamID: "secure", MaxOutputTokens: 1024, ContextWindow: 32768,
				EHBPEnabled: true, EHBPUpstreamURL: tee.URL,
				Upstreams: []config.RouterBackendUpstreamConfig{{BaseURL: tee.URL}},
			},
			{ID: "plain-only", UpstreamID: "plain-only", MaxOutputTokens: 1024, ContextWindow: 32768, BaseURL: base.URL},
		}
	})
	key := createAccountAndKey(t, store, cfg, "acct_key_default_trust")
	km := auth.NewKeyManager(cfg.Auth.KeyPrefix, cfg.Auth.KeyHash, cfg.Auth.KeyHashSecret)
	v, err := store.ValidateAPIKeyHash(context.Background(), km.Hash(key))
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SetAPIKeyAllowedModels(context.Background(), v.KeyID, nil, trustTierTEE, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}

	post := func(path, body string, hdr map[string]string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Content-Type", "application/json")
		for k, val := range hdr {
			req.Header.Set(k, val)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// 1. Absent X-Malibu-Trust applies the key's default_trust_tier (tee) on chat.
	rec := post("/v1/chat/completions", `{"model":"secure","messages":[{"role":"user","content":"hi"}]}`, nil)
	if rec.Code != http.StatusOK || teeHits.Load() != 1 || baseHits.Load() != 0 {
		t.Fatalf("chat default tee: status=%d tee=%d base=%d body=%s", rec.Code, teeHits.Load(), baseHits.Load(), rec.Body.String())
	}
	if got := rec.Header().Get(malibuTrustHeader); got != trustTierTEE {
		t.Fatalf("chat response %s = %q, want tee", malibuTrustHeader, got)
	}

	// 2. Absent X-Malibu-Trust applies key default (tee) on /v1/responses and /v1/messages.
	rec = post("/v1/responses", `{"model":"secure","input":"hi"}`, nil)
	if rec.Code != http.StatusOK || teeHits.Load() != 2 || baseHits.Load() != 0 || rec.Header().Get(malibuTrustHeader) != trustTierTEE {
		t.Fatalf("responses default tee: status=%d tee=%d base=%d hdr=%q body=%s", rec.Code, teeHits.Load(), baseHits.Load(), rec.Header().Get(malibuTrustHeader), rec.Body.String())
	}
	rec = post("/v1/messages", `{"model":"secure","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`, map[string]string{"Anthropic-Version": "2023-06-01"})
	if rec.Code != http.StatusOK || teeHits.Load() != 3 || baseHits.Load() != 0 || rec.Header().Get(malibuTrustHeader) != trustTierTEE {
		t.Fatalf("messages default tee: status=%d tee=%d base=%d hdr=%q body=%s", rec.Code, teeHits.Load(), baseHits.Load(), rec.Header().Get(malibuTrustHeader), rec.Body.String())
	}
	rec = post("/v1/messages/count_tokens", `{"model":"secure","messages":[{"role":"user","content":"hi"}]}`, map[string]string{"Anthropic-Version": "2023-06-01"})
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"input_tokens"`) {
		t.Fatalf("count_tokens default tee: status=%d body=%s", rec.Code, rec.Body.String())
	}

	// 2b. Swarm refuses key default tee with clear message, and explicit X-Malibu-Trust: standard overrides.
	rec = post("/v1/swarm/completions", `{"task":"hi"}`, nil)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), privacyModeUnsatisfied) || !strings.Contains(rec.Body.String(), "default_trust_tier") {
		t.Fatalf("swarm default tee: want 400 privacy_mode_unsatisfied mentioning default_trust_tier, got %d %s", rec.Code, rec.Body.String())
	}
	rec = post("/v1/swarm/completions", `{"task":"hi"}`, map[string]string{malibuTrustHeader: "standard"})
	if strings.Contains(rec.Body.String(), privacyModeUnsatisfied) {
		t.Fatalf("swarm explicit standard override must pass trust-tier gate, got %d %s", rec.Code, rec.Body.String())
	}

	// 2c. Media HTTP routes (/v1/images/generations, /v1/images/edits, /v1/videos) refuse key default tee without header.
	for _, mediaPath := range []string{"/v1/images/generations", "/v1/images/edits", "/v1/videos"} {
		rec = post(mediaPath, `{"model":"img-test","prompt":"hi"}`, nil)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), privacyModeUnsatisfied) {
			t.Fatalf("%s default tee: want 400 privacy_mode_unsatisfied, got %d %s", mediaPath, rec.Code, rec.Body.String())
		}
	}

	// 3. Model without TEE route fails closed under key default tee.
	rec = post("/v1/chat/completions", `{"model":"plain-only","messages":[{"role":"user","content":"hi"}]}`, nil)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), privacyModeUnsatisfied) || baseHits.Load() != 0 {
		t.Fatalf("plain-only under default tee must fail closed: status=%d base=%d body=%s", rec.Code, baseHits.Load(), rec.Body.String())
	}

	// 4. Explicit X-Malibu-Trust: standard overrides the key's default_trust_tier.
	rec = post("/v1/chat/completions", `{"model":"secure","messages":[{"role":"user","content":"hi"}]}`, map[string]string{malibuTrustHeader: "standard"})
	if rec.Code != http.StatusOK || baseHits.Load() != 1 || rec.Header().Get(malibuTrustHeader) != "" {
		t.Fatalf("explicit standard override: status=%d base=%d hdr=%q body=%s", rec.Code, baseHits.Load(), rec.Header().Get(malibuTrustHeader), rec.Body.String())
	}

	// 5. Key with default_trust_tier: relay-blind refuses plaintext chat when header is absent.
	if err := store.SetAPIKeyAllowedModels(context.Background(), v.KeyID, nil, trustTierRelayBlind, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	rec = post("/v1/chat/completions", `{"model":"secure","messages":[{"role":"user","content":"hi"}]}`, nil)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), privacyModeUnsatisfied) {
		t.Fatalf("plaintext chat under default relay-blind must fail closed: status=%d body=%s", rec.Code, rec.Body.String())
	}

	// 6. Media and fleet helpers respect context/key default trust tier.
	s := &Server{}
	req := httptest.NewRequest(http.MethodPost, "/v1/images/generations", nil)
	bearerTEE := &storage.KeyValidation{KeyID: "k1", AllowedModelsSynced: true, DefaultTrustTier: trustTierTEE}
	mediaRec := httptest.NewRecorder()
	if s.refuseMediaTrustTier(mediaRec, req, bearerTEE) {
		t.Fatal("media must refuse key default_trust_tier=tee")
	}
	reqFleet := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	reqFleet = reqFleet.WithContext(withTrustTier(reqFleet.Context(), trustTierZDR))
	fleetRec := httptest.NewRecorder()
	if refuseTrustTierForFleet(fleetRec, reqFleet) {
		t.Fatal("fleet must refuse context trust tier zdr")
	}
}

func TestKeyDefaultTrustTierFailClosed503AndSpilloverIsolation(t *testing.T) {
	coordDown := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "down", http.StatusBadGateway)
	}))
	defer coordDown.Close()

	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
		c.Coordinator.BuyerURL = coordDown.URL
		c.Coordinator.OperatorURL = coordDown.URL
	})
	key := createAccountAndKey(t, store, cfg, "acct_failclosed_503")
	km := auth.NewKeyManager(cfg.Auth.KeyPrefix, cfg.Auth.KeyHash, cfg.Auth.KeyHashSecret)
	v, err := store.ValidateAPIKeyHash(context.Background(), km.Hash(key))
	if err != nil {
		t.Fatal(err)
	}
	// Invalidate mirror row so key must resync from coordinator.
	if err := store.InvalidateAPIKeyAllowedModels(context.Background(), v.KeyID); err != nil {
		t.Fatal(err)
	}

	post := func(path, body string, hdr map[string]string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Content-Type", "application/json")
		for k, val := range hdr {
			req.Header.Set(k, val)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// Unsynced key with coordinator down fails closed with 503 key_budgets_unavailable
	// across chat, count_tokens, swarm, and media.
	for _, tc := range []struct {
		name string
		path string
		body string
		hdr  map[string]string
	}{
		{"chat", "/v1/chat/completions", `{"model":"m","messages":[{"role":"user","content":"hi"}]}`, nil},
		{"count_tokens", "/v1/messages/count_tokens", `{"model":"m","messages":[{"role":"user","content":"hi"}]}`, map[string]string{"Anthropic-Version": "2023-06-01"}},
		{"swarm", "/v1/swarm/completions", `{"task":"hi"}`, nil},
	} {
		rec := post(tc.path, tc.body, tc.hdr)
		if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "key_budgets_unavailable") {
			t.Fatalf("%s: want 503 key_budgets_unavailable, got %d %s", tc.name, rec.Code, rec.Body.String())
		}
	}
	// Media lane refuses unsynced key with 503 key_budgets_unavailable when coordinator is down.
	s := &Server{cfg: cfg, client: coordDown.Client(), store: store}
	mediaReq := httptest.NewRequest(http.MethodPost, "/v1/images/generations", nil)
	mediaRec := httptest.NewRecorder()
	unsynced := storage.KeyValidation{KeyID: v.KeyID, AccountID: v.AccountID, AllowedModelsSynced: false}
	if s.refuseMediaTrustTier(mediaRec, mediaReq, &unsynced) || mediaRec.Code != http.StatusServiceUnavailable {
		t.Fatalf("media unsynced 503: code=%d body=%s", mediaRec.Code, mediaRec.Body.String())
	}

	// Spillover isolation: context with key-defaulted tee/zdr disables both directions;
	// unset context defaults to standard.
	if got := trustTierFromContext(context.Background()); got != trustTierStandard {
		t.Fatalf("unset context tier = %q, want standard", got)
	}
	spillModel := config.RouterBackendModelConfig{ID: "m", UpstreamID: "m", AllowSpillover: true, BaseURL: "https://up.example/v1", MaxOutputTokens: 1024, ContextWindow: 32768}
	srv := &Server{
		cfg:           cfg,
		now:           func() time.Time { return time.Now().UTC() },
		routerBackend: newRouterBackendManager(config.RouterBackendConfig{Enabled: true, Models: []config.RouterBackendModelConfig{spillModel}}, "", 5*time.Second),
	}
	for _, tier := range []string{trustTierTEE, trustTierZDR, trustTierRelayBlind} {
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		req = req.WithContext(withTrustTier(req.Context(), tier))
		if _, ok := srv.isRoutedSpilloverEligibleWithPolicy(req, authResult{}, usageSubject{AccountID: "acct"}, privacyModePool, "", "", chatRequest{Model: "m"}, 10, []byte(`{"model":"m"}`), srv.policy()); ok {
			t.Fatalf("fleet->routed spillover must be ineligible for context tier %q", tier)
		}
		if srv.isUpstreamToWSFailoverEligibleWithPolicy(req, authResult{}, usageSubject{AccountID: "acct"}, privacyModePool, spillModel, srv.policy()) {
			t.Fatalf("routed->fleet failover must be ineligible for context tier %q", tier)
		}
	}
}
