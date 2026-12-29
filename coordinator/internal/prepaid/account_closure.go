package prepaid

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/billing"
)

const (
	accountClosuresPerTick  = 5
	accountClosureCallLimit = 10 * time.Second
	accountClosureStepLimit = 2 * time.Second
	// A Stripe that does not answer must leave time for the erasure.
	accountClosureCancelLimit = 4 * time.Second
)

// ClosureStep is one part of an account closure in another store. Run must be
// idempotent; the erasure waits until it succeeds.
type ClosureStep struct {
	Name string
	Run  func(ctx context.Context, accountID string) error
}

// AccountClosureStore is optionally implemented by billing.Store to close
// accounts for good (SPEC-005 §2.1i).
type AccountClosureStore interface {
	PreviewAccountClosure(ctx context.Context, accountID string, now time.Time) (billing.AccountClosurePreview, error)
	CloseAccount(ctx context.Context, accountID string, now time.Time) (billing.AccountClosure, error)
	EraseClosedAccount(ctx context.Context, accountID string, now time.Time) (billing.AccountClosure, error)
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

// AccountClosureOptionsStore is optionally implemented by billing.Store to
// honor closure options while atomically re-checking blockers.
type AccountClosureOptionsStore interface {
	CloseAccountWithOptions(ctx context.Context, accountID string, now time.Time, opts billing.CloseAccountOptions) (billing.AccountClosure, error)
}

// AccountClosureReader optionally loads the persisted closure state before
// retrying so completed Stripe clean-up is not repeated unnecessarily.
type AccountClosureReader interface {
	GetAccountClosure(ctx context.Context, accountID string) (billing.AccountClosure, error)
}

// AccountClosureAttemptStore optionally guards completion writes against
// concurrent DeferAccountClosure calls.
type AccountClosureAttemptStore interface {
	MarkClosureStripeDoneIfAttempt(ctx context.Context, accountID string, expectedAttempts int, now time.Time) (bool, error)
}

// closeAccount closes the account at once after re-checking blockers inside
// the billing transaction, then starts the clean-up. The answer does not wait
// for a Stripe outage: tick finishes what is left.
func (s *Service) closeAccount(w http.ResponseWriter, r *http.Request, accountID string) {
	cs, ok := s.accountClosureStore(w)
	if !ok {
		return
	}
	var req struct {
		WaiveReferralEarnings   bool   `json:"waive_referral_earnings"`
		WaiveReferralMaxCredits *int64 `json:"waive_referral_max_credits"`
		WholesaleAccount        bool   `json:"wholesale_account"`
	}
	if r.Body != nil {
		raw, err := io.ReadAll(io.LimitReader(r.Body, 1025))
		if err != nil || len(raw) > 1024 {
			writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", "Invalid account closure request")
			return
		}
		if len(strings.TrimSpace(string(raw))) > 0 {
			if err := json.Unmarshal(raw, &req); err != nil {
				writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", "Invalid account closure request")
				return
			}
		}
	}
	if req.WaiveReferralMaxCredits != nil && *req.WaiveReferralMaxCredits < 0 {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", "Invalid account closure request")
		return
	}
	if req.WaiveReferralEarnings && req.WaiveReferralMaxCredits == nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", "waive_referral_max_credits is required when waiving referral earnings")
		return
	}
	now := s.now().UTC()
	var (
		closure billing.AccountClosure
		err     error
	)
	if os, ok := cs.(AccountClosureOptionsStore); ok {
		closure, err = os.CloseAccountWithOptions(r.Context(), accountID, now, billing.CloseAccountOptions{
			WaiveReferralEarnings:    req.WaiveReferralEarnings,
			MaxWaivedReferralCredits: req.WaiveReferralMaxCredits,
			WholesaleAccount:         req.WholesaleAccount,
		})
	} else {
		closure, err = cs.CloseAccount(r.Context(), accountID, now)
	}
	if err != nil {
		var blocked *billing.AccountClosureBlockedError
		if errors.As(err, &blocked) {
			writeJSON(w, http.StatusConflict, map[string]any{
				"error": map[string]any{
					"type":    "invalid_request_error",
					"code":    "account_deletion_blocked",
					"message": "This account cannot be deleted yet: " + strings.Join(blocked.Blockers, ", "),
				},
				"blockers": blocked.Blockers,
			})
			return
		}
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
		closure := billing.AccountClosure{AccountID: accountID}
		if reader, ok := cs.(AccountClosureReader); ok {
			loaded, err := reader.GetAccountClosure(ctx, accountID)
			if err != nil {
				if ctx.Err() == nil {
					s.cfg.Logger.Warn().Err(err).Str("account_id", accountID).Msg("account closure load failed")
				}
				continue
			}
			closure = loaded
		}
		s.finishAccountClosure(ctx, cs, closure)
	}
}

