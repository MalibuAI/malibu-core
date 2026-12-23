package router

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
)

// modelSlotWait matches the coordinator's default slot-queue deadline.
const modelSlotWait = 10 * time.Second

type prepaidProbeHintKey struct{}

type prepaidProbeHint struct {
	probed        bool
	funded        bool
	confirmedZero bool
	semSaturated  bool
}

func withPrepaidProbeHint(ctx context.Context) context.Context {
	if prepaidProbeHintFromContext(ctx) != nil {
		return ctx
	}
	return context.WithValue(ctx, prepaidProbeHintKey{}, &prepaidProbeHint{})
}

func prepaidProbeHintFromContext(ctx context.Context) *prepaidProbeHint {
	if ctx == nil {
		return nil
	}
	h, _ := ctx.Value(prepaidProbeHintKey{}).(*prepaidProbeHint)
	return h
}

// modelSlots is one limits.model_shared_concurrency entry at run time.
type modelSlots struct {
	mu       sync.Mutex
	inFlight int
	// longInFlight counts the in-flight requests granted as long prompts.
	longInFlight int
	waiters      []*slotWaiter
	// accounts counts each account's waiting and running requests.
	accounts map[string]int
}

type slotWaiter struct {
	accountID    string
	promptTokens int64
	ready        chan struct{}
	granted      bool
	// long is set at the grant: this request holds one of the long-prompt places.
	long     bool
	bypassed bool
}

var (
	errModelAtCapacity    = errors.New("model has no free shared place")
	errAccountConcurrency = errors.New("account is at its concurrency limit")
)

func newModelSlots(limits map[string]config.ModelSharedConcurrency) map[string]*modelSlots {
	slots := make(map[string]*modelSlots, len(limits))
	for model := range limits {
		slots[config.NormalizeModelKey(model)] = &modelSlots{
			accounts: make(map[string]int),
		}
	}
	return slots
}

func (s *Server) getModelSlots(norm string, create bool) *modelSlots {
	if s == nil {
		return nil
	}
	s.modelSlotsMu.Lock()
	defer s.modelSlotsMu.Unlock()
	if s.modelSlots == nil {
		if !create {
			return nil
		}
		s.modelSlots = make(map[string]*modelSlots)
	}
	slots, ok := s.modelSlots[norm]
	if !ok && create {
		slots = &modelSlots{accounts: make(map[string]int)}
		s.modelSlots[norm] = slots
	}
	return slots
}

func (s *Server) wakeModelSlots() {
	if s == nil {
		return
	}
	type namedSlots struct {
		norm string
		m    *modelSlots
	}
	s.modelSlotsMu.Lock()
	list := make([]namedSlots, 0, len(s.modelSlots))
	for norm, m := range s.modelSlots {
		list = append(list, namedSlots{norm: norm, m: m})
	}
	s.modelSlotsMu.Unlock()
	shared := s.policy().normalizedSharedSlots
	for _, item := range list {
		rule, limited := shared[item.norm]
		item.m.rebalance(rule, limited)
	}
}

func (s *Server) releaseModelSlot(norm string, slots *modelSlots, w *slotWaiter) {
	slots.release(w, func() (modelSlotRule, bool) {
		r, ok := s.policy().normalizedSharedSlots[norm]
		return r, ok
	})
}

func (m *modelSlots) tryAcquireOrEnqueue(accountID string, promptTokens int64, lookupRule func() (modelSlotRule, bool)) (acquired bool, bypassed bool, w *slotWaiter) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rule, stillLimited := lookupRule()
	if !stillLimited {
		return false, true, nil
	}
	if _, exempt := rule.Exempt[accountID]; exempt {
		return false, true, nil
	}
	waiter := &slotWaiter{
		accountID:    accountID,
		promptTokens: promptTokens,
		ready:        make(chan struct{}),
	}
	m.waiters = append(m.waiters, waiter)
	m.popEligibleLocked(rule)
	return waiter.granted, false, waiter
}

// popEligibleLocked lets waiters of listed accounts through without a place and
// grants places to the others in queue order. A long prompt that finds the
// long-prompt places taken keeps its position, and the requests behind it pass.
func (m *modelSlots) popEligibleLocked(rule modelSlotRule) {
	kept := m.waiters[:0]
	for _, w := range m.waiters {
		if _, exempt := rule.Exempt[w.accountID]; exempt {
			w.bypassed = true
			close(w.ready)
			continue
		}
		long := rule.isLongPrompt(w.promptTokens)
		if m.inFlight >= rule.MaxInFlight || (long && m.longInFlight >= rule.LongPromptMaxInFlight) {
			kept = append(kept, w)
			continue
		}
		w.granted, w.long = true, long
		m.inFlight++
		if long {
			m.longInFlight++
		}
		close(w.ready)
	}
	clear(m.waiters[len(kept):])
	m.waiters = kept
}

