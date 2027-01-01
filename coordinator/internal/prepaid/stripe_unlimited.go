package prepaid

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/mail"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/billing"
)

func stripeSecToMs(sec int64) int64 {
	if sec <= 0 || sec > math.MaxInt64/1000 {
		return 0
	}
	return sec * 1000
}

// Unlimited Plan card subscriptions (SPEC-005 I.10): Stripe Checkout in
// subscription mode, cancel / seats / Billing Portal, and the webhook side
// that feeds the billing ledger. Every webhook re-reads the Stripe object it
// names through the pinned API version and applies the current state, so
// redelivered and out-of-order events converge on the same ledger.

// stripeUnlimitedProduct tags the checkout session and subscription metadata
// of Unlimited card subscriptions.
const stripeUnlimitedProduct = "unlimited"

const stripePriceCheckTTL = 10 * time.Minute

// unlimitedCheckoutSessionTTL is the Checkout session lifetime: Stripe's
// 30-minute minimum plus a margin for clock skew.
const unlimitedCheckoutSessionTTL = 35 * time.Minute

var (
	// ErrUnlimitedCardUnavailable: card subscriptions are not configured (no
	// Stripe key or no price id for the mode) or a configured price does not
	// match the plan price in code.
	ErrUnlimitedCardUnavailable = errors.New("prepaid: unlimited card subscriptions unavailable")
	// ErrStripeUpstream: a Stripe API call failed.
	ErrStripeUpstream = errors.New("prepaid: stripe upstream error")
	// ErrUnlimitedNoSubscription: the account has no live card subscription.
	ErrUnlimitedNoSubscription = errors.New("prepaid: no live unlimited card subscription")
	// ErrUnlimitedNotResumable: renewal cannot be turned back on because the
	// subscription is not in a paid period or trial, or ends on a fixed date.
	ErrUnlimitedNotResumable = errors.New("prepaid: unlimited renewal cannot be resumed")
	// ErrUnlimitedNoCustomer: the account has no Stripe customer.
	ErrUnlimitedNoCustomer = errors.New("prepaid: no stripe customer")
)

// UnlimitedCardStore is the ledger side of card subscriptions
// (implemented by billing.Store).
// UnlimitedCardStore is the billing.Store surface for card subscriptions.
var _ UnlimitedCardStore = (*billing.Store)(nil)

type UnlimitedCardStore interface {
	PlanRenewalAllowed(ctx context.Context, accountID, plan, subID string) error
	PlanStopped(ctx context.Context, accountID, plan, subID string) (bool, error)
	UnlimitedCheckoutPrecheck(ctx context.Context, accountID, mode string, seats int, now time.Time) (billing.UnlimitedCheckoutCheck, error)
	GetUnlimitedCardSubscription(ctx context.Context, accountID string) (billing.UnlimitedCardSubscription, bool, error)
	GetUnlimitedSubscriptionByID(ctx context.Context, sub string) (billing.UnlimitedCardSubscription, bool, error)
	GetUnlimitedInvoiceGrant(ctx context.Context, invoiceID string) (billing.UnlimitedInvoiceGrant, error)
	UpsertUnlimitedSubscription(ctx context.Context, in billing.UnlimitedSubscriptionWrite, now time.Time) error
	UnlistedUnlimitedTrialCards(ctx context.Context, listID string, refusedBefore time.Time, limit int) ([]string, error)
	MarkUnlimitedTrialCardUnlistable(ctx context.Context, listID, fingerprint string, now time.Time) error
	MarkUnlimitedTrialCardListed(ctx context.Context, listID, fingerprint string) error
	RecordUnlimitedTrialCardRefused(ctx context.Context, customerID, fingerprint, chargeID string, at time.Time) (bool, error)
	SetUnlimitedSubscriptionStatus(ctx context.Context, sub, status string, cancelAtPeriodEnd bool, periodStartMs, periodEndMs, trialEndMs int64, agents int, now time.Time) error
	SetUnlimitedSubscriptionStatusAt(ctx context.Context, sub, status string, cancelAtPeriodEnd bool, periodStartMs, periodEndMs, trialEndMs int64, agents int, canceledAtMs, eventTimeMs int64, now time.Time) error
	RecordUnlimitedSubscriptionEvent(ctx context.Context, ev billing.UnlimitedSubscriptionEvent, now time.Time) error
	BackfillUnlimitedSubscriptionAttribution(ctx context.Context, sub, src, referral string, now time.Time) error
	MintUnlimitedSubscriptionInvoice(ctx context.Context, in billing.UnlimitedInvoiceInput, now time.Time) (billing.UnlimitedStatus, error)
	MintUnlimitedSeatInvoice(ctx context.Context, in billing.UnlimitedInvoiceInput, now time.Time) (billing.UnlimitedStatus, error)
	RecordUnlimitedInvoiceRejected(ctx context.Context, in billing.UnlimitedInvoiceInput, now time.Time) error
	RevokeUnlimitedSubscriptionPayment(ctx context.Context, eventID, eventType, paymentIntentID, reason string, now time.Time) (billing.UnlimitedRevokeResult, error)
	RecordUnlimitedSubscriptionDispute(ctx context.Context, eventID, disputeID, paymentIntentID string, amountCredits int64, now time.Time) (billing.UnlimitedRevokeResult, error)
	ReserveUnlimitedPromo(ctx context.Context, accountID, code, mode string, seats int, idempotencyKey string, ttl time.Duration, now time.Time) (billing.PromoReservation, error)
	BindPromoReservationSession(ctx context.Context, reservationID int64, sessionID string, now time.Time) error
	ReleasePromoReservation(ctx context.Context, reservationID int64, now time.Time) error
	ReleasePromoReservationBySession(ctx context.Context, sessionID string, now time.Time) error
}

// UnlimitedCheckoutRequest is a validated checkout request.
type UnlimitedCheckoutRequest struct {
	AccountID, Mode, Src, ReferralCode string
	PromoCode, IdempotencyKey          string
	Seats                              int
	SuccessURL, CancelURL              string
	// BuyerEmail is the buyer's sign-in email from the gateway, or "". It is
	// set on the Stripe Customer (Checkout gets a pre-created customer, so
	// customer_email cannot be passed) so Stripe can email receipts.
	BuyerEmail string
	// Attribution carries optional sanitized paid-traffic attribution and
	// marketing consent captured at checkout creation.
	Attribution *billing.AdCheckoutAttribution
}

// UnlimitedCheckoutResult is the Stripe Checkout session to redirect to.
type UnlimitedCheckoutResult struct {
	SessionID, URL string
}

// Seat change outcomes.
const (
	UnlimitedSeatsApplied        = "applied"
	UnlimitedSeatsPendingPayment = "pending_payment"
	UnlimitedSeatsScheduled      = "scheduled"
	UnlimitedSeatsUnchanged      = "unchanged"
)

type stripePriceCheck struct {
	ok bool
	at time.Time
}

type stripePriceCache struct {
	mu sync.Mutex
	m  map[string]stripePriceCheck
}

func (s *Service) unlimitedCard() (UnlimitedCardStore, StripeStore, bool) {
	if !s.stripeOpen() {
		return nil, nil, false
	}
	us, ok := s.store.(UnlimitedCardStore)
	if !ok {
		return nil, nil, false
	}
	ss, _ := s.store.(StripeStore)
	return us, ss, true
}

func (s *Service) unlimitedPriceIDs(mode string) (recurring, trialFee string, ok bool) {
	st := s.cfg.Stripe
	switch mode {
	case billing.UnlimitedModeMonthly:
		recurring = strings.TrimSpace(st.UnlimitedMonthlyPriceID)
	case billing.UnlimitedModeTrial:
		recurring, trialFee = strings.TrimSpace(st.UnlimitedMonthlyPriceID), strings.TrimSpace(st.UnlimitedTrialFeePriceID)
		if trialFee == "" {
			return "", "", false
		}
	case billing.UnlimitedModeAnnual:
		recurring = strings.TrimSpace(st.UnlimitedAnnualPriceID)
	}
	return recurring, trialFee, recurring != ""
}

// checkUnlimitedPrice confirms a configured Stripe price bills exactly what
// the ledger accepts, so no paid invoice can fail ClassifyUnlimitedInvoice.
// A successful check is cached for stripePriceCheckTTL.
func (s *Service) checkUnlimitedPrice(ctx context.Context, id, kind string) error {
	now := s.now()
	s.unlimitedPrices.mu.Lock()
	if c, ok := s.unlimitedPrices.m[id]; ok && c.ok && now.Sub(c.at) < stripePriceCheckTTL {
		s.unlimitedPrices.mu.Unlock()
		return nil
	}
	s.unlimitedPrices.mu.Unlock()
	p, err := s.stripeClient.RetrievePrice(ctx, id)
	if err != nil {
		return fmt.Errorf("%w: retrieve price: %v", ErrStripeUpstream, err)
	}
	var want int64
	var interval string
	switch kind {
	case billing.UnlimitedModeMonthly:
		want, interval = billing.UnlimitedMonthlyCentsPerSeat, "month"
	case billing.UnlimitedModeAnnual:
		want, interval = billing.UnlimitedAnnualCentsPerSeat, "year"
	case "trial_fee":
		want = billing.UnlimitedTrialFeeCents
	}
	ok := p.Active && strings.EqualFold(p.Currency, "usd") && p.UnitAmount == want && (p.BillingScheme == "" || p.BillingScheme == "per_unit")
	if interval == "" {
		ok = ok && p.Type == "one_time" && p.Recurring == nil
	} else {
		ok = ok && p.Type == "recurring" && p.Recurring != nil && p.Recurring.Interval == interval && p.Recurring.IntervalCount == 1 && (p.Recurring.UsageType == "" || p.Recurring.UsageType == "licensed")
	}
	if !ok {
		s.cfg.Logger.Error().Str("price_id", id).Str("kind", kind).Int64("unit_amount", p.UnitAmount).Int64("want", want).Msg("unlimited stripe price does not match the plan price; card checkout refused")
		return ErrUnlimitedCardUnavailable
	}
	s.unlimitedPrices.mu.Lock()
	if s.unlimitedPrices.m == nil {
		s.unlimitedPrices.m = map[string]stripePriceCheck{}
	}
	s.unlimitedPrices.m[id] = stripePriceCheck{ok: true, at: now}
	s.unlimitedPrices.mu.Unlock()
	return nil
}

func formatCentsUSD(c int64) string { return fmt.Sprintf("$%d.%02d", c/100, c%100) }

// unlimitedRenewalText is the renewal disclosure shown on the Stripe
// Checkout submit button.
func unlimitedRenewalText(mode string, seats int, netCents, subtotalCents int64) string {
	switch mode {
	case billing.UnlimitedModeTrial:
		return fmt.Sprintf("You pay %s today for a 24-hour trial. Unless you cancel before it ends, your card is then charged %s every month until you cancel. Cancel any time in Malibu Console. One trial per card.",
			formatCentsUSD(billing.UnlimitedTrialFeeCents), formatCentsUSD(billing.UnlimitedCardPriceCents(billing.UnlimitedModeMonthly, 1)))
	case billing.UnlimitedModeAnnual:
		if netCents > 0 && netCents < subtotalCents {
			return fmt.Sprintf("Your card is charged %s today, then %s every year until you cancel. Cancel any time in Malibu Console.", formatCentsUSD(netCents), formatCentsUSD(subtotalCents))
		}
		return fmt.Sprintf("Your card is charged %s now and every year until you cancel. Cancel any time in Malibu Console.", formatCentsUSD(billing.UnlimitedCardPriceCents(mode, seats)))
	}
	if netCents > 0 && netCents < subtotalCents {
		return fmt.Sprintf("Your card is charged %s today, then %s every month until you cancel. Cancel any time in Malibu Console.", formatCentsUSD(netCents), formatCentsUSD(subtotalCents))
	}
	return fmt.Sprintf("Your card is charged %s now and every month until you cancel. Cancel any time in Malibu Console.", formatCentsUSD(billing.UnlimitedCardPriceCents(mode, seats)))
}

