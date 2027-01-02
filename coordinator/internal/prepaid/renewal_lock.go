package prepaid

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/billing"
)

// ErrRenewalLockStoreUnavailable: the backing store does not support renewal locks.
var ErrRenewalLockStoreUnavailable = errors.New("prepaid: renewal lock store unavailable")

const (
	// renewalLockEventOp names an operator's non-renewal in the subscription
	// event log, next to the Console's "cancel" and "resume".
	renewalLockEventOp = "operator_nonrenewal"
	// malibuProductMetadataKey marks the Checkout pages that start a card
	// subscription (Unlimited or Pass).
	malibuProductMetadataKey = "malibu_product"

	// SignInHashesHeader carries keyed hashes of the account's sign-ins, comma
	// separated, from the gateway on the plan routes.
	SignInHashesHeader = "X-MacProvider-Sign-In-Hashes"

	planStopRetryBatch = 100
	planStopRetryWait  = 10 * time.Minute
	planStopRetryShort = time.Minute
	planStopPassCap    = 2 * time.Minute
	planStopCap        = 30 * time.Second // one stop of a pass
	planStopErrorAfter = 3                // failures of one stop before it is logged as an error
)

// renewalLockStore is the billing.Store surface of operator renewal locks and
// subscription bans.
type renewalLockStore interface {
	RefusePlan(ctx context.Context, accountID, plan, note string, now time.Time) (bool, error)
	LockPlanRenewalForBan(ctx context.Context, accountID, plan, mode, subID, note string, banID int64, now time.Time) (bool, bool, error)
	BanSubscriptionsWithID(ctx context.Context, accountID, note string, now time.Time, locks ...billing.PlanLock) (int64, bool, error)
	PlanRenewalAllowed(ctx context.Context, accountID, plan, subID string) error
	PlanEndedAtOnce(ctx context.Context, accountID, plan string) (bool, error)
	UnlimitedRevocationEnabled() bool
	UnfinishedPlanStopsAfter(ctx context.Context, after billing.UnfinishedPlanStop, limit int, now time.Time) ([]billing.UnfinishedPlanStop, error)
	PlanStopped(ctx context.Context, accountID, plan, subID string) (bool, error)
	PlanStoppedDirect(ctx context.Context, accountID, plan, subID string) (bool, error)
	RefreshSubscriptionBans(ctx context.Context, now time.Time) error
	BannedCardsToList(ctx context.Context, listID string, refusedBefore time.Time, limit int) ([]string, error)
	ClaimBannedCardToList(ctx context.Context, listID, fingerprint string) (bool, error)
	ReleaseBannedCardClaim(ctx context.Context, listID, fingerprint string) (bool, error)
	MarkBannedCardAddRefused(ctx context.Context, listID, fingerprint string, now time.Time) error
	MarkBannedCardRemoveRefused(ctx context.Context, listID, fingerprint string, now time.Time) error
	BannedCardLists(ctx context.Context) ([]string, error)
	ReleasedCardsToUnlist(ctx context.Context, listID, activeListID string, refusedBefore time.Time, limit int) ([]string, error)
	ForgetReleasedCard(ctx context.Context, listID, fingerprint string) error
	NoteSubscriptionSignIns(ctx context.Context, accountID, rawHashes string, now time.Time) error
	NoteSubscriptionCard(ctx context.Context, accountID, fingerprint string, now time.Time) error
	RecordFailedPlanPayment(ctx context.Context, accountID, plan, subID string, periodStartMs int64, now time.Time) error
	RecordStoppedPlanSubscription(ctx context.Context, accountID, plan, subID string, now time.Time) error
	RevokeUnlimited(ctx context.Context, in billing.RevokeUnlimitedInput, now time.Time) (billing.RevokeUnlimitedResult, error)
	GetUnlimitedCardSubscription(ctx context.Context, accountID string) (billing.UnlimitedCardSubscription, bool, error)
	GetLivePassSubscription(ctx context.Context, accountID string) (billing.PassSubscriptionRow, bool, error)
	UnlimitedPeriodRunning(ctx context.Context, accountID string, now time.Time) (bool, error)
}

var _ renewalLockStore = (*billing.Store)(nil)

