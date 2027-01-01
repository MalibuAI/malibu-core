package router

import (
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"

	"github.com/augstar/macprovider-gateway/internal/config"
)

// adminScope names the credential class an operator route requires
// (SPEC-006-R042).
type adminScope int

const (
	// adminScopeOperator covers the general /admin/* routes and the operator
	// branches of buyer routes: admin.operator_key.
	adminScopeOperator adminScope = iota
	// adminScopeReplication covers replication control (fence, unfence,
	// demote-reset): admin.replication_key.
	adminScopeReplication
	// adminScopeRead covers GET on the metrics routes: admin.read_key or
	// admin.operator_key.
	adminScopeRead
	// adminScopeTickets labels the /admin/tickets* guard in the counters. Its
	// operator arm takes the adminScopeOperator keys.
	adminScopeTickets
	// adminScopeCount is the number of counter classes; the scopes above it
	// each have a counter, the ones below are counted under another class.
	adminScopeCount
	// adminScopeReplicationStatus covers GET /admin/replication/status: the
	// adminScopeRead keys and admin.replication_key. Counted as
	// adminScopeRead.
	adminScopeReplicationStatus
)

// counted returns the scope whose counters a request of this scope uses.
func (s adminScope) counted() adminScope {
	if s == adminScopeReplicationStatus {
		return adminScopeRead
	}
	return s
}

func (s adminScope) label() string {
	switch s.counted() {
	case adminScopeOperator:
		return "admin"
	case adminScopeReplication:
		return "replication"
	case adminScopeRead:
		return "read"
	case adminScopeTickets:
		return "tickets"
	}
	return "unknown"
}

// adminReplicationStatusPath is the one read route the replication key opens.
const adminReplicationStatusPath = "/admin/replication/status"

// adminReadPaths are the routes the read-only key opens, with GET or HEAD.
var adminReadPaths = map[string]struct{}{
	adminReplicationStatusPath:   {},
	"/admin/signup-metrics":      {},
	"/admin/signups/summary":     {},
	"/admin/notifications/stats": {},
	"/admin/metrics":             {},
	"/admin/app-attest/summary":  {},
}

// adminReplicationPaths are the replication control routes.
var adminReplicationPaths = map[string]struct{}{
	"/admin/replication/fence":         {},
	"/admin/replication/unfence":       {},
	"/admin/replication/demote-reset":  {},
	"/admin/replication/adopt-journal": {},
}

// adminScopeForRequest returns the scope a request under /admin/ needs. It is
// the one table behind the per-handler guards and the header audit gate.
func adminScopeForRequest(r *http.Request) adminScope {
	path := r.URL.Path
	if _, ok := adminReplicationPaths[path]; ok {
		return adminScopeReplication
	}
	if _, ok := adminReadPaths[path]; ok && (r.Method == http.MethodGet || r.Method == http.MethodHead) {
		if path == adminReplicationStatusPath {
			return adminScopeReplicationStatus
		}
		return adminScopeRead
	}
	return adminScopeOperator
}

// adminBearerMatch reports whether the request bearer is a key of the given
// scope. legacy is true when only coordinator.operator_key matched, which is
// accepted on every scope while admin.accept_legacy_operator_key is on. Every
// candidate is compared (constant time each), with no early return.
func adminBearerMatch(headers http.Header, cfg *config.Config, scope adminScope) (ok bool, legacy bool) {
	var scoped bool
	switch scope {
	case adminScopeOperator, adminScopeTickets:
		scoped = operatorBearerAuthorized(headers, cfg.Admin.OperatorKey)
	case adminScopeReplication:
		scoped = operatorBearerAuthorized(headers, cfg.Admin.ReplicationKey)
	case adminScopeRead:
		read := operatorBearerAuthorized(headers, cfg.Admin.ReadKey)
		operator := operatorBearerAuthorized(headers, cfg.Admin.OperatorKey)
		scoped = read || operator
	case adminScopeReplicationStatus:
		read := operatorBearerAuthorized(headers, cfg.Admin.ReadKey)
		operator := operatorBearerAuthorized(headers, cfg.Admin.OperatorKey)
		replication := operatorBearerAuthorized(headers, cfg.Admin.ReplicationKey)
		scoped = read || operator || replication
	}
	old := operatorBearerAuthorized(headers, cfg.Coordinator.OperatorKey) && cfg.Admin.LegacyOperatorKeyAccepted()
	return scoped || old, old && !scoped
}

