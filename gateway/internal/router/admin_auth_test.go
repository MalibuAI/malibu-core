package router

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/augstar/macprovider-gateway/internal/config"
)

const (
	adminTestOperatorKey    = "admin-operator-key-0123456789abcdef0123456789"
	adminTestReplicationKey = "admin-replication-key-0123456789abcdef0123456"
	adminTestReadKey        = "admin-read-key-0123456789abcdef0123456789abcd"
)

type adminTestRoute struct {
	method string
	path   string
	body   any
	// denyOnly routes change state when authorized, so only the refusals
	// are exercised.
	denyOnly bool
}

// adminTestRoutes lists the operator routes by the key class that opens them.
func adminTestRoutes() map[string][]adminTestRoute {
	return map[string][]adminTestRoute{
		"admin": {
			{method: http.MethodGet, path: "/admin/buyer-hold"},
			{method: http.MethodGet, path: "/admin/feedback-summary"},
			{method: http.MethodGet, path: "/admin/demand-latency"},
			{method: http.MethodGet, path: "/admin/router-backend/status"},
			{method: http.MethodGet, path: "/admin/policy"},
			{method: http.MethodGet, path: "/admin/seller/reports"},
			{method: http.MethodGet, path: "/admin/seller/analytics"},
			{method: http.MethodGet, path: "/admin/seller/denylist"},
			{method: http.MethodGet, path: "/admin/explorer/health"},
			{method: http.MethodPost, path: "/admin/metrics"},
			{method: http.MethodPost, path: "/admin/replication/status"},
			{method: http.MethodPost, path: "/admin/kill-switch", body: map[string]any{}, denyOnly: true},
			{method: http.MethodPost, path: "/admin/buyer-hold", body: map[string]any{}, denyOnly: true},
			{method: http.MethodPost, path: "/admin/capacity-signal", body: map[string]any{}, denyOnly: true},
			{method: http.MethodPost, path: "/admin/capacity-tier/evaluate", denyOnly: true},
			{method: http.MethodPost, path: "/admin/settlement/reconcile", denyOnly: true},
			{method: http.MethodPost, path: "/admin/settlement/release-holds", body: map[string]any{}, denyOnly: true},
			{method: http.MethodPost, path: "/admin/router-backend/reload", denyOnly: true},
			{method: http.MethodPost, path: "/admin/policy/reload", denyOnly: true},
			{method: http.MethodPost, path: "/admin/seller/denylist", body: map[string]any{}, denyOnly: true},
			{method: http.MethodPost, path: "/admin/seller/denylist/remove", body: map[string]any{}, denyOnly: true},
		},
		"replication": {
			// Outside a replicated primary an authorized call answers 409.
			{method: http.MethodPost, path: "/admin/replication/fence"},
			{method: http.MethodPost, path: "/admin/replication/unfence"},
			{method: http.MethodPost, path: "/admin/replication/demote-reset", body: map[string]any{}},
			{method: http.MethodPost, path: "/admin/replication/adopt-journal", body: map[string]any{"confirm": AdoptJournalConfirmPhrase}},
		},
		"read": {
			{method: http.MethodGet, path: "/admin/signup-metrics"},
			{method: http.MethodGet, path: "/admin/signups/summary"},
			{method: http.MethodGet, path: "/admin/notifications/stats"},
			{method: http.MethodGet, path: "/admin/metrics"},
		},
		// The read routes that the replication key opens too.
		"status": {
			{method: http.MethodGet, path: "/admin/replication/status"},
		},
	}
}