// LockPlanRenewal refuses one plan to the account and turns its renewal off in
// Stripe if the plan runs; the other plan stays available. The lock is written
// first, so a customer cannot turn renewal back on in between, and stays when
// Stripe fails: repeating the call, or the reconcile tick, finishes the work. A
// subscription with an unpaid period ends at once, as a Console cancel ends it.
func (s *Service) LockPlanRenewal(ctx context.Context, accountID, plan, note string) (changed bool, err error) {
	ls, ok := s.store.(renewalLockStore)
	if !ok {
		return false, ErrRenewalLockStoreUnavailable
	}
	if changed, err = ls.RefusePlan(ctx, accountID, plan, note, s.now().UTC()); err != nil {
		return false, err
	}
	// As in BanSubscriptions: finish when the caller leaves, within a limit.
	stopCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*planStopCap)
	defer cancel()
	subID, running, err := s.runningPlan(stopCtx, ls, accountID, plan)
	if err == nil && running {
		err = s.stopPlan(stopCtx, ls, accountID, plan, billing.RenewalLockModePeriodEnd, subID)
	}
	err = errors.Join(err, s.endUnfinishedPurchase(stopCtx, ls, accountID, plan))
	s.closeRefusedCheckouts(stopCtx, accountID, plan)
	return changed, err
}

// closeRefusedCheckouts ends the pages opened before a lock (of plan) or a ban
// (plan is empty). One that stays open can still be paid: that payment is
// refunded, but closing the page is kinder.
func (s *Service) closeRefusedCheckouts(ctx context.Context, accountID, plan string) {
	ss, ok := s.store.(StripeStore)
	if !ok || !s.stripeOpen() {
		return
	}
	if err := s.closeSubscriptionCheckouts(ctx, ss, accountID, plan); err != nil {
		s.cfg.Logger.Warn().Err(err).Str("account_id", accountID).Msg("open subscription checkouts not closed; a payment there is refunded")
	}
}

// BanSubscriptions switches subscriptions off for the account and stops every
// plan it has, at the end of the paid period or (mode "now") at once and
// without a refund. The ban and the locks are written first and stay when Stripe
// fails, see LockPlanRenewal: ErrStripeUpstream then means recorded, and
// Stripe is tried again. An account without a plan can be banned too.
func (s *Service) BanSubscriptions(ctx context.Context, accountID, mode, note string) (changed bool, err error) {
	ls, ok := s.store.(renewalLockStore)
	if !ok {
		return false, ErrRenewalLockStoreUnavailable
	}
	if (mode != billing.RenewalLockModePeriodEnd && mode != billing.RenewalLockModeNow) || !billing.ValidRenewalLockNote(note) {
		return false, billing.ErrPlanInvalidInput
	}
	plans := []string{billing.RenewalLockPlanUnlimited, billing.RenewalLockPlanPass}
	var locks []billing.PlanLock
	unlimitedRunning := false
	for _, plan := range plans {
		subID, running, err := s.runningPlan(ctx, ls, accountID, plan)
		if err != nil {
			return false, err
		}
		if running {
			if plan == billing.RenewalLockPlanUnlimited {
				unlimitedRunning = true
			}
			locks = append(locks, billing.PlanLock{Plan: plan, Mode: mode, StripeSubscriptionID: subID})
		}
	}
	if mode == billing.RenewalLockModeNow && unlimitedRunning && !ls.UnlimitedRevocationEnabled() {
		return false, billing.ErrUnlimitedRevocationDisabled
	}
	var banID int64
	if banID, changed, err = ls.BanSubscriptionsWithID(ctx, accountID, note, s.now().UTC(), locks...); err != nil {
		// One transaction. If only its reply was lost, retryPlanStops finds the plans.
		return false, err
	}
	// The caller leaving must not stop the work between the ban and Stripe,
	// while a finite cap prevents a degraded upstream from holding locks forever.
	stopCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*planStopCap)
	defer cancel()
	for _, plan := range plans {
		// Again, for a plan that started while the ban was written, gated on
		// this exact ban still being active so a concurrent unban leaves no
		// orphan lock. Bound each plan individually so one stalled call cannot
		// consume the whole ban budget.
		planCtx, planCancel := context.WithTimeout(stopCtx, planStopCap)
		c, pErr := s.lockAndStopPlanForBan(planCtx, ls, accountID, plan, mode, note, banID)
		planCancel()
		changed, err = changed || c, errors.Join(err, pErr)
	}
	s.closeRefusedCheckouts(stopCtx, accountID, "")
	return changed, err
}

