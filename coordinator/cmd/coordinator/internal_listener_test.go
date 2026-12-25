package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/augstar/macprovider-coordinator/internal/affiliateapi"
	"github.com/augstar/macprovider-coordinator/internal/config"
	"github.com/augstar/macprovider-coordinator/internal/mediabilling"
	"github.com/augstar/macprovider-coordinator/internal/prepaid"
	"github.com/augstar/macprovider-coordinator/internal/routedbilling"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
)

func taggedHandler(tag string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-Test-Handler", tag)
		w.WriteHeader(http.StatusTeapot)
	})
}

// serveTagged sends target (an escaped request path) through h.
func serveTagged(h http.Handler, target string) (int, string) {
	req := httptest.NewRequest(http.MethodGet, "http://coordinator.test/", nil)
	u, err := url.Parse("http://coordinator.test" + target)
	if err != nil {
		panic(err)
	}
	req.URL.Path, req.URL.RawPath = u.Path, u.RawPath
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec.Code, rec.Header().Get("X-Test-Handler")
}

func counterValue(c prometheus.Counter) float64 {
	var m dto.Metric
	if err := c.Write(&m); err != nil {
		panic(err)
	}
	return m.GetCounter().GetValue()
}

// testBuyerChain mirrors main.go: buyer wrappers (ServeMux, like the real
// with* wrappers) over withGatewayInternalFallback(buyer server, provider).
func testBuyerChain() http.Handler {
	base := withGatewayInternalFallback(taggedHandler("buyer-server"), taggedHandler("provider"))
	mux := http.NewServeMux()
	for _, p := range []string{prepaid.Prefix, affiliateapi.AffiliatePrefix, affiliateapi.PayoutAccountPrefix, routedbilling.Prefix, routedbilling.SellerLedgerPrefix, mediabilling.Prefix} {
		mux.Handle(p, taggedHandler("buyer"))
	}
	mux.Handle("/", base)
	return mux
}

// The internal listener serves every gateway /internal/* path through the
// buyer chain, falls back to the provider mux for paths no buyer wrapper
// serves, and serves nothing else.
func TestGatewayInternalHandlerRouting(t *testing.T) {
	requests := registerGatewayInternalMetrics(prometheus.NewRegistry()).requests
	h := newGatewayInternalHandler(testBuyerChain(), requests)
	cases := map[string]string{
		prepaid.Prefix + "balance":                   "buyer",
		affiliateapi.AffiliatePrefix + "me":          "buyer",
		affiliateapi.PayoutAccountPrefix + "summary": "buyer",
		routedbilling.Prefix + "admit":               "buyer",
		routedbilling.SellerLedgerPrefix + "summary": "buyer",
		mediabilling.Prefix + "admit":                "buyer",
		"/internal/sticky":                           "provider",
		"/internal/routing":                          "provider",
		"/internal/gateway-policy":                   "provider",
		"/internal/ehbp/keys":                        "provider",
		"/internal/settlement/receipts":              "provider",
		"/internal/creator/trust-pools/pools":        "provider",
		"/internal/unknown-route":                    "provider",
		"/internal":                                  "provider",
	}
	for target, want := range cases {
		code, got := serveTagged(h, target)
		if code != http.StatusTeapot || got != want {
			t.Errorf("%s: code %d handler %q, want %q", target, code, got, want)
		}
	}
	if got := counterValue(requests.WithLabelValues("internal")); got != float64(len(cases)) {
		t.Errorf("internal requests counted %v, want %d", got, len(cases))
	}
	for _, target := range []string{
		"/", "/healthz", "/poolz", "/admin/ledger/summary", "/v1/chat/completions",
		"/ws/provider", "/internalx", "/internal-foo/x", "/v1/internal/sticky",
		"/internal/mdm/command-webhook", "/internal/mdm", "/internal/../admin/ledger/summary",
		// Escaped and decoded forms must both be /internal/* and not MDM.
		"/x%2F..%2Finternal/prepaid/balance",
		"/internal/prepaid/balance%2F..%2F..%2F..%2Fv1",
		"/internal/x%2F..%2F..%2Fmdm/command-webhook",
		"/internal%2Fmdm/command-webhook",
	} {
		code, got := serveTagged(h, target)
		if code != http.StatusNotFound || got != "" {
			t.Errorf("%s: code %d handler %q, want 404 from the internal listener", target, code, got)
		}
	}

	// The buyer listener (no internal mark) still serves the buyer server at
	// the base of the chain.
	if code, got := serveTagged(testBuyerChain(), "/internal/routing"); code != http.StatusTeapot || got != "buyer-server" {
		t.Errorf("buyer listener /internal/routing: %d %q, want the buyer server", code, got)
	}
	// A client cannot set the internal mark.
	req := httptest.NewRequest(http.MethodGet, "http://coordinator.test/internal/routing", nil)
	req.Header.Set("X-Gateway-Internal-Listener", "1")
	if onGatewayInternalListener(req) {
		t.Fatal("request marked internal without the internal listener")
	}
}

