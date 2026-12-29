package router

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Unlimited Plan (SPEC-005 Appendix I.9). The coordinator decides entitlement
// at admit and reports it as unlimited_applied; the gateway then:
//   - runs the request in a per-account pool of unlimitedSlotsPerSeat slots
//     per agent (admit's unlimited_agents * 5, at most unlimitedSlotsPerAccount),
//     apart from the account's other routed traffic,
//   - in the slow lane (plan_slow_lane_paced), holds the request for the
//     coordinator's wait, up to the pace hold (paceMaxWait), and admits
//     again; a wait past the hold answers 429 with Retry-After capped at
//     unlimitedPacedRetryAfterMax and X-Should-Retry: true,
//   - marks the upstream request X-Malibu-Traffic-Class: unlimited so the
//     control plane only uses legs under the Unlimited cost ceiling,
//   - never routes it to a seller offer, and
//   - stops treating a subscriber whose balance the fee used up as a free
//     account on the covered model.
//
// unlimitedPaceMaxWait is the default bound on how long one request is held
// for the slow lane before the gateway answers 429 instead
// (router_backend.unlimited_pace_max_wait_s overrides it). Agent clients
// behind a custom base URL count the wait for response headers against a
// 5 minute idle timeout, so the hold leaves room under it for the upstream's
// time to first byte on a large prompt. A var for tests.
var unlimitedPaceMaxWait = 210 * time.Second

// unlimitedPaceStreamMaxWait is the streaming-only slow-lane hold ceiling when
// gated early SSE keepalives keep the connection alive past client headers
// timeouts (non-streaming requests stay on unlimitedPaceMaxWait = 210 s).
// A var for tests.
var unlimitedPaceStreamMaxWait = 540 * time.Second

// unlimitedEarlySSEThreshold is how long a streaming slow-lane request waits
// silently before flushing HTTP 200 OK + raw `: keepalive\n\n` comments.
// Requests that settle or fail faster than this preserve native HTTP error
// status codes (e.g. 429/402). A var for tests.
var unlimitedEarlySSEThreshold = 15 * time.Second

// unlimitedEarlySSERetryTrigger activates early SSE keepalive hold immediately
// when the coordinator reports a wait above 30 s. A var for tests.
var unlimitedEarlySSERetryTrigger = 30 * time.Second

// unlimitedEarlySSEKeepaliveInterval is the interval between raw `: keepalive\n\n`
// SSE comments during an early slow-lane hold. A var for tests.
var unlimitedEarlySSEKeepaliveInterval = 15 * time.Second

// unlimitedPacedRetryAfterMax caps the Retry-After of a paced 429. Agent
// clients (Claude Code among them) give up at once on a Retry-After above
// 60 s, so the header never says more; the true time stays in
// X-Malibu-Next-Admit-At and the retry is held again on arrival.
const unlimitedPacedRetryAfterMax = 60 * time.Second

// unlimitedPaceWakeMargin cushions coordinator RetryAfter waits so minor clock
// skew between gateway and coordinator does not trigger an immediate second
// paced refusal. A var for tests.
var unlimitedPaceWakeMargin = 50 * time.Millisecond

// unlimitedPaceBusyRetryThreshold matches the coordinator's 2 s busy-retry
// interval (unlimitedSlowLaneBusyRetry) so repeated busy polls back off
// instead of hammering SQLite write locks every 2 s. A var for tests.
var unlimitedPaceBusyRetryThreshold = 2 * time.Second

// unlimitedPaceBusyBackoff is the backoff schedule for repeated busy-retry
// responses (2 s -> 4 s -> 5 s). A var for tests.
var unlimitedPaceBusyBackoff = []time.Duration{
	2 * time.Second,
	4 * time.Second,
	5 * time.Second,
}

const (
	// unlimitedSlotsPerSeat is the concurrent slot count per Unlimited seat
	// (coordinator billing.UnlimitedSlotsPerSeat).
	unlimitedSlotsPerSeat = 5
	// unlimitedMaxSeats is the most seats one subscription can have
	// (coordinator billing.UnlimitedMaxAgents).
	unlimitedMaxSeats = 5
	// unlimitedSlotsPerAccount is the largest Unlimited slot pool (5 seats x 5 streams).
	unlimitedSlotsPerAccount = unlimitedMaxSeats * unlimitedSlotsPerSeat
	// unlimitedMaxWaitersPerAccount bounds the requests one account can have
	// queued for a busy slot (X-Wait-For-Slot); it stays fixed per account so
	// open coordinator holds stay under its 2 x slots ceiling at every seat count.
	unlimitedMaxWaitersPerAccount = 2
	// unlimitedMaxPreAdmitProbesPerAccount bounds the concurrent pre-admit
	// probes an account past its routed concurrency cap may run (each holds a
	// global/model slot and a coordinator admit). It stays at the earlier
	// 10 rather than following unlimitedSlotsPerAccount, so accounts with no
	// Unlimited subscription cannot push more requests past their cap; a
	// probe is released right after admit, so it does not limit in-flight
	// Unlimited requests.
	unlimitedMaxPreAdmitProbesPerAccount = 10
	// unlimitedMaxPaceWaitersPerAccount bounds the requests one account can
	// have held in the slow-lane wait at once; more get 429 at once.
	// Tightened to 4 to protect connection limits under longer streaming holds.
	unlimitedMaxPaceWaitersPerAccount = 4
	unlimitedMaxEntitledEntries       = 4096
	// trafficClassHeader is set by the gateway only; client copies are never
	// forwarded because routed upstream requests carry allowlisted headers.
	trafficClassHeader    = "X-Malibu-Traffic-Class"
	trafficClassUnlimited = "unlimited"
	waitForSlotHeader     = "X-Wait-For-Slot"
	// unlimitedEntitlementTTL bounds how long an Unlimited admit lifts the
	// free-account bounds for the covered model without another admit.
	unlimitedEntitlementTTL = 5 * time.Minute
	// unlimitedMaxRequestBudget caps the upstream request context budget on
	// Unlimited-admitted requests (streaming and non-streaming) so worst-case
	// preDispatchWait (~60s: 5s admit + 15s image fetch + 10s unlimited slot
	// + 30s routed queue) + upBudget (20m) + closeMargin (~16s) stays strictly
	// below the coordinator's 25m Unlimited stale-hold reaper age.
	// router_backend.go (shared by /v1/chat/completions, /v1/messages, and
	// /v1/responses) is the only gateway path that dispatches a non-offline
	// UnlimitedApplied hold: ehbp.go refuses and closes UnlimitedApplied holds
	// immediately with 503, routed_offline_admit.go sets offline=1 (excluded
	// from the 25m reaper), and media routes use media_holds.
	unlimitedMaxRequestBudget = 20 * time.Minute
)