// runningPlan returns the plan's card subscription, if it has one, and whether
// the plan runs. An incomplete subscription is an unfinished purchase, not a
// plan.
func (s *Service) runningPlan(ctx context.Context, ls renewalLockStore, accountID, plan string) (subID string, running bool, err error) {
	if plan == billing.RenewalLockPlanPass {
		sub, found, err := ls.GetLivePassSubscription(ctx, accountID)
		return sub.StripeSubscriptionID, found, err
	}
	sub, found, err := ls.GetUnlimitedCardSubscription(ctx, accountID)
	if err != nil || (found && sub.Status != "incomplete") {
		return sub.StripeSubscriptionID, found, err
	}
	running, err = ls.UnlimitedPeriodRunning(ctx, accountID, s.now().UTC())
	return "", running, err
}

// lockAndStopPlanForBan records a lock only while banID is still active, then
// stops the plan. If the ban was already lifted, it skips Stripe and leaves no
// orphan lock. ctx is the one of BanSubscriptions, which already outlives the
// caller and has a time limit.
func (s *Service) lockAndStopPlanForBan(ctx context.Context, ls renewalLockStore, accountID, plan, mode, note string, banID int64) (changed bool, err error) {
	subID, running, err := s.runningPlan(ctx, ls, accountID, plan)
	if err != nil || !running {
		return false, errors.Join(err, s.endUnfinishedPurchase(ctx, ls, accountID, plan))
	}
	locked, changed, err := ls.LockPlanRenewalForBan(ctx, accountID, plan, mode, subID, note, banID, s.now().UTC())
	if err != nil || !locked {
		return changed, err
	}
	return changed, errors.Join(s.stopPlan(ctx, ls, accountID, plan, mode, subID), s.endUnfinishedPurchase(ctx, ls, accountID, plan))
}

func (s *Service) endUnfinishedPurchase(ctx context.Context, ls renewalLockStore, accountID, plan string) error {
	if plan != billing.RenewalLockPlanUnlimited {
		return nil // the ledger knows a Pass only once it is paid
	}
	sub, found, err := ls.GetUnlimitedCardSubscription(ctx, accountID)
	if err != nil || !found || sub.Status != "incomplete" {
		return err
	}
	return s.endUnlimitedCard(ctx, accountID, stillStoppedCheck(ls, accountID, plan))
}

func stillStoppedCheck(ls renewalLockReader, accountID, plan string) func(context.Context, string) (bool, error) {
	return func(ctx context.Context, subID string) (bool, error) {
		return ls.PlanStopped(ctx, accountID, plan, subID)
	}
}

// endUnlimitedCard ends the account's Unlimited subscription and voids its open
// invoices. Until both are done the ledger shows it live, so a repeated call
// finds it again. When stillStopped is non-nil, it is checked after acquiring
// the account lock and before calling Stripe.
func (s *Service) endUnlimitedCard(ctx context.Context, accountID string, stillStopped func(context.Context, string) (bool, error)) error {
	us, sub, unlock, err := s.lockUnlimitedRenewal(ctx, accountID)
	if errors.Is(err, ErrUnlimitedNoSubscription) {
		return nil // it ended in the meantime
	}
	if err != nil {
		return err
	}
	defer unlock()
	if stillStopped != nil {
		ok, err := stillStopped(ctx, sub.StripeSubscriptionID)
		if err != nil || !ok {
			return err
		}
	}
	st, err := s.stripeClient.RetrieveSubscription(ctx, sub.StripeSubscriptionID)
	if err != nil {
		return fmt.Errorf("%w: retrieve subscription: %v", ErrStripeUpstream, err)
	}
	return s.cancelUnlimitedNow(ctx, us, st, accountID, renewalLockEventOp, false, stillStopped)
}

