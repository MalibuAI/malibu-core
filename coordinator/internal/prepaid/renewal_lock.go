package prepaid

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"strings"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/billing"
)

// ErrRenewalLockNoPlan: the account has no running plan to stop renewing.
var ErrRenewalLockNoPlan = errors.New("prepaid: no running plan to lock")

const (
	// renewalLockEventOp names an operator's non-renewal in the subscription
	// event log, next to the Console's "cancel" and "resume".
	renewalLockEventOp = "operator_nonrenewal"
	// malibuProductMetadataKey marks the Checkout pages that start a card
	// subscription (Unlimited or Pass).
	malibuProductMetadataKey = "malibu_product"

	planStopRetryBatch = 100
	planStopRetryWait  = 10 * time.Minute
	planStopPassCap    = 2 * time.Minute
	planStopCap        = 30 * time.Second // one stop of a pass
)

// renewalLockStore is the billing.Store surface of operator renewal locks and
// subscription bans.
type renewalLockStore interface {
	LockPlanRenewal(ctx context.Context, accountID, plan, source, mode, subID, note string, now time.Time) (bool, error)
	BanSubscriptions(ctx context.Context, accountID, note string, now time.Time, locks ...billing.PlanLock) (bool, error)
	PlanRenewalAllowed(ctx context.Context, accountID, plan, subID string) error
	UnfinishedPlanStops(ctx context.Context, limit int, now time.Time) ([]billing.UnfinishedPlanStop, error)
	RevokeUnlimited(ctx context.Context, in billing.RevokeUnlimitedInput, now time.Time) (billing.RevokeUnlimitedResult, error)
	GetUnlimitedCardSubscription(ctx context.Context, accountID string) (billing.UnlimitedCardSubscription, bool, error)
	GetLivePassSubscription(ctx context.Context, accountID string) (billing.PassSubscriptionRow, bool, error)
	UnlimitedPeriodRunning(ctx context.Context, accountID string, now time.Time) (bool, error)
}

var _ renewalLockStore = (*billing.Store)(nil)

// LockPlanRenewal records an operator's decision not to renew one plan of the
// account and turns its renewal off in Stripe. The lock is written first, so a
// customer cannot turn renewal back on in between, and stays when Stripe
// fails: repeating the call, or the reconcile tick, finishes the work. A
// subscription with an unpaid period ends at once, as a Console cancel ends it.
//
// With ban, the account can have no plan any more: every plan stops renewing.
func (s *Service) LockPlanRenewal(ctx context.Context, accountID, plan, note string, ban bool) (changed bool, err error) {
	ls, ok := s.store.(renewalLockStore)
	if !ok {
		return false, ErrUnlimitedCardUnavailable
	}
	if !billing.ValidRenewalLockPlan(plan) {
		return false, billing.ErrPlanInvalidInput
	}
	_, running, err := s.runningPlan(ctx, ls, accountID, plan)
	if err != nil {
		return false, err
	}
	if !running {
		// Repeating the call after the plan ended is still a no-op.
		err := ls.PlanRenewalAllowed(ctx, accountID, plan, "")
		if _, _, refused := billing.PlanRefusal(err); refused {
			return false, nil
		}
		if err == nil {
			err = ErrRenewalLockNoPlan
		}
		return false, err
	}
	if ban {
		return s.BanSubscriptions(ctx, accountID, billing.RenewalLockModePeriodEnd, note)
	}
	changed, err = s.lockAndStopPlan(ctx, ls, accountID, plan, billing.RenewalLockModePeriodEnd, note)
	s.closeRefusedCheckouts(context.WithoutCancel(ctx), accountID, plan)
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
		return false, ErrUnlimitedCardUnavailable
	}
	if mode != billing.RenewalLockModePeriodEnd && mode != billing.RenewalLockModeNow {
		return false, billing.ErrPlanInvalidInput
	}
	plans := []string{billing.RenewalLockPlanUnlimited, billing.RenewalLockPlanPass}
	var locks []billing.PlanLock
	for _, plan := range plans {
		subID, running, err := s.runningPlan(ctx, ls, accountID, plan)
		if err != nil {
			return false, err
		}
		if running {
			locks = append(locks, billing.PlanLock{Plan: plan, Mode: mode, StripeSubscriptionID: subID})
		}
	}
	if changed, err = ls.BanSubscriptions(ctx, accountID, note, s.now().UTC(), locks...); err != nil {
		// One transaction. If only its reply was lost, retryPlanStops finds the plans.
		return false, err
	}
	// The caller leaving must not stop the work between the ban and Stripe.
	ctx = context.WithoutCancel(ctx)
	for _, plan := range plans {
		// Again, for a plan that started while the ban was written.
		c, pErr := s.lockAndStopPlan(ctx, ls, accountID, plan, mode, note)
		changed, err = changed || c, errors.Join(err, pErr)
	}
	s.closeRefusedCheckouts(ctx, accountID, "")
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