// VerifyUnlimitedPromoCoupon checks that the referenced Stripe coupon exists,
// is valid, uses duration=once, and matches the promo code's exact discount.
func (s *Service) VerifyUnlimitedPromoCoupon(ctx context.Context, p billing.PromoCode) error {
	if s.stripeClient == nil {
		return ErrUnlimitedCardUnavailable
	}
	cp, err := s.stripeClient.RetrieveCoupon(ctx, p.StripeCouponID)
	if err != nil {
		return fmt.Errorf("%w: retrieve coupon: %v", ErrStripeUpstream, err)
	}
	if !cp.Valid || !strings.EqualFold(cp.Duration, "once") {
		return billing.ErrPromoInvalid
	}
	switch p.Kind {
	case billing.PromoKindStripePercentOff:
		wantPct := float64(p.DiscountBps) / 100
		if cp.AmountOff != 0 || math.Abs(cp.PercentOff-wantPct) > 1e-6 {
			return billing.ErrPromoDiscountOutOfBounds
		}
	case billing.PromoKindStripeAmountOff:
		if !strings.EqualFold(cp.Currency, "usd") || cp.AmountOff != p.DiscountCents || cp.PercentOff != 0 {
			return billing.ErrPromoDiscountOutOfBounds
		}
	default:
		return billing.ErrPromoIneligible
	}
	return nil
}

// BuyerEmailHeader carries the buyer's verified sign-in email from the
// gateway to Stripe checkout and auto-recharge handlers.
const BuyerEmailHeader = "X-MacProvider-Buyer-Email"

const (
	buyerEmailMaxLen                 = 254
	stripeCustomerEmailTimeout       = 3 * time.Second
	stripeCustomerEmailCooldown      = 10 * time.Minute
	stripeCustomerEmailFailCooldown  = 1 * time.Minute
	stripeCustomerEmailSweepInterval = 10 * time.Second
	stripeCustomerEmailMaxCache      = 4096
)

// BuyerEmailFromHeader returns the validated single buyer email header, or "".
func BuyerEmailFromHeader(r *http.Request) string {
	vals := r.Header.Values(BuyerEmailHeader)
	if len(vals) != 1 {
		return ""
	}
	if !ValidBuyerEmail(vals[0]) {
		return ""
	}
	return vals[0]
}

// ValidBuyerEmail reports whether email is one plain address.
func ValidBuyerEmail(email string) bool {
	if email == "" || len(email) > buyerEmailMaxLen || email != strings.TrimSpace(email) || strings.Count(email, "@") != 1 {
		return false
	}
	for _, c := range email {
		if c <= ' ' || c == 0x7f || c == '<' || c == '>' || c == ',' || c == '"' {
			return false
		}
	}
	addr, err := mail.ParseAddress(email)
	return err == nil && addr.Address == email
}

// allowCustomerEmailFill enforces a bounded per-account cooldown for
// best-effort Stripe email backfills on existing customers. When full of
// active entries, it refuses new best-effort fills instead of clearing active
// cooldowns, and rate-limits sweeps to stripeCustomerEmailSweepInterval.
func (s *Service) allowCustomerEmailFill(accountID string, now time.Time) bool {
	s.emailFillCooldown.Lock()
	defer s.emailFillCooldown.Unlock()
	if s.emailFillUntilByAcct == nil {
		s.emailFillUntilByAcct = map[string]time.Time{}
	}
	if until, ok := s.emailFillUntilByAcct[accountID]; ok && now.Before(until) {
		return false
	}
	if len(s.emailFillUntilByAcct) >= stripeCustomerEmailMaxCache {
		if now.Sub(s.emailFillLastSweep) >= stripeCustomerEmailSweepInterval {
			s.emailFillLastSweep = now
			for k, until := range s.emailFillUntilByAcct {
				if !now.Before(until) {
					delete(s.emailFillUntilByAcct, k)
				}
			}
		}
		if len(s.emailFillUntilByAcct) >= stripeCustomerEmailMaxCache {
			return false
		}
	}
	s.emailFillUntilByAcct[accountID] = now.Add(stripeCustomerEmailCooldown)
	return true
}

// shortenCustomerEmailCooldown lowers an account's cooldown after a transient
// fill error so a later retry can run sooner without amplifying Stripe calls.
func (s *Service) shortenCustomerEmailCooldown(accountID string, now time.Time) {
	s.emailFillCooldown.Lock()
	defer s.emailFillCooldown.Unlock()
	if _, ok := s.emailFillUntilByAcct[accountID]; ok {
		s.emailFillUntilByAcct[accountID] = now.Add(stripeCustomerEmailFailCooldown)
	}
}

// fillStripeCustomerEmail puts the buyer's email on the bound Stripe Customer
// when it has none, so Stripe can send receipts. It runs after the bind
// (whichever customer won a race gets it), never overwrites an email, and
// never blocks checkout or auto-recharge: a failure is only logged.
func (s *Service) fillStripeCustomerEmail(ctx context.Context, accountID, customerID, email string) error {
	if customerID == "" || email == "" {
		return nil
	}
	fillCtx, cancel := context.WithTimeout(ctx, stripeCustomerEmailTimeout)
	defer cancel()
	if err := s.stripeClient.SetCustomerEmailIfEmpty(fillCtx, customerID, email); err != nil {
		s.cfg.Logger.Warn().Err(err).Str("account_id", accountID).Msg("stripe: could not set customer email")
		return err
	}
	return nil
}

func scopedUnlimitedCheckoutIdemKey(accountID, rawKey string) string {
	rawKey = strings.TrimSpace(rawKey)
	if rawKey == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(accountID + "|" + rawKey))
	return "unlim-checkout:" + hex.EncodeToString(sum[:16])
}

func isDefinitiveStripeRejection(err error) bool {
	var apiErr *stripeAPIError
	if !errors.As(err, &apiErr) || apiErr == nil {
		return false
	}
	if apiErr.HTTPStatus < 400 || apiErr.HTTPStatus >= 500 {
		return false
	}
	switch apiErr.HTTPStatus {
	case http.StatusRequestTimeout, http.StatusConflict, http.StatusTooManyRequests:
		return false
	}
	if apiErr.Type == "idempotency_error" || apiErr.Code == "idempotency_error" || apiErr.Code == "idempotency_key_in_use" {
		return false
	}
	return true
}

// CreateUnlimitedCheckout opens a Stripe Checkout session for an Unlimited
// card subscription. Ledger refusals come back as billing errors.
func (s *Service) CreateUnlimitedCheckout(ctx context.Context, req UnlimitedCheckoutRequest) (UnlimitedCheckoutResult, error) {
	us, ss, ok := s.unlimitedCard()
	if !ok || ss == nil {
		return UnlimitedCheckoutResult{}, ErrUnlimitedCardUnavailable
	}
	recurring, trialFee, ok := s.unlimitedPriceIDs(req.Mode)
	if !ok {
		return UnlimitedCheckoutResult{}, ErrUnlimitedCardUnavailable
	}
	promoCode := billing.NormalizePromoCode(req.PromoCode)
	if promoCode != "" && req.Mode == billing.UnlimitedModeTrial {
		return UnlimitedCheckoutResult{}, billing.ErrPromoTrialUnsupported
	}
	check, err := us.UnlimitedCheckoutPrecheck(ctx, req.AccountID, req.Mode, req.Seats, s.now().UTC())
	if err != nil {
		return UnlimitedCheckoutResult{}, err
	}
	if err := ss.CardPaymentsNotPaused(ctx, req.AccountID, s.now().UTC()); err != nil {
		return UnlimitedCheckoutResult{}, err
	}
	kind := req.Mode
	if kind == billing.UnlimitedModeTrial {
		kind = billing.UnlimitedModeMonthly
		if err := s.checkUnlimitedPrice(ctx, trialFee, "trial_fee"); err != nil {
			return UnlimitedCheckoutResult{}, err
		}
	}
	if err := s.checkUnlimitedPrice(ctx, recurring, kind); err != nil {
		return UnlimitedCheckoutResult{}, err
	}
	idemKey := scopedUnlimitedCheckoutIdemKey(req.AccountID, req.IdempotencyKey)
	var resv *billing.PromoReservation
	releaseResv := func() {
		if resv != nil && !resv.Reused && resv.CheckoutSessionID == "" {
			_ = us.ReleasePromoReservation(context.Background(), resv.ID, s.now().UTC())
		}
	}
	if promoCode != "" {
		r, err := us.ReserveUnlimitedPromo(ctx, req.AccountID, promoCode, req.Mode, req.Seats, idemKey, unlimitedCheckoutSessionTTL, s.now().UTC())
		if err != nil {
			return UnlimitedCheckoutResult{}, err
		}
		resv = &r
		if err := s.VerifyUnlimitedPromoCoupon(ctx, billing.PromoCode{
			Code:           r.Code,
			Kind:           r.Kind,
			StripeCouponID: r.StripeCoupon,
			DiscountBps:    r.DiscountBps,
			DiscountCents:  r.DiscountCents,
		}); err != nil {
			if !errors.Is(err, ErrStripeUpstream) && !errors.Is(err, ErrUnlimitedCardUnavailable) {
				releaseResv()
			}
			return UnlimitedCheckoutResult{}, err
		}
	}
	customerID := check.StripeCustomerID
	if customerID == "" {
		created, err := s.stripeClient.CreateCustomer(ctx, req.AccountID)
		if err != nil {
			if isDefinitiveStripeRejection(err) {
				releaseResv()
			}
			return UnlimitedCheckoutResult{}, fmt.Errorf("%w: create customer: %v", ErrStripeUpstream, err)
		}
		bound, err := ss.BindStripeCustomer(ctx, req.AccountID, created, s.now().UTC())
		if err != nil {
			if errors.Is(err, billing.ErrStripeCustomerMismatch) {
				releaseResv()
			}
			return UnlimitedCheckoutResult{}, err
		}
		customerID = bound.StripeCustomerID
	}
	_ = s.fillStripeCustomerEmail(ctx, req.AccountID, customerID, req.BuyerEmail)
	expiresAtUnix := s.now().UTC().Add(unlimitedCheckoutSessionTTL).Unix()
	if resv != nil && resv.ExpiresAtUTC != "" {
		if exp, parseErr := time.Parse(time.RFC3339Nano, resv.ExpiresAtUTC); parseErr == nil {
			expiresAtUnix = exp.Unix()
		}
	}
	checkoutReq := stripeUnlimitedCheckoutReq{
		AccountID: req.AccountID, CustomerID: customerID, Mode: req.Mode, Src: req.Src, ReferralCode: req.ReferralCode,
		IdempotencyKey:   idemKey,
		RecurringPriceID: recurring, TrialFeePriceID: trialFee, Seats: req.Seats,
		SuccessURL: req.SuccessURL, CancelURL: req.CancelURL, RenewalText: unlimitedRenewalText(req.Mode, req.Seats, 0, 0),
		ExpiresAtUnix: expiresAtUnix,
	}
	if resv != nil {
		checkoutReq.PromoCode = resv.Code
		checkoutReq.StripeCouponID = resv.StripeCoupon
		checkoutReq.PromoReservationID = strconv.FormatInt(resv.ID, 10)
		checkoutReq.RenewalText = unlimitedRenewalText(req.Mode, req.Seats, resv.NetCents, resv.SubtotalCents)
	}
	if req.Mode == billing.UnlimitedModeTrial && strings.TrimSpace(s.cfg.Stripe.UnlimitedTrialCardListID) != "" {
		checkoutReq.RenewalText += " Cards already used for a trial will be declined."
	}
	sess, err := s.stripeClient.CreateUnlimitedCheckoutSession(ctx, checkoutReq)
	if err != nil {
		if isDefinitiveStripeRejection(err) {
			releaseResv()
		}
		return UnlimitedCheckoutResult{}, fmt.Errorf("%w: checkout session: %v", ErrStripeUpstream, err)
	}
	if resv != nil {
		if err := us.BindPromoReservationSession(ctx, resv.ID, sess.ID, s.now().UTC()); err != nil {
			s.cfg.Logger.Error().Err(err).Int64("reservation_id", resv.ID).Str("session_id", sess.ID).Msg("unlimited checkout: failed to bind promo reservation to session")
			return UnlimitedCheckoutResult{}, err
		}
	}
	if err := s.recheckNewCheckout(context.WithoutCancel(ctx), ss, req.AccountID, sess.ID, true); err != nil {
		return UnlimitedCheckoutResult{}, err
	}
	if err := s.recheckNewSubscription(context.WithoutCancel(ctx), ss, req.AccountID, billing.RenewalLockPlanUnlimited, sess.ID); err != nil {
		return UnlimitedCheckoutResult{}, err
	}
	s.saveUnlimitedCheckoutAttribution(ctx, req, sess.ID)
	return UnlimitedCheckoutResult{SessionID: sess.ID, URL: sess.URL}, nil
}