// stopPlan turns the plan's renewal off, or ends the plan. It can be repeated.
//
// Stops of one account may overlap (operator, webhook, retry). Every path
// re-checks that the matching lock is still active right before mutating
// Stripe or revoking, so a stale retry never cancels or revokes a plan after
// an unban or unlock. Unlimited ones wait for each other in
// lockUnlimitedRenewal, and each step can be repeated.
func (s *Service) stopPlan(ctx context.Context, ls renewalLockStore, accountID, plan, mode, subID string) error {
	now := mode == billing.RenewalLockModeNow
	stillStopped := stillStoppedCheck(ls, accountID, plan)
	if now {
		stillStopped = func(ctx context.Context, _ string) (bool, error) {
			return ls.PlanEndedAtOnce(ctx, accountID, plan)
		}
	}
	switch {
	case plan == billing.RenewalLockPlanPass:
		if subID == "" {
			return nil
		}
		return s.stopPass(ctx, accountID, subID, now, stillStopped)
	case now:
		// Stripe first: after the ledger ended the plan, a repeated call would
		// no longer find the subscription.
		// Without card plans here, a period paid from balance still ends.
		if err := s.endUnlimitedCard(ctx, accountID, stillStopped); err != nil && (subID != "" || !errors.Is(err, ErrUnlimitedCardUnavailable)) {
			return err
		}
		if ok, err := stillStopped(ctx, subID); err != nil || !ok {
			return err
		}
		_, err := ls.RevokeUnlimited(ctx, billing.RevokeUnlimitedInput{AccountID: accountID, Reason: billing.UnlimitedRevokeReasonOperatorAbuse}, s.now().UTC())
		if errors.Is(err, billing.ErrUnlimitedNotActive) {
			err = nil // it had no period to end
		}
		return err
	case subID == "":
		return nil // a period paid from balance does not renew by itself
	}
	err := s.cancelUnlimitedRenewal(ctx, accountID, renewalLockEventOp, stillStopped)
	if errors.Is(err, ErrUnlimitedNoSubscription) {
		err = nil // it ended in the meantime
	}
	return err
}

// stopPass turns off the renewal of a Pass. It ends the Pass at once when atOnce
// is set or its current period is unpaid: Stripe would keep retrying that
// payment.
func (s *Service) stopPass(ctx context.Context, accountID, subID string, atOnce bool, stillStopped func(context.Context, string) (bool, error)) error {
	modeNow := atOnce
	ps, _, ok := s.passCard()
	if !ok {
		return ErrPassCardUnavailable
	}
	defer s.lockPassStop(accountID)()
	if stillStopped != nil {
		active, err := stillStopped(ctx, subID)
		if err != nil || !active {
			return err
		}
	}
	st, err := s.stripeClient.RetrieveSubscription(ctx, subID)
	if err != nil {
		return fmt.Errorf("%w: retrieve pass subscription: %v", ErrStripeUpstream, err)
	}
	if acct, _, ok := passSubscriptionAccount(st); !ok || acct != accountID {
		return fmt.Errorf("prepaid: pass subscription %s does not belong to account %s", subID, accountID)
	}
	if !atOnce && stripeSubscriptionLive(st.Status) {
		if st, atOnce, err = s.turnRenewalOff(ctx, st, stillStopped); err != nil {
			return err
		}
		if !atOnce && stripeSubscriptionLive(st.Status) {
			return s.syncPassSubscription(ctx, ps, st)
		}
	}
	if stillStopped != nil {
		ok, err := stillStopped(ctx, st.ID)
		if err != nil || !ok {
			return err
		}
	}
	if !modeNow {
		if err := s.recordFailedPlanPayment(ctx, st, accountID, billing.RenewalLockPlanPass); err != nil {
			return err
		}
	}
	if err := s.recordStoppedPlanSubscription(ctx, accountID, billing.RenewalLockPlanPass, st.ID); err != nil {
		return err
	}
	if st, err = s.endUnlimitedSubscriptionNow(ctx, st); err != nil {
		return err
	}
	if err := s.voidOpenUnlimitedInvoices(ctx, st.ID); err != nil {
		return err
	}
	return s.syncPassSubscription(ctx, ps, st)
}