const (
	// unlimitedPacedHTTPMessageBase is used where PAYG overflow is never
	// requested (such as EHBP).
	unlimitedPacedHTTPMessageBase     = "Unlimited Plan slow lane is pacing requests after the 24h full-speed allowance; retry after Retry-After (see X-Malibu-Next-Admit-At for the full wait)"
	unlimitedPacedHTTPMessageDefault  = "Unlimited Plan slow lane is pacing requests after the 24h full-speed allowance; retry after Retry-After (see X-Malibu-Next-Admit-At for the full wait), or enable PAYG overflow at https://malibu.tech/console/unlimited to run immediately on credit balance."
	unlimitedPacedHTTPMessageDeclined = "Unlimited Plan slow lane is pacing requests and your PAYG credit balance could not cover overflow; retry after Retry-After (see X-Malibu-Next-Admit-At for the full wait) or top up credits at https://malibu.tech/console/balance."
	// unlimitedPacedSSEMessage is emitted on post-200 inline SSE
	// plan_slow_lane_paced errors where HTTP headers can no longer carry
	// Retry-After / X-Malibu-Next-Admit-At.
	unlimitedPacedSSEMessage         = "Unlimited Plan slow lane is pacing requests after the 24h full-speed allowance; retry after retry_after_ms (see next_admit_at for the full wait), or enable PAYG overflow at https://malibu.tech/console/unlimited to run immediately on credit balance."
	unlimitedPacedSSEMessageDeclined = "Unlimited Plan slow lane is pacing requests and your PAYG credit balance could not cover overflow; retry after retry_after_ms (see next_admit_at for the full wait) or top up credits at https://malibu.tech/console/balance."
)

func unlimitedPacedHTTPMessage(overflowDeclined bool) string {
	if overflowDeclined {
		return unlimitedPacedHTTPMessageDeclined
	}
	return unlimitedPacedHTTPMessageDefault
}

func unlimitedPacedSSEMessageFor(overflowDeclined bool) string {
	if overflowDeclined {
		return unlimitedPacedSSEMessageDeclined
	}
	return unlimitedPacedSSEMessage
}

func clampUnlimitedRequestBudget(budget time.Duration, unlimitedApplied bool, elapsedSinceAdmit time.Duration) time.Duration {
	if !unlimitedApplied {
		return budget
	}
	remaining := max(time.Duration(0), unlimitedMaxRequestBudget-max(elapsedSinceAdmit, 0))
	if budget > remaining {
		return remaining
	}
	return budget
}

// normalizeInternalPaceReason validates the coordinator's internal
// pace_reason against the closed vocabulary (never sent to buyers).
// Keep in sync with coordinator/internal/billing/unlimited_plan.go
// (UnlimitedPaceReasons).
func normalizeInternalPaceReason(reason string) string {
	switch reason {
	case "daily_boundary_open_hold",
		"slow_lane_inflight",
		"slow_lane_provisional",
		"slow_lane_bucket",
		"slow_lane_clock":
		return reason
	default:
		return ""
	}
}

func isBusyPaceReason(retryAfter time.Duration, paceReason string) bool {
	if paceReason != "" {
		switch paceReason {
		case "daily_boundary_open_hold", "slow_lane_inflight", "slow_lane_provisional":
			return true
		default:
			return false
		}
	}
	return unlimitedPaceBusyRetryThreshold > 0 && retryAfter == unlimitedPaceBusyRetryThreshold
}

// Response headers on Unlimited-covered requests.
const (
	unlimitedPriorityHeader   = "X-Malibu-Priority"
	unlimitedDailyResetHeader = "X-Malibu-Daily-Reset-At"
	// unlimitedSlowLaneDebtHeader is the slow-lane early warning (SPEC-005
	// I.13a): the account's deferred debt in percent of its ceiling, sent
	// on a slow-lane admit only once it reaches the warning band.
	unlimitedSlowLaneDebtHeader = "X-Malibu-Slow-Lane-Debt"
	// unlimitedNextAdmitHeader is when a paced (429 plan_slow_lane_paced)
	// request would next be admitted, RFC 3339 UTC: now + Retry-After.
	unlimitedNextAdmitHeader = "X-Malibu-Next-Admit-At"
	unlimitedLaneFast        = "fast"
	unlimitedLaneSlow        = "slow"
)

// setUnlimitedLaneHeaders reports the daily lane of an Unlimited admit on
// the response (X-Malibu-Priority: fast|slow, X-Malibu-Daily-Reset-At when
// the coordinator gave a reset time, and X-Malibu-Slow-Lane-Debt on a
// slow-lane admit in the debt warning band) and clears them for any other
// admit, so a models-fallback candidate never inherits them.
func setUnlimitedLaneHeaders(h http.Header, resp routedBillingAdmitResponse) {
	lane := resp.UnlimitedLane
	if !resp.UnlimitedApplied || (lane != unlimitedLaneFast && lane != unlimitedLaneSlow) {
		// Not plan traffic, or an older coordinator (or an admit replay)
		// that sent no lane: say nothing rather than guess.
		h.Del(unlimitedPriorityHeader)
		h.Del(unlimitedDailyResetHeader)
		h.Del(unlimitedSlowLaneDebtHeader)
		return
	}
	h.Set(unlimitedPriorityHeader, lane)
	if lane == unlimitedLaneSlow && resp.UnlimitedDebtWarning && resp.UnlimitedDebtPct > 0 {
		h.Set(unlimitedSlowLaneDebtHeader, strconv.Itoa(min(resp.UnlimitedDebtPct, 1000)))
	} else {
		h.Del(unlimitedSlowLaneDebtHeader)
	}
	if resp.UnlimitedDailyResetMs > 0 {
		h.Set(unlimitedDailyResetHeader, time.UnixMilli(resp.UnlimitedDailyResetMs).UTC().Format(time.RFC3339))
	} else {
		h.Del(unlimitedDailyResetHeader)
	}
}