// handleUnlimitedCheckoutExpired releases any promo reservation tied to an
// expired Stripe Checkout session so abandoned tabs do not consume caps.
func (s *Service) handleUnlimitedCheckoutExpired(ctx context.Context, eventID, sessionID string) unlimitedEventResult {
	us, _, ok := s.unlimitedCard()
	if !ok || strings.TrimSpace(sessionID) == "" {
		return unlimitedEventResult{}
	}
	if err := us.ReleasePromoReservationBySession(ctx, sessionID, s.now().UTC()); err != nil {
		s.cfg.Logger.Warn().Err(err).Str("event_id", eventID).Str("session_id", sessionID).Msg("unlimited webhook: release promo reservation failed")
		return unlimitedFail(err)
	}
	return unlimitedEventResult{handled: true}
}

func (s *Service) liveUnlimitedSubscription(ctx context.Context, accountID string) (UnlimitedCardStore, billing.UnlimitedCardSubscription, error) {
	us, _, ok := s.unlimitedCard()
	if !ok {
		return nil, billing.UnlimitedCardSubscription{}, ErrUnlimitedCardUnavailable
	}
	sub, found, err := us.GetUnlimitedCardSubscription(ctx, accountID)
	if err != nil {
		return nil, billing.UnlimitedCardSubscription{}, err
	}
	if !found {
		return nil, billing.UnlimitedCardSubscription{}, ErrUnlimitedNoSubscription
	}
	return us, sub, nil
}

// lockUnlimitedRenewal serializes Console cancel and resume per account, so the
// ledger always gets the answer to the last Stripe write. The subscription is
// read again under the lock; only accounts with a live one get a lock entry.
func (s *Service) lockUnlimitedRenewal(ctx context.Context, accountID string) (UnlimitedCardStore, billing.UnlimitedCardSubscription, func(), error) {
	if _, _, err := s.liveUnlimitedSubscription(ctx, accountID); err != nil {
		return nil, billing.UnlimitedCardSubscription{}, nil, err
	}
	v, _ := s.unlimitedRenewalLocks.LoadOrStore(accountID, &sync.Mutex{})
	mu := v.(*sync.Mutex)
	mu.Lock()
	us, sub, err := s.liveUnlimitedSubscription(ctx, accountID)
	if err != nil {
		mu.Unlock()
		return nil, billing.UnlimitedCardSubscription{}, nil, err
	}
	return us, sub, mu.Unlock, nil
}

// unlimitedCancelNowStatus reports whether Console cancel ends a subscription
// in this Stripe status at once instead of at period end. past_due, unpaid
// and incomplete subscriptions have an unpaid invoice that Stripe keeps
// retrying, and cancel_at_period_end stops none of those retries; a paused
// subscription has no paid period left to run out, and would charge if it
// were resumed.
func unlimitedCancelNowStatus(status string) bool {
	switch status {
	case "past_due", "unpaid", "incomplete", "paused":
		return true
	}
	return false
}

// CancelUnlimited cancels the account's live card subscription. A trialing or
// active one gets cancel_at_period_end: the paid period (or trial) runs out
// and nothing more is charged. Any other one (see unlimitedCancelNowStatus),
// and an active one whose current period is not paid yet (the renewal
// invoice is still a draft, or open and unpaid), is ended at once and its
// open unpaid invoices are voided, so Stripe stops retrying them. Stripe's
// status decides, not the ledger's, which may lag.
func (s *Service) CancelUnlimited(ctx context.Context, accountID string) error {
	return s.cancelUnlimitedRenewal(ctx, accountID, "cancel", nil)
}

// cancelUnlimitedRenewal is CancelUnlimited with the name (op) of the change
// in the subscription event log. When stillStopped is non-nil, it is checked
// after acquiring the account lock and before calling Stripe.
func (s *Service) cancelUnlimitedRenewal(ctx context.Context, accountID, op string, stillStopped func(context.Context, string) (bool, error)) error {
	us, sub, unlock, err := s.lockUnlimitedRenewal(ctx, accountID)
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
	if !stripeSubscriptionLive(st.Status) {
		return s.cancelUnlimitedNow(ctx, us, st, accountID, op, true, stillStopped)
	}
	if unpaid, err := s.renewalUnpaid(ctx, st); err != nil {
		return err
	} else if unpaid {
		return s.cancelUnlimitedNow(ctx, us, st, accountID, op, true, stillStopped)
	}
	if stillStopped != nil {
		ok, err := stillStopped(ctx, sub.StripeSubscriptionID)
		if err != nil || !ok {
			return err
		}
	}
	if !st.CancelAtPeriodEnd {
		st, err = s.stripeClient.SetSubscriptionCancelAtPeriodEnd(ctx, sub.StripeSubscriptionID, true)
		if err != nil {
			return fmt.Errorf("%w: cancel subscription: %v", ErrStripeUpstream, err)
		}
	}
	if !stripeSubscriptionLive(st.Status) {
		return s.cancelUnlimitedNow(ctx, us, st, accountID, op, true, stillStopped)
	}
	// A new period may have begun, or its payment failed, between the read and
	// the write.
	if unpaid, err := s.renewalUnpaid(ctx, st); err != nil {
		return err
	} else if unpaid {
		return s.cancelUnlimitedNow(ctx, us, st, accountID, op, true, stillStopped)
	}
	now := s.now().UTC()
	nowMs := now.UnixMilli()
	syncEventTimeMs := int64(0)
	if !sub.CancelAtPeriodEnd {
		syncEventTimeMs = nowMs
	}
	if err := s.syncUnlimitedSubscriptionRow(ctx, us, st, accountID, syncEventTimeMs); err != nil {
		return err
	}
	if !sub.CancelAtPeriodEnd && st.CancelAtPeriodEnd {
		s.recordUnlimitedConsoleEvent(ctx, us, st, accountID, op, now)
	}
	return nil
}

// cancelUnlimitedNow ends the Stripe subscription st at once (unless Stripe
// has ended it already), voids its open unpaid invoices and writes the
// canceled subscription to the ledger. The ledger row stays live until the
// invoices are voided, so a Console retry after a failure part way finds the
// subscription again and finishes the voiding.
func (s *Service) cancelUnlimitedNow(ctx context.Context, us UnlimitedCardStore, st stripeSubscription, accountID, op string, recordFailed bool, stillStopped func(context.Context, string) (bool, error)) error {
	if stillStopped != nil {
		ok, err := stillStopped(ctx, st.ID)
		if err != nil || !ok {
			return err
		}
	}
	// The caller leaving must not stop the work between the cancel and the
	// voiding, within a bounded timeout so retries cannot stall indefinitely.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), planStopCap)
	defer cancel()
	if recordFailed {
		if err := s.recordFailedPlanPayment(ctx, st, accountID, billing.RenewalLockPlanUnlimited); err != nil {
			return err
		}
	}
	if op == renewalLockEventOp {
		if err := s.recordStoppedPlanSubscription(ctx, accountID, billing.RenewalLockPlanUnlimited, st.ID); err != nil {
			return err
		}
	}
	st, err := s.endUnlimitedSubscriptionNow(ctx, st)
	if err != nil {
		return err
	}
	if err := s.voidOpenUnlimitedInvoices(ctx, st.ID); err != nil {
		return err
	}
	now := s.now().UTC()
	if err := s.syncUnlimitedSubscriptionRow(ctx, us, st, accountID, now.UnixMilli()); err != nil {
		return err
	}
	s.recordUnlimitedConsoleEvent(ctx, us, st, accountID, op, now)
	return nil
}

// endUnlimitedSubscriptionNow ends the Stripe subscription st at once and
// returns its ended state; one that has ended already is returned as is.
// Ending it does not stop collection of its finalized invoices (they have
// been seen to stay open with a next payment attempt scheduled), so the open
// ones still need voidOpenUnlimitedInvoices.
func (s *Service) endUnlimitedSubscriptionNow(ctx context.Context, st stripeSubscription) (stripeSubscription, error) {
	if !stripeSubscriptionLive(st.Status) {
		return st, nil
	}
	ended, err := s.stripeClient.CancelSubscriptionNow(ctx, st.ID)
	if err != nil {
		// The reply may be lost after Stripe applied it, or another path
		// may have ended the subscription first.
		cur, rerr := s.stripeClient.RetrieveSubscription(ctx, st.ID)
		if rerr != nil || stripeSubscriptionLive(cur.Status) {
			return st, fmt.Errorf("%w: cancel subscription now: %v", ErrStripeUpstream, err)
		}
		ended = cur
	}
	return ended, nil
}

// unlimitedCurrentPeriodUnpaid reports whether the active subscription st has
// not paid its current period yet: its latest invoice is the renewal
// (subscription_cycle) for the current period, still a draft or open, with
// an amount due and nothing paid. cancel_at_period_end would keep that
// invoice due, so Stripe would still charge it after the buyer canceled.
// Seat change invoices and fully discounted renewals do not count.
func (s *Service) unlimitedCurrentPeriodUnpaid(ctx context.Context, st stripeSubscription) (bool, error) {
	invID := st.latestInvoiceID()
	if st.Status != "active" || invID == "" || st.CurrentPeriodStart <= 0 {
		return false, nil
	}
	inv, err := s.stripeClient.RetrieveInvoice(ctx, invID)
	if err != nil {
		return false, fmt.Errorf("%w: retrieve latest invoice: %v", ErrStripeUpstream, err)
	}
	if inv.Subscription != st.ID || inv.BillingReason != "subscription_cycle" ||
		(inv.Status != "draft" && inv.Status != "open") || inv.Paid || inv.AmountPaid != 0 || inv.AmountDue <= 0 {
		return false, nil
	}
	line, ok := inv.recurringLine()
	return ok && line.Period.Start == st.CurrentPeriodStart, nil
}

// unlimitedVoidMaxPages bounds the open invoice pages voidOpenUnlimitedInvoices reads.
const unlimitedVoidMaxPages = 10

// voidOpenUnlimitedInvoices voids every open invoice of the ended
// subscription subID that has collected nothing, which stops Stripe's payment
// retries for it: ending a subscription leaves its finalized invoices open
// and still retried. Paid invoices are never touched, and an open invoice
// with a partial payment, or one collected by hand (collection_method
// send_invoice), is left alone. Only a
// failure worth retrying (network, 5xx, 401, 403, 408, 409, 429) is returned: a
// list or void Stripe definitively refuses, or more open invoices than
// unlimitedVoidMaxPages pages hold, is logged at Error and skipped, so
// neither a Console cancel nor a webhook retries forever on it. Stripe may
// keep retrying a skipped invoice, so an operator must void it by hand.
//
// The listing pages with starting_after only on an invoice this pass leaves
// open, which stays in the status=open list. A voided invoice leaves that
// list, so after a page is voided the same anchor reads on from where the
// voided ones were; the cursor never names an invoice the pass changed.
func (s *Service) voidOpenUnlimitedInvoices(ctx context.Context, subID string) error {
	after := ""
	for page := 0; page < unlimitedVoidMaxPages; page++ {
		invs, more, err := s.stripeClient.ListOpenSubscriptionInvoices(ctx, subID, after)
		if err != nil {
			if unlimitedVoidRefused(err) {
				s.cfg.Logger.Error().Err(err).Str("subscription_id", subID).Msg("unlimited cancel: stripe refused to list open invoices of an ended subscription; any left open may still be retried; an operator must void them")
				return nil
			}
			return fmt.Errorf("%w: list open invoices: %v", ErrStripeUpstream, err)
		}
		for _, inv := range invs {
			if inv.Status != "open" {
				continue
			}
			// Only invoices Stripe collects itself are retried; one an operator
			// collects by hand is theirs to settle.
			if inv.Subscription != subID || inv.CollectionMethod != "charge_automatically" {
				after = inv.ID
				continue
			}
			if inv.Paid || inv.AmountPaid != 0 {
				s.cfg.Logger.Error().Str("subscription_id", subID).Str("invoice_id", inv.ID).Int64("amount_paid", inv.AmountPaid).Msg("unlimited cancel: open invoice of an ended subscription is partly paid; left open for an operator")
				after = inv.ID
				continue
			}
			if _, err := s.stripeClient.VoidInvoice(ctx, inv.ID); err != nil {
				cur, rerr := s.stripeClient.RetrieveInvoice(ctx, inv.ID)
				if rerr != nil {
					return fmt.Errorf("%w: void invoice: %v; re-read: %v", ErrStripeUpstream, err, rerr)
				}
				if cur.Status != "open" {
					// Paid or voided meanwhile: nothing is left to stop.
					continue
				}
				if unlimitedVoidRefused(err) {
					s.cfg.Logger.Error().Err(err).Str("subscription_id", subID).Str("invoice_id", inv.ID).Msg("unlimited cancel: stripe refused to void an open invoice of an ended subscription; may still be retried; an operator must void it")
					after = inv.ID
					continue
				}
				return fmt.Errorf("%w: void invoice: %v", ErrStripeUpstream, err)
			}
			s.cfg.Logger.Info().Str("subscription_id", subID).Str("invoice_id", inv.ID).Int64("amount_due", inv.AmountDue).Msg("unlimited cancel: open unpaid invoice voided")
		}
		if !more || len(invs) == 0 {
			return nil
		}
	}
	s.cfg.Logger.Error().Str("subscription_id", subID).Int("pages", unlimitedVoidMaxPages).Msg("unlimited cancel: more open invoices than one pass voids; the rest are left open for an operator")
	return nil
}