// passUndoStore is the billing.Store surface of an undone nonstop non-renewal.
type passUndoStore interface {
	UndoPassNonstopNonRenewal(ctx context.Context, accountID string, exemptUntil time.Time, note string, now time.Time) (billing.PassNonRenewalUndo, error)
	RecordPassRenewalRestored(ctx context.Context, id int64, now time.Time) error
	RecordPassRenewalDeclined(ctx context.Context, subID string) error
}

var _ passUndoStore = (*billing.Store)(nil)

// ErrPassNotResumable: the undo is saved, but this Pass cannot renew again.
var ErrPassNotResumable = errors.New("prepaid: pass renewal cannot be turned back on")

// ErrPassDeepPace: the undo is saved, but renewal stays off at the deep pace.
var ErrPassDeepPace = errors.New("prepaid: pass is at the deep pace")

// lockPassStop keeps changes of the account's Pass renewal apart in this process.
func (s *Service) lockPassStop(accountID string) (unlock func()) {
	v, _ := s.passStopLocks.LoadOrStore(strings.TrimSpace(accountID), &sync.Mutex{})
	mu := v.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock
}

// UndoPassNonstopNonRenewal lifts a non-renewal by the nonstop rule and turns
// renewal back on in Stripe if it was on before the decision. The ledger is
// written first and stays when Stripe fails: repeating the call finishes it.
func (s *Service) UndoPassNonstopNonRenewal(ctx context.Context, accountID string, exemptUntil time.Time, note string) (changed bool, err error) {
	us, ok := s.store.(passUndoStore)
	if !ok {
		return false, ErrRenewalLockStoreUnavailable
	}
	// Held from the ledger to Stripe, so a stop or a cancel by the customer comes
	// either before the undo, which then sees it, or after it and wins.
	defer s.lockPassStop(accountID)()
	undo, err := us.UndoPassNonstopNonRenewal(ctx, accountID, exemptUntil, note, s.now().UTC())
	if err == nil && undo.Ended {
		err = ErrPassNotResumable
	} else if err == nil && undo.Deep {
		err = ErrPassDeepPace
	}
	if err != nil || !undo.TurnRenewalOn {
		return undo.Changed, err
	}
	stripeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), planStopCap)
	defer cancel()
	if err := s.resumePass(stripeCtx, accountID, undo.SubscriptionID); err != nil {
		return undo.Changed, err
	}
	return undo.Changed, us.RecordPassRenewalRestored(stripeCtx, undo.ID, s.now().UTC())
}

// resumePass clears cancel_at_period_end on a paid, running Pass. The caller
// holds lockPassStop, so a stop that comes later turns renewal off again.
func (s *Service) resumePass(ctx context.Context, accountID, subID string) error {
	ps, ss, ok := s.passCard()
	ls, lok := s.store.(renewalLockStore)
	if !ok || !lok || ss == nil {
		return ErrPassCardUnavailable
	}
	// A later charge must be one that the account may make.
	bal, err := s.store.PrepaidBalanceFor(ctx, accountID)
	if err != nil {
		return err
	}
	if bal.StripeBlocked() {
		return fmt.Errorf("%w: %w", ErrPassNotResumable, billing.ErrStripeAccountFrozen)
	}
	if err := ss.CardPaymentsAllowed(ctx, accountID); errors.Is(err, billing.ErrStripeAccountFrozen) || errors.Is(err, billing.ErrStripeCardsDisabled) {
		return fmt.Errorf("%w: %w", ErrPassNotResumable, err)
	} else if err != nil {
		return err
	}
	st, err := s.stripeClient.RetrieveSubscription(ctx, subID)
	if err != nil {
		return fmt.Errorf("%w: retrieve pass subscription: %v", ErrStripeUpstream, err)
	}
	if acct, _, ok := passSubscriptionAccount(st); !ok || acct != accountID {
		return fmt.Errorf("prepaid: pass subscription %s does not belong to account %s", subID, accountID)
	}
	if st.Status != "active" || (st.CancelAt > 0 && (!st.CancelAtPeriodEnd || st.CancelAt != st.CurrentPeriodEnd)) {
		return ErrPassNotResumable
	}
	if err := ls.PlanRenewalAllowed(ctx, accountID, billing.RenewalLockPlanPass, subID); err != nil {
		return err
	}
	if st.CancelAtPeriodEnd {
		if st, err = s.stripeClient.SetSubscriptionCancelAtPeriodEnd(ctx, subID, false); err != nil {
			return fmt.Errorf("%w: resume pass: %v", ErrStripeUpstream, err)
		}
	}
	return s.syncPassSubscription(ctx, ps, st)
}

