package prepaid

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/billing"
)

// A one-time wallet payment (Alipay, WeChat Pay) for one 30-day Unlimited
// period. Stripe has no recurring charge for these methods, so the payment is
// a balance top-up whose metadata asks the webhook to buy the period with it.
// Money that cannot buy the period (a card plan started meanwhile, sold out)
// stays on the balance.
const (
	stripePlanMetadataKey      = "activate_plan"
	stripePlanSeatsMetadataKey = "plan_seats"
)

// unlimitedPeriodWallets maps the wallet the buyer picked to the payment
// methods its Checkout allows. The price and the charge are always USD, but the
// buyer sees Alipay in USD and WeChat Pay in a local currency, so one currency
// view never shows both. WeChat Pay needs
// Stripe's local pricing, which offers CNY to buyers in China; Alipay stays
// allowed there because Stripe refuses a USD session with WeChat Pay alone.
var unlimitedPeriodWallets = map[string][]string{
	"alipay":     {"alipay"},
	"wechat_pay": {"wechat_pay", "alipay"},
}

// unlimitedPeriodStore is the part of billing.Store that prices a period.
type unlimitedPeriodStore interface {
	QuoteUnlimitedPeriod(ctx context.Context, accountID string, agents int, now time.Time) (int, int64, error)
}

var _ unlimitedPeriodStore = (*billing.Store)(nil)

// unlimitedPeriodReturnURL points a balance redirect URL at the Unlimited card
// of the same page.
func unlimitedPeriodReturnURL(balanceURL, outcome string) string {
	base, _, _ := strings.Cut(balanceURL, "?")
	return base + "?plan=unlimited&checkout=" + outcome + "&payment=wallet"
}

// quoteUnlimitedPeriod returns the seats and price of the period the account
// can buy now. It writes the refusal itself when it returns false.
func (s *Service) quoteUnlimitedPeriod(ctx context.Context, w http.ResponseWriter, accountID string, seats int) (int, int64, bool) {
	ps, ok := s.store.(unlimitedPeriodStore)
	if !ok {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "plans_unavailable", "Plans service unavailable")
		return 0, 0, false
	}
	seats, price, err := ps.QuoteUnlimitedPeriod(ctx, accountID, seats, s.now().UTC())
	if code, msg, refused := billing.PlanRefusal(err); refused {
		writeError(w, http.StatusForbidden, "permission_error", code, msg)
		return 0, 0, false
	}
	var short *billing.UnlimitedPaymentShortError
	switch {
	case err == nil:
		return seats, price, true
	case errors.Is(err, billing.ErrUnlimitedWalletUnavailable):
		writeError(w, http.StatusConflict, "invalid_request_error", "mode_unavailable", "Paying for the Unlimited plan by Alipay or WeChat Pay is not available")
	case errors.As(err, &short):
		cents := (short.ShortCredits + 9_999) / 10_000
		writeError(w, http.StatusConflict, "invalid_request_error", "balance_owed", fmt.Sprintf("This account has an unpaid amount that a payment settles first. Top up at least $%d.%02d by card, then buy the plan", cents/100, cents%100))
	case errors.Is(err, billing.ErrPlanInvalidInput):
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_seats", "seats must be between 1 and "+strconv.Itoa(billing.UnlimitedMaxAgents))
	case errors.Is(err, billing.ErrUnlimitedNotRenewableYet):
		writeError(w, http.StatusConflict, "invalid_request_error", "plan_already_active", "The Unlimited plan is already active; it can be renewed within 7 days of the end of the period")
	case errors.Is(err, billing.ErrUnlimitedStripeSubscriptionActive):
		writeError(w, http.StatusConflict, "invalid_request_error", "plan_already_active", "A card subscription for the Unlimited plan is already active")
	case errors.Is(err, billing.ErrUnlimitedSalesClosed):
		writeError(w, http.StatusServiceUnavailable, "server_error", "plan_sales_closed", "Unlimited plan sales are paused")
	case errors.Is(err, billing.ErrUnlimitedSoldOut):
		writeError(w, http.StatusConflict, "invalid_request_error", "plan_sold_out", "The Unlimited plan is at capacity; try again later")
	default:
		s.cfg.Logger.Warn().Err(err).Str("account_id", accountID).Msg("unlimited period quote failed")
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "plans_unavailable", "Plans service unavailable")
	}
	return 0, 0, false
}

// paidUnlimitedSeats returns the seats of the Unlimited period a payment was
// made for, 0 for an ordinary top-up or a payment that does not cover them.
func (s *Service) paidUnlimitedSeats(metadata map[string]string, accountID, paymentIntentID string, credits int64) int {
	if strings.TrimSpace(metadata[stripePlanMetadataKey]) != billing.UnlimitedTier {
		return 0
	}
	seats, err := strconv.Atoi(strings.TrimSpace(metadata[stripePlanSeatsMetadataKey]))
	if err != nil || seats < 1 || seats > billing.UnlimitedMaxAgents || credits < billing.UnlimitedPriceFor(seats) {
		s.logUnlimitedPeriodKept(accountID, paymentIntentID, "payment does not match its plan")
		return 0
	}
	return seats
}

// logUnlimitedPeriodResult logs what a payment for a period bought. Only the
// event that credited the payment has a result.
func (s *Service) logUnlimitedPeriodResult(accountID, paymentIntentID string, seats int, res billing.StripeDepositResult) {
	switch {
	case seats == 0 || res.AlreadyProcessed || res.AlreadyCredited:
	case res.UnlimitedRefusal != nil:
		s.logUnlimitedPeriodKept(accountID, paymentIntentID, res.UnlimitedRefusal.Error())
	default:
		s.cfg.Logger.Info().Str("event", "unlimited_period_activated").Str("account_id", accountID).Str("payment_intent_id", paymentIntentID).Int("seats", seats).Msg("unlimited period bought by one-time payment")
	}
}

func (s *Service) logUnlimitedPeriodKept(accountID, paymentIntentID, reason string) {
	s.cfg.Logger.Error().Str("event", "unlimited_period_not_activated").Str("severity", "WARN").Str("account_id", accountID).Str("payment_intent_id", paymentIntentID).Str("reason", reason).Msg("payment for an unlimited period kept as balance")
}

// warnNonUSDPeriod logs a paid Unlimited period in another currency: it is not
// credited, so the buyer has paid for nothing.
func (s *Service) warnNonUSDPeriod(metadata map[string]string, eventID, currency string) {
	if metadata[stripePlanMetadataKey] != "" && !strings.EqualFold(currency, "usd") {
		s.cfg.Logger.Error().Str("event", "unlimited_period_wrong_currency").Str("severity", "ERROR").Str("event_id", eventID).Str("account_id", metadata["account_id"]).Str("currency", currency).Msg("paid unlimited period is not in USD and was not credited")
	}
}
