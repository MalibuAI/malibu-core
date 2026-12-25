package router

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
)

// Free access (router_backend.free_access): one model id served at no charge
// to accounts with an active paid subscription.
//
//   - Every "-free" spelling whose base resolves to the paid model is claimed
//     here (matchModel), so it is never routed, admitted or billed as the paid
//     model, whether or not the feature is on.
//   - The coordinator decides entitlement and the per-account and global
//     daily limits, and admits a zero-bound hold (free_access_applied); the
//     gateway refuses to serve without that confirmation.
//   - The request goes only to the paid model's relay leg, re-pointed at the
//     relay's free service, with an opaque per-account reference the relay
//     counts against its own daily limits. No other leg, no seller offer, no
//     fleet spillover and no models[] fallback.
//   - In a coordinator outage a free request is admitted offline only within
//     the account's and the coordinator's daily requests left at the last
//     admit (offline admit v2, class free_access); the late admit counts it.
//   - Every refusal is a 429 (403 without a subscription) naming the paid
//     model; the free service's answers never touch the paid model's breaker,
//     cooldown or adaptive state, which share the relay's base URL.

const (
	// freeAccessAccountRefHeader carries the opaque per-account reference
	// to Malibu relay targets (/_relay/) on authenticated routed requests
	// (free-access, paid, and Unlimited). Set by the gateway only: routed
	// upstream requests carry allowlisted headers, so a client copy is never
	// forwarded, and non-relay upstreams never receive this header.
	freeAccessAccountRefHeader = "X-Malibu-Account-Ref"
	// freeAccessPaidAlternativeHeader names the paid model on free refusals.
	freeAccessPaidAlternativeHeader = "X-Malibu-Paid-Alternative"

	errCodeFreeModelUnavailable  = "free_model_unavailable"
	errCodeFreeModelDailyLimit   = "free_model_daily_limit"
	errCodeFreeModelSubscription = "free_model_requires_subscription"

	freeAccessRetryAfterUnavailable = 60 * time.Second
)

// freeAccessConfig is router_backend.free_access with defaults filled in.
func (m *routerBackendManager) freeAccessConfig() config.RouterBackendFreeAccessConfig {
	if m == nil {
		return config.RouterBackendFreeAccessConfig{}.Effective()
	}
	return m.cfg.FreeAccess.Effective()
}

// freeAccessEnabled reports whether the free model is served.
func (m *routerBackendManager) freeAccessEnabled() bool {
	return m != nil && m.cfg.FreeAccess.Enabled
}

// matchFreeAccessModel claims model when it is a "-free" spelling of the
// paid model. handled is false for every other model.
func (m *routerBackendManager) matchFreeAccessModel(model string) (cfg config.RouterBackendModelConfig, ok, handled bool) {
	lower := config.StripMalibuModelPrefix(model)
	base, isFree := strings.CutSuffix(lower, "-free")
	if !isFree || base == "" {
		return config.RouterBackendModelConfig{}, false, false
	}
	fa := m.freeAccessConfig()
	paid, paidOK := m.matchModelBase(fa.PaidModelID)
	if !paidOK {
		return config.RouterBackendModelConfig{}, false, false
	}
	if lower != fa.ModelID {
		baseCfg, baseOK := m.matchModelBase(base)
		if !baseOK || baseCfg.ID != paid.ID {
			return config.RouterBackendModelConfig{}, false, false
		}
	}
	return freeAccessModelConfig(paid, fa), true, true
}