// turnRenewalOff sets cancel_at_period_end on the live subscription st, unless
// it is set already. unpaid reports that the current period is not paid: Stripe
// would still collect it, so the caller must end the subscription at once. It is
// checked before the write and again after it, because a new period may begin in
// between.
func (s *Service) turnRenewalOff(ctx context.Context, st stripeSubscription, stillStopped func(context.Context, string) (bool, error)) (_ stripeSubscription, unpaid bool, err error) {
	if unpaid, err = s.renewalUnpaid(ctx, st); err != nil || unpaid || st.CancelAtPeriodEnd {
		return st, unpaid, err
	}
	if stillStopped != nil {
		ok, err := stillStopped(ctx, st.ID)
		if err != nil || !ok {
			return st, false, err
		}
	}
	off, err := s.stripeClient.SetSubscriptionCancelAtPeriodEnd(ctx, st.ID, true)
	if err != nil {
		return st, false, fmt.Errorf("%w: turn renewal off: %v", ErrStripeUpstream, err)
	}
	unpaid, err = s.renewalUnpaid(ctx, off)
	return off, unpaid, err
}

// renewalUnpaid reports whether Stripe still collects the current period of st.
// It charges a renewal about an hour after the period began.
func (s *Service) renewalUnpaid(ctx context.Context, st stripeSubscription) (bool, error) {
	if unlimitedCancelNowStatus(st.Status) {
		return true, nil
	}
	return s.unlimitedCurrentPeriodUnpaid(ctx, st)
}

// recordFailedPlanPayment keeps, before a stop ends st, that its last payment
// failed: the customer's email says so. Afterwards Stripe only shows an ended
// subscription.
func (s *Service) recordFailedPlanPayment(ctx context.Context, st stripeSubscription, accountID, plan string) error {
	ls, ok := s.store.(renewalLockStore)
	if !ok || st.ID == "" || (st.Status != "past_due" && st.Status != "unpaid") {
		return nil
	}
	return ls.RecordFailedPlanPayment(ctx, accountID, plan, st.ID, stripeSecToMs(st.CurrentPeriodStart), s.now().UTC())
}

// recordStoppedPlanSubscription keeps, before an operator, automatic Pass, or
// matched lock ends subID, that Malibu stopped it, so late payments are
// refunded without a strike even after a lock is released or matching is turned
// off.
func (s *Service) recordStoppedPlanSubscription(ctx context.Context, accountID, plan, subID string) error {
	ls, ok := s.store.(renewalLockStore)
	if !ok || accountID == "" || subID == "" {
		return nil
	}
	return ls.RecordStoppedPlanSubscription(ctx, accountID, plan, subID, s.now().UTC())
}

// startPlanStopRetry repeats, beside the tick, the stops that Stripe or the
// ledger did not finish, so a failure never leaves a plan renewing.
func (s *Service) startPlanStopRetry(ctx context.Context) {
	ls, ok := s.store.(renewalLockStore)
	if !ok || !s.planStops.TryLock() {
		return
	}
	// planStopsRetryAt is used only here and in retryPlanStops, under planStops,
	// which is held until the pass ends. ctx ends with the service, not the tick.
	now := s.now()
	if now.Before(s.planStopsRetryAt) {
		s.planStops.Unlock()
		return
	}
	s.planStopsRetryAt = now.Add(planStopRetryWait)
	s.background.Add(1)
	go func() {
		defer s.background.Done()
		defer s.planStops.Unlock()
		// First, so that the plans it locks on matched accounts stop in this pass.
		refreshCtx, refreshCancel := context.WithTimeout(ctx, planStopPassCap)
		defer refreshCancel()
		if err := ls.RefreshSubscriptionBans(refreshCtx, s.now().UTC()); err != nil && ctx.Err() == nil {
			s.cfg.Logger.Warn().Err(err).Msg("subscription bans not refreshed")
		}
		s.retryPlanStops(ctx, ls)
		s.syncBannedCards(ctx, ls, strings.TrimSpace(s.cfg.Stripe.SubscriptionBanCardListID))
	}()
}

