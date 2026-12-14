package router

import (
	"context"
	"errors"
	"net/http"
	"slices"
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
	places chan struct{}
	exempt []string

	mu sync.Mutex
	// accounts counts each account's waiting and running requests.
	accounts map[string]int
}

var (
	errModelAtCapacity    = errors.New("model has no free shared place")
	errAccountConcurrency = errors.New("account is at its concurrency limit")
)

func newModelSlots(limits map[string]config.ModelSharedConcurrency) map[string]*modelSlots {
	slots := make(map[string]*modelSlots, len(limits))
	for model, limit := range limits {
		slots[config.NormalizeModelKey(model)] = &modelSlots{
			places:   make(chan struct{}, limit.MaxInFlight),
			exempt:   limit.ExemptAccountIDs,
			accounts: make(map[string]int),
		}
	}
	return slots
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
// model's limits.model_shared_concurrency pool. Safe without locking because
// s.modelSlots and each entry's exempt slice are constructed once in New and
// never mutated afterward.
func (s *Server) isModelSharedExempt(model, accountID string) bool {
	if accountID == "" || model == "" {
		return false
	}
	slots, limited := s.modelSlots[config.NormalizeModelKey(strings.ToUpper(model))]
	return limited && slices.Contains(slots.exempt, accountID)
}

func (s *Server) isFundedForSharedModelSlot(_ context.Context, accountID string) bool {
	return s != nil && accountID != "" && !strings.HasPrefix(accountID, "demo:") &&
		(s.isWholesaleAccount(accountID) || s.hasSpendableFunding(accountID))
}

func (s *Server) acquireModelSlot(ctx context.Context, model, accountID string, accountLimit int) (release func(), err error) {
	return s.acquireModelSlotFor(ctx, model, accountID, accountLimit, false, false)
}

func (s *Server) acquireModelSlotFor(ctx context.Context, model, accountID string, accountLimit int, prepaidOnly, walletSession bool) (release func(), err error) {
	// The coordinator also matches ids with strings.EqualFold, which accepts
	// U+017F for "s". ToUpper folds it, so that spelling is limited too.
	slots, limited := s.modelSlots[config.NormalizeModelKey(strings.ToUpper(model))]
	if !limited || slices.Contains(slots.exempt, accountID) {
		return func() {}, nil
	}
	if !slots.enter(accountID, accountLimit) {
		return nil, errAccountConcurrency
	}
	var once sync.Once
	leaveOnly := func() {
		once.Do(func() {
			slots.leave(accountID)
		})
	}
	// slots.places sheds unfunded shared-pool queuing; funded traffic stays bounded by
	// per-account slots.enter, coordinator pool slot/prefill capacity, and routed upstream limits.
	if !walletSession && (s.isFundedForSharedModelSlot(ctx, accountID) || s.unlimitedEntitledFor(accountID, model)) {
		return leaveOnly, nil
	}
	if prepaidOnly && !walletSession && accountID != "" && !strings.HasPrefix(accountID, "demo:") {
		hasBalance, confirmedZero, semSaturated := s.probePrepaidBalanceStatus(ctx, accountID)
		if hint := prepaidProbeHintFromContext(ctx); hint != nil {
			*hint = prepaidProbeHint{probed: true, funded: hasBalance, confirmedZero: confirmedZero, semSaturated: semSaturated}
		}
		if s.isFundedForSharedModelSlot(ctx, accountID) || s.unlimitedEntitledFor(accountID, model) {
			return leaveOnly, nil
		}
		// Only bypass shared slot queuing when the balance is confirmed zero and no
		// daily stake allowance is active; coordinator errors and semaphore
		// saturation fail safe into slots.places.
		if confirmedZero && !hasBalance && !semSaturated && !s.allowanceActive(ctx, accountID, s.now().UTC().Format("2006-01-02")) {
			return leaveOnly, nil
		}
	}
	for {
		timer := time.NewTimer(s.modelSlotWait)
		select {
		case slots.places <- struct{}{}:
			timer.Stop()
			return func() {
				once.Do(func() {
					<-slots.places
					slots.leave(accountID)
				})
			}, nil
		case <-timer.C:
			if isHostedSwarmSeat(ctx) {
				continue
			}
		case <-ctx.Done():
			timer.Stop()
		}
		slots.leave(accountID)
		return nil, errModelAtCapacity
	}
}

// writeModelAtCapacity is the coordinator's SPEC-006 §7.8 capacity shed.
func writeModelAtCapacity(w http.ResponseWriter, model string) {
	writeError(w, http.StatusTooManyRequests, "rate_limit_exceeded", "no_provider_available", "All providers for model "+model+" are at capacity; retry shortly")
}