type unlimitedPacedTiming struct {
	retryAfterS  int64
	retryAfterMs int64
	nextAdmitAt  string
}

// computeUnlimitedPacedTiming is the single canonical timing calculation
// shared by HTTP 429 headers (Retry-After / X-Malibu-Next-Admit-At) and
// post-200 inline SSE plan_slow_lane_paced error payloads (retry_after_ms /
// next_admit_at): normalize wait <= 0 (and < 1s) to 1s, clamp retry_after_ms
// to [1000, 3_600_000], and format next_admit_at as now.Add(wait) rounded up
// to whole RFC 3339 UTC seconds (preserving the uncapped full wait for
// next_admit_at / X-Malibu-Next-Admit-At so HTTP header semantics never change;
// callRoutedBillingJSON also caps coordinator wire waits at 3_600_000 ms).
// Retry-After is intentionally capped at 60s (unlimitedPacedRetryAfterMax)
// because agent clients abort on larger Retry-After headers; retry_after_ms
// is capped at 3_600_000ms (matching the coordinator wire cap); next_admit_at
// / X-Malibu-Next-Admit-At keeps the uncapped full wait rounded up to whole
// RFC 3339 UTC seconds.
func computeUnlimitedPacedTiming(wait time.Duration, now time.Time) unlimitedPacedTiming {
	if wait < time.Second {
		wait = time.Second
	}
	reportedS := int64((min(wait, unlimitedPacedRetryAfterMax) + time.Second - 1) / time.Second)
	retryAfterMs := min(max(wait.Milliseconds(), int64(1000)), int64(3_600_000))
	at := now.Add(wait)
	if t := at.Truncate(time.Second); !t.Equal(at) {
		at = t.Add(time.Second)
	}
	return unlimitedPacedTiming{
		retryAfterS:  reportedS,
		retryAfterMs: retryAfterMs,
		nextAdmitAt:  at.UTC().Format(time.RFC3339),
	}
}

// applyUnlimitedPacedSSEFields adds retry_after_ms and next_admit_at to an
// inline SSE error object strictly when code == "plan_slow_lane_paced" and
// timing is available. Non-paced errors omit both fields completely.
func applyUnlimitedPacedSSEFields(errObj map[string]any, code string, paced *unlimitedPacedTiming) {
	if code != "plan_slow_lane_paced" || paced == nil {
		return
	}
	errObj["retry_after_ms"] = paced.retryAfterMs
	errObj["next_admit_at"] = paced.nextAdmitAt
}

// setUnlimitedPacedHeaders sets, on a paced 429: Retry-After (whole
// seconds, rounded up, 1 when the coordinator gave no wait, at most
// unlimitedPacedRetryAfterMax), X-Should-Retry: true (the request was never
// admitted, so a retry is always safe), and X-Malibu-Next-Admit-At (now +
// the full wait, rounded up to the second). It returns the Retry-After value
// in seconds sent to the client.
func setUnlimitedPacedHeaders(h http.Header, wait time.Duration, now time.Time) int64 {
	t := computeUnlimitedPacedTiming(wait, now)
	h.Set("Retry-After", strconv.FormatInt(t.retryAfterS, 10))
	h.Set(shouldRetryHeader, "true")
	h.Set(unlimitedNextAdmitHeader, t.nextAdmitAt)
	return t.retryAfterS
}

const (
	pacedLogMaxAccounts  = 4096
	pacedLogBurst        = 4
	pacedLogRefillPeriod = 10 * time.Second
)

type pacedLogEntry struct {
	tokens     float64
	lastRefill time.Time
	suppressed int64
}

// unlimitedPacedLogLimiter rate-limits unlimited_paced_refusal logs per
// account so a paced client retrying aggressively cannot flood gateway logs.
// Zero value is ready to use.
type unlimitedPacedLogLimiter struct {
	mu      sync.Mutex
	entries map[string]*pacedLogEntry
}

func (l *unlimitedPacedLogLimiter) allow(accountID string, now time.Time) (bool, int64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.entries == nil {
		l.entries = make(map[string]*pacedLogEntry)
	}
	e, ok := l.entries[accountID]
	if !ok {
		if len(l.entries) >= pacedLogMaxAccounts {
			var oldestKey string
			var oldestTime time.Time
			for k, v := range l.entries {
				if oldestKey == "" || v.lastRefill.Before(oldestTime) {
					oldestKey, oldestTime = k, v.lastRefill
				}
			}
			if oldestKey != "" {
				delete(l.entries, oldestKey)
			}
		}
		e = &pacedLogEntry{tokens: pacedLogBurst - 1, lastRefill: now}
		l.entries[accountID] = e
		return true, 0
	}
	if elapsed := now.Sub(e.lastRefill); elapsed > 0 {
		e.tokens = min(float64(pacedLogBurst), e.tokens+elapsed.Seconds()/pacedLogRefillPeriod.Seconds())
		e.lastRefill = now
	}
	if e.tokens < 1 {
		e.suppressed++
		return false, 0
	}
	e.tokens--
	sup := e.suppressed
	e.suppressed = 0
	return true, sup
}

type unlimitedPaceTrace struct {
	releasedLease bool
	waited        time.Duration
	attempts      int
	waiterCapped  bool
}

