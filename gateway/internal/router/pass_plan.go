package router

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/augstar/macprovider-gateway/internal/auth"
	"github.com/augstar/macprovider-gateway/internal/storage"
)

const (
	trafficClassPass = "pass"
	// passEntitlementTTL bounds how long a Pass admit lifts free-account and
	// instant-signup concurrency bounds for the covered model without another
	// admit, matching Unlimited Plan entitlement caching.
	passEntitlementTTL         = 5 * time.Minute
	passNegativeEntitlementTTL = 30 * time.Second
	passMaxEntitledEntries     = 4096
)

type passEntitledKey struct {
	accountID string
	modelID   string
}

type passEntitlementEntry struct {
	entitled bool
	until    time.Time
}

func (s *Server) evictPassEntitledLocked(now time.Time, incomingPositive bool) bool {
	if len(s.passEntitled) < passMaxEntitledEntries {
		return true
	}
	for k, e := range s.passEntitled {
		if !now.Before(e.until) {
			delete(s.passEntitled, k)
		}
	}
	if len(s.passEntitled) < passMaxEntitledEntries {
		return true
	}
	var (
		victimNegKey passEntitledKey
		victimNegSet bool
		victimNegEnd time.Time
		victimPosKey passEntitledKey
		victimPosSet bool
		victimPosEnd time.Time
	)
	for k, e := range s.passEntitled {
		if !e.entitled {
			if !victimNegSet || e.until.Before(victimNegEnd) {
				victimNegKey, victimNegSet, victimNegEnd = k, true, e.until
			}
			continue
		}
		if !victimPosSet || e.until.Before(victimPosEnd) {
			victimPosKey, victimPosSet, victimPosEnd = k, true, e.until
		}
	}
	if victimNegSet {
		delete(s.passEntitled, victimNegKey)
		return true
	}
	if !incomingPositive {
		// All entries are live positive Pass entitlements: never evict one for a negative mark.
		return false
	}
	if victimPosSet {
		delete(s.passEntitled, victimPosKey)
		return true
	}
	return len(s.passEntitled) < passMaxEntitledEntries
}

// notePassAdmit records what the coordinator said about accountID's Malibu
// Pass entitlement on modelID: a Pass admit marks it entitled for 5 minutes; a
// non-Pass or unfunded admit records a brief negative mark (30 s) so
// non-Pass bursts fail fast without repeatedly probing admission past account
// concurrency.
func (s *Server) notePassAdmit(accountID, modelID string, applied bool) {
	if s == nil || accountID == "" || modelID == "" {
		return
	}
	key := passEntitledKey{accountID: accountID, modelID: modelID}
	now := s.now()
	ttl := passNegativeEntitlementTTL
	if applied {
		ttl = passEntitlementTTL
	}
	s.passEntitledMu.Lock()
	defer s.passEntitledMu.Unlock()
	if s.passEntitled == nil {
		s.passEntitled = make(map[passEntitledKey]passEntitlementEntry)
	}
	if _, exists := s.passEntitled[key]; !exists && !s.evictPassEntitledLocked(now, applied) {
		return
	}
	s.passEntitled[key] = passEntitlementEntry{entitled: applied, until: now.Add(ttl)}
}

// notePassNegativeIfUnentitled records a 30s negative Pass mark when accountID
// has no unexpired positive Pass entitlement on modelID. An existing live
// positive mark is preserved without extending its TTL so funded PAYG fallback
// admits do not temporarily re-clamp a Pass subscriber whose funding cache is
// still cold.
func (s *Server) notePassNegativeIfUnentitled(accountID, modelID string) {
	if s == nil || accountID == "" || modelID == "" {
		return
	}
	key := passEntitledKey{accountID: accountID, modelID: modelID}
	now := s.now()
	s.passEntitledMu.Lock()
	defer s.passEntitledMu.Unlock()
	if s.passEntitled == nil {
		s.passEntitled = make(map[passEntitledKey]passEntitlementEntry)
	}
	if entry, exists := s.passEntitled[key]; exists {
		if entry.entitled && now.Before(entry.until) {
			return
		}
	} else if !s.evictPassEntitledLocked(now, false) {
		return
	}
	s.passEntitled[key] = passEntitlementEntry{entitled: false, until: now.Add(passNegativeEntitlementTTL)}
}

