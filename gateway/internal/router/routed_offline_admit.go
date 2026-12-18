package router

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/settlement/journal"
)

// Routed offline admit (SPEC-006-R030 item 3, coordinator side SPEC-005
// §2.1d item 6).
//
// When POST /internal/routed-billing/admit fails with a transport error or a
// 5xx, a funded request may be admitted here instead: the gateway prices a
// local bound from the last rates the coordinator sent for the model, checks
// the account's outage cap, writes an fsynced EffectRoutedOfflineAdmit record
// carrying the whole late-admit body, and only then dispatches. Journal
// recovery later replays the late admit under the same hold id and, once it
// is accepted, sends the request's close.
//
// The cap is min(max_credits_per_account, balance_percent% of the last known
// prepaid balance), further limited by the key's remaining budget when the
// coordinator reported one. It bounds the SUM of the bounds of this account's
// offline-admitted requests not yet sealed; a request that does not fit is
// refused, never clamped. The cap is per gateway process: each blue/green
// colour keeps its own snapshots and exposure.

const routedLateAdmitPath = "/internal/routed-billing/late-admit"

// routedHoldIDPattern is the coordinator's hold id grammar for late admit.
var routedHoldIDPattern = regexp.MustCompile(`^rh_[0-9a-f]{32}$`)

// routedLateAdmitRequest is the late-admit body: the admit request plus the
// offline record.
type routedLateAdmitRequest struct {
	routedBillingAdmitRequest
	OfflineBoundCredits int64  `json:"offline_bound_credits"`
	OfflineAdmittedAt   string `json:"offline_admitted_at"`
}

type routedOfflineKeySnapshot struct {
	at        time.Time
	remaining *int64
	// models holds when each model was last admitted offline-eligible for
	// this key: eligibility is per (account, key, model).
	models map[string]time.Time
}

type routedOfflineSnapshot struct {
	at               time.Time
	prepaidAvailable int64
	keys             map[string]*routedOfflineKeySnapshot
}

type routedOfflineRates struct {
	at              time.Time
	normalizedModel string
	prompt          int64
	cacheHit        int64
	completion      int64
	multiplierPPM   int64
}

// routedOfflineSelfSource names this process's own journal in the exposure
// state; an adopted peer journal is named by its directory.
const routedOfflineSelfSource = "self"

// routedOfflinePeerTTL drops the holds of a peer journal no pass has
// rescanned for this long: the peer came back and owns them again.
const routedOfflinePeerTTL = time.Hour

type routedOfflineHold struct {
	accountID string
	requestID string
	bound     int64
	source    string
	// pending is set from the reservation until the journal write returns;
	// a scan never drops a pending hold.
	pending bool
	// gen is the state generation when the hold's record was known durable
	// (own write) or found by a scan. A scan that began at generation g
	// drops only holds with gen <= g that it did not find.
	gen uint64
}

// routedOfflineAdmitState is the per-process offline admit state. Its zero
// value is ready to use.
type routedOfflineAdmitState struct {
	mu        sync.Mutex
	snapshots map[string]*routedOfflineSnapshot
	rates     map[string]routedOfflineRates
	holds     map[string]routedOfflineHold
	byAccount map[string]int64
	openCount map[string]int
	total     int64
	// requests indexes the (account, request id) of every offline admit
	// record known in a journal, sealed or not, per journal source, so one
	// request id is never admitted offline twice.
	requests map[string]map[routedOfflineRequestKey]uint64
	// gen is a monotonic counter advanced by every confirmed own write.
	gen uint64
	// scannedAt is when each journal source was last scanned.
	scannedAt map[string]time.Time
	// rebuilt is set once this process's own journal was scanned, so the
	// exposure of offline holds a previous process left unsealed is counted
	// before any new offline admit.
	rebuilt bool
	// backoff holds the passes offline records sit out after an uncounted
	// retry.
	backoff map[string]routedOfflineBackoff

	outcomes        map[string]int64
	replays         map[string]int64
	overdraftCloses int64
	overdraftSum    int64
}

type routedOfflineRequestKey struct {
	accountID string
	requestID string
}

const (
	routedOfflineMaxSnapshots    = 100_000
	routedOfflineMaxModelsPerKey = 256
	routedOfflineMaxKeysPerAcct  = 256
)

func (st *routedOfflineAdmitState) countOutcomeLocked(outcome string) {
	if st.outcomes == nil {
		st.outcomes = make(map[string]int64)
	}
	st.outcomes[outcome]++
}

func (st *routedOfflineAdmitState) countOutcome(outcome string) {
	st.mu.Lock()
	st.countOutcomeLocked(outcome)
	st.mu.Unlock()
}

func (st *routedOfflineAdmitState) countReplay(disposition string) {
	st.mu.Lock()
	if st.replays == nil {
		st.replays = make(map[string]int64)
	}
	st.replays[disposition]++
	st.mu.Unlock()
}

func (st *routedOfflineAdmitState) countOverdraft(credits int64) {
	if credits <= 0 {
		return
	}
	st.mu.Lock()
	st.overdraftCloses++
	st.overdraftSum += credits
	st.mu.Unlock()
}

func (st *routedOfflineAdmitState) clearAccount(accountID string) {
	st.mu.Lock()
	delete(st.snapshots, accountID)
	st.mu.Unlock()
}

// generation is the current state generation; a recovery pass reads it
// before it scans the journal.
func (st *routedOfflineAdmitState) generation() uint64 {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.gen
}