// With listen.internal_routes_on_public_ports=false the public listeners
// answer 404 for every path whose decoded or escaped form is /internal/*,
// except the MDM webhooks on the provider listener; with it true they are
// unchanged and the gateway requests are counted.
func TestPublicListenerHandlersDropInternalRoutes(t *testing.T) {
	requests := registerGatewayInternalMetrics(prometheus.NewRegistry()).requests
	on := config.ListenConfig{InternalPort: 8445, InternalRoutesOnPublicPorts: true}
	provider, buyerH := publicListenerHandlers(on, taggedHandler("provider"), taggedHandler("buyer"), requests)
	for _, target := range []string{"/internal/routing", routedbilling.SellerLedgerPrefix + "summary"} {
		if code, got := serveTagged(provider, target); code != http.StatusTeapot || got != "provider" {
			t.Errorf("on: provider %s: %d %q", target, code, got)
		}
		if code, got := serveTagged(buyerH, target); code != http.StatusTeapot || got != "buyer" {
			t.Errorf("on: buyer %s: %d %q", target, code, got)
		}
	}
	serveTagged(provider, "/internal/mdm/command-webhook")
	serveTagged(buyerH, "/v1/models")
	if p, b := counterValue(requests.WithLabelValues("provider")), counterValue(requests.WithLabelValues("buyer")); p != 2 || b != 2 {
		t.Errorf("public counts provider %v buyer %v, want 2 and 2", p, b)
	}

	off := config.ListenConfig{InternalPort: 8445, InternalRoutesOnPublicPorts: false}
	provider, buyerH = publicListenerHandlers(off, taggedHandler("provider"), taggedHandler("buyer"), requests)
	for _, target := range []string{
		"/internal", "/internal/", "/internal/routing", "/internal/sticky",
		routedbilling.Prefix + "close", routedbilling.SellerLedgerPrefix + "payouts/withdraw",
		affiliateapi.PayoutAccountPrefix + "wallet", prepaid.Prefix + "balance",
		"/internal/../internal/routing", "//internal/routing", "/v1/../internal/routing",
		"/internal/creator/trust-pools/pools",
		"/internal/prepaid/balance%2F..%2F..%2F..%2Fv1",
		"/v1%2F..%2Finternal/routing",
		"/internal/mdm/x%2F..%2F..%2Fprepaid/balance",
	} {
		if code, got := serveTagged(provider, target); code != http.StatusNotFound || got != "" {
			t.Errorf("off: provider %s: %d %q", target, code, got)
		}
		if code, got := serveTagged(buyerH, target); code != http.StatusNotFound || got != "" {
			t.Errorf("off: buyer %s: %d %q", target, code, got)
		}
	}
	for _, target := range []string{"/internal/mdm/command-webhook", "/internal/mdm/checkin-webhook", "/internal/mdm/device-binding"} {
		if code, got := serveTagged(provider, target); code != http.StatusTeapot || got != "provider" {
			t.Errorf("off: provider keeps %s: %d %q", target, code, got)
		}
		if code, got := serveTagged(buyerH, target); code != http.StatusNotFound {
			t.Errorf("off: buyer %s: %d %q", target, code, got)
		}
	}
	for _, target := range []string{"/healthz", "/v1/chat/completions", "/admin/ledger/summary", "/internalx"} {
		if code, got := serveTagged(provider, target); code != http.StatusTeapot || got != "provider" {
			t.Errorf("off: provider %s: %d %q", target, code, got)
		}
	}
}

// The fallback relies on two facts of main.go and the buyer server: the
// buyer chain's base is withGatewayInternalFallback around the buyer server,
// and the buyer server's own Handler serves no /internal/* path (those are
// on InternalHandler, mounted on the provider mux).
func TestGatewayInternalFallbackWiring(t *testing.T) {
	raw, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`buyerHandlerWithOptionalProviderEndpoints\(\s*withGatewayInternalFallback\(buyerServer\.Handler\(\), providerMux\),`).Match(raw) {
		t.Fatal("main.go: the buyer chain base is not withGatewayInternalFallback(buyerServer.Handler(), providerMux)")
	}
	if !strings.Contains(string(raw), `providerMux.Handle("/internal/", buyerServer.InternalHandler())`) {
		t.Fatal("main.go: the buyer server's internal routes are no longer on the provider mux")
	}
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, filepath.Join("..", "..", "internal", "buyer", "server.go"), nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, d := range f.Decls {
		fn, ok := d.(*ast.FuncDecl)
		if !ok || fn.Name.Name != "Handler" || fn.Recv == nil {
			continue
		}
		found = true
		ast.Inspect(fn, func(n ast.Node) bool {
			if lit, ok := n.(*ast.BasicLit); ok && lit.Kind == token.STRING && strings.Contains(lit.Value, "/internal") {
				t.Errorf("buyer Server.Handler serves %s: the internal listener would send it to the provider mux", lit.Value)
			}
			return true
		})
	}
	if !found {
		t.Fatal("buyer Server.Handler not found")
	}
}

