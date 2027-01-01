package router

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"errors"
	"hash/fnv"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/augstar/macprovider-gateway/internal/auth"
	"github.com/augstar/macprovider-gateway/internal/notifications"
	"github.com/augstar/macprovider-gateway/internal/sellermarket"
	"github.com/augstar/macprovider-gateway/internal/storage"
	"github.com/augstar/macprovider-gateway/internal/storage/handoff"
)

// operatorAuthorized guards the general operator routes (admin.operator_key;
// see admin_auth.go for the scopes).
func (s *Server) operatorAuthorized(w http.ResponseWriter, r *http.Request) bool {
	return s.adminAuthorized(w, r, adminScopeOperator)
}

func singleNonEmptyHeaderCredential(h http.Header, name string) (val string, anyPresent bool, duplicate bool) {
	values := h.Values(name)
	if len(values) == 0 {
		return "", false, false
	}
	nonEmptyCount := 0
	for _, raw := range values {
		trimmed := strings.TrimSpace(raw)
		if trimmed != "" {
			val = trimmed
			nonEmptyCount++
		}
	}
	if (len(values) > 1 && nonEmptyCount > 0) || nonEmptyCount > 1 {
		return val, true, true
	}
	return val, true, false
}

func singleNonEmptyBearerAuthHeader(h http.Header) (rawHeader string, token string, hasCredential bool, duplicate bool) {
	values := h.Values("Authorization")
	if len(values) == 0 {
		return "", "", false, false
	}
	var nonEmptyRaw []string
	for _, raw := range values {
		if strings.TrimSpace(raw) != "" {
			nonEmptyRaw = append(nonEmptyRaw, raw)
		}
	}
	if len(nonEmptyRaw) == 0 {
		return "", "", false, false
	}
	if len(values) > 1 || len(nonEmptyRaw) > 1 {
		return nonEmptyRaw[0], "", true, true
	}
	rawHeader = nonEmptyRaw[0]
	if tok, ok := extractBearerToken(rawHeader); ok {
		// An empty "Bearer " header carries no token and commonly accompanies
		// X-Demo-Token in SDK/test helpers; non-Bearer schemes remain ambiguous.
		return rawHeader, tok, tok != "", false
	}
	return rawHeader, "", true, false
}

func isAnthropicMessagesAuthContext(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	if anthropicMessagesAdapterFromContext(ctx) != nil {
		return true
	}
	family, _ := ctx.Value(ehbpEndpointFamilyKey{}).(string)
	return family == "messages"
}

func inspectRequestCredentials(h http.Header, allowAnthropicAlias bool) (demoToken, authHeader, authBearer, xAPIKey string, credCount int, ambiguous bool) {
	var demoDup, authNonEmpty, authDup, xAPIKeyDup bool
	demoToken, _, demoDup = singleNonEmptyHeaderCredential(h, "X-Demo-Token")
	if demoToken != "" {
		credCount++
	}
	rawAuthHeader, bearerTok, hasAuthCred, aDup := singleNonEmptyBearerAuthHeader(h)
	authBearer = bearerTok
	authNonEmpty = hasAuthCred
	authDup = aDup
	if authNonEmpty {
		credCount++
	}
	xAPIKey, _, xAPIKeyDup = singleNonEmptyHeaderCredential(h, "X-Api-Key")
	authHeader = strings.TrimSpace(rawAuthHeader)
	anthropicAliasNormalized := allowAnthropicAlias &&
		xAPIKey != "" && authBearer != "" && authBearer == xAPIKey && authHeader == "Bearer "+xAPIKey
	if xAPIKey != "" && !anthropicAliasNormalized {
		credCount++
	}
	ambiguous = demoDup || authDup || xAPIKeyDup || credCount > 1
	return demoToken, authHeader, authBearer, xAPIKey, credCount, ambiguous
}

func (s *Server) hasActiveWalletSession(ctx context.Context, bearer string) bool {
	if s == nil || s.store == nil || !s.cfg.Auth.WalletSessions.Enabled || !strings.HasPrefix(bearer, walletSessionBearerPrefix) {
		return false
	}
	now := s.now().UTC()
	for _, hash := range s.walletSessionBearerHashes(bearer) {
		session, err := s.store.LookupWalletSessionByBearerHash(ctx, hash)
		if err != nil {
			continue
		}
		return session.Status == "active" && now.Before(session.ExpiresAt)
	}
	return false
}

