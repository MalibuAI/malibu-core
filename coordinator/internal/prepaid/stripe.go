package prepaid

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/rs/zerolog"

	"github.com/augstar/macprovider-coordinator/internal/billing"
	"github.com/augstar/macprovider-coordinator/internal/config"
)

const (
	stripeWebhookMaxBody        = 64 << 10
	stripeAutoRechargeBatchSize = 10
	stripeAutoRechargeLeaseTTL  = 2 * time.Minute
	stripeAutoRechargeTickCap   = 8 * time.Second
	stripeCardLookupBatchSize   = 5
	stripeCardLookupPassCap     = 20 * time.Second

	// stripeAutoRechargeOutcomeRetry is the wait before the outcome of an
	// earlier attempt is read again.
	stripeAutoRechargeOutcomeRetry = 15 * time.Minute
	// stripeAutoRechargeAgeRetry is that wait while only the age of the attempt
	// is missing.
	stripeAutoRechargeAgeRetry = time.Hour
	// stripeListMargin widens a time range at Stripe for clocks that differ.
	stripeListMargin = time.Hour
	// stripeCheckoutListAfter is the age from which a checkout request is
	// certainly over, so that the sessions at Stripe show what it left.
	stripeCheckoutListAfter = 2 * time.Minute

	defaultStripeConsoleBaseURL = "https://malibu.tech"
	stripeConsoleBalancePath    = "/console/balance/"
)

// defaultStripePresetCredits aligns one-click card top-up presets with Malibu
// Plans (Starter $9, Builder $19, Pro $49, Max $149).
var defaultStripePresetCredits = []int64{
	9_000_000,
	19_000_000,
	49_000_000,
	149_000_000,
}

// cardPaymentsDisabledMessage is shown to an account limited to crypto
// top-ups by an operator card block (SPEC-005 §2.1g).
const cardPaymentsDisabledMessage = "Card payments are not available for this account"

// StripeStore is optionally implemented by billing.Store to support Stripe card
// top-ups, webhooks, refunds/disputes, and auto-recharge (SPEC-052-R008).
type StripeStore interface {
	GetStripeCustomer(ctx context.Context, accountID string) (billing.StripeCustomer, bool, error)
	CardPaymentsAllowed(ctx context.Context, accountID string) error
	AccountCardsBlocked(ctx context.Context, accountID string) (bool, error)
	RecordCardPaymentFailure(ctx context.Context, f billing.CardPaymentFailure) (accountID string, err error)
	CardPaymentsNotPaused(ctx context.Context, accountID string, now time.Time) error
	FreezeOnFraudWarning(ctx context.Context, warningID, paymentIntentID, fraudType string, now time.Time) (accountID string, frozen bool, err error)
	BindStripeCustomer(ctx context.Context, accountID, stripeCustomerID string, now time.Time) (billing.StripeCustomer, error)
	CreditStripeDeposit(ctx context.Context, in billing.StripeDepositInput, now time.Time) (billing.StripeDepositResult, error)
	ApplyStripeRefund(ctx context.Context, eventID, paymentIntentID string, cumulativeRefundedCredits int64, now time.Time) (bool, error)
	ApplyStripeDisputeCreated(ctx context.Context, eventID, disputeID, paymentIntentID string, amountCredits int64, now time.Time) (bool, error)
	ApplyStripeDisputeClosed(ctx context.Context, eventID, disputeID, status string, now time.Time) (bool, error)
	GetAutoRechargeSettings(ctx context.Context, accountID string, now time.Time) (billing.AutoRechargeSettings, error)
	PatchAutoRechargeSettings(ctx context.Context, accountID string, patch billing.AutoRechargePatch, limits billing.AutoRechargeLimits, now time.Time) (billing.AutoRechargeSettings, error)
	ClaimDueAutoRecharges(ctx context.Context, now time.Time, limit int, leaseTTL time.Duration, topUps billing.CardTopUpLimits) ([]billing.ClaimedAutoRecharge, error)
	ReserveCardTopUp(ctx context.Context, id, accountID, options string, credits int64, limits billing.CardTopUpLimits, now time.Time) (billing.CardTopUpReservation, error)
	AttachCardTopUpSession(ctx context.Context, id, sessionID string, limits billing.CardTopUpLimits, now time.Time) error
	ReleaseCardTopUp(ctx context.Context, id, sessionID string, now time.Time) error
	AccountUsedDisputedCard(ctx context.Context, accountID string) (bool, error)
	MarkAutoRechargeSent(ctx context.Context, accountID, attemptID string, now time.Time) (bool, error)
	EndUnresolvedAutoRecharge(ctx context.Context, accountID, attemptID string, unpaid bool, retryAfter time.Duration, now time.Time) error
	PendingStripeCardLookups(ctx context.Context, limit int, now time.Time) ([]billing.StripeCardLookup, error)
	FinishStripeCardLookup(ctx context.Context, paymentIntentID, fingerprint string, final bool, now time.Time) error
	AffiliateConfig() config.AffiliateConfig
	RecordStripePayerWallet(ctx context.Context, paymentIntentID, walletKey string, now time.Time) error
	CompleteAutoRechargeAttempt(ctx context.Context, accountID, attemptID string, succeeded, hardDecline, advanceSeq bool, errCode string, rechargedCredits int64, now time.Time) error
}

type stripePaymentAccountLookup interface {
	LookupStripePaymentAccount(ctx context.Context, paymentIntentID string) (string, error)
}

type stripePaygPromoValidator interface {
	ValidatePaygPromo(ctx context.Context, accountID, code, rail string, depositCredits int64, now time.Time) (billing.PaygPromoValidationResult, error)
}

func writeStripePromoError(w http.ResponseWriter, err error) bool {
	switch {
	case errors.Is(err, billing.ErrPromoInvalid):
		writeError(w, http.StatusBadRequest, "invalid_request_error", "promo_invalid", "Promo code is invalid or inactive")
	case errors.Is(err, billing.ErrPromoNotStarted):
		writeError(w, http.StatusConflict, "invalid_request_error", "promo_not_started", "Promo code is not active yet")
	case errors.Is(err, billing.ErrPromoExpired):
		writeError(w, http.StatusConflict, "invalid_request_error", "promo_expired", "Promo code has expired")
	case errors.Is(err, billing.ErrPromoUsedUp):
		writeError(w, http.StatusConflict, "invalid_request_error", "promo_used_up", "Promo code redemption limit has been reached")
	case errors.Is(err, billing.ErrPromoFirstPurchaseOnly):
		writeError(w, http.StatusConflict, "invalid_request_error", "promo_first_purchase_only", "Promo code is only valid on a first purchase")
	case errors.Is(err, billing.ErrPromoIneligible):
		writeError(w, http.StatusBadRequest, "invalid_request_error", "promo_ineligible", "Promo code is not eligible for Stripe card top-ups")
	case errors.Is(err, billing.ErrPromoMinDepositNotMet):
		writeError(w, http.StatusBadRequest, "invalid_request_error", "promo_min_deposit_not_met", "Deposit is below the minimum required for this promo code")
	case errors.Is(err, billing.ErrPromoSelfRedeem):
		writeError(w, http.StatusForbidden, "permission_error", "promo_self_redeem", "This promo code cannot be redeemed by its partner account")
	case errors.Is(err, billing.ErrPromoDiscountOutOfBounds):
		writeError(w, http.StatusBadRequest, "invalid_request_error", "promo_discount_out_of_bounds", "Promo bonus exceeds allowed bounds")
	default:
		return false
	}
	return true
}

// StripeConfig wires optional Stripe card top-up and auto-recharge.
type StripeConfig struct {
	SecretKey                        string
	WebhookSecret                    string
	APIBaseURL                       string
	SuccessURL                       string
	CancelURL                        string
	MinTopUpCredits                  int64
	MaxTopUpCredits                  int64
	AutoRechargeMaxMonthlyCapCredits int64
	WebhookTolerance                 time.Duration
	// Rolling per-account limits on card top-ups, checkout and auto-recharge
	// together. 0 turns a limit off.
	TopUpLimit24hCredits int64
	TopUpLimit30dCredits int64
	// Unlimited Plan card subscription Stripe Price ids (SPEC-005 I.10).
	UnlimitedMonthlyPriceID  string
	UnlimitedAnnualPriceID   string
	UnlimitedTrialFeePriceID string
	// UnlimitedPortalConfigurationID pins the Billing Portal configuration;
	// empty turns the Unlimited portal route off.
	UnlimitedPortalConfigurationID string
	// UnlimitedTrialCardListID is the Radar value list of cards that had the
	// trial; empty copies no card.
	UnlimitedTrialCardListID string
	// SubscriptionBanCardListID is the Radar value list of cards of accounts
	// banned from subscriptions. Empty lists none.
	SubscriptionBanCardListID string
}

func (s *Service) stripeOpen() bool {
	if s.stripeClient == nil || strings.TrimSpace(s.cfg.Stripe.WebhookSecret) == "" {
		return false
	}
	_, ok := s.store.(StripeStore)
	return ok
}

func (s *Service) stripeAutoRechargeLimits() billing.AutoRechargeLimits {
	return billing.AutoRechargeLimits{
		MinTopUpCredits:     s.stripeMinTopUpCredits,
		MaxTopUpCredits:     s.stripeMaxTopUpCredits,
		MaxMonthlyCapCredit: s.stripeMaxMonthlyCapCredits,
	}
}

func (s *Service) cardTopUpLimits() billing.CardTopUpLimits {
	return billing.CardTopUpLimits{
		Per24hCredits: s.cfg.Stripe.TopUpLimit24hCredits,
		Per30dCredits: s.cfg.Stripe.TopUpLimit30dCredits,
	}
}

// cardTopUpLimitMessage names the limit that was reached and what still fits.
// Less than the smallest top-up is nothing the account could add. When only a
// pending top-up is in the way, it says so and until when.
func cardTopUpLimitMessage(e *billing.CardTopUpLimitError, minTopUpCredits int64) string {
	window := "24 hours"
	if e.Window > 24*time.Hour {
		window = fmt.Sprintf("%d days", int(e.Window/(24*time.Hour)))
	}
	if e.PendingUntilUnix > 0 {
		until := time.Unix(e.PendingUntilUnix, 0).UTC().Format("2006-01-02 15:04 UTC")
		fits := "no further top-up fits until then"
		if e.RemainingCredits >= minTopUpCredits {
			fits = "$" + formatUSDC(e.RemainingCredits) + " can be added now"
		}
		return fmt.Sprintf("An earlier card top-up is still pending. It counts toward the limit of $%s per %s until it is paid or ends, at the latest at %s; %s", formatUSDC(e.LimitCredits), window, until, fits)
	}
	if e.RemainingCredits < minTopUpCredits {
		return fmt.Sprintf("Card top-ups are limited to $%s per %s; no further top-up fits now", formatUSDC(e.LimitCredits), window)
	}
	return fmt.Sprintf("Card top-ups are limited to $%s per %s; $%s can be added now", formatUSDC(e.LimitCredits), window, formatUSDC(e.RemainingCredits))
}