func (s *Server) logUnlimitedPacedRefusal(r *http.Request, accountID, reqID, model, lane, outcome string, retryAfter time.Duration, reportedRetryAfterS int64, trace unlimitedPaceTrace, paceReason string) {
	now := time.Now()
	if s != nil && s.now != nil {
		now = s.now()
	}
	var allowed bool
	var suppressed int64
	if s != nil {
		allowed, suppressed = s.unlimitedPacedLog.allow(accountID, now)
	} else {
		allowed = true
	}
	if !allowed {
		return
	}
	attrs := []any{
		"account_id", accountID,
		"request_id", reqID,
		"model", model,
		"lane", lane,
		"outcome", outcome,
		"retry_after_ms", retryAfter.Milliseconds(),
		"reported_retry_after_s", reportedRetryAfterS,
		"waited_ms", trace.waited.Milliseconds(),
		"admit_attempts", trace.attempts,
		"wait_for_slot", waitForUnlimitedSlot(r),
		"pace_waiter_capped", trace.waiterCapped,
	}
	if paceReason != "" {
		attrs = append(attrs, "pace_reason", paceReason)
	}
	if suppressed > 0 {
		attrs = append(attrs, "suppressed_logs", suppressed)
	}
	slog.Info("unlimited_paced_refusal", attrs...)
}

type unlimitedTrafficClassKey struct{}

func withUnlimitedTrafficClass(ctx context.Context) context.Context {
	return context.WithValue(ctx, unlimitedTrafficClassKey{}, true)
}

func isUnlimitedTrafficClass(ctx context.Context) bool {
	v, _ := ctx.Value(unlimitedTrafficClassKey{}).(bool)
	return v
}

// waitForUnlimitedSlot reports whether the caller accepts waiting for a slot.
// Only an explicit false (X-Wait-For-Slot: false) asks to fail fast.
func waitForUnlimitedSlot(r *http.Request) bool {
	for _, v := range r.Header.Values(waitForSlotHeader) {
		if strings.EqualFold(strings.TrimSpace(v), "false") {
			return false
		}
	}
	return true
}

// unlimitedSlotLimit is the account's Unlimited slot count for an admit
// that reported agents seats (0 from an older coordinator: 1 legacy seat =
// unlimitedSlotsPerSeat).
func unlimitedSlotLimit(agents int) int {
	if agents < 1 {
		return unlimitedSlotsPerSeat
	}
	slots := agents * unlimitedSlotsPerSeat
	if slots > unlimitedSlotsPerAccount {
		return unlimitedSlotsPerAccount
	}
	return slots
}

// paceMaxWait is the slow-lane hold: router_backend.unlimited_pace_max_wait_s
// when set, else unlimitedPaceMaxWait.
func (s *Server) paceMaxWait() time.Duration {
	if s != nil && s.cfg.RouterBackend.UnlimitedPaceMaxWaitSeconds > 0 {
		return time.Duration(s.cfg.RouterBackend.UnlimitedPaceMaxWaitSeconds) * time.Second
	}
	return unlimitedPaceMaxWait
}

// unlimitedClientHeaderBudget is how long after its arrival a held request
// must have its response headers: agent clients count the wait for headers
// against a 5 minute idle timeout; 10 s of it is kept as margin.
const unlimitedClientHeaderBudget = 290 * time.Second

// unlimitedPaceTTFBAllowance is the time to first byte the hold leaves room
// for after it (at most the configured first-token timeout). The
// first-token timeout itself is only the gateway's give-up bound (300 s in
// some deployments), not an expected time, so it is not subtracted whole.
const unlimitedPaceTTFBAllowance = 60 * time.Second

// paceHoldBudget is the slow-lane hold actually used: paceMaxWait, cut so
// that the hold, the Unlimited slot wait and the first-byte allowance after
// it fit unlimitedClientHeaderBudget (210 s with the defaults).
func (s *Server) paceHoldBudget() time.Duration {
	hold := s.paceMaxWait()
	if s == nil {
		return hold
	}
	ttfb := min(max(s.policy().FirstTokenTimeout(), 0), unlimitedPaceTTFBAllowance)
	room := unlimitedClientHeaderBudget - max(s.modelSlotWait, 0) - ttfb
	return max(min(hold, room), 0)
}

// paceHoldBudgetFor returns the slow-lane hold budget: streaming requests
// eligible for gated early SSE keepalives use unlimitedPaceStreamMaxWait (540 s
// default) so long slow-lane waits do not time out client headers; non-streaming
// requests keep paceHoldBudget() (210 s default).
func (s *Server) paceHoldBudgetFor(earlySSEEligible bool) time.Duration {
	if !earlySSEEligible {
		return s.paceHoldBudget()
	}
	hold := unlimitedPaceStreamMaxWait
	if s != nil && s.cfg.RouterBackend.UnlimitedPaceMaxWaitSeconds > 0 {
		if cfgHold := time.Duration(s.cfg.RouterBackend.UnlimitedPaceMaxWaitSeconds) * time.Second; cfgHold > hold {
			hold = cfgHold
		}
	}
	return hold
}

// earlySSEKeepaliveWriter is implemented by streaming protocol adapters
// (/v1/messages, /v1/responses) that defer their initial protocol frame
// (message_start / response.created) while raw `: keepalive\n\n` comments hold
// the SSE connection open during slow-lane pacing.
type earlySSEKeepaliveWriter interface {
	startEarlySSEKeepalive() error
	writeRawSSEKeepalive() error
	writeEarlySSEError(status int, errType, code, msg string, paced *unlimitedPacedTiming)
	markEarlySSEDisconnected()
}

func findEarlySSEAdapter(w http.ResponseWriter) earlySSEKeepaliveWriter {
	for cur := w; cur != nil; {
		if a, ok := cur.(earlySSEKeepaliveWriter); ok {
			return a
		}
		u, ok := cur.(interface{ Unwrap() http.ResponseWriter })
		if !ok {
			return nil
		}
		next := u.Unwrap()
		if next == cur {
			return nil
		}
		cur = next
	}
	return nil
}

func markRoutedWriteTrackerCommitted(w http.ResponseWriter) {
	for cur := w; cur != nil; {
		if t, ok := cur.(*routedWriteTracker); ok {
			t.committed.Store(true)
			return
		}
		u, ok := cur.(interface{ Unwrap() http.ResponseWriter })
		if !ok {
			return
		}
		next := u.Unwrap()
		if next == cur {
			return
		}
		cur = next
	}
}