// adminRegisteredPatterns lists every /admin pattern the package registers,
// with the key class that opens it ("tickets" has its own guard). A pattern
// registered without an entry here fails TestAdminRouteTableCoversRegistrations.
var adminRegisteredPatterns = map[string]string{
	"/admin/feedback-summary":          "admin",
	"/admin/app-attest/summary":        "read",
	"/admin/app-attest/block":          "admin",
	"/admin/app-attest/override":       "admin",
	"/admin/reseller/":                 "admin",
	"/admin/tickets":                   "tickets",
	"/admin/tickets/":                  "tickets",
	"/admin/demand-latency":            "admin",
	"/admin/kill-switch":               "admin",
	"/admin/buyer-hold":                "admin",
	"/admin/replication/status":        "status",
	"/admin/replication/fence":         "replication",
	"/admin/replication/unfence":       "replication",
	"/admin/replication/demote-reset":  "replication",
	"/admin/replication/adopt-journal": "replication",
	"/admin/capacity-signal":           "admin",
	"/admin/signup-metrics":            "read",
	"/admin/signups/summary":           "read",
	"/admin/notifications/stats":       "read",
	"/admin/capacity-tier/evaluate":    "admin",
	"/admin/settlement/reconcile":      "admin",
	"/admin/settlement/release-holds":  "admin",
	"/admin/metrics":                   "read",
	"/admin/router-backend/status":     "admin",
	"/admin/router-backend/reload":     "admin",
	"/admin/policy":                    "admin",
	"/admin/policy/reload":             "admin",
	"/admin/explorer/buyers":           "admin",
	"/admin/explorer/buyers/":          "admin",
	"/admin/explorer/sessions":         "admin",
	"/admin/explorer/sessions/":        "admin",
	"/admin/explorer/activity":         "admin",
	"/admin/explorer/health":           "admin",
	"/admin/seller/reports":            "admin",
	"/admin/seller/analytics":          "admin",
	"/admin/seller/denylist":           "admin",
	"/admin/seller/denylist/remove":    "admin",
}

// TestAdminRouteTableCoversRegistrations reads the package source for /admin
// route registrations and requires each one in adminRegisteredPatterns with
// the class adminScopeForRequest gives it, so a new operator route cannot be
// added without a stated key class.
func TestAdminRouteTableCoversRegistrations(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	// Any call that passes a string literal under /admin as its first
	// argument: mux.Handle, mux.HandleFunc and local route helpers.
	registration := regexp.MustCompile(`\b(?:Handle|HandleFunc|route)\(\s*"(/admin(?:/[^"]*)?)"`)
	found := map[string]string{}
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		src, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range registration.FindAllStringSubmatch(string(src), -1) {
			found[m[1]] = name
		}
	}
	if len(found) == 0 {
		t.Fatal("found no /admin route registration in the package source")
	}
	var missing []string
	for pattern, file := range found {
		if _, ok := adminRegisteredPatterns[pattern]; !ok {
			missing = append(missing, pattern+" ("+file+")")
		}
	}
	sort.Strings(missing)
	if len(missing) > 0 {
		t.Errorf("/admin routes registered without a key class in adminRegisteredPatterns: %s", strings.Join(missing, ", "))
	}
	for pattern := range adminRegisteredPatterns {
		if _, ok := found[pattern]; !ok {
			t.Errorf("adminRegisteredPatterns lists %s, which the package no longer registers", pattern)
		}
	}

	wantScope := map[string]adminScope{
		"admin":       adminScopeOperator,
		"tickets":     adminScopeOperator,
		"replication": adminScopeReplication,
		"read":        adminScopeRead,
		"status":      adminScopeReplicationStatus,
	}
	for pattern, class := range adminRegisteredPatterns {
		want, ok := wantScope[class]
		if !ok {
			t.Errorf("%s has unknown class %q", pattern, class)
			continue
		}
		path := pattern
		if strings.HasSuffix(path, "/") {
			path += "item"
		}
		if got := adminScopeForRequest(httptest.NewRequest(http.MethodGet, path, nil)); got != want {
			t.Errorf("GET %s: adminScopeForRequest gives a different key class than the %q listed for %s", path, class, pattern)
		}
	}
	// Each route the behaviour tests call is a registered one of that class.
	for class, routes := range adminTestRoutes() {
		for _, route := range routes {
			listed, ok := adminRegisteredPatterns[route.path]
			if !ok {
				t.Errorf("adminTestRoutes calls %s, which is not in adminRegisteredPatterns", route.path)
				continue
			}
			// A read route called with another method needs the admin key.
			if listed != class && !(class == "admin" && route.method != http.MethodGet && (listed == "read" || listed == "status")) {
				t.Errorf("adminTestRoutes lists %s %s as %q, adminRegisteredPatterns as %q", route.method, route.path, class, listed)
			}
		}
	}
}

