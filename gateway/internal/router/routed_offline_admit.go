package router

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"math/big"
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
// 5xx, a request may be admitted here instead, under the class the last live
// admit of the same (account, key, model) was offline-eligible in:
//
//   - prepaid (list or member rates): a local bound priced from that admit's
//     rates (and v2 long-context tiers), within min(max_credits_per_account,
//     balance_percent% of the last balance) and the key's reported budget;
//   - unlimited (v2, fast lane only): zero credits; the sum of the
//     worst-case fair-use units of the account's offline requests stays
//     within the allowance the coordinator reported as left, and the local
//     Unlimited slot limit still applies at dispatch;
//   - pass (v3, active un-paced non-PAYG-fallback): zero credits; the sum of
//     the worst-case fair-use units of the account's offline requests stays
//     within the nearest active cap remainder the coordinator reported, and
//     the local Pass slot limit (max_concurrent_slots) applies before write;
//   - free_access (v2): zero credits; the account's and this process's
//     offline free requests stay within the daily requests the coordinator
//     reported as left.
//
// The gateway writes an fsynced EffectRoutedOfflineAdmit record carrying the
// whole late-admit body and only then dispatches. Journal recovery later
// replays the late admit under the same hold id and, once it is accepted,
// sends the request's close.
//
// A request that does not fit is refused, never clamped. The caps are per
// gateway process: each blue/green colour keeps its own snapshots and
// exposure.

const routedLateAdmitPath = "/internal/routed-billing/late-admit"

// routedHoldIDPattern is the coordinator's hold id grammar for late admit.
var routedHoldIDPattern = regexp.MustCompile(`^rh_[0-9a-f]{32}$`)

// Offline classes (late-admit offline_class; "" is prepaid).
const (
	routedOfflineClassPrepaid    = ""
	routedOfflineClassUnlimited  = "unlimited"
	routedOfflineClassFreeAccess = "free_access"
	routedOfflineClassPass       = "pass"
)

// routedOfflineAdmitV2 is the offline admit protocol that adds the
// Unlimited, free access, wholesale and long-context classes;
// routedOfflineAdmitV3 adds Malibu Pass (offline_class: "pass"). The gateway
// uses each class only from a snapshot whose coordinator advertised it.
const (
	routedOfflineAdmitV2 = 2
	routedOfflineAdmitV3 = 3
)

// routedLateAdmitRequest is the late-admit body: the admit request plus the
// offline record.
type routedLateAdmitRequest struct {
	routedBillingAdmitRequest
	OfflineBoundCredits int64  `json:"offline_bound_credits"`
	OfflineAdmittedAt   string `json:"offline_admitted_at"`
	// OfflineClass is "unlimited", "free_access", or "pass" for the zero-bound
	// classes (offline_bound_credits 0); omitted for prepaid, so an older
	// coordinator still accepts a prepaid record.
	OfflineClass string `json:"offline_class,omitempty"`
}

// routedOfflineTier is one coordinator long-context prefill tier.
type routedOfflineTier struct {
	MinPromptTokens     int64 `json:"min_prompt_tokens"`
	PromptMultiplierPPM int64 `json:"prompt_multiplier_ppm"`
}

// routedOfflineModelSnap is the last offline-eligible admit of one model for
// one key: its class and the rates it carried.
type routedOfflineModelSnap struct {
	at    time.Time
	class string
	rates routedOfflineRates
}

type routedOfflineKeySnapshot struct {
	at        time.Time
	remaining *int64
	// sealed is the prepaid credit of this key's holds sealed since the
	// key's last prepaid admit answer; cum its monotonic total.
	sealed, cum int64
	// models holds the last offline-eligible admit of each model for this
	// key: eligibility is per (account, key, model).
	models map[string]routedOfflineModelSnap
}

type routedOfflineSnapshot struct {
	at time.Time
	// version is the coordinator's offline_admit_version (0 before v2).
	version int
	// lateAdmitMaxCredits is the coordinator's per-hold late-admit cap (v2).
	lateAdmitMaxCredits int64

	// Prepaid class: zero prepaidAt means no prepaid snapshot.
	prepaidAt        time.Time
	prepaidAvailable int64

	// Unlimited class (v2): zero unlimitedAt means none.
	unlimitedAt        time.Time
	unlimitedUnits     int64
	unlimitedWeightPPM int64
	unlimitedAgents    int

	// Pass class (v3): zero passAt means none.
	passAt              time.Time
	passUnits           int64
	passInputWeightPPM  int64
	passCachedWeightPPM int64
	passMaxSlots        int
	passRPM             int
	passTier            string

	// Free access class (v2): zero freeAt means none.
	freeAt        time.Time
	freeRemaining int64

	// sealed* is what holds sealed since the class snapshot's request was
	// sent spent (a snapshot may predate their late admit); cum* the
	// monotonic totals the next answer's mark is taken from.
	sealedPrepaid, sealedUnlimited, sealedFree, sealedPass int64
	cumPrepaid, cumUnlimited, cumFree, cumPass             int64
	// applied is the send sequence of the newest answer applied.
	applied uint64

	keys map[string]*routedOfflineKeySnapshot
}

