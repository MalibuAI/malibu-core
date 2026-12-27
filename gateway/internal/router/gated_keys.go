package router

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"sync"

	ehbp "github.com/augstar/macprovider-ehbp"
	"github.com/augstar/macprovider-gateway/internal/auth"
	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/gatedkey"
)

// Gated keys (SPEC-006-R043). The shared code constants (client name, hop
// headers, refusal codes, model list, tee-router origin) live in package
// gatedkey. No database row, runtime policy, kill switch or env value can
// widen what a gated key may do, or turn its limits off.
const (
	// gatedPerAccountConcurrency caps concurrent gated chat requests per
	// account, so one key holder cannot starve the in-enclave safety check.
	gatedPerAccountConcurrency = 2

	errCodeGatedKeyForbidden        = "gated_key_forbidden"
	errCodeGatedKeyConcurrencyLimit = "gated_key_concurrency_limit"
)

// gatedRefusalMessages are the messages the gateway sends with tee-router's
// own refusals of a gated request. The code is tee-router's; the envelope,
// retryable flag and Retry-After are the gateway's, as for every error.
var gatedRefusalMessages = map[string]string{
	gatedkey.CodeContentPolicy:        "This request was refused by the safety check",
	gatedkey.CodeContextTooLong:       "This conversation is too long for the safety check; start a new chat",
	gatedkey.CodeUnsupportedLanguage:  "This language is not supported by the safety check",
	gatedkey.CodeParameterUnsupported: "This key may only ask for reply text",
	gatedkey.CodeSafetyUnavailable:    "The safety check is temporarily unavailable; retry shortly",
}

// gatedRouteOrigin reports whether a TEE route's upstream is exactly the
// measured tee-router listener (scheme, host and port, with no path, query
// or user info). A gated request is never forwarded anywhere else.
func (s *Server) gatedRouteOrigin(modelCfg config.RouterBackendModelConfig) bool {
	want := gatedkey.TEERouterOrigin
	if s.gatedTEERouterOriginForTest != "" {
		want = s.gatedTEERouterOriginForTest
	}
	u, err := url.Parse(strings.TrimSpace(modelCfg.EHBPUpstreamURL))
	if err != nil || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
		return false
	}
	w, err := url.Parse(want)
	if err != nil {
		return false
	}
	return strings.EqualFold(u.Scheme, w.Scheme) && u.Host == w.Host
}

type gatedKeyCtxKey struct{}

func withGatedKey(ctx context.Context) context.Context {
	return context.WithValue(ctx, gatedKeyCtxKey{}, true)
}

// gatedRequest reports whether the request carried a gated key anywhere.
func gatedRequest(ctx context.Context) bool {
	v, _ := ctx.Value(gatedKeyCtxKey{}).(bool)
	return v
}

// gatedCredentialPresent reports whether a gated key appears in any request
// header value or in the query string, raw or decoded. Every credential the
// gateway reads (Authorization, x-api-key, WebSocket subprotocol, query) is
// covered, so no auth path can see a gated key that this check missed. A
// request that carries one anywhere is treated as gated, which only narrows
// what it may do.
func gatedCredentialPresent(r *http.Request) bool {
	for _, vals := range r.Header {
		for _, v := range vals {
			if strings.Contains(v, auth.GatedKeyPrefix) {
				return true
			}
		}
	}
	if raw := r.URL.RawQuery; raw != "" {
		if strings.Contains(raw, auth.GatedKeyPrefix) {
			return true
		}
		// ParseQuery keeps every pair it can decode even when another is
		// malformed.
		q, _ := url.ParseQuery(raw)
		for k, vals := range q {
			if strings.Contains(k, auth.GatedKeyPrefix) {
				return true
			}
			for _, v := range vals {
				if strings.Contains(v, auth.GatedKeyPrefix) {
					return true
				}
			}
		}
	}
	return false
}

// gatedRouteAllowed is the route allowlist for gated keys. Only exact
// method and path pairs pass; every other route, method or path spelling is
// refused. Sealed-chat and own-key checks happen in the handlers.
func gatedRouteAllowed(method, path string) bool {
	switch {
	case method == http.MethodPost && path == "/v1/chat/completions":
		return true
	case method == http.MethodGet && (path == "/v1/models" || path == "/v1/balance" || path == "/v1/plans/me"):
		return true
	case method == http.MethodGet && path == "/v1/app/free-quota":
		return true
	case method == http.MethodPost && path == "/v1/auth/appattest/link":
		return true
	case method == http.MethodGet && strings.HasPrefix(path, upstreamEvidencePathPrefix):
		// SPEC-006-R046: the Hop-2 evidence fetch, one sha256:<hex> segment.
		return upstreamEvidenceSegmentOK(strings.TrimPrefix(path, upstreamEvidencePathPrefix))
	case method == http.MethodPost && strings.HasPrefix(path, "/auth/api-keys/") && strings.HasSuffix(path, "/revoke"):
		keyID := strings.TrimSuffix(strings.TrimPrefix(path, "/auth/api-keys/"), "/revoke")
		return keyID != "" && !strings.Contains(keyID, "/")
	}
	return false
}