func adminTestHarness(t *testing.T, legacy *bool, scoped bool) (http.Handler, config.Config) {
	t.Helper()
	h, _, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
		if scoped {
			c.Admin.OperatorKey = adminTestOperatorKey
			c.Admin.ReplicationKey = adminTestReplicationKey
			c.Admin.ReadKey = adminTestReadKey
		}
		c.Admin.AcceptLegacyOperatorKey = legacy
	}, WithHTTPClient(modelsOKClient()))
	return h, cfg
}

func adminTestCall(t *testing.T, h http.Handler, route adminTestRoute, bearer string) int {
	t.Helper()
	return doSupportJSON(t, h, route.method, route.path, bearer, "", route.body).Code
}

// TestAdminKeyScopes checks every key class against every route class, with
// the legacy operator key accepted and refused.
func TestAdminKeyScopes(t *testing.T) {
	off := false
	on := true
	for _, mode := range []struct {
		name   string
		legacy *bool
		// legacyOpens is whether coordinator.operator_key still opens routes.
		legacyOpens bool
	}{
		{"legacy accepted by default", nil, true},
		{"legacy accepted explicitly", &on, true},
		{"legacy refused", &off, false},
	} {
		t.Run(mode.name, func(t *testing.T) {
			h, cfg := adminTestHarness(t, mode.legacy, true)
			callers := []struct {
				name  string
				token string
				// opens lists the route classes the key is accepted on.
				opens map[string]bool
			}{
				{"admin key", adminTestOperatorKey, map[string]bool{"admin": true, "read": true, "status": true}},
				{"replication key", adminTestReplicationKey, map[string]bool{"replication": true, "status": true}},
				{"read key", adminTestReadKey, map[string]bool{"read": true, "status": true}},
				{"coordinator key", cfg.Coordinator.OperatorKey, map[string]bool{"admin": mode.legacyOpens, "replication": mode.legacyOpens, "read": mode.legacyOpens, "status": mode.legacyOpens}},
				{"service token", cfg.Coordinator.ServiceToken, map[string]bool{}},
				{"unknown key", "not-a-configured-key-0123456789abcdef012345", map[string]bool{}},
				{"no key", "", map[string]bool{}},
			}
			for class, routes := range adminTestRoutes() {
				for _, route := range routes {
					for _, c := range callers {
						allowed := c.opens[class]
						if allowed && route.denyOnly {
							continue
						}
						code := adminTestCall(t, h, route, c.token)
						if allowed && code == http.StatusUnauthorized {
							t.Errorf("%s on %s %s (%s route) = 401, want it authorized", c.name, route.method, route.path, class)
						}
						if !allowed && code != http.StatusUnauthorized {
							t.Errorf("%s on %s %s (%s route) = %d, want 401", c.name, route.method, route.path, class, code)
						}
					}
				}
			}
		})
	}
}

// TestAdminKeyScopesWithoutScopedKeys covers a config that sets none of the
// scoped keys: the legacy key is the only operator credential, and with it
// refused nothing opens an operator route.
func TestAdminKeyScopesWithoutScopedKeys(t *testing.T) {
	off := false
	for _, mode := range []struct {
		name   string
		legacy *bool
		opens  bool
	}{
		{"legacy accepted", nil, true},
		{"legacy refused", &off, false},
	} {
		t.Run(mode.name, func(t *testing.T) {
			h, cfg := adminTestHarness(t, mode.legacy, false)
			for class, routes := range adminTestRoutes() {
				for _, route := range routes {
					if code := adminTestCall(t, h, route, ""); code != http.StatusUnauthorized {
						t.Errorf("no key on %s %s = %d, want 401", route.method, route.path, code)
					}
					if route.denyOnly && mode.opens {
						continue
					}
					code := adminTestCall(t, h, route, cfg.Coordinator.OperatorKey)
					if mode.opens && code == http.StatusUnauthorized {
						t.Errorf("coordinator key on %s %s (%s route) = 401, want it authorized", route.method, route.path, class)
					}
					if !mode.opens && code != http.StatusUnauthorized {
						t.Errorf("coordinator key on %s %s (%s route) = %d, want 401", route.method, route.path, class, code)
					}
				}
			}
		})
	}
}

