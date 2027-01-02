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

// Free access (router_backend.free_access): one or more model ids served at
// no charge to entitled accounts.
//
//   - Every configured "-free" model, every "-free" spelling whose base
//     resolves to a configured model's paid model, and any unconfigured
//     "*-free" spelling whose base resolves to a known paid model in
//     router_backend is claimed here (matchModel), so it is never routed,
//     admitted or billed as the paid model, whether or not the feature is on.
//   - The coordinator decides entitlement (including tier) and daily limits,
//     and admits a zero-bound hold (free_access_applied); the gateway refuses
//     to serve without that confirmation.
//   - Each request goes only to its paid model's relay leg, re-pointed at the
//     relay's free service, with an opaque per-account reference the relay
//     counts against its own daily limits. No other leg, no seller offer, no
//     fleet spillover and no models[] fallback.
//   - In a coordinator outage a paid-tier free request is admitted offline
//     only within the account's and the coordinator's daily requests left at
//     the last admit (offline admit v2, class free_access); test_drive is
//     never offline-eligible.
//   - Every refusal is a 429 (403 without entitlement) naming the paid model;
//     the free service's answers never touch the paid model's breaker,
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

	freeAccessTestDriveMaxOutputTokens int64 = 16_384
	freeAccessTestDriveContextWindow   int   = 131_072
)

type verifiedIdentityLookup interface {
	HasVerifiedIdentity(ctx context.Context, accountID string) (bool, error)
}

// accountHasVerifiedIdentity reports whether accountID holds a verified OAuth
// identity (github or google). Fails closed to false on empty/demo accounts,
// missing lookup support, or any error.
func (s *Server) accountHasVerifiedIdentity(ctx context.Context, accountID string) bool {
	if s == nil || accountID == "" || strings.HasPrefix(accountID, "demo:") {
		return false
	}
	rs := s.readStore()
	if rs == nil {
		return false
	}
	lookup, ok := rs.(verifiedIdentityLookup)
	if !ok {
		return false
	}
	verified, err := lookup.HasVerifiedIdentity(ctx, accountID)
	if err != nil {
		return false
	}
	return verified
}

// freeAccessConfig is router_backend.free_access with legacy defaults filled in.
func (m *routerBackendManager) freeAccessConfig() config.RouterBackendFreeAccessConfig {
	if m == nil {
		return config.RouterBackendFreeAccessConfig{}.Effective()
	}
	return m.cfg.FreeAccess.Effective()
}

// freeAccessModels returns all normalized configured free access entries.
func (m *routerBackendManager) freeAccessModels() []config.RouterBackendFreeAccessModelConfig {
	if m == nil {
		return config.RouterBackendFreeAccessConfig{}.EffectiveModels()
	}
	return m.cfg.FreeAccess.EffectiveModels()
}

// freeAccessEnabled reports whether free access is enabled.
func (m *routerBackendManager) freeAccessEnabled() bool {
	return m != nil && m.cfg.FreeAccess.Enabled
}

// matchFreeAccessModel claims model when it matches any configured free model,
// any "-free" spelling whose base resolves to a configured entry's paid model,
// or any unconfigured "*-free" spelling whose base resolves to a known paid
// model in router_backend (returning an unroutable FreeAccess route so it
// cleanly refuses 429 pointing at the paid model and is never billed as paid).
func (m *routerBackendManager) matchFreeAccessModel(model string) (cfg config.RouterBackendModelConfig, ok, handled bool) {
	lower := config.StripMalibuModelPrefix(model)
	entries := m.freeAccessModels()
	// 1. Exact match against a configured free model id.
	for _, entry := range entries {
		if lower == entry.ModelID {
			paid, paidOK := m.matchModelBase(entry.PaidModelID)
			if !paidOK {
				return expiredFreeAccessModelConfig(config.RouterBackendModelConfig{ID: entry.PaidModelID}, lower), true, true
			}
			return applyFreeAccessDiscoveredVision(freeAccessModelConfig(paid, entry), m.discoveredFreeVision(entry)), true, true
		}
	}
	// 2. Any "-free" spelling whose base resolves to a configured entry's paid
	// model, or to any known paid model in router_backend.
	base, isFree := strings.CutSuffix(lower, "-free")
	if !isFree || base == "" {
		return config.RouterBackendModelConfig{}, false, false
	}
	// Never shadow an exact registered routed model whose own id ends in -free.
	if direct, directOK := m.matchModelBase(lower); directOK && strings.EqualFold(direct.ID, lower) {
		return config.RouterBackendModelConfig{}, false, false
	}
	baseCfg, baseOK := m.matchModelBase(base)
	if !baseOK {
		return config.RouterBackendModelConfig{}, false, false
	}
	for _, entry := range entries {
		if paid, paidOK := m.matchModelBase(entry.PaidModelID); paidOK && paid.ID == baseCfg.ID {
			return applyFreeAccessDiscoveredVision(freeAccessModelConfig(paid, entry), m.discoveredFreeVision(entry)), true, true
		}
	}
	// Unconfigured / expired "*-free" spelling of a known paid model: claim it
	// with no upstreams so it refuses 429 with X-Malibu-Paid-Alternative and
	// is never routed or billed as paid.
	return expiredFreeAccessModelConfig(baseCfg, lower), true, true
}

