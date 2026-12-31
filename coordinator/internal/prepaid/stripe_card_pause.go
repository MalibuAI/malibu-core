package prepaid

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/billing"
)

// Card payment pause (SPEC-052-R008): failed card payments that a buyer started
// are counted per account, and the one that reaches the limit closes the
// account's open Checkout pages.

const (
	// cardPauseTimeout bounds the Stripe calls of one failed charge.
	cardPauseTimeout = 15 * time.Second
	// cardPauseTries repeats a failed close at once: a later webhook delivery
	// can come after the page has ended by itself.
	cardPauseTries = 2
)

type stripeFailedCharge struct {
	ID                   string            `json:"id"`
	Customer             string            `json:"customer"`
	Created              int64             `json:"created"`
	Metadata             map[string]string `json:"metadata"`
	PaymentMethodDetails struct {
		Type string `json:"type"`
	} `json:"payment_method_details"`
}

// chargeBillingReason returns the billing_reason of the invoice a charge pays,
// or "" for a charge without an invoice. It is read through the pinned API
// version, because newer versions leave the invoice out of the webhook's charge.
func (c *stripeAPIClient) chargeBillingReason(ctx context.Context, chargeID string) (string, error) {
	var ch struct {
		Invoice *struct {
			BillingReason string `json:"billing_reason"`
		} `json:"invoice"`
	}
	if _, err := c.doUnlimited(ctx, http.MethodGet, "/v1/charges/"+url.PathEscape(chargeID)+"?expand%5B%5D=invoice", nil, "", &ch); err != nil {
		return "", err
	}
	if ch.Invoice == nil {
		return "", nil
	}
	return ch.Invoice.BillingReason, nil
}