// reserveCheckout reserves the amount of a new checkout. When only the
// account's own earlier unpaid checkouts are in the way, they are expired at
// Stripe and replaced. A session Stripe does not expire (it was just paid)
// keeps its reservation.
func (s *Service) reserveCheckout(ctx context.Context, ss StripeStore, id, accountID, options string, credits int64) (billing.CardTopUpReservation, error) {
	res, err := ss.ReserveCardTopUp(ctx, id, accountID, options, credits, s.cardTopUpLimits(), s.now().UTC())
	var limitErr *billing.CardTopUpLimitError
	if !errors.As(err, &limitErr) || len(limitErr.Replaceable) == 0 {
		return res, err
	}
	for _, old := range limitErr.Replaceable {
		if xErr := s.stripeClient.ExpireCheckoutSession(ctx, old.CheckoutSessionID); xErr != nil {
			// Stripe refuses it for a session that ended by itself, too.
			if status, sErr := s.stripeClient.CheckoutSessionStatus(ctx, old.CheckoutSessionID); sErr != nil || status != "expired" {
				s.cfg.Logger.Info().Err(xErr).Str("account_id", accountID).Str("session_id", old.CheckoutSessionID).Msg("earlier stripe checkout not replaced")
				continue
			}
		}
		if rErr := ss.ReleaseCardTopUp(ctx, old.ID, old.CheckoutSessionID, s.now().UTC()); rErr != nil {
			return res, rErr
		}
	}
	res, err = ss.ReserveCardTopUp(ctx, id, accountID, options, credits, s.cardTopUpLimits(), s.now().UTC())
	if errors.As(err, &limitErr) && len(limitErr.Replaceable) > 0 {
		// Those checkouts stay, so only what fits beside them can be added.
		limitErr.RemainingCredits = limitErr.RemainingBesideOpen
		for _, old := range limitErr.Replaceable {
			limitErr.PendingUntilUnix = max(limitErr.PendingUntilUnix, old.ExpiresUnix)
		}
	}
	return res, err
}

func parseWholeCentUSDToCredits(v float64) (cents int64, credits int64, ok bool) {
	if math.IsNaN(v) || math.IsInf(v, 0) || v <= 0 {
		return 0, 0, false
	}
	scaled := v * 100.0
	rounded := math.Round(scaled)
	if math.Abs(scaled-rounded) > 1e-6 {
		return 0, 0, false
	}
	if rounded <= 0 || rounded > 1e9 {
		return 0, 0, false
	}
	cents = int64(rounded)
	return cents, cents * 10_000, true
}

func (s *Service) stripePresetAmountsUSD() []string {
	presets := make([]string, 0, len(defaultStripePresetCredits))
	for _, credits := range defaultStripePresetCredits {
		if credits >= s.stripeMinTopUpCredits && credits <= s.stripeMaxTopUpCredits {
			presets = append(presets, formatUSDC(credits))
		}
	}
	return presets
}

func isAllowedDerivedStripeHost(hostname string) bool {
	return hostname == "malibu.tech" || strings.HasSuffix(hostname, ".malibu.tech")
}

func deriveConsoleOriginFromResourceURL(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.User != nil || u.Host == "" || strings.HasSuffix(u.Host, ":") {
		return defaultStripeConsoleBaseURL
	}
	hostname := strings.ToLower(strings.TrimSpace(u.Hostname()))
	if hostname == "" || strings.Contains(hostname, "%") {
		return defaultStripeConsoleBaseURL
	}
	scheme := strings.ToLower(u.Scheme)
	isLoopback := hostname == "localhost" || hostname == "127.0.0.1" || hostname == "::1"
	if scheme != "https" && !(scheme == "http" && isLoopback) {
		return defaultStripeConsoleBaseURL
	}
	if !isLoopback && !isAllowedDerivedStripeHost(hostname) {
		return defaultStripeConsoleBaseURL
	}
	// Gateway sets ResourceURLHeader from its API origin (e.g. https://api.malibu.tech/...);
	// map api.<domain> to the web console origin <domain> while preserving any port.
	if strings.HasPrefix(hostname, "api.") {
		candidate := strings.TrimPrefix(hostname, "api.")
		if isAllowedDerivedStripeHost(candidate) {
			hostname = candidate
		}
	}
	host := hostname
	if port := u.Port(); port != "" {
		host = net.JoinHostPort(hostname, port)
	} else if strings.Contains(hostname, ":") {
		host = "[" + hostname + "]"
	}
	return scheme + "://" + host
}

func (s *Service) deriveCheckoutRedirectURLs(r *http.Request) (successURL, cancelURL string) {
	successURL = strings.TrimSpace(s.cfg.Stripe.SuccessURL)
	cancelURL = strings.TrimSpace(s.cfg.Stripe.CancelURL)
	if successURL != "" && cancelURL != "" {
		return successURL, cancelURL
	}
	base := defaultStripeConsoleBaseURL
	if raw := strings.TrimSpace(r.Header.Get(ResourceURLHeader)); raw != "" {
		base = deriveConsoleOriginFromResourceURL(raw)
	}
	if successURL == "" {
		successURL = base + stripeConsoleBalancePath + "?stripe=success"
	}
	if cancelURL == "" {
		cancelURL = base + stripeConsoleBalancePath + "?stripe=cancel"
	}
	return successURL, cancelURL
}

var (
	// errCheckoutEnded: the session of an earlier request under the same key
	// ended, or that request left none. Its reservation is released.
	errCheckoutEnded = errors.New("prepaid: earlier stripe checkout ended")
	// errCheckoutNotRecorded: the limits do not see the new session, so it was
	// ended and is not returned.
	errCheckoutNotRecorded = errors.New("prepaid: stripe checkout not recorded")
)

// startCheckout creates the session of a reservation and attaches it. For a
// reservation an earlier request made, Stripe repeats the answer it gave then,
// so the state of that session is read before it is returned.
func (s *Service) startCheckout(ctx context.Context, ss StripeStore, req stripeCheckoutReq, reservation billing.CardTopUpReservation, keyed bool) (stripeCheckoutResp, error) {
	release := func(sessionIDs ...string) {
		for _, id := range sessionIDs {
			if err := ss.ReleaseCardTopUp(ctx, reservation.ID, id, s.now().UTC()); err != nil {
				s.cfg.Logger.Warn().Err(err).Str("account_id", req.AccountID).Msg("card top-up reservation not released; it expires on its own")
			}
		}
	}
	req.ReservationID, req.ExpiresAtUnix = reservation.ID, reservation.SessionExpiresUnix
	if keyed {
		// One key per reservation: a new one under the same client key is
		// another session.
		req.IdempotencyKey = reservation.ID + ":" + strconv.FormatInt(reservation.SessionExpiresUnix, 10)
	}
	sess, err := s.stripeClient.CreateCheckoutSession(ctx, req)
	if err != nil && !reservation.Created && stripeServerError(err) {
		// Stripe repeats a stored server error for as long as it keeps the key.
		// Its sessions say whether the first request left one.
		started := time.Unix(reservation.SessionExpiresUnix, 0).Add(-billing.CardCheckoutSessionTTL)
		if s.now().Sub(started) >= stripeCheckoutListAfter {
			found, listErr := s.stripeClient.listByMetadata(ctx, "/v1/checkout/sessions", req.CustomerID, "reservation_id", reservation.ID, started.Add(-stripeListMargin))
			switch {
			case listErr != nil:
				return sess, errors.Join(err, listErr)
			case len(found) == 0:
				release("")
				return sess, fmt.Errorf("%w: %w", errCheckoutEnded, err)
			}
			sess, err = stripeCheckoutResp{ID: found[0].ID, URL: found[0].URL}, nil
		}
	}
	if !reservation.Created && stripeKeyMismatch(err) {
		return sess, fmt.Errorf("%w: %w", billing.ErrCardTopUpKeyReused, err)
	}
	if err != nil {
		// Only a definite refusal means there is no session to pay. Otherwise
		// the reservation counts until it expires.
		if stripeCreatedNothing(err) {
			release("")
			if !reservation.Created {
				return sess, fmt.Errorf("%w: %w", errCheckoutEnded, err)
			}
		}
		return sess, err
	}
	if !reservation.Created {
		status, err := s.stripeClient.CheckoutSessionStatus(ctx, sess.ID)
		switch {
		case err != nil:
			return sess, err
		case status == "expired":
			release(sess.ID, "")
			return sess, errCheckoutEnded
		case status != "open":
			return sess, billing.ErrCardTopUpKeyReused
		}
	}
	if err := ss.AttachCardTopUpSession(ctx, reservation.ID, sess.ID, s.cardTopUpLimits(), s.now().UTC()); err != nil {
		xErr := s.stripeClient.ExpireCheckoutSession(ctx, sess.ID)
		if xErr == nil {
			release(sess.ID, "")
		}
		return sess, errors.Join(errCheckoutNotRecorded, err, xErr)
	}
	return sess, nil
}

// writeCheckoutRefusal answers a checkout that may not start.
func (s *Service) writeCheckoutRefusal(w http.ResponseWriter, accountID string, err error) {
	var limitErr *billing.CardTopUpLimitError
	var pausedErr *billing.CardPaymentsPausedError
	switch {
	case errors.As(err, &pausedErr):
		writeError(w, http.StatusForbidden, "permission_error", billing.CardPaymentsPausedCode, pausedErr.Message())
	case errors.Is(err, billing.ErrStripeCardsDisabled):
		writeError(w, http.StatusForbidden, "permission_error", "card_payments_disabled", cardPaymentsDisabledMessage)
	case errors.As(err, &limitErr):
		writeError(w, http.StatusForbidden, "invalid_request_error", billing.CardTopUpLimitCode, cardTopUpLimitMessage(limitErr, s.stripeMinTopUpCredits))
	case errors.Is(err, billing.ErrCardTopUpKeyReused):
		writeError(w, http.StatusConflict, "invalid_request_error", "idempotency_key_reused", "Idempotency-Key was already used for another top-up; send a new one")
	case errors.Is(err, billing.ErrStripeAccountFrozen):
		writeError(w, http.StatusForbidden, "permission_error", billing.CardTopUpReviewCode, "Card payments are suspended while this account is under payment review")
	case errors.Is(err, billing.ErrCardTopUpDisputedCard):
		s.cfg.Logger.Warn().Str("account_id", accountID).Msg("stripe checkout refused: card has an open or lost dispute")
		writeError(w, http.StatusForbidden, "permission_error", billing.CardTopUpReviewCode, "Card payments are suspended while this account is under payment review")
	default:
		s.cfg.Logger.Warn().Err(err).Str("account_id", accountID).Msg("card top-up check failed")
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "stripe_unavailable", "Could not initialize card checkout")
	}
}