// reconcileSource replaces the holds and request ids counted for one journal
// source with what a scan of it found (set semantics): a hold sealed by
// anyone stops counting at the next scan. Holds and request ids confirmed
// after scanGen, or still pending their journal write, are kept. Peer
// sources no pass rescanned within routedOfflinePeerTTL are dropped.
func (st *routedOfflineAdmitState) reconcileSource(source string, scanGen uint64, now time.Time, unsealed map[string]journal.Record, requests []journal.Key) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.scannedAt == nil {
		st.scannedAt = make(map[string]time.Time)
		st.requests = make(map[string]map[routedOfflineRequestKey]uint64)
	}
	st.scannedAt[source] = now
	for id, h := range st.holds {
		if h.source != source || h.pending || h.gen > scanGen {
			continue
		}
		if _, ok := unsealed[id]; !ok {
			st.removeHoldLocked(id)
		}
	}
	for id, rec := range unsealed {
		if _, ok := st.holds[id]; ok || rec.RoutedBoundCredits <= 0 {
			continue
		}
		st.addHoldLocked(id, routedOfflineHold{accountID: rec.AccountID, requestID: rec.RequestID, bound: rec.RoutedBoundCredits, source: source, gen: scanGen})
	}
	next := make(map[routedOfflineRequestKey]uint64, len(requests))
	for k, g := range st.requests[source] {
		if g > scanGen {
			next[k] = g
		}
	}
	for _, k := range requests {
		next[routedOfflineRequestKey{accountID: k.AccountID, requestID: k.RequestID}] = scanGen
	}
	st.requests[source] = next
	for src, at := range st.scannedAt {
		if src == routedOfflineSelfSource || now.Sub(at) <= routedOfflinePeerTTL {
			continue
		}
		for id, h := range st.holds {
			if h.source == src {
				st.removeHoldLocked(id)
			}
		}
		delete(st.requests, src)
		delete(st.scannedAt, src)
	}
}

// routedOfflineJournalSource names a journal for reconcileSource: this
// process's own, or an adopted peer's by directory.
func routedOfflineJournalSource(j SettlementJournal, peer bool) string {
	if !peer {
		return routedOfflineSelfSource
	}
	if d, ok := j.(interface{ Dir() string }); ok {
		return "peer:" + d.Dir()
	}
	return fmt.Sprintf("peer:%p", j)
}

func (st *routedOfflineAdmitState) knownRequestLocked(accountID, requestID string) bool {
	k := routedOfflineRequestKey{accountID: accountID, requestID: requestID}
	for _, set := range st.requests {
		if _, ok := set[k]; ok {
			return true
		}
	}
	for _, h := range st.holds {
		if h.accountID == accountID && h.requestID == requestID {
			return true
		}
	}
	return false
}

func (st *routedOfflineAdmitState) addHoldLocked(holdID string, h routedOfflineHold) {
	if st.holds == nil {
		st.holds = make(map[string]routedOfflineHold)
		st.byAccount = make(map[string]int64)
		st.openCount = make(map[string]int)
	}
	st.holds[holdID] = h
	st.byAccount[h.accountID] += h.bound
	st.openCount[h.accountID]++
	st.total += h.bound
}

func (st *routedOfflineAdmitState) removeHoldLocked(holdID string) {
	h, ok := st.holds[holdID]
	if !ok {
		return
	}
	delete(st.holds, holdID)
	delete(st.backoff, holdID)
	st.total -= h.bound
	if left := st.byAccount[h.accountID] - h.bound; left > 0 {
		st.byAccount[h.accountID] = left
	} else {
		delete(st.byAccount, h.accountID)
	}
	if n := st.openCount[h.accountID] - 1; n > 0 {
		st.openCount[h.accountID] = n
	} else {
		delete(st.openCount, h.accountID)
	}
}

// releaseHold stops counting an offline hold once its record is sealed or
// quarantined (or its journal write failed).
func (st *routedOfflineAdmitState) releaseHold(holdID string) {
	st.mu.Lock()
	st.removeHoldLocked(holdID)
	st.mu.Unlock()
}

// confirmHold marks a reserved hold durable and records its request id
// under a new generation.
func (st *routedOfflineAdmitState) confirmHold(holdID string) {
	st.mu.Lock()
	defer st.mu.Unlock()
	h, ok := st.holds[holdID]
	if !ok {
		return
	}
	st.gen++
	h.pending = false
	h.gen = st.gen
	st.holds[holdID] = h
	if st.requests == nil {
		st.requests = make(map[string]map[routedOfflineRequestKey]uint64)
		st.scannedAt = make(map[string]time.Time)
	}
	set := st.requests[h.source]
	if set == nil {
		set = make(map[routedOfflineRequestKey]uint64)
		st.requests[h.source] = set
	}
	set[routedOfflineRequestKey{accountID: h.accountID, requestID: h.requestID}] = st.gen
}

func (st *routedOfflineAdmitState) accountExposure(accountID string) int64 {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.byAccount[accountID]
}

func (st *routedOfflineAdmitState) markRebuilt() {
	st.mu.Lock()
	st.rebuilt = true
	st.mu.Unlock()
}

func (s *Server) offlineAdmitConfig() config.RouterBackendOfflineAdmitConfig {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.cfg.RouterBackend.OfflineAdmit
}

// routedOfflineAdmitHoldID is the hold id a routed admit sends: a fresh
// gateway id while the offline admit is on (so a late admit of the same
// request reuses it), else "" (the coordinator generates one).
func (s *Server) routedOfflineAdmitHoldID() string {
	if !s.offlineAdmitConfig().Enabled {
		return ""
	}
	id, err := newGatewayRoutedHoldID()
	if err != nil {
		return ""
	}
	return id
}