// earlySSEHold manages a gated early HTTP 200 SSE keepalive stream for a single
// plaintext streaming slow-lane request across /v1/chat/completions,
// /v1/messages, and /v1/responses.
type earlySSEHold struct {
	w       http.ResponseWriter
	adapter earlySSEKeepaliveWriter
	ctx     context.Context

	mu        sync.Mutex
	committed bool
	stopped   bool
	stopCh    chan struct{}
	doneCh    chan struct{}
}

func newEarlySSEHold(ctx context.Context, w http.ResponseWriter) *earlySSEHold {
	return &earlySSEHold{
		w:       w,
		adapter: findEarlySSEAdapter(w),
		ctx:     ctx,
	}
}

func (e *earlySSEHold) isCommitted() bool {
	if e == nil {
		return false
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.committed
}

// commit flushes HTTP 200 OK + text/event-stream + Cache-Control: no-store +
// X-Malibu-Priority: slow and sends the first raw `: keepalive\n\n` comment,
// then starts the periodic keepalive ticker until stop() is called.
func (e *earlySSEHold) commit() {
	if e == nil {
		return
	}
	e.mu.Lock()
	if e.committed || e.stopped || e.ctx.Err() != nil {
		e.mu.Unlock()
		return
	}
	e.committed = true
	stampAutoRoutingResponseHeaders(e.w.Header(), nil, autoRoutingContextFrom(e.ctx))
	if e.adapter != nil {
		_ = e.adapter.startEarlySSEKeepalive()
		markRoutedWriteTrackerCommitted(e.w)
	} else {
		h := e.w.Header()
		h.Del("Content-Length")
		h.Set("Content-Type", "text/event-stream; charset=utf-8")
		h.Set("Cache-Control", "no-store")
		h.Set("X-Accel-Buffering", "no")
		h.Set(unlimitedPriorityHeader, unlimitedLaneSlow)
		e.w.WriteHeader(http.StatusOK)
		_, _ = e.w.Write([]byte(": keepalive\n\n"))
		if f, ok := e.w.(http.Flusher); ok {
			f.Flush()
		}
	}
	interval := unlimitedEarlySSEKeepaliveInterval
	if interval <= 0 {
		interval = 15 * time.Second
	}
	stopCh := make(chan struct{})
	doneCh := make(chan struct{})
	e.stopCh = stopCh
	e.doneCh = doneCh
	e.mu.Unlock()

	go func() {
		defer close(doneCh)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				e.mu.Lock()
				if e.stopped || e.ctx.Err() != nil {
					e.mu.Unlock()
					return
				}
				if e.adapter != nil {
					_ = e.adapter.writeRawSSEKeepalive()
				} else {
					_, _ = e.w.Write([]byte(": keepalive\n\n"))
					if f, ok := e.w.(http.Flusher); ok {
						f.Flush()
					}
				}
				e.mu.Unlock()
			case <-stopCh:
				return
			case <-e.ctx.Done():
				return
			}
		}
	}()
}

// stop halts the early keepalive ticker and waits for its goroutine to exit so
// no concurrent writes can occur on w after stop returns.
func (e *earlySSEHold) stop() {
	if e == nil {
		return
	}
	e.mu.Lock()
	if e.stopped {
		doneCh := e.doneCh
		e.mu.Unlock()
		if doneCh != nil {
			<-doneCh
		}
		return
	}
	e.stopped = true
	stopCh := e.stopCh
	doneCh := e.doneCh
	e.mu.Unlock()
	if stopCh != nil {
		close(stopCh)
	}
	if doneCh != nil {
		<-doneCh
	}
}

// writeError stops keepalives and emits a valid per-surface SSE terminal error
// frame after early HTTP 200 commit.
func (e *earlySSEHold) writeError(status int, errType, code, msg string) {
	e.writeErrorWithPacedTiming(status, errType, code, msg, nil)
}

// writePacedError stops keepalives and emits a valid per-surface SSE terminal
// error frame carrying canonical retry_after_ms and next_admit_at timing when
// code == "plan_slow_lane_paced".
func (e *earlySSEHold) writePacedError(status int, errType, code, msg string, wait time.Duration, now time.Time) {
	var paced *unlimitedPacedTiming
	if code == "plan_slow_lane_paced" {
		t := computeUnlimitedPacedTiming(wait, now)
		paced = &t
	}
	e.writeErrorWithPacedTiming(status, errType, code, msg, paced)
}

func (e *earlySSEHold) writeErrorWithPacedTiming(status int, errType, code, msg string, paced *unlimitedPacedTiming) {
	if e == nil {
		return
	}
	e.stop()
	poisonDedupeCapture(e.w)
	if e.adapter != nil {
		e.adapter.writeEarlySSEError(status, errType, code, msg, paced)
		return
	}
	if errType == "" {
		errType = "api_error"
	}
	if msg == "" {
		msg = "Request failed"
	}
	errObj := map[string]any{
		"type":      errType,
		"code":      code,
		"message":   msg,
		"retryable": gatewayRetryable(code),
	}
	applyUnlimitedPacedSSEFields(errObj, code, paced)
	payload, err := json.Marshal(map[string]any{
		"error": errObj,
	})
	if err == nil {
		_, _ = e.w.Write([]byte("data: "))
		_, _ = e.w.Write(payload)
		_, _ = e.w.Write([]byte("\n\ndata: [DONE]\n\n"))
		if f, ok := e.w.(http.Flusher); ok {
			f.Flush()
		}
	}
}

// markDisconnected stops keepalives and marks any adapter terminal on client
// disconnect during an early keepalive hold.
func (e *earlySSEHold) markDisconnected() {
	if e == nil {
		return
	}
	e.stop()
	poisonDedupeCapture(e.w)
	if e.adapter != nil {
		e.adapter.markEarlySSEDisconnected()
	}
}

// paceWaitDuration computes the sleep duration for a slow-lane pace retry,
// backing off repeated busy-retry responses (2 s -> 4 s -> 5 s) and adding
// unlimitedPaceWakeMargin to avoid clock-skew double-admits.
func paceWaitDuration(retryAfter time.Duration, busyStreak int) (time.Duration, int) {
	return paceWaitDurationForReason(retryAfter, "", busyStreak)
}