func (s *Service) createStripeCheckout(w http.ResponseWriter, r *http.Request, accountID string) {
	ss, ok := s.store.(StripeStore)
	if !ok || !s.stripeOpen() {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "stripe_unavailable", "Card top-ups are not enabled")
		return
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, 4<<10+1))
	if err != nil || len(raw) > 4<<10 {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request_body", "Invalid request body")
		return
	}
	var req struct {
		AmountUSD         float64 `json:"amount_usd"`
		SavePaymentMethod bool    `json:"save_payment_method"`
		PromoCode         string  `json:"promo_code,omitempty"`
		// Plan "unlimited" sells one 30-day period, paid once by wallet. The
		// server sets the price, so amount_usd stays out.
		Plan   string `json:"plan,omitempty"`
		Seats  int    `json:"seats,omitempty"`
		Wallet string `json:"wallet,omitempty"`
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request_body", "Body must be {\"amount_usd\": number, \"save_payment_method\": bool, \"promo_code\"?: string}")
		return
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request_body", "Request body must contain a single JSON object")
		return
	}
	idemKey := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	if idemKey != "" && !accountIDPattern.MatchString(idemKey) {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request_body", "Invalid Idempotency-Key header")
		return
	}
	scopedIdemKey := ""
	if idemKey != "" {
		sum := sha256.Sum256([]byte(accountID + "\x00" + idemKey))
		scopedIdemKey = "payg_checkout:" + hex.EncodeToString(sum[:16])
	}
	planPeriod := req.Plan != ""
	if planPeriod && (req.Plan != billing.UnlimitedTier || unlimitedPeriodWallets[req.Wallet] == nil || req.AmountUSD != 0 || req.SavePaymentMethod || strings.TrimSpace(req.PromoCode) != "") ||
		!planPeriod && (req.Seats != 0 || req.Wallet != "") {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request_body", "A plan payment takes only {\"plan\": \"unlimited\", \"wallet\": \"alipay\" or \"wechat_pay\", \"seats\"?: number}")
		return
	}
	if planPeriod {
		if err := s.noteSignIns(r.Context(), r, accountID); err != nil {
			s.cfg.Logger.Warn().Err(err).Str("account_id", accountID).Msg("sign-ins of a plan payment not checked; refused")
			writeError(w, http.StatusServiceUnavailable, "service_unavailable", "plans_unavailable", "Plans service unavailable")
			return
		}
		seats, price, ok := s.quoteUnlimitedPeriod(r.Context(), w, accountID, req.Seats)
		if !ok {
			return
		}
		req.Seats, req.AmountUSD = seats, float64(price)/1_000_000
	}
	cents, credits, validAmt := parseWholeCentUSDToCredits(req.AmountUSD)
	if !validAmt || credits < s.stripeMinTopUpCredits || credits > s.stripeMaxTopUpCredits {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_amount",
			fmt.Sprintf("amount_usd must be whole cents between %s and %s", formatUSDC(s.stripeMinTopUpCredits), formatUSDC(s.stripeMaxTopUpCredits)))
		return
	}

	var validatedPromo billing.PaygPromoValidationResult
	if rawPromo := strings.TrimSpace(req.PromoCode); rawPromo != "" {
		pv, ok := s.store.(stripePaygPromoValidator)
		if !ok {
			writeError(w, http.StatusServiceUnavailable, "service_unavailable", "promos_unavailable", "Promo validation is unavailable")
			return
		}
		res, pErr := pv.ValidatePaygPromo(r.Context(), accountID, rawPromo, billing.PromoRailStripeCard, credits, s.now().UTC())
		if pErr != nil {
			if writeStripePromoError(w, pErr) {
				return
			}
			s.cfg.Logger.Warn().Err(pErr).Str("account_id", accountID).Msg("stripe checkout promo validate failed")
			writeError(w, http.StatusServiceUnavailable, "service_unavailable", "promos_unavailable", "Could not validate promo code")
			return
		}
		validatedPromo = res
	}

	cust, exists, err := ss.GetStripeCustomer(r.Context(), accountID)
	if err != nil {
		s.cfg.Logger.Warn().Err(err).Str("account_id", accountID).Msg("stripe customer lookup failed")
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "stripe_unavailable", "Could not initialize card checkout")
		return
	}
	// A freeze or card block also covers accounts with no Stripe customer yet.
	err = ss.CardPaymentsAllowed(r.Context(), accountID)
	switch {
	case cust.DisputeFrozen || errors.Is(err, billing.ErrStripeAccountFrozen):
		writeError(w, http.StatusForbidden, "permission_error", "stripe_account_frozen", "Card payments are suspended while this account is under payment review")
		return
	case errors.Is(err, billing.ErrStripeCardsDisabled):
		writeError(w, http.StatusForbidden, "permission_error", "card_payments_disabled", cardPaymentsDisabledMessage)
		return
	case err != nil:
		s.cfg.Logger.Warn().Err(err).Str("account_id", accountID).Msg("card payment gate lookup failed")
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "stripe_unavailable", "Could not initialize card checkout")
		return
	}
	// The pause follows failed cards; a wallet payment uses none.
	if !planPeriod {
		if err := ss.CardPaymentsNotPaused(r.Context(), accountID, s.now().UTC()); err != nil {
			s.writeCheckoutRefusal(w, accountID, err)
			return
		}
	}
	// Outside the request's own lifetime: a buyer who leaves must not turn a
	// session Stripe creates into one nobody recorded.
	stripeCtx := context.WithoutCancel(r.Context())
	reservationID := scopedIdemKey
	if reservationID == "" {
		var raw [16]byte
		_, _ = rand.Read(raw[:])
		reservationID = "payg_checkout:" + hex.EncodeToString(raw[:])
	}
	// The key also names the card option and the promo code.
	options := fmt.Sprintf("save=%t promo=%s", req.SavePaymentMethod, validatedPromo.Code)
	if planPeriod {
		options += fmt.Sprintf(" plan=%s seats=%d wallet=%s", req.Plan, req.Seats, req.Wallet)
	}
	reservation, err := s.reserveCheckout(stripeCtx, ss, reservationID, accountID, options, credits)
	if err != nil {
		s.writeCheckoutRefusal(w, accountID, err)
		return
	}
	customerID := cust.StripeCustomerID
	if !exists {
		// Until the session request below, this reservation has nothing at
		// Stripe that could be paid. An earlier request with the same key
		// keeps its own.
		release := func() {
			if !reservation.Created {
				return
			}
			if err := ss.ReleaseCardTopUp(stripeCtx, reservation.ID, "", s.now().UTC()); err != nil {
				s.cfg.Logger.Warn().Err(err).Str("account_id", accountID).Msg("card top-up reservation not released; it expires on its own")
			}
		}
		createdID, cErr := s.stripeClient.CreateCustomer(stripeCtx, accountID)
		if cErr != nil {
			release()
			s.cfg.Logger.Warn().Err(cErr).Str("account_id", accountID).Msg("stripe customer creation failed")
			writeError(w, http.StatusBadGateway, "api_error", "stripe_upstream_error", "Could not create Stripe checkout session")
			return
		}
		bound, bErr := ss.BindStripeCustomer(stripeCtx, accountID, createdID, s.now().UTC())
		if bErr != nil {
			release()
			s.cfg.Logger.Warn().Err(bErr).Str("account_id", accountID).Msg("stripe customer bind failed")
			writeError(w, http.StatusServiceUnavailable, "service_unavailable", "stripe_unavailable", "Could not bind Stripe customer")
			return
		}
		customerID = bound.StripeCustomerID
	}
	if email := BuyerEmailFromHeader(r); email != "" && (!exists || s.allowCustomerEmailFill(accountID, s.now().UTC())) {
		if err := s.fillStripeCustomerEmail(stripeCtx, accountID, customerID, email); err != nil && exists {
			s.shortenCustomerEmailCooldown(accountID, s.now().UTC())
		}
	}

	successURL, cancelURL := s.deriveCheckoutRedirectURLs(r)
	stripeReq := stripeCheckoutReq{
		AccountID:         accountID,
		CustomerID:        customerID,
		AmountCents:       cents,
		Credits:           credits,
		SavePaymentMethod: req.SavePaymentMethod,
		PromoCode:         validatedPromo.Code,
		SuccessURL:        successURL,
		CancelURL:         cancelURL,
	}
	if planPeriod {
		stripeReq.UnlimitedSeats, stripeReq.Wallet = req.Seats, req.Wallet
		stripeReq.SuccessURL = unlimitedPeriodReturnURL(successURL, "success")
		stripeReq.CancelURL = unlimitedPeriodReturnURL(cancelURL, "cancel")
	}
	sess, err := s.startCheckout(stripeCtx, ss, stripeReq, reservation, scopedIdemKey != "")
	if errors.Is(err, errCheckoutEnded) {
		// The session or the request of the earlier attempt under this key is
		// over. The key starts a new one, once.
		if reservation, err = s.reserveCheckout(stripeCtx, ss, reservationID, accountID, options, credits); err != nil {
			s.writeCheckoutRefusal(w, accountID, err)
			return
		}
		sess, err = s.startCheckout(stripeCtx, ss, stripeReq, reservation, scopedIdemKey != "")
	}
	switch {
	case err == nil:
	case errors.Is(err, billing.ErrCardTopUpKeyReused):
		s.writeCheckoutRefusal(w, accountID, err)
		return
	case errors.Is(err, errCheckoutNotRecorded):
		s.cfg.Logger.Warn().Err(err).Str("account_id", accountID).Msg("stripe checkout session not attached to its reservation; session ended")
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "stripe_unavailable", "Could not initialize card checkout")
		return
	default:
		s.cfg.Logger.Warn().Err(err).Str("account_id", accountID).Msg("stripe checkout session creation failed")
		writeError(w, http.StatusBadGateway, "api_error", "stripe_upstream_error", "Could not create Stripe checkout session")
		return
	}
	if err := s.recheckNewCheckout(stripeCtx, ss, accountID, sess.ID, !planPeriod); err != nil {
		s.writeCheckoutRefusal(w, accountID, err)
		return
	}
	out := map[string]any{
		"session_id":          sess.ID,
		"checkout_url":        sess.URL,
		"amount_usd":          formatUSDC(credits),
		"credits":             credits,
		"save_payment_method": req.SavePaymentMethod,
	}
	if planPeriod {
		out["plan"], out["seats"] = req.Plan, req.Seats
	}
	if validatedPromo.Code != "" {
		out["promo_code"] = validatedPromo.Code
		out["pending_bonus_credits"] = validatedPromo.BonusCredits
		out["pending_bonus_usd"] = formatUSDC(validatedPromo.BonusCredits)
	}
	writeJSON(w, http.StatusCreated, out)
}