// passOfflineSlots tracks in-flight Malibu Pass requests per account on this
// gateway process so offline Pass admits honor the tier's max_concurrent_slots
// during a coordinator outage without leaking slots past live requests that
// were already streaming when the outage began.
type passOfflineSlots struct {
	mu     sync.Mutex
	inUse  map[string]int
}

func (p *passOfflineSlots) track(accountID string) func() {
	if p == nil || accountID == "" {
		return func() {}
	}
	p.mu.Lock()
	if p.inUse == nil {
		p.inUse = make(map[string]int)
	}
	p.inUse[accountID]++
	p.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			p.mu.Lock()
			if n := p.inUse[accountID] - 1; n > 0 {
				p.inUse[accountID] = n
			} else {
				delete(p.inUse, accountID)
			}
			p.mu.Unlock()
		})
	}
}

func (p *passOfflineSlots) tryAcquire(accountID string, limit int) (func(), bool) {
	if p == nil || accountID == "" || limit <= 0 {
		return nil, false
	}
	p.mu.Lock()
	if p.inUse[accountID] >= limit {
		p.mu.Unlock()
		return nil, false
	}
	if p.inUse == nil {
		p.inUse = make(map[string]int)
	}
	p.inUse[accountID]++
	p.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			p.mu.Lock()
			if n := p.inUse[accountID] - 1; n > 0 {
				p.inUse[accountID] = n
			} else {
				delete(p.inUse, accountID)
			}
			p.mu.Unlock()
		})
	}, true
}