func (s *Service) retryPlanStops(parentCtx context.Context, ls renewalLockStore) {
	ctx, cancel := context.WithTimeout(parentCtx, s.planStopBudget)
	defer cancel()
	now := s.now().UTC()
	startedEmpty := s.planStopsCursor.AccountID == ""
	list, err := ls.UnfinishedPlanStopsAfter(ctx, s.planStopsCursor, planStopRetryBatch, now)
	if err == nil && len(list) == 0 && s.planStopsCursor.AccountID != "" {
		s.planStopsCursor = billing.UnfinishedPlanStop{}
		startedEmpty = true
		list, err = ls.UnfinishedPlanStopsAfter(ctx, s.planStopsCursor, planStopRetryBatch, now)
	}
	if err != nil {
		if ctx.Err() == nil {
			s.cfg.Logger.Warn().Err(err).Msg("unfinished plan stops lookup failed")
			s.planStopsRetryAt = time.Time{} // the next tick looks again
		}
		return
	}
	for _, u := range list {
		if ctx.Err() != nil {
			if parentCtx.Err() == nil {
				s.planStopsRetryAt = s.now().Add(planStopRetryShort)
			}
			return
		}
		// Advance cursor past u before the call so even a slow stop that eats
		// the rest of the pass budget does not pin the next pass on u.
		s.planStopsCursor = u
		callCtx, done := context.WithTimeout(ctx, planStopCap)
		err := s.stopPlan(callCtx, ls, u.AccountID, u.Plan, u.Mode, u.StripeSubscriptionID)
		done()
		event := s.cfg.Logger.Info()
		if err != nil {
			if s.planStopFailures == nil {
				s.planStopFailures = map[billing.UnfinishedPlanStop]int{}
			}
			s.planStopFailures[u]++
			event = s.cfg.Logger.Warn()
			if s.planStopFailures[u] >= planStopErrorAfter {
				event = s.cfg.Logger.Error()
			}
			event = event.Err(err).Int("failures", s.planStopFailures[u])
		} else {
			delete(s.planStopFailures, u)
		}
		event.Str("account_id", u.AccountID).Str("plan", u.Plan).Str("mode", u.Mode).Str("subscription_id", u.StripeSubscriptionID).Msg("repeated an unfinished plan stop")
	}
	if ctx.Err() != nil && parentCtx.Err() == nil {
		s.planStopsRetryAt = s.now().Add(planStopRetryShort)
	}
	if len(list) < planStopRetryBatch {
		s.planStopsCursor = billing.UnfinishedPlanStop{}
		if startedEmpty && len(s.planStopFailures) > 0 {
			active := make(map[billing.UnfinishedPlanStop]struct{}, len(list))
			for _, u := range list {
				active[u] = struct{}{}
			}
			for k := range s.planStopFailures {
				if _, ok := active[k]; !ok {
					delete(s.planStopFailures, k)
				}
			}
		}
	}
}

// noteSignIns records the sign-ins sent with a plan request. On error the plan
// must not be sold.
func (s *Service) noteSignIns(ctx context.Context, r *http.Request, accountID string) error {
	vals := r.Header.Values(SignInHashesHeader)
	ls, ok := s.store.(renewalLockStore)
	if !ok || len(vals) == 0 {
		return nil
	}
	raw := strings.Join(vals, ",")
	if len(vals) == 1 && raw == "" {
		return nil
	}
	return ls.NoteSubscriptionSignIns(ctx, accountID, raw, s.now().UTC())
}

// noteSubscriptionCard matches the card of a subscription payment, which is
// known only now, with the cards of banned accounts.
func (s *Service) noteSubscriptionCard(ctx context.Context, accountID, fingerprint string) error {
	ls, ok := s.store.(renewalLockStore)
	if !ok {
		return nil
	}
	return ls.NoteSubscriptionCard(ctx, accountID, fingerprint, s.now().UTC())
}