func (s *Server) shouldPersistInternalHeaderAudit(r *http.Request) bool {
	if s.ReplicationFenced() {
		return false
	}
	if strings.HasPrefix(r.URL.Path, "/admin/") {
		ok, _ := adminBearerMatch(r.Header, &s.cfg, adminScopeForRequest(r))
		return ok
	}
	if s.publicPaused(r.URL.Path) || s.buyerHeld(r) {
		return false
	}
	demoToken, _, bearerTok, _, _, ambiguous := inspectRequestCredentials(r.Header, isAnthropicMessagesAuthContext(r.Context()))
	if ambiguous {
		return false
	}
	if demoToken != "" {
		if s.demoPaused() {
			return false
		}
		cookieVal, cookiePresent := demoCookieValue(r)
		_, err := s.demoMgr.ValidateWithCookie(demoToken, cookieVal, cookiePresent, s.clientIP(r), s.now())
		return err == nil
	}
	if bearerTok == "" {
		return false
	}
	if strings.HasPrefix(bearerTok, walletSessionBearerPrefix) {
		return s.hasActiveWalletSession(r.Context(), bearerTok)
	}
	validation, err := s.keyMgr.Validate(r.Context(), s.readStore(), bearerTok)
	return err == nil && validation.Active && validation.KeyStatus != "revoked" && validation.AccountStatus != "blocked"
}

// extractBearerToken is the single canonical gateway parser for
// `Authorization: Bearer <token>` headers (ADR-002).
func extractBearerToken(header string) (string, bool) {
	trimmed := strings.TrimSpace(header)
	if trimmed == "Bearer" {
		return "", true
	}
	token, ok := strings.CutPrefix(trimmed, "Bearer ")
	if !ok {
		return "", false
	}
	return strings.TrimSpace(token), true
}

func operatorBearerAuthorized(headers http.Header, expected string) bool {
	expected = strings.TrimSpace(expected)
	if expected == "" {
		return false
	}
	token, ok := extractBearerToken(headers.Get("Authorization"))
	if !ok {
		return false
	}
	tokenHash := sha256.Sum256([]byte(token))
	expectedHash := sha256.Sum256([]byte(expected))
	return hmac.Equal(tokenHash[:], expectedHash[:])
}

// operationalPath reports whether a route stays served while the gateway is
// paused (all-public kill switch) or held (rollout buyer hold): operator,
// status, health, readiness and metrics routes, and the email unsubscribe
// link (malibu-core#208).
func operationalPath(path string) bool {
	return strings.HasPrefix(path, "/admin/") || path == "/v1/status" || path == "/healthz" || path == "/readyz" || path == FrontDoorPath || path == "/metrics" || path == notifications.UnsubscribePath
}

func (s *Server) publicPaused(path string) bool {
	if operationalPath(path) {
		return false
	}
	s.mu.RLock()
	paused := s.cfg.KillSwitch.AllPublicAPI
	s.mu.RUnlock()
	return paused
}

func (s *Server) demoPaused() bool {
	s.mu.RLock()
	paused := s.cfg.KillSwitch.DemoOnly
	s.mu.RUnlock()
	return paused
}

func (s *Server) secureCookies() bool {
	u, err := url.Parse(s.cfg.Public.BaseURL)
	return err == nil && u.Scheme == "https"
}

func (s *Server) effectiveAccountDailyQuota(ctx context.Context) int64 {
	return s.effectiveAccountDailyQuotaWithPolicy(ctx, s.policy())
}

func (s *Server) effectiveAccountDailyQuotaWithPolicy(ctx context.Context, p *RuntimePolicy) int64 {
	if p == nil {
		p = s.policy()
	}
	limit := p.Quotas.AccountDailyTokens
	// Read through the read-only pool: this runs on every quota check and
	// must not queue behind the single writer connection.
	tier, err := s.readStore().GetCapacityTier(ctx)
	if err == nil && tier.Tier >= 2 {
		limit = limit / 2
		if limit < 1 {
			limit = 1
		}
	}
	return limit
}

const wholesaleAccountDailyQuota int64 = 1 << 62

func (s *Server) isWholesaleAccount(accountID string) bool {
	return s.isWholesaleAccountWithPolicy(accountID, s.policy())
}

func (s *Server) isWholesaleAccountWithPolicy(accountID string, p *RuntimePolicy) bool {
	if p == nil {
		p = s.policy()
	}
	return p.IsWholesaleAccount(accountID)
}

