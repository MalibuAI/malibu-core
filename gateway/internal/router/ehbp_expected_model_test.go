package router

import (
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
)

// The sealed body names the model the client chose; tee-router refuses a body
// whose model differs from X-Malibu-Expected-Model. A client that selects the
// TEE route by its public ID (#117) must therefore be expected under that name.
func TestEHBPExpectedModelNameFollowsClientNameForSameRoute(t *testing.T) {
	const alias = "deepseek/deepseek-v4.1-flash-uncensored-tee"
	const public = "deepseek-v4.1-flash-uncensored-tee"
	if got := config.NormalizeModelKey(public); got != alias {
		t.Fatalf("NormalizeModelKey(%q) = %q, want %q", public, got, alias)
	}
	teeModel := config.RouterBackendModelConfig{ID: alias, UpstreamID: "upstream-ds", EHBPEnabled: true, EHBPUpstreamURL: "https://tee.invalid"}
	other := config.RouterBackendModelConfig{ID: "qwen/qwen3-8b", EHBPEnabled: true, EHBPUpstreamURL: "https://tee.invalid"}
	s := &Server{routerBackend: newRouterBackendManager(config.RouterBackendConfig{
		Enabled: true, BaseURL: "https://tee.invalid", Models: []config.RouterBackendModelConfig{teeModel, other},
	}, "secret", time.Second)}

	cases := []struct {
		name, header, query, want string
	}{
		{"public id header", public, "", public},
		{"public id query", "", public, public},
		{"public id other case", "DeepSeek-V4.1-Flash-Uncensored-TEE", "", public},
		{"namespaced spelling", "malibu/" + public, "", alias},
		{"suffix spelling", public + "-free", "", alias},
		{"alias", alias, "", alias},
		{"no selector", "", "", alias},
		{"another model's name", "qwen/qwen3-8b", "", alias},
		{"unknown name", "gpt-x", "", alias},
		{"control character", "", "deepseek-v4.1\x01flash", alias},
		{"inner space", "", "deepseek v4", alias},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			target := "/v1/chat/completions"
			if tc.query != "" {
				target += "?model=" + url.QueryEscape(tc.query)
			}
			r := httptest.NewRequest("POST", target, nil)
			if tc.header != "" {
				r.Header.Set(ehbpModelHeader, tc.header)
			}
			if got := s.ehbpExpectedModelName(r, teeModel); got != tc.want {
				t.Fatalf("expected model = %q, want %q", got, tc.want)
			}
		})
	}
	noUpstream := teeModel
	noUpstream.UpstreamID = ""
	if got := s.ehbpExpectedModelName(httptest.NewRequest("POST", "/?model="+public, nil), noUpstream); got != alias {
		t.Fatalf("route without upstream ID: %q", got)
	}
	withDefault := &Server{routerBackend: s.routerBackend}
	withDefault.cfg.Features.EHBP.DefaultModel = public
	if got := withDefault.ehbpExpectedModelName(httptest.NewRequest("POST", "/", nil), teeModel); got != alias {
		t.Fatalf("no selector keeps the configured ID: %q", got)
	}
	if got := (&Server{}).ehbpExpectedModelName(httptest.NewRequest("POST", "/", nil), teeModel); got != alias {
		t.Fatalf("no router backend: %q", got)
	}
}