// paceWaitDurationForReason uses the coordinator's closed-vocabulary internal
// pace_reason for exact busy-retry classification when present, falling back
// to retryAfter == unlimitedPaceBusyRetryThreshold for older coordinators.
func paceWaitDurationForReason(retryAfter time.Duration, paceReason string, busyStreak int) (time.Duration, int) {
	if retryAfter <= 0 {
		return time.Second + unlimitedPaceWakeMargin, 0
	}
	if isBusyPaceReason(retryAfter, paceReason) && len(unlimitedPaceBusyBackoff) > 0 {
		idx := min(busyStreak, len(unlimitedPaceBusyBackoff)-1)
		return unlimitedPaceBusyBackoff[idx] + unlimitedPaceWakeMargin, busyStreak + 1
	}
	return retryAfter + unlimitedPaceWakeMargin, 0
}

// waitUnlimitedPace holds a request the coordinator refused with
// plan_slow_lane_paced and admits again after each wait, until the pace hold
// has passed since the request arrived and while the client is connected.
// Waiters for the same account are serialized in a FIFO queue so only the head
// waiter polls the coordinator, avoiding thundering-herd starvation and SQLite
// lock churn. Repeated busy-retry responses back off (2 s -> 4 s -> 5 s), and
// waits include a small wake margin (+50 ms) to absorb clock skew. When
// earlySSE is non-nil (plaintext stream: true only), the hold ceiling rises to
// unlimitedPaceStreamMaxWait and early HTTP 200 `: keepalive\n\n` comments
// activate once waiting reaches unlimitedEarlySSEThreshold (15 s) or
// RetryAfter exceeds unlimitedEarlySSERetryTrigger (30 s). releaseSlot
// (idempotent) frees the general routed lease before the first wait.
func (s *Server) waitUnlimitedPace(r *http.Request, req routedBillingAdmitRequest, resp routedBillingAdmitResponse, admitErr *routedBillingHTTPError, releaseSlot func(), earlySSE *earlySSEHold) (routedBillingAdmitResponse, *routedBillingHTTPError, unlimitedPaceTrace) {
	var trace unlimitedPaceTrace
	busyBehavior := ""
	if admitErr != nil {
		busyBehavior = admitErr.BusyBehavior
	}
	if !waitForUnlimitedSlotWith(r, busyBehavior) {
		return resp, admitErr, trace
	}
	// Re-admits during the hold never ask for a PAYG overflow: a request
	// whose overflow was not taken at arrival stays on the plan, so an
	// early-committed stream is never billed without its billing-mode label.
	req.UnlimitedOverflow, req.UnlimitedSlotsFull = false, false
	ticket, ok := s.unlimitedSlots.enterPaceWait(req.AccountID)
	if !ok {
		trace.waiterCapped = true
		return resp, admitErr, trace
	}
	defer ticket.leave()

	start := time.Now()
	// The hold counts from the request's arrival, so time already spent
	// before the first admit (the routed slot queue, the admit itself) is
	// not added on top of it under the client's header idle timeout.
	hold := s.paceHoldBudgetFor(earlySSE != nil)
	if demand := demandTelemetryFromContext(r.Context()); demand != nil && !demand.startedAt.IsZero() {
		hold -= min(max(s.now().Sub(demand.startedAt), 0), hold)
	}
	deadline := start.Add(hold)
	if admitErr == nil || admitErr.Code != "plan_slow_lane_paced" || time.Until(deadline) <= 0 {
		trace.waited = time.Since(start)
		return resp, admitErr, trace
	}
	releaseSlot()
	trace.releasedLease = true

	// Arm gated early SSE keepalive activation for eligible streaming requests:
	// activate immediately if RetryAfter > 30 s, otherwise after 15 s of wait.
	var earlyActivateTimer *time.Timer
	var earlyActivateC <-chan time.Time
	armEarlySSE := func(retryAfter time.Duration) {
		if earlySSE == nil || earlySSE.isCommitted() {
			return
		}
		if retryAfter > unlimitedEarlySSERetryTrigger {
			if earlyActivateTimer != nil {
				earlyActivateTimer.Stop()
				earlyActivateTimer = nil
				earlyActivateC = nil
			}
			earlySSE.commit()
			return
		}
		if earlyActivateTimer == nil {
			rem := time.Until(start.Add(unlimitedEarlySSEThreshold))
			if rem <= 0 {
				earlySSE.commit()
				return
			}
			earlyActivateTimer = time.NewTimer(rem)
			earlyActivateC = earlyActivateTimer.C
		}
	}
	defer func() {
		if earlyActivateTimer != nil {
			earlyActivateTimer.Stop()
		}
	}()
	armEarlySSE(admitErr.RetryAfter)

	// Wait until this request reaches the head of the per-account FIFO queue.
	waitedInQueue, turnOK := ticket.waitForTurnWithCallback(r.Context(), deadline, earlyActivateC, func() {
		earlyActivateC = nil
		if earlySSE != nil {
			earlySSE.commit()
		}
	})
	if !turnOK {
		// If the hold deadline expired while queued (not client disconnect),
		// run one final re-admit probe so the client gets a fresh Retry-After /
		// X-Malibu-Next-Admit-At (or succeeds if capacity just opened).
		if r.Context().Err() == nil {
			trace.attempts++
			resp, admitErr = s.admitRoutedBillingWithBalanceClamp(context.Background(), req)
		}
		trace.waited = time.Since(start)
		return resp, admitErr, trace
	}

	// A follower that waited behind another waiter probes immediately upon
	// promotion so it never sleeps on a stale RetryAfter from arrival (whether
	// the previous head was admitted, timed out, or disconnected).
	probeNow := waitedInQueue
	busyStreak := 0
	for admitErr != nil && admitErr.Code == "plan_slow_lane_paced" {
		armEarlySSE(admitErr.RetryAfter)
		if !probeNow {
			left := time.Until(deadline)
			if left <= 0 {
				break
			}
			var wait time.Duration
			wait, busyStreak = paceWaitDurationForReason(admitErr.RetryAfter, admitErr.PaceReason, busyStreak)
			wait = min(wait, left)
			if wait > 0 {
				timer := time.NewTimer(wait)
				for {
					select {
					case <-timer.C:
						goto sleepDone
					case <-earlyActivateC:
						earlyActivateC = nil
						if earlySSE != nil {
							earlySSE.commit()
						}
					case <-r.Context().Done():
						timer.Stop()
						trace.waited = time.Since(start)
						return resp, admitErr, trace
					}
				}
			sleepDone:
			}
		}
		probeNow = false
		if r.Context().Err() != nil {
			trace.waited = time.Since(start)
			return resp, admitErr, trace
		}
		trace.attempts++
		resp, admitErr = s.admitRoutedBillingWithBalanceClamp(context.Background(), req)
	}
	trace.waited = time.Since(start)
	return resp, admitErr, trace
}