// isPrepaidOnlyQuota reports whether accountID (or knownQuotaClass) is a
// prepaid-only account (either a keyless prepaid_* account or an account with
// quota_class="prepaid", such as a wallet-only or instant-signup account).
func (s *Server) isPrepaidOnlyQuota(ctx context.Context, accountID, knownQuotaClass string) (bool, error) {
	if isPrepaidAccount(accountID) {
		return true, nil
	}
	if knownQuotaClass != "" {
		prepaid := strings.EqualFold(knownQuotaClass, "prepaid")
		if accountID != "" {
			s.cachePrepaidOnlyQuota(accountID, prepaid, s.now())
		}
		return prepaid, nil
	}
	if s.readOnlyStore != nil || s.store != nil {
		acct, err := s.readStore().LookupAccount(ctx, accountID)
		switch {
		case err == nil:
			prepaid := strings.EqualFold(acct.QuotaClass, "prepaid")
			s.cachePrepaidOnlyQuota(accountID, prepaid, s.now())
			return prepaid, nil
		case errors.Is(err, storage.ErrNotFound):
			return false, nil
		default:
			return false, err
		}
	}
	return false, nil
}

func (s *Server) resolveQuotaAndBillingClass(ctx context.Context, accountID, knownQuotaClass string) (int64, string, error) {
	return s.resolveQuotaAndBillingClassWithPolicy(ctx, accountID, knownQuotaClass, s.policy())
}

func (s *Server) resolveQuotaAndBillingClassWithPolicy(ctx context.Context, accountID, knownQuotaClass string, p *RuntimePolicy) (int64, string, error) {
	if p == nil {
		p = s.policy()
	}
	if s.isWholesaleAccountWithPolicy(accountID, p) {
		return wholesaleAccountDailyQuota, "wholesale_postpaid", nil
	}
	prepaid, err := s.isPrepaidOnlyQuota(ctx, accountID, knownQuotaClass)
	if err != nil {
		// Fail closed on storage read failures so prepaid accounts never inherit free quota.
		return 0, "", err
	}
	if prepaid {
		return 0, "prepaid", nil
	}
	return s.effectiveAccountDailyQuotaWithPolicy(ctx, p), "donation", nil
}

func (s *Server) dailyQuotaForAccount(ctx context.Context, accountID string) int64 {
	limit, _, err := s.resolveQuotaAndBillingClass(ctx, accountID, "")
	if err != nil {
		return 0
	}
	return limit
}

// instantSignupAccountPrefix starts every SPEC-006-R031 instant-signup
// account id (acct_inst_<random>).
const instantSignupAccountPrefix = "acct_inst"

// isInstantSignupAccount reports a SPEC-006-R031 instant-signup account. The
// class is carried in the immutable account id, so every dispatch path
// (bearer, wallet session, EHBP, relay-blind) knows it without a lookup and it
// survives restarts and replicas.
func isInstantSignupAccount(accountID string) bool {
	return strings.HasPrefix(accountID, instantSignupAccountPrefix+"_")
}

// instantFundedMarker is the durable, non-date allowance row written only when
// the coordinator reports a positive prepaid balance for an account, and
// cleared when a balance read reports none. Like prepaidMarker, "instant_funded"
// sorts lexicographically after every YYYY-MM-DD date, so the weekly prune
// never removes it on day rollover. Unlike the optimistic prepaid marker (which
// a deposit intent or an unverified payment header sets so routing can reach
// the coordinator), it is evidence of spendable money.
const instantFundedMarker = "instant_funded"

const (
	instantFundedPositiveTTL = 60 * time.Second
	instantFundedNegativeTTL = 15 * time.Second
	instantFundedErrorTTL    = 3 * time.Second
	instantFundingSweepEvery = 1024
)

type instantFundingEntry struct {
	funded bool
	isErr  bool
	until  time.Time
}

func (s *Server) fundingStateShard(accountID string) uint32 {
	h := fnv.New32a()
	_, _ = h.Write([]byte(accountID))
	return h.Sum32() % uint32(len(s.fundingStateMu))
}

func (s *Server) fundingStateLock(accountID string) *sync.Mutex {
	return &s.fundingStateMu[s.fundingStateShard(accountID)]
}

const (
	prepaidOnlyPositiveTTL = 60 * time.Second
	prepaidOnlyNegativeTTL = 60 * time.Second
	prepaidOnlyErrorTTL    = 3 * time.Second
	prepaidOnlySweepEvery  = 1024
)

type prepaidOnlyEntry struct {
	prepaid bool
	until   time.Time
}