// expiredFreeAccessModelConfig builds an unroutable free-access route for an
// unconfigured or retired "*-free" spelling of a known paid model.
func expiredFreeAccessModelConfig(paid config.RouterBackendModelConfig, lowerID string) config.RouterBackendModelConfig {
	c := paid
	c.ID = lowerID
	c.Aliases = nil
	c.UpstreamID = ""
	c.AllowSpillover = false
	c.EHBPEnabled = false
	c.EHBPUpstreamURL = ""
	c.EHBPInboundToken = ""
	c.EHBPEnclaveCache = false
	c.ZDR = false
	c.FreeAccess = true
	c.FreeAccessPaidModelID = paid.ID
	c.FreeAccessMinTier = ""
	c.Upstreams = nil
	c.BaseURL = ""
	return c
}

// freeAccessModelConfig builds the free route from the paid one: the paid
// model's limits and capabilities, but only its first relay leg, pointed at
// the relay's free service, with every alternative path removed.
func freeAccessModelConfig(paid config.RouterBackendModelConfig, entry config.RouterBackendFreeAccessModelConfig) config.RouterBackendModelConfig {
	c := paid
	c.ID = entry.ModelID
	c.Aliases = nil
	c.UpstreamID = entry.UpstreamID
	c.AllowSpillover = false
	c.EHBPEnabled = false
	c.EHBPUpstreamURL = ""
	c.EHBPInboundToken = ""
	c.EHBPEnclaveCache = false
	c.ZDR = false
	c.FreeAccess = true
	c.FreeAccessPaidModelID = entry.PaidModelID
	c.FreeAccessMinTier = entry.MinTier
	if entry.MaxOutputTokens > 0 {
		want := min(entry.MaxOutputTokens, config.ModelMaxOutputTokensCeiling)
		if paid.MaxOutputTokens > 0 && paid.MaxOutputTokens < want {
			c.MaxOutputTokens = paid.MaxOutputTokens
		} else {
			c.MaxOutputTokens = want
		}
	} else if entry.MinTier == config.FreeAccessTierTestDrive && (paid.MaxOutputTokens == 0 || paid.MaxOutputTokens > freeAccessTestDriveMaxOutputTokens) {
		c.MaxOutputTokens = freeAccessTestDriveMaxOutputTokens
	}
	if entry.ContextWindow > 0 {
		want := int(min(entry.ContextWindow, config.FreeAccessMaxContextWindowCeiling))
		if paid.ContextWindow > 0 && paid.ContextWindow < want {
			c.ContextWindow = paid.ContextWindow
		} else {
			c.ContextWindow = want
		}
	} else if entry.MinTier == config.FreeAccessTierTestDrive && (paid.ContextWindow == 0 || paid.ContextWindow > freeAccessTestDriveContextWindow) {
		c.ContextWindow = freeAccessTestDriveContextWindow
	}
	c.Upstreams = nil
	for _, u := range paid.Upstreams {
		if !isRelayBaseURL(u.BaseURL) {
			continue
		}
		c.Upstreams = []config.RouterBackendUpstreamConfig{{
			BaseURL:              u.BaseURL,
			APIKey:               u.APIKey,
			UpstreamID:           entry.UpstreamID,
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
	if modelCfg.UpstreamID == "" || (len(modelCfg.Upstreams) == 0 && strings.TrimSpace(modelCfg.BaseURL) == "") {
		return nil
	}
	var out []routedUpstreamTarget
	for _, t := range m.upstreamsFor(modelCfg) {
		if isRelayBaseURL(t.baseURL) && t.upstreamID == modelCfg.UpstreamID {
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
func (s *Server) writeFreeAccessRefusal(w http.ResponseWriter, status int, code string, retryAfter time.Duration, paidAlt string) {
	paid := strings.TrimSpace(paidAlt)
	if paid == "" && (s.routerBackend == nil || len(s.routerBackend.cfg.FreeAccess.Models) == 0) {
		paid = s.routerBackend.freeAccessConfig().PaidModelID
	}
	altClause := "Use the paid model instead."
	if paid != "" {
		altClause = "Use " + paid + " (paid) instead."
	}
	typ := "rate_limit_exceeded"
	var msg string
	switch code {
	case errCodeFreeModelSubscription:
		typ = "permission_error"
		msg = "The free model needs an active paid subscription. " + altClause
	case errCodeFreeModelDailyLimit:
		msg = "Daily free request limit reached. " + altClause
	default:
		msg = "Free capacity is unavailable right now. " + altClause
	}
	if retryAfter > 0 {
		w.Header().Set("Retry-After", strconv.FormatInt(int64((retryAfter+time.Second-1)/time.Second), 10))
	}
	if paid != "" {
		w.Header().Set(freeAccessPaidAlternativeHeader, paid)
	}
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

func freeAccessRequiresLabel(minTier string) string {
	switch strings.ToLower(strings.TrimSpace(minTier)) {
	case config.FreeAccessTierTestDrive:
		return "verified_account"
	case config.FreeAccessTierProPlus:
		return "pro_max_or_unlimited_subscription"
	default:
		return "active_paid_subscription_or_deposit"
	}
}

// freeAccessModelEntries returns the /v1/models entries for all active
// configured free models: listed only while free access is on and each model's
// relay route exists, never for demo callers, with no aliases (each "-free"
// spelling still resolves to it). free_access carries min_tier, requires,
// paid_alternative and expires_at (RFC 3339 UTC string when a rotation end is
// scheduled, or explicit null when open-ended so clients can distinguish it
// from a legacy response where the key is absent), plus starts_at when set.
func (s *Server) freeAccessModelEntries(created int64, isDemo bool, seenExactLower map[string]bool) []map[string]any {
	if isDemo || s.routerBackend == nil || !s.routerBackend.freeAccessEnabled() {
		return nil
	}
	var out []map[string]any
	for _, fa := range s.routerBackend.freeAccessModels() {
		cfg, ok, _ := s.routerBackend.matchFreeAccessModel(fa.ModelID)
		if !ok || len(s.routerBackend.freeAccessTargets(cfg)) == 0 || seenExactLower[strings.ToLower(cfg.ID)] {
			continue
		}
		seenExactLower[strings.ToLower(cfg.ID)] = true
		entry := s.buildRoutedModelEntry(cfg, created, isDemo, map[string]bool{})
		entry["aliases"] = []string{}
		var expiresAt any
		if fa.ExpiresAt != "" {
			expiresAt = fa.ExpiresAt
		}
		meta := map[string]any{
			"min_tier":         fa.MinTier,
			"requires":         freeAccessRequiresLabel(fa.MinTier),
			"paid_alternative": fa.PaidModelID,
			"expires_at":       expiresAt,
		}
		// Optional scheduled start (RFC 3339 UTC); omitted when unset.
		if fa.StartsAt != "" {
			meta["starts_at"] = fa.StartsAt
		}
		entry["free_access"] = meta
		out = append(out, entry)
	}
	return out
}

// freeAccessSlotModelIDFor is the model id whose per-model routed slot cap
// free requests for modelCfg share: the paid model's, else the free id itself.
func (m *routerBackendManager) freeAccessSlotModelIDFor(modelCfg config.RouterBackendModelConfig) string {
	if modelCfg.FreeAccessPaidModelID != "" {
		if paid, ok := m.matchModelBase(modelCfg.FreeAccessPaidModelID); ok && paid.ID != "" {
			return paid.ID
		}
	}
	return modelCfg.ID
}

// isFreeAccessSpelling reports whether id is a -free spelling of any
// configured free access model or known routed paid model, enabled or not.
func (m *routerBackendManager) isFreeAccessSpelling(id, norm string) bool {
	lower := config.StripMalibuModelPrefix(id)
	base, isFree := strings.CutSuffix(lower, "-free")
	if !isFree || base == "" {
		return false
	}
	for _, fa := range m.freeAccessModels() {
		if lower == fa.ModelID || norm == config.NormalizeModelKey(fa.PaidModelID) {
			return true
		}
	}
	_, ok := m.matchModelBase(base)
	return ok
}

type discoveredFreeVisionEntry struct {
	id     string
	vision bool
}

// freeDiscoveredVisionMap stores immutable vision capabilities explicitly
// reported by relay discovery for -free model spellings. Exact keys
// (StripMalibuModelPrefix) always win over bare-suffix fallbacks, and
// conflicting bare suffixes across distinct vendor prefixes are dropped so
// cross-vendor collisions never misclassify a model.
type freeDiscoveredVisionMap struct {
	exact map[string]bool
	bare  map[string]bool
}

type freeDiscoveredVisionBuilder struct {
	exact        map[string]bool
	bare         map[string]bool
	bareConflict map[string]bool
}

func newFreeDiscoveredVisionBuilder() *freeDiscoveredVisionBuilder {
	return &freeDiscoveredVisionBuilder{
		exact:        make(map[string]bool),
		bare:         make(map[string]bool),
		bareConflict: make(map[string]bool),
	}
}

func (b *freeDiscoveredVisionBuilder) add(id string, vision bool) {
	exactKey := config.StripMalibuModelPrefix(id)
	if exactKey == "" {
		return
	}
	if _, exists := b.exact[exactKey]; exists {
		// Duplicate exact key (same vendor/model): first-seen wins on exact and
		// must never fall through to poison b.bare.
		return
	}
	insertedExact := false
	if len(b.exact) < maxDiscoveredModels {
		b.exact[exactKey] = vision
		insertedExact = true
	}
	if slash := strings.LastIndexByte(exactKey, '/'); slash >= 0 && slash+1 < len(exactKey) {
		bareKey := exactKey[slash+1:]
		if b.bareConflict[bareKey] {
			return
		}
		if prev, exists := b.bare[bareKey]; !exists {
			if insertedExact {
				b.bare[bareKey] = vision
			}
		} else if prev != vision {
			delete(b.bare, bareKey)
			b.bareConflict[bareKey] = true
		}
	}
}

func (b *freeDiscoveredVisionBuilder) build() *freeDiscoveredVisionMap {
	if b == nil || (len(b.exact) == 0 && len(b.bare) == 0) {
		return nil
	}
	for k := range b.exact {
		delete(b.bare, k)
	}
	return &freeDiscoveredVisionMap{
		exact: b.exact,
		bare:  b.bare,
	}
}

func (v *freeDiscoveredVisionMap) lookup(entry config.RouterBackendFreeAccessModelConfig) *bool {
	if v == nil {
		return nil
	}
	upKey := config.StripMalibuModelPrefix(entry.UpstreamID)
	modelKey := config.StripMalibuModelPrefix(entry.ModelID)
	// 1. Exact match on UpstreamID, then ModelID.
	for _, key := range []string{upKey, modelKey} {
		if key == "" {
			continue
		}
		if val, ok := v.exact[key]; ok {
			res := val
			return &res
		}
	}
	// 2. Bare-suffix fallback without cross-vendor bleeding:
	//    - If lookup key has '/', match its bare suffix only against exact bare IDs.
	//    - If lookup key has no '/', match against bare suffixes derived from
	//      vendor-prefixed discovered IDs, unless UpstreamID pins a different vendor.
	upHasVendor := strings.Contains(upKey, "/")
	for _, key := range []string{upKey, modelKey} {
		if key == "" {
			continue
		}
		if slash := strings.LastIndexByte(key, '/'); slash >= 0 && slash+1 < len(key) {
			bare := key[slash+1:]
			if val, ok := v.exact[bare]; ok {
				res := val
				return &res
			}
		} else if key == upKey || !upHasVendor {
			if val, ok := v.bare[key]; ok {
				res := val
				return &res
			}
		}
	}
	return nil
}

func (m *routerBackendManager) discoveredFreeVision(entry config.RouterBackendFreeAccessModelConfig) *bool {
	st := m.currentState()
	if st == nil || st.freeDiscoveredVision == nil {
		return nil
	}
	return st.freeDiscoveredVision.lookup(entry)
}

// applyFreeAccessDiscoveredVision narrows a free-access route's vision flags
// when relay discovery explicitly reported vision: false. It never widens
// Vision above the paid parent's configured capability.
func applyFreeAccessDiscoveredVision(cfg config.RouterBackendModelConfig, discovered *bool) config.RouterBackendModelConfig {
	if discovered == nil {
		return cfg
	}
	if !*discovered {
		cfg.Vision = false
		cfg.AllowRemoteImageURLs = false
		cfg.InlineRemoteImageURLs = nil
	}
	return cfg
}