// unlimitedVoidRefused reports whether Stripe definitively refused a list or
// void call of voidOpenUnlimitedInvoices. A 401 or 403 is a key or
// permission problem, not a refusal of that invoice, so it stays retryable.
func unlimitedVoidRefused(err error) bool {
	var apiErr *stripeAPIError
	if errors.As(err, &apiErr) && apiErr != nil &&
		(apiErr.HTTPStatus == http.StatusUnauthorized || apiErr.HTTPStatus == http.StatusForbidden) {
		return false
	}
	return isDefinitiveStripeRejection(err)
}

// recordUnlimitedConsoleEvent logs a renewal change made in the Console (op is
// "cancel" or "resume") or by an operator (renewalLockEventOp). A buyer can do both several times in one period, so
// the event id carries the request time. A failure is only logged.
func (s *Service) recordUnlimitedConsoleEvent(ctx context.Context, us UnlimitedCardStore, st stripeSubscription, accountID, op string, now time.Time) {
	seats := 0
	if item, ok := st.item(); ok {
		seats = item.Quantity
	}
	nowMs := now.UnixMilli()
	evKey := fmt.Sprintf("%s:%d", st.ID, nowMs)
	evID := "console:" + op + ":" + evKey
	if len(evID) > 255 {
		evID = fmt.Sprintf("console:%s:%x", op, sha256.Sum256([]byte(evKey)))
	}
	if err := us.RecordUnlimitedSubscriptionEvent(ctx, billing.UnlimitedSubscriptionEvent{
		EventID:              evID,
		StripeSubscriptionID: st.ID,
		AccountID:            accountID,
		EventType:            "console." + op + "_requested",
		Status:               st.Status,
		CancelAtPeriodEnd:    st.CancelAtPeriodEnd,
		Agents:               seats,
		CanceledAtMs:         stripeSecToMs(st.CanceledAt),
		CancelAtMs:           stripeSecToMs(st.CancelAt),
		EventCreatedMs:       nowMs,
	}, now); err != nil {
		s.cfg.Logger.Warn().Err(err).Str("subscription_id", st.ID).Str("account_id", accountID).Str("op", op).Msg("unlimited renewal change: record subscription event failed")
	}
}

// ResumeUnlimited clears cancel_at_period_end on the account's live card
// subscription, so it renews again. Nothing is charged now: the next charge is
// the normal renewal (or trial conversion). Repeating it is a no-op.
func (s *Service) ResumeUnlimited(ctx context.Context, accountID string) error {
	us, sub, unlock, err := s.lockUnlimitedRenewal(ctx, accountID)
	if err != nil {
		return err
	}
	defer unlock()
	if err := us.PlanRenewalAllowed(ctx, accountID, billing.RenewalLockPlanUnlimited, sub.StripeSubscriptionID); err != nil {
		return err
	}
	// Resuming agrees to a later card charge, so an account that may not pay
	// by card, or could not use the plan because of an open dispute or an owed
	// clawback, cannot do it.
	_, ss, ok := s.unlimitedCard()
	if !ok || ss == nil {
		return ErrUnlimitedCardUnavailable
	}
	bal, err := s.store.PrepaidBalanceFor(ctx, accountID)
	if err != nil {
		return err
	}
	if bal.StripeBlocked() {
		return billing.ErrStripeAccountFrozen
	}
	if err := ss.CardPaymentsAllowed(ctx, accountID); err != nil {
		return err
	}
	st, err := s.stripeClient.RetrieveSubscription(ctx, sub.StripeSubscriptionID)
	if err != nil {
		return fmt.Errorf("%w: retrieve subscription: %v", ErrStripeUpstream, err)
	}
	if st.Status != "active" && st.Status != "trialing" {
		return ErrUnlimitedNotResumable
	}
	// Stripe sets cancel_at to the period end along with cancel_at_period_end;
	// any other date was set outside the Console and is not the buyer's to undo.
	if st.CancelAt > 0 && (!st.CancelAtPeriodEnd || st.CancelAt != st.CurrentPeriodEnd) {
		return ErrUnlimitedNotResumable
	}
	resumed := st.CancelAtPeriodEnd
	if !resumed {
		_, err := s.applyResumedUnlimited(ctx, us, st, accountID)
		return err
	}
	// The plan may have been revoked while Stripe was read.
	if _, _, err := s.liveUnlimitedSubscription(ctx, accountID); err != nil {
		return err
	}
	// Or stopped. A stop that comes later waits for this call (lockUnlimitedRenewal)
	// and then turns renewal off.
	if err := us.PlanRenewalAllowed(ctx, accountID, billing.RenewalLockPlanUnlimited, st.ID); err != nil {
		return err
	}
	// From here the caller leaving must not stop the work half way, and any
	// failure turns renewal off again: an error never leaves a renewal behind
	// that the ledger does not know. If that write fails too, the subscription
	// webhook of the first one applies Stripe's state and ends a revoked plan.
	ctx = context.WithoutCancel(ctx)
	st, err = s.stripeClient.SetSubscriptionCancelAtPeriodEnd(ctx, st.ID, false)
	if err != nil {
		err = fmt.Errorf("%w: resume subscription: %v", ErrStripeUpstream, err)
	} else {
		var ok bool
		if ok, err = s.applyResumedUnlimited(ctx, us, st, accountID); ok {
			s.recordUnlimitedConsoleEvent(ctx, us, st, accountID, "resume", s.now().UTC())
			return nil
		}
	}
	if errors.Is(err, ErrUnlimitedNotResumable) {
		return err
	}
	off, uerr := s.stripeClient.SetSubscriptionCancelAtPeriodEnd(ctx, sub.StripeSubscriptionID, true)
	if uerr == nil {
		uerr = s.syncUnlimitedSubscriptionRow(ctx, us, off, accountID, 0)
	}
	if uerr != nil {
		s.cfg.Logger.Error().Err(uerr).Str("subscription_id", sub.StripeSubscriptionID).Str("account_id", accountID).Msg("unlimited resume failed and turning renewal off again did not finish; the subscription webhook reconciles it")
	}
	return err
}

// applyResumedUnlimited writes st to the ledger and reports whether the plan
// renews. A refund or dispute may have revoked it meanwhile: the ledger then
// keeps it canceled, which wins, and the Stripe subscription is ended too.
func (s *Service) applyResumedUnlimited(ctx context.Context, us UnlimitedCardStore, st stripeSubscription, accountID string) (bool, error) {
	if err := s.syncUnlimitedSubscriptionRow(ctx, us, st, accountID, 0); err != nil {
		return false, err
	}
	if err := s.enforceUnlimitedCancel(ctx, us, st.ID, nil); err != nil {
		return false, err
	}
	row, found, err := us.GetUnlimitedSubscriptionByID(ctx, st.ID)
	if err != nil {
		return false, err
	}
	if !found || row.Status == "canceled" || st.CancelAtPeriodEnd || st.CancelAt > 0 {
		return false, ErrUnlimitedNotResumable
	}
	return true, nil
}

// ChangeUnlimitedSeats changes the seat count of the account's live card
// subscription.
func (s *Service) ChangeUnlimitedSeats(ctx context.Context, accountID string, seats int) (string, error) {
	if seats < 1 || seats > billing.UnlimitedMaxAgents {
		return "", billing.ErrPlanInvalidInput
	}
	us, sub, err := s.liveUnlimitedSubscription(ctx, accountID)
	if err != nil {
		return "", err
	}
	st, err := s.stripeClient.RetrieveSubscription(ctx, sub.StripeSubscriptionID)
	if err != nil {
		return "", fmt.Errorf("%w: retrieve subscription: %v", ErrStripeUpstream, err)
	}
	if sub.Mode == billing.UnlimitedModeTrial || st.Status == "trialing" {
		return "", billing.ErrUnlimitedSeatsInTrial
	}
	item, ok := st.item()
	if !ok || st.Status != "active" {
		return "", ErrUnlimitedNoSubscription
	}
	if item.Quantity == seats {
		return UnlimitedSeatsUnchanged, nil
	}
	increase := seats > item.Quantity
	if increase {
		// More seats charge the card now; a frozen account may still cancel
		// or give up seats.
		_, ss, ok := s.unlimitedCard()
		if !ok || ss == nil {
			return "", ErrUnlimitedCardUnavailable
		}
		if err := ss.CardPaymentsAllowed(ctx, accountID); err != nil {
			return "", err
		}
		// Last, right before the change in Stripe: a stop may have come during
		// the calls above.
		if err := us.PlanRenewalAllowed(ctx, accountID, billing.RenewalLockPlanUnlimited, st.ID); err != nil {
			return "", err
		}
	}
	updated, err := s.stripeClient.UpdateSubscriptionSeats(ctx, st.ID, item.ID, seats, increase)
	if err != nil {
		return "", fmt.Errorf("%w: update seats: %v", ErrStripeUpstream, err)
	}
	if err := s.syncUnlimitedSubscriptionRow(ctx, us, updated, accountID, 0); err != nil {
		return "", err
	}
	switch {
	case !increase:
		return UnlimitedSeatsScheduled, nil
	case updated.hasPendingUpdate():
		return UnlimitedSeatsPendingPayment, nil
	}
	return UnlimitedSeatsApplied, nil
}

// CreateUnlimitedPortal opens a Stripe Billing Portal session for the
// account's Stripe customer.
func (s *Service) CreateUnlimitedPortal(ctx context.Context, accountID, returnURL string) (string, error) {
	us, ss, ok := s.unlimitedCard()
	if !ok || ss == nil {
		return "", ErrUnlimitedCardUnavailable
	}
	portalConfig := strings.TrimSpace(s.cfg.Stripe.UnlimitedPortalConfigurationID)
	if portalConfig == "" {
		return "", ErrUnlimitedCardUnavailable
	}
	customerID := ""
	if cust, found, err := ss.GetStripeCustomer(ctx, accountID); err != nil {
		return "", err
	} else if found {
		customerID = cust.StripeCustomerID
	}
	if customerID == "" {
		if sub, found, err := us.GetUnlimitedCardSubscription(ctx, accountID); err != nil {
			return "", err
		} else if found {
			customerID = sub.StripeCustomerID
		}
	}
	if customerID == "" {
		return "", ErrUnlimitedNoCustomer
	}
	u, err := s.stripeClient.CreateBillingPortalSession(ctx, customerID, portalConfig, returnURL)
	if err != nil {
		return "", fmt.Errorf("%w: billing portal: %v", ErrStripeUpstream, err)
	}
	return u, nil
}

func unlimitedSubscriptionAccount(st stripeSubscription) (string, bool) {
	if st.Metadata["malibu_product"] != stripeUnlimitedProduct {
		return "", false
	}
	a := strings.TrimSpace(st.Metadata["account_id"])
	return a, accountIDPattern.MatchString(a)
}

func unlimitedSubscriptionMode(st stripeSubscription) string {
	switch m := st.Metadata["mode"]; m {
	case billing.UnlimitedModeTrial, billing.UnlimitedModeMonthly, billing.UnlimitedModeAnnual:
		return m
	}
	return billing.UnlimitedModeMonthly
}