// freeAccessModelConfig builds the free route from the paid one: the paid
// model's limits and capabilities, but only its first relay leg, pointed at
// the relay's free service, with every alternative path removed.
func freeAccessModelConfig(paid config.RouterBackendModelConfig, fa config.RouterBackendFreeAccessConfig) config.RouterBackendModelConfig {
	c := paid
	c.ID = fa.ModelID
	c.Aliases = nil
	c.UpstreamID = fa.UpstreamID
	c.AllowSpillover = false
	c.EHBPEnabled = false
	c.EHBPUpstreamURL = ""
	c.EHBPInboundToken = ""
	c.EHBPEnclaveCache = false
	c.ZDR = false
	c.FreeAccess = true
	c.Upstreams = nil
	for _, u := range paid.Upstreams {
		if !isRelayBaseURL(u.BaseURL) {
			continue
		}
		c.Upstreams = []config.RouterBackendUpstreamConfig{{
			BaseURL:              u.BaseURL,
			APIKey:               u.APIKey,
			UpstreamID:           fa.UpstreamID,
			HeaderTimeoutSeconds: u.HeaderTimeoutSeconds,
		}}
		break
	}
	if len(c.Upstreams) == 0 && len(paid.Upstreams) > 0 {
		// A multi-leg paid model with no relay leg: nothing may serve free.
		c.BaseURL = ""
	}
	return c
}

// freeAccessTargets returns the one relay target of a free route, or none.
func (m *routerBackendManager) freeAccessTargets(modelCfg config.RouterBackendModelConfig) []routedUpstreamTarget {
	if len(modelCfg.Upstreams) == 0 && strings.TrimSpace(modelCfg.BaseURL) == "" {
		return nil
	}
	var out []routedUpstreamTarget
	for _, t := range m.upstreamsFor(modelCfg) {
		if isRelayBaseURL(t.baseURL) && t.upstreamID == m.freeAccessConfig().UpstreamID {
			t.equivalentGroup, t.verifiedEquiv, t.unlimitedEligible, t.zdr = "", nil, false, false
			out = append(out, t)
			break
		}
	}
	return out
}

// freeAccessAccountRef is the opaque, stable per-account reference sent to
// Malibu relay targets (/_relay/): an HMAC of the account id under the
// gateway's routed secret, never the account id itself.
func (m *routerBackendManager) freeAccessAccountRef(accountID string) string {
	if m == nil || accountID == "" || len(m.cacheSecret) == 0 {
		return ""
	}
	mac := hmac.New(sha256.New, m.cacheSecret)
	writeLenPrefixed(mac, "malibu-free-access-account-ref-v1")
	writeLenPrefixed(mac, accountID)
	return "far_" + hex.EncodeToString(mac.Sum(nil)[:16])
}

type freeAccessAccountRefKey struct{}

func withFreeAccessAccountRef(ctx context.Context, ref string) context.Context {
	return context.WithValue(ctx, freeAccessAccountRefKey{}, ref)
}

func freeAccessAccountRefFrom(ctx context.Context) string {
	v, _ := ctx.Value(freeAccessAccountRefKey{}).(string)
	return v
}

// isFreeAccessModelID reports whether model is claimed by free access.
func (s *Server) isFreeAccessModelID(model string) bool {
	if s == nil || s.routerBackend == nil {
		return false
	}
	_, _, handled := s.routerBackend.matchFreeAccessModel(model)
	return handled
}

// writeFreeAccessRefusal answers a free request the free path cannot serve,
// naming the paid model. It never offers or performs a paid fallback.
func (s *Server) writeFreeAccessRefusal(w http.ResponseWriter, status int, code string, retryAfter time.Duration) {
	paid := s.routerBackend.freeAccessConfig().PaidModelID
	typ := "rate_limit_exceeded"
	var msg string
	switch code {
	case errCodeFreeModelSubscription:
		typ = "permission_error"
		msg = "The free model needs an active paid subscription. Use " + paid + " (paid) instead."
	case errCodeFreeModelDailyLimit:
		msg = "Daily free request limit reached. Use " + paid + " (paid) instead."
	default:
		msg = "Free capacity is unavailable right now. Use " + paid + " (paid) instead."
	}
	if retryAfter > 0 {
		w.Header().Set("Retry-After", strconv.FormatInt(int64((retryAfter+time.Second-1)/time.Second), 10))
	}
	w.Header().Set(freeAccessPaidAlternativeHeader, paid)
	writeError(w, status, typ, code, msg)
}