// buyerStartedCharge reports whether the buyer entered this payment on a
// Checkout page. Top-ups and auto-recharges say so in the metadata Stripe
// copies from their PaymentIntent. A subscription charge carries none: its
// invoice tells a first payment from a renewal, a seat change and their retries.
func (s *Service) buyerStartedCharge(ctx context.Context, eventID string, ch stripeFailedCharge) (bool, error) {
	switch strings.TrimSpace(ch.Metadata["source"]) {
	case "checkout":
		return true, nil
	case "auto_recharge":
		return false, nil
	}
	reason, err := s.stripeClient.chargeBillingReason(ctx, ch.ID)
	if err != nil && isPermanentStripeError(err) {
		s.cfg.Logger.Error().Err(err).Str("event_id", eventID).Str("charge_id", ch.ID).Msg("failed card payment not counted: stripe refused to return its invoice")
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if reason == "" {
		s.cfg.Logger.Warn().Str("event_id", eventID).Str("charge_id", ch.ID).Msg("failed card payment not counted: neither a top-up nor an invoice")
	}
	return reason == "subscription_create", nil
}

// noteCardPaymentFailed counts a failed charge toward the pause and, while the
// account is paused, closes its open Checkout pages. It reports false for a
// charge that does not count. Every step can be repeated, so on an error Stripe
// delivers the event again.
func (s *Service) noteCardPaymentFailed(ctx context.Context, ss StripeStore, eventID string, raw json.RawMessage, createdMs int64) (bool, error) {
	var ch stripeFailedCharge
	if json.Unmarshal(raw, &ch) != nil || ch.ID == "" {
		return false, nil
	}
	switch ch.PaymentMethodDetails.Type {
	case "card", "link":
	default:
		return false, nil
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cardPauseTimeout)
	defer cancel()
	if counts, err := s.buyerStartedCharge(ctx, eventID, ch); err != nil || !counts {
		return false, err
	}
	at := s.now().UTC()
	switch {
	case ch.Created > 0:
		at = time.Unix(ch.Created, 0).UTC()
	case createdMs > 0:
		at = time.UnixMilli(createdMs).UTC()
	}
	accountID, err := ss.RecordCardPaymentFailure(ctx, billing.CardPaymentFailure{
		ChargeID: ch.ID, CustomerID: ch.Customer, AccountID: ch.Metadata["account_id"], At: at,
	})
	if err != nil {
		return false, err
	}
	if accountID == "" {
		s.cfg.Logger.Warn().Str("event_id", eventID).Str("charge_id", ch.ID).Msg("failed card payment not counted: no matching account")
		return false, nil
	}
	err = ss.CardPaymentsNotPaused(ctx, accountID, s.now().UTC())
	var paused *billing.CardPaymentsPausedError
	if !errors.As(err, &paused) {
		return true, err
	}
	s.cfg.Logger.Warn().Str("event", "card_payments_paused").Str("account_id", accountID).Str("until_utc", paused.Until.Format(time.RFC3339)).Msg("card checkouts paused after failed card payments")
	for try := 1; ; try++ {
		if err = s.closeOpenCheckouts(ctx, ss, accountID, ch.Customer, true); err == nil || try == cardPauseTries {
			break
		}
	}
	if err != nil && isPermanentStripeError(err) {
		// Another delivery would get the same answer. New checkouts are refused
		// and the open pages end by themselves.
		s.cfg.Logger.Error().Err(err).Str("account_id", accountID).Msg("open card checkouts not closed")
		return true, nil
	}
	return true, err
}

// closeOpenCheckouts ends every open Checkout page of the account, top-up and
// Unlimited alike. A page that was just paid stays paid.
func (s *Service) closeOpenCheckouts(ctx context.Context, ss StripeStore, accountID, customerID string, cardsOnly bool) error {
	return s.closeCheckoutsWhere(ctx, ss, accountID, customerID, func(metadata map[string]string) bool {
		return !cardsOnly || metadata[stripePlanMetadataKey] == "" // a wallet payment takes no card
	})
}

// closeSubscriptionCheckouts ends the open pages that start a card
// subscription of one plan, or of any plan when plan is empty. Top-ups stay open.
func (s *Service) closeSubscriptionCheckouts(ctx context.Context, ss StripeStore, accountID, plan string) error {
	product := map[string]string{billing.RenewalLockPlanUnlimited: stripeUnlimitedProduct, billing.RenewalLockPlanPass: stripePassProduct}[plan]
	return s.closeCheckoutsWhere(ctx, ss, accountID, "", func(metadata map[string]string) bool {
		got := metadata[malibuProductMetadataKey]
		return got != "" && (plan == "" || got == product)
	})
}

func (s *Service) closeCheckoutsWhere(ctx context.Context, ss StripeStore, accountID, customerID string, match func(metadata map[string]string) bool) error {
	if customerID == "" {
		cust, ok, err := ss.GetStripeCustomer(ctx, accountID)
		if err != nil || !ok {
			return err
		}
		customerID = cust.StripeCustomerID
	}
	open, err := s.stripeClient.list(ctx, "/v1/checkout/sessions", url.Values{"customer": {customerID}, "status": {"open"}})
	if err != nil {
		return err
	}
	for _, sess := range open {
		if sess.Metadata["account_id"] == accountID && match(sess.Metadata) {
			err = errors.Join(err, s.closeCheckout(ctx, ss, sess.ID))
		}
	}
	return err
}

// errCheckoutStillOpen is always worth another try, whatever Stripe answered: a
// payment on the page may be in progress, and the page ends by itself.
var errCheckoutStillOpen = errors.New("prepaid: stripe checkout could not be closed")

// closeCheckout ends one Checkout page and frees what it reserved.
func (s *Service) closeCheckout(ctx context.Context, ss StripeStore, sessionID string) error {
	if err := s.stripeClient.ExpireCheckoutSession(ctx, sessionID); err != nil {
		status, sErr := s.stripeClient.CheckoutSessionStatus(ctx, sessionID)
		switch {
		case sErr == nil && status == "complete":
			return nil // paid: its own webhook credits it
		case sErr != nil || status != "expired":
			return errCheckoutStillOpen
		}
	}
	now := s.now().UTC()
	err := ss.ReleaseCardTopUp(ctx, "", sessionID, now)
	if us, _, ok := s.unlimitedCard(); ok {
		err = errors.Join(err, us.ReleasePromoReservationBySession(ctx, sessionID, now))
	}
	return err
}

// recheckNewCheckout refuses a session made while the pause began, or while the
// account was frozen or closed. Both the pause and a closure are recorded before
// the open pages are listed, so a session either is on that list or is refused
// here. The pause does not cover a session that takes no card.
func (s *Service) recheckNewCheckout(ctx context.Context, ss StripeStore, accountID, sessionID string, takesCards bool) error {
	err := ss.CardPaymentsAllowed(ctx, accountID)
	if err == nil && takesCards {
		err = ss.CardPaymentsNotPaused(ctx, accountID, s.now().UTC())
	}
	if err == nil {
		return nil
	}
	if cErr := s.closeCheckout(ctx, ss, sessionID); cErr != nil {
		s.cfg.Logger.Warn().Err(cErr).Str("account_id", accountID).Msg("new card checkout not closed; its page is not returned and ends on its own")
	}
	return err
}