type routedOfflineRates struct {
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

// Bounds of the ambiguous-admit blocks, which scans never drop: they outlive
// the longest id-less dedupe window (3600 s); past the cap the oldest goes.
const (
	routedOfflineAmbiguousTTL = time.Hour + 5*time.Minute
	routedOfflineAmbiguousMax = 65536
)

type routedOfflineHold struct {
	accountID string
	requestID string
	// bound is the credit exposure of a prepaid hold (0 for the zero-bound
	// classes).
	bound int64
	// class and units: an Unlimited hold's worst-case fair-use units, or 1
	// for a free access hold.
	class  string
	units  int64
	source string
	// pending is set from the reservation until the journal write returns;
	// a scan never drops a pending hold.
	pending bool
	// keyID is the request's API key (prepaid seals also spend its budget).
	keyID string
	// gen is the state generation when the hold's record was known durable
	// (own write) or found by a scan. A scan that began at generation g
	// drops only holds with gen <= g that it did not find.
	gen uint64
}

type routedOfflineUnitKey struct {
	accountID string
	class     string
}

// routedOfflineAdmitState is the per-process offline admit state. Its zero
// value is ready to use.
type routedOfflineAdmitState struct {
	mu        sync.Mutex
	snapshots map[string]*routedOfflineSnapshot
	holds     map[string]routedOfflineHold
	byAccount map[string]int64
	openCount map[string]int
	// units sums the units of the zero-bound class holds per (account,
	// class); classTotal per class over this process.
	units      map[routedOfflineUnitKey]int64
	classTotal map[string]int64
	// holdRequests counts holds per (account, request id), so the duplicate
	// request check is O(1) at any number of holds.
	holdRequests map[routedOfflineRequestKey]int
	total        int64
	// tiers are the coordinator's long-context prefill tiers from the last
	// v2 snapshot that carried them (tiersAt zero: unknown).
	tiers   []routedOfflineTier
	tiersAt time.Time
	// freeGlobal is the global daily free requests left at freeGlobalAt.
	freeGlobal   int64
	freeGlobalAt time.Time
	// freeGlobalSealed counts free holds sealed since freeGlobalAt.
	freeGlobalSealed, freeGlobalCum int64
	sendSeq                         uint64
	answeredAt                      time.Time // the last admit the coordinator answered
	// requests indexes the (account, request id) of every offline admit
	// record known in a journal, sealed or not, per journal source, so one
	// request id is never admitted offline twice.
	requests map[string]map[routedOfflineRequestKey]uint64
	// ambiguous blocks request ids whose first admit was cancelled as
	// ambiguous, by when they were marked, whatever the journal holds.
	ambiguous map[routedOfflineRequestKey]time.Time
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
	// drain reports the last replay pass (metrics).
	drain routedOfflineDrainStats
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

// clearOnRefusal applies a definite coordinator refusal (4xx) to the offline
// snapshots: an Unlimited pacing refusal drops only the Unlimited class (the
// plan is busy, the account's prepaid and free snapshots stay true), a free
// access refusal drops only the free class (and, at the global limit, every
// account's free headroom); any other refusal drops the account.
func (st *routedOfflineAdmitState) clearOnRefusal(accountID, code string, now time.Time, m *routedOfflineSealMark) {
	st.mu.Lock()
	defer st.mu.Unlock()
	snap := st.snapshots[accountID]
	if snap != nil && m != nil {
		// Always applied (clearing is safe); older answers stay out.
		snap.applied = max(snap.applied, m.seq)
	}
	switch code {
	case "plan_slots_busy", "plan_slow_lane_paced":
		if snap != nil {
			snap.unlimitedAt = time.Time{}
		}
	case "pass_slots_busy", "pass_slow_lane_paced", "pass_period_cap_reached", "pass_rolling_cap_reached":
		if snap != nil {
			snap.passAt = time.Time{}
		}
	case "free_access_requires_subscription":
		if snap != nil {
			snap.freeAt = time.Time{}
		}
	case "free_access_daily_limit", "free_access_global_limit":
		if snap != nil {
			snap.freeAt = time.Time{}
		}
		if code == "free_access_global_limit" {
			st.freeGlobal, st.freeGlobalAt = 0, now
		}
	default:
		// The object stays: its seal totals must outlive the refusal.
		if snap != nil {
			snap.prepaidAt, snap.unlimitedAt, snap.freeAt, snap.passAt = time.Time{}, time.Time{}, time.Time{}, time.Time{}
			for _, ks := range snap.keys {
				ks.models, ks.remaining = make(map[string]routedOfflineModelSnap), nil
			}
		}
	}
}

// generation is the current state generation; a recovery pass reads it
// before it scans the journal.
func (st *routedOfflineAdmitState) generation() uint64 {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.gen
}

// routedOfflineRecordHold is the exposure an unsealed offline record counts
// for, and whether it counts at all.
func routedOfflineRecordHold(rec journal.Record, source string, gen uint64) (routedOfflineHold, bool) {
	h := routedOfflineHold{accountID: rec.AccountID, requestID: rec.RequestID, source: source, gen: gen}
	var body struct {
		KeyID string `json:"key_id"`
	}
	if json.Unmarshal(rec.RoutedLateAdmitBody, &body) == nil {
		h.keyID = body.KeyID
	}
	switch rec.RoutedOfflineClass {
	case routedOfflineClassUnlimited, routedOfflineClassFreeAccess, routedOfflineClassPass:
		h.class, h.units = rec.RoutedOfflineClass, max(rec.RoutedOfflineUnits, 1)
		return h, true
	case routedOfflineClassPrepaid:
		h.bound = rec.RoutedBoundCredits
		return h, h.bound > 0
	}
	// An unknown class (a newer build's record) still counts its credits.
	h.bound = max(rec.RoutedBoundCredits, 0)
	return h, h.bound > 0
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
			st.noteSealedLocked(h)
			st.removeHoldLocked(id)
		}
	}
	for id, rec := range unsealed {
		if _, ok := st.holds[id]; ok {
			continue
		}
		if h, ok := routedOfflineRecordHold(rec, source, scanGen); ok {
			st.addHoldLocked(id, h)
		}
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

// markRequestKnown records that (accountID, requestID) must never be admitted
// offline by this process: its first admit was cancelled as ambiguous. The
// ambiguous set keeps it whatever a scan finds; a written cancel carries it
// past a restart (Scan's RoutedOfflineAdmitKeys).
func (st *routedOfflineAdmitState) markRequestKnown(accountID, requestID string) {
	if accountID == "" || requestID == "" {
		return
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.requests == nil {
		st.requests = make(map[string]map[routedOfflineRequestKey]uint64)
		st.scannedAt = make(map[string]time.Time)
	}
	set := st.requests[routedOfflineSelfSource]
	if set == nil {
		set = make(map[routedOfflineRequestKey]uint64)
		st.requests[routedOfflineSelfSource] = set
	}
	st.gen++
	k := routedOfflineRequestKey{accountID: accountID, requestID: requestID}
	set[k] = st.gen
	now := time.Now()
	if st.ambiguous == nil {
		st.ambiguous = make(map[routedOfflineRequestKey]time.Time)
	}
	if _, ok := st.ambiguous[k]; !ok && len(st.ambiguous) >= routedOfflineAmbiguousMax {
		st.pruneAmbiguousLocked(now)
	}
	st.ambiguous[k] = now
}

// noteSealedLocked charges a sealed hold to the current snapshots of its
// account (and key), whenever it was admitted.
func (st *routedOfflineAdmitState) noteSealedLocked(h routedOfflineHold) {
	if h.class == routedOfflineClassFreeAccess {
		st.freeGlobalSealed += h.units
		st.freeGlobalCum += h.units
	}
	snap := st.snapshots[h.accountID]
	if snap == nil {
		return
	}
	switch h.class {
	case routedOfflineClassUnlimited:
		snap.sealedUnlimited += h.units
		snap.cumUnlimited += h.units
	case routedOfflineClassPass:
		snap.sealedPass += h.units
		snap.cumPass += h.units
	case routedOfflineClassFreeAccess:
		snap.sealedFree += h.units
		snap.cumFree += h.units
	default:
		snap.sealedPrepaid += h.bound
		snap.cumPrepaid += h.bound
		if ks := snap.keys[h.keyID]; ks != nil {
			ks.sealed += h.bound
			ks.cum += h.bound
		}
	}
}

// releaseSealedHold drops a hold whose record this process sealed or
// quarantined, charging it to its snapshots first.
func (st *routedOfflineAdmitState) releaseSealedHold(holdID string) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if h, ok := st.holds[holdID]; ok {
		st.noteSealedLocked(h)
		st.removeHoldLocked(holdID)
	}
}

// routedOfflineSealMark is the seal totals when an admit request is sent.
type routedOfflineSealMark struct {
	snap                           *routedOfflineSnapshot
	ks                             *routedOfflineKeySnapshot
	prepaid, unlimited, free, pass int64
	key, freeGlobal                int64
	seq                            uint64
	open                           bool
}

// staleLocked reports an answer that must not change the account's snapshot:
// a newer answer was applied, or seals in its flight cannot be accounted
// for (the snapshot or key it saw was replaced, or it saw none while the
// account had open holds).
func (st *routedOfflineAdmitState) staleLocked(m *routedOfflineSealMark, accountID, keyID string) bool {
	if m == nil {
		return false
	}
	snap := st.snapshots[accountID]
	var ks *routedOfflineKeySnapshot
	if snap != nil {
		if m.seq < snap.applied {
			return true
		}
		ks = snap.keys[keyID]
	}
	return snap != m.snap || (m.ks != nil && ks != m.ks) || ((m.snap == nil || m.ks == nil) && m.open)
}

func markOr(m *routedOfflineSealMark) routedOfflineSealMark {
	if m == nil {
		return routedOfflineSealMark{}
	}
	return *m
}

func (st *routedOfflineAdmitState) sealMark(accountID, keyID string) routedOfflineSealMark {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.sendSeq++
	m := routedOfflineSealMark{freeGlobal: st.freeGlobalCum, seq: st.sendSeq, open: st.openCount[accountID] > 0}
	if snap := st.snapshots[accountID]; snap != nil {
		m.snap, m.prepaid, m.unlimited, m.free, m.pass = snap, snap.cumPrepaid, snap.cumUnlimited, snap.cumFree, snap.cumPass
		if ks := snap.keys[keyID]; ks != nil {
			m.ks, m.key = ks, ks.cum
		}
	}
	return m
}

// pruneAmbiguousLocked drops expired blocks and, if still full, the oldest
// sixteenth, so a full map is walked once per routedOfflineAmbiguousMax/16
// new blocks.
func (st *routedOfflineAdmitState) pruneAmbiguousLocked(now time.Time) {
	times := make([]time.Time, 0, len(st.ambiguous))
	for k, at := range st.ambiguous {
		if now.Sub(at) > routedOfflineAmbiguousTTL {
			delete(st.ambiguous, k)
		} else {
			times = append(times, at)
		}
	}
	if len(st.ambiguous) < routedOfflineAmbiguousMax {
		return
	}
	sort.Slice(times, func(i, j int) bool { return times[i].Before(times[j]) })
	cutoff := times[len(times)/16]
	for k, at := range st.ambiguous {
		if !at.After(cutoff) {
			delete(st.ambiguous, k)
		}
	}
}

func (st *routedOfflineAdmitState) knownRequestLocked(accountID, requestID string) bool {
	k := routedOfflineRequestKey{accountID: accountID, requestID: requestID}
	if st.holdRequests[k] > 0 {
		return true
	}
	if at, ok := st.ambiguous[k]; ok && time.Since(at) <= routedOfflineAmbiguousTTL {
		return true
	}
	for _, set := range st.requests {
		if _, ok := set[k]; ok {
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
		st.units = make(map[routedOfflineUnitKey]int64)
		st.classTotal = make(map[string]int64)
		st.holdRequests = make(map[routedOfflineRequestKey]int)
	}
	st.holds[holdID] = h
	if h.bound > 0 {
		st.byAccount[h.accountID] += h.bound
		st.total += h.bound
	}
	if h.class != routedOfflineClassPrepaid {
		st.units[routedOfflineUnitKey{h.accountID, h.class}] += h.units
		st.classTotal[h.class] += h.units
	}
	st.openCount[h.accountID]++
	st.holdRequests[routedOfflineRequestKey{h.accountID, h.requestID}]++
}

func (st *routedOfflineAdmitState) removeHoldLocked(holdID string) {
	h, ok := st.holds[holdID]
	if !ok {
		return
	}
	delete(st.holds, holdID)
	delete(st.backoff, holdID)
	if h.bound > 0 {
		st.total -= h.bound
		if left := st.byAccount[h.accountID] - h.bound; left > 0 {
			st.byAccount[h.accountID] = left
		} else {
			delete(st.byAccount, h.accountID)
		}
	}
	if h.class != routedOfflineClassPrepaid {
		uk := routedOfflineUnitKey{h.accountID, h.class}
		if left := st.units[uk] - h.units; left > 0 {
			st.units[uk] = left
		} else {
			delete(st.units, uk)
		}
		if left := st.classTotal[h.class] - h.units; left > 0 {
			st.classTotal[h.class] = left
		} else {
			delete(st.classTotal, h.class)
		}
	}
	if n := st.openCount[h.accountID] - 1; n > 0 {
		st.openCount[h.accountID] = n
	} else {
		delete(st.openCount, h.accountID)
	}
	rk := routedOfflineRequestKey{h.accountID, h.requestID}
	if n := st.holdRequests[rk] - 1; n > 0 {
		st.holdRequests[rk] = n
	} else {
		delete(st.holdRequests, rk)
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

func (st *routedOfflineAdmitState) accountUnits(accountID, class string) int64 {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.units[routedOfflineUnitKey{accountID, class}]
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

// routedOfflineAdmitHoldID is the hold id a routed admit sends: always a
// fresh gateway id, so a late admit of the same request reuses it and a
// first admit that timed out (or failed with a 5xx) after the coordinator
// committed it can be cancelled by id instead of being reaped at its bound
// hours later. "" only if no random id could be drawn (the coordinator then
// generates one).
func (s *Server) routedOfflineAdmitHoldID() string {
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
// every declared free SKU, SPEC-005 §2.1a): never admitted offline as a paid
// (prepaid or Unlimited) request; the free access model is admitted only in
// the free_access class.
func routedOfflineFreeSKU(model, normalized string) bool {
	for _, id := range []string{model, normalized} {
		if strings.HasSuffix(strings.ToLower(strings.TrimSpace(id)), "-free") {
			return true
		}
	}
	return isDeclaredFreeVideoSKU(model)
}

// routedOfflineAdmitClass is the offline class an admit answer is eligible
// for, and whether it is eligible at all.
func routedOfflineAdmitClass(req routedBillingAdmitRequest, resp routedBillingAdmitResponse) (string, bool) {
	if !resp.OfflineEligible || strings.TrimSpace(resp.Funding) != "prepaid" || req.Model == "" {
		return "", false
	}
	v2 := resp.OfflineAdmitVersion >= routedOfflineAdmitV2
	v3 := resp.OfflineAdmitVersion >= routedOfflineAdmitV3
	switch {
	case resp.FreeAccessApplied:
		return routedOfflineClassFreeAccess, v2 && req.FreeAccess && resp.BoundCredits == 0 &&
			resp.FreeAccessRemainingRequests > 0 && resp.FreeAccessGlobalRemaining > 0
	case req.FreeAccess:
		return "", false
	case resp.UnlimitedApplied:
		return routedOfflineClassUnlimited, v2 && resp.UnlimitedLane == unlimitedLaneFast &&
			resp.UnlimitedOfflineUnits > 0 && resp.UnlimitedInputWeightPPM >= 0 &&
			!routedOfflineFreeSKU(req.Model, resp.NormalizedModel)
	case resp.PassApplied:
		return routedOfflineClassPass, v3 && resp.BoundCredits == 0 &&
			resp.PassOfflineUnits > 0 && resp.PassInputWeightPPM >= 0 &&
			resp.PassCachedWeightPPM >= 0 && resp.PassMaxConcurrentSlots > 0 &&
			!routedOfflineFreeSKU(req.Model, resp.NormalizedModel)
	}
	return routedOfflineClassPrepaid, !routedOfflineFreeSKU(req.Model, resp.NormalizedModel) &&
		(v2 || !resp.WholesaleApplied) && resp.PrepaidAvailableCredits > 0 &&
		resp.PromptRatePerMtok > 0 && resp.CompletionRateMtok > 0 && resp.GlobalMultiplierPPM > 0
}

// observeRoutedAdmitForOffline keeps the account's offline snapshot from an
// admit answer. A definite refusal (4xx) drops the account's snapshot; an
// admit that is not offline-eligible drops its class's snapshot and the
// (key, model) entry.
func (s *Server) observeRoutedAdmitForOffline(req routedBillingAdmitRequest, resp routedBillingAdmitResponse, err *routedBillingHTTPError) {
	s.observeRoutedAdmitForOfflineSince(req, resp, err, nil)
}

// clearPassSnapshotMatching clears the account-wide Pass offline snapshot and
// every cached Pass entry across all keys that matches model or normalizedModel
// (alias-safe), so a non-Pass live admit (such as PAYG fallback or post-revoke
// prepaid) on any key or alias immediately stops offline Pass admission.
func clearPassSnapshotMatching(snap *routedOfflineSnapshot, model, normalizedModel string) {
	if snap == nil {
		return
	}
	matched := false
	for _, ks := range snap.keys {
		for m, entry := range ks.models {
			if entry.class != routedOfflineClassPass {
				continue
			}
			if m == model || (normalizedModel != "" && entry.rates.normalizedModel == normalizedModel) {
				delete(ks.models, m)
				matched = true
			}
		}
	}
	if matched {
		snap.passAt = time.Time{}
	}
}

// observeRoutedAdmitForOfflineSince keeps the seals noted after mark.
func (s *Server) observeRoutedAdmitForOfflineSince(req routedBillingAdmitRequest, resp routedBillingAdmitResponse, err *routedBillingHTTPError, mark *routedOfflineSealMark) {
	since := func(cum, at int64, same bool) int64 {
		switch {
		case mark == nil:
			return 0
		case same:
			return max(cum-at, 0)
		}
		return cum
	}
	cfg := s.offlineAdmitConfig()
	st := &s.offlineAdmit
	if cfg.Enabled && !routedOfflineTrigger(err) {
		st.mu.Lock()
		st.answeredAt = s.now()
		st.mu.Unlock()
	}
	if req.AccountID == "" || !cfg.Enabled {
		return
	}
	if err == nil && isPaygOverflowAdmit(resp) {
		// A PAYG overflow answer never feeds the offline snapshot (offline
		// admission must never learn a covered model as a prepaid one), but
		// it spends prepaid balance the snapshot does not know about: stop
		// prepaid offline admission until a fresh eligible answer. The
		// Unlimited and free classes are unchanged.
		st.mu.Lock()
		if snap := st.snapshots[req.AccountID]; snap != nil {
			if mark != nil {
				snap.applied = max(snap.applied, mark.seq)
			}
			snap.prepaidAt = time.Time{}
		}
		st.mu.Unlock()
		return
	}
	if err != nil {
		if err.RawStatus >= 400 && err.RawStatus < 500 {
			st.clearOnRefusal(req.AccountID, err.RawCode, s.now(), mark)
		}
		if err.OverflowDeclined {
			// The busy refusal stands for a balance or key-budget refusal of
			// the PAYG overflow: stop prepaid offline admission as a balance
			// refusal would.
			st.mu.Lock()
			if snap := st.snapshots[req.AccountID]; snap != nil {
				if mark != nil {
					snap.applied = max(snap.applied, mark.seq)
				}
				snap.prepaidAt = time.Time{}
			}
			st.mu.Unlock()
		}
		return
	}
	now := s.now()
	class, eligible := routedOfflineAdmitClass(req, resp)
	st.mu.Lock()
	defer st.mu.Unlock()
	if eligible && st.staleLocked(mark, req.AccountID, req.KeyID) {
		return
	}
	if !eligible {
		if resp.FreeAccessApplied && resp.FreeAccessTier == "" {
			// Legacy single-model mode only: the answer withholds the counts
			// left (the account's or the global), so stop admitting free
			// requests offline on any account until an eligible free answer
			// reports them again. Multi-model responses (FreeAccessTier != "")
			// never poison the legacy single-model global budget.
			st.freeGlobal, st.freeGlobalAt = 0, now
		}
		snap := st.snapshots[req.AccountID]
		if snap == nil {
			return
		}
		if mark != nil {
			snap.applied = max(snap.applied, mark.seq)
		}
		switch {
		case resp.FreeAccessApplied || req.FreeAccess:
			snap.freeAt = time.Time{}
		case resp.UnlimitedApplied:
			snap.unlimitedAt = time.Time{}
		case resp.PassApplied:
			snap.passAt = time.Time{}
		default:
			snap.prepaidAt = time.Time{}
		}
		if !resp.PassApplied && !resp.FreeAccessApplied && !req.FreeAccess {
			clearPassSnapshotMatching(snap, req.Model, resp.NormalizedModel)
		}
		if ks := snap.keys[req.KeyID]; ks != nil {
			delete(ks.models, req.Model)
		}
		return
	}
	if resp.OfflineAdmitVersion >= routedOfflineAdmitV2 && resp.LongContextPrefillTiers != nil {
		st.tiers = append(st.tiers[:0], (*resp.LongContextPrefillTiers)...)
		st.tiersAt = now
	}
	if class == routedOfflineClassFreeAccess {
		st.freeGlobal, st.freeGlobalAt = resp.FreeAccessGlobalRemaining, now
		st.freeGlobalSealed = since(st.freeGlobalCum, markOr(mark).freeGlobal, true)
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
	if mark != nil {
		snap.applied = mark.seq
	}
	snap.version = resp.OfflineAdmitVersion
	if snap.version < routedOfflineAdmitV3 {
		// Coordinator rollback (v3 -> v2): drop any cached Pass snapshot so
		// the gateway never mints offline_class="pass" records against a v2
		// coordinator.
		snap.passAt = time.Time{}
	}
	snap.lateAdmitMaxCredits = resp.LateAdmitMaxCredits
	switch class {
	case routedOfflineClassUnlimited:
		snap.unlimitedAt = now
		snap.sealedUnlimited = since(snap.cumUnlimited, markOr(mark).unlimited, markOr(mark).snap == snap)
		snap.unlimitedUnits = resp.UnlimitedOfflineUnits
		snap.unlimitedWeightPPM = resp.UnlimitedInputWeightPPM
		snap.unlimitedAgents = resp.UnlimitedAgents
	case routedOfflineClassPass:
		snap.passAt = now
		snap.sealedPass = since(snap.cumPass, markOr(mark).pass, markOr(mark).snap == snap)
		snap.passUnits = resp.PassOfflineUnits
		snap.passInputWeightPPM = resp.PassInputWeightPPM
		snap.passCachedWeightPPM = resp.PassCachedWeightPPM
		snap.passMaxSlots = resp.PassMaxConcurrentSlots
		snap.passRPM = resp.PassRPM
		snap.passTier = resp.PassTier
	case routedOfflineClassFreeAccess:
		snap.freeAt = now
		snap.sealedFree = since(snap.cumFree, markOr(mark).free, markOr(mark).snap == snap)
		snap.freeRemaining = resp.FreeAccessRemainingRequests
	default:
		snap.prepaidAt = now
		snap.sealedPrepaid = since(snap.cumPrepaid, markOr(mark).prepaid, markOr(mark).snap == snap)
		snap.prepaidAvailable = resp.PrepaidAvailableCredits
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
		ks = &routedOfflineKeySnapshot{models: make(map[string]routedOfflineModelSnap)}
		snap.keys[req.KeyID] = ks
	}
	ks.at = now
	if class == routedOfflineClassPrepaid {
		// Only a prepaid admit reports the key's remaining budget; the
		// zero-bound classes draw nothing on it.
		ks.remaining = nil
		ks.sealed = since(ks.cum, markOr(mark).key, markOr(mark).ks == ks)
		if resp.KeyRemainingCredits != nil {
			ks.remaining = ptrInt64(max(*resp.KeyRemainingCredits, 0))
		}
	}
	if _, ok := ks.models[req.Model]; !ok && len(ks.models) >= routedOfflineMaxModelsPerKey {
		for m, e := range ks.models {
			if now.Sub(e.at) > maxAge {
				delete(ks.models, m)
			}
		}
		if len(ks.models) >= routedOfflineMaxModelsPerKey {
			return
		}
	}
	if class != routedOfflineClassPass {
		clearPassSnapshotMatching(snap, req.Model, resp.NormalizedModel)
	}
	ks.models[req.Model] = routedOfflineModelSnap{at: now, class: class, rates: routedOfflineRates{
		normalizedModel: resp.NormalizedModel,
		prompt:          resp.PromptRatePerMtok,
		cacheHit:        resp.PromptCacheHitRatePerMtok,
		completion:      resp.CompletionRateMtok,
		multiplierPPM:   resp.GlobalMultiplierPPM,
	}}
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

// routedOfflinePrefillMultiplierPPM is the prompt-rate multiplier an
// offline bound uses for a prompt bound of maxPrompt tokens: the largest
// multiplier of every tier the coordinator could apply to any prompt up to
// maxPrompt (tiers need not grow with size), and 1x below the first tier.
func routedOfflinePrefillMultiplierPPM(tiers []routedOfflineTier, maxPrompt int64) int64 {
	mult := int64(1_000_000)
	for _, t := range tiers {
		if t.MinPromptTokens > 0 && maxPrompt >= t.MinPromptTokens && t.PromptMultiplierPPM > mult {
			mult = t.PromptMultiplierPPM
		}
	}
	return mult
}

// routedOfflineScaleRate scales a per-Mtok rate by multiplierPPM, rounding
// half to even as the coordinator does (ApplyLongContextPrefillTier).
func routedOfflineScaleRate(rate, multiplierPPM int64) (int64, bool) {
	if multiplierPPM == 1_000_000 {
		return rate, true
	}
	n := new(big.Int).Mul(big.NewInt(rate), big.NewInt(multiplierPPM))
	d := big.NewInt(1_000_000)
	q, r := new(big.Int).QuoRem(n, d, new(big.Int))
	r2 := new(big.Int).Mul(r, big.NewInt(2))
	if c := r2.Cmp(d); c > 0 || (c == 0 && q.Bit(0) == 1) {
		q.Add(q, big.NewInt(1))
	}
	if !q.IsInt64() {
		return 0, false
	}
	return q.Int64(), true
}

// routedOfflineUnlimitedUnits is a request's worst-case fair-use units: its
// whole output bound plus its whole prompt bound at the uncached weight,
// rounded up (no cache discount).
func routedOfflineUnlimitedUnits(maxPrompt, maxOutput, weightPPM int64) (int64, bool) {
	n := new(big.Int).Mul(big.NewInt(max(maxPrompt, 0)), big.NewInt(max(weightPPM, 0)))
	n.Add(n, big.NewInt(999_999))
	n.Quo(n, big.NewInt(1_000_000))
	n.Add(n, big.NewInt(max(maxOutput, 0)))
	if !n.IsInt64() {
		return 0, false
	}
	return n.Int64(), true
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
	// PAYG overflow is an online coordinator decision only.
	req.UnlimitedOverflow, req.UnlimitedSlotsFull = false, false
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
	case req.CacheWrite:
		// Prompt-cache writes price above the input rate the offline
		// bound reserves at, and late admit refuses them. The handler
		// drops the breakpoints and clears the flag first; this guards
		// any caller that does not.
		return refuse("cache_write")
	case req.AccountID == "" || req.RequestID == "" || req.Model == "":
		return refuse("invalid_request")
	case !routedHoldIDPattern.MatchString(req.HoldID):
		return refuse("no_hold_id")
	case !req.FreeAccess && routedOfflineFreeSKU(req.Model, ""):
		return refuse("free_sku")
	case req.MaxPromptTokensBound < 0 || req.MaxOutputTokensBound <= 0:
		return refuse("bound_invalid")
	}
	if _, discard := s.journal.(discardSettlementJournal); discard || s.journal == nil {
		return refuse("journal_unavailable")
	}
	if !s.routedOfflineJournalHasRoom() {
		return refuse("journal_full")
	}
	now := s.now()
	maxAge := time.Duration(cfg.SnapshotMaxAgeSeconds) * time.Second
	stale := func(at time.Time) bool {
		return at.IsZero() || now.Sub(at) > maxAge || now.Before(at.Add(-time.Minute))
	}

	passEntitled := s.passEntitledFor(req.AccountID, req.Model)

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
	entry, ok := keySnap.models[req.Model]
	if !ok {
		return refuseLocked("model_not_eligible")
	} else if stale(entry.at) {
		return refuseLocked("stale_snapshot")
	}
	if req.FreeAccess != (entry.class == routedOfflineClassFreeAccess) ||
		(req.offlineNoUnlimited && entry.class == routedOfflineClassUnlimited) ||
		(req.offlineNoPass && entry.class == routedOfflineClassPass) {
		return refuseLocked("model_not_eligible")
	}
	if entry.class != routedOfflineClassFreeAccess && routedOfflineFreeSKU(req.Model, entry.rates.normalizedModel) {
		return refuseLocked("free_sku")
	}
	rates := entry.rates
	hold := routedOfflineHold{accountID: req.AccountID, requestID: req.RequestID, class: entry.class, source: routedOfflineSelfSource, pending: true, keyID: req.KeyID}
	var capCredits int64
	switch entry.class {
	case routedOfflineClassPrepaid:
		if stale(snap.prepaidAt) {
			return refuseLocked("stale_snapshot")
		}
		mult := int64(1_000_000)
		if snap.version >= routedOfflineAdmitV2 && !stale(st.tiersAt) {
			mult = routedOfflinePrefillMultiplierPPM(st.tiers, req.MaxPromptTokensBound)
		} else if req.MaxPromptTokensBound >= cfg.MaxPromptTokensBound {
			// No tiers from the coordinator: keep long prompts out, as the
			// coordinator may price them higher than the gateway can.
			return refuseLocked("long_context")
		}
		promptRate, ok1 := routedOfflineScaleRate(rates.prompt, mult)
		cacheRate, ok2 := routedOfflineScaleRate(rates.cacheHit, mult)
		if !ok1 || !ok2 {
			return refuseLocked("bound_invalid")
		}
		// The gateway's own worst-case estimate, counted against the cap:
		// the rates of the last live admit (member rates included), the full
		// prompt and output bounds at the highest prefill tier that could
		// apply, no cache discount, ceiling rounding. The coordinator prices
		// the close again within it.
		priced := routedBillingAdmitResponse{
			PromptRatePerMtok:         promptRate,
			PromptCacheHitRatePerMtok: min(cacheRate, promptRate),
			CompletionRateMtok:        rates.completion,
			GlobalMultiplierPPM:       rates.multiplierPPM,
		}
		hold.bound = estimateRoutedGrossCredits(priced, req.MaxPromptTokensBound, 0, req.MaxOutputTokensBound, false, false, req.MaxPromptTokensBound, req.MaxOutputTokensBound)
		if hold.bound <= 0 {
			return refuseLocked("bound_invalid")
		}
		if snap.version >= routedOfflineAdmitV2 && snap.lateAdmitMaxCredits > 0 && hold.bound > snap.lateAdmitMaxCredits {
			// The coordinator would clamp the hold to its cap and never
			// charge past it.
			return refuseLocked("over_hold_cap")
		}
		capCredits = routedOfflineCap(cfg.MaxCreditsPerAccount, cfg.BalancePercent, snap.prepaidAvailable, keySnap.remaining)
		exposure := st.byAccount[req.AccountID] + hold.bound
		if exposure+snap.sealedPrepaid > routedOfflineCap(cfg.MaxCreditsPerAccount, cfg.BalancePercent, snap.prepaidAvailable, nil) ||
			(keySnap.remaining != nil && exposure+keySnap.sealed > *keySnap.remaining) {
			return refuseLocked("over_cap")
		}
	case routedOfflineClassUnlimited:
		if stale(snap.unlimitedAt) {
			return refuseLocked("stale_snapshot")
		}
		units, ok := routedOfflineUnlimitedUnits(req.MaxPromptTokensBound, req.MaxOutputTokensBound, snap.unlimitedWeightPPM)
		if !ok || units <= 0 {
			return refuseLocked("bound_invalid")
		}
		if left := snap.unlimitedUnits - snap.sealedUnlimited - st.units[routedOfflineUnitKey{req.AccountID, routedOfflineClassUnlimited}]; units > left {
			return refuseLocked("over_fair_use")
		}
		hold.units, capCredits = units, snap.unlimitedUnits
	case routedOfflineClassPass:
		if snap.version < routedOfflineAdmitV3 {
			return refuseLocked("model_not_eligible")
		}
		if stale(snap.passAt) {
			return refuseLocked("stale_snapshot")
		}
		if !passEntitled {
			return refuseLocked("pass_not_entitled")
		}
		if snap.passMaxSlots <= 0 {
			return refuseLocked("model_not_eligible")
		}
		weightPPM := max(snap.passInputWeightPPM, snap.passCachedWeightPPM)
		units, ok := routedOfflineUnlimitedUnits(req.MaxPromptTokensBound, req.MaxOutputTokensBound, weightPPM)
		if !ok || units <= 0 {
			return refuseLocked("bound_invalid")
		}
		// Saturating check against int64 underflow on sealed/open sums.
		used := st.units[routedOfflineUnitKey{req.AccountID, routedOfflineClassPass}]
		left := snap.passUnits - snap.sealedPass
		if snap.sealedPass >= snap.passUnits || used >= left || units > left-used {
			return refuseLocked("over_fair_use")
		}
		hold.units, capCredits = units, snap.passUnits
	case routedOfflineClassFreeAccess:
		// Per process, like every outage cap: each gateway colour admits
		// within its own snapshot, so together they may serve up to one
		// colour's share past the account or global limit. The
		// coordinator's late admit never records a request past either
		// limit (late_admit_not_eligible, sealed here uncharged), so the
		// day's counts stay within them (SPEC-005 §2.1d item 6; a free
		// request charges nothing).
		if stale(snap.freeAt) || stale(st.freeGlobalAt) {
			return refuseLocked("stale_snapshot")
		}
		if st.units[routedOfflineUnitKey{req.AccountID, routedOfflineClassFreeAccess}]+snap.sealedFree+1 > snap.freeRemaining ||
			st.classTotal[routedOfflineClassFreeAccess]+st.freeGlobalSealed+1 > st.freeGlobal {
			return refuseLocked("free_limit")
		}
		hold.units, capCredits = 1, snap.freeRemaining
	default:
		return refuseLocked("model_not_eligible")
	}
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
	agents := snap.unlimitedAgents
	passMaxSlots := snap.passMaxSlots
	passRPM := snap.passRPM
	passTier := snap.passTier
	// Reserve the exposure before the journal write so two concurrent
	// requests can never both fit into the same headroom.
	st.addHoldLocked(req.HoldID, hold)
	st.mu.Unlock()

	var passSlotRelease func()
	if hold.class == routedOfflineClassPass {
		var slotOK bool
		passSlotRelease, slotOK = s.passSlots.tryAcquire(req.AccountID, passMaxSlots)
		if !slotOK {
			st.releaseHold(req.HoldID)
			return refuse("pass_slots_busy")
		}
	}

	admittedAt := now.UTC()
	lateClass := hold.class
	body, err := json.Marshal(routedLateAdmitRequest{
		routedBillingAdmitRequest: req,
		OfflineBoundCredits:       hold.bound,
		OfflineAdmittedAt:         admittedAt.Format(time.RFC3339),
		OfflineClass:              lateClass,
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
			RoutedBoundCredits:  hold.bound,
			RoutedModel:         req.Model,
			RoutedFunding:       "prepaid",
			RoutedDay:           req.Day,
			RoutedLateAdmitBody: body,
			RoutedOfflineClass:  hold.class,
			RoutedOfflineUnits:  hold.units,
		})
	}
	if err != nil {
		if passSlotRelease != nil {
			passSlotRelease()
		}
		st.releaseHold(req.HoldID)
		st.countOutcome("refused_journal_write_failed")
		slog.Error("routed offline admit journal write failed; refusing the request",
			"account_id", req.AccountID, "request_id", req.RequestID, "hold_id", req.HoldID, "error", err)
		return routedBillingAdmitResponse{}, false
	}
	st.confirmHold(req.HoldID)
	outcome := "admitted"
	if hold.class != routedOfflineClassPrepaid {
		outcome = "admitted_" + hold.class
	}
	st.countOutcome(outcome)
	slog.Warn("routed request admitted offline; coordinator admit unavailable",
		"account_id", req.AccountID, "request_id", req.RequestID, "hold_id", req.HoldID, "class", hold.class,
		"bound_credits", hold.bound, "units", hold.units, "cap", capCredits, "admit_status", admitErr.RawStatus)
	normalized := rates.normalizedModel
	if normalized == "" {
		normalized = req.Model
	}
	out := routedBillingAdmitResponse{
		HoldID:                    req.HoldID,
		AccountID:                 req.AccountID,
		RequestID:                 req.RequestID,
		Model:                     req.Model,
		NormalizedModel:           normalized,
		Funding:                   "prepaid",
		Day:                       req.Day,
		MaxOutputTokens:           req.MaxOutputTokensBound,
		BoundCredits:              hold.bound,
		PromptRatePerMtok:         rates.prompt,
		PromptCacheHitRatePerMtok: rates.cacheHit,
		CompletionRateMtok:        rates.completion,
		GlobalMultiplierPPM:       rates.multiplierPPM,
		Offline:                   true,
	}
	switch hold.class {
	case routedOfflineClassUnlimited:
		out.UnlimitedApplied = true
		out.UnlimitedAgents = agents
		out.UnlimitedLane = unlimitedLaneFast
	case routedOfflineClassPass:
		out.PassApplied = true
		out.PassTier = passTier
		out.PassRPM = passRPM
		out.offlinePassSlotRelease = passSlotRelease
	case routedOfflineClassFreeAccess:
		out.FreeAccessApplied = true
	}
	return out, true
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
	lateAdmitOpenHold       = "open_hold"
	lateAdmitAlreadySettled = "already_settled"
	lateAdmitSeal           = "seal"
	lateAdmitRetry          = "retry"         // not counted toward the retry limit
	lateAdmitRetryLimit     = "retry_limited" // counted; quarantined at the limit
	lateAdmitUnavailable    = "unavailable"   // transport / 5xx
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
//
// zeroBoundClass marks a record of an offline admit v2 zero-bound class
// (unlimited, free_access): a 400 invalid body / invalid request for it
// (an older coordinator after a rollback, which cannot parse offline_class)
// is retried toward quarantine instead of sealed, so it is never dropped
// unrecorded.
func classifyLateAdmit(status int, body []byte, ownHoldID string, zeroBoundClass bool) lateAdmitResult {
	if status == 0 || status >= 500 || status == http.StatusTooManyRequests {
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
			if zeroBoundClass {
				res.action, res.label = lateAdmitRetryLimit, "invalid_class"
			}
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
			res.action, res.label = lateAdmitAlreadySettled, "already_settled"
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

// Offline replay pacing (router_backend.offline_admit.recovery_*). A late
// admit and its close are two coordinator write transactions; the replay
// must clear an outage backlog in minutes without starving the live admits
// and closes that share the coordinator's single SQLite writer.
const (
	defaultRoutedOfflineRecoveryBatchLimit   = 2000
	defaultRoutedOfflineRecoveryConcurrency  = 4
	defaultRoutedOfflineRecoveryMaxPerSecond = 50
	// routedOfflineSlowReplay: a late admit slower than this halves the
	// pass's replay rate (down to routedOfflineMinReplayRate).
	routedOfflineSlowReplay    = 250 * time.Millisecond
	routedOfflineMinReplayRate = 5.0
)

// routedOfflineDrainStats is the last replay pass, for metrics.
type routedOfflineDrainStats struct {
	pending     int
	replayed    int
	settled     int
	stoppedBy   string
	rateHz      float64
	passes      int64
	stoppedPass map[string]int64
}

// routedOfflineReplayPlan is one pass's replay pacing.
type routedOfflineReplayPlan struct {
	limit       int
	concurrency int
	rate        float64
}

func (s *Server) routedOfflineReplayPlan() routedOfflineReplayPlan {
	cfg := s.offlineAdmitConfig()
	p := routedOfflineReplayPlan{limit: cfg.RecoveryBatchLimit, concurrency: cfg.RecoveryConcurrency, rate: float64(cfg.RecoveryMaxPerSecond)}
	if p.limit <= 0 {
		p.limit = defaultRoutedOfflineRecoveryBatchLimit
	}
	if p.concurrency <= 0 {
		p.concurrency = defaultRoutedOfflineRecoveryConcurrency
	}
	if p.rate <= 0 {
		p.rate = defaultRoutedOfflineRecoveryMaxPerSecond
	}
	return p
}

// redriveRoutedOfflineAdmits replays the unsealed offline admit records of a
// pass after every other effect, on their own budget (recovery_batch_limit,
// recovery_concurrency, recovery_max_per_second). The first replay runs alone
// as a probe; the pass stops at the first unavailable answer (transport, 5xx,
// 429) or when too little deadline is left, and halves its rate when a late
// admit is slow. On a live (non-startup) pass a record whose last replay
// was an uncounted retry sits out a growing number of passes (1, 2, 4, ...
// up to routedOfflineBackoffMaxPasses).
//
// inFlight is the set of routed holds in flight in this process taken
// BEFORE the pass scanned the journal: such a request may have finished
// (journaling its real close) after the scan, so its paired records in this
// pass are stale and the record waits for the next pass.
func (s *Server) redriveRoutedOfflineAdmits(ctx context.Context, j SettlementJournal, unsealed []journal.Record, paired map[string][]journal.Record, inFlight map[string]struct{}, startup, peer bool, now time.Time, routedGrace time.Duration, summary *SettlementJournalRecoverySummary) {
	st := &s.offlineAdmit
	plan := s.routedOfflineReplayPlan()
	var due []journal.Record
	pending := 0
	for _, rec := range unsealed {
		if rec.Effect != journal.EffectRoutedOfflineAdmit {
			continue
		}
		pending++
		if _, wasInFlight := inFlight[rec.RoutedHoldID]; wasInFlight && !peer {
			summary.Skipped++
			continue
		}
		if !startup && !peer && (s.isRoutedHoldInFlight(rec.RoutedHoldID) || (routedGrace > 0 && now.Sub(rec.WrittenAt()) < routedGrace)) {
			summary.Skipped++
			continue
		}
		if len(due) >= plan.limit {
			continue
		}
		// Back off on live and peer passes; this process's own startup pass
		// replays everything due at once.
		if (!startup || peer) && st.backoffSkip(rec.RoutedHoldID) {
			summary.Skipped++
			continue
		}
		due = append(due, rec)
	}
	stats := routedOfflineDrainStats{pending: pending, rateHz: plan.rate}
	defer func() {
		summary.OfflinePending = pending - stats.settled
		summary.OfflineSettled += stats.settled
		st.recordDrain(stats)
	}()
	if len(due) == 0 {
		return
	}

	var (
		mu      sync.Mutex
		stopped string
		rate    = plan.rate
		wg      sync.WaitGroup
	)
	sem := make(chan struct{}, plan.concurrency)
	stop := func(reason string) {
		mu.Lock()
		if stopped == "" {
			stopped = reason
		}
		mu.Unlock()
	}
	next := time.Now()
	for i, rec := range due {
		mu.Lock()
		reason, curRate := stopped, rate
		mu.Unlock()
		if reason != "" {
			break
		}
		if ctx.Err() != nil {
			stop("deadline")
			break
		}
		if dl, ok := ctx.Deadline(); ok && time.Until(dl) < 2*routedBillingTimeout+time.Second {
			// A replay started now might be cut mid-call, which would look
			// like an outage and back the record off.
			stop("deadline")
			break
		}
		if wait := time.Until(next); wait > 0 {
			t := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				t.Stop()
				stop("deadline")
			case <-t.C:
			}
			if ctx.Err() != nil {
				break
			}
		}
		next = time.Now().Add(time.Duration(float64(time.Second) / curRate))
		acquired := false
		select {
		case sem <- struct{}{}:
			acquired = true
		case <-ctx.Done():
			stop("deadline")
		}
		if ctx.Err() != nil {
			if acquired {
				<-sem
			}
			break
		}
		mu.Lock()
		reason = stopped
		mu.Unlock()
		if reason != "" {
			<-sem
			break
		}
		wg.Add(1)
		go func(rec journal.Record) {
			defer wg.Done()
			defer func() { <-sem }()
			started := time.Now()
			result, err, signal := s.redriveRoutedOfflineAdmitEffect(ctx, j, rec, paired[rec.RoutedHoldID])
			mu.Lock()
			summary.Scanned++
			stats.replayed++
			if err == nil && result == journal.RecoveredSettled {
				stats.settled++
			}
			if signal == routedOfflineSignalUnavailable && stopped == "" {
				stopped = "coordinator_unavailable"
			}
			if time.Since(started) > routedOfflineSlowReplay && rate > routedOfflineMinReplayRate {
				rate = max(rate/2, routedOfflineMinReplayRate)
			}
			// tallyRecovery only bumps in-memory counters (and logs an
			// error); the replay's journal writes (seals, quarantines) ran
			// in redriveRoutedOfflineAdmitEffect, outside mu.
			s.tallyRecovery(j, summary, rec, result, err)
			mu.Unlock()
		}(rec)
		if i == 0 {
			// The first replay probes the coordinator alone: a coordinator
			// still down costs one late admit per pass, not one per worker.
			wg.Wait()
		}
	}
	wg.Wait()
	stats.stoppedBy, stats.rateHz = stopped, rate
}

// Replay signals: what one replay says about the coordinator.
const (
	routedOfflineSignalOK          = ""
	routedOfflineSignalUnavailable = "unavailable"
)

func (st *routedOfflineAdmitState) recordDrain(d routedOfflineDrainStats) {
	st.mu.Lock()
	defer st.mu.Unlock()
	passes, stoppedPass := st.drain.passes, st.drain.stoppedPass
	if d.replayed > 0 || d.pending > 0 {
		passes++
	}
	if d.stoppedBy != "" {
		if stoppedPass == nil {
			stoppedPass = make(map[string]int64)
		}
		stoppedPass[d.stoppedBy]++
	}
	d.passes, d.stoppedPass = passes, stoppedPass
	st.drain = d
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
//
// The third result is the replay's signal about the coordinator
// (routedOfflineSignalUnavailable when it was unreachable, answered 5xx or
// 429), which stops the pass from starting more replays.
func (s *Server) redriveRoutedOfflineAdmitEffect(ctx context.Context, j SettlementJournal, rec journal.Record, paired []journal.Record) (string, error, string) {
	key := rec.Key()
	st := &s.offlineAdmit
	if rec.RoutedHoldID == "" || len(rec.RoutedLateAdmitBody) == 0 {
		st.countReplay("malformed")
		return s.quarantineOfflineAdmit(j, rec, paired, "routed_offline_admit_malformed", 0), nil, routedOfflineSignalOK
	}
	call := s.doCoordinatorBillingJSON(ctx, http.MethodPost, routedLateAdmitPath, json.RawMessage(rec.RoutedLateAdmitBody), routedBillingTimeout, 64<<10)
	status := call.status
	if call.transportFailed {
		status = 0
	}
	res := classifyLateAdmit(status, call.body, rec.RoutedHoldID, rec.RoutedOfflineClass != routedOfflineClassPrepaid)
	st.countReplay(res.label)
	if res.action == lateAdmitUnavailable || res.action == lateAdmitRetry {
		st.backoffRetry(rec.RoutedHoldID)
	} else {
		st.backoffClear(rec.RoutedHoldID)
	}
	switch res.action {
	case lateAdmitUnavailable:
		return "", fmt.Errorf("routed late admit unavailable (status %d)", status), routedOfflineSignalUnavailable
	case lateAdmitRetry:
		slog.Warn("routed late admit not accepted yet; keeping the offline record",
			"account_id", rec.AccountID, "request_id", rec.RequestID, "hold_id", rec.RoutedHoldID, "status", status, "code", res.code)
		return journal.RecoveredRetry, nil, routedOfflineSignalOK
	case lateAdmitRetryLimit:
		return s.retryOfflineAdmit(j, rec, paired, "routed_late_admit_"+res.label, status, res.code), nil, routedOfflineSignalOK
	case lateAdmitOpenHold:
		slog.Warn("routed late admit found another open hold for the request; sealing the offline record without a close (the hold's owner or the coordinator reaper closes it)",
			"account_id", rec.AccountID, "request_id", rec.RequestID, "hold_id", rec.RoutedHoldID, "open_hold_id", res.openHoldID)
		s.sealOfflineAdmit(j, rec, paired)
		s.journalAttempts.clear(key)
		return journal.RecoveredSettled, nil, routedOfflineSignalOK
	case lateAdmitAlreadySettled:
		slog.Warn("routed late admit already settled; sealing the offline record without a duplicate charge",
			"account_id", rec.AccountID, "request_id", rec.RequestID, "hold_id", rec.RoutedHoldID, "status", status, "code", res.code)
		s.sealOfflineAdmit(j, rec, paired)
		s.journalAttempts.clear(key)
		return journal.RecoveredSettled, nil, routedOfflineSignalOK
	case lateAdmitSeal:
		slog.Warn("routed late admit refused; sealing the offline record without a charge",
			"account_id", rec.AccountID, "request_id", rec.RequestID, "hold_id", rec.RoutedHoldID, "status", status, "code", res.code)
		s.sealOfflineAdmit(j, rec, paired)
		s.journalAttempts.clear(key)
		return journal.RecoveredSettled, nil, routedOfflineSignalOK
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
			return journal.RecoveredRetry, nil, routedOfflineSignalOK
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
		return journal.RecoveredSettled, nil, routedOfflineSignalOK
	}
	if cErr.RawStatus == 0 || cErr.RawStatus >= 500 || cErr.RawStatus == http.StatusTooManyRequests {
		st.backoffRetry(rec.RoutedHoldID)
		return "", cErr, routedOfflineSignalUnavailable
	}
	// 404 routed_hold_not_found or any other 4xx: never seal on it.
	return s.retryOfflineAdmit(j, rec, paired, "routed_offline_close_rejected", cErr.RawStatus, cErr.RawCode), nil, routedOfflineSignalOK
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
		s.offlineAdmit.releaseSealedHold(rec.RoutedHoldID)
		s.offlineAdmit.backoffClear(rec.RoutedHoldID)
	}
}

func (s *Server) quarantineOfflineAdmit(j SettlementJournal, rec journal.Record, paired []journal.Record, reason string, attempts int) string {
	for _, p := range paired {
		s.quarantineSettlementEffectIn(j, p.Key(), reason, attempts)
	}
	out, err := s.quarantineSettlementEffectInErr(j, rec.Key(), reason, attempts)
	if err == nil {
		s.offlineAdmit.releaseSealedHold(rec.RoutedHoldID)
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
	classUnits := map[string]int64{
		routedOfflineClassUnlimited:  st.classTotal[routedOfflineClassUnlimited],
		routedOfflineClassFreeAccess: st.classTotal[routedOfflineClassFreeAccess],
		routedOfflineClassPass:       st.classTotal[routedOfflineClassPass],
	}
	drain := st.drain
	stoppedPass := make(map[string]int64, len(drain.stoppedPass))
	for k, v := range drain.stoppedPass {
		stoppedPass[k] = v
	}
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
	fmt.Fprintf(&b, "# HELP gateway_routed_offline_class_units Units of zero-bound offline holds not yet sealed (this process): worst-case fair-use units for unlimited and pass, requests for free_access.\n# TYPE gateway_routed_offline_class_units gauge\n")
	for _, c := range []string{routedOfflineClassFreeAccess, routedOfflineClassPass, routedOfflineClassUnlimited} {
		fmt.Fprintf(&b, "gateway_routed_offline_class_units{class=%q} %d\n", c, classUnits[c])
	}
	fmt.Fprintf(&b, "# HELP gateway_routed_offline_replay_pending Offline admit records still unsealed after the last replay pass.\n# TYPE gateway_routed_offline_replay_pending gauge\ngateway_routed_offline_replay_pending %d\n", max(drain.pending-drain.settled, 0))
	fmt.Fprintf(&b, "# HELP gateway_routed_offline_replay_rate_hz Replay rate the last pass ended at (halved on slow late admits).\n# TYPE gateway_routed_offline_replay_rate_hz gauge\ngateway_routed_offline_replay_rate_hz %g\n", drain.rateHz)
	labelled("gateway_routed_offline_replay_passes_stopped_total", "Offline replay passes that stopped early, by reason (coordinator_unavailable, deadline).", "reason", stoppedPass)
	return b.String()
}