// warnUnmarkedTopUp logs a paid card payment that names an account but is not
// marked as a balance top-up. It is credited all the same: sessions created
// before the marker existed can still be paid, and money already received is
// never dropped.
func (s *Service) warnUnmarkedTopUp(metadata map[string]string, eventID, eventType, accountID string) {
	product := strings.TrimSpace(metadata[stripeProductMetadataKey])
	if product == stripeTopUpProduct {
		return
	}
	s.cfg.Logger.Warn().Str("event_id", eventID).Str("event_type", eventType).Str("account_id", accountID).
		Str("product", product).Bool("known_topup_shape", isKnownTopUpShape(metadata)).
		Msg("stripe payment without the top-up product marker credited as a top-up")
}

// isKnownTopUpShape matches the metadata every top-up carried before the
// product marker.
func isKnownTopUpShape(metadata map[string]string) bool {
	if source := metadata["source"]; source != "checkout" && source != "auto_recharge" {
		return false
	}
	credits, err := strconv.ParseInt(strings.TrimSpace(metadata["credits"]), 10, 64)
	return err == nil && credits > 0
}

// topUpReservationID is the reservation a paid top-up names: its own for a
// checkout, the attempt for an auto-recharge.
func topUpReservationID(metadata map[string]string) string {
	if id := strings.TrimSpace(metadata["reservation_id"]); id != "" {
		return id
	}
	return strings.TrimSpace(metadata["attempt_id"])
}

// CardHoldStore is optionally implemented by billing.Store to report payment
// holds on card-funded credits (SPEC-005 §7.9).
type CardHoldStore interface {
	DueCardHoldStarts(ctx context.Context) ([]billing.CardHoldPage, error)
	DueLostCardDisputes(ctx context.Context) ([]billing.CardHoldPage, error)
	MarkCardHoldPaged(ctx context.Context, p billing.CardHoldPage, now time.Time) error
	DueCardHoldReminder(ctx context.Context, now time.Time) (*billing.CardHoldReminder, error)
	MarkCardHoldReminded(ctx context.Context, now time.Time) error
}

// cardHoldReportEvery is how often the tick looks for holds to report.
const cardHoldReportEvery = time.Minute

// reportCardHoldsIfDue runs reportCardHolds from the tick, once a minute.
func (s *Service) reportCardHoldsIfDue(ctx context.Context) {
	now := s.now()
	if !s.cardHoldsReportedAt.IsZero() && now.Sub(s.cardHoldsReportedAt) < cardHoldReportEvery {
		return
	}
	s.cardHoldsReportedAt = now
	s.reportCardHolds(ctx)
}

// reportCardHolds pages for holds that started and disputes that were lost,
// and reminds once a day of holds that wait for a decision. What is due is read
// from the database and recorded only after it was logged, so a failed read or
// a restart repeats it. The webhooks that can start a hold call it too.
// Events name disputes and hold versions, never an account.
func (s *Service) reportCardHolds(ctx context.Context) {
	hs, ok := s.store.(CardHoldStore)
	if !ok {
		return
	}
	s.cardHoldReport.Lock()
	defer s.cardHoldReport.Unlock()
	now := s.now().UTC()
	warn := func(err error) {
		if err != nil && ctx.Err() == nil {
			s.cfg.Logger.Warn().Err(err).Msg("card holds not reported; retrying")
		}
	}
	starts, err := hs.DueCardHoldStarts(ctx)
	warn(err)
	for _, p := range starts {
		s.logCardHold(s.cfg.Logger.Error().Str("event", "card_hold_started").Str("severity", "PAGE"), p.Exposure, now).
			Int64("hold_version", p.Version).Strs("kinds", p.Kinds).Strs("dispute_ids", p.DisputeIDs).Send()
		warn(hs.MarkCardHoldPaged(ctx, p, now))
	}
	lost, err := hs.DueLostCardDisputes(ctx)
	warn(err)
	for _, p := range lost {
		s.logCardHold(s.cfg.Logger.Error().Str("event", "card_dispute_lost").Str("severity", "PAGE"), p.Exposure, now).
			Int64("hold_version", p.Version).Strs("dispute_ids", p.DisputeIDs).Send()
		warn(hs.MarkCardHoldPaged(ctx, p, now))
	}
	reminder, err := hs.DueCardHoldReminder(ctx, now)
	warn(err)
	if reminder != nil {
		s.logCardHold(s.cfg.Logger.Warn().Str("event", "card_hold_decision_due").Str("severity", "WARN"), reminder.Exposure, now).
			Int64("held_accounts", reminder.Accounts).Str("oldest_since_utc", reminder.OldestSinceUTC).Send()
		warn(hs.MarkCardHoldReminded(ctx, now))
	}
}

func (s *Service) logCardHold(ev *zerolog.Event, e billing.CardHoldExposure, now time.Time) *zerolog.Event {
	return ev.Int64("unsettled_credit_count", e.UnsettledCount).
		Int64("unsettled_provider_credits", e.UnsettledProviderCredits).
		Int64("ready_credit_count", e.ReadyCount).
		Int64("ready_provider_credits", e.ReadyProviderCredits).
		Str("ts_utc", now.Format(time.RFC3339Nano))
}

// noteDisputedCard logs a payment by an account that used a card with an open
// or lost dispute. The payment is credited; new checkouts are refused.
func (s *Service) noteDisputedCard(ctx context.Context, ss StripeStore, accountID, paymentIntentID string) {
	disputed, err := ss.AccountUsedDisputedCard(ctx, accountID)
	if err != nil {
		s.cfg.Logger.Warn().Err(err).Str("payment_intent_id", paymentIntentID).Msg("disputed card check failed")
		return
	}
	if disputed {
		s.cfg.Logger.Warn().Str("event", "card_dispute_card_reused").Str("severity", "WARN").
			Str("payment_intent_id", paymentIntentID).Str("ts_utc", s.now().UTC().Format(time.RFC3339Nano)).Send()
	}
}

// startCardLookups runs reconcileCardLookups beside the tick, one pass at a
// time, so a Stripe that does not answer never delays the charges.
func (s *Service) startCardLookups(ctx context.Context, ss StripeStore) {
	if !s.cardLookups.TryLock() {
		return
	}
	s.background.Add(1)
	go func() {
		defer s.background.Done()
		defer s.cardLookups.Unlock()
		s.reconcileCardLookups(ctx, ss)
	}()
}

// reconcileCardLookups repeats card lookups that failed when their payment was
// credited.
func (s *Service) reconcileCardLookups(ctx context.Context, ss StripeStore) {
	pending, err := ss.PendingStripeCardLookups(ctx, stripeCardLookupBatchSize, s.now().UTC())
	if err != nil {
		if ctx.Err() == nil {
			s.cfg.Logger.Warn().Err(err).Msg("pending stripe card lookups not read")
		}
		return
	}
	callCtx, cancel := context.WithTimeout(ctx, stripeCardLookupPassCap)
	defer cancel()
	for _, p := range pending {
		_, _, fingerprint, err := s.stripeClient.RetrievePaymentMethodCard(callCtx, p.PaymentMethodID)
		if ctx.Err() != nil {
			return
		}
		walletLookup := false
		if err == nil && fingerprint == "" && strings.TrimSpace(ss.AffiliateConfig().NewTermsSinceUTC) != "" {
			// Paid without a card: note the Alipay or WeChat Pay account instead.
			walletLookup = true
			var wallet string
			if wallet, err = s.stripeClient.RetrievePayerWallet(callCtx, p.PaymentIntentID); err == nil && wallet != "" {
				err = ss.RecordStripePayerWallet(ctx, p.PaymentIntentID, wallet, s.now().UTC())
			}
			if ctx.Err() != nil {
				return
			}
		}
		// A payment method that answers without a card fingerprint has none.
		if fErr := ss.FinishStripeCardLookup(ctx, p.PaymentIntentID, fingerprint, err == nil || isPermanentStripeError(err), s.now().UTC()); fErr != nil {
			s.cfg.Logger.Warn().Err(fErr).Str("payment_intent_id", p.PaymentIntentID).Msg("stripe card lookup not recorded")
		} else if fingerprint != "" {
			s.noteDisputedCard(ctx, ss, p.AccountID, p.PaymentIntentID)
		} else if walletLookup && err != nil && isPermanentStripeError(err) {
			s.cfg.Logger.Warn().Err(err).Str("payment_intent_id", p.PaymentIntentID).Msg("stripe payer wallet lookup failed permanently; the payment keeps no payer wallet")
		} else if err != nil && !isPermanentStripeError(err) && p.Tries+1 >= billing.StripeCardLookupMaxTries {
			msg := "stripe card lookup given up; the payment keeps no card"
			if walletLookup {
				msg = "stripe payer wallet lookup given up; the payment keeps no payer wallet"
			}
			s.cfg.Logger.Warn().Err(err).Str("payment_intent_id", p.PaymentIntentID).Int("tries", p.Tries+1).Msg(msg)
		}
		if callCtx.Err() != nil {
			return
		}
	}
}

// stripeCreatedNothing reports whether Stripe definitely refused a create
// request. A conflict on its idempotency key says nothing about the request
// that holds the key.
func stripeCreatedNothing(err error) bool {
	var apiErr *stripeAPIError
	return errors.As(err, &apiErr) && apiErr.HTTPStatus >= 400 && apiErr.HTTPStatus < 500 &&
		apiErr.HTTPStatus != http.StatusConflict && apiErr.HTTPStatus != http.StatusTooManyRequests &&
		apiErr.Type != "idempotency_error" && apiErr.Code != "idempotency_key_in_use"
}