// unlimitedSlots is the per-account Unlimited Plan concurrency pool. Its zero
// value is ready to use. Each acquire passes the account's limit (its agent
// count), so a pool never needs resizing when a subscription changes.
type unlimitedSlots struct {
	mu       sync.Mutex
	accounts map[string]*unlimitedAccountSlots
	// inflight counts Unlimited requests holding a gateway-wide slot under
	// router_backend.unlimited_max_inflight.
	inflight int
}

// tryAcquireGatewayInflight takes one of max gateway-wide Unlimited slots
// (max <= 0: no cap). The release is idempotent.
func (u *unlimitedSlots) tryAcquireGatewayInflight(max int) (func(), bool) {
	if max <= 0 {
		return func() {}, true
	}
	u.mu.Lock()
	if u.inflight >= max {
		u.mu.Unlock()
		return nil, false
	}
	u.inflight++
	u.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			u.mu.Lock()
			u.inflight--
			u.mu.Unlock()
		})
	}, true
}

type unlimitedPaceWaiter struct {
	ready chan struct{} // closed once when this waiter becomes queue head
}

type unlimitedPaceTicket struct {
	u         *unlimitedSlots
	accountID string
	a         *unlimitedAccountSlots
	w         *unlimitedPaceWaiter
	once      sync.Once
}

func (t *unlimitedPaceTicket) waitForTurn(ctx context.Context, deadline time.Time) (waitedInQueue bool, ok bool) {
	return t.waitForTurnWithCallback(ctx, deadline, nil, nil)
}

func (t *unlimitedPaceTicket) waitForTurnWithCallback(ctx context.Context, deadline time.Time, onTickC <-chan time.Time, onTick func()) (waitedInQueue bool, ok bool) {
	select {
	case <-t.w.ready:
		return false, true
	default:
	}
	left := time.Until(deadline)
	if left <= 0 {
		return true, false
	}
	timer := time.NewTimer(left)
	defer timer.Stop()
	for {
		select {
		case <-t.w.ready:
			return true, true
		case <-onTickC:
			onTickC = nil
			if onTick != nil {
				onTick()
			}
		case <-timer.C:
			return true, false
		case <-ctx.Done():
			return true, false
		}
	}
}

func (t *unlimitedPaceTicket) leave() {
	t.once.Do(func() {
		t.u.mu.Lock()
		idx := -1
		for i, w := range t.a.paceQueue {
			if w == t.w {
				idx = i
				break
			}
		}
		if idx >= 0 {
			copy(t.a.paceQueue[idx:], t.a.paceQueue[idx+1:])
			t.a.paceQueue[len(t.a.paceQueue)-1] = nil
			t.a.paceQueue = t.a.paceQueue[:len(t.a.paceQueue)-1]
			t.a.pacing--
			if idx == 0 && len(t.a.paceQueue) > 0 {
				close(t.a.paceQueue[0].ready)
			}
		}
		t.u.mu.Unlock()
		t.u.unref(t.accountID, t.a)
	})
}

type unlimitedAccountSlots struct {
	inUse     int
	wake      chan struct{} // closed and cleared when a slot frees
	refs      int
	waiters   int
	probing   int
	pacing    int
	paceQueue []*unlimitedPaceWaiter
}

const unlimitedNegativeEntitlementTTL = 30 * time.Second

func (u *unlimitedSlots) ref(accountID string) *unlimitedAccountSlots {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.accounts == nil {
		u.accounts = make(map[string]*unlimitedAccountSlots)
	}
	a := u.accounts[accountID]
	if a == nil {
		a = &unlimitedAccountSlots{}
		u.accounts[accountID] = a
	}
	a.refs++
	return a
}

func (u *unlimitedSlots) unref(accountID string, a *unlimitedAccountSlots) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if a.refs--; a.refs == 0 && u.accounts[accountID] == a {
		delete(u.accounts, accountID)
	}
}

// tryAcquirePreAdmitProbe reserves a bounded pre-admit slot so an account whose
// general routed concurrency is capped (e.g. free/instant or full PAYG) can
// still probe coordinator admission for UnlimitedApplied up to
// unlimitedMaxPreAdmitProbesPerAccount concurrent checks.
func (u *unlimitedSlots) tryAcquirePreAdmitProbe(accountID string) (func(), bool) {
	a := u.ref(accountID)
	u.mu.Lock()
	if a.probing >= unlimitedMaxPreAdmitProbesPerAccount {
		u.mu.Unlock()
		u.unref(accountID, a)
		return nil, false
	}
	a.probing++
	u.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			u.mu.Lock()
			a.probing--
			u.mu.Unlock()
			u.unref(accountID, a)
		})
	}, true
}

// enterPaceWait enqueues one more slow-lane waiter for accountID in FIFO order,
// up to unlimitedMaxPaceWaitersPerAccount. Only the head waiter polls the
// coordinator; queued waiters wait for promotion via ticket.waitForTurn.
func (u *unlimitedSlots) enterPaceWait(accountID string) (*unlimitedPaceTicket, bool) {
	a := u.ref(accountID)
	u.mu.Lock()
	if a.pacing >= unlimitedMaxPaceWaitersPerAccount {
		u.mu.Unlock()
		u.unref(accountID, a)
		return nil, false
	}
	w := &unlimitedPaceWaiter{ready: make(chan struct{})}
	if len(a.paceQueue) == 0 {
		close(w.ready)
	}
	a.paceQueue = append(a.paceQueue, w)
	a.pacing++
	u.mu.Unlock()
	return &unlimitedPaceTicket{
		u:         u,
		accountID: accountID,
		a:         a,
		w:         w,
	}, true
}