func (m *modelSlots) release(done *slotWaiter, lookupRule func() (modelSlotRule, bool)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.inFlight > 0 {
		m.inFlight--
	}
	if done.long && m.longInFlight > 0 {
		m.longInFlight--
	}
	rule, stillLimited := lookupRule()
	if !stillLimited {
		for i, w := range m.waiters {
			w.bypassed = true
			close(w.ready)
			m.waiters[i] = nil
		}
		m.waiters = nil
		return
	}
	m.popEligibleLocked(rule)
}

func (m *modelSlots) cancelWaiter(w *slotWaiter) (granted bool, bypassed bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if w.granted {
		return true, false
	}
	if w.bypassed {
		return false, true
	}
	for idx, cur := range m.waiters {
		if cur == w {
			copy(m.waiters[idx:], m.waiters[idx+1:])
			m.waiters[len(m.waiters)-1] = nil
			m.waiters = m.waiters[:len(m.waiters)-1]
			break
		}
	}
	return false, false
}

func (m *modelSlots) rebalance(rule modelSlotRule, limited bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !limited {
		for i, w := range m.waiters {
			w.bypassed = true
			close(w.ready)
			m.waiters[i] = nil
		}
		m.waiters = nil
		return
	}
	m.popEligibleLocked(rule)
}

func (m *modelSlots) activeCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.inFlight
}

// enter counts a request of the account, so one account cannot fill the queue.
func (m *modelSlots) enter(accountID string, limit int) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.accounts[accountID] >= limit {
		return false
	}
	m.accounts[accountID]++
	return true
}

func (m *modelSlots) leave(accountID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.accounts[accountID]--; m.accounts[accountID] == 0 {
		delete(m.accounts, accountID)
	}
}

// isModelSharedExempt reports whether accountID is explicitly exempted from
// model's active limits.model_shared_concurrency rule.
func (s *Server) isModelSharedExempt(model, accountID string) bool {
	return s.isModelSharedExemptWithPolicy(model, accountID, s.policy())
}

func (s *Server) isModelSharedExemptWithPolicy(model, accountID string, p *RuntimePolicy) bool {
	if s == nil || accountID == "" || model == "" {
		return false
	}
	if p == nil {
		p = s.policy()
	}
	rule, limited := p.normalizedSharedSlots[p.NormalizeModelKey(strings.ToUpper(model))]
	if !limited {
		return false
	}
	_, exempt := rule.Exempt[accountID]
	return exempt
}

func (s *Server) isFundedForSharedModelSlot(_ context.Context, accountID string) bool {
	return s.isFundedForSharedModelSlotWithPolicy(accountID, s.policy())
}

func (s *Server) isFundedForSharedModelSlotWithPolicy(accountID string, p *RuntimePolicy) bool {
	return s != nil && accountID != "" && !strings.HasPrefix(accountID, "demo:") &&
		(s.isWholesaleAccountWithPolicy(accountID, p) || s.hasSpendableFunding(accountID))
}

func (s *Server) acquireModelSlot(ctx context.Context, model, accountID string, accountLimit int) (release func(), err error) {
	return s.acquireModelSlotFor(ctx, model, accountID, accountLimit, false, false)
}

func (s *Server) acquireModelSlotFor(ctx context.Context, model, accountID string, accountLimit int, prepaidOnly, walletSession bool) (release func(), err error) {
	return s.acquireModelSlotForWithPolicy(ctx, model, accountID, accountLimit, 0, prepaidOnly, walletSession, s.policy())
}