// routedOfflineRequestIDRefusal names why the request id of r may not be
// admitted offline: only an id this gateway generated for this request
// qualifies. A client X-Request-ID, or any request carrying an
// Idempotency-Key (whose routed id is derived from it), may repeat, and a
// repeated id would be served offline again but billed once.
func routedOfflineRequestIDRefusal(r *http.Request) string {
	if requestIDClass(r) != retry503RequestIDClassGatewayGenerated {
		return "client_request_id"
	}
	if strings.TrimSpace(r.Header.Get("Idempotency-Key")) != "" {
		return "idempotency_key"
	}
	return ""
}

// routedOfflineFreeSKU reports a "-free" wire or normalized model id (and
// every declared free SKU, SPEC-005 §2.1a): never admitted offline and never
// a source of offline rates.
func routedOfflineFreeSKU(model, normalized string) bool {
	for _, id := range []string{model, normalized} {
		if strings.HasSuffix(strings.ToLower(strings.TrimSpace(id)), "-free") {
			return true
		}
	}
	return isDeclaredFreeVideoSKU(model)
}

// observeRoutedAdmitForOffline keeps the account's funding snapshot and the
// model's rates from an admit answer. Any definite refusal (4xx) and any
// admit that is not a prepaid, offline-eligible one drops the snapshot.
func (s *Server) observeRoutedAdmitForOffline(req routedBillingAdmitRequest, resp routedBillingAdmitResponse, err *routedBillingHTTPError) {
	cfg := s.offlineAdmitConfig()
	if req.AccountID == "" || !cfg.Enabled {
		return
	}
	st := &s.offlineAdmit
	if err != nil {
		if err.RawStatus >= 400 && err.RawStatus < 500 {
			st.clearAccount(req.AccountID)
		}
		return
	}
	now := s.now()
	free := routedOfflineFreeSKU(req.Model, resp.NormalizedModel)
	prepaid := strings.TrimSpace(resp.Funding) == "prepaid"
	st.mu.Lock()
	defer st.mu.Unlock()
	if prepaid && !free && !resp.WholesaleApplied && !resp.UnlimitedApplied && resp.PromptRatePerMtok > 0 && resp.CompletionRateMtok > 0 && resp.GlobalMultiplierPPM > 0 && req.Model != "" {
		if st.rates == nil {
			st.rates = make(map[string]routedOfflineRates)
		}
		st.rates[req.Model] = routedOfflineRates{
			at:              now,
			normalizedModel: resp.NormalizedModel,
			prompt:          resp.PromptRatePerMtok,
			cacheHit:        resp.PromptCacheHitRatePerMtok,
			completion:      resp.CompletionRateMtok,
			multiplierPPM:   resp.GlobalMultiplierPPM,
		}
	}
	if !resp.OfflineEligible || !prepaid || free || resp.UnlimitedApplied || resp.WholesaleApplied || resp.PrepaidAvailableCredits <= 0 {
		delete(st.snapshots, req.AccountID)
		return
	}
	if st.snapshots == nil {
		st.snapshots = make(map[string]*routedOfflineSnapshot)
	}
	maxAge := time.Duration(max(cfg.SnapshotMaxAgeSeconds, 1)) * time.Second
	if _, ok := st.snapshots[req.AccountID]; !ok && len(st.snapshots) >= routedOfflineMaxSnapshots {
		for id, snap := range st.snapshots {
			if now.Sub(snap.at) > maxAge {
				delete(st.snapshots, id)
			}
		}
		if len(st.snapshots) >= routedOfflineMaxSnapshots {
			return
		}
	}
	snap := st.snapshots[req.AccountID]
	if snap == nil {
		snap = &routedOfflineSnapshot{keys: make(map[string]*routedOfflineKeySnapshot)}
		st.snapshots[req.AccountID] = snap
	}
	snap.at = now
	snap.prepaidAvailable = resp.PrepaidAvailableCredits
	var remaining *int64
	if resp.KeyRemainingCredits != nil {
		remaining = ptrInt64(max(*resp.KeyRemainingCredits, 0))
	}
	ks := snap.keys[req.KeyID]
	if ks == nil {
		if len(snap.keys) >= routedOfflineMaxKeysPerAcct {
			for id, k := range snap.keys {
				if now.Sub(k.at) > maxAge {
					delete(snap.keys, id)
				}
			}
			if len(snap.keys) >= routedOfflineMaxKeysPerAcct {
				return
			}
		}
		ks = &routedOfflineKeySnapshot{models: make(map[string]time.Time)}
		snap.keys[req.KeyID] = ks
	}
	ks.at = now
	ks.remaining = remaining
	if _, ok := ks.models[req.Model]; !ok && len(ks.models) >= routedOfflineMaxModelsPerKey {
		for m, at := range ks.models {
			if now.Sub(at) > maxAge {
				delete(ks.models, m)
			}
		}
		if len(ks.models) >= routedOfflineMaxModelsPerKey {
			return
		}
	}
	ks.models[req.Model] = now
}

// routedOfflineTrigger reports whether an admit error is an outage the
// offline admit may answer: a transport failure or a coordinator 5xx. A 404
// or any other 4xx (which callRoutedBillingJSON also maps to 503) is a
// definite answer and never triggers it.
func routedOfflineTrigger(err *routedBillingHTTPError) bool {
	return err != nil && (err.RawStatus == 0 || err.RawStatus >= 500)
}