func (s *Server) cachePrepaidOnlyQuota(accountID string, prepaid bool, now time.Time) {
	if accountID == "" {
		return
	}
	if v, ok := s.prepaidOnlyQuota.Load(accountID); ok {
		if e := v.(prepaidOnlyEntry); now.Before(e.until) && e.prepaid == prepaid {
			return
		}
	}
	ttl := prepaidOnlyNegativeTTL
	if prepaid {
		ttl = prepaidOnlyPositiveTTL
	}
	s.prepaidOnlyQuota.Store(accountID, prepaidOnlyEntry{prepaid: prepaid, until: now.Add(ttl)})
	if s.prepaidOnlyQuotaWrites.Add(1)%prepaidOnlySweepEvery == 0 {
		s.prepaidOnlyQuota.Range(func(k, v any) bool {
			if !now.Before(v.(prepaidOnlyEntry).until) {
				s.prepaidOnlyQuota.CompareAndDelete(k, v)
			}
			return true
		})
	}
}

// hasSpendableFunding reports whether accountID has a confirmed spendable
// prepaid/promo credit balance recorded from the coordinator. The answer is
// cached per account in its own map (60s funded, 15s unfunded); a failed
// lookup counts as unfunded for 3s (fail-closed).
func (s *Server) hasSpendableFunding(accountID string) bool {
	if accountID == "" {
		return false
	}
	now := s.now()
	if v, ok := s.instantFunding.Load(accountID); ok {
		if e := v.(instantFundingEntry); now.Before(e.until) {
			return e.funded
		}
	}
	store, ok := s.readStore().(allowanceStore)
	if !ok {
		return false
	}
	shard := s.fundingStateShard(accountID)
	gen := s.fundingGen[shard].Load()
	ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
	defer cancel()
	funded, err := store.AllowanceDayActive(ctx, accountID, instantFundedMarker)
	cmu := &s.fundingCacheMu[shard]
	cmu.Lock()
	defer cmu.Unlock()
	now = s.now()
	inFlight := s.fundingWriteAcct[shard] == accountID || s.fundingGen[shard].Load() != gen
	if inFlight {
		if v, ok := s.instantFunding.Load(accountID); ok {
			if e := v.(instantFundingEntry); !e.isErr && now.Before(e.until) {
				return e.funded
			}
		}
	}
	if err != nil {
		s.instantFunding.Store(accountID, instantFundingEntry{isErr: true, until: now.Add(instantFundedErrorTTL)})
		return false
	}
	if inFlight {
		return funded
	}
	s.cacheInstantFunding(accountID, funded, now)
	return funded
}

const (
	fundingProbeMinInterval  = 15 * time.Second
	fundingStoreWriteTimeout = 2 * time.Second
)

func withFundingStoreTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithTimeout(ctx, fundingStoreWriteTimeout)
}

func (s *Server) maybeProbeAccountFundingAsync(accountID string) {
	if accountID == "" || strings.HasPrefix(accountID, "demo:") || s.isWholesaleAccount(accountID) {
		return
	}
	if s.client == nil || s.fundingProbeSem == nil || strings.TrimSpace(s.coordinatorBuyerURL()) == "" || strings.TrimSpace(s.cfg.Coordinator.UpstreamCoordinatorBearer()) == "" {
		return
	}
	now := s.now()
	s.fundingProbeCooldownMu.Lock()
	if last, ok := s.fundingProbeCooldown[accountID]; ok && now.Sub(last) < fundingProbeMinInterval {
		s.fundingProbeCooldownMu.Unlock()
		return
	}
	if _, loaded := s.fundingProbeInFlight.LoadOrStore(accountID, struct{}{}); loaded {
		s.fundingProbeCooldownMu.Unlock()
		return
	}
	select {
	case s.fundingProbeSem <- struct{}{}:
	default:
		s.fundingProbeInFlight.Delete(accountID)
		s.fundingProbeCooldownMu.Unlock()
		return
	}
	if s.fundingProbeCooldown == nil {
		s.fundingProbeCooldown = make(map[string]time.Time)
	} else if len(s.fundingProbeCooldown) >= 4096 {
		// Evict expired entries first; only if the map is still full, evict
		// the single oldest entry so active cooldowns are never bulk-reset.
		var oldestKey string
		var oldestTime time.Time
		for k, ts := range s.fundingProbeCooldown {
			if now.Sub(ts) >= fundingProbeMinInterval {
				delete(s.fundingProbeCooldown, k)
				continue
			}
			if oldestKey == "" || ts.Before(oldestTime) {
				oldestKey, oldestTime = k, ts
			}
		}
		if len(s.fundingProbeCooldown) >= 4096 && oldestKey != "" {
			delete(s.fundingProbeCooldown, oldestKey)
		}
	}
	leaveBG, ok := s.EnterBackgroundWriter()
	if !ok {
		<-s.fundingProbeSem
		s.fundingProbeInFlight.Delete(accountID)
		s.fundingProbeCooldownMu.Unlock()
		return
	}
	s.fundingProbeCooldown[accountID] = now
	s.fundingProbeCooldownMu.Unlock()
	go func() {
		defer leaveBG()
		defer func() {
			<-s.fundingProbeSem
			s.fundingProbeInFlight.Delete(accountID)
		}()
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_, _ = s.probePrepaidHTTP(ctx, accountID, false)
	}()
}