func (p *passOfflineSlots) inFlight(accountID string) int {
	if p == nil || accountID == "" {
		return 0
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.inUse[accountID]
}

// passEntitledFor reports whether a recent admit showed accountID entitled to
// Malibu Pass on the routed model that model resolves to.
func (s *Server) passEntitledFor(accountID, model string) bool {
	if s == nil || accountID == "" || model == "" || s.routerBackend == nil {
		return false
	}
	cfg, routed := s.routerBackend.matchModel(model)
	if !routed {
		return false
	}
	key := passEntitledKey{accountID: accountID, modelID: cfg.ID}
	now := s.now()
	s.passEntitledMu.Lock()
	defer s.passEntitledMu.Unlock()
	entry, ok := s.passEntitled[key]
	if !ok {
		return false
	}
	if !now.Before(entry.until) {
		delete(s.passEntitled, key)
		return false
	}
	return entry.entitled
}

// passNegativeCached reports whether a recent admit showed accountID is NOT
// entitled to Malibu Pass on modelID.
func (s *Server) passNegativeCached(accountID, modelID string) bool {
	if s == nil || accountID == "" || modelID == "" {
		return false
	}
	key := passEntitledKey{accountID: accountID, modelID: modelID}
	now := s.now()
	s.passEntitledMu.Lock()
	defer s.passEntitledMu.Unlock()
	entry, ok := s.passEntitled[key]
	if !ok {
		return false
	}
	if !now.Before(entry.until) {
		delete(s.passEntitled, key)
		return false
	}
	return !entry.entitled
}

type passTrafficClassKey struct{}

func withPassTrafficClass(ctx context.Context) context.Context {
	return context.WithValue(ctx, passTrafficClassKey{}, true)
}

func isPassTrafficClass(ctx context.Context) bool {
	v, _ := ctx.Value(passTrafficClassKey{}).(bool)
	return v
}

// passPerReplicaRPMLimit divides the configured tier RPM ceiling across
// gateway replicas so multi-replica deployments never multiply the limit.
func passPerReplicaRPMLimit(rpmLimit, replicaCount int) int {
	if rpmLimit <= 0 {
		return 0
	}
	if replicaCount <= 1 {
		return rpmLimit
	}
	perReplica := rpmLimit / replicaCount
	if perReplica < 1 {
		return 1
	}
	return perReplica
}

type passReputationResponse struct {
	SettledPAYGCredits    int64 `json:"settled_payg_credits"`
	FirstActivityMs       int64 `json:"first_activity_ms"`
	MinGitHubAgeDays      int   `json:"min_github_age_days"`
	MinSettledPAYGCredits int64 `json:"min_settled_payg_credits"`
	MinAccountAgeDays     int   `json:"min_account_age_days"`
	InviteCodesEnabled    bool  `json:"invite_codes_enabled"`
	InviteValid           bool  `json:"invite_valid"`
}

// Headers with which the coordinator learns what the gateway knows about an
// account on the Pass waitlist.
const (
	passEligibleHeader       = "X-Malibu-Pass-Eligible"
	passAccountCreatedHeader = "X-Malibu-Account-Created"
)

// passReputationGate enforces the Batch 1 Malibu Pass reputation gate before
// forwarding checkout creation to the coordinator. A caller must satisfy at
// least one of:
//  1. GitHub OAuth identity aged >= min_github_age_days with a verified
//     deliverable email.
//  2. Existing account with >= min_settled_payg_credits settled PAYG spend
//     and >= min_account_age_days account age.
//  3. Valid unredeemed single-use invite code when invite codes are enabled.
func (s *Server) passReputationGate(ctx context.Context, w http.ResponseWriter, r *http.Request, accountID string, body []byte) bool {
	var req struct {
		InviteCode string `json:"invite_code"`
	}
	_ = json.Unmarshal(body, &req)
	inviteCode := strings.TrimSpace(req.InviteCode)

	rep, ok := s.fetchPassReputation(ctx, accountID, requestID(r), inviteCode)
	if !ok {
		setNoStoreHeaders(w.Header())
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "plans_unavailable", "Could not verify Pass eligibility; try again shortly")
		return false
	}

	// Path 3: valid single-use invite code.
	if rep.InviteCodesEnabled && rep.InviteValid {
		return true
	}
	eligible, err := s.passEligible(ctx, accountID, rep)
	if err != nil {
		slog.Warn("pass reputation gate: identity lookup failed; failing closed", "error", err)
		setNoStoreHeaders(w.Header())
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "plans_unavailable", "Could not verify Pass eligibility; try again shortly")
		return false
	}
	if eligible {
		return true
	}

	setNoStoreHeaders(w.Header())
	writeError(w, http.StatusForbidden, "permission_error", "pass_reputation_required",
		"Malibu Pass requires an established GitHub account with a verified email, prior settled PAYG usage, or a valid invite code.")
	return false
}