// lockAndStopPlan locks the plan and stops it. Without a running plan it only
// ends an unfinished purchase; a payment that still arrives is refunded.
func (s *Service) lockAndStopPlan(ctx context.Context, ls renewalLockStore, accountID, plan, mode, note string) (changed bool, err error) {
	subID, running, err := s.runningPlan(ctx, ls, accountID, plan)
	if err != nil || !running {
		return false, errors.Join(err, s.endUnfinishedPurchase(ctx, ls, accountID, plan))
	}
	if changed, err = ls.LockPlanRenewal(ctx, accountID, plan, billing.RenewalLockSourceOperator, mode, subID, note, s.now().UTC()); err != nil {
		return changed, err
	}
	ctx = context.WithoutCancel(ctx)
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
	return s.endUnlimitedCard(ctx, accountID)
}

// endUnlimitedCard ends the account's Unlimited subscription and voids its open
// invoices. Until both are done the ledger shows it live, so a repeated call
// finds it again.
func (s *Service) endUnlimitedCard(ctx context.Context, accountID string) error {
	us, sub, unlock, err := s.lockUnlimitedRenewal(ctx, accountID)
	if errors.Is(err, ErrUnlimitedNoSubscription) {
		return nil // it ended in the meantime
	}
	if err != nil {
		return err
	}
	defer unlock()
	st, err := s.stripeClient.RetrieveSubscription(ctx, sub.StripeSubscriptionID)
	if err != nil {
		return fmt.Errorf("%w: retrieve subscription: %v", ErrStripeUpstream, err)
	}
	return s.cancelUnlimitedNow(ctx, us, st, accountID, renewalLockEventOp)
}