// TestAdminKeyScopesOutsideAdminPrefix covers the operator branches of the
// ticket guard and of GET /v1/receipts/{id}.
func TestAdminKeyScopesOutsideAdminPrefix(t *testing.T) {
	off := false
	for _, mode := range []struct {
		name        string
		legacy      *bool
		legacyOpens bool
	}{
		{"legacy accepted", nil, true},
		{"legacy refused", &off, false},
	} {
		t.Run(mode.name, func(t *testing.T) {
			h, cfg := adminTestHarness(t, mode.legacy, true)
			for _, c := range []struct {
				name   string
				token  string
				allows bool
			}{
				{"admin key", adminTestOperatorKey, true},
				{"replication key", adminTestReplicationKey, false},
				{"read key", adminTestReadKey, false},
				{"coordinator key", cfg.Coordinator.OperatorKey, mode.legacyOpens},
				{"no key", "", false},
			} {
				for _, route := range []adminTestRoute{
					{method: http.MethodGet, path: "/admin/tickets"},
					{method: http.MethodGet, path: "/v1/receipts/req_admin_scope_test"},
				} {
					code := adminTestCall(t, h, route, c.token)
					if c.allows && code == http.StatusUnauthorized {
						t.Errorf("%s on %s = 401, want the operator branch", c.name, route.path)
					}
					if !c.allows && code != http.StatusUnauthorized {
						t.Errorf("%s on %s = %d, want 401", c.name, route.path, code)
					}
				}
			}
		})
	}
}

func adminTestMetrics(t *testing.T, h http.Handler, bearer string) string {
	t.Helper()
	rr := doSupportJSON(t, h, http.MethodGet, "/admin/metrics", bearer, "", nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("/admin/metrics = %d, want 200", rr.Code)
	}
	return rr.Body.String()
}

func adminTestWantLine(t *testing.T, metrics, line string) {
	t.Helper()
	for _, got := range strings.Split(metrics, "\n") {
		if got == line {
			return
		}
	}
	t.Errorf("metrics lack the line %q", line)
}