// The public nginx sites never forward to the internal listener and keep the
// explicit /internal/ 404.
func TestPublicNginxSitesNeverProxyInternalPort(t *testing.T) {
	cfg, err := config.Load("../../dist/coordinator.yaml")
	if err != nil {
		// The dist config resolves env: secrets; read the port directly.
		raw, rerr := os.ReadFile("../../dist/coordinator.yaml")
		if rerr != nil {
			t.Fatal(rerr)
		}
		m := regexp.MustCompile(`(?m)^\s+internal_port:\s*(\d+)`).FindStringSubmatch(string(raw))
		if m == nil {
			t.Fatal("dist/coordinator.yaml sets no listen.internal_port")
		}
		cfg.Listen.InternalPort, _ = strconv.Atoi(m[1])
	}
	if cfg.Listen.InternalPort == 0 {
		t.Fatal("dist/coordinator.yaml sets no listen.internal_port")
	}
	port := strconv.Itoa(cfg.Listen.InternalPort)
	sites, err := filepath.Glob("../../dist/nginx-*.conf")
	if err != nil || len(sites) == 0 {
		t.Fatalf("no nginx sites: %v", err)
	}
	snippets, err := filepath.Glob("../../dist/nginx-snippets/*")
	if err != nil {
		t.Fatal(err)
	}
	sites = append(sites, snippets...)
	portRef := regexp.MustCompile(`(?m)^[^#\n]*[:\s]` + port + `\b`)
	for _, site := range sites {
		raw, err := os.ReadFile(site)
		if err != nil {
			t.Fatal(err)
		}
		if loc := portRef.FindString(string(raw)); loc != "" {
			t.Errorf("%s references the internal port %s: %q", site, port, strings.TrimSpace(loc))
		}
	}
	raw, err := os.ReadFile("../../dist/nginx-coordinator.malibu.tech.conf")
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`location /internal/ \{\s*return 404;\s*\}`).Match(raw) {
		t.Fatal("nginx-coordinator.malibu.tech.conf lost the explicit /internal/ 404")
	}
}

// CONNECT paths are not cleaned by ServeMux; the filters also decide on the
// path as sent.
func TestGatewayInternalFiltersRawPath(t *testing.T) {
	off := config.ListenConfig{InternalPort: 8445, InternalRoutesOnPublicPorts: false}
	provider, buyerH := publicListenerHandlers(off, taggedHandler("provider"), taggedHandler("buyer"), nil)
	internal := newGatewayInternalHandler(testBuyerChain(), nil)
	for _, h := range []http.Handler{provider, buyerH} {
		req := httptest.NewRequest(http.MethodConnect, "http://coordinator.test/", nil)
		req.URL.Path = "/internal/prepaid/x/../../../v1"
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Errorf("public CONNECT raw /internal path: %d", rec.Code)
		}
	}
	req := httptest.NewRequest(http.MethodConnect, "http://coordinator.test/", nil)
	req.URL.Path = "/admin/ledger/../../internal/routing"
	rec := httptest.NewRecorder()
	internal.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Errorf("internal CONNECT raw non-internal path: %d", rec.Code)
	}
}

// Payout-route requests are counted by the credential that opened them.
func TestGatewayPayoutRouteCredentialsCount(t *testing.T) {
	const svc, payout = "svc-token-for-test", "payout-token-for-test"
	m := registerGatewayInternalMetrics(prometheus.NewRegistry())
	cfg := &config.Config{}
	cfg.Auth.GatewayServiceToken = svc
	cfg.Auth.GatewayPayoutToken = payout
	cfg.Auth.GatewayPayoutRollout = true
	creds := gatewayPayoutRouteCredentials(cfg, m, "seller_ledger")
	hdr := func(tok string) http.Header { return http.Header{"Authorization": []string{"Bearer " + tok}} }
	if !creds.Authorized(hdr(payout)) || !creds.Authorized(hdr(svc)) || !creds.Authorized(hdr(svc)) || creds.Authorized(hdr("other")) {
		t.Fatal("rollout credentials")
	}
	if got := counterValue(m.payoutRequests.WithLabelValues("seller_ledger", "payout_token")); got != 1 {
		t.Errorf("payout_token count %v, want 1", got)
	}
	if got := counterValue(m.payoutRequests.WithLabelValues("seller_ledger", "general_token")); got != 2 {
		t.Errorf("general_token count %v, want 2", got)
	}
	// Without a payout token the general token is the credential.
	cfg.Auth.GatewayPayoutToken, cfg.Auth.GatewayPayoutRollout = "", false
	creds = gatewayPayoutRouteCredentials(cfg, m, "payout_account")
	if !creds.Authorized(hdr(svc)) || creds.Authorized(hdr(payout)) {
		t.Fatal("unset credentials")
	}
	if got := counterValue(m.payoutRequests.WithLabelValues("payout_account", "general_token")); got != 1 {
		t.Errorf("payout_account general_token count %v, want 1", got)
	}
	// No credential at all denies.
	if gatewayPayoutRouteCredentials(&config.Config{}, m, "seller_ledger").Authorized(hdr("")) {
		t.Fatal("empty config authorized")
	}
}