// finishAccountClosure ends the open checkouts and the subscriptions, runs
// the closure steps, erases the local data, then deletes the Stripe customers.
// Every step is idempotent; a failed or held one is deferred for tick. An open
// card dispute holds the erasure and the Stripe customer, but never the
// cancellations.
func (s *Service) finishAccountClosure(ctx context.Context, cs AccountClosureStore, c billing.AccountClosure) billing.AccountClosure {
	ctx, cancel := context.WithTimeout(ctx, accountClosureCallLimit)
	defer cancel()
	startAttempts := c.Attempts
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
	var expireErr error
	if !c.StripeDone { // without the customer nothing is payable
		expireErr = s.expireClosedCheckouts(cancelCtx, cs, c.AccountID)
	}
	cancelErr := s.cancelClosedSubscriptions(cancelCtx, cs, c.AccountID)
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
	if as, ok := cs.(AccountClosureAttemptStore); ok {
		marked, err := as.MarkClosureStripeDoneIfAttempt(ctx, c.AccountID, startAttempts, s.now().UTC())
		if err != nil {
			return fail("mark_done", err)
		}
		if !marked {
			// A concurrent DeferAccountClosure reopened the closure during this run.
			return c
		}
	} else if err := cs.MarkClosureStripeDone(ctx, c.AccountID, s.now().UTC()); err != nil {
		return fail("mark_done", err)
	}
	c.StripeDone = true
	return c
}

// stripeObjectMissing reports that Stripe no longer has the object asked for.
func stripeObjectMissing(err error) bool {
	var apiErr *stripeAPIError
	return errors.As(err, &apiErr) && (apiErr.HTTPStatus == http.StatusNotFound || apiErr.Code == "resource_missing")
}

// expireClosedCheckouts ends the account's open checkouts at Stripe, top-up and
// Unlimited alike, so that nobody pays into a closed account.
func (s *Service) expireClosedCheckouts(ctx context.Context, cs AccountClosureStore, accountID string) error {
	customers, _, err := cs.ClosureStripeObjects(ctx, accountID)
	if err != nil || len(customers) == 0 {
		return err
	}
	ss, ok := s.store.(StripeStore)
	if !ok || s.stripeClient == nil {
		return errors.New("stripe is not configured")
	}
	var errs []error
	for _, id := range customers {
		if err := s.closeOpenCheckouts(ctx, ss, accountID, id, false); err != nil && !stripeObjectMissing(err) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// cancelClosedSubscriptions ends the live subscriptions and voids their unpaid
// invoices, which Stripe would keep trying to charge.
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
		if err := s.cancelClosedSubscription(ctx, us, id, accountID); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (s *Service) cancelClosedSubscription(ctx context.Context, us UnlimitedCardStore, id, accountID string) error {
	st, err := s.stripeClient.RetrieveSubscription(ctx, id)
	if stripeObjectMissing(err) {
		return s.syncUnlimitedSubscriptionRow(ctx, us, stripeSubscription{ID: id, Status: "canceled"}, accountID, 0)
	}
	if err != nil {
		return err
	}
	if st, err = s.endUnlimitedSubscriptionNow(ctx, st); err != nil {
		return err
	}
	// The row stays live until the invoices are voided, so that a retry finds it.
	if err := s.voidOpenUnlimitedInvoices(ctx, id); err != nil {
		return err
	}
	// The webhook also records this; do not depend on its delivery.
	return s.syncUnlimitedSubscriptionRow(ctx, us, st, accountID, 0)
}
