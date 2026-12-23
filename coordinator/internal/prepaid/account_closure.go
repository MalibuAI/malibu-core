package prepaid

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/billing"
)

const (
	accountClosuresPerTick  = 5
	accountClosureCallLimit = 10 * time.Second
	accountClosureStepLimit = 2 * time.Second
	// A Stripe that does not answer must leave time for the erasure.
	accountClosureCancelLimit = 3 * time.Second
)

// ClosureStep is one part of an account closure in another store. Run must be
// idempotent; the erasure waits until it succeeds.
type ClosureStep struct {
	Name string
	Run  func(ctx context.Context, accountID string) error
}

// AccountClosureStore is optionally implemented by billing.Store to close
// accounts for good (SPEC-005 §2.1h).
type AccountClosureStore interface {
	PreviewAccountClosure(ctx context.Context, accountID string, now time.Time) (billing.AccountClosurePreview, error)
	CloseAccount(ctx context.Context, accountID string, now time.Time) (billing.AccountClosure, error)
	EraseClosedAccount(ctx context.Context, accountID string, now time.Time) (billing.AccountClosure, error)
	ClosureOpenCheckouts(ctx context.Context, accountID string, now time.Time) ([]billing.CardTopUpReservation, error)
	ReleaseCardTopUp(ctx context.Context, id, sessionID string, now time.Time) error
	ClosureStripeObjects(ctx context.Context, accountID string) (customers, liveSubscriptions []string, err error)
	MarkClosureStripeDone(ctx context.Context, accountID string, now time.Time) error
	DeferAccountClosure(ctx context.Context, accountID, lastError string, now time.Time) error
	DueAccountClosures(ctx context.Context, now time.Time, limit int) ([]string, error)
}

func (s *Service) accountClosureStore(w http.ResponseWriter) (AccountClosureStore, bool) {
	cs, ok := s.store.(AccountClosureStore)
	if !ok {
		s.accountClosureUnavailable(w)
	}
	return cs, ok
}

func (s *Service) accountClosureUnavailable(w http.ResponseWriter) {
	writeError(w, http.StatusServiceUnavailable, "server_error", "account_closure_unavailable", "Account deletion is unavailable; retry shortly")
}

func (s *Service) previewAccountClosure(w http.ResponseWriter, r *http.Request, accountID string) {
	cs, ok := s.accountClosureStore(w)
	if !ok {
		return
	}
	p, err := cs.PreviewAccountClosure(r.Context(), accountID, s.now().UTC())
	if err != nil {
		s.cfg.Logger.Warn().Err(err).Str("account_id", accountID).Msg("account closure preview failed")
		s.accountClosureUnavailable(w)
		return
	}
	blockers := p.Blockers
	if blockers == nil {
		blockers = []string{}
	}
	body := map[string]any{
		"closed":                p.Closed,
		"unspent_balance":       formatUSDC(p.UnspentPaidCredits),
		"unspent_crypto":        formatUSDC(p.UnspentCryptoCredits),
		"promo_credit":          formatUSDC(p.PromoCredits),
		"affiliate_unpaid":      formatUSDC(p.AffiliateUnpaidCredits),
		"seller_unpaid":         formatUSDC(p.SellerUnpaidCredits),
		"amount_owed":           formatUSDC(p.ClawbackOwedCredits),
		"subscription_active":   p.PlanActive,
		"subscription_ends_utc": "",
		"open_dispute":          p.OpenDispute,
		"blockers":              blockers,
	}
	if p.PlanEndsMs > 0 {
		body["subscription_ends_utc"] = time.UnixMilli(p.PlanEndsMs).UTC().Format(time.RFC3339)
	}
	writeJSON(w, http.StatusOK, body)
}

// closeAccount closes the account at once and starts the clean-up. The
// gateway has checked the blockers. The answer does not wait for
// a Stripe outage: tick finishes what is left.
func (s *Service) closeAccount(w http.ResponseWriter, r *http.Request, accountID string) {
	cs, ok := s.accountClosureStore(w)
	if !ok {
		return
	}
	closure, err := cs.CloseAccount(r.Context(), accountID, s.now().UTC())
	if err != nil {
		s.cfg.Logger.Warn().Err(err).Str("account_id", accountID).Msg("account closure failed")
		s.accountClosureUnavailable(w)
		return
	}
	closure = s.finishAccountClosure(r.Context(), cs, closure)
	writeJSON(w, http.StatusOK, map[string]any{
		"closed_at_utc": closure.ClosedAtUTC,
		"records_held":  closure.RecordsHeld,
		"erased":        closure.Erased,
		"complete":      closure.Erased && closure.StripeDone,
	})
}

func (s *Service) reconcileAccountClosures(ctx context.Context, cs AccountClosureStore) {
	due, err := cs.DueAccountClosures(ctx, s.now().UTC(), accountClosuresPerTick)
	if err != nil {
		if ctx.Err() == nil {
			s.cfg.Logger.Warn().Err(err).Msg("account closures lookup failed")
		}
		return
	}
	for _, accountID := range due {
		if ctx.Err() != nil {
			return
		}
		s.finishAccountClosure(ctx, cs, billing.AccountClosure{AccountID: accountID})
	}
}