// passEligible reports whether the account may buy a Pass without an invite
// code: paths 1 and 2 of passReputationGate.
func (s *Server) passEligible(ctx context.Context, accountID string, rep passReputationResponse) (bool, error) {
	now := s.now().UTC()

	// Path 2: existing Malibu account with settled PAYG spend and account age.
	minAge := time.Duration(max(rep.MinAccountAgeDays, 0)) * 24 * time.Hour
	if rep.SettledPAYGCredits >= rep.MinSettledPAYGCredits && rep.MinSettledPAYGCredits > 0 && rep.FirstActivityMs > 0 {
		firstAt := time.UnixMilli(rep.FirstActivityMs).UTC()
		if now.Sub(firstAt) >= minAge {
			return true, nil
		}
	}

	// Path 1: GitHub OAuth identity with provider_created_at_utc age and deliverable verified email.
	lookup, ok := s.store.(accountIdentityLookup)
	if !ok {
		return false, errors.New("store has no identity lookup")
	}
	ghID, err := lookup.LookupAccountIdentityByProvider(ctx, accountID, "github")
	if errors.Is(err, storage.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return rep.MinGitHubAgeDays > 0 && ghID.ProviderCreatedAt != nil && !ghID.ProviderCreatedAt.IsZero() &&
		now.Sub(ghID.ProviderCreatedAt.UTC()) >= time.Duration(rep.MinGitHubAgeDays)*24*time.Hour &&
		ghID.ProviderEmailVerified &&
		auth.DeliverableEmail(ghID.Email), nil
}

// addPassWaitlistFacts tells the coordinator whether the account may buy a Pass
// and how old it is. A fact that cannot be read is left out: the coordinator
// then keeps what it knows and counts no new friend yet.
func (s *Server) addPassWaitlistFacts(ctx context.Context, headers map[string]string, accountID, reqID string) {
	if rep, ok := s.fetchPassReputation(ctx, accountID, reqID, ""); ok {
		if eligible, err := s.passEligible(ctx, accountID, rep); err == nil {
			headers[passEligibleHeader] = strconv.FormatBool(eligible)
		} else {
			slog.Warn("pass waitlist: eligibility lookup failed", "error", err)
		}
	}
	if acct, err := s.store.LookupAccount(ctx, accountID); err == nil && !acct.CreatedAt.IsZero() {
		headers[passAccountCreatedHeader] = acct.CreatedAt.UTC().Format(time.RFC3339)
	}
}

// checkPassWaitlist looks up whether an account on the Pass waitlist may buy a
// Pass and tells the coordinator. It returns false when either fails.
func (s *Server) checkPassWaitlist(ctx context.Context, accountID string) bool {
	facts := map[string]string{}
	s.addPassWaitlistFacts(ctx, facts, accountID, "pass-waitlist-check")
	if facts[passEligibleHeader] == "" {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, s.policy().CoordinatorTimeout())
	defer cancel()
	target := strings.TrimRight(s.coordinatorBuyerURL(), "/") + plansUpstreamPrefix + "pass/waitlist"
	req, err := newInternalUpstreamRequest(ctx, http.MethodGet, target, plansUpstreamPrefix, nil)
	if err != nil {
		return false
	}
	req.Header.Set("Authorization", "Bearer "+s.cfg.Coordinator.UpstreamCoordinatorBearer())
	req.Header.Set(affiliateAccountHeader, accountID)
	for name, value := range facts {
		req.Header.Set(name, value)
	}
	resp, err := s.client.Do(req)
	if err != nil {
		slog.Warn("pass waitlist: check failed", "error", err)
		return false
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, stakeProxyMaxResult))
	return resp.StatusCode == http.StatusOK
}

func (s *Server) fetchPassReputation(ctx context.Context, accountID, reqID, inviteCode string) (passReputationResponse, bool) {
	ctx, cancel := context.WithTimeout(ctx, s.policy().CoordinatorTimeout())
	defer cancel()
	target := strings.TrimRight(s.coordinatorBuyerURL(), "/") + plansUpstreamPrefix + "pass/reputation"
	upReq, err := newInternalUpstreamRequest(ctx, http.MethodGet, target, plansUpstreamPrefix, nil)
	if err != nil {
		return passReputationResponse{}, false
	}
	upReq.Header.Set("Authorization", "Bearer "+s.cfg.Coordinator.UpstreamCoordinatorBearer())
	upReq.Header.Set(affiliateAccountHeader, accountID)
	upReq.Header.Set("X-Request-ID", reqID)
	if inviteCode != "" {
		upReq.Header.Set("X-Malibu-Invite-Code", inviteCode)
	}
	resp, err := s.client.Do(upReq)
	if err != nil {
		return passReputationResponse{}, false
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return passReputationResponse{}, false
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, stakeProxyMaxResult+1))
	if err != nil || len(raw) > stakeProxyMaxResult {
		return passReputationResponse{}, false
	}
	var out passReputationResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		return passReputationResponse{}, false
	}
	return out, true
}
