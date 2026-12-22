package router

import (
	"testing"

	"github.com/augstar/macprovider-gateway/internal/config"
)

func TestParseTEEOrigin(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want teeOrigin
		ok   bool
	}{
		{"https://tee.example", teeOrigin{"https", "tee.example", "443"}, true},
		{"https://tee.example:443/v1", teeOrigin{"https", "tee.example", "443"}, true},
		{"HTTPS://TEE.Example:8443/", teeOrigin{"https", "tee.example", "8443"}, true},
		{"http://tee.example", teeOrigin{"http", "tee.example", "80"}, true},
		{"http://127.0.0.1:8080", teeOrigin{"http", "127.0.0.1", "8080"}, true},
		{"https://[fe80::1]", teeOrigin{"https", "fe80::1", "443"}, true},
		{"https://user@tee.example/p?q=1", teeOrigin{"https", "tee.example", "443"}, true},
		{"  https://tee.example  ", teeOrigin{"https", "tee.example", "443"}, true},
		{"https://tee.example:", teeOrigin{"https", "tee.example", "443"}, true},
		{"grpc://tee.example", teeOrigin{"grpc", "tee.example", ""}, true},
		{"https://[fe80::1%25ETH0]", teeOrigin{"https", "fe80::1%ETH0", "443"}, true},
		{"https://aİ.example", teeOrigin{}, false},
		{"https://a%C4%B0.example", teeOrigin{}, false},
		{"https://bücher.example", teeOrigin{}, false},
		{"https://xn--bcher-kva.example", teeOrigin{"https", "xn--bcher-kva.example", "443"}, true},
		{"", teeOrigin{}, false},
		{"tee.example", teeOrigin{}, false},
		{"https://", teeOrigin{}, false},
		{"https://:443", teeOrigin{}, false},
		{"://bad", teeOrigin{}, false},
	} {
		got, ok := parseTEEOrigin(tc.raw)
		if ok != tc.ok || got != tc.want {
			t.Fatalf("parseTEEOrigin(%q) = %+v,%v want %+v,%v", tc.raw, got, ok, tc.want, tc.ok)
		}
	}
}

// The X-Malibu-Trust tee/zdr filters, X-Malibu-Sort: privacy and the
// X-Malibu-TEE header must agree on which legs are the TEE route.
func TestTEELegChecksAgree(t *testing.T) {
	s := &Server{}
	s.cfg.Features.EHBP.Enabled = true
	for _, tc := range []struct {
		ehbpURL string
		leg     string
		want    bool
	}{
		{"https://tee.example", "https://tee.example:443", true},
		{"https://tee.example:443", "https://tee.example", true},
		{"https://tee.example/v1", "https://TEE.example:443/other", true},
		{"http://tee.example", "http://tee.example:80", true},
		{"http://127.0.0.1:8080", "http://127.0.0.1:8080/v1", true},
		{"https://tee.example", "http://tee.example", false},
		{"https://tee.example", "https://tee.example:8443", false},
		{"http://tee.example", "http://tee.example:443", false},
		{"https://tee.example:0443", "https://tee.example", false},
		{"https://tee.example.", "https://tee.example", false},
		{"https://tee.example", "https://other.example", false},
		{"https://tee.example", "", false},
		{"https://tee.example:", "https://tee.example", true},
		{"https://[fe80::1]", "https://[fe80::1]:443", true},
		{"https://[FE80::1]:443/v1", "https://[fe80::1]", true},
		{"https://[fe80::1]", "https://[fe80::2]:443", false},
		{"https://tee-api.example", "https://tee-apİ.example", false},
		{"https://[fe80::1%25eth0]", "https://[fe80::1%25ETH0]", false},
		{"https://[FE80::1%25eth0]", "https://[fe80::1%25eth0]:443", true},
	} {
		modelCfg := config.RouterBackendModelConfig{ID: "m-tee", EHBPEnabled: true, EHBPUpstreamURL: tc.ehbpURL}
		targets := []routedUpstreamTarget{{baseURL: tc.leg, upstreamID: "m"}}
		if got := isTEERouteLeg(modelCfg, tc.leg); got != tc.want {
			t.Fatalf("isTEERouteLeg(%q, %q) = %v, want %v", tc.ehbpURL, tc.leg, got, tc.want)
		}
		if got := len(privacyTargets(modelCfg, targets)) == 1; got != tc.want {
			t.Fatalf("privacyTargets(%q, %q) kept=%v, want %v", tc.ehbpURL, tc.leg, got, tc.want)
		}
		if got := len(s.zdrTargets(modelCfg, targets)) == 1; got != tc.want {
			t.Fatalf("zdrTargets(%q, %q) kept=%v, want %v", tc.ehbpURL, tc.leg, got, tc.want)
		}
		if _, got := s.trustTargets(trustTierTEE, modelCfg, targets); got != tc.want {
			t.Fatalf("trustTargets(tee, %q, %q) ok=%v, want %v", tc.ehbpURL, tc.leg, got, tc.want)
		}
	}
	// A model that is not TEE-routed has no TEE legs anywhere.
	plain := config.RouterBackendModelConfig{ID: "m", EHBPUpstreamURL: "https://tee.example"}
	leg := []routedUpstreamTarget{{baseURL: "https://tee.example", upstreamID: "m"}}
	if isTEERouteLeg(plain, "https://tee.example") || len(privacyTargets(plain, leg)) != 0 || len(s.zdrTargets(plain, leg)) != 0 {
		t.Fatal("non-TEE model matched a TEE leg")
	}
	// With EHBP off, zdr keeps only flagged legs.
	off := &Server{}
	tee := config.RouterBackendModelConfig{ID: "m-tee", EHBPEnabled: true, EHBPUpstreamURL: "https://tee.example"}
	if len(off.zdrTargets(tee, leg)) != 0 {
		t.Fatal("zdr kept a TEE leg with EHBP disabled")
	}
	// A zdr-flagged non-TEE leg is kept, with or without a Server.
	flagged := []routedUpstreamTarget{{baseURL: "https://other.example", upstreamID: "m", zdr: true}}
	if len(s.zdrTargets(tee, flagged)) != 1 || len(off.zdrTargets(tee, flagged)) != 1 || len((*Server)(nil).zdrTargets(tee, flagged)) != 1 {
		t.Fatal("zdr dropped a flagged leg")
	}
}