// subscriptionCheckoutRefused reports whether a first Unlimited payment came
// from an account that may not have the plan: its page was opened before the
// ban or the lock, or the card is a banned one. It also ends the subscription
// when an earlier delivery only got as far as the refund.
// MintUnlimitedSubscriptionInvoice checks again in its transaction, as
// CheckAndMintPassInvoice does for a Pass.
func (s *Service) subscriptionCheckoutRefused(ctx context.Context, us UnlimitedCardStore, accountID, fingerprint, invoiceID string) (bool, error) {
	ls, ok := s.store.(renewalLockStore)
	if !ok {
		return false, nil
	}
	if err := s.noteSubscriptionCard(ctx, accountID, fingerprint); err != nil {
		return false, err
	}
	err := ls.PlanRenewalAllowed(ctx, accountID, billing.RenewalLockPlanUnlimited, "")
	if _, _, refused := billing.PlanRefusal(err); !refused {
		return false, err
	}
	// A replayed event of a payment that started a plan before the decision.
	grant, err := us.GetUnlimitedInvoiceGrant(ctx, invoiceID)
	return err == nil && (!grant.Found || !grant.Granted), err
}

// recheckNewSubscription refuses a page for plan made while the ban or the lock
// began, as recheckNewCheckout does for a card pause.
func (s *Service) recheckNewSubscription(ctx context.Context, ss StripeStore, accountID, plan, sessionID string) error {
	ls, ok := s.store.(renewalLockStore)
	if !ok {
		return nil
	}
	err := ls.PlanRenewalAllowed(ctx, accountID, plan, "")
	if err == nil {
		return nil
	}
	if cErr := s.closeCheckout(ctx, ss, sessionID); cErr != nil {
		s.cfg.Logger.Warn().Err(cErr).Str("account_id", accountID).Msg("new subscription checkout not closed; its page is not returned and ends on its own")
	}
	return err
}

type renewalLockReader interface {
	PlanStopped(ctx context.Context, accountID, plan, subID string) (bool, error)
}

// reapplyRenewalLock stops a locked subscription again when Stripe reports it
// as renewing, whoever turned that on, or as collecting an unpaid period: then
// it ends at once and voids its open invoices, as stopPlan ends it. The caller
// writes the returned state to the ledger. On an error the ledger must keep the
// old state, so that the stop stays unfinished there.
func (s *Service) reapplyRenewalLock(ctx context.Context, locks renewalLockReader, st stripeSubscription, accountID, plan string) (stripeSubscription, error) {
	// Stripe refuses this change on an incomplete subscription; its next event
	// comes when it is paid.
	if !stripeSubscriptionLive(st.Status) || strings.HasPrefix(st.Status, "incomplete") {
		return st, nil
	}
	stillStopped := stillStoppedCheck(locks, accountID, plan)
	if ok, err := stillStopped(ctx, st.ID); err != nil || !ok {
		return st, err
	}
	renewing := !st.CancelAtPeriodEnd
	st, unpaid, err := s.turnRenewalOff(ctx, st, stillStopped)
	if err != nil {
		return st, err
	}
	if unpaid {
		if ok, err := stillStopped(ctx, st.ID); err != nil || !ok {
			return st, err
		}
		if err = s.recordFailedPlanPayment(ctx, st, accountID, plan); err != nil {
			return st, err
		}
		if err = s.recordStoppedPlanSubscription(ctx, accountID, plan, st.ID); err != nil {
			return st, err
		}
		if st, err = s.endUnlimitedSubscriptionNow(ctx, st); err != nil {
			return st, err
		}
		if err = s.voidOpenUnlimitedInvoices(ctx, st.ID); err != nil {
			return st, err
		}
	}
	if (renewing || unpaid) && (st.CancelAtPeriodEnd || !stripeSubscriptionLive(st.Status)) {
		s.cfg.Logger.Warn().Str("subscription_id", st.ID).Str("account_id", accountID).Str("plan", plan).Bool("ended", unpaid && !stripeSubscriptionLive(st.Status)).Msg("locked subscription was renewing; stopped again")
	}
	return st, nil
}