// isInstantSignupBounded reports an instant-signup account without a
// confirmed spendable balance.
func (s *Server) isInstantSignupBounded(accountID string) bool {
	if !isInstantSignupAccount(accountID) {
		return false
	}
	return !s.hasSpendableFunding(accountID)
}

// isPrepaidOnlyAccountBestEffort reports whether accountID is prepaid-only
// (keyless prepaid_* or cached quota_class="prepaid") within a bounded read.
// Lookup errors return false and cache briefly (fail closed into free-tier bounds).
func (s *Server) isPrepaidOnlyAccountBestEffort(accountID string) bool {
	if isPrepaidAccount(accountID) {
		return true
	}
	if accountID == "" || strings.HasPrefix(accountID, "demo:") || s.isWholesaleAccount(accountID) {
		return false
	}
	now := s.now()
	if v, ok := s.prepaidOnlyQuota.Load(accountID); ok {
		if e := v.(prepaidOnlyEntry); now.Before(e.until) {
			return e.prepaid
		}
	}
	if s.readOnlyStore == nil && s.store == nil {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
	defer cancel()
	prepaid, err := s.isPrepaidOnlyQuota(ctx, accountID, "")
	if err != nil {
		// Bounded, and briefly, so an outage does not add a lookup to every
		// admission.
		s.prepaidOnlyQuota.Store(accountID, prepaidOnlyEntry{until: now.Add(prepaidOnlyErrorTTL)})
		return false
	}
	return prepaid
}

// isFreeAccountBounded reports whether accountID is serving on free daily
// allowance without confirmed spendable paid/promo credit. Demo subjects
// ("demo:<ip>" or empty) are intentionally treated as free-tier without a DB
// lookup. Wholesale and prepaid-only accounts (keyless prepaid_*, wallet-only,
// and instant-signup accounts with quota_class="prepaid") are never free-tier
// bounded.
func (s *Server) isFreeAccountBounded(accountID string) bool {
	return s.isFreeAccountBoundedWithPolicy(accountID, s.policy())
}

func (s *Server) isFreeAccountBoundedWithPolicy(accountID string, p *RuntimePolicy) bool {
	if accountID == "" || strings.HasPrefix(accountID, "demo:") {
		return true
	}
	if s.isWholesaleAccountWithPolicy(accountID, p) || s.isPrepaidOnlyAccountBestEffort(accountID) {
		return false
	}
	return !s.hasSpendableFunding(accountID)
}

// isFreeAccountBoundedForModel reports whether accountID is subject to
// free-tier bounds on model, exempting accounts listed in
// limits.model_shared_concurrency[model].exempt_account_ids.
func (s *Server) isFreeAccountBoundedForModel(accountID, model string) bool {
	return s.isFreeAccountBoundedForModelWithPolicy(accountID, model, s.policy())
}

func (s *Server) isFreeAccountBoundedForModelWithPolicy(accountID, model string, p *RuntimePolicy) bool {
	if p == nil {
		p = s.policy()
	}
	if s.isModelSharedExemptWithPolicy(model, accountID, p) {
		return false
	}
	// An Unlimited or Malibu Pass subscriber's fee leaves a $0 balance; on the
	// covered model it is a paying customer, not a free account.
	if s.unlimitedEntitledFor(accountID, model) || s.passEntitledFor(accountID, model) {
		return false
	}
	return s.isFreeAccountBoundedWithPolicy(accountID, p)
}

// cacheInstantFunding requires fundingCacheMu[shard]; non-backfill writers use noteAccountFundingLocked (bumping fundingGen).
func (s *Server) cacheInstantFunding(accountID string, funded bool, now time.Time) {
	ttl := instantFundedNegativeTTL
	if funded {
		ttl = instantFundedPositiveTTL
	}
	s.instantFunding.Store(accountID, instantFundingEntry{funded: funded, until: now.Add(ttl)})
	if s.instantFundingWrites.Add(1)%instantFundingSweepEvery == 0 {
		s.instantFunding.Range(func(k, v any) bool {
			if !now.Before(v.(instantFundingEntry).until) {
				s.instantFunding.CompareAndDelete(k, v)
			}
			return true
		})
	}
}

// noteAccountFunding records a coordinator balance answer for an account.
// Redundant writes matching a fresh cached state are skipped.
func (s *Server) noteAccountFunding(accountID string, positive bool) {
	if s == nil || accountID == "" || strings.HasPrefix(accountID, "demo:") || s.isWholesaleAccount(accountID) {
		return
	}
	mu := s.fundingStateLock(accountID)
	mu.Lock()
	defer mu.Unlock()
	if positive {
		s.noteConfirmedFundingSeq(accountID, 0)
	}
	s.noteAccountFundingLocked(accountID, positive)
}

func (s *Server) noteAccountFundingLocked(accountID string, positive bool) {
	if accountID == "" || strings.HasPrefix(accountID, "demo:") || s.isWholesaleAccount(accountID) {
		return
	}
	if !positive {
		s.mediaFunded.Delete(accountID)
	} else {
		s.clearMediaRefusals(accountID)
	}
	now := s.now()
	if v, ok := s.instantFunding.Load(accountID); ok {
		if e := v.(instantFundingEntry); !e.isErr && now.Before(e.until) && e.funded == positive {
			return
		}
	}
	shard := s.fundingStateShard(accountID)
	cmu := &s.fundingCacheMu[shard]
	cmu.Lock()
	s.fundingGen[shard].Add(1)
	s.fundingWriteAcct[shard] = accountID
	s.instantFunding.Delete(accountID)
	cmu.Unlock()
	var writeErr error
	if store, ok := s.store.(allowanceStore); ok {
		ctx, cancel := withFundingStoreTimeout(nil)
		defer cancel()
		if writeErr = store.NoteAllowanceDay(ctx, accountID, instantFundedMarker, positive, now); writeErr != nil {
			slog.Warn("account funding record failed", "account_id", accountID, "error", writeErr)
		}
	}
	cmu.Lock()
	s.fundingWriteAcct[shard] = ""
	s.fundingGen[shard].Add(1)
	if writeErr == nil {
		s.cacheInstantFunding(accountID, positive, now)
	}
	cmu.Unlock()
}

// noteInstantFunding records a coordinator balance answer (retained alias for
// noteAccountFunding).
func (s *Server) noteInstantFunding(accountID string, positive bool) {
	s.noteAccountFunding(accountID, positive)
}

// chatStartRateForAccount is the per-account request-rate limit.
func (s *Server) chatStartRateForAccount(accountID string) int {
	return s.chatStartRateForAccountWithPolicy(accountID, s.policy())
}

func (s *Server) chatStartRateForAccountWithPolicy(accountID string, p *RuntimePolicy) int {
	if p == nil {
		p = s.policy()
	}
	q := p.Quotas
	if s.isInstantSignupBounded(accountID) {
		return min(q.InstantSignupRequestRatePerSecond, q.AccountRequestRatePerSecond)
	}
	return q.AccountRequestRatePerSecond
}

// concurrencyLimitForAccount returns the model-agnostic concurrency limit for
// accountID (used by /v1/usage and multi-model swarm fan-out). Per-request
// inference admission (Chat Completions, Anthropic Messages, Responses, EHBP,
// Routed Backend, and Relay-Blind) calls concurrencyLimitForModel with the
// resolved model so limits.model_shared_concurrency exemptions apply.
func (s *Server) concurrencyLimitForAccount(accountID string) int {
	return s.concurrencyLimitForModel(accountID, "")
}

func (s *Server) concurrencyLimitForModel(accountID, model string) int {
	return s.concurrencyLimitForModelWithPolicy(accountID, model, s.policy())
}

func (s *Server) concurrencyLimitForModelWithPolicy(accountID, model string, p *RuntimePolicy) int {
	if p == nil {
		p = s.policy()
	}
	q := p.Quotas
	if s.isWholesaleAccountWithPolicy(accountID, p) && q.WholesaleAccountConcurrency > 0 {
		return q.WholesaleAccountConcurrency
	}
	limit := q.AccountConcurrency
	if s.isInstantSignupBounded(accountID) && !s.unlimitedEntitledFor(accountID, model) && !s.passEntitledFor(accountID, model) {
		limit = min(limit, q.InstantSignupConcurrency)
	}
	if q.FreeAccountConcurrency > 0 && s.isFreeAccountBoundedForModelWithPolicy(accountID, model, p) {
		limit = min(limit, q.FreeAccountConcurrency)
	}
	return limit
}

type authResult struct {
	Bearer        *storage.KeyValidation
	BearerMeta    *storage.ResellerKeyMeta
	WalletSession *walletSessionAuth
	Demo          bool
	DemoPayload   auth.DemoPayload
	DemoToken     string
}

type resellerKeyMetaStore interface {
	GetAPIKeyResellerMeta(ctx context.Context, keyID string) (storage.ResellerKeyMeta, error)
}

var errResellerMetaUnavailable = errors.New("reseller key metadata store unavailable")

// lookupResellerKeyMeta reads reseller key metadata via the read-only handle
// and fails closed if handoff completed or the store cannot serve it.
func (s *Server) lookupResellerKeyMeta(ctx context.Context, keyID string) (storage.ResellerKeyMeta, error) {
	if s.replicationFence.hooks.Answers != nil && s.replicationFence.hooks.Answers.HandedOver() {
		return storage.ResellerKeyMeta{}, errResellerMetaUnavailable
	}
	ms, ok := s.readStore().(resellerKeyMetaStore)
	if !ok {
		return storage.ResellerKeyMeta{}, errResellerMetaUnavailable
	}
	return ms.GetAPIKeyResellerMeta(ctx, keyID)
}

func (s *Server) authenticateAny(w http.ResponseWriter, r *http.Request) (authResult, bool) {
	demoToken, _, authBearer, _, _, ambiguous := inspectRequestCredentials(r.Header, isAnthropicMessagesAuthContext(r.Context()))
	if ambiguous {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "ambiguous_credentials", "Multiple credential types are not allowed")
		return authResult{}, false
	}
	if demoToken != "" {
		if s.demoPaused() {
			writeError(w, http.StatusServiceUnavailable, "service_unavailable", "demo_paused", "Demo access is paused while capacity catches up. API keys continue to work.")
			return authResult{}, false
		}
		cookieVal, cookiePresent := demoCookieValue(r)
		payload, err := s.demoMgr.ValidateWithCookie(demoToken, cookieVal, cookiePresent, s.clientIP(r), s.now())
		if err != nil {
			writeError(w, http.StatusUnauthorized, "authentication_error", "invalid_demo_token", "Invalid demo token")
			return authResult{}, false
		}
		return authResult{Demo: true, DemoPayload: payload, DemoToken: demoToken}, true
	}
	if strings.HasPrefix(authBearer, walletSessionBearerPrefix) {
		session, ok := s.requireWalletSessionBearer(w, r)
		if !ok {
			return authResult{}, false
		}
		return authResult{WalletSession: session}, true
	}
	validation, meta, ok := s.requireBearerWithMeta(w, r)
	if !ok {
		return authResult{}, false
	}
	return authResult{Bearer: &validation, BearerMeta: &meta}, true
}

