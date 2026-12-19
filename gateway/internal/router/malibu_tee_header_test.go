package router

import (
	"net/http"
	"strings"
	"testing"

	"github.com/augstar/macprovider-gateway/internal/config"
)

const (
	wantTEEPlain  = "v=1; ehbp=none; attestation=none; upstream=tls-unmeasured"
	wantTEESealed = "v=1; ehbp=rfc9458; attestation=client-verify; upstream=tls-unmeasured"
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

// Plaintext TEE serving was removed for malibu-core#18: a plain request
// that a trust tier rewrites onto the TEE route is refused, so no plaintext
// response ever carries the header. The base model and a non-TEE route never
// carry it either. (Formerly TestMalibuTEEHeaderOnPlaintextTEERoute.)
func TestMalibuTEEHeaderNeverOnPlaintextResponses(t *testing.T) {
	fh, teeHits, otherHits, baseHits := trustTEEHarness(t, true)
	rec := fh.send(t, `{"model":"secure","messages":[{"role":"user","content":"secret"}]}`, map[string]string{malibuTrustHeader: "tee"})
	assertEHBPRequired(t, "trust tee", rec, teeHits, otherHits, baseHits)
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

// TestMalibuTEEHeaderAbsentAfterFailoverToNonTEELeg was folded into
// TestPlaintextTEEOnlyRefusedFormerServingCases (malibu-core#18): a plain
// -tee request no longer reaches any leg.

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

// TestMalibuTEEHeaderOnStreamingTEERoute was folded into
// TestPlaintextTEEOnlyRefusedFormerServingCases (malibu-core#18): a plain
// streaming -tee request is refused before any leg is tried.