// syncUnlimitedSubscriptionRow writes the Stripe subscription's state to
// the ledger row, creating the row on first sight.
func (s *Service) syncUnlimitedSubscriptionRow(ctx context.Context, us UnlimitedCardStore, st stripeSubscription, accountID string, eventTimeMs int64) error {
	seats := 0
	if item, ok := st.item(); ok {
		seats = item.Quantity
	}
	now := s.now().UTC()
	canceledAtMs := st.canceledAtMs()
	row, found, err := us.GetUnlimitedSubscriptionByID(ctx, st.ID)
	if err != nil {
		return err
	}
	if found {
		if row.AccountID != accountID {
			return billing.ErrStripeCustomerMismatch
		}
		if seats < 1 || seats > billing.UnlimitedMaxAgents {
			seats = 0
		}
		if err := us.SetUnlimitedSubscriptionStatusAt(ctx, st.ID, st.Status, st.CancelAtPeriodEnd, st.CurrentPeriodStart*1000, st.CurrentPeriodEnd*1000, st.TrialEnd*1000, seats, canceledAtMs, eventTimeMs, now); err != nil {
			return err
		}
		return us.BackfillUnlimitedSubscriptionAttribution(ctx, st.ID, st.Metadata["src"], st.Metadata["referral_code"], now)
	}
	return us.UpsertUnlimitedSubscription(ctx, billing.UnlimitedSubscriptionWrite{
		AccountID: accountID, StripeSubscriptionID: st.ID, StripeCustomerID: st.Customer,
		Mode: unlimitedSubscriptionMode(st), Status: st.Status, Agents: seats,
		TrialEndMs: st.TrialEnd * 1000, PeriodStartMs: st.CurrentPeriodStart * 1000, PeriodEndMs: st.CurrentPeriodEnd * 1000,
		CancelAtPeriodEnd: st.CancelAtPeriodEnd, CanceledAtMs: canceledAtMs, EventTimeMs: eventTimeMs,
		Src: st.Metadata["src"], ReferralCode: st.Metadata["referral_code"],
	}, now)
}

func stripeSubscriptionLive(status string) bool {
	switch status {
	case "canceled", "incomplete_expired":
		return false
	}
	return true
}

// enforceUnlimitedCancel ends the Stripe subscription at once when the ledger
// holds it canceled (revoked by a refund or dispute, or never granted) while
// Stripe would keep billing it.
func (s *Service) enforceUnlimitedCancel(ctx context.Context, us UnlimitedCardStore, subID string, st *stripeSubscription) error {
	row, found, err := us.GetUnlimitedSubscriptionByID(ctx, subID)
	if err != nil || !found || row.Status != "canceled" {
		return err
	}
	wasLive := true
	if st != nil {
		wasLive = stripeSubscriptionLive(st.Status)
	} else {
		cur, err := s.stripeClient.RetrieveSubscription(ctx, subID)
		if err != nil {
			return fmt.Errorf("%w: retrieve subscription: %v", ErrStripeUpstream, err)
		}
		wasLive = stripeSubscriptionLive(cur.Status)
	}
	if !wasLive {
		if st != nil {
			st.Status = "canceled"
		}
		return nil
	}
	if _, err := s.stripeClient.CancelSubscriptionNow(ctx, subID); err != nil {
		return fmt.Errorf("%w: cancel subscription: %v", ErrStripeUpstream, err)
	}
	if st != nil {
		st.Status = "canceled"
	}
	s.cfg.Logger.Info().Str("subscription_id", subID).Str("account_id", row.AccountID).Msg("unlimited stripe subscription canceled after ledger cancel")
	return nil
}

// CancelUnlimitedSubscriptionsAtStripe cancels exact Stripe subscription IDs
// transitioned to canceled by operator RevokeUnlimited so accounts are never
// rebilled next cycle.
func (s *Service) CancelUnlimitedSubscriptionsAtStripe(ctx context.Context, accountID string, subIDs []string) (int, error) {
	if len(subIDs) == 0 {
		return 0, nil
	}
	if !s.stripeOpen() {
		return 0, ErrUnlimitedCardUnavailable
	}
	canceled := 0
	for _, subID := range subIDs {
		subID = strings.TrimSpace(subID)
		if subID == "" {
			continue
		}
		st, err := s.stripeClient.RetrieveSubscription(ctx, subID)
		if err != nil {
			var apiErr *stripeAPIError
			if errors.As(err, &apiErr) && apiErr.HTTPStatus == http.StatusNotFound {
				continue
			}
			return canceled, fmt.Errorf("%w: retrieve unlimited subscription: %v", ErrStripeUpstream, err)
		}
		if !stripeSubscriptionLive(st.Status) {
			continue
		}
		ended, err := s.endUnlimitedSubscriptionNow(ctx, st)
		if err != nil {
			return canceled, err
		}
		_ = s.voidOpenUnlimitedInvoices(ctx, ended.ID)
		if us, _, ok := s.unlimitedCard(); ok {
			_ = s.syncUnlimitedSubscriptionRow(ctx, us, ended, accountID, s.now().UTC().UnixMilli())
		}
		canceled++
	}
	return canceled, nil
}

// unlimitedEventResult is what an Unlimited or Pass webhook handler did.
type unlimitedEventResult struct {
	handled bool
	product string
	status  int
	code    string
	message string
	// accountID with revokeFreeTier or recheckFreeTier asks the Gateway to
	// act on the account's wallet free tier, as the pay-as-you-go dispute
	// and refund paths do.
	accountID                       string
	revokeFreeTier, recheckFreeTier bool
}

func unlimitedFail(err error) unlimitedEventResult {
	if errors.Is(err, billing.ErrStripeCustomerMismatch) {
		return unlimitedEventResult{handled: true, status: http.StatusBadRequest, code: "customer_mismatch", message: "Stripe customer does not match account"}
	}
	return unlimitedEventResult{handled: true, status: http.StatusServiceUnavailable, code: "stripe_unavailable", message: "Could not apply Unlimited subscription event; retry"}
}

// handleUnlimitedSubscriptionEvent syncs a subscription named by
// checkout.session.completed, invoice.payment_failed or
// customer.subscription.*; handled is false for subscriptions that are not
// Unlimited ones.
func eventSignalsCancelTransition(eventType string, objRaw, prevRaw json.RawMessage) bool {
	if eventType != "customer.subscription.updated" {
		return false
	}
	var obj struct {
		Status            string `json:"status"`
		CancelAtPeriodEnd bool   `json:"cancel_at_period_end"`
	}
	if err := json.Unmarshal(objRaw, &obj); err != nil {
		return false
	}
	if obj.Status == "canceled" || !obj.CancelAtPeriodEnd || len(prevRaw) == 0 {
		return false
	}
	var prev struct {
		CancelAtPeriodEnd *bool `json:"cancel_at_period_end"`
	}
	if err := json.Unmarshal(prevRaw, &prev); err != nil {
		return false
	}
	return prev.CancelAtPeriodEnd != nil && !*prev.CancelAtPeriodEnd
}

type unlimitedSubEventSnapshot struct {
	Status            string
	CancelAtPeriodEnd bool
	CanceledAtMs      int64
	CancelAtMs        int64
	Agents            int
	Valid             bool
}

func parseUnlimitedSubEventSnapshot(objRaw json.RawMessage) unlimitedSubEventSnapshot {
	if len(objRaw) == 0 {
		return unlimitedSubEventSnapshot{}
	}
	var obj stripeSubscription
	if err := json.Unmarshal(objRaw, &obj); err != nil || strings.TrimSpace(obj.Status) == "" {
		return unlimitedSubEventSnapshot{}
	}
	agents := 0
	if item, ok := obj.item(); ok {
		agents = item.Quantity
	}
	return unlimitedSubEventSnapshot{
		Status:            obj.Status,
		CancelAtPeriodEnd: obj.CancelAtPeriodEnd,
		CanceledAtMs:      stripeSecToMs(obj.CanceledAt),
		CancelAtMs:        stripeSecToMs(obj.CancelAt),
		Agents:            agents,
		Valid:             true,
	}
}