// TestAdminAuthCounters checks the refusal and legacy-key counters, which are
// how a rollout is watched (the gateway writes no log line for either).
func TestAdminAuthCounters(t *testing.T) {
	h, cfg := adminTestHarness(t, nil, true)
	failures := map[string]int{"admin": 0, "replication": 0, "read": 0, "tickets": 0}
	for _, call := range []struct {
		class string
		route adminTestRoute
		token string
	}{
		{"admin", adminTestRoute{method: http.MethodGet, path: "/admin/policy"}, ""},
		{"admin", adminTestRoute{method: http.MethodGet, path: "/admin/policy"}, adminTestReadKey},
		{"admin", adminTestRoute{method: http.MethodPost, path: "/admin/kill-switch"}, adminTestReplicationKey},
		{"replication", adminTestRoute{method: http.MethodPost, path: "/admin/replication/fence"}, adminTestOperatorKey},
		{"read", adminTestRoute{method: http.MethodGet, path: "/admin/signup-metrics"}, "wrong"},
		{"read", adminTestRoute{method: http.MethodGet, path: "/admin/signup-metrics"}, adminTestReplicationKey},
		{"read", adminTestRoute{method: http.MethodGet, path: "/admin/replication/status"}, "wrong"},
		{"admin", adminTestRoute{method: http.MethodGet, path: "/admin/seller/analytics"}, adminTestReadKey},
		{"tickets", adminTestRoute{method: http.MethodGet, path: "/admin/tickets"}, adminTestReadKey},
	} {
		if code := adminTestCall(t, h, call.route, call.token); code != http.StatusUnauthorized {
			t.Fatalf("%s %s = %d, want 401", call.route.method, call.route.path, code)
		}
		failures[call.class]++
	}
	// A buyer route's optional operator branch counts no refusal.
	if code := adminTestCall(t, h, adminTestRoute{method: http.MethodGet, path: "/v1/receipts/req_admin_counter_test"}, "wrong"); code != http.StatusUnauthorized {
		t.Fatalf("receipt with an unknown key = %d, want 401", code)
	}
	legacy := map[string]int{"admin": 0, "replication": 0, "read": 0, "tickets": 0}
	for _, call := range []struct {
		class string
		route adminTestRoute
	}{
		{"admin", adminTestRoute{method: http.MethodGet, path: "/admin/policy"}},
		{"admin", adminTestRoute{method: http.MethodGet, path: "/v1/receipts/req_admin_counter_test"}},
		{"replication", adminTestRoute{method: http.MethodPost, path: "/admin/replication/unfence"}},
		{"read", adminTestRoute{method: http.MethodGet, path: "/admin/signup-metrics"}},
		{"tickets", adminTestRoute{method: http.MethodGet, path: "/admin/tickets"}},
	} {
		if code := adminTestCall(t, h, call.route, cfg.Coordinator.OperatorKey); code == http.StatusUnauthorized {
			t.Fatalf("coordinator key on %s %s = 401, want it accepted", call.route.method, call.route.path)
		}
		legacy[call.class]++
	}
	// Scoped keys never count as legacy use.
	for _, call := range []struct {
		route adminTestRoute
		token string
	}{
		{adminTestRoute{method: http.MethodGet, path: "/admin/policy"}, adminTestOperatorKey},
		{adminTestRoute{method: http.MethodPost, path: "/admin/replication/unfence"}, adminTestReplicationKey},
		{adminTestRoute{method: http.MethodGet, path: "/admin/tickets"}, adminTestOperatorKey},
	} {
		if code := adminTestCall(t, h, call.route, call.token); code == http.StatusUnauthorized {
			t.Fatalf("scoped key on %s %s = 401", call.route.method, call.route.path)
		}
	}

	metrics := adminTestMetrics(t, h, adminTestReadKey)
	for class, n := range failures {
		adminTestWantLine(t, metrics, fmt.Sprintf("gateway_admin_auth_failures_total{class=%q} %d", class, n))
	}
	for class, n := range legacy {
		adminTestWantLine(t, metrics, fmt.Sprintf("gateway_admin_legacy_key_accepted_total{class=%q} %d", class, n))
	}
	adminTestWantLine(t, metrics, "gateway_admin_legacy_key_enabled 1")

	// The counters are internal: an unauthenticated /metrics scrape through
	// a proxy does not carry them.
	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	req.RemoteAddr = "192.0.2.10:4000"
	req.Header.Set("X-Real-IP", "203.0.113.7")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "gateway_admin_auth_failures_total") {
		t.Fatalf("public /metrics status %d carries the operator-route counters", rec.Code)
	}

	off := false
	hOff, _ := adminTestHarness(t, &off, true)
	adminTestWantLine(t, adminTestMetrics(t, hOff, adminTestOperatorKey), "gateway_admin_legacy_key_enabled 0")
}

func TestAdminScopeForRequest(t *testing.T) {
	for _, tc := range []struct {
		method string
		path   string
		want   adminScope
	}{
		{http.MethodPost, "/admin/replication/fence", adminScopeReplication},
		{http.MethodPost, "/admin/replication/unfence", adminScopeReplication},
		{http.MethodPost, "/admin/replication/demote-reset", adminScopeReplication},
		{http.MethodPost, "/admin/replication/adopt-journal", adminScopeReplication},
		{http.MethodGet, "/admin/replication/fence", adminScopeReplication},
		{http.MethodGet, "/admin/replication/status", adminScopeReplicationStatus},
		{http.MethodHead, "/admin/replication/status", adminScopeReplicationStatus},
		{http.MethodPost, "/admin/replication/status", adminScopeOperator},
		{http.MethodGet, "/admin/signup-metrics", adminScopeRead},
		{http.MethodGet, "/admin/signups/summary", adminScopeRead},
		{http.MethodGet, "/admin/seller/analytics", adminScopeOperator},
		{http.MethodGet, "/admin/notifications/stats", adminScopeRead},
		{http.MethodGet, "/admin/metrics", adminScopeRead},
		{http.MethodGet, "/admin/seller/denylist", adminScopeOperator},
		{http.MethodGet, "/admin/seller/reports", adminScopeOperator},
		{http.MethodPost, "/admin/kill-switch", adminScopeOperator},
		{http.MethodGet, "/admin/explorer/buyers", adminScopeOperator},
		{http.MethodGet, "/admin/replication/status/", adminScopeOperator},
		{http.MethodGet, "/admin/unknown", adminScopeOperator},
	} {
		got := adminScopeForRequest(httptest.NewRequest(tc.method, tc.path, nil))
		if got != tc.want {
			t.Errorf("%s %s scope = %s, want %s", tc.method, tc.path, got.label(), tc.want.label())
		}
	}
}

