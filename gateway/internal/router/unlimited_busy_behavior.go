package router

import (
	"net/http"
	"strings"
	"sync"
	"time"
)

// Unlimited Plan busy behavior. The coordinator stores each
// account's busy behavior (GET/PUT /v1/plans/unlimited/busy-behavior) and
// reports it on Unlimited admits and on busy-slots / slow-lane refusals:
//
//   - wait (default): the bounded slot wait (unlimitedMaxWaitersPerAccount,
//     modelSlotWait) and slow-lane hold (unlimitedMaxPaceWaitersPerAccount),
//     unchanged.
//   - fail_fast: the account default of X-Wait-For-Slot: false.
//   - payg_overflow: the gateway asks the coordinator for an overflow admit
//     (unlimited_overflow) so a covered request refused for busy slots (or
//     slow-lane pacing with slow_lane_overflow) is admitted as an ordinary
//     prepaid hold on the same key, labelled X-Malibu-Billing-Mode:
//     payg_overflow. The coordinator decides from the stored setting; when
//     the balance cannot cover it the refusal stays a 429.
//
// An explicit X-Wait-For-Slot header always wins over the account default:
// with one, the request waits or fails fast as it says and never overflows.
const (
	unlimitedBusyWait         = "wait"
	unlimitedBusyFailFast     = "fail_fast"
	unlimitedBusyPaygOverflow = "payg_overflow"

	// billingModeHeader labels a response whose request was billed on PAYG
	// credits because the account's Unlimited slots were busy (or its slow
	// lane paced it): X-Malibu-Billing-Mode: payg_overflow.
	billingModeHeader       = "X-Malibu-Billing-Mode"
	billingModePaygOverflow = "payg_overflow"

	// unlimitedBusyPrefTTL bounds how long an account's reported busy
	// behavior (and seat count) is reused to ask for an overflow admit
	// before the coordinator reports it again.
	unlimitedBusyPrefTTL = 5 * time.Minute
	unlimitedBusyPrefMax = 4096
)

// normalizeUnlimitedBusyBehavior keeps the closed vocabulary; anything else
// (an older coordinator sends nothing) is "".
func normalizeUnlimitedBusyBehavior(b string) string {
	switch b {
	case unlimitedBusyWait, unlimitedBusyFailFast, unlimitedBusyPaygOverflow:
		return b
	}
	return ""
}

// waitForSlotHeaderSet reports whether the request sets X-Wait-For-Slot to
// a non-empty value, which then wins over the account's busy behavior.
func waitForSlotHeaderSet(r *http.Request) bool {
	for _, v := range r.Header.Values(waitForSlotHeader) {
		if strings.TrimSpace(v) != "" {
			return true
		}
	}
	return false
}

// waitForUnlimitedSlotWith reports whether the request waits for a busy slot
// (or the slow lane): an explicit X-Wait-For-Slot decides; without one the
// account's busy behavior does (only fail_fast refuses at once; wait and
// payg_overflow, when the overflow is not taken, wait as before).
func waitForUnlimitedSlotWith(r *http.Request, busyBehavior string) bool {
	if waitForSlotHeaderSet(r) {
		return waitForUnlimitedSlot(r)
	}
	return normalizeUnlimitedBusyBehavior(busyBehavior) != unlimitedBusyFailFast
}

// isPaygOverflowAdmit reports a coordinator overflow admit: a prepaid hold
// labelled payg_overflow. An answer that also claims unlimited_applied is
// inconsistent and is treated as an Unlimited admit (never labelled).
func isPaygOverflowAdmit(resp routedBillingAdmitResponse) bool {
	return resp.BillingMode == billingModePaygOverflow && !resp.UnlimitedApplied
}

// setBillingModeHeader labels an overflow admit and clears the label for any
// other admit, so a models-fallback candidate never inherits it.
func setBillingModeHeader(h http.Header, resp routedBillingAdmitResponse) {
	if isPaygOverflowAdmit(resp) {
		h.Set(billingModeHeader, billingModePaygOverflow)
		return
	}
	h.Del(billingModeHeader)
}

type unlimitedBusyPref struct {
	behavior string
	agents   int
	until    time.Time
}

// unlimitedBusyPrefs caches each account's busy behavior and Unlimited seat
// count as the coordinator last reported them. Zero value is ready to use.
type unlimitedBusyPrefs struct {
	mu sync.Mutex
	m  map[string]unlimitedBusyPref
}