func (s *Service) handleUnlimitedSubscriptionEvent(ctx context.Context, eventID, eventType, subID, checkoutSessionID string, eventCreatedMs int64, isCancelTransition bool, snap unlimitedSubEventSnapshot) unlimitedEventResult {
	us, _, ok := s.unlimitedCard()
	if !ok || strings.TrimSpace(subID) == "" {
		return unlimitedEventResult{}
	}
	st, err := s.stripeClient.RetrieveSubscription(ctx, subID)
	if err != nil {
		s.cfg.Logger.Warn().Err(err).Str("event_id", eventID).Str("subscription_id", subID).Msg("unlimited webhook: retrieve subscription failed")
		return unlimitedFail(err)
	}
	accountID, ok := unlimitedSubscriptionAccount(st)
	if !ok {
		return unlimitedEventResult{}
	}
	recordEv := func(statusOverride string, canceledAtOverrideMs int64) {
		evStatus := st.Status
		evCancelAtPeriodEnd := st.CancelAtPeriodEnd
		evCanceledAtMs := stripeSecToMs(st.CanceledAt)
		evCancelAtMs := stripeSecToMs(st.CancelAt)
		evAgents := 0
		if item, ok := st.item(); ok {
			evAgents = item.Quantity
		}
		if snap.Valid {
			evStatus = snap.Status
			evCancelAtPeriodEnd = snap.CancelAtPeriodEnd
			evCanceledAtMs = snap.CanceledAtMs
			evCancelAtMs = snap.CancelAtMs
			if snap.Agents > 0 {
				evAgents = snap.Agents
			}
		}
		if statusOverride != "" {
			evStatus = statusOverride
		}
		if canceledAtOverrideMs > 0 {
			evCanceledAtMs = canceledAtOverrideMs
		}
		if err := us.RecordUnlimitedSubscriptionEvent(ctx, billing.UnlimitedSubscriptionEvent{
			EventID:              eventID,
			StripeSubscriptionID: st.ID,
			AccountID:            accountID,
			EventType:            eventType,
			Status:               evStatus,
			CancelAtPeriodEnd:    evCancelAtPeriodEnd,
			Agents:               evAgents,
			CanceledAtMs:         evCanceledAtMs,
			CancelAtMs:           evCancelAtMs,
			EventCreatedMs:       eventCreatedMs,
		}, s.now().UTC()); err != nil {
			s.cfg.Logger.Warn().Err(err).Str("event_id", eventID).Str("event_type", eventType).Str("subscription_id", st.ID).Msg("unlimited webhook: record subscription event failed")
		}
		s.cfg.Logger.Info().
			Str("event_id", eventID).
			Str("event_type", eventType).
			Str("subscription_id", st.ID).
			Str("account_id", accountID).
			Str("status", evStatus).
			Bool("cancel_at_period_end", evCancelAtPeriodEnd).
			Int64("canceled_at_ms", evCanceledAtMs).
			Int64("event_created_ms", eventCreatedMs).
			Msg("unlimited subscription event synced")
	}
	// Verify ownership and whether the ledger already canceled this subscription
	// before applying renewal locks so mismatched metadata cannot cancel another
	// account's subscription and already-canceled rows go straight to force cancel.
	alreadyCanceled := false
	if row, found, rErr := us.GetUnlimitedSubscriptionByID(ctx, st.ID); rErr != nil {
		return unlimitedFail(rErr)
	} else if found && row.AccountID != accountID {
		return unlimitedFail(billing.ErrStripeCustomerMismatch)
	} else if found && row.Status == "canceled" {
		alreadyCanceled = true
	}
	// Only events whose payload signals a cancel transition may stamp
	// cancel_requested_at_ms from event.created; delayed or unrelated events
	// re-read live Stripe state and must not backdate a later cancel request.
	syncEventTimeMs := int64(0)
	if isCancelTransition {
		syncEventTimeMs = eventCreatedMs
	}
	// Serialize renewal-lock reapplication and ledger sync per account with
	// Console cancel/resume and stopPlan.
	v, _ := s.unlimitedRenewalLocks.LoadOrStore(accountID, &sync.Mutex{})
	mu := v.(*sync.Mutex)
	var lockErr, syncErr error
	func() {
		mu.Lock()
		defer mu.Unlock()
		// Again: a payment may have succeeded, or a stop ended it, during the wait.
		if st, lockErr = s.stripeClient.RetrieveSubscription(ctx, subID); lockErr != nil {
			return
		}
		if acct, ok := unlimitedSubscriptionAccount(st); st.ID != subID || !ok || acct != accountID {
			lockErr = billing.ErrStripeCustomerMismatch
			return
		}
		// Before the ledger sync, so that a locked plan never shows there as running
		// to the end of a period that is not paid.
		if !alreadyCanceled {
			if st, lockErr = s.reapplyRenewalLock(ctx, us, st, accountID, billing.RenewalLockPlanUnlimited); lockErr != nil {
				return
			}
		}
		syncErr = s.syncUnlimitedSubscriptionRow(ctx, us, st, accountID, syncEventTimeMs)
	}()
	if lockErr != nil {
		s.cfg.Logger.Warn().Err(lockErr).Str("event_id", eventID).Str("subscription_id", subID).Msg("unlimited webhook: reread subscription or enforce renewal lock failed")
		return unlimitedFail(lockErr)
	}
	if err := syncErr; err != nil {
		if errors.Is(err, billing.ErrUnlimitedStripeSubscriptionActive) {
			// A second subscription while one is live never grants: end it if still live.
			if !stripeSubscriptionLive(st.Status) {
				if vErr := s.voidOpenUnlimitedInvoices(ctx, st.ID); vErr != nil {
					s.cfg.Logger.Warn().Err(vErr).Str("event_id", eventID).Str("subscription_id", st.ID).Msg("unlimited webhook: void open invoices of duplicate subscription failed")
					return unlimitedFail(vErr)
				}
				recordEv("", 0)
				return s.healDuplicateSubscriptionInvoice(ctx, us, eventID, st)
			}
			canceledSub, cErr := s.stripeClient.CancelSubscriptionNow(ctx, st.ID)
			if cErr != nil {
				s.cfg.Logger.Warn().Err(cErr).Str("event_id", eventID).Str("subscription_id", st.ID).Msg("unlimited webhook: cancel duplicate subscription failed")
				return unlimitedFail(cErr)
			}
			if vErr := s.voidOpenUnlimitedInvoices(ctx, st.ID); vErr != nil {
				s.cfg.Logger.Warn().Err(vErr).Str("event_id", eventID).Str("subscription_id", st.ID).Msg("unlimited webhook: void open invoices of duplicate subscription failed")
				return unlimitedFail(vErr)
			}
			canceledMs := stripeSecToMs(canceledSub.CanceledAt)
			if canceledMs <= 0 {
				canceledMs = stripeSecToMs(st.CanceledAt)
			}
			if canceledMs <= 0 {
				canceledMs = s.now().UTC().UnixMilli()
			}
			recordEv("canceled", canceledMs)
			s.cfg.Logger.Warn().Str("event_id", eventID).Str("subscription_id", st.ID).Str("account_id", accountID).Msg("unlimited webhook: duplicate live subscription canceled")
			if res := s.healDuplicateSubscriptionInvoice(ctx, us, eventID, st); res.status != 0 {
				return res
			}
			if cid := canceledSub.latestInvoiceID(); cid != "" && cid != st.latestInvoiceID() {
				return s.healDuplicateSubscriptionInvoice(ctx, us, eventID, canceledSub)
			}
			return unlimitedEventResult{handled: true}
		}
		s.cfg.Logger.Warn().Err(err).Str("event_id", eventID).Str("event_type", eventType).Str("subscription_id", st.ID).Msg("unlimited webhook: subscription sync failed")
		return unlimitedFail(err)
	}
	if err := s.enforceUnlimitedCancel(ctx, us, st.ID, &st); err != nil {
		s.cfg.Logger.Warn().Err(err).Str("event_id", eventID).Str("subscription_id", st.ID).Msg("unlimited webhook: enforce cancel failed")
		return unlimitedFail(err)
	}
	// A subscription already set to cancel at period end whose payment then
	// fails (a renewal charged in the hour after a cancel, or a cancel made
	// before delinquent subscriptions were ended at once) has no paid period
	// left to run out: end it now, as a Console cancel would.
	if st.CancelAtPeriodEnd && unlimitedCancelNowStatus(st.Status) {
		ended, err := s.endUnlimitedSubscriptionNow(ctx, st)
		if err == nil {
			err = s.syncUnlimitedSubscriptionRow(ctx, us, ended, accountID, 0)
		}
		if err != nil {
			s.cfg.Logger.Warn().Err(err).Str("event_id", eventID).Str("subscription_id", st.ID).Str("status", st.Status).Msg("unlimited webhook: end canceling delinquent subscription failed")
			return unlimitedFail(err)
		}
		s.cfg.Logger.Info().Str("event_id", eventID).Str("subscription_id", st.ID).Str("account_id", accountID).Str("status", st.Status).Msg("unlimited webhook: canceling subscription went delinquent; ended at once")
		st = ended
	}
	evStatus := ""
	evCanceledMs := int64(0)
	if !snap.Valid {
		if row, found, rErr := us.GetUnlimitedSubscriptionByID(ctx, st.ID); rErr == nil && found && row.Status == "canceled" {
			evStatus = "canceled"
			if stripeSecToMs(st.CanceledAt) == 0 {
				evCanceledMs = s.now().UTC().UnixMilli()
			}
		}
	}
	recordEv(evStatus, evCanceledMs)
	// An ended subscription leaves its open invoices open, and an open
	// invoice could still be paid by hand or charged again by an operator.
	// Every ended Unlimited subscription gets them voided, however it ended
	// (Console, dunning, Dashboard or revocation): no service follows an
	// ended subscription, and a paid one would only be refunded. This also
	// finishes a Console cancel that failed part way. It runs after the
	// ledger sync and the event record, so a Stripe outage only delays the
	// cleanup; a failure worth retrying makes Stripe deliver the event again.
	if !stripeSubscriptionLive(st.Status) {
		if err := s.voidOpenUnlimitedInvoices(ctx, st.ID); err != nil {
			s.cfg.Logger.Warn().Err(err).Str("event_id", eventID).Str("subscription_id", st.ID).Msg("unlimited webhook: void open invoices of ended subscription failed")
			return unlimitedFail(err)
		}
	}
	if eventType == "checkout.session.completed" {
		if err := s.bindUnlimitedAttributionSubscription(ctx, accountID, checkoutSessionID, st.ID); err != nil {
			return unlimitedFail(err)
		}
		if res := s.enqueueBoundLatestInvoiceConversions(ctx, us, eventID, st, accountID); res.status != 0 {
			return res
		}
	}
	if !stripeSubscriptionLive(st.Status) {
		return s.healDuplicateSubscriptionInvoice(ctx, us, eventID, st)
	}
	return s.healUnlimitedLatestInvoice(ctx, us, eventID, st)
}

// enqueueBoundLatestInvoiceConversions backfills ad conversions when
// invoice.paid arrived and was granted before checkout.session.completed bound
// the subscription to its exact checkout session.
func (s *Service) enqueueBoundLatestInvoiceConversions(ctx context.Context, us UnlimitedCardStore, eventID string, st stripeSubscription, accountID string) unlimitedEventResult {
	if !s.cfg.Conversions.AnyEnabled() {
		return unlimitedEventResult{}
	}
	invID := st.latestInvoiceID()
	if invID == "" {
		return unlimitedEventResult{}
	}
	g, err := us.GetUnlimitedInvoiceGrant(ctx, invID)
	if err != nil {
		if errors.Is(err, billing.ErrPlanInvalidInput) {
			return unlimitedEventResult{}
		}
		return unlimitedFail(err)
	}
	if !g.Found || !g.Granted || g.Status == "canceled" || st.Status == "canceled" {
		return unlimitedEventResult{}
	}
	inv, err := s.stripeClient.RetrieveInvoice(ctx, invID)
	if err != nil {
		return unlimitedFail(err)
	}
	if !inv.Paid || inv.Status != "paid" || inv.AmountPaid <= 0 || inv.chargeReversed() {
		return unlimitedEventResult{}
	}
	if err := s.enqueueUnlimitedPaidConversions(ctx, inv, st, accountID, s.now().UTC()); err != nil {
		s.cfg.Logger.Warn().Err(err).Str("event_id", eventID).Str("invoice_id", invID).Str("subscription_id", st.ID).Msg("unlimited webhook: backfill ad conversions after session bind failed")
		return unlimitedFail(err)
	}
	return unlimitedEventResult{}
}

// healUnlimitedLatestInvoice mints the subscription's latest invoice when it
// is paid but missing from the ledger, for example because its invoice.paid
// event reached a Coordinator colour that predates card subscriptions and
// acknowledged it without applying it. It only sees the latest invoice, so
// it helps when that invoice's other events reach a current colour;
// resending the dropped invoice.paid from Stripe is the main recovery.
func (s *Service) healUnlimitedLatestInvoice(ctx context.Context, us UnlimitedCardStore, eventID string, st stripeSubscription) unlimitedEventResult {
	done := unlimitedEventResult{handled: true}
	invID := st.latestInvoiceID()
	if invID == "" {
		return done
	}
	g, err := us.GetUnlimitedInvoiceGrant(ctx, invID)
	if err != nil {
		if errors.Is(err, billing.ErrPlanInvalidInput) {
			return done
		}
		return unlimitedFail(err)
	}
	if g.Found {
		return done
	}
	inv, err := s.stripeClient.RetrieveInvoice(ctx, invID)
	if err != nil {
		return unlimitedFail(err)
	}
	if !inv.Paid || inv.Status != "paid" || inv.AmountPaid <= 0 {
		return done
	}
	s.cfg.Logger.Warn().Str("event_id", eventID).Str("invoice_id", invID).Str("subscription_id", st.ID).Msg("unlimited webhook: paid invoice missing from the ledger; applying it")
	if res := s.handleUnlimitedInvoicePaid(ctx, eventID, invID); res.status != 0 {
		// The subscription state is already synced; the invoice's own
		// invoice.paid retries (or an operator resend) carry the fix, so a
		// stuck invoice never holds subscription events hostage.
		s.cfg.Logger.Error().Str("event_id", eventID).Str("invoice_id", invID).Str("subscription_id", st.ID).Int("status", res.status).Str("code", res.code).Msg("unlimited webhook: could not apply the latest invoice; left for invoice.paid retry")
	}
	return done
}

// healDuplicateSubscriptionInvoice ensures a duplicate subscription's paid
// latest_invoice is recorded non-granting and idempotently refunded. Unlike
// healUnlimitedLatestInvoice, it propagates transient refund/DB failures so
// Stripe retries the webhook, and retries refunds for already-recorded
// ungranted invoices.
func (s *Service) healDuplicateSubscriptionInvoice(ctx context.Context, us UnlimitedCardStore, eventID string, st stripeSubscription) unlimitedEventResult {
	done := unlimitedEventResult{handled: true}
	invID := st.latestInvoiceID()
	if invID == "" {
		return done
	}
	g, err := us.GetUnlimitedInvoiceGrant(ctx, invID)
	if err != nil {
		if errors.Is(err, billing.ErrPlanInvalidInput) {
			return done
		}
		return unlimitedFail(err)
	}
	if g.Found && g.Granted {
		return done
	}
	inv, err := s.stripeClient.RetrieveInvoice(ctx, invID)
	if err != nil {
		return unlimitedFail(err)
	}
	if !inv.Paid || inv.Status != "paid" || inv.AmountPaid <= 0 || inv.chargeReversed() {
		return done
	}
	if g.Found {
		pi := g.PaymentIntentID
		if pi == "" {
			pi = inv.PaymentIntent
		}
		if pi == "" {
			return done
		}
		if err := s.stripeClient.RefundPaymentIntent(ctx, pi, stripeUnlimitedProduct, refundReasonNoEntitlement, "unlim-refund:"+invID); err != nil {
			var apiErr *stripeAPIError
			if !errors.As(err, &apiErr) || apiErr.Code != "charge_already_refunded" {
				s.cfg.Logger.Warn().Err(err).Str("event_id", eventID).Str("invoice_id", invID).Msg("unlimited webhook: duplicate invoice refund retry failed")
				return unlimitedFail(err)
			}
		}
		return done
	}
	s.cfg.Logger.Warn().Str("event_id", eventID).Str("invoice_id", invID).Str("subscription_id", st.ID).Msg("unlimited webhook: duplicate paid invoice missing from the ledger; applying and refunding")
	if res := s.handleUnlimitedInvoicePaid(ctx, eventID, invID); res.status != 0 {
		return res
	}
	return done
}