// routedOfflineCap is min(maxCredits, percent% of prepaid), limited by the
// key's remaining budget when present.
func routedOfflineCap(maxCredits, percent, prepaid int64, keyRemaining *int64) int64 {
	if prepaid < 0 {
		prepaid = 0
	}
	share := (prepaid/100)*percent + (prepaid%100)*percent/100
	capCredits := min(maxCredits, share)
	if keyRemaining != nil {
		capCredits = min(capCredits, *keyRemaining)
	}
	return max(capCredits, 0)
}

// routedOfflineJournalHasRoom reports whether the settlement journal is under
// half its byte cap: past it, offline records are refused so they can never
// be what fills the journal for ordinary settlement records.
func (s *Server) routedOfflineJournalHasRoom() bool {
	s.mu.RLock()
	limit := s.cfg.Settlement.JournalMaxTotalBytes
	s.mu.RUnlock()
	if limit <= 0 {
		limit = journal.DefaultMaxTotalBytes
	}
	return s.journal.MetricsSnapshot().Bytes < limit/2
}

// tryRoutedOfflineAdmit admits req offline when admitErr is an outage, the
// flag is on and every check passes. callerRefusal names a refusal the
// caller already found ("" for none), including a request id this gateway
// did not generate (routedOfflineRequestIDRefusal). On success the returned
// admit answer is used by the unchanged dispatch flow; its close goes to the
// journal.
func (s *Server) tryRoutedOfflineAdmit(req routedBillingAdmitRequest, admitErr *routedBillingHTTPError, callerRefusal string) (routedBillingAdmitResponse, bool) {
	cfg := s.offlineAdmitConfig()
	if !cfg.Enabled || !routedOfflineTrigger(admitErr) {
		return routedBillingAdmitResponse{}, false
	}
	st := &s.offlineAdmit
	refuse := func(reason string) (routedBillingAdmitResponse, bool) {
		st.countOutcome("refused_" + reason)
		return routedBillingAdmitResponse{}, false
	}
	switch {
	case callerRefusal != "":
		return refuse(callerRefusal)
	case admitErr.ClampRetry || req.ClampOutputTokens:
		return refuse("clamp_retry")
	case req.VideoInput != nil:
		return refuse("video_input")
	case req.AccountID == "" || req.RequestID == "" || req.Model == "":
		return refuse("invalid_request")
	case !routedHoldIDPattern.MatchString(req.HoldID):
		return refuse("no_hold_id")
	case routedOfflineFreeSKU(req.Model, ""):
		return refuse("free_sku")
	case req.MaxPromptTokensBound < 0 || req.MaxOutputTokensBound <= 0:
		return refuse("bound_invalid")
	case req.MaxPromptTokensBound >= cfg.MaxPromptTokensBound:
		return refuse("long_context")
	}
	if _, discard := s.journal.(discardSettlementJournal); discard || s.journal == nil {
		return refuse("journal_unavailable")
	}
	if !s.routedOfflineJournalHasRoom() {
		return refuse("journal_full")
	}
	if s.isWholesaleAccount(req.AccountID) {
		return refuse("wholesale")
	}
	if s.unlimitedEntitledFor(req.AccountID, req.Model) {
		return refuse("unlimited")
	}
	now := s.now()
	maxAge := time.Duration(cfg.SnapshotMaxAgeSeconds) * time.Second
	stale := func(at time.Time) bool {
		return now.Sub(at) > maxAge || now.Before(at.Add(-time.Minute))
	}

	st.mu.Lock()
	refuseLocked := func(reason string) (routedBillingAdmitResponse, bool) {
		st.countOutcomeLocked("refused_" + reason)
		st.mu.Unlock()
		return routedBillingAdmitResponse{}, false
	}
	if !st.rebuilt {
		return refuseLocked("exposure_not_rebuilt")
	}
	snap := st.snapshots[req.AccountID]
	if snap == nil {
		return refuseLocked("no_snapshot")
	}
	if stale(snap.at) {
		return refuseLocked("stale_snapshot")
	}
	keySnap := snap.keys[req.KeyID]
	if keySnap == nil {
		return refuseLocked("no_snapshot")
	}
	if stale(keySnap.at) {
		return refuseLocked("stale_snapshot")
	}
	if eligibleAt, ok := keySnap.models[req.Model]; !ok {
		return refuseLocked("model_not_eligible")
	} else if stale(eligibleAt) {
		return refuseLocked("stale_snapshot")
	}
	rates, ok := st.rates[req.Model]
	if !ok {
		return refuseLocked("no_rates")
	}
	if stale(rates.at) {
		return refuseLocked("stale_rates")
	}
	if routedOfflineFreeSKU(req.Model, rates.normalizedModel) {
		return refuseLocked("free_sku")
	}
	priced := routedBillingAdmitResponse{
		PromptRatePerMtok:         rates.prompt,
		PromptCacheHitRatePerMtok: rates.cacheHit,
		CompletionRateMtok:        rates.completion,
		GlobalMultiplierPPM:       rates.multiplierPPM,
	}
	// The gateway's own worst-case estimate, counted against the cap: the
	// model's last base rates from a live admit, the full prompt and output
	// bounds, no cache discount, ceiling rounding. The coordinator prices
	// its own bound again at late admit; long-context prompt tiers it may
	// apply there are kept out by the max_prompt_tokens_bound refusal above.
	bound := estimateRoutedGrossCredits(priced, req.MaxPromptTokensBound, 0, req.MaxOutputTokensBound, false, req.MaxPromptTokensBound, req.MaxOutputTokensBound)
	if bound <= 0 {
		return refuseLocked("bound_invalid")
	}
	capCredits := routedOfflineCap(cfg.MaxCreditsPerAccount, cfg.BalancePercent, snap.prepaidAvailable, keySnap.remaining)
	if _, dup := st.holds[req.HoldID]; dup {
		return refuseLocked("duplicate_hold")
	}
	if st.knownRequestLocked(req.AccountID, req.RequestID) {
		return refuseLocked("duplicate_request")
	}
	if st.openCount[req.AccountID] >= cfg.MaxOpenHoldsPerAccount {
		return refuseLocked("account_open_holds")
	}
	if len(st.holds) >= cfg.MaxOpenHoldsTotal {
		return refuseLocked("total_open_holds")
	}
	if st.byAccount[req.AccountID]+bound > capCredits {
		return refuseLocked("over_cap")
	}
	// Reserve the exposure before the journal write so two concurrent
	// requests can never both fit into the same headroom.
	st.addHoldLocked(req.HoldID, routedOfflineHold{accountID: req.AccountID, requestID: req.RequestID, bound: bound, source: routedOfflineSelfSource, pending: true})
	st.mu.Unlock()

	admittedAt := now.UTC()
	body, err := json.Marshal(routedLateAdmitRequest{
		routedBillingAdmitRequest: req,
		OfflineBoundCredits:       bound,
		OfflineAdmittedAt:         admittedAt.Format(time.RFC3339),
	})
	if err == nil {
		err = s.journal.WriteEffect(journal.Record{
			Version:             journal.RecordVersion,
			Kind:                journal.KindEffect,
			AccountID:           req.AccountID,
			RequestID:           req.RequestID,
			Effect:              journal.EffectRoutedOfflineAdmit,
			WrittenAtUnixMS:     admittedAt.UnixMilli(),
			RoutedHoldID:        req.HoldID,
			RoutedBoundCredits:  bound,
			RoutedModel:         req.Model,
			RoutedFunding:       "prepaid",
			RoutedDay:           req.Day,
			RoutedLateAdmitBody: body,
		})
	}
	if err != nil {
		st.releaseHold(req.HoldID)
		st.countOutcome("refused_journal_write_failed")
		slog.Error("routed offline admit journal write failed; refusing the request",
			"account_id", req.AccountID, "request_id", req.RequestID, "hold_id", req.HoldID, "error", err)
		return routedBillingAdmitResponse{}, false
	}
	st.confirmHold(req.HoldID)
	st.countOutcome("admitted")
	slog.Warn("routed request admitted offline; coordinator admit unavailable",
		"account_id", req.AccountID, "request_id", req.RequestID, "hold_id", req.HoldID,
		"bound_credits", bound, "cap_credits", capCredits, "admit_status", admitErr.RawStatus)
	normalized := rates.normalizedModel
	if normalized == "" {
		normalized = req.Model
	}
	return routedBillingAdmitResponse{
		HoldID:                    req.HoldID,
		AccountID:                 req.AccountID,
		RequestID:                 req.RequestID,
		Model:                     req.Model,
		NormalizedModel:           normalized,
		Funding:                   "prepaid",
		Day:                       req.Day,
		MaxOutputTokens:           req.MaxOutputTokensBound,
		BoundCredits:              bound,
		PromptRatePerMtok:         rates.prompt,
		PromptCacheHitRatePerMtok: rates.cacheHit,
		CompletionRateMtok:        rates.completion,
		GlobalMultiplierPPM:       rates.multiplierPPM,
		Offline:                   true,
	}, true
}