// refuseGatedRoute runs in the middleware before any handler. A request with
// a gated key on a route outside the allowlist gets 403; an allowed one is
// marked gated for the handlers.
func (s *Server) refuseGatedRoute(w http.ResponseWriter, r *http.Request) (*http.Request, bool) {
	if !gatedCredentialPresent(r) {
		return r, true
	}
	if !gatedRouteAllowed(r.Method, r.URL.Path) {
		writeError(w, http.StatusForbidden, "permission_error", errCodeGatedKeyForbidden, "This key can only be used for sealed chat with its listed models")
		return r, false
	}
	if r.Method == http.MethodGet && (r.URL.Path == "/v1/balance" || r.URL.Path == "/v1/plans/me") && s.gatedKeyIsAppGuest(r) {
		// SPEC-006-R046: a guest key has no account to show.
		writeError(w, http.StatusForbidden, "permission_error", "app_guest_no_account", "Guest keys have no account; sign in to see a balance or plan")
		return r, false
	}
	return r.WithContext(withGatedKey(r.Context())), true
}

// gatedKeyIsAppGuest reports whether the request's bearer is a guest key
// (SPEC-006-R046). Any lookup failure answers false and leaves the request
// to its handler's own authentication.
func (s *Server) gatedKeyIsAppGuest(r *http.Request) bool {
	token, ok := extractBearerToken(r.Header.Get("Authorization"))
	if !ok || token == "" {
		return false
	}
	v, err := s.keyMgr.Validate(r.Context(), s.readStore(), token)
	return err == nil && v.ConcurrencyClass == appGuestConcurrencyClass
}

func writeGatedKeyForbidden(w http.ResponseWriter, msg string) {
	writeError(w, http.StatusForbidden, "permission_error", errCodeGatedKeyForbidden, msg)
}

// gatedConcurrency is the in-memory per-account limit on concurrent gated
// chat requests.
type gatedConcurrency struct {
	mu     sync.Mutex
	active map[string]int
}

func (g *gatedConcurrency) acquire(accountID string) (func(), bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.active == nil {
		g.active = make(map[string]int)
	}
	if g.active[accountID] >= gatedPerAccountConcurrency {
		return nil, false
	}
	g.active[accountID]++
	var once sync.Once
	return func() {
		once.Do(func() {
			g.mu.Lock()
			defer g.mu.Unlock()
			if g.active[accountID] <= 1 {
				delete(g.active, accountID)
				return
			}
			g.active[accountID]--
		})
	}, true
}

// gatedChatAdmit checks a gated chat request after authentication: only an
// API key may make it, and only as sealed (EHBP) chat. It returns the
// release func for the per-account concurrency slot when admitted.
func (s *Server) gatedChatAdmit(w http.ResponseWriter, r *http.Request, authn authResult) (func(), bool) {
	if authn.Bearer == nil || authn.Demo || authn.WalletSession != nil || !auth.IsGatedKey(bearerTokenOf(r)) {
		writeGatedKeyForbidden(w, "This key can only be used as an API key bearer token")
		return nil, false
	}
	if len(r.Header.Values(ehbp.EncapsulatedKeyHeader)) == 0 || r.URL.Path != "/v1/chat/completions" {
		writeGatedKeyForbidden(w, "This key can only be used for sealed (EHBP) chat completions")
		return nil, false
	}
	release, ok := s.gatedConcurrency.acquire(authn.Bearer.AccountID)
	if !ok {
		writeError(w, http.StatusTooManyRequests, "rate_limit_exceeded", errCodeGatedKeyConcurrencyLimit, "Too many requests in progress for this account; retry when one finishes")
		return nil, false
	}
	return release, true
}

// bearerTokenOf returns the Authorization bearer token, or "".
func bearerTokenOf(r *http.Request) string {
	tok, ok := extractBearerToken(r.Header.Get("Authorization"))
	if !ok {
		return ""
	}
	return tok
}

// upstreamEvidenceSegmentOK accepts exactly "sha256:" and 64 lowercase hex
// characters, the only evidence id a gated key may fetch.
func upstreamEvidenceSegmentOK(seg string) bool {
	hexPart, ok := strings.CutPrefix(seg, "sha256:")
	if !ok || len(hexPart) != 64 {
		return false
	}
	for _, c := range hexPart {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}