// acquire takes one of the account's Unlimited slots, of which there are
// limit (clamped to [1, unlimitedSlotsPerAccount]). With wait it blocks up
// to maxWait or until ctx ends (up to unlimitedMaxWaitersPerAccount waiters);
// otherwise it fails at once.
func (u *unlimitedSlots) acquire(ctx context.Context, accountID string, limit int, wait bool, maxWait time.Duration) (func(), bool) {
	release, _, ok := u.acquireWithRemaining(ctx, accountID, limit, wait, maxWait)
	return release, ok
}

func (u *unlimitedSlots) acquireWithRemaining(ctx context.Context, accountID string, limit int, wait bool, maxWait time.Duration) (func(), int, bool) {
	if limit < 1 {
		limit = unlimitedSlotsPerSeat
	} else if limit > unlimitedSlotsPerAccount {
		limit = unlimitedSlotsPerAccount
	}
	a := u.ref(accountID)
	var once sync.Once
	release := func() {
		once.Do(func() {
			u.mu.Lock()
			a.inUse--
			if a.wake != nil {
				close(a.wake)
				a.wake = nil
			}
			u.mu.Unlock()
			u.unref(accountID, a)
		})
	}
	u.mu.Lock()
	if a.inUse < limit {
		a.inUse++
		rem := max(0, limit-a.inUse)
		u.mu.Unlock()
		return release, rem, true
	}
	if !wait || maxWait <= 0 || a.waiters >= unlimitedMaxWaitersPerAccount {
		u.mu.Unlock()
		u.unref(accountID, a)
		return nil, 0, false
	}
	a.waiters++
	u.mu.Unlock()
	timer := time.NewTimer(maxWait)
	defer timer.Stop()
	for {
		u.mu.Lock()
		if a.inUse < limit {
			a.inUse++
			rem := max(0, limit-a.inUse)
			a.waiters--
			u.mu.Unlock()
			return release, rem, true
		}
		if a.wake == nil {
			a.wake = make(chan struct{})
		}
		woken := a.wake
		u.mu.Unlock()
		select {
		case <-woken:
			continue
		case <-timer.C:
		case <-ctx.Done():
		}
		break
	}
	u.mu.Lock()
	a.waiters--
	u.mu.Unlock()
	u.unref(accountID, a)
	return nil, 0, false
}

// inFlight reports the account's occupied Unlimited slots.
func (u *unlimitedSlots) inFlight(accountID string) int {
	u.mu.Lock()
	defer u.mu.Unlock()
	if a := u.accounts[accountID]; a != nil {
		return a.inUse
	}
	return 0
}

type unlimitedEntitledKey struct {
	accountID string
	modelID   string
}

type unlimitedEntitlementEntry struct {
	entitled bool
	until    time.Time
}

// noteUnlimitedAdmit records what the coordinator said about the account on
// modelID: an Unlimited admit marks it entitled for 5 minutes; a normal or
// unfunded admit records a brief negative mark (30 s) so non-Unlimited bursts
// fail fast without repeatedly probing admission past account concurrency.
func (s *Server) noteUnlimitedAdmit(accountID, modelID string, applied bool) {
	if accountID == "" || modelID == "" {
		return
	}
	key := unlimitedEntitledKey{accountID: accountID, modelID: modelID}
	now := s.now()
	ttl := unlimitedNegativeEntitlementTTL
	if applied {
		ttl = unlimitedEntitlementTTL
	}
	s.unlimitedEntitledMu.Lock()
	defer s.unlimitedEntitledMu.Unlock()
	if s.unlimitedEntitled == nil {
		s.unlimitedEntitled = make(map[unlimitedEntitledKey]unlimitedEntitlementEntry)
	}
	if len(s.unlimitedEntitled) >= unlimitedMaxEntitledEntries {
		for k, e := range s.unlimitedEntitled {
			if !now.Before(e.until) {
				delete(s.unlimitedEntitled, k)
			}
		}
		// Still full after pruning expired entries: drop arbitrary entries
		// down below the cap so unbounded keys never grow memory.
		for k := range s.unlimitedEntitled {
			if len(s.unlimitedEntitled) < unlimitedMaxEntitledEntries {
				break
			}
			delete(s.unlimitedEntitled, k)
		}
	}
	s.unlimitedEntitled[key] = unlimitedEntitlementEntry{entitled: applied, until: now.Add(ttl)}
}

// unlimitedEntitledFor reports whether a recent admit showed the account
// entitled to the Unlimited Plan on the routed model that model resolves to.
func (s *Server) unlimitedEntitledFor(accountID, model string) bool {
	if accountID == "" || model == "" || s.routerBackend == nil {
		return false
	}
	cfg, routed := s.routerBackend.matchModel(model)
	if !routed {
		return false
	}
	key := unlimitedEntitledKey{accountID: accountID, modelID: cfg.ID}
	now := s.now()
	s.unlimitedEntitledMu.Lock()
	defer s.unlimitedEntitledMu.Unlock()
	entry, ok := s.unlimitedEntitled[key]
	if !ok {
		return false
	}
	if !now.Before(entry.until) {
		delete(s.unlimitedEntitled, key)
		return false
	}
	return entry.entitled
}

// unlimitedNegativeCached reports whether a recent admit showed accountID is
// NOT entitled to the Unlimited Plan on modelID.
func (s *Server) unlimitedNegativeCached(accountID, modelID string) bool {
	if accountID == "" || modelID == "" {
		return false
	}
	key := unlimitedEntitledKey{accountID: accountID, modelID: modelID}
	now := s.now()
	s.unlimitedEntitledMu.Lock()
	defer s.unlimitedEntitledMu.Unlock()
	entry, ok := s.unlimitedEntitled[key]
	if !ok {
		return false
	}
	if !now.Before(entry.until) {
		delete(s.unlimitedEntitled, key)
		return false
	}
	return !entry.entitled
}