// handleUnlimitedInvoicePaid mints the paid invoice into the ledger. An
// invoice the ledger records without a grant (trial already used, another
// live subscription or balance period, subscriber cap, revoked or canceled
// subscription, or a seat invoice that cannot apply) is refunded, and a
// subscription the ledger holds canceled is ended in Stripe.
func (s *Service) handleUnlimitedInvoicePaid(ctx context.Context, eventID, invoiceID string) unlimitedEventResult {
	us, ss, ok := s.unlimitedCard()
	if !ok || strings.TrimSpace(invoiceID) == "" {
		return unlimitedEventResult{}
	}
	inv, err := s.stripeClient.RetrieveInvoice(ctx, invoiceID)
	if err != nil {
		s.cfg.Logger.Warn().Err(err).Str("event_id", eventID).Str("invoice_id", invoiceID).Msg("unlimited webhook: retrieve invoice failed")
		return unlimitedFail(err)
	}
	if inv.Subscription == "" {
		return unlimitedEventResult{}
	}
	st, err := s.stripeClient.RetrieveSubscription(ctx, inv.Subscription)
	if err != nil {
		s.cfg.Logger.Warn().Err(err).Str("event_id", eventID).Str("subscription_id", inv.Subscription).Msg("unlimited webhook: retrieve subscription failed")
		return unlimitedFail(err)
	}
	accountID, ok := unlimitedSubscriptionAccount(st)
	if !ok {
		return unlimitedEventResult{}
	}
	if !inv.Paid || inv.Status != "paid" {
		s.cfg.Logger.Warn().Str("event_id", eventID).Str("invoice_id", inv.ID).Str("status", inv.Status).Msg("unlimited webhook: invoice not paid yet; retry")
		return unlimitedFail(errors.New("invoice not paid"))
	}
	seatInvoice := inv.BillingReason == "subscription_update"
	isInitialSub := !seatInvoice && inv.BillingReason == "subscription_create"
	hasPromoScope := !seatInvoice && (isInitialSub || inv.discountCents() > 0)
	var promoCode, stripeCouponID string
	var promoReservationID int64
	if hasPromoScope {
		promoCode = strings.TrimSpace(st.Metadata["promo_code"])
		stripeCouponID = inv.discountCouponID()
		if rawResID := strings.TrimSpace(st.Metadata["promo_reservation_id"]); rawResID != "" {
			if parsed, parseErr := strconv.ParseInt(rawResID, 10, 64); parseErr == nil && parsed > 0 {
				promoReservationID = parsed
			}
		}
	}
	var referralCode string
	if isInitialSub {
		referralCode = strings.TrimSpace(st.Metadata["referral_code"])
	}
	in := billing.UnlimitedInvoiceInput{
		InvoiceID: inv.ID, SubscriptionID: st.ID, AccountID: accountID, CustomerID: inv.Customer,
		PaymentIntentID: inv.PaymentIntent, CardFingerprint: inv.cardFingerprint(), AmountCents: inv.AmountPaid,
		SubtotalCents: inv.Subtotal, DiscountCents: inv.discountCents(),
		PromoCode: promoCode, StripeCouponID: stripeCouponID, PromoReservationID: promoReservationID,
		ReferralCode: referralCode, ChargeDisputed: inv.chargeDisputed(),
		SubStatus: st.Status, CheckoutMode: st.Metadata["mode"], BillingReason: inv.BillingReason, TrialEndMs: st.TrialEnd * 1000,
	}
	now := s.now().UTC()
	if inv.chargeReversed() {
		// The payment was refunded or disputed before the ledger saw the
		// invoice (a dropped or retried event): it never grants, and the
		// money is already back with the buyer or in dispute.
		// Only the subscription's current invoice ends it: an old reversed
		// invoice resent later leaves a subscription that renewed since.
		cancel := !seatInvoice && st.latestInvoiceID() == inv.ID
		return s.rejectUnlimitedInvoice(ctx, us, eventID, "charge refunded or disputed", in, st, cancel, false)
	}
	if isInitialSub {
		refused, err := s.subscriptionCheckoutRefused(ctx, us, accountID, in.CardFingerprint, inv.ID)
		if err != nil {
			return unlimitedFail(err)
		}
		if refused {
			return s.rejectUnlimitedInvoice(ctx, us, eventID, "the account may not have this plan", in, st, true, true)
		}
	}
	var reject string
	switch {
	case !strings.EqualFold(inv.Currency, "usd") || inv.Lines.HasMore:
		reject = "invoice not usable"
	case seatInvoice && inv.AmountPaid == 0 && inv.discountCents() > 0:
		reject = "zero-amount discounted invoice forbidden"
	case seatInvoice:
		in.Agents = inv.maxQuantity()
		_, err = us.MintUnlimitedSeatInvoice(ctx, in, now)
	case inv.AmountPaid == 0 && !seatInvoice && (inv.discountCents() > 0 || (isInitialSub && promoCode != "")):
		reject = "zero-amount discounted invoice forbidden"
	case inv.AmountPaid > 0:
		line, ok := inv.recurringLine()
		if !ok {
			reject = "no single recurring line"
			break
		}
		in.Agents, in.PeriodStartMs, in.PeriodEndMs = line.Quantity, line.Period.Start*1000, line.Period.End*1000
		_, err = us.MintUnlimitedSubscriptionInvoice(ctx, in, now)
	}
	if _, _, refused := billing.PlanRefusal(err); refused {
		// Stopped after the check above.
		return s.rejectUnlimitedInvoice(ctx, us, eventID, err.Error(), in, st, true, true)
	}
	if err != nil && (errors.Is(err, billing.ErrUnlimitedInvoiceAmount) || errors.Is(err, billing.ErrPlanInvalidInput)) {
		reject, err = err.Error(), nil
	}
	if err != nil {
		s.cfg.Logger.Warn().Err(err).Str("event_id", eventID).Str("invoice_id", inv.ID).Str("account_id", accountID).Int64("amount_cents", inv.AmountPaid).Str("billing_reason", inv.BillingReason).Msg("unlimited webhook: invoice mint failed")
		return unlimitedFail(err)
	}
	if reject != "" && inv.BillingReason != "subscription_create" && !seatInvoice {
		// A renewal (or any other invoice on a running subscription, such as
		// a manual one) that matches no plan price points at drift on our side
		// (a price change not yet migrated in Stripe, tax or a discount
		// turned on): never refund and cancel paying subscribers
		// automatically. Stripe retries while an operator fixes the cause.
		s.cfg.Logger.Error().Str("event_id", eventID).Str("invoice_id", inv.ID).Str("subscription_id", st.ID).Str("account_id", accountID).Int64("amount_cents", inv.AmountPaid).Str("reason", reject).Msg("unlimited webhook: renewal invoice cannot mint; needs operator review")
		return unlimitedFail(errors.New(reject))
	}
	if reject != "" {
		return s.rejectUnlimitedInvoice(ctx, us, eventID, reject, in, st, !seatInvoice, true)
	}
	grantedPaid, refunded := false, false
	if inv.AmountPaid > 0 {
		grant, err := us.GetUnlimitedInvoiceGrant(ctx, inv.ID)
		if err != nil {
			return unlimitedFail(err)
		}
		if grant.Found && !grant.Granted && grant.PaymentIntentID != "" {
			if err := s.stripeClient.RefundPaymentIntent(ctx, grant.PaymentIntentID, stripeUnlimitedProduct, refundReasonNoEntitlement, "unlim-refund:"+inv.ID); err != nil {
				var apiErr *stripeAPIError
				if !errors.As(err, &apiErr) || apiErr.Code != "charge_already_refunded" {
					s.cfg.Logger.Warn().Err(err).Str("event_id", eventID).Str("invoice_id", inv.ID).Msg("unlimited webhook: refund of non-granting invoice failed")
					return unlimitedFail(err)
				}
			}
			s.cfg.Logger.Warn().Str("event_id", eventID).Str("invoice_id", inv.ID).Str("account_id", accountID).Msg("unlimited webhook: invoice granted nothing; refunded")
			refunded = true
		} else if grant.Found && grant.Granted && grant.Status != "canceled" && st.Status != "canceled" {
			grantedPaid = true
		}
	}
	if err := s.syncUnlimitedSubscriptionRow(ctx, us, st, accountID, 0); err != nil && !errors.Is(err, billing.ErrUnlimitedStripeSubscriptionActive) {
		s.cfg.Logger.Warn().Err(err).Str("event_id", eventID).Str("subscription_id", st.ID).Msg("unlimited webhook: subscription sync after invoice failed")
		return unlimitedFail(err)
	}
	if err := s.enforceUnlimitedCancel(ctx, us, st.ID, &st); err != nil {
		return unlimitedFail(err)
	}
	// A renewal, or a checkout opened before the block, still charges the
	// card. The payment stands; the operator decides about the subscription.
	// A refunded payment needs no warning. The lookup is observational (the
	// grant has already committed), so a read failure is logged without
	// forcing Stripe to retry the webhook.
	if ss != nil && inv.AmountPaid > 0 && !refunded {
		blocked, err := ss.AccountCardsBlocked(ctx, accountID)
		if err != nil {
			s.cfg.Logger.Warn().Err(err).Str("event_id", eventID).Str("account_id", accountID).Msg("account card block lookup failed; keeping granted subscription payment")
		} else if blocked {
			s.cfg.Logger.Warn().Str("event_id", eventID).Str("invoice_id", inv.ID).Str("subscription_id", st.ID).Str("account_id", accountID).Msg("card subscription paid on an account with card payments off; cancel it to stop renewals")
		}
	}
	// Enqueue ad conversions only after the billing grant, subscription sync,
	// and cancel enforcement have committed. On a transient outbox error,
	// returning unlimitedFail triggers an idempotent Stripe replay (the grant
	// lookup above still reports Found=true, Granted=true).
	if grantedPaid && st.Status != "canceled" {
		if err := s.enqueueUnlimitedPaidConversions(ctx, inv, st, accountID, now); err != nil {
			return unlimitedFail(err)
		}
	}
	return unlimitedEventResult{handled: true}
}

// rejectUnlimitedInvoice handles a paid invoice that can never mint: it is
// stored without a grant, refunded, and (unless it is a seat invoice) its
// subscription is ended in Stripe, since the next renewal would fail the same
// way. Periods already granted keep their end dates.
func (s *Service) rejectUnlimitedInvoice(ctx context.Context, us UnlimitedCardStore, eventID, reason string, in billing.UnlimitedInvoiceInput, st stripeSubscription, cancel, refund bool) unlimitedEventResult {
	s.cfg.Logger.Error().Str("event_id", eventID).Str("invoice_id", in.InvoiceID).Str("subscription_id", st.ID).Str("account_id", in.AccountID).Int64("amount_cents", in.AmountCents).Str("reason", reason).Msg("unlimited webhook: invoice can never grant; refunding")
	if err := us.RecordUnlimitedInvoiceRejected(ctx, in, s.now().UTC()); err != nil {
		return unlimitedFail(err)
	}
	if g, err := us.GetUnlimitedInvoiceGrant(ctx, in.InvoiceID); err != nil {
		return unlimitedFail(err)
	} else if g.Granted {
		// An earlier delivery granted this invoice: never refund it here.
		s.cfg.Logger.Error().Str("event_id", eventID).Str("invoice_id", in.InvoiceID).Msg("unlimited webhook: rejected invoice was already granted; left in place")
		return unlimitedEventResult{handled: true}
	}
	if refund && in.PaymentIntentID != "" && in.AmountCents > 0 {
		if err := s.stripeClient.RefundPaymentIntent(ctx, in.PaymentIntentID, stripeUnlimitedProduct, refundReasonNoEntitlement, "unlim-refund:"+in.InvoiceID); err != nil {
			var apiErr *stripeAPIError
			if !errors.As(err, &apiErr) || apiErr.Code != "charge_already_refunded" {
				return unlimitedFail(err)
			}
		}
	}
	if cancel && stripeSubscriptionLive(st.Status) {
		ended, err := s.stripeClient.CancelSubscriptionNow(ctx, st.ID)
		if err != nil {
			return unlimitedFail(fmt.Errorf("%w: cancel subscription: %v", ErrStripeUpstream, err))
		}
		st.Status, st.EndedAt = "canceled", ended.EndedAt
	}
	if err := s.syncUnlimitedSubscriptionRow(ctx, us, st, in.AccountID, 0); err != nil && !errors.Is(err, billing.ErrUnlimitedStripeSubscriptionActive) {
		return unlimitedFail(err)
	}
	return unlimitedEventResult{handled: true}
}