func TestAdminBearerMatch(t *testing.T) {
	bearer := func(token string) http.Header {
		h := http.Header{}
		if token != "" {
			h.Set("Authorization", "Bearer "+token)
		}
		return h
	}
	off := false
	cfg := config.Config{}
	cfg.Coordinator.OperatorKey = "coordinator-operator-key"
	cfg.Admin.OperatorKey = adminTestOperatorKey
	cfg.Admin.ReplicationKey = adminTestReplicationKey
	cfg.Admin.ReadKey = adminTestReadKey

	for _, tc := range []struct {
		name       string
		token      string
		scope      adminScope
		wantOK     bool
		wantLegacy bool
	}{
		{"operator key, operator scope", adminTestOperatorKey, adminScopeOperator, true, false},
		{"operator key, tickets scope", adminTestOperatorKey, adminScopeTickets, true, false},
		{"operator key, replication scope", adminTestOperatorKey, adminScopeReplication, false, false},
		{"operator key, read scope", adminTestOperatorKey, adminScopeRead, true, false},
		{"replication key, replication scope", adminTestReplicationKey, adminScopeReplication, true, false},
		{"replication key, operator scope", adminTestReplicationKey, adminScopeOperator, false, false},
		{"replication key, read scope", adminTestReplicationKey, adminScopeRead, false, false},
		{"replication key, replication status scope", adminTestReplicationKey, adminScopeReplicationStatus, true, false},
		{"read key, replication status scope", adminTestReadKey, adminScopeReplicationStatus, true, false},
		{"operator key, replication status scope", adminTestOperatorKey, adminScopeReplicationStatus, true, false},
		{"legacy key, replication status scope", "coordinator-operator-key", adminScopeReplicationStatus, true, true},
		{"read key, read scope", adminTestReadKey, adminScopeRead, true, false},
		{"read key, operator scope", adminTestReadKey, adminScopeOperator, false, false},
		{"read key, replication scope", adminTestReadKey, adminScopeReplication, false, false},
		{"legacy key, operator scope", "coordinator-operator-key", adminScopeOperator, true, true},
		{"legacy key, replication scope", "coordinator-operator-key", adminScopeReplication, true, true},
		{"legacy key, read scope", "coordinator-operator-key", adminScopeRead, true, true},
		{"empty bearer", "", adminScopeRead, false, false},
		{"key prefix", adminTestOperatorKey[:len(adminTestOperatorKey)-1], adminScopeOperator, false, false},
	} {
		ok, legacy := adminBearerMatch(bearer(tc.token), &cfg, tc.scope)
		if ok != tc.wantOK || legacy != tc.wantLegacy {
			t.Errorf("%s: got ok=%v legacy=%v, want ok=%v legacy=%v", tc.name, ok, legacy, tc.wantOK, tc.wantLegacy)
		}
	}

	cfg.Admin.AcceptLegacyOperatorKey = &off
	for _, scope := range []adminScope{adminScopeOperator, adminScopeReplication, adminScopeRead, adminScopeTickets, adminScopeReplicationStatus} {
		if ok, legacy := adminBearerMatch(bearer("coordinator-operator-key"), &cfg, scope); ok || legacy {
			t.Errorf("legacy key with the flag off on %s scope: ok=%v legacy=%v, want refused", scope.label(), ok, legacy)
		}
	}

	// An unset scoped key never authorizes, with or without a bearer.
	empty := config.Config{}
	empty.Admin.AcceptLegacyOperatorKey = &off
	for _, scope := range []adminScope{adminScopeOperator, adminScopeReplication, adminScopeRead, adminScopeTickets, adminScopeReplicationStatus} {
		for _, token := range []string{"", "anything"} {
			if ok, _ := adminBearerMatch(bearer(token), &empty, scope); ok {
				t.Errorf("unset keys authorized %q on %s scope", token, scope.label())
			}
		}
	}
}
