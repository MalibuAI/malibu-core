package router

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/augstar/macprovider-gateway/internal/config"
)

const (
	wantTEEPlain  = "ehbp=none; attestation=client-verify; upstream=tls-unmeasured"
	wantTEESealed = "ehbp=rfc9458; attestation=client-verify; upstream=tls-unmeasured"
)

func TestMalibuTEEHeaderValueGrammar(t *testing.T) {
	if got := malibuTEEHeaderValue(false); got != wantTEEPlain {
		t.Fatalf("plain = %q", got)
	}
	if got := malibuTEEHeaderValue(true); got != wantTEESealed {
		t.Fatalf("sealed = %q", got)
	}
	// SPEC-054 A1: the gateway never claims a verified attestation.
	for _, v := range []string{malibuTEEHeaderValue(false), malibuTEEHeaderValue(true)} {
		if strings.Contains(v, "attestation=verified") || strings.Contains(v, "gpu-tee") {
			t.Fatalf("server-side value overclaims: %q", v)
		}
	}
}

func TestIsTEERouteLeg(t *testing.T) {
	tee := config.RouterBackendModelConfig{ID: "m-tee", EHBPEnabled: true, EHBPUpstreamURL: "https://tee.example:8443/v1"}
	for _, tc := range []struct {
		cfg  config.RouterBackendModelConfig
		leg  string
		want bool
	}{
		{tee, "https://tee.example:8443", true},
		{tee, "https://TEE.example:8443/v1/", true},
		{tee, "http://tee.example:8443", false},
		{tee, "https://tee.example:9443", false},
		{tee, "https://other.example", false},
		{tee, "", false},
		{config.RouterBackendModelConfig{ID: "m", EHBPUpstreamURL: "https://tee.example:8443"}, "https://tee.example:8443", false},
		{config.RouterBackendModelConfig{ID: "m", EHBPEnabled: true}, "https://tee.example:8443", false},
	} {
		if got := isTEERouteLeg(tc.cfg, tc.leg); got != tc.want {
			t.Fatalf("isTEERouteLeg(%+v, %q) = %v, want %v", tc.cfg, tc.leg, got, tc.want)
		}
	}
}

// A plaintext request served by the TEE route leg carries ehbp=none; the
// base model and a non-TEE route never carry the header.
func TestMalibuTEEHeaderOnPlaintextTEERoute(t *testing.T) {
	fh, teeHits, _, baseHits := trustTEEHarness(t, true)
	rec := fh.send(t, `{"model":"secure","messages":[{"role":"user","content":"secret"}]}`, map[string]string{malibuTrustHeader: "tee"})
	if rec.Code != http.StatusOK || teeHits.Load() != 1 {
		t.Fatalf("tee: status=%d tee=%d body=%s", rec.Code, teeHits.Load(), rec.Body.String())
	}
	if got := rec.Header().Get(malibuTEEHeader); got != wantTEEPlain {
		t.Fatalf("tee route %s = %q, want %q", malibuTEEHeader, got, wantTEEPlain)
	}
	rec = fh.send(t, `{"model":"secure","messages":[{"role":"user","content":"hi"}]}`, nil)
	if rec.Code != http.StatusOK || baseHits.Load() != 1 {
		t.Fatalf("base: status=%d base=%d", rec.Code, baseHits.Load())
	}
	if got := rec.Header().Get(malibuTEEHeader); got != "" {
		t.Fatalf("base model carries %s = %q", malibuTEEHeader, got)
	}
	rec = fh.send(t, `{"model":"plain-only","messages":[{"role":"user","content":"hi"}]}`, nil)
	if rec.Code != http.StatusOK || rec.Header().Get(malibuTEEHeader) != "" {
		t.Fatalf("plain-only: status=%d %s=%q", rec.Code, malibuTEEHeader, rec.Header().Get(malibuTEEHeader))
	}
}

// A -tee SKU that fails over to a verified-equivalent non-TEE leg must not
// claim the TEE route served it.
func TestMalibuTEEHeaderAbsentAfterFailoverToNonTEELeg(t *testing.T) {
	var otherHits atomic.Int64
	teeFail := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "down"})
	}))
	t.Cleanup(teeFail.Close)
	other := okUpstream(t, "from-other", &otherHits)
	fh := newFallbackBillingHarness(t, "acct-tee-header-failover", func(cfg *config.Config) {
		cfg.Features.EHBP.Enabled = true
		cfg.RouterBackend.Models = []config.RouterBackendModelConfig{{
			ID: "secure-tee", UpstreamID: "secure-tee", MaxOutputTokens: 1024, ContextWindow: 32768,
			EHBPEnabled: true, EHBPUpstreamURL: teeFail.URL,
			Upstreams: []config.RouterBackendUpstreamConfig{
				{BaseURL: teeFail.URL},
				{BaseURL: other.URL, VerifiedEquivalent: ptrBool(true)},
			},
		}}
	})
	rec := fh.send(t, `{"model":"secure-tee","messages":[{"role":"user","content":"hi"}]}`, nil)
	if rec.Code != http.StatusOK || otherHits.Load() != 1 {
		t.Fatalf("failover: status=%d other=%d body=%s", rec.Code, otherHits.Load(), rec.Body.String())
	}
	if got := rec.Header().Get(malibuTEEHeader); got != "" {
		t.Fatalf("non-TEE leg response carries %s = %q", malibuTEEHeader, got)
	}
}

// With EHBP disabled no route is attested, so no response carries the header.
func TestMalibuTEEHeaderAbsentWhenEHBPDisabled(t *testing.T) {
	h := http.Header{}
	h.Set(malibuTEEHeader, "stale")
	s := &Server{}
	s.cfg.Features.EHBP.Enabled = false
	tee := config.RouterBackendModelConfig{ID: "m-tee", EHBPEnabled: true, EHBPUpstreamURL: "https://tee.example"}
	s.stampRoutedMalibuTEEHeader(h, tee, "https://tee.example", false)
	if got := h.Get(malibuTEEHeader); got != "" {
		t.Fatalf("EHBP disabled: %s = %q", malibuTEEHeader, got)
	}
	s.cfg.Features.EHBP.Enabled = true
	s.stampRoutedMalibuTEEHeader(h, tee, "https://tee.example", true)
	if got := h.Get(malibuTEEHeader); got != "" {
		t.Fatalf("seller-served: %s = %q", malibuTEEHeader, got)
	}
	s.stampRoutedMalibuTEEHeader(h, tee, "https://tee.example", false)
	if got := h.Get(malibuTEEHeader); got != wantTEEPlain {
		t.Fatalf("tee leg: %s = %q", malibuTEEHeader, got)
	}
}