// stopPlan turns the plan's renewal off, or ends the plan. It can be repeated.
//
// Stops of one account may overlap (operator, webhook, retry). Unlimited ones
// wait for each other in lockUnlimitedRenewal, and each step can be repeated:
// Stripe keeps the state it is in, an ended subscription is not ended again, and
// a second RevokeUnlimited finds no period (ErrUnlimitedNotActive).
func (s *Service) stopPlan(ctx context.Context, ls renewalLockStore, accountID, plan, mode, subID string) error {
	now := mode == billing.RenewalLockModeNow
	switch {
	case plan == billing.RenewalLockPlanPass:
		if subID == "" {
			return nil
		}
		return s.stopPass(ctx, subID, now)
	case now:
		// Stripe first: after the ledger ended the plan, a repeated call would
		// no longer find the subscription.
		// Without card plans here, a period paid from balance still ends.
		if err := s.endUnlimitedCard(ctx, accountID); err != nil && (subID != "" || !errors.Is(err, ErrUnlimitedCardUnavailable)) {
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
	err := s.cancelUnlimitedRenewal(ctx, accountID, renewalLockEventOp)
	if errors.Is(err, ErrUnlimitedNoSubscription) {
		err = nil // it ended in the meantime
	}
	return err
}

// stopPass turns off the renewal of a Pass. It ends the Pass at once when atOnce
// is set or its current period is unpaid: Stripe would keep retrying that
// payment.
func (s *Service) stopPass(ctx context.Context, subID string, atOnce bool) error {
	ps, _, ok := s.passCard()
	if !ok {
		return ErrPassCardUnavailable
	}
	st, err := s.stripeClient.RetrieveSubscription(ctx, subID)
	if err != nil {
		return fmt.Errorf("%w: retrieve pass subscription: %v", ErrStripeUpstream, err)
	}
	if !atOnce && !unlimitedCancelNowStatus(st.Status) {
		// Stripe charges a renewal about an hour after the period began.
		if atOnce, err = s.unlimitedCurrentPeriodUnpaid(ctx, st); err != nil {
			return err
		}
	} else {
		atOnce = true
	}
	if !atOnce && stripeSubscriptionLive(st.Status) {
		return s.SetPassCancelAtPeriodEnd(ctx, subID, true)
	}
	if st, err = s.endUnlimitedSubscriptionNow(ctx, st); err != nil {
		return err
	}
	if err := s.voidOpenUnlimitedInvoices(ctx, st.ID); err != nil {
		return err
	}
	return s.syncPassSubscription(ctx, ps, st)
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
		s.retryPlanStops(ctx, ls)
	}()
}

func (s *Service) retryPlanStops(ctx context.Context, ls renewalLockStore) {
	ctx, cancel := context.WithTimeout(ctx, planStopPassCap)
	defer cancel()
	list, err := ls.UnfinishedPlanStops(ctx, planStopRetryBatch, s.now().UTC())
	if err != nil {
		if ctx.Err() == nil {
			s.cfg.Logger.Warn().Err(err).Msg("unfinished plan stops lookup failed")
			s.planStopsRetryAt = time.Time{} // the next tick looks again
		}
		return
	}
	// A banned account's plan is listed for "now" and for "period_end"; "now"
	// does both. The order changes, so slow stops do not keep others waiting.
	now := map[string]bool{}
	for _, u := range list {
		if u.Mode == billing.RenewalLockModeNow {
			now[u.AccountID+"/"+u.Plan] = true
		}
	}
	rand.Shuffle(len(list), func(i, j int) { list[i], list[j] = list[j], list[i] })
	for _, u := range list {
		if ctx.Err() != nil {
			return
		}
		if u.Mode != billing.RenewalLockModeNow && now[u.AccountID+"/"+u.Plan] {
			continue
		}
		callCtx, done := context.WithTimeout(ctx, planStopCap)
		err := s.stopPlan(callCtx, ls, u.AccountID, u.Plan, u.Mode, u.StripeSubscriptionID)
		done()
		event := s.cfg.Logger.Info()
		if err != nil {
			event = s.cfg.Logger.Warn().Err(err)
		}
		event.Str("account_id", u.AccountID).Str("plan", u.Plan).Str("mode", u.Mode).Str("subscription_id", u.StripeSubscriptionID).Msg("repeated an unfinished plan stop")
	}
}

// subscriptionCheckoutRefused reports whether a first Unlimited payment came
// from an account that may not have the plan: its page was opened before the
// ban or the lock. It also ends the subscription when an earlier delivery only
// got as far as the refund. MintUnlimitedSubscriptionInvoice checks again in its
// transaction, as CheckAndMintPassInvoice does for a Pass.
func (s *Service) subscriptionCheckoutRefused(ctx context.Context, us UnlimitedCardStore, accountID, invoiceID string) (bool, error) {
	ls, ok := s.store.(renewalLockStore)
	if !ok {
		return false, nil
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

// enforceUnlimitedRenewalLock turns renewal off again when Stripe reports a
// locked subscription as renewing, whoever turned it on.
func (s *Service) enforceUnlimitedRenewalLock(ctx context.Context, us UnlimitedCardStore, st stripeSubscription, accountID string) (stripeSubscription, error) {
	st, changed, err := s.reapplyRenewalLock(ctx, us, st, accountID, billing.RenewalLockPlanUnlimited)
	if err != nil || !changed {
		return st, err
	}
	return st, s.syncUnlimitedSubscriptionRow(ctx, us, st, accountID, 0)
}

type renewalLockReader interface {
	PlanRenewalAllowed(ctx context.Context, accountID, plan, subID string) error
}

func (s *Service) reapplyRenewalLock(ctx context.Context, locks renewalLockReader, st stripeSubscription, accountID, plan string) (stripeSubscription, bool, error) {
	// Stripe refuses this change on an incomplete subscription; its next event
	// comes when it is paid.
	if st.CancelAtPeriodEnd || !stripeSubscriptionLive(st.Status) || strings.HasPrefix(st.Status, "incomplete") {
		return st, false, nil
	}
	err := locks.PlanRenewalAllowed(ctx, accountID, plan, st.ID)
	if _, _, refused := billing.PlanRefusal(err); !refused {
		return st, false, err
	}
	off, err := s.stripeClient.SetSubscriptionCancelAtPeriodEnd(ctx, st.ID, true)
	if err != nil {
		return st, false, fmt.Errorf("%w: reapply renewal lock: %v", ErrStripeUpstream, err)
	}
	s.cfg.Logger.Warn().Str("subscription_id", st.ID).Str("account_id", accountID).Str("plan", plan).Msg("locked subscription was set to renew; renewal turned off again")
	return off, true, nil
}