// acquireModelSlotForWithPolicy takes the request's estimated promptTokens to
// apply the rule's long-prompt limit.
func (s *Server) acquireModelSlotForWithPolicy(ctx context.Context, model, accountID string, accountLimit int, promptTokens int64, prepaidOnly, walletSession bool, p *RuntimePolicy) (release func(), err error) {
	// The coordinator also matches ids with strings.EqualFold, which accepts
	// U+017F for "s". ToUpper folds it, so that spelling is limited too.
	if p == nil {
		p = s.policy()
	}
	norm := p.NormalizeModelKey(strings.ToUpper(model))
	rule, limited := p.normalizedSharedSlots[norm]
	if !limited {
		return func() {}, nil
	}
	if _, exempt := rule.Exempt[accountID]; exempt {
		return func() {}, nil
	}
	slots := s.getModelSlots(norm, true)
	if !slots.enter(accountID, accountLimit) {
		return nil, errAccountConcurrency
	}
	var once sync.Once
	leaveOnly := func() {
		once.Do(func() {
			slots.leave(accountID)
		})
	}
	releaseBoth := func(w *slotWaiter) {
		once.Do(func() {
			s.releaseModelSlot(norm, slots, w)
			slots.leave(accountID)
		})
	}
	// Shared pool places shed unfunded queuing; funded traffic stays bounded by
	// per-account slots.enter, coordinator pool slot/prefill capacity, and routed upstream limits.
	if !walletSession && (s.isFundedForSharedModelSlotWithPolicy(accountID, p) || s.unlimitedEntitledFor(accountID, model)) {
		return leaveOnly, nil
	}
	if prepaidOnly && !walletSession && accountID != "" && !strings.HasPrefix(accountID, "demo:") {
		hasBalance, confirmedZero, semSaturated := s.probePrepaidBalanceStatus(ctx, accountID)
		if hint := prepaidProbeHintFromContext(ctx); hint != nil {
			*hint = prepaidProbeHint{probed: true, funded: hasBalance, confirmedZero: confirmedZero, semSaturated: semSaturated}
		}
		if s.isFundedForSharedModelSlotWithPolicy(accountID, p) || s.unlimitedEntitledFor(accountID, model) {
			return leaveOnly, nil
		}
		// Only bypass shared slot queuing when the balance is confirmed zero (or
		// an instant-signup probe saturated) and no daily stake allowance is
		// active; other coordinator errors and saturation fail safe into queuing.
		if !hasBalance && ((confirmedZero && !semSaturated) || (semSaturated && isInstantSignupAccount(accountID))) && !s.allowanceActive(ctx, accountID, s.now().UTC().Format("2006-01-02")) {
			return leaveOnly, nil
		}
	}
	// A wallet session queues for a shared place even when its account is
	// funded; the long-prompt limit covers unfunded accounts only.
	if walletSession && (s.isFundedForSharedModelSlotWithPolicy(accountID, p) || s.unlimitedEntitledFor(accountID, model)) {
		promptTokens = 0
	}
	lookupLiveRule := func() (modelSlotRule, bool) {
		r, ok := s.policy().normalizedSharedSlots[norm]
		return r, ok
	}
	timer := time.NewTimer(s.modelSlotWait)
	defer timer.Stop()
	for {
		acquired, bypassed, w := slots.tryAcquireOrEnqueue(accountID, promptTokens, lookupLiveRule)
		if bypassed {
			return leaveOnly, nil
		}
		if acquired {
			return func() { releaseBoth(w) }, nil
		}
		select {
		case <-w.ready:
			slots.mu.Lock()
			wasBypassed := w.bypassed
			slots.mu.Unlock()
			if wasBypassed {
				return leaveOnly, nil
			}
			return func() { releaseBoth(w) }, nil
		case <-timer.C:
			granted, wasBypassed := slots.cancelWaiter(w)
			if wasBypassed {
				return leaveOnly, nil
			}
			if granted {
				if isHostedSwarmSeat(ctx) {
					return func() { releaseBoth(w) }, nil
				}
				releaseBoth(w)
				return nil, errModelAtCapacity
			}
			if isHostedSwarmSeat(ctx) {
				timer.Reset(s.modelSlotWait)
				continue
			}
		case <-ctx.Done():
			granted, wasBypassed := slots.cancelWaiter(w)
			if wasBypassed {
				return leaveOnly, nil
			}
			if granted {
				releaseBoth(w)
				return nil, errModelAtCapacity
			}
		}
		leaveOnly()
		return nil, errModelAtCapacity
	}
}

// writeModelAtCapacity is the coordinator's SPEC-006 §7.8 capacity shed.
func writeModelAtCapacity(w http.ResponseWriter, model string) {
	writeError(w, http.StatusTooManyRequests, "rate_limit_exceeded", "no_provider_available", "All providers for model "+model+" are at capacity; retry shortly")
}