// stripeKeyMismatch reports whether Stripe refused a request because its
// idempotency key came with other parameters before.
func stripeKeyMismatch(err error) bool {
	var apiErr *stripeAPIError
	return errors.As(err, &apiErr) && apiErr.Type == "idempotency_error" && apiErr.HTTPStatus == http.StatusBadRequest
}

// stripeServerError reports whether Stripe answered with a server error.
func stripeServerError(err error) bool {
	var apiErr *stripeAPIError
	return errors.As(err, &apiErr) && apiErr.HTTPStatus >= 500
}

func isPermanentStripeError(err error) bool {
	var apiErr *stripeAPIError
	return errors.As(err, &apiErr) && apiErr.HTTPStatus >= 400 && apiErr.HTTPStatus < 500 && apiErr.HTTPStatus != http.StatusTooManyRequests
}

func (s *Service) handleStripeWebhook(w http.ResponseWriter, r *http.Request) {
	ss, ok := s.store.(StripeStore)
	if !ok || !s.stripeOpen() {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "stripe_unavailable", "Stripe webhooks are not enabled")
		return
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, stripeWebhookMaxBody+1))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request_body", "Could not read webhook body")
		return
	}
	if len(raw) > stripeWebhookMaxBody {
		writeError(w, http.StatusRequestEntityTooLarge, "invalid_request_error", "request_too_large", "Webhook body too large")
		return
	}
	sigHeader := r.Header.Get("Stripe-Signature")
	if err := VerifyStripeSignature(raw, sigHeader, s.cfg.Stripe.WebhookSecret, s.now().UTC(), s.stripeWebhookTolerance); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_signature", "Invalid Stripe-Signature")
		return
	}

	var event struct {
		ID       string `json:"id"`
		Type     string `json:"type"`
		Created  int64  `json:"created"`
		Livemode bool   `json:"livemode"`
		Data     struct {
			Object             json.RawMessage `json:"object"`
			PreviousAttributes json.RawMessage `json:"previous_attributes"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &event); err != nil || strings.TrimSpace(event.ID) == "" || strings.TrimSpace(event.Type) == "" {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request_body", "Malformed Stripe event")
		return
	}
	if event.Livemode != s.stripeLiveMode {
		s.cfg.Logger.Warn().Str("event_id", event.ID).Str("event_type", event.Type).Bool("event_livemode", event.Livemode).Bool("expected_livemode", s.stripeLiveMode).Msg("stripe webhook livemode mismatch rejected")
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_livemode", "Stripe event livemode does not match configured key mode")
		return
	}

	now := s.now().UTC()
	eventCreatedMs := stripeSecToMs(event.Created)
	switch event.Type {
	case "checkout.session.completed":
		var obj struct {
			ID                string            `json:"id"`
			Mode              string            `json:"mode"`
			Subscription      string            `json:"subscription"`
			Customer          string            `json:"customer"`
			ClientReferenceID string            `json:"client_reference_id"`
			PaymentIntent     string            `json:"payment_intent"`
			PaymentStatus     string            `json:"payment_status"`
			Currency          string            `json:"currency"`
			AmountTotal       int64             `json:"amount_total"`
			Metadata          map[string]string `json:"metadata"`
		}
		if err := json.Unmarshal(event.Data.Object, &obj); err != nil {
			writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request_body", "Malformed checkout.session object")
			return
		}
		if obj.Mode == "subscription" {
			// Unlimited card subscriptions (SPEC-005 I.10); invoice.paid
			// grants the period, this only records the subscription.
			if res := s.handleUnlimitedSubscriptionEvent(r.Context(), event.ID, event.Type, obj.Subscription, obj.ID, eventCreatedMs, false, unlimitedSubEventSnapshot{}); res.handled {
				writeUnlimitedEventResult(w, res)
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"received": true, "ignored": true})
			return
		}
		if obj.PaymentStatus != "paid" || strings.ToLower(obj.Currency) != "usd" || obj.AmountTotal <= 0 || strings.TrimSpace(obj.PaymentIntent) == "" {
			writeJSON(w, http.StatusOK, map[string]any{"received": true, "ignored": true})
			return
		}
		accountID := strings.TrimSpace(obj.Metadata["account_id"])
		if !accountIDPattern.MatchString(accountID) {
			writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_account", "Missing or invalid account_id metadata")
			return
		}
		s.warnUnmarkedTopUp(obj.Metadata, event.ID, event.Type, accountID)
		credits := obj.AmountTotal * 10_000
		seats := s.paidUnlimitedSeats(obj.Metadata, accountID, obj.PaymentIntent, credits)
		res, err := ss.CreditStripeDeposit(r.Context(), billing.StripeDepositInput{
			EventID:           event.ID,
			EventType:         event.Type,
			PaymentIntentID:   obj.PaymentIntent,
			AccountID:         accountID,
			StripeCustomerID:  obj.Customer,
			CheckoutSessionID: obj.ID,
			Source:            "checkout",
			AmountCredits:     credits,
			PromoCode:         strings.TrimSpace(obj.Metadata["promo_code"]),
			ReservationID:     topUpReservationID(obj.Metadata),
			UnlimitedSeats:    seats,
		}, now)
		if errors.Is(err, billing.ErrStripeCustomerMismatch) {
			s.cfg.Logger.Warn().Str("event_id", event.ID).Str("account_id", accountID).Msg("stripe webhook customer mismatch rejected")
			writeError(w, http.StatusBadRequest, "invalid_request_error", "customer_mismatch", "Stripe customer does not match account")
			return
		}
		if err != nil {
			s.cfg.Logger.Warn().Err(err).Str("event_id", event.ID).Str("account_id", accountID).Msg("stripe checkout credit failed")
			writeError(w, http.StatusServiceUnavailable, "service_unavailable", "stripe_unavailable", "Could not credit payment")
			return
		}
		if !res.AlreadyProcessed && !res.AlreadyCredited {
			s.cfg.Logger.Info().Str("event_id", event.ID).Str("account_id", accountID).Str("payment_intent_id", obj.PaymentIntent).Int64("credits", credits).Int64("net_paid", res.NetPaidCredits).Msg("stripe checkout deposit credited")
			s.noteDisputedCard(r.Context(), ss, accountID, obj.PaymentIntent)
		}
		s.logUnlimitedPeriodResult(accountID, obj.PaymentIntent, seats, res)
		if err := s.refundLatePayment(r.Context(), obj.PaymentIntent); err != nil {
			writeError(w, http.StatusServiceUnavailable, "service_unavailable", "stripe_unavailable", "Could not refund a payment to a closed account")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"received": true, "credited": !res.AlreadyProcessed && !res.AlreadyCredited})

	case "payment_intent.succeeded":
		var obj struct {
			ID             string            `json:"id"`
			Customer       string            `json:"customer"`
			PaymentMethod  string            `json:"payment_method"`
			Currency       string            `json:"currency"`
			AmountReceived int64             `json:"amount_received"`
			Metadata       map[string]string `json:"metadata"`
		}
		if err := json.Unmarshal(event.Data.Object, &obj); err != nil {
			writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request_body", "Malformed payment_intent object")
			return
		}
		s.warnNonUSDPeriod(obj.Metadata, event.ID, obj.Currency)
		if strings.ToLower(obj.Currency) != "usd" || obj.AmountReceived <= 0 || strings.TrimSpace(obj.ID) == "" {
			writeJSON(w, http.StatusOK, map[string]any{"received": true, "ignored": true})
			return
		}
		accountID := strings.TrimSpace(obj.Metadata["account_id"])
		if !accountIDPattern.MatchString(accountID) {
			writeJSON(w, http.StatusOK, map[string]any{"received": true, "ignored": true})
			return
		}
		s.warnUnmarkedTopUp(obj.Metadata, event.ID, event.Type, accountID)
		source := strings.TrimSpace(obj.Metadata["source"])
		if source != "auto_recharge" {
			source = "checkout"
		}
		promoCode := ""
		if source == "checkout" {
			promoCode = strings.TrimSpace(obj.Metadata["promo_code"])
		}
		savePM := strings.EqualFold(strings.TrimSpace(obj.Metadata["save_payment_method"]), "true")
		var brand, last4, fingerprint string
		if strings.TrimSpace(obj.PaymentMethod) != "" {
			b, l4, fp, pmErr := s.stripeClient.RetrievePaymentMethodCard(r.Context(), obj.PaymentMethod)
			if pmErr != nil {
				isPermanent4xx := isPermanentStripeError(pmErr)
				if promoCode != "" && !isPermanent4xx {
					s.cfg.Logger.Warn().Err(pmErr).Str("event_id", event.ID).Str("account_id", accountID).Msg("stripe payment_method lookup failed for promo checkout; requesting retry")
					writeError(w, http.StatusServiceUnavailable, "service_unavailable", "stripe_unavailable", "Could not verify payment method fingerprint; retry shortly")
					return
				}
				s.cfg.Logger.Warn().Err(pmErr).Bool("permanent_4xx", isPermanent4xx).Str("event_id", event.ID).Str("account_id", accountID).Msg("stripe payment_method lookup failed")
			} else {
				brand, last4, fingerprint = b, l4, fp
			}
		}
		credits := obj.AmountReceived * 10_000
		seats := s.paidUnlimitedSeats(obj.Metadata, accountID, obj.ID, credits)
		res, err := ss.CreditStripeDeposit(r.Context(), billing.StripeDepositInput{
			EventID:           event.ID,
			EventType:         event.Type,
			PaymentIntentID:   obj.ID,
			AccountID:         accountID,
			StripeCustomerID:  obj.Customer,
			Source:            source,
			AmountCredits:     credits,
			SavePaymentMethod: savePM,
			PaymentMethodID:   obj.PaymentMethod,
			CardBrand:         brand,
			CardLast4:         last4,
			CardFingerprint:   fingerprint,
			PromoCode:         promoCode,
			ReservationID:     topUpReservationID(obj.Metadata),
			UnlimitedSeats:    seats,
		}, now)
		if errors.Is(err, billing.ErrStripeCustomerMismatch) {
			s.cfg.Logger.Warn().Str("event_id", event.ID).Str("account_id", accountID).Msg("stripe payment_intent customer mismatch rejected")
			writeError(w, http.StatusBadRequest, "invalid_request_error", "customer_mismatch", "Stripe customer does not match account")
			return
		}
		if err != nil {
			s.cfg.Logger.Warn().Err(err).Str("event_id", event.ID).Str("account_id", accountID).Msg("stripe payment_intent credit failed")
			writeError(w, http.StatusServiceUnavailable, "service_unavailable", "stripe_unavailable", "Could not credit payment")
			return
		}
		if !res.AlreadyProcessed && !res.AlreadyCredited {
			s.cfg.Logger.Info().Str("event_id", event.ID).Str("account_id", accountID).Str("payment_intent_id", obj.ID).Str("source", source).Int64("credits", credits).Msg("stripe payment_intent credited")
		}
		s.logUnlimitedPeriodResult(accountID, obj.ID, seats, res)
		if err := s.refundLatePayment(r.Context(), obj.ID); err != nil {
			writeError(w, http.StatusServiceUnavailable, "service_unavailable", "stripe_unavailable", "Could not refund a payment to a closed account")
			return
		}
		// The checkout event may have credited the payment before its card was
		// known.
		if !res.AlreadyProcessed && (!res.AlreadyCredited || fingerprint != "") {
			s.noteDisputedCard(r.Context(), ss, accountID, obj.ID)
		}
		writeJSON(w, http.StatusOK, map[string]any{"received": true, "credited": !res.AlreadyProcessed && !res.AlreadyCredited})

	case "charge.failed":
		recorded, err := s.noteTrialCardRefused(r.Context(), event.ID, event.Data.Object, eventCreatedMs)
		if err != nil {
			// Only a Console notice is lost; not worth failing the endpoint
			// that also carries payments.
			s.cfg.Logger.Warn().Err(err).Str("event_id", event.ID).Msg("refused trial card not recorded")
		}
		// A card refused only because it had a trial before is a working card:
		// the buyer may still pay for a plan or a top-up with it. One that could
		// not be stored is left out as well.
		if !recorded && err == nil {
			recorded, err = s.noteCardPaymentFailed(r.Context(), ss, event.ID, event.Data.Object, eventCreatedMs)
			if err != nil {
				s.cfg.Logger.Warn().Err(err).Str("event_id", event.ID).Msg("failed card payment not handled; stripe retries")
				writeError(w, http.StatusServiceUnavailable, "service_unavailable", "stripe_unavailable", "Could not record failed payment")
				return
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{"received": true, "ignored": !recorded})

	case "refund.failed":
		// The bank returned a refund that Stripe had accepted: the customer still
		// waits for the money, and only an operator can send it another way.
		var obj struct {
			ID            string `json:"id"`
			PaymentIntent string `json:"payment_intent"`
			FailureReason string `json:"failure_reason"`
		}
		if err := json.Unmarshal(event.Data.Object, &obj); err != nil {
			writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request_body", "Malformed refund object")
			return
		}
		s.cfg.Logger.Warn().Str("event", "stripe_refund_failed").Str("severity", "WARN").Str("refund_id", obj.ID).
			Str("payment_intent_id", obj.PaymentIntent).Str("reason", obj.FailureReason).Str("ts_utc", now.Format(time.RFC3339Nano)).Send()
		writeJSON(w, http.StatusOK, map[string]any{"received": true})

	case "charge.refunded":
		var obj struct {
			PaymentIntent  string `json:"payment_intent"`
			Currency       string `json:"currency"`
			AmountRefunded int64  `json:"amount_refunded"`
		}
		if err := json.Unmarshal(event.Data.Object, &obj); err != nil {
			writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request_body", "Malformed charge object")
			return
		}
		if strings.ToLower(obj.Currency) != "usd" || strings.TrimSpace(obj.PaymentIntent) == "" || obj.AmountRefunded < 0 {
			writeJSON(w, http.StatusOK, map[string]any{"received": true, "ignored": true})
			return
		}
		if res := s.handlePassRefundOrDispute(r.Context(), event.ID, event.Type, obj.PaymentIntent, ""); res.handled {
			writeUnlimitedEventResult(w, res)
			return
		}
		// A subscription payment goes to the Unlimited ledger; any other
		// payment stays on the PAYG path below.
		if res := s.handleUnlimitedRefundOrDispute(r.Context(), event.ID, event.Type, obj.PaymentIntent, "", 0); res.handled {
			writeUnlimitedEventResult(w, res)
			return
		}
		if _, err := ss.ApplyStripeRefund(r.Context(), event.ID, obj.PaymentIntent, obj.AmountRefunded*10_000, now); err != nil {
			if errors.Is(err, billing.ErrStripePaymentNotFound) {
				s.cfg.Logger.Warn().Str("event_id", event.ID).Str("payment_intent_id", obj.PaymentIntent).Msg("stripe refund arrived before payment credit; requesting retry")
				writeError(w, http.StatusServiceUnavailable, "service_unavailable", "stripe_unavailable", "Referenced payment not yet recorded; retry shortly")
				return
			}
			s.cfg.Logger.Warn().Err(err).Str("event_id", event.ID).Str("payment_intent_id", obj.PaymentIntent).Msg("stripe refund apply failed")
			writeError(w, http.StatusServiceUnavailable, "service_unavailable", "stripe_unavailable", "Could not apply refund")
			return
		}
		s.cfg.Logger.Info().Str("event_id", event.ID).Str("payment_intent_id", obj.PaymentIntent).Int64("amount_refunded_cents", obj.AmountRefunded).Msg("stripe refund processed")
		s.reportCardHolds(r.Context())
		resp := map[string]any{"received": true}
		if lookup, ok := ss.(stripePaymentAccountLookup); ok {
			if acctID, lErr := lookup.LookupStripePaymentAccount(r.Context(), obj.PaymentIntent); lErr == nil && acctID != "" {
				resp["account_id"] = acctID
				resp["recheck_free_tier"] = true
			}
		}
		writeJSON(w, http.StatusOK, resp)

	case "charge.dispute.created":
		var obj struct {
			ID            string `json:"id"`
			PaymentIntent string `json:"payment_intent"`
			Currency      string `json:"currency"`
			Amount        int64  `json:"amount"`
		}
		if err := json.Unmarshal(event.Data.Object, &obj); err != nil {
			writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request_body", "Malformed dispute object")
			return
		}
		if strings.ToLower(obj.Currency) != "usd" || strings.TrimSpace(obj.ID) == "" || strings.TrimSpace(obj.PaymentIntent) == "" || obj.Amount <= 0 {
			writeJSON(w, http.StatusOK, map[string]any{"received": true, "ignored": true})
			return
		}
		if res := s.handlePassRefundOrDispute(r.Context(), event.ID, event.Type, obj.PaymentIntent, obj.ID); res.handled {
			s.reportCardHolds(r.Context())
			writeUnlimitedEventResult(w, res)
			return
		}
		if res := s.handleUnlimitedRefundOrDispute(r.Context(), event.ID, event.Type, obj.PaymentIntent, obj.ID, obj.Amount*10_000); res.handled {
			s.reportCardHolds(r.Context())
			writeUnlimitedEventResult(w, res)
			return
		}
		if _, err := ss.ApplyStripeDisputeCreated(r.Context(), event.ID, obj.ID, obj.PaymentIntent, obj.Amount*10_000, now); err != nil {
			if errors.Is(err, billing.ErrStripePaymentNotFound) {
				s.cfg.Logger.Warn().Str("event_id", event.ID).Str("dispute_id", obj.ID).Str("payment_intent_id", obj.PaymentIntent).Msg("stripe dispute arrived before payment credit; requesting retry")
				writeError(w, http.StatusServiceUnavailable, "service_unavailable", "stripe_unavailable", "Referenced payment not yet recorded; retry shortly")
				return
			}
			s.cfg.Logger.Warn().Err(err).Str("event_id", event.ID).Str("dispute_id", obj.ID).Msg("stripe dispute create failed")
			writeError(w, http.StatusServiceUnavailable, "service_unavailable", "stripe_unavailable", "Could not record dispute")
			return
		}
		s.cfg.Logger.Warn().Str("event_id", event.ID).Str("dispute_id", obj.ID).Str("payment_intent_id", obj.PaymentIntent).Msg("stripe dispute created; account frozen")
		s.reportCardHolds(r.Context())
		resp := map[string]any{"received": true}
		if lookup, ok := ss.(stripePaymentAccountLookup); ok {
			if acctID, lErr := lookup.LookupStripePaymentAccount(r.Context(), obj.PaymentIntent); lErr == nil && acctID != "" {
				resp["account_id"] = acctID
				resp["revoke_free_tier"] = true
			}
		}
		writeJSON(w, http.StatusOK, resp)

	case "radar.early_fraud_warning.created":
		var obj struct {
			ID            string `json:"id"`
			PaymentIntent string `json:"payment_intent"`
			FraudType     string `json:"fraud_type"`
		}
		if err := json.Unmarshal(event.Data.Object, &obj); err != nil {
			writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request_body", "Malformed early fraud warning object")
			return
		}
		if strings.TrimSpace(obj.ID) == "" || strings.TrimSpace(obj.PaymentIntent) == "" {
			s.cfg.Logger.Warn().Str("event_id", event.ID).Str("warning_id", obj.ID).Msg("stripe early fraud warning without a payment intent; no account frozen")
			writeJSON(w, http.StatusOK, map[string]any{"received": true, "ignored": true})
			return
		}
		acctID, frozen, err := ss.FreezeOnFraudWarning(r.Context(), obj.ID, obj.PaymentIntent, obj.FraudType, now)
		if err != nil {
			msg := "Could not record early fraud warning"
			if errors.Is(err, billing.ErrStripePaymentNotFound) {
				msg = "Referenced payment not yet recorded; retry shortly"
			}
			s.cfg.Logger.Warn().Err(err).Str("event_id", event.ID).Str("warning_id", obj.ID).Str("payment_intent_id", obj.PaymentIntent).Msg("stripe early fraud warning not applied; requesting retry")
			writeError(w, http.StatusServiceUnavailable, "service_unavailable", "stripe_unavailable", msg)
			return
		}
		s.cfg.Logger.Warn().Str("event_id", event.ID).Str("warning_id", obj.ID).Str("account_id", acctID).Str("payment_intent_id", obj.PaymentIntent).Bool("frozen", frozen).Msg("stripe early fraud warning received")
		s.reportCardHolds(r.Context())
		// The gateway re-reads the balance and sees account_frozen.
		// revoke_free_tier would record a dispute, which is permanent.
		writeJSON(w, http.StatusOK, map[string]any{"received": true, "account_id": acctID, "recheck_free_tier": true})

	case "charge.dispute.closed":
		var obj struct {
			ID     string `json:"id"`
			Status string `json:"status"`
		}
		if err := json.Unmarshal(event.Data.Object, &obj); err != nil {
			writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request_body", "Malformed dispute closed object")
			return
		}
		if strings.TrimSpace(obj.ID) == "" {
			writeJSON(w, http.StatusOK, map[string]any{"received": true, "ignored": true})
			return
		}
		if _, err := ss.ApplyStripeDisputeClosed(r.Context(), event.ID, obj.ID, obj.Status, now); err != nil {
			if errors.Is(err, billing.ErrStripeDisputeNotFound) {
				s.cfg.Logger.Warn().Str("event_id", event.ID).Str("dispute_id", obj.ID).Msg("stripe dispute.closed arrived before dispute.created; requesting retry")
				writeError(w, http.StatusServiceUnavailable, "service_unavailable", "stripe_unavailable", "Referenced dispute not yet recorded; retry shortly")
				return
			}
			s.cfg.Logger.Warn().Err(err).Str("event_id", event.ID).Str("dispute_id", obj.ID).Msg("stripe dispute close failed")
			writeError(w, http.StatusServiceUnavailable, "service_unavailable", "stripe_unavailable", "Could not close dispute")
			return
		}
		s.cfg.Logger.Info().Str("event_id", event.ID).Str("dispute_id", obj.ID).Str("status", obj.Status).Msg("stripe dispute closed")
		s.reportCardHolds(r.Context())
		writeJSON(w, http.StatusOK, map[string]any{"received": true})

	case "checkout.session.expired":
		var obj struct {
			ID   string `json:"id"`
			Mode string `json:"mode"`
		}
		if err := json.Unmarshal(event.Data.Object, &obj); err != nil {
			writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request_body", "Malformed checkout.session object")
			return
		}
		if obj.Mode == "subscription" {
			if res := s.handlePassCheckoutExpired(r.Context(), event.Data.Object); res.handled {
				writeUnlimitedEventResult(w, res)
				return
			}
			if res := s.handleUnlimitedCheckoutExpired(r.Context(), event.ID, obj.ID); res.handled {
				writeUnlimitedEventResult(w, res)
				return
			}
		} else if obj.Mode == "payment" && strings.TrimSpace(obj.ID) != "" {
			if err := ss.ReleaseCardTopUp(r.Context(), "", obj.ID, now); err != nil {
				s.cfg.Logger.Warn().Err(err).Str("event_id", event.ID).Str("session_id", obj.ID).Msg("expired checkout not released")
				writeError(w, http.StatusServiceUnavailable, "service_unavailable", "stripe_unavailable", "Could not record expired checkout")
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"received": true})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"received": true, "ignored": true})

	case "invoice.created", "invoice.paid", "invoice.payment_failed", "customer.subscription.created", "customer.subscription.updated", "customer.subscription.deleted":
		var obj struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal(event.Data.Object, &obj); err != nil || strings.TrimSpace(obj.ID) == "" {
			writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request_body", "Malformed "+event.Type+" object")
			return
		}
		var res unlimitedEventResult
		switch event.Type {
		case "invoice.created":
			res = s.handleUnlimitedInvoiceCreated(r.Context(), event.ID, obj.ID)
		case "invoice.paid":
			if webhookObjectHasProduct(event.Data.Object, stripePassProduct) {
				res = s.handlePassInvoicePaid(r.Context(), event.ID, obj.ID)
			} else if webhookObjectHasProduct(event.Data.Object, stripeUnlimitedProduct) {
				res = s.handleUnlimitedInvoicePaid(r.Context(), event.ID, obj.ID)
			} else if res = s.handlePassInvoicePaid(r.Context(), event.ID, obj.ID); !res.handled {
				res = s.handleUnlimitedInvoicePaid(r.Context(), event.ID, obj.ID)
			}
		case "invoice.payment_failed":
			if webhookObjectHasProduct(event.Data.Object, stripePassProduct) {
				// Pass past_due/unpaid transitions are driven by customer.subscription.updated.
				res = unlimitedEventResult{handled: true, product: stripePassProduct}
			} else {
				res = s.handleUnlimitedInvoiceFailed(r.Context(), event.ID, obj.ID, eventCreatedMs)
			}
		default:
			if webhookObjectHasProduct(event.Data.Object, stripePassProduct) {
				res = s.handlePassSubscriptionEvent(r.Context(), event.ID, obj.ID)
			} else if webhookObjectHasProduct(event.Data.Object, stripeUnlimitedProduct) {
				isCancelTransition := eventSignalsCancelTransition(event.Type, event.Data.Object, event.Data.PreviousAttributes)
				snap := parseUnlimitedSubEventSnapshot(event.Data.Object)
				res = s.handleUnlimitedSubscriptionEvent(r.Context(), event.ID, event.Type, obj.ID, "", eventCreatedMs, isCancelTransition, snap)
			} else if res = s.handlePassSubscriptionEvent(r.Context(), event.ID, obj.ID); !res.handled {
				isCancelTransition := eventSignalsCancelTransition(event.Type, event.Data.Object, event.Data.PreviousAttributes)
				snap := parseUnlimitedSubEventSnapshot(event.Data.Object)
				res = s.handleUnlimitedSubscriptionEvent(r.Context(), event.ID, event.Type, obj.ID, "", eventCreatedMs, isCancelTransition, snap)
			}
		}
		if res.handled {
			writeUnlimitedEventResult(w, res)
			return
		}
		// Not an Unlimited event (no other path handles these types).
		writeJSON(w, http.StatusOK, map[string]any{"received": true, "ignored": true})

	default:
		writeJSON(w, http.StatusOK, map[string]any{"received": true, "ignored": true})
	}
}

func formatAutoRechargeResponse(st billing.AutoRechargeSettings) map[string]any {
	return map[string]any{
		"enabled":                st.Enabled,
		"trigger_usd":            formatUSDC(st.TriggerCredits),
		"recharge_usd":           formatUSDC(st.RechargeCredits),
		"monthly_cap_usd":        formatUSDC(st.MonthlyCapCredits),
		"monthly_spent_usd":      formatUSDC(st.MonthlyRechargedCredits),
		"monthly_period":         st.MonthlyPeriodYM,
		"has_payment_method":     st.HasPaymentMethod,
		"card_brand":             st.CardBrand,
		"card_last4":             st.CardLast4,
		"circuit_open":           st.CircuitOpen,
		"consecutive_failures":   st.ConsecutiveFailures,
		"last_error_code":        st.LastErrorCode,
		"cooldown_until":         st.CooldownUntilUTC,
		"last_recharged_at":      st.LastRechargedAtUTC,
		"dispute_frozen":         st.DisputeFrozen,
		"account_frozen":         st.AccountFrozen,
		"card_payments_disabled": st.CardsBlocked,
		"clawback_owed_usd":      formatUSDC(st.ClawbackOwedCredits),
	}
}

func (s *Service) getAutoRecharge(w http.ResponseWriter, r *http.Request, accountID string) {
	ss, ok := s.store.(StripeStore)
	if !ok || !s.stripeOpen() {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "stripe_unavailable", "Auto-recharge is not enabled")
		return
	}
	st, err := ss.GetAutoRechargeSettings(r.Context(), accountID, s.now().UTC())
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "stripe_unavailable", "Could not read auto-recharge settings")
		return
	}
	writeJSON(w, http.StatusOK, formatAutoRechargeResponse(st))
}

func (s *Service) patchAutoRecharge(w http.ResponseWriter, r *http.Request, accountID string) {
	ss, ok := s.store.(StripeStore)
	if !ok || !s.stripeOpen() {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "stripe_unavailable", "Auto-recharge is not enabled")
		return
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, 4<<10+1))
	if err != nil || len(raw) > 4<<10 {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request_body", "Invalid request body")
		return
	}
	var req struct {
		Enabled       *bool    `json:"enabled"`
		TriggerUSD    *float64 `json:"trigger_usd"`
		RechargeUSD   *float64 `json:"recharge_usd"`
		MonthlyCapUSD *float64 `json:"monthly_cap_usd"`
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request_body", "Body must contain enabled, trigger_usd, recharge_usd, and/or monthly_cap_usd")
		return
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request_body", "Request body must contain a single JSON object")
		return
	}
	var patch billing.AutoRechargePatch
	patch.Enabled = req.Enabled
	if req.TriggerUSD != nil {
		_, cr, ok := parseWholeCentUSDToCredits(*req.TriggerUSD)
		if !ok {
			writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_auto_recharge", "trigger_usd must be a positive whole-cent USD amount")
			return
		}
		patch.TriggerCredits = &cr
	}
	if req.RechargeUSD != nil {
		_, cr, ok := parseWholeCentUSDToCredits(*req.RechargeUSD)
		if !ok {
			writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_auto_recharge", "recharge_usd must be a positive whole-cent USD amount")
			return
		}
		patch.RechargeCredits = &cr
	}
	if req.MonthlyCapUSD != nil {
		_, cr, ok := parseWholeCentUSDToCredits(*req.MonthlyCapUSD)
		if !ok {
			writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_auto_recharge", "monthly_cap_usd must be a positive whole-cent USD amount")
			return
		}
		patch.MonthlyCapCredits = &cr
	}

	st, err := ss.PatchAutoRechargeSettings(r.Context(), accountID, patch, s.stripeAutoRechargeLimits(), s.now().UTC())
	switch {
	case err == nil:
		if email := BuyerEmailFromHeader(r); email != "" {
			if cust, exists, cErr := ss.GetStripeCustomer(r.Context(), accountID); cErr == nil && exists && cust.StripeCustomerID != "" && s.allowCustomerEmailFill(accountID, s.now().UTC()) {
				fillCtx := context.WithoutCancel(r.Context())
				custID := cust.StripeCustomerID
				s.background.Add(1)
				go func() {
					defer s.background.Done()
					if err := s.fillStripeCustomerEmail(fillCtx, accountID, custID, email); err != nil {
						s.shortenCustomerEmailCooldown(accountID, s.now().UTC())
					}
				}()
			}
		}
		writeJSON(w, http.StatusOK, formatAutoRechargeResponse(st))
	case errors.Is(err, billing.ErrStripeInvalidAutoRecharge):
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_auto_recharge", "Auto-recharge bounds are invalid")
	case errors.Is(err, billing.ErrStripeNoPaymentMethod):
		writeError(w, http.StatusConflict, "invalid_request_error", "no_payment_method", "Complete a card top-up with save_payment_method=true before enabling auto-recharge")
	case errors.Is(err, billing.ErrStripeCardsDisabled):
		writeError(w, http.StatusForbidden, "permission_error", "card_payments_disabled", cardPaymentsDisabledMessage)
	case errors.Is(err, billing.ErrStripeAccountFrozen):
		writeError(w, http.StatusForbidden, "permission_error", "stripe_account_frozen", "Auto-recharge is unavailable while this account is under payment review")
	default:
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "stripe_unavailable", "Could not update auto-recharge settings")
	}
}

func (s *Service) reconcileAutoRecharges(ctx context.Context, ss StripeStore) {
	if !s.stripeOpen() {
		return
	}
	deadline := s.now().Add(stripeAutoRechargeTickCap)
	claimed, err := ss.ClaimDueAutoRecharges(ctx, s.now().UTC(), stripeAutoRechargeBatchSize, stripeAutoRechargeLeaseTTL, s.cardTopUpLimits())
	if err != nil {
		if ctx.Err() == nil {
			s.cfg.Logger.Warn().Err(err).Msg("stripe auto-recharge claim failed")
		}
		return
	}
	for _, item := range claimed {
		if ctx.Err() != nil || s.now().After(deadline) {
			break
		}
		if item.Unresolved {
			s.resolveAutoRecharge(ctx, ss, item)
			continue
		}
		amountCents := item.RechargeCredits / 10_000
		if amountCents <= 0 {
			_ = ss.CompleteAutoRechargeAttempt(ctx, item.AccountID, item.AttemptID, false, true, true, "invalid_amount", 0, s.now().UTC())
			continue
		}
		// The claim checked the freeze and card block for the whole batch; check
		// again right before the charge. The lease expires on its own, and the
		// unchanged attempt runs again after a release.
		if gErr := ss.CardPaymentsAllowed(ctx, item.AccountID); gErr != nil {
			s.cfg.Logger.Warn().Err(gErr).Str("account_id", item.AccountID).Str("attempt_id", item.AttemptID).Msg("stripe auto-recharge skipped before charge")
			// The reservation stays until it expires: an earlier try of the
			// same attempt may still be paid.
			continue
		}
		// The buyer may have switched it off or an operator/dispute gate may
		// have closed since the claim; MarkAutoRechargeSent atomically checks
		// those gates, the active lease, and the repeat bound.
		if send, mErr := ss.MarkAutoRechargeSent(ctx, item.AccountID, item.AttemptID, s.now().UTC()); mErr != nil || !send {
			s.cfg.Logger.Info().Err(mErr).Str("account_id", item.AccountID).Str("attempt_id", item.AttemptID).Msg("stripe auto-recharge not sent")
			continue
		}
		pi, apiErr, callErr := s.stripeClient.CreateOffSessionPaymentIntent(ctx, stripeOffSessionPIReq{
			AccountID:       item.AccountID,
			AttemptID:       item.AttemptID,
			CustomerID:      item.StripeCustomerID,
			PaymentMethodID: item.PaymentMethodID,
			AmountCents:     amountCents,
			Credits:         item.RechargeCredits,
		})
		if callErr != nil {
			hard := isHardStripeDecline(apiErr)
			// Only advance recharge_seq if Stripe explicitly rejected the
			// request; on any ambiguity, keep the same recharge_seq so retry
			// reuses the exact same Stripe Idempotency-Key.
			advanceSeq := apiErr != nil && stripeCreatedNothing(apiErr)
			errCode := "stripe_error"
			if apiErr != nil {
				if apiErr.DeclineCode != "" {
					errCode = apiErr.DeclineCode
				} else if apiErr.Code != "" {
					errCode = apiErr.Code
				}
			}
			s.cfg.Logger.Warn().Str("account_id", item.AccountID).Str("attempt_id", item.AttemptID).Bool("hard_decline", hard).Str("error_code", errCode).Msg("stripe auto-recharge failed")
			_ = ss.CompleteAutoRechargeAttempt(ctx, item.AccountID, item.AttemptID, false, hard, advanceSeq, errCode, 0, s.now().UTC())
			continue
		}
		if pi.Status != "succeeded" {
			hard := pi.Status == "requires_action" || pi.Status == "requires_payment_method"
			_ = ss.CompleteAutoRechargeAttempt(ctx, item.AccountID, item.AttemptID, false, hard, hard, "pi_"+pi.Status, 0, s.now().UTC())
			continue
		}
		credited, cErr := s.creditAutoRecharge(ctx, ss, item, pi.ID, pi.AmountReceived)
		if cErr != nil {
			s.cfg.Logger.Warn().Err(cErr).Str("account_id", item.AccountID).Str("payment_intent_id", pi.ID).Msg("stripe auto-recharge sync credit failed; keeping attempt sequence for reconciliation")
			_ = ss.CompleteAutoRechargeAttempt(ctx, item.AccountID, item.AttemptID, false, false, false, "credit_reconcile_pending", 0, s.now().UTC())
			continue
		}
		_ = ss.CompleteAutoRechargeAttempt(ctx, item.AccountID, item.AttemptID, true, false, true, "", credited, s.now().UTC())
		s.cfg.Logger.Info().Str("account_id", item.AccountID).Str("payment_intent_id", pi.ID).Int64("credits", credited).Msg("stripe auto-recharge succeeded")
	}
}

func (s *Service) creditAutoRecharge(ctx context.Context, ss StripeStore, item billing.ClaimedAutoRecharge, paymentIntentID string, amountReceived int64) (int64, error) {
	credited := amountReceived * 10_000
	if credited <= 0 {
		credited = item.RechargeCredits
	}
	_, err := ss.CreditStripeDeposit(ctx, billing.StripeDepositInput{
		EventID:          "pi_sync:" + paymentIntentID,
		EventType:        "payment_intent.succeeded",
		PaymentIntentID:  paymentIntentID,
		AccountID:        item.AccountID,
		StripeCustomerID: item.StripeCustomerID,
		Source:           "auto_recharge",
		AmountCredits:    credited,
		ReservationID:    item.AttemptID,
	}, s.now().UTC())
	return credited, err
}

// creditFoundRecharge credits a payment the lookup found. One that is refunded
// or disputed is left to its events, which record both: it is not credited here.
func (s *Service) creditFoundRecharge(ctx context.Context, ss StripeStore, item billing.ClaimedAutoRecharge, paymentIntentID string, amountReceived int64) (int64, error) {
	lookup, ok := ss.(stripePaymentAccountLookup)
	if !ok {
		return 0, errors.New("stripe payment lookup unavailable")
	}
	if _, err := lookup.LookupStripePaymentAccount(ctx, paymentIntentID); errors.Is(err, billing.ErrStripePaymentNotFound) {
		charges, err := s.stripeClient.list(ctx, "/v1/charges", url.Values{"payment_intent": {paymentIntentID}})
		if err != nil {
			return 0, err
		}
		paid := false
		for _, c := range charges {
			if c.Refunded || c.AmountRefunded > 0 || c.Disputed {
				return 0, fmt.Errorf("payment %s is refunded or disputed; its events have to be sent again", paymentIntentID)
			}
			paid = paid || c.Status == "succeeded"
		}
		if !paid {
			return 0, fmt.Errorf("payment %s has no paid charge", paymentIntentID)
		}
	} else if err != nil {
		return 0, err
	}
	return s.creditAutoRecharge(ctx, ss, item, paymentIntentID, amountReceived)
}

// resolveAutoRecharge finds out what became of an attempt that is not repeated
// any more. It never charges: a payment Stripe has is credited, an unpaid one is
// cancelled, and only then, or when Stripe has none a day after the first
// request, the attempt ends. Anything else waits.
func (s *Service) resolveAutoRecharge(ctx context.Context, ss StripeStore, item billing.ClaimedAutoRecharge) {
	found, err := s.stripeClient.listByMetadata(ctx, "/v1/payment_intents", item.StripeCustomerID, "attempt_id", item.AttemptID, item.LookupFrom.Add(-stripeListMargin))
	open := err != nil
	var credited int64
	for _, listed := range found {
		pi := stripePaymentIntentResp{ID: listed.ID, Status: listed.Status, AmountReceived: listed.AmountReceived}
		var piErr error
		switch pi.Status {
		case "requires_payment_method", "requires_confirmation", "requires_action", "requires_capture":
			pi, piErr = s.stripeClient.CancelPaymentIntent(ctx, pi.ID)
		}
		if piErr == nil && pi.Status == "succeeded" {
			var n int64
			n, piErr = s.creditFoundRecharge(ctx, ss, item, pi.ID, pi.AmountReceived)
			credited += n
		} else if pi.Status != "canceled" {
			open = true
		}
		if piErr != nil {
			open, err = true, errors.Join(err, piErr)
		}
	}
	logged := func(ev *zerolog.Event) *zerolog.Event {
		return ev.Str("account_id", item.AccountID).Str("attempt_id", item.AttemptID)
	}
	retry := stripeAutoRechargeOutcomeRetry
	age := s.now().Sub(time.Unix(item.FirstSentUnix, 0))
	switch {
	case open:
		logged(s.cfg.Logger.Warn().Err(err)).Msg("outcome of an earlier stripe auto-recharge not known; no charge until it is")
	case credited > 0:
		if err = ss.CompleteAutoRechargeAttempt(ctx, item.AccountID, item.AttemptID, true, false, true, "", credited, s.now().UTC()); err != nil {
			logged(s.cfg.Logger.Warn().Err(err)).Msg("earlier stripe auto-recharge not updated")
			return
		}
		logged(s.cfg.Logger.Info()).Int64("credits", credited).Msg("earlier stripe auto-recharge was paid; credited")
		return
	case len(found) == 0 && age < billing.AutoRechargeOutcomeFinalAfter:
		open = true
		retry = min(stripeAutoRechargeAgeRetry, max(billing.AutoRechargeOutcomeFinalAfter-age, time.Minute))
		logged(s.cfg.Logger.Info()).Msg("earlier stripe auto-recharge has no payment yet; no charge until a day after it was sent")
	default:
		logged(s.cfg.Logger.Info()).Msg("earlier stripe auto-recharge was not paid; the next one uses the current settings")
	}
	if err := ss.EndUnresolvedAutoRecharge(ctx, item.AccountID, item.AttemptID, !open, retry, s.now().UTC()); err != nil {
		logged(s.cfg.Logger.Warn().Err(err)).Msg("earlier stripe auto-recharge not updated")
	}
}