// journalOfflineRoutedClose records the close of an offline hold for
// recovery instead of sending it: the coordinator has no hold until the late
// admit lands, and a close answered 404 must never seal it. The dispatch
// record is sealed only once the close record is durable.
func (s *Server) journalOfflineRoutedClose(rec journal.Record) {
	rec.Version = journal.RecordVersion
	rec.Kind = journal.KindEffect
	rec.Effect = journal.EffectRoutedClose
	if err := s.journal.WriteEffect(rec); err != nil {
		slog.Warn("offline routed close journal write failed; recovery closes the offline hold at its bound",
			"account_id", rec.AccountID, "request_id", rec.RequestID, "hold_id", rec.RoutedHoldID, "error", err)
		return
	}
	s.sealSettlementEffect(journal.Key{AccountID: rec.AccountID, RequestID: rec.RequestID, Effect: journal.EffectRoutedDispatch}, journal.SealSettled)
}

// Late-admit replay dispositions (SPEC-005 §2.1d item 6).
const (
	lateAdmitProceed = "admitted"
	// lateAdmitOpenHold seals the offline record without any close: the
	// request already has another open hold, which its owner closes (or the
	// coordinator reaper closes at its bound).
	lateAdmitOpenHold    = "open_hold"
	lateAdmitSeal        = "seal"
	lateAdmitRetry       = "retry"         // not counted toward the retry limit
	lateAdmitRetryLimit  = "retry_limited" // counted; quarantined at the limit
	lateAdmitUnavailable = "unavailable"   // transport / 5xx
)

type lateAdmitResult struct {
	action string
	// label is the metric disposition.
	label string
	// closeHoldID is the hold to close (proceed only).
	closeHoldID string
	// openHoldID is the other open hold a 409 routed_request_open_hold named.
	openHoldID string
	status     int
	code       string
}