// note records behavior (and agents when > 0; else the cached count is kept).
func (p *unlimitedBusyPrefs) note(accountID, behavior string, agents int, now time.Time) {
	behavior = normalizeUnlimitedBusyBehavior(behavior)
	if accountID == "" || behavior == "" {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.m == nil {
		p.m = make(map[string]unlimitedBusyPref)
	}
	prev, had := p.m[accountID]
	if !had && len(p.m) >= unlimitedBusyPrefMax {
		for k, e := range p.m {
			if !now.Before(e.until) {
				delete(p.m, k)
			}
		}
		for k := range p.m {
			if len(p.m) < unlimitedBusyPrefMax {
				break
			}
			delete(p.m, k)
		}
	}
	if agents <= 0 && had && now.Before(prev.until) {
		agents = prev.agents
	}
	p.m[accountID] = unlimitedBusyPref{behavior: behavior, agents: max(agents, 0), until: now.Add(unlimitedBusyPrefTTL)}
}

func (p *unlimitedBusyPrefs) get(accountID string, now time.Time) (unlimitedBusyPref, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	e, ok := p.m[accountID]
	if !ok {
		return unlimitedBusyPref{}, false
	}
	if !now.Before(e.until) {
		delete(p.m, accountID)
		return unlimitedBusyPref{}, false
	}
	return e, true
}

// noteUnlimitedBusyFromAdmit keeps the busy behavior an admit answer or
// refusal reported.
func (s *Server) noteUnlimitedBusyFromAdmit(accountID string, resp routedBillingAdmitResponse, err *routedBillingHTTPError) {
	switch {
	case err != nil:
		s.unlimitedBusy.note(accountID, err.BusyBehavior, 0, time.Now())
	case resp.UnlimitedApplied:
		s.unlimitedBusy.note(accountID, resp.BusyBehavior, resp.UnlimitedAgents, time.Now())
	case isPaygOverflowAdmit(resp):
		s.unlimitedBusy.note(accountID, resp.BusyBehavior, 0, time.Now())
	}
}

// unlimitedOverflowAdmit is what a routed admit asks for. Overflow when
// the request sends no X-Wait-For-Slot and the account last reported
// payg_overflow. When the seat count is known and the account is entitled
// to the plan on the model, it also takes a gateway Unlimited slot now,
// without waiting, before the admit: release is that slot (the caller hands
// it to the plan request or releases it), and slotsFull reports that none
// was free, so the coordinator admits the request as a PAYG overflow. The
// slot is taken before the admit because a request id can be admitted only
// once: a plan hold cannot be traded for an overflow hold afterwards.
func (s *Server) unlimitedOverflowAdmit(r *http.Request, accountID, model string) (overflow, slotsFull bool, release func(), remaining int) {
	if accountID == "" || strings.HasPrefix(accountID, "demo:") || waitForSlotHeaderSet(r) {
		return false, false, nil, 0
	}
	pref, ok := s.unlimitedBusy.get(accountID, time.Now())
	if !ok || pref.behavior != unlimitedBusyPaygOverflow {
		return false, false, nil, 0
	}
	if pref.agents <= 0 || !s.unlimitedEntitledFor(accountID, model) {
		return true, false, nil, 0
	}
	rel, rem, got := s.unlimitedSlots.acquireWithRemaining(r.Context(), accountID, unlimitedSlotLimit(pref.agents), false, 0)
	if !got {
		return true, true, nil, 0
	}
	return true, false, rel, rem
}

// shouldReadmitForOverflow reports a busy-slots or slow-lane refusal of a
// request admitted without the overflow flag (cold or stale cache) whose
// account reports payg_overflow: the refusal wrote no hold, so the same
// request may be admitted again with the flag.
func shouldReadmitForOverflow(r *http.Request, req routedBillingAdmitRequest, err *routedBillingHTTPError) bool {
	if err == nil || req.UnlimitedOverflow || err.OverflowDeclined || waitForSlotHeaderSet(r) {
		return false
	}
	if err.Code != "plan_slots_busy" && err.Code != "plan_slow_lane_paced" {
		return false
	}
	return err.BusyBehavior == unlimitedBusyPaygOverflow
}