func demoCookieValue(r *http.Request) (string, bool) {
	cookie, err := r.Cookie(auth.DemoCookieName)
	if err != nil {
		return "", false
	}
	return cookie.Value, true
}

func (s *Server) requireBearer(w http.ResponseWriter, r *http.Request) (storage.KeyValidation, bool) {
	validation, _, ok := s.requireBearerWithMeta(w, r)
	return validation, ok
}

func (s *Server) requireBearerWithMeta(w http.ResponseWriter, r *http.Request) (storage.KeyValidation, storage.ResellerKeyMeta, bool) {
	header := r.Header.Get("Authorization")
	token, ok := extractBearerToken(header)
	if !ok || token == "" {
		writeError(w, http.StatusUnauthorized, "authentication_error", "missing_bearer_token", "Missing bearer token")
		return storage.KeyValidation{}, storage.ResellerKeyMeta{}, false
	}
	if sellermarket.IsSellerAPIKey(token) { // SPEC-056: seller keys only manage offers and payouts
		writeError(w, http.StatusForbidden, "permission_error", "seller_key_not_for_inference", "Seller keys (ml_seller_) can only use /v1/seller/* routes; use an account API key here")
		return storage.KeyValidation{}, storage.ResellerKeyMeta{}, false
	}
	// Fail closed before key validation RPCs once answer handoff completed
	// (matching handoff.Store's stateRemote check) so callers retry on the new
	// primary instead of taking a cross-machine RPC followed by a local
	// reseller metadata failure.
	if s.replicationFence.hooks.Answers != nil && s.replicationFence.hooks.Answers.HandedOver() {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "api_key_lookup_unavailable", "API key lookup is unavailable during handoff; retry shortly")
		return storage.KeyValidation{}, storage.ResellerKeyMeta{}, false
	}
	// Key validation reads through the read-only handle (WAL readers), not
	// the single writer connection, so it never queues behind writes and
	// still sees every committed revocation at once.
	validation, err := s.keyMgr.Validate(r.Context(), s.readStore(), token)
	if errors.Is(err, storage.ErrNotFound) {
		writeError(w, http.StatusUnauthorized, "authentication_error", "invalid_api_key", "Invalid API key")
		return storage.KeyValidation{}, storage.ResellerKeyMeta{}, false
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "server_error", "api_key_lookup_failed", "Could not validate API key")
		return storage.KeyValidation{}, storage.ResellerKeyMeta{}, false
	}
	if validation.KeyStatus == "revoked" {
		writeError(w, http.StatusForbidden, "permission_error", "api_key_revoked", "API key revoked")
		return storage.KeyValidation{}, storage.ResellerKeyMeta{}, false
	}
	if validation.KeyStatus == "suspended" {
		writeError(w, http.StatusForbidden, "permission_error", errCodeAPIKeySuspended, "API key suspended")
		return storage.KeyValidation{}, storage.ResellerKeyMeta{}, false
	}
	if validation.AccountStatus == "blocked" {
		writeError(w, http.StatusForbidden, "permission_error", "account_blocked", "Account blocked")
		return storage.KeyValidation{}, storage.ResellerKeyMeta{}, false
	}
	if !validation.Active {
		writeError(w, http.StatusForbidden, "permission_error", "account_inactive", "API key or account is not active")
		return storage.KeyValidation{}, storage.ResellerKeyMeta{}, false
	}
	// Reseller metadata stays off handoff.Contract; look it up locally via
	// the api_keys PK on the read-only handle and fail closed on any error so
	// a reseller child or provisioning key can never downgrade to standard.
	meta, err := s.lookupResellerKeyMeta(r.Context(), validation.KeyID)
	if err != nil {
		if errors.Is(err, handoff.ErrHandedOver) {
			writeError(w, http.StatusServiceUnavailable, "service_unavailable", "api_key_lookup_unavailable", "API key lookup is unavailable during handoff; retry shortly")
			return storage.KeyValidation{}, storage.ResellerKeyMeta{}, false
		}
		if errors.Is(err, errResellerMetaUnavailable) {
			writeError(w, http.StatusServiceUnavailable, "service_unavailable", "api_key_lookup_unavailable", "API key lookup is temporarily unavailable; retry shortly")
			return storage.KeyValidation{}, storage.ResellerKeyMeta{}, false
		}
		writeError(w, http.StatusInternalServerError, "server_error", "api_key_lookup_failed", "Could not validate API key")
		return storage.KeyValidation{}, storage.ResellerKeyMeta{}, false
	}
	// Defense-in-depth key_kind route enforcement (independent of prefix).
	if meta.KeyKind == storage.KeyKindResellerChild && !resellerChildRouteAllowed(r.Method, r.URL.Path) {
		writeChildKeyForbidden(w, "This key can only be used for paid inference endpoints and GET /v1/models")
		return storage.KeyValidation{}, storage.ResellerKeyMeta{}, false
	}
	if meta.KeyKind == storage.KeyKindResellerProvisioning {
		if !resellerProvisioningRouteAllowed(r.Method, r.URL.Path) {
			writeProvisioningKeyForbidden(w, "This provisioning key can only access /v1/keys* and read-only GET /v1/balance")
			return storage.KeyValidation{}, storage.ResellerKeyMeta{}, false
		}
		if len(meta.IPAllowlist) > 0 && !clientIPAllowed(s.clientIP(r), meta.IPAllowlist) {
			writeError(w, http.StatusForbidden, "permission_error", errCodeProvisioningIPForbidden, "Provisioning key request IP is not in allowlist")
			return storage.KeyValidation{}, storage.ResellerKeyMeta{}, false
		}
	}
	return validation, meta, true
}

func (s *Server) clientIP(r *http.Request) string {
	if realIP := strings.TrimSpace(r.Header.Get("X-Real-IP")); realIP != "" && s.requestFromTrustedProxy(r) {
		return realIP
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err == nil {
		return host
	}
	return r.RemoteAddr
}

func (s *Server) requestFromTrustedProxy(r *http.Request) bool {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	ip := net.ParseIP(strings.TrimSpace(host))
	if ip == nil {
		return false
	}
	for _, network := range s.trustedProxyNets {
		if network.Contains(ip) {
			return true
		}
	}
	return false
}