// classifyLateAdmit maps a late-admit answer to the gateway disposition
// SPEC-005 §2.1d item 6 requires.
func classifyLateAdmit(status int, body []byte, ownHoldID string) lateAdmitResult {
	if status == 0 || status >= 500 {
		return lateAdmitResult{action: lateAdmitUnavailable, label: "unavailable", status: status}
	}
	if status >= 200 && status < 300 {
		var out routedBillingAdmitResponse
		if err := json.Unmarshal(body, &out); err != nil || strings.TrimSpace(out.HoldID) != ownHoldID {
			return lateAdmitResult{action: lateAdmitRetryLimit, label: "invalid_response", status: status}
		}
		return lateAdmitResult{action: lateAdmitProceed, label: "admitted", closeHoldID: ownHoldID, status: status}
	}
	var env struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
		HoldID string `json:"hold_id"`
	}
	_ = json.Unmarshal(body, &env)
	code := env.Error.Code
	res := lateAdmitResult{status: status, code: code}
	switch status {
	case http.StatusNotFound:
		if code == "account_not_found" {
			res.action, res.label = lateAdmitSeal, "account_not_found"
		} else if code == "late_admit_disabled" {
			res.action, res.label = lateAdmitRetry, "disabled"
		} else {
			res.action, res.label = lateAdmitRetry, "not_found"
		}
	case http.StatusBadRequest:
		switch code {
		case "invalid_request_body", "invalid_request":
			res.action, res.label = lateAdmitSeal, "invalid"
		case "routed_model_unpriced":
			res.action, res.label = lateAdmitRetryLimit, "unpriced"
		case "invalid_video_input":
			res.action, res.label = lateAdmitRetryLimit, "invalid_video_input"
		default:
			res.action, res.label = lateAdmitRetryLimit, "rejected"
		}
	case http.StatusUnauthorized:
		res.action, res.label = lateAdmitRetryLimit, "unauthorized"
	case http.StatusConflict:
		switch code {
		case "routed_hold_conflict":
			res.action, res.label = lateAdmitSeal, "conflict"
		case "routed_request_open_hold":
			if id := strings.TrimSpace(env.HoldID); id != "" {
				res.action, res.label, res.openHoldID = lateAdmitOpenHold, "open_hold_sealed_unclosed", id
			} else {
				res.action, res.label = lateAdmitRetryLimit, "open_hold_without_id"
			}
		case "routed_request_already_settled":
			res.action, res.label = lateAdmitSeal, "already_settled"
		case "late_admit_not_eligible":
			res.action, res.label = lateAdmitSeal, "not_eligible"
		default:
			res.action, res.label = lateAdmitRetryLimit, "rejected"
		}
	default:
		res.action, res.label = lateAdmitRetryLimit, "rejected"
	}
	return res
}

// routedOfflinePaired collects the unsealed close and dispatch records of
// each offline hold, keyed by hold id.
func routedOfflinePaired(unsealed []journal.Record) (map[string]journal.Record, map[string][]journal.Record) {
	offline := make(map[string]journal.Record)
	for _, rec := range unsealed {
		if rec.Effect == journal.EffectRoutedOfflineAdmit && rec.RoutedHoldID != "" {
			offline[rec.RoutedHoldID] = rec
		}
	}
	paired := make(map[string][]journal.Record)
	if len(offline) == 0 {
		return offline, paired
	}
	for _, rec := range unsealed {
		if rec.Effect != journal.EffectRoutedClose && rec.Effect != journal.EffectRoutedDispatch {
			continue
		}
		o, ok := offline[rec.RoutedHoldID]
		if !ok || o.AccountID != rec.AccountID || o.RequestID != rec.RequestID {
			continue
		}
		paired[rec.RoutedHoldID] = append(paired[rec.RoutedHoldID], rec)
	}
	// A close record outranks the dispatch record it supersedes.
	for _, recs := range paired {
		sort.SliceStable(recs, func(i, k int) bool {
			return recs[i].Effect == journal.EffectRoutedClose && recs[k].Effect != journal.EffectRoutedClose
		})
	}
	return offline, paired
}

// routedOfflineBackoffMaxPasses caps how many passes an offline record that
// got an uncounted retry (late admit disabled or missing, coordinator down)
// sits out before its next replay.
const routedOfflineBackoffMaxPasses = 32

type routedOfflineBackoff struct {
	skip int // passes left to sit out
	step int // passes sat out after the last retry
}

// redriveRoutedOfflineAdmits replays the unsealed offline admit records of a
// pass after every other effect, on their own budget of limit replays (not
// counted against the main limit). On a live (non-startup) pass a record
// whose last replay was an uncounted retry sits out a growing number of
// passes (1, 2, 4, ... up to routedOfflineBackoffMaxPasses).
//
// inFlight is the set of routed holds in flight in this process taken
// BEFORE the pass scanned the journal: such a request may have finished
// (journaling its real close) after the scan, so its paired records in this
// pass are stale and the record waits for the next pass.
func (s *Server) redriveRoutedOfflineAdmits(ctx context.Context, j SettlementJournal, unsealed []journal.Record, paired map[string][]journal.Record, inFlight map[string]struct{}, limit int, startup, peer bool, now time.Time, routedGrace time.Duration, summary *SettlementJournalRecoverySummary) {
	st := &s.offlineAdmit
	replayed := 0
	for _, rec := range unsealed {
		if rec.Effect != journal.EffectRoutedOfflineAdmit {
			continue
		}
		if replayed >= limit || ctx.Err() != nil {
			break
		}
		if _, wasInFlight := inFlight[rec.RoutedHoldID]; wasInFlight && !peer {
			summary.Skipped++
			continue
		}
		if !startup && !peer && (s.isRoutedHoldInFlight(rec.RoutedHoldID) || (routedGrace > 0 && now.Sub(rec.WrittenAt()) < routedGrace)) {
			summary.Skipped++
			continue
		}
		// Back off on live and peer passes; this process's own startup pass
		// replays everything at once.
		if (!startup || peer) && st.backoffSkip(rec.RoutedHoldID) {
			summary.Skipped++
			continue
		}
		replayed++
		summary.Scanned++
		result, err := s.redriveRoutedOfflineAdmitEffect(ctx, j, rec, paired[rec.RoutedHoldID])
		s.tallyRecovery(j, summary, rec, result, err)
	}
}