// freeAccessAdmitRefusal maps a coordinator admit refusal of a free request.
// Coordinator outages keep their own 5xx answer (handled=false).
func (s *Server) freeAccessAdmitRefusal(admitErr *routedBillingHTTPError) (status int, code string, retryAfter time.Duration, handled bool) {
	switch admitErr.RawCode {
	case "free_access_requires_subscription":
		return http.StatusForbidden, errCodeFreeModelSubscription, 0, true
	case "free_access_daily_limit", "free_access_global_limit":
		return http.StatusTooManyRequests, errCodeFreeModelDailyLimit, untilNextUTCDay(s.now()), true
	case "routed_hold_conflict", "model_not_allowed_for_key":
		return 0, "", 0, false
	}
	if admitErr.RawStatus == http.StatusPaymentRequired {
		// A blocked balance (dispute, clawback) is not a capacity problem.
		return 0, "", 0, false
	}
	if admitErr.RawStatus >= 400 && admitErr.RawStatus < 500 {
		// free_access_unavailable, an older coordinator refusing the
		// free_access field, or any other definite refusal.
		return http.StatusTooManyRequests, errCodeFreeModelUnavailable, freeAccessRetryAfterUnavailable, true
	}
	return 0, "", 0, false
}

// untilNextUTCDay is the wait until the next UTC midnight, when daily free
// limits reset.
func untilNextUTCDay(now time.Time) time.Duration {
	now = now.UTC()
	return time.Date(now.Year(), now.Month(), now.Day()+1, 0, 0, 0, 0, time.UTC).Sub(now)
}

// freeAccessUpstreamRetryAfter is the Retry-After for a relay refusal of the
// free service: the relay's own value when it gave one (bounded to a day),
// else a minute.
func freeAccessUpstreamRetryAfter(d time.Duration) time.Duration {
	if d <= 0 {
		return freeAccessRetryAfterUnavailable
	}
	return min(d, 24*time.Hour)
}

// freeAccessModelEntry is the /v1/models entry of the free model: listed only
// while free access is on and its relay route exists, never for demo callers,
// with no aliases (each "-free" spelling still resolves to it).
func (s *Server) freeAccessModelEntry(created int64, isDemo bool, seenExactLower map[string]bool) map[string]any {
	if isDemo || s.routerBackend == nil || !s.routerBackend.freeAccessEnabled() {
		return nil
	}
	fa := s.routerBackend.freeAccessConfig()
	cfg, ok, _ := s.routerBackend.matchFreeAccessModel(fa.ModelID)
	if !ok || len(s.routerBackend.freeAccessTargets(cfg)) == 0 || seenExactLower[strings.ToLower(cfg.ID)] {
		return nil
	}
	seenExactLower[strings.ToLower(cfg.ID)] = true
	entry := s.buildRoutedModelEntry(cfg, created, isDemo, map[string]bool{})
	entry["aliases"] = []string{}
	entry["free_access"] = map[string]any{
		"requires":         "active_paid_subscription",
		"paid_alternative": fa.PaidModelID,
	}
	return entry
}

// freeAccessSlotModelID is the model id whose per-model routed slot cap free
// requests share: the paid model's, else the free id itself.
func (m *routerBackendManager) freeAccessSlotModelID() string {
	fa := m.freeAccessConfig()
	if paid, ok := m.matchModelBase(fa.PaidModelID); ok && paid.ID != "" {
		return paid.ID
	}
	return fa.ModelID
}

// isFreeAccessSpelling reports whether id is a -free spelling of the free
// access paid model (norm is id's normalized key), enabled or not.
func (m *routerBackendManager) isFreeAccessSpelling(id, norm string) bool {
	lower := config.StripMalibuModelPrefix(id)
	if !strings.HasSuffix(lower, "-free") {
		return false
	}
	fa := m.freeAccessConfig()
	return norm == config.NormalizeModelKey(fa.PaidModelID) || lower == fa.ModelID
}