// finishAccountClosure cancels the subscriptions and the unpaid checkouts, runs
// the closure steps, erases the local data, then deletes the Stripe customers.
// Every step is idempotent; a failed or held one is deferred for tick. An open
// card dispute holds the erasure and the Stripe customer, but never the
// cancellations.
func (s *Service) finishAccountClosure(ctx context.Context, cs AccountClosureStore, c billing.AccountClosure) billing.AccountClosure {
	ctx, cancel := context.WithTimeout(ctx, accountClosureCallLimit)
	defer cancel()
	fail := func(code string, err error) billing.AccountClosure {
		s.cfg.Logger.Warn().Err(err).Str("account_id", c.AccountID).Str("step", code).Msg("account closure step unfinished; retrying")
		// The step may have used up the deadline; the retry must be recorded.
		dctx, dcancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer dcancel()
		if dErr := cs.DeferAccountClosure(dctx, c.AccountID, code, s.now().UTC()); dErr != nil {
			s.cfg.Logger.Warn().Err(dErr).Str("account_id", c.AccountID).Msg("account closure retry not recorded")
		}
		return c
	}
	cancelCtx, cancelDone := context.WithTimeout(ctx, accountClosureCancelLimit)
	cancelErr := s.cancelClosedSubscriptions(cancelCtx, cs, c.AccountID)
	expireErr := s.expireClosedCheckouts(cancelCtx, cs, c.AccountID)
	cancelDone()
	for _, step := range s.cfg.ClosureSteps {
		stepCtx, stepCancel := context.WithTimeout(ctx, accountClosureStepLimit)
		err := step.Run(stepCtx, c.AccountID)
		stepCancel()
		if err != nil {
			c.Erased = false
			return fail(step.Name, err)
		}
	}
	erased, err := cs.EraseClosedAccount(ctx, c.AccountID, s.now().UTC())
	if err != nil {
		return fail("erase", err)
	}
	c = erased
	if cancelErr != nil {
		return fail("cancel_subscription", errors.Join(cancelErr, expireErr))
	}
	if expireErr != nil {
		return fail("expire_checkout", expireErr)
	}
	if c.RecordsHeld {
		return fail("open_dispute", nil)
	}
	if !c.StripeDone {
		customers, _, err := cs.ClosureStripeObjects(ctx, c.AccountID)
		if err != nil {
			return fail("stripe_objects", err)
		}
		for _, id := range customers {
			if s.stripeClient == nil {
				return fail("stripe_unavailable", errors.New("stripe is not configured"))
			}
			if err := s.stripeClient.DeleteCustomer(ctx, id); err != nil {
				return fail("delete_customer", err)
			}
		}
	}
	if err := cs.MarkClosureStripeDone(ctx, c.AccountID, s.now().UTC()); err != nil {
		return fail("mark_done", err)
	}
	c.StripeDone = true
	return c
}

// expireClosedCheckouts ends the account's unpaid top-up checkouts at Stripe,
// so that nobody pays into a closed account. One that was just paid is left to
// its webhook.
func (s *Service) expireClosedCheckouts(ctx context.Context, cs AccountClosureStore, accountID string) error {
	open, err := cs.ClosureOpenCheckouts(ctx, accountID, s.now().UTC())
	if err != nil || len(open) == 0 {
		return err
	}
	if s.stripeClient == nil {
		return errors.New("stripe is not configured")
	}
	// One that fails must not keep the others payable.
	var errs []error
	for _, c := range open {
		if xErr := s.stripeClient.ExpireCheckoutSession(ctx, c.CheckoutSessionID); xErr != nil {
			status, err := s.stripeClient.CheckoutSessionStatus(ctx, c.CheckoutSessionID)
			if err != nil || status == "open" {
				errs = append(errs, xErr, err)
				continue
			}
			if status == "complete" {
				continue
			}
		}
		if err := cs.ReleaseCardTopUp(ctx, c.ID, c.CheckoutSessionID, s.now().UTC()); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (s *Service) cancelClosedSubscriptions(ctx context.Context, cs AccountClosureStore, accountID string) error {
	_, subs, err := cs.ClosureStripeObjects(ctx, accountID)
	if err != nil || len(subs) == 0 {
		return err
	}
	us, _, ok := s.unlimitedCard()
	if !ok {
		return ErrUnlimitedCardUnavailable
	}
	// One that fails must not keep the others running.
	var errs []error
	for _, id := range subs {
		st, err := s.stripeClient.CancelSubscriptionNow(ctx, id)
		if err != nil {
			var apiErr *stripeAPIError
			if errors.As(err, &apiErr) && apiErr.HTTPStatus == http.StatusNotFound {
				continue // already ended at Stripe
			}
			errs = append(errs, err)
			continue
		}
		// The webhook also records this; do not depend on its delivery.
		if err := s.syncUnlimitedSubscriptionRow(ctx, us, st, accountID, 0); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