// backoffSkip reports whether holdID sits out this pass, counting the pass.
func (st *routedOfflineAdmitState) backoffSkip(holdID string) bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	b, ok := st.backoff[holdID]
	if !ok || b.skip <= 0 {
		return false
	}
	b.skip--
	st.backoff[holdID] = b
	return true
}

func (st *routedOfflineAdmitState) backoffRetry(holdID string) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.backoff == nil {
		st.backoff = make(map[string]routedOfflineBackoff)
	}
	b := st.backoff[holdID]
	b.step = min(max(b.step*2, 1), routedOfflineBackoffMaxPasses)
	b.skip = b.step
	st.backoff[holdID] = b
}

func (st *routedOfflineAdmitState) backoffClear(holdID string) {
	st.mu.Lock()
	delete(st.backoff, holdID)
	st.mu.Unlock()
}

// redriveRoutedOfflineAdmitEffect replays an offline admit: the late admit
// first, then (only after it was accepted) the request's close. All records
// of the hold seal together. A 409 routed_request_open_hold seals them
// without any close: the other hold is not ours to close.
func (s *Server) redriveRoutedOfflineAdmitEffect(ctx context.Context, j SettlementJournal, rec journal.Record, paired []journal.Record) (string, error) {
	key := rec.Key()
	st := &s.offlineAdmit
	if rec.RoutedHoldID == "" || len(rec.RoutedLateAdmitBody) == 0 {
		st.countReplay("malformed")
		return s.quarantineOfflineAdmit(j, rec, paired, "routed_offline_admit_malformed", 0), nil
	}
	call := s.doCoordinatorBillingJSON(ctx, http.MethodPost, routedLateAdmitPath, json.RawMessage(rec.RoutedLateAdmitBody), routedBillingTimeout, 64<<10)
	status := call.status
	if call.transportFailed {
		status = 0
	}
	res := classifyLateAdmit(status, call.body, rec.RoutedHoldID)
	st.countReplay(res.label)
	if res.action == lateAdmitUnavailable || res.action == lateAdmitRetry {
		st.backoffRetry(rec.RoutedHoldID)
	} else {
		st.backoffClear(rec.RoutedHoldID)
	}
	switch res.action {
	case lateAdmitUnavailable:
		return "", fmt.Errorf("routed late admit unavailable (status %d)", status)
	case lateAdmitRetry:
		slog.Warn("routed late admit not accepted yet; keeping the offline record",
			"account_id", rec.AccountID, "request_id", rec.RequestID, "hold_id", rec.RoutedHoldID, "status", status, "code", res.code)
		return journal.RecoveredRetry, nil
	case lateAdmitRetryLimit:
		return s.retryOfflineAdmit(j, rec, paired, "routed_late_admit_"+res.label, status, res.code), nil
	case lateAdmitOpenHold:
		slog.Warn("routed late admit found another open hold for the request; sealing the offline record without a close (the hold's owner or the coordinator reaper closes it)",
			"account_id", rec.AccountID, "request_id", rec.RequestID, "hold_id", rec.RoutedHoldID, "open_hold_id", res.openHoldID)
		s.sealOfflineAdmit(j, rec, paired)
		s.journalAttempts.clear(key)
		return journal.RecoveredSettled, nil
	case lateAdmitSeal:
		slog.Warn("routed late admit refused; sealing the offline record without a charge",
			"account_id", rec.AccountID, "request_id", rec.RequestID, "hold_id", rec.RoutedHoldID, "status", status, "code", res.code)
		s.sealOfflineAdmit(j, rec, paired)
		s.journalAttempts.clear(key)
		return journal.RecoveredSettled, nil
	}

	// No unsealed close or dispatch record: the request never reached
	// dispatch, or (after a roll-back and roll-forward) another build sealed
	// its records. Either way no usage is known; the close is zero.
	closeReq := routedBillingCloseRequest{HoldID: res.closeHoldID, SettleReason: "offline_no_close_record"}
	if len(paired) == 0 || paired[0].Effect != journal.EffectRoutedClose {
		// About to close at the bound or at zero: never while the request
		// may still journal its real close. Defence in depth: the pre-scan
		// in-flight snapshot and the grace window already skip such records,
		// so this should not fire.
		if s.isRoutedHoldInFlight(rec.RoutedHoldID) {
			st.backoffRetry(rec.RoutedHoldID)
			return journal.RecoveredRetry, nil
		}
	}
	if len(paired) > 0 {
		switch p := paired[0]; p.Effect {
		case journal.EffectRoutedClose:
			closeReq = routedCloseRequestFromRecord(p)
		default:
			closeReq = routedBillingCloseRequest{UseBound: true, SettleReason: "crash_recovery"}
		}
		closeReq.HoldID = res.closeHoldID
	}
	closeResp, cErr := s.closeRoutedBillingWithResponse(ctx, closeReq)
	if cErr == nil || cErr.Status == http.StatusConflict {
		if cErr == nil {
			st.countOverdraft(closeResp.OverdraftCredits)
		}
		s.sealOfflineAdmit(j, rec, paired)
		s.journalAttempts.clear(key)
		return journal.RecoveredSettled, nil
	}
	if cErr.RawStatus == 0 || cErr.RawStatus >= 500 {
		st.backoffRetry(rec.RoutedHoldID)
		return "", cErr
	}
	// 404 routed_hold_not_found or any other 4xx: never seal on it.
	return s.retryOfflineAdmit(j, rec, paired, "routed_offline_close_rejected", cErr.RawStatus, cErr.RawCode), nil
}