// adminAuthMetrics counts operator-route authentication outcomes per scope.
// The zero value is ready to use.
type adminAuthMetrics struct {
	failures [adminScopeCount]atomic.Uint64
	legacy   [adminScopeCount]atomic.Uint64
}

func (m *adminAuthMetrics) recordFailure(scope adminScope) {
	scope = scope.counted()
	if scope >= 0 && scope < adminScopeCount {
		m.failures[scope].Add(1)
	}
}

func (m *adminAuthMetrics) recordLegacy(scope adminScope) {
	scope = scope.counted()
	if scope >= 0 && scope < adminScopeCount {
		m.legacy[scope].Add(1)
	}
}

func (m *adminAuthMetrics) prometheus(legacyAccepted bool) string {
	var b strings.Builder
	b.WriteString("# HELP gateway_admin_auth_failures_total Operator-route requests refused for a missing or wrong bearer, by key class.\n")
	b.WriteString("# TYPE gateway_admin_auth_failures_total counter\n")
	for scope := adminScope(0); scope < adminScopeCount; scope++ {
		fmt.Fprintf(&b, "gateway_admin_auth_failures_total{class=%q} %d\n", scope.label(), m.failures[scope].Load())
	}
	b.WriteString("# HELP gateway_admin_legacy_key_accepted_total Operator-route requests authorized by coordinator.operator_key, by key class.\n")
	b.WriteString("# TYPE gateway_admin_legacy_key_accepted_total counter\n")
	for scope := adminScope(0); scope < adminScopeCount; scope++ {
		fmt.Fprintf(&b, "gateway_admin_legacy_key_accepted_total{class=%q} %d\n", scope.label(), m.legacy[scope].Load())
	}
	enabled := 0
	if legacyAccepted {
		enabled = 1
	}
	b.WriteString("# HELP gateway_admin_legacy_key_enabled Whether coordinator.operator_key is accepted on operator routes (admin.accept_legacy_operator_key).\n")
	b.WriteString("# TYPE gateway_admin_legacy_key_enabled gauge\n")
	fmt.Fprintf(&b, "gateway_admin_legacy_key_enabled %d\n", enabled)
	return b.String()
}

// adminAuthorized is the guard behind every operator route: it answers 401
// and counts the refusal unless the bearer is a key of the given scope.
func (s *Server) adminAuthorized(w http.ResponseWriter, r *http.Request, scope adminScope) bool {
	ok, legacy := adminBearerMatch(r.Header, &s.cfg, scope)
	if !ok {
		s.adminAuth.recordFailure(scope)
		writeError(w, http.StatusUnauthorized, "authentication_error", "invalid_operator_token", "Invalid operator token")
		return false
	}
	if legacy {
		s.adminAuth.recordLegacy(scope)
	}
	return true
}

// replicationAuthorized guards replication control (fence, unfence,
// demote-reset).
func (s *Server) replicationAuthorized(w http.ResponseWriter, r *http.Request) bool {
	return s.adminAuthorized(w, r, adminScopeReplication)
}

// adminReadAuthorized guards the status and metrics routes with the scope
// adminScopeForRequest gives the request. The read-only key is accepted for
// GET and HEAD on a listed path only; any other request needs the operator
// key.
func (s *Server) adminReadAuthorized(w http.ResponseWriter, r *http.Request) bool {
	return s.adminAuthorized(w, r, adminScopeForRequest(r))
}

// operatorBearerPresent reports whether a buyer route's optional operator
// branch applies. It writes nothing and counts no refusal: a request without
// an operator key continues as a buyer request.
func (s *Server) operatorBearerPresent(r *http.Request) bool {
	ok, legacy := adminBearerMatch(r.Header, &s.cfg, adminScopeOperator)
	if ok && legacy {
		s.adminAuth.recordLegacy(adminScopeOperator)
	}
	return ok
}