// handleUnlimitedInvoiceFailed syncs the subscription after a failed
// renewal (Stripe moves it to past_due or unpaid; nothing is granted).
func (s *Service) handleUnlimitedInvoiceFailed(ctx context.Context, eventID, invoiceID string, eventCreatedMs int64) unlimitedEventResult {
	if _, _, ok := s.unlimitedCard(); !ok || strings.TrimSpace(invoiceID) == "" {
		return unlimitedEventResult{}
	}
	inv, err := s.stripeClient.RetrieveInvoice(ctx, invoiceID)
	if err != nil {
		return unlimitedFail(err)
	}
	if inv.Subscription == "" {
		return unlimitedEventResult{}
	}
	return s.handleUnlimitedSubscriptionEvent(ctx, eventID, "invoice.payment_failed", inv.Subscription, "", eventCreatedMs, false, unlimitedSubEventSnapshot{})
}

// unlimitedRenewalChargeTimeout bounds the finalize and pay calls one
// invoice.created delivery makes, so the webhook answers well inside Stripe's
// delivery timeout; a call cut short leaves Stripe's own schedule in place.
// A variable for tests.
var unlimitedRenewalChargeTimeout = 6 * time.Second

// renewalInvoice reports whether inv is the renewal invoice of the period an
// Unlimited subscription has just entered, in a shape invoice.paid can mint
// (USD, one page of lines): billing_reason subscription_cycle, its recurring
// line starting at the subscription's current period start. The subscription
// must be active and not set to cancel at period end; a trial conversion read
// before Stripe moves it off trialing counts when the line starts at the
// trial end. Stripe must be due to charge the invoice itself: automatic
// collection on the subscription and the invoice, no paused payment
// collection, and auto_advance on, so the early charge only moves a charge
// Stripe would make anyway. Past-due, unpaid, paused, canceled and incomplete
// subscriptions keep Stripe's schedule, as do first invoices and seat
// (subscription_update) invoices.
func renewalInvoice(inv stripeInvoice, st stripeSubscription) bool {
	if inv.BillingReason != "subscription_cycle" || inv.Subscription != st.ID || st.CancelAtPeriodEnd ||
		!strings.EqualFold(inv.Currency, "usd") || inv.Lines.HasMore {
		return false
	}
	if st.CollectionMethod != "charge_automatically" || inv.CollectionMethod != "charge_automatically" || !inv.AutoAdvance ||
		(len(st.PauseCollection) > 0 && string(st.PauseCollection) != "null") {
		return false
	}
	var start int64
	switch st.Status {
	case "active":
		start = st.CurrentPeriodStart
	case "trialing":
		start = st.TrialEnd
	default:
		return false
	}
	line, ok := inv.recurringLine()
	return ok && start > 0 && line.Period.Start == start
}

// handleUnlimitedInvoiceCreated charges an Unlimited renewal when the period
// starts. Stripe leaves a renewal invoice in draft for about an hour before
// it finalizes and charges it; access is granted only by a paid invoice
// (invoice.paid) and every paid period ends exactly at the renewal, so that
// hour is an hour without Unlimited for a paying subscriber (and, after a
// trial, an hour before a failing card is known). The handler finalizes the
// draft at once (automatic collection stays on, so Stripe's retries and
// dunning are unchanged) and attempts payment once.
//
// It is one best-effort try that always answers 200 for an Unlimited
// invoice: Stripe holds back automatic finalization of every invoice while
// invoice.created deliveries fail, so an error here must never delay the
// charge past Stripe's own schedule (the gateway also acknowledges
// invoice.created when the coordinator cannot be reached). On any failure
// Stripe charges the invoice on its own schedule. Duplicate deliveries make
// no second attempt: a draft is finalized only while it is a draft, payment
// is attempted only while the invoice is open with no attempt yet, and both
// calls carry per-invoice idempotency keys (Stripe replays the first result,
// errors included, for 24 hours). Nothing is minted here; invoice.paid
// records the payment exactly once.
func (s *Service) handleUnlimitedInvoiceCreated(ctx context.Context, eventID, invoiceID string) unlimitedEventResult {
	us, ss, ok := s.unlimitedCard()
	if !ok || ss == nil || strings.TrimSpace(invoiceID) == "" {
		return unlimitedEventResult{}
	}
	ctx, cancel := context.WithTimeout(ctx, unlimitedRenewalChargeTimeout)
	defer cancel()
	done := unlimitedEventResult{handled: true}
	log := func(msg string, err error) {
		s.cfg.Logger.Warn().Err(err).Str("event_id", eventID).Str("invoice_id", invoiceID).Msg("unlimited webhook: " + msg)
	}
	inv, err := s.stripeClient.RetrieveInvoice(ctx, invoiceID)
	if err != nil {
		// Unknown whether this is an Unlimited invoice: answer 200 anyway so
		// Stripe's own finalization is never held back.
		log("retrieve created invoice failed; Stripe finalizes on its own schedule", err)
		return done
	}
	if inv.Subscription == "" || inv.BillingReason != "subscription_cycle" {
		return unlimitedEventResult{}
	}
	st, err := s.stripeClient.RetrieveSubscription(ctx, inv.Subscription)
	if err != nil {
		log("retrieve subscription of created invoice failed; Stripe finalizes on its own schedule", err)
		return done
	}
	accountID, ok := unlimitedSubscriptionAccount(st)
	if !ok {
		return unlimitedEventResult{}
	}
	if !renewalInvoice(inv, st) {
		// Left to Stripe's schedule (about an hour later). Logged so a check
		// that stops matching every renewal is visible.
		s.cfg.Logger.Info().Str("event_id", eventID).Str("invoice_id", inv.ID).Str("subscription_id", st.ID).Str("status", st.Status).Bool("cancel_at_period_end", st.CancelAtPeriodEnd).Str("invoice_status", inv.Status).Str("sub_collection_method", st.CollectionMethod).Str("invoice_collection_method", inv.CollectionMethod).Bool("auto_advance", inv.AutoAdvance).Bool("pause_collection", len(st.PauseCollection) > 0 && string(st.PauseCollection) != "null").Msg("unlimited webhook: renewal left to Stripe's schedule")
		return done
	}
	row, found, err := us.GetUnlimitedSubscriptionByID(ctx, st.ID)
	if err != nil {
		log("ledger lookup failed; Stripe finalizes on its own schedule", err)
		return done
	}
	if !found || row.AccountID != accountID || row.Status == "canceled" {
		// The ledger does not know the subscription on this account, or ended
		// it: never charge early. The subscription paths cancel it.
		s.cfg.Logger.Warn().Str("event_id", eventID).Str("invoice_id", inv.ID).Str("subscription_id", st.ID).Bool("found", found).Msg("unlimited webhook: renewal not charged early; ledger has no live subscription")
		return done
	}
	if err := ss.CardPaymentsAllowed(ctx, accountID); err != nil {
		s.cfg.Logger.Warn().Err(err).Str("event_id", eventID).Str("invoice_id", inv.ID).Str("subscription_id", st.ID).Str("account_id", accountID).Msg("unlimited webhook: renewal not charged early; card payments not allowed or unknown")
		return done
	}
	// An account that is only matched with a ban still renews.
	if stopped, err := us.PlanStopped(ctx, accountID, billing.RenewalLockPlanUnlimited, st.ID); err != nil || stopped {
		// Turning renewal off has not finished in Stripe yet: leave it the time
		// until Stripe charges the invoice itself.
		s.cfg.Logger.Warn().Err(err).Str("event_id", eventID).Str("invoice_id", inv.ID).Str("subscription_id", st.ID).Str("account_id", accountID).Msg("unlimited webhook: renewal not charged early; the plan is not renewed or its lock is unknown")
		return done
	}
	if inv.Status == "draft" {
		if inv, err = s.stripeClient.FinalizeInvoice(ctx, inv.ID); err != nil {
			log("finalize renewal failed; Stripe finalizes on its own schedule", err)
			return done
		}
	}
	if inv.Status != "open" || inv.Paid || inv.AttemptCount > 0 || inv.AmountDue <= 0 {
		return done
	}
	paid, err := s.stripeClient.PayInvoice(ctx, inv.ID)
	if err != nil {
		var apiErr *stripeAPIError
		if errors.As(err, &apiErr) && apiErr.Type == "card_error" {
			// Declined: the invoice stays open, Stripe sends
			// invoice.payment_failed and retries on its schedule. No access
			// is granted until an invoice.paid.
			s.cfg.Logger.Info().Str("event_id", eventID).Str("invoice_id", inv.ID).Str("subscription_id", st.ID).Str("account_id", accountID).Str("code", apiErr.Code).Str("decline_code", apiErr.DeclineCode).Msg("unlimited webhook: renewal declined at period start")
			return done
		}
		if cur, rErr := s.stripeClient.RetrieveInvoice(ctx, inv.ID); rErr == nil && (cur.Paid || cur.AttemptCount > 0) {
			// Stripe's own collection got there first: benign.
			s.cfg.Logger.Info().Str("event_id", eventID).Str("invoice_id", inv.ID).Str("status", cur.Status).Msg("unlimited webhook: renewal already collected by Stripe")
			return done
		}
		log("pay renewal failed; Stripe retries on its own schedule", err)
		return done
	}
	s.cfg.Logger.Info().Str("event_id", eventID).Str("invoice_id", inv.ID).Str("subscription_id", st.ID).Str("account_id", accountID).Str("status", paid.Status).Msg("unlimited webhook: renewal charged at period start")
	return done
}

// handleUnlimitedRefundOrDispute routes a refund or new dispute on a
// subscription payment to the Unlimited ledger; handled is false for any
// other payment, which stays on the PAYG path.
func (s *Service) handleUnlimitedRefundOrDispute(ctx context.Context, eventID, eventType, pi, disputeID string, amountCredits int64) unlimitedEventResult {
	us, _, ok := s.unlimitedCard()
	if !ok {
		return unlimitedEventResult{}
	}
	now := s.now().UTC()
	var res billing.UnlimitedRevokeResult
	var err error
	if disputeID != "" {
		res, err = us.RecordUnlimitedSubscriptionDispute(ctx, eventID, disputeID, pi, amountCredits, now)
	} else {
		res, err = us.RevokeUnlimitedSubscriptionPayment(ctx, eventID, eventType, pi, billing.UnlimitedRevokeReasonStripeRefund, now)
	}
	if err != nil {
		if errors.Is(err, billing.ErrUnlimitedRevocationDisabled) {
			s.cfg.Logger.Error().Str("event_id", eventID).Str("payment_intent_id", pi).Msg("unlimited webhook: revocation disabled; refund/dispute left for retry")
		} else {
			s.cfg.Logger.Warn().Err(err).Str("event_id", eventID).Str("payment_intent_id", pi).Msg("unlimited webhook: refund/dispute apply failed")
		}
		return unlimitedFail(err)
	}
	if !res.Handled {
		return unlimitedEventResult{}
	}
	if err := s.cancelUnlimitedSubscriptionConversions(ctx, res.SubscriptionID, "revoked_before_send"); err != nil {
		return unlimitedFail(err)
	}
	if err := s.enforceUnlimitedCancel(ctx, us, res.SubscriptionID, nil); err != nil {
		s.cfg.Logger.Warn().Err(err).Str("event_id", eventID).Str("subscription_id", res.SubscriptionID).Msg("unlimited webhook: enforce cancel after refund/dispute failed")
		return unlimitedFail(err)
	}
	s.cfg.Logger.Warn().Str("event_id", eventID).Str("event_type", eventType).Str("account_id", res.AccountID).Str("subscription_id", res.SubscriptionID).Msg("unlimited subscription payment refunded or disputed")
	return unlimitedEventResult{handled: true, accountID: res.AccountID, revokeFreeTier: disputeID != "", recheckFreeTier: disputeID == ""}
}

func writeUnlimitedEventResult(w http.ResponseWriter, res unlimitedEventResult) {
	switch res.status {
	case 0:
		productKey := "unlimited"
		if res.product == stripePassProduct {
			productKey = "pass"
		}
		resp := map[string]any{"received": true, productKey: true}
		if res.accountID != "" && (res.revokeFreeTier || res.recheckFreeTier) {
			resp["account_id"] = res.accountID
			if res.revokeFreeTier {
				resp["revoke_free_tier"] = true
			} else {
				resp["recheck_free_tier"] = true
			}
		}
		writeJSON(w, http.StatusOK, resp)
	case http.StatusBadRequest:
		writeError(w, res.status, "invalid_request_error", res.code, res.message)
	default:
		writeError(w, res.status, "service_unavailable", res.code, res.message)
	}
}