func (s *Server) retryOfflineAdmit(j SettlementJournal, rec journal.Record, paired []journal.Record, reason string, status int, code string) string {
	attempts := s.journalAttempts.next(rec.Key())
	if attempts >= settlementJournalMaxConflictAttempts {
		return s.quarantineOfflineAdmit(j, rec, paired, reason, attempts)
	}
	slog.Warn("routed offline admit replay rejected; retrying before quarantine",
		"account_id", rec.AccountID, "request_id", rec.RequestID, "hold_id", rec.RoutedHoldID,
		"status", status, "code", code, "attempts", attempts, "max_attempts", settlementJournalMaxConflictAttempts)
	return journal.RecoveredRetry
}

// sealOfflineAdmit seals the paired records first and the offline record
// last, so a lost seal only repeats an idempotent replay.
func (s *Server) sealOfflineAdmit(j SettlementJournal, rec journal.Record, paired []journal.Record) {
	for _, p := range paired {
		s.sealSettlementEffectIn(j, p.Key(), journal.SealSettled)
	}
	// Exposure is released only once the offline record's seal is written;
	// otherwise the record is replayed (idempotently) and still counts.
	if s.sealSettlementEffectInErr(j, rec.Key(), journal.SealSettled) == nil {
		s.offlineAdmit.releaseHold(rec.RoutedHoldID)
		s.offlineAdmit.backoffClear(rec.RoutedHoldID)
	}
}

func (s *Server) quarantineOfflineAdmit(j SettlementJournal, rec journal.Record, paired []journal.Record, reason string, attempts int) string {
	for _, p := range paired {
		s.quarantineSettlementEffectIn(j, p.Key(), reason, attempts)
	}
	out, err := s.quarantineSettlementEffectInErr(j, rec.Key(), reason, attempts)
	if err == nil {
		s.offlineAdmit.releaseHold(rec.RoutedHoldID)
		s.offlineAdmit.backoffClear(rec.RoutedHoldID)
	}
	return out
}

func (s *Server) routedOfflinePrometheus() string {
	st := &s.offlineAdmit
	st.mu.Lock()
	if !s.offlineAdmitConfig().Enabled && len(st.holds) == 0 && len(st.replays) == 0 && len(st.outcomes) == 0 {
		// Flag off and nothing offline seen: print nothing. Leftover records
		// (flag turned off to drain them) keep the families visible.
		st.mu.Unlock()
		return ""
	}
	outcomes := make(map[string]int64, len(st.outcomes))
	for k, v := range st.outcomes {
		outcomes[k] = v
	}
	replays := make(map[string]int64, len(st.replays))
	for k, v := range st.replays {
		replays[k] = v
	}
	total, holds, overdraftCloses, overdraftSum := st.total, len(st.holds), st.overdraftCloses, st.overdraftSum
	st.mu.Unlock()

	var b strings.Builder
	labelled := func(name, help, label string, values map[string]int64) {
		fmt.Fprintf(&b, "# HELP %s %s\n# TYPE %s counter\n", name, help, name)
		keys := make([]string, 0, len(values))
		for k := range values {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			fmt.Fprintf(&b, "%s{%s=%q} %d\n", name, label, k, values[k])
		}
	}
	labelled("gateway_routed_offline_admits_total", "Routed offline admit decisions after a coordinator admit outage, by outcome (admitted or refused_<reason>).", "outcome", outcomes)
	labelled("gateway_routed_late_admit_replays_total", "Routed late-admit replays from the settlement journal, by disposition.", "disposition", replays)
	fmt.Fprintf(&b, "# HELP gateway_routed_offline_exposure_credits Sum of the bounds of offline-admitted routed requests not yet sealed (this process).\n# TYPE gateway_routed_offline_exposure_credits gauge\ngateway_routed_offline_exposure_credits %d\n", total)
	fmt.Fprintf(&b, "# HELP gateway_routed_offline_holds Offline-admitted routed holds not yet sealed (this process).\n# TYPE gateway_routed_offline_holds gauge\ngateway_routed_offline_holds %d\n", holds)
	fmt.Fprintf(&b, "# HELP gateway_routed_offline_overdraft_closes_total Offline hold closes the coordinator answered with overdraft_credits > 0.\n# TYPE gateway_routed_offline_overdraft_closes_total counter\ngateway_routed_offline_overdraft_closes_total %d\n", overdraftCloses)
	fmt.Fprintf(&b, "# HELP gateway_routed_offline_overdraft_credits_total Sum of overdraft_credits returned on offline hold closes.\n# TYPE gateway_routed_offline_overdraft_credits_total counter\ngateway_routed_offline_overdraft_credits_total %d\n", overdraftSum)
	return b.String()
}
