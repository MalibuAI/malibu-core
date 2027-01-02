package prepaid

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/billing"
	"github.com/augstar/macprovider-coordinator/internal/config"
)

const (
	// stripePassProduct tags Pass checkout sessions and subscriptions metadata.
	stripePassProduct = "pass"

	passCheckoutRateMaxEntries = 4096
	passCheckoutRateWindow     = 10 * time.Minute
	passCheckoutRateMaxPerKey  = 5

	passRadarBatchSize = 50
	passRadarCallCap   = 15 * time.Second

	passPMCCheckTTL        = 10 * time.Minute
	passPMCCheckMaxEntries = 64
)

type passPMCCacheKey struct {
	baseURL        string
	secretKeyHash  [sha256.Size]byte
	id             string
	require3DS     bool
	disableWallets bool
}

type passPMCCacheEntry struct {
	at time.Time
}

var (
	passPMCCacheMu sync.Mutex
	passPMCCache   map[passPMCCacheKey]passPMCCacheEntry
)

type stripePaymentMethodConfigField struct {
	Available         *bool `json:"available"`
	DisplayPreference *struct {
		Preference string `json:"preference"`
		Value      string `json:"value"`
	} `json:"display_preference"`
}

func (c *stripeAPIClient) retrievePassPaymentMethodConfig(ctx context.Context, id string) (bool, map[string]stripePaymentMethodConfigField, error) {
	var raw map[string]json.RawMessage
	if _, err := c.doUnlimited(ctx, http.MethodGet, "/v1/payment_method_configurations/"+url.PathEscape(id), nil, "", &raw); err != nil {
		return false, nil, err
	}
	var active bool
	if rawActive, ok := raw["active"]; ok {
		if err := json.Unmarshal(rawActive, &active); err != nil {
			return false, nil, fmt.Errorf("stripe pmc decode active: %w", err)
		}
	}
	fields := make(map[string]stripePaymentMethodConfigField)
	for k, v := range raw {
		if len(v) == 0 || v[0] != '{' {
			continue
		}
		var f stripePaymentMethodConfigField
		if json.Unmarshal(v, &f) == nil && f.DisplayPreference != nil {
			fields[k] = f
		}
	}
	return active, fields, nil
}

func isPassWalletPMCKey(method string) bool {
	switch method {
	case "apple_pay", "google_pay", "samsung_pay", "masterpass", "visa_checkout", "amex_express_checkout":
		return true
	default:
		return false
	}
}

func validatePassPMC(active bool, fields map[string]stripePaymentMethodConfigField, require3DS, disableWallets bool) error {
	if !active {
		return errors.New("pmc is inactive")
	}
	card, hasCard := fields["card"]
	cardEnabled := hasCard && card.DisplayPreference != nil && asciiLowerTrim(card.DisplayPreference.Value) == "on" && (card.Available == nil || *card.Available)
	if !cardEnabled {
		if require3DS {
			return errors.New("pmc must enable card when require_3ds is true")
		}
		return errors.New("pmc must enable card")
	}
	for k, f := range fields {
		method := asciiLowerTrim(k)
		if method == "card" || method == "link" {
			continue
		}
		if f.DisplayPreference == nil || asciiLowerTrim(f.DisplayPreference.Value) != "on" {
			continue
		}
		if f.Available != nil && !*f.Available {
			continue
		}
		if isPassWalletPMCKey(method) {
			if disableWallets {
				return fmt.Errorf("pmc enables disallowed wallet %q while disable_wallets is true", method)
			}
			continue
		}
		return fmt.Errorf("pmc enables non-card payment method %q", method)
	}
	return nil
}

func (s *Service) checkPassPMC(ctx context.Context, pmcID string, require3DS, disableWallets bool) error {
	pmcID = strings.TrimSpace(pmcID)
	if pmcID == "" {
		return nil
	}
	now := s.now()
	key := passPMCCacheKey{
		baseURL:        s.stripeClient.baseURL,
		secretKeyHash:  sha256.Sum256([]byte(s.stripeClient.secretKey)),
		id:             pmcID,
		require3DS:     require3DS,
		disableWallets: disableWallets,
	}
	passPMCCacheMu.Lock()
	if entry, ok := passPMCCache[key]; ok && now.Sub(entry.at) < passPMCCheckTTL {
		passPMCCacheMu.Unlock()
		return nil
	}
	passPMCCacheMu.Unlock()
	active, fields, err := s.stripeClient.retrievePassPaymentMethodConfig(ctx, pmcID)
	if err != nil {
		return fmt.Errorf("%w: retrieve pass pmc: %v", ErrStripeUpstream, err)
	}
	if err := validatePassPMC(active, fields, require3DS, disableWallets); err != nil {
		s.cfg.Logger.Error().Err(err).Str("pmc_id", pmcID).Msg("pass stripe payment_method_configuration rejected; checkout refused")
		return ErrPassCardUnavailable
	}
	passPMCCacheMu.Lock()
	if passPMCCache == nil {
		passPMCCache = make(map[passPMCCacheKey]passPMCCacheEntry)
	}
	if len(passPMCCache) >= passPMCCheckMaxEntries {
		for k, entry := range passPMCCache {
			if now.Sub(entry.at) >= passPMCCheckTTL {
				delete(passPMCCache, k)
			}
		}
		if len(passPMCCache) >= passPMCCheckMaxEntries {
			var oldestKey passPMCCacheKey
			var oldestAt time.Time
			first := true
			for k, entry := range passPMCCache {
				if first || entry.at.Before(oldestAt) {
					oldestKey = k
					oldestAt = entry.at
					first = false
				}
			}
			if !first {
				delete(passPMCCache, oldestKey)
			}
		}
	}
	passPMCCache[key] = passPMCCacheEntry{at: now}
	passPMCCacheMu.Unlock()
	return nil
}

var (
	// ErrPassCardUnavailable means Pass Stripe checkout is not configured.
	ErrPassCardUnavailable = errors.New("prepaid: pass card subscriptions unavailable")
	// ErrPassCheckoutRateLimited means too many Pass checkout attempts occurred.
	ErrPassCheckoutRateLimited = errors.New("prepaid: pass checkout rate limit exceeded")
	// ErrPassNoSubscription means the account has no live Pass subscription.
	ErrPassNoSubscription = errors.New("prepaid: no live pass subscription")
)

// PassCardStore is the billing.Store surface for Malibu Pass Stripe flows.
var _ PassCardStore = (*billing.Store)(nil)

type PassCardStore interface {
	PlanStopped(ctx context.Context, accountID, plan, subID string) (bool, error)
	PassPlanConfig() config.PassPlanConfig
	PassCheckoutPrecheck(ctx context.Context, accountID, tier, inviteCodeHash string, now time.Time) (billing.PassCheckoutCheck, error)
	GetPassSubscriptionByAccount(ctx context.Context, accountID string, now time.Time) (billing.PassSubscriptionRow, bool, error)
	GetPassSubscriptionByID(ctx context.Context, subID string) (billing.PassSubscriptionRow, bool, error)
	CheckAndMintPassInvoice(ctx context.Context, in billing.PassInvoiceInput, now time.Time) (granted bool, replay bool, err error)
	RecordPassInvoiceRejected(ctx context.Context, in billing.PassInvoiceInput, now time.Time) (inserted bool, err error)
	SetPassSubscriptionStatus(ctx context.Context, subID, status string, cancelAtPeriodEnd bool, periodStartMs, periodEndMs, canceledAtMs int64, now time.Time) (releasedFPs []string, err error)
	RevokePassSubscription(ctx context.Context, in billing.PassRevokeInput, now time.Time) (billing.PassRevokeResult, error)
	LookupPassInvoicePaymentIntent(ctx context.Context, subID string) (string, error)
	LookupPassInvoiceByPaymentIntent(ctx context.Context, pi string) (accountID, subID string, granted, found bool, err error)
	FreezeAccountOnPassDispute(ctx context.Context, accountID, customerID string) error
	ReservePassInviteCode(ctx context.Context, codeHash, accountID string, ttl time.Duration, now time.Time) error
	ReleasePassInviteCode(ctx context.Context, codeHash, accountID string) error
	IsPassCheckoutPaused(ctx context.Context, accountID string, now time.Time) (bool, error)
	RecordPassRejectionStrike(ctx context.Context, accountID string, now time.Time) error
	UnlistedPassCards(ctx context.Context, state string, limit int) ([]string, error)
	MarkPassCardRadarListed(ctx context.Context, state, fingerprint string) error
}

// PassCheckoutRequest is a validated Pass checkout request.
type PassCheckoutRequest struct {
	AccountID      string
	Tier           string
	ClientIP       string
	BuyerEmail     string
	InviteCodeHash string
	IdempotencyKey string
	SuccessURL     string
	CancelURL      string
}

type passCheckoutRateLimiter struct {
	mu      sync.Mutex
	buckets map[string][]time.Time
}

func (l *passCheckoutRateLimiter) allow(key string, now time.Time) bool {
	if key == "" {
		return true
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.buckets == nil {
		l.buckets = make(map[string][]time.Time)
	}
	cutoff := now.Add(-passCheckoutRateWindow)
	if len(l.buckets) >= passCheckoutRateMaxEntries {
		if _, exists := l.buckets[key]; !exists {
			for k, ts := range l.buckets {
				kept := ts[:0]
				for _, t := range ts {
					if t.After(cutoff) {
						kept = append(kept, t)
					}
				}
				if len(kept) == 0 {
					delete(l.buckets, k)
				} else {
					l.buckets[k] = kept
				}
			}
			// Evict oldest key if still at capacity so distributed probes cannot DoS checkouts.
			if len(l.buckets) >= passCheckoutRateMaxEntries {
				var oldestKey string
				var oldestTime time.Time
				for k, ts := range l.buckets {
					var latest time.Time
					if len(ts) > 0 {
						latest = ts[len(ts)-1]
					}
					if oldestKey == "" || latest.Before(oldestTime) {
						oldestKey = k
						oldestTime = latest
					}
				}
				if oldestKey != "" {
					delete(l.buckets, oldestKey)
				}
			}
		}
	}
	ts := l.buckets[key]
	kept := ts[:0]
	for _, t := range ts {
		if t.After(cutoff) {
			kept = append(kept, t)
		}
	}
	if len(kept) >= passCheckoutRateMaxPerKey {
		l.buckets[key] = kept
		return false
	}
	l.buckets[key] = append(kept, now)
	return true
}

func (s *Service) passCard() (PassCardStore, StripeStore, bool) {
	if !s.stripeOpen() {
		return nil, nil, false
	}
	ps, ok := s.store.(PassCardStore)
	if !ok {
		return nil, nil, false
	}
	ss, _ := s.store.(StripeStore)
	return ps, ss, true
}

func (c *stripeAPIClient) createPassCheckoutSession(ctx context.Context, customerID, accountID, tier, priceID, inviteCodeHash, successURL, cancelURL, idempotencyKey, paymentMethodConfigID string, require3DS bool, expiresAtUnix int64) (stripeCheckoutResp, error) {
	form := url.Values{}
	form.Set("mode", "subscription")
	form.Set("customer", customerID)
	form.Set("client_reference_id", accountID)
	form.Set("success_url", successURL)
	form.Set("cancel_url", cancelURL)
	// 1 seat, no trial; omit payment_method_types[0] when a PMC is configured
	// because Stripe rejects requests that specify both.
	if pmcID := strings.TrimSpace(paymentMethodConfigID); pmcID != "" {
		form.Set("payment_method_configuration", pmcID)
	} else {
		form.Set("payment_method_types[0]", "card")
	}
	form.Set("payment_method_collection", "always")
	form.Set("line_items[0][price]", priceID)
	form.Set("line_items[0][quantity]", "1")
	if require3DS {
		form.Set("payment_method_options[card][request_three_d_secure]", "any")
	}
	if expiresAtUnix > 0 {
		form.Set("expires_at", strconv.FormatInt(expiresAtUnix, 10))
	}
	for k, v := range map[string]string{
		"account_id":       accountID,
		"malibu_product":   stripePassProduct,
		"pass_tier":        tier,
		"invite_code_hash": inviteCodeHash,
	} {
		if v == "" {
			continue
		}
		form.Set("metadata["+k+"]", v)
		form.Set("subscription_data[metadata]["+k+"]", v)
	}
	var resp stripeCheckoutResp
	if _, err := c.doUnlimited(ctx, http.MethodPost, "/v1/checkout/sessions", form, idempotencyKey, &resp); err != nil {
		return stripeCheckoutResp{}, err
	}
	if resp.ID == "" || resp.URL == "" {
		return stripeCheckoutResp{}, errors.New("stripe pass checkout session missing id or url")
	}
	return resp, nil
}

// CreatePassCheckout opens a Stripe Checkout session for Malibu Pass.
// When pass_plan.radar.payment_method_configuration_id is set, Checkout passes
// payment_method_configuration and omits payment_method_types[0] (Stripe rejects
// requests specifying both); otherwise it forces payment_method_types[0]=card.
// When disable_wallets is true, non-Link digital wallets are rejected at
// webhook mint time while Stripe Link is allowed because it preserves the
// underlying card fingerprint.
func (s *Service) CreatePassCheckout(ctx context.Context, req PassCheckoutRequest) (UnlimitedCheckoutResult, error) {
	ps, ss, ok := s.passCard()
	if !ok || ss == nil {
		return UnlimitedCheckoutResult{}, ErrPassCardUnavailable
	}
	now := s.now().UTC()
	if !s.passCheckoutLimiter.allow("acct:"+req.AccountID, now) {
		return UnlimitedCheckoutResult{}, ErrPassCheckoutRateLimited
	}
	if ip := strings.TrimSpace(req.ClientIP); ip != "" && !s.passCheckoutLimiter.allow("ip:"+ip, now) {
		return UnlimitedCheckoutResult{}, ErrPassCheckoutRateLimited
	}
	if paused, pErr := ps.IsPassCheckoutPaused(ctx, req.AccountID, now); pErr != nil {
		return UnlimitedCheckoutResult{}, pErr
	} else if paused {
		return UnlimitedCheckoutResult{}, ErrPassCheckoutRateLimited
	}
	check, err := ps.PassCheckoutPrecheck(ctx, req.AccountID, req.Tier, req.InviteCodeHash, now)
	if err != nil {
		return UnlimitedCheckoutResult{}, err
	}
	if check.StripePriceID == "" {
		return UnlimitedCheckoutResult{}, ErrPassCardUnavailable
	}
	if err := ss.CardPaymentsNotPaused(ctx, req.AccountID, now); err != nil {
		return UnlimitedCheckoutResult{}, err
	}
	if req.InviteCodeHash != "" {
		if err := ps.ReservePassInviteCode(ctx, req.InviteCodeHash, req.AccountID, unlimitedCheckoutSessionTTL, now); err != nil {
			return UnlimitedCheckoutResult{}, err
		}
	}
	releaseInvite := func() {
		if req.InviteCodeHash != "" {
			_ = ps.ReleasePassInviteCode(context.Background(), req.InviteCodeHash, req.AccountID)
		}
	}
	customerID := check.StripeCustomerID
	if customerID == "" {
		created, err := s.stripeClient.CreateCustomer(ctx, req.AccountID)
		if err != nil {
			releaseInvite()
			return UnlimitedCheckoutResult{}, fmt.Errorf("%w: create customer: %v", ErrStripeUpstream, err)
		}
		bound, err := ss.BindStripeCustomer(ctx, req.AccountID, created, now)
		if err != nil {
			releaseInvite()
			return UnlimitedCheckoutResult{}, err
		}
		customerID = bound.StripeCustomerID
	}
	_ = s.fillStripeCustomerEmail(ctx, req.AccountID, customerID, req.BuyerEmail)
	passCfg := ps.PassPlanConfig()
	paymentMethodConfigID := strings.TrimSpace(passCfg.Radar.PaymentMethodConfigurationID)
	if paymentMethodConfigID != "" {
		if err := s.checkPassPMC(ctx, paymentMethodConfigID, passCfg.Radar.Require3DS, passCfg.Radar.DisableWallets); err != nil {
			releaseInvite()
			return UnlimitedCheckoutResult{}, err
		}
	}
	expiresAt := now.Add(unlimitedCheckoutSessionTTL).Unix()
	var idemKey string
	if raw := strings.TrimSpace(req.IdempotencyKey); raw != "" {
		idemKey = scopedUnlimitedCheckoutIdemKey(req.AccountID, "pass:"+raw)
	}
	sess, err := s.stripeClient.createPassCheckoutSession(ctx, customerID, req.AccountID, check.Tier, check.StripePriceID, req.InviteCodeHash, req.SuccessURL, req.CancelURL, idemKey, paymentMethodConfigID, passCfg.Radar.Require3DS, expiresAt)
	if err != nil {
		releaseInvite()
		return UnlimitedCheckoutResult{}, fmt.Errorf("%w: pass checkout session: %v", ErrStripeUpstream, err)
	}
	if err := s.recheckNewSubscription(context.WithoutCancel(ctx), ss, req.AccountID, billing.RenewalLockPlanPass, sess.ID); err != nil {
		releaseInvite()
		return UnlimitedCheckoutResult{}, err
	}
	return UnlimitedCheckoutResult{SessionID: sess.ID, URL: sess.URL}, nil
}

// CancelPass sets cancel_at_period_end=true on the account's live Pass subscription.
func (s *Service) CancelPass(ctx context.Context, accountID string) error {
	ps, _, ok := s.passCard()
	if !ok {
		return ErrPassCardUnavailable
	}
	defer s.lockPassStop(accountID)()
	now := s.now().UTC()
	sub, found, err := ps.GetPassSubscriptionByAccount(ctx, accountID, now)
	if err != nil {
		return err
	}
	if !found {
		return ErrPassNoSubscription
	}
	if us, ok := s.store.(passUndoStore); ok {
		if err := us.RecordPassRenewalDeclined(ctx, sub.StripeSubscriptionID); err != nil {
			return err
		}
	}
	st, err := s.stripeClient.SetSubscriptionCancelAtPeriodEnd(ctx, sub.StripeSubscriptionID, true)
	if err != nil {
		return fmt.Errorf("%w: cancel pass subscription: %v", ErrStripeUpstream, err)
	}
	releasedFPs, err := ps.SetPassSubscriptionStatus(ctx, st.ID, st.Status, st.CancelAtPeriodEnd, stripeSecToMs(st.CurrentPeriodStart), stripeSecToMs(st.CurrentPeriodEnd), st.canceledAtMs(), now)
	if err != nil {
		return err
	}
	activeListID := ps.PassPlanConfig().Radar.ActiveCardListID
	for _, fp := range releasedFPs {
		if fp != "" {
			s.removePassCardFromActiveRadarAsync(activeListID, fp)
		}
	}
	return nil
}

// SetPassCancelAtPeriodEnd sets cancel_at_period_end on a Pass Stripe
// subscription and mirrors the updated status into the ledger (best-effort,
// idempotent). When cancel is true it is stopPass, while a renewal lock or ban is
// active: a Pass whose current period is unpaid ends at once. It never revokes
// the subscription or alters credits.
func (s *Service) SetPassCancelAtPeriodEnd(ctx context.Context, subID string, cancel bool) error {
	ps, _, ok := s.passCard()
	if !ok {
		return ErrPassCardUnavailable
	}
	subID = strings.TrimSpace(subID)
	if subID == "" {
		return ErrPassNoSubscription
	}
	if cancel {
		sub, found, err := ps.GetPassSubscriptionByID(ctx, subID)
		if err != nil {
			return err
		}
		if !found {
			return ErrPassNoSubscription
		}
		stopCtx, stopCancel := context.WithTimeout(context.WithoutCancel(ctx), planStopCap)
		defer stopCancel()
		return s.stopPass(stopCtx, sub.AccountID, subID, false, stillStoppedCheck(ps, sub.AccountID, billing.RenewalLockPlanPass))
	}
	st, err := s.stripeClient.SetSubscriptionCancelAtPeriodEnd(ctx, subID, cancel)
	if err != nil {
		return fmt.Errorf("%w: set pass cancel_at_period_end: %v", ErrStripeUpstream, err)
	}
	return s.syncPassSubscription(ctx, ps, st)
}

// syncPassSubscription mirrors a Pass Stripe subscription into the ledger.
func (s *Service) syncPassSubscription(ctx context.Context, ps PassCardStore, st stripeSubscription) error {
	releasedFPs, err := ps.SetPassSubscriptionStatus(ctx, st.ID, st.Status, st.CancelAtPeriodEnd, stripeSecToMs(st.CurrentPeriodStart), stripeSecToMs(st.CurrentPeriodEnd), st.canceledAtMs(), s.now().UTC())
	if err != nil {
		return err
	}
	activeListID := ps.PassPlanConfig().Radar.ActiveCardListID
	for _, fp := range releasedFPs {
		if fp != "" {
			s.removePassCardFromActiveRadarAsync(activeListID, fp)
		}
	}
	return nil
}

// RevokePassAtStripe revokes a Pass subscription in the ledger, ALWAYS cancels
// the Stripe subscription immediately, optionally refunds refundCents, and
// optionally adds the card fingerprint to banned_card_list_id.
func (s *Service) RevokePassAtStripe(ctx context.Context, in billing.PassRevokeInput) (billing.PassRevokeResult, bool, bool, error) {
	ps, _, ok := s.passCard()
	if !ok {
		return billing.PassRevokeResult{}, false, false, ErrPassCardUnavailable
	}
	res, err := ps.RevokePassSubscription(ctx, in, s.now().UTC())
	if err != nil {
		return billing.PassRevokeResult{}, false, false, err
	}
	var stripeCanceled, refunded bool
	if res.SubscriptionID != "" {
		if _, cErr := s.stripeClient.CancelSubscriptionNow(ctx, res.SubscriptionID); cErr != nil {
			var apiErr *stripeAPIError
			if !errors.As(cErr, &apiErr) || apiErr.HTTPStatus != http.StatusNotFound {
				return res, false, false, fmt.Errorf("%w: cancel pass subscription now: %v", ErrStripeUpstream, cErr)
			}
		} else {
			stripeCanceled = true
		}
		_ = s.voidOpenUnlimitedInvoices(ctx, res.SubscriptionID)
	}
	if in.RefundCents > 0 && res.SubscriptionID != "" {
		pi, piErr := ps.LookupPassInvoicePaymentIntent(ctx, res.SubscriptionID)
		if piErr != nil {
			return res, stripeCanceled, false, piErr
		}
		if pi != "" {
			idem := "pass-revoke-refund:" + res.SubscriptionID
			if in.IdempotencyKey != "" {
				idem = "pass-revoke-refund:" + res.SubscriptionID + ":" + in.IdempotencyKey
			}
			if rErr := s.stripeClient.RefundPaymentIntentAmount(ctx, pi, in.RefundCents, stripePassProduct, in.Reason, idem); rErr != nil {
				var apiErr *stripeAPIError
				if !errors.As(rErr, &apiErr) || apiErr.Code != "charge_already_refunded" {
					return res, stripeCanceled, false, fmt.Errorf("%w: refund pass payment: %v", ErrStripeUpstream, rErr)
				}
			}
			refunded = true
		}
	}
	radarCfg := ps.PassPlanConfig().Radar
	if res.BannedCard && res.CardFingerprint != "" {
		s.addPassCardToRadarAsync(ps, billing.PassCardStateBanned, radarCfg.BannedCardListID, res.CardFingerprint)
	} else if res.CardFingerprint != "" {
		s.removePassCardFromActiveRadarAsync(radarCfg.ActiveCardListID, res.CardFingerprint)
	}
	return res, stripeCanceled, refunded, nil
}

// asciiLowerTrim trims whitespace and lowercases ASCII bytes only, avoiding
// Unicode case-folding surprises (for example U+212A Kelvin sign -> "k").
func asciiLowerTrim(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if ch >= 'A' && ch <= 'Z' {
			ch += 'a' - 'A'
		}
		b.WriteByte(ch)
	}
	return b.String()
}

// isDisallowedPassWallet reports whether a card wallet type is blocked when
// disable_wallets is enabled. Stripe Link preserves the real underlying card
// fingerprint, whereas Apple Pay, Google Pay, and other DPAN wallets remain
// blocked.
func isDisallowedPassWallet(walletType string) bool {
	wt := asciiLowerTrim(walletType)
	return wt != "" && wt != "link"
}

// passPaymentMethodIssue checks the expanded charge's payment_method_details
// for non-card payment methods or non-card Link funding sources. Returns ""
// for card charges (including Link-wrapped card funding lfsg_000 or legacy
// fixtures that omit payment_method_details.type).
func passPaymentMethodIssue(inv stripeInvoice) string {
	var ch struct {
		PaymentMethodDetails struct {
			Type string `json:"type"`
			Card struct {
				Wallet *struct {
					Type string `json:"type"`
					Link *struct {
						FundingSourceGroup string `json:"funding_source_group"`
					} `json:"link"`
				} `json:"wallet"`
			} `json:"card"`
		} `json:"payment_method_details"`
	}
	if len(inv.Charge) == 0 || inv.Charge[0] != '{' || json.Unmarshal(inv.Charge, &ch) != nil {
		return "non_card_payment_method_blocked"
	}
	pmType := asciiLowerTrim(ch.PaymentMethodDetails.Type)
	if pmType != "" && pmType != "card" {
		return "non_card_payment_method_blocked"
	}
	if w := ch.PaymentMethodDetails.Card.Wallet; w != nil && asciiLowerTrim(w.Type) == "link" && w.Link != nil {
		fsg := asciiLowerTrim(w.Link.FundingSourceGroup)
		if fsg != "" && fsg != "lfsg_000" {
			return "non_card_link_funding_blocked"
		}
	}
	return ""
}

func iinMatchesBlockedBIN(iin string, blocked []string) bool {
	iin = strings.TrimSpace(iin)
	if iin == "" || len(blocked) == 0 {
		return false
	}
	for _, raw := range blocked {
		prefix := strings.TrimSpace(raw)
		if prefix != "" && strings.HasPrefix(iin, prefix) {
			return true
		}
	}
	return false
}

func webhookObjectHasProduct(raw json.RawMessage, product string) bool {
	if len(raw) == 0 {
		return false
	}
	var env struct {
		Metadata map[string]string `json:"metadata"`
		Sub      struct {
			Metadata map[string]string `json:"metadata"`
		} `json:"subscription_details"`
	}
	if json.Unmarshal(raw, &env) != nil {
		return false
	}
	return env.Metadata["malibu_product"] == product || env.Sub.Metadata["malibu_product"] == product
}

func passSubscriptionAccount(st stripeSubscription) (accountID, tier string, ok bool) {
	if st.Metadata["malibu_product"] != stripePassProduct {
		return "", "", false
	}
	acct := strings.TrimSpace(st.Metadata["account_id"])
	t := strings.ToLower(strings.TrimSpace(st.Metadata["pass_tier"]))
	if acct == "" || !billing.IsValidPassTier(t) {
		return "", "", false
	}
	return acct, t, true
}

func (s *Service) handlePassInvoicePaid(ctx context.Context, eventID, invoiceID string) unlimitedEventResult {
	ps, _, ok := s.passCard()
	if !ok || strings.TrimSpace(invoiceID) == "" {
		return unlimitedEventResult{}
	}
	inv, err := s.stripeClient.RetrieveInvoice(ctx, invoiceID)
	if err != nil {
		return unlimitedFail(err)
	}
	if inv.Subscription == "" {
		return unlimitedEventResult{}
	}
	st, err := s.stripeClient.RetrieveSubscription(ctx, inv.Subscription)
	if err != nil {
		return unlimitedFail(err)
	}
	accountID, tier, isPass := passSubscriptionAccount(st)
	if !isPass {
		return unlimitedEventResult{}
	}
	if !inv.Paid || inv.Status != "paid" {
		return unlimitedFail(errors.New("pass invoice not paid yet"))
	}
	card := inv.cardDetails()
	line, hasLine := inv.recurringLine()
	var periodStartMs, periodEndMs int64
	if hasLine {
		periodStartMs = stripeSecToMs(line.Period.Start)
		periodEndMs = stripeSecToMs(line.Period.End)
	} else {
		periodStartMs = stripeSecToMs(st.CurrentPeriodStart)
		periodEndMs = stripeSecToMs(st.CurrentPeriodEnd)
	}
	in := billing.PassInvoiceInput{
		InvoiceID:       inv.ID,
		SubscriptionID:  st.ID,
		AccountID:       accountID,
		CustomerID:      inv.Customer,
		Tier:            tier,
		PaymentIntentID: inv.PaymentIntent,
		AmountCents:     inv.AmountPaid,
		PeriodStartMs:   periodStartMs,
		PeriodEndMs:     periodEndMs,
		Card: billing.PassCardTelemetry{
			Fingerprint: card.Fingerprint,
			Funding:     card.Funding,
			WalletType:  card.WalletType,
			IIN:         card.IIN,
			Issuer:      card.Issuer,
			Country:     card.Country,
			Brand:       card.Brand,
		},
		InviteCodeHash: strings.TrimSpace(st.Metadata["invite_code_hash"]),
	}
	passCfg := ps.PassPlanConfig()
	radarCfg := passCfg.Radar
	pmIssue := passPaymentMethodIssue(inv)
	var rejectReason string
	switch {
	case !strings.EqualFold(inv.Currency, "usd") || inv.Lines.HasMore:
		rejectReason = "invoice_not_usable"
	case inv.chargeReversed():
		rejectReason = "charge_reversed"
	case pmIssue != "":
		rejectReason = pmIssue
	case radarCfg.BlockPrepaidFunding && (strings.TrimSpace(card.Funding) == "" || strings.EqualFold(card.Funding, "unknown") || strings.EqualFold(card.Funding, "prepaid")):
		rejectReason = "prepaid_card_blocked"
	case radarCfg.DisableWallets && isDisallowedPassWallet(card.WalletType):
		rejectReason = "digital_wallet_blocked"
	case len(radarCfg.BlockedBINs) > 0 && strings.TrimSpace(card.IIN) == "":
		rejectReason = "missing_iin"
	case iinMatchesBlockedBIN(card.IIN, radarCfg.BlockedBINs):
		rejectReason = "blocked_bin"
	}
	now := s.now().UTC()
	if rejectReason != "" {
		return s.rejectPassInvoice(ctx, ps, eventID, rejectReason, in, st, !inv.chargeReversed(), true)
	}
	if err := s.noteSubscriptionCard(ctx, in.AccountID, in.Card.Fingerprint); err != nil {
		return unlimitedFail(err)
	}
	v, _ := s.passStopLocks.LoadOrStore(accountID, &sync.Mutex{})
	mu := v.(*sync.Mutex)
	mu.Lock()
	var (
		granted, replay bool
		mintErr         error
	)
	func() {
		defer mu.Unlock()
		stopped, rErr := ps.PlanStopped(ctx, accountID, billing.RenewalLockPlanPass, st.ID)
		if rErr != nil {
			mintErr = rErr
			return
		}
		if stopped {
			// Re-read Stripe under the account stop lock so a payment racing a stop
			// that canceled the subscription before updating the ledger is refunded
			// rather than granted and immediately wiped to canceled.
			fresh, fErr := s.stripeClient.RetrieveSubscription(ctx, inv.Subscription)
			if fErr != nil {
				s.cfg.Logger.Warn().Err(fErr).Str("event_id", eventID).Str("subscription_id", inv.Subscription).Msg("pass webhook: re-retrieve subscription failed")
				mintErr = fmt.Errorf("%w: retrieve pass subscription: %w", ErrStripeUpstream, fErr)
				return
			}
			st = fresh
			if !stripeSubscriptionLive(st.Status) && in.PeriodEndMs > 0 && st.canceledAtMs() > 0 && st.canceledAtMs() < in.PeriodEndMs {
				in.SubEndedBeforePeriodEnd = true
			}
		}
		granted, replay, mintErr = ps.CheckAndMintPassInvoice(ctx, in, now)
	}()
	err = mintErr
	if err != nil {
		_, _, refused := billing.PlanRefusal(err)
		if refused || errors.Is(err, billing.ErrPassCardMissing) || errors.Is(err, billing.ErrPassCardInUse) ||
			errors.Is(err, billing.ErrPassSoldOut) || errors.Is(err, billing.ErrPassInvoiceAmount) ||
			errors.Is(err, billing.ErrPassInviteInvalid) || errors.Is(err, billing.ErrPassAlreadyActive) ||
			errors.Is(err, billing.ErrPassSubscriptionExpired) || errors.Is(err, billing.ErrPlanInvalidInput) {
			return s.rejectPassInvoice(ctx, ps, eventID, err.Error(), in, st, !inv.chargeReversed(), !refused && !errors.Is(err, billing.ErrPassSoldOut))
		}
		return unlimitedFail(err)
	}
	if replay && !granted {
		// Retry idempotent refund/cancel in case an earlier delivery failed transiently.
		return s.rejectPassInvoice(ctx, ps, eventID, "replay_rejected", in, st, !inv.chargeReversed(), false)
	}
	if granted && !replay && card.Fingerprint != "" {
		// Immediately sync the active card fingerprint to Radar; periodic tick acts as fallback.
		s.addPassCardToRadarAsync(ps, billing.PassCardStateActive, radarCfg.ActiveCardListID, card.Fingerprint)
	}
	return unlimitedEventResult{handled: true, product: stripePassProduct}
}

func (s *Service) handlePassCheckoutExpired(ctx context.Context, raw json.RawMessage) unlimitedEventResult {
	ps, _, ok := s.passCard()
	if !ok || !webhookObjectHasProduct(raw, stripePassProduct) {
		return unlimitedEventResult{}
	}
	var env struct {
		Metadata map[string]string `json:"metadata"`
	}
	if json.Unmarshal(raw, &env) != nil {
		return unlimitedEventResult{}
	}
	acct := strings.TrimSpace(env.Metadata["account_id"])
	invHash := strings.TrimSpace(env.Metadata["invite_code_hash"])
	if acct != "" && invHash != "" {
		_ = ps.ReleasePassInviteCode(ctx, invHash, acct)
	}
	return unlimitedEventResult{handled: true, product: stripePassProduct}
}

// rejectPassInvoice sends a Pass payment back and ends its subscription. strike
// counts it towards the checkout pause; a payment refused by Malibu's own
// decision (billing.PlanRefusal) does not count.
func (s *Service) rejectPassInvoice(ctx context.Context, ps PassCardStore, eventID, reason string, in billing.PassInvoiceInput, st stripeSubscription, refund, strike bool) unlimitedEventResult {
	s.cfg.Logger.Warn().Str("event_id", eventID).Str("invoice_id", in.InvoiceID).Str("subscription_id", st.ID).Str("account_id", in.AccountID).Str("reason", reason).Msg("pass webhook: invoice rejected; refunding and canceling")
	inserted, err := ps.RecordPassInvoiceRejected(ctx, in, s.now().UTC())
	if err != nil {
		return unlimitedFail(err)
	}
	if in.InviteCodeHash != "" {
		_ = ps.ReleasePassInviteCode(ctx, in.InviteCodeHash, in.AccountID)
	}
	// Record post-charge rejection strike at most once per rejected invoice so
	// Stripe webhook redeliveries never falsely trip the checkout pause.
	if inserted && strike {
		_ = ps.RecordPassRejectionStrike(ctx, in.AccountID, s.now().UTC())
	}
	if refund && in.PaymentIntentID != "" && in.AmountCents > 0 {
		if err := s.stripeClient.RefundPaymentIntent(ctx, in.PaymentIntentID, stripePassProduct, "pass_rejected", "pass-refund:"+in.InvoiceID); err != nil {
			var apiErr *stripeAPIError
			if !errors.As(err, &apiErr) || apiErr.Code != "charge_already_refunded" {
				return unlimitedFail(err)
			}
		}
	}
	if stripeSubscriptionLive(st.Status) {
		if _, err := s.stripeClient.CancelSubscriptionNow(ctx, st.ID); err != nil {
			var apiErr *stripeAPIError
			if !errors.As(err, &apiErr) || apiErr.HTTPStatus != http.StatusNotFound {
				return unlimitedFail(err)
			}
		}
		_ = s.voidOpenUnlimitedInvoices(ctx, st.ID)
	}
	return unlimitedEventResult{handled: true, product: stripePassProduct}
}

func (s *Service) handlePassSubscriptionEvent(ctx context.Context, eventID, subID string) unlimitedEventResult {
	ps, _, ok := s.passCard()
	if !ok || strings.TrimSpace(subID) == "" {
		return unlimitedEventResult{}
	}
	st, err := s.stripeClient.RetrieveSubscription(ctx, subID)
	if err != nil {
		return unlimitedFail(err)
	}
	accountID, _, isPass := passSubscriptionAccount(st)
	if !isPass {
		return unlimitedEventResult{}
	}
	// If the subscription is revoked in the ledger but still live at Stripe, force cancel.
	alreadyRevoked := false
	if row, found, lErr := ps.GetPassSubscriptionByID(ctx, st.ID); lErr != nil {
		return unlimitedFail(lErr)
	} else if found && row.AccountID != accountID {
		return unlimitedFail(billing.ErrStripeCustomerMismatch)
	} else if found && row.Status == "revoked" {
		alreadyRevoked = true
		if stripeSubscriptionLive(st.Status) {
			if _, cErr := s.stripeClient.CancelSubscriptionNow(ctx, st.ID); cErr != nil {
				var apiErr *stripeAPIError
				if !errors.As(cErr, &apiErr) || apiErr.HTTPStatus != http.StatusNotFound {
					return unlimitedFail(cErr)
				}
			}
			st.Status = "canceled"
		}
	}
	v, _ := s.passStopLocks.LoadOrStore(accountID, &sync.Mutex{})
	mu := v.(*sync.Mutex)
	mu.Lock()
	var releasedFPs []string
	var syncErr error
	func() {
		defer mu.Unlock()
		if !alreadyRevoked {
			// Again: a payment may have succeeded, or a stop ended it, during the wait.
			if st, syncErr = s.stripeClient.RetrieveSubscription(ctx, subID); syncErr != nil {
				return
			}
			if acct, _, ok := passSubscriptionAccount(st); st.ID != subID || !ok || acct != accountID {
				syncErr = billing.ErrStripeCustomerMismatch
				return
			}
			if st, syncErr = s.reapplyRenewalLock(ctx, ps, st, accountID, billing.RenewalLockPlanPass); syncErr != nil {
				return
			}
		}
		releasedFPs, syncErr = ps.SetPassSubscriptionStatus(ctx, st.ID, st.Status, st.CancelAtPeriodEnd, stripeSecToMs(st.CurrentPeriodStart), stripeSecToMs(st.CurrentPeriodEnd), st.canceledAtMs(), s.now().UTC())
	}()
	if syncErr != nil {
		return unlimitedFail(syncErr)
	}
	// Cleanly canceled/expired in good standing: remove all released cards from
	// active Radar list ONLY (never banned list).
	activeListID := ps.PassPlanConfig().Radar.ActiveCardListID
	for _, fp := range releasedFPs {
		if fp != "" {
			s.removePassCardFromActiveRadarAsync(activeListID, fp)
		}
	}
	// As for Unlimited: no service follows an ended subscription, so its open
	// invoices are voided however it ended. A failure worth retrying makes
	// Stripe deliver the event again.
	if !stripeSubscriptionLive(st.Status) {
		if err := s.voidOpenUnlimitedInvoices(ctx, st.ID); err != nil {
			s.cfg.Logger.Warn().Err(err).Str("event_id", eventID).Str("subscription_id", st.ID).Msg("pass webhook: void open invoices of ended subscription failed")
			return unlimitedFail(err)
		}
	}
	return unlimitedEventResult{handled: true, product: stripePassProduct}
}

func (s *Service) handlePassRefundOrDispute(ctx context.Context, eventID, eventType, pi, disputeID string) unlimitedEventResult {
	ps, _, ok := s.passCard()
	if !ok {
		return unlimitedEventResult{}
	}
	acctID, subID, granted, found, err := ps.LookupPassInvoiceByPaymentIntent(ctx, pi)
	if err != nil {
		return unlimitedFail(err)
	}
	if !found {
		return unlimitedEventResult{}
	}
	// A refund of a payment that never granted access (e.g., a rejected late
	// payment) must not revoke a canceled subscription or overwrite its status.
	if disputeID == "" && !granted {
		return unlimitedEventResult{handled: true, product: stripePassProduct}
	}
	reason := "stripe_refund"
	banCard := false
	if disputeID != "" {
		reason = "stripe_dispute"
		banCard = true
	}
	res, revErr := ps.RevokePassSubscription(ctx, billing.PassRevokeInput{
		AccountID:      acctID,
		SubscriptionID: subID,
		Reason:         reason,
		Actor:          billing.UnlimitedRevokeActorStripeWebhook,
		BanCard:        banCard,
		IdempotencyKey: "stripe:" + eventID,
	}, s.now().UTC())
	if revErr != nil && !errors.Is(revErr, billing.ErrPassNotFound) {
		return unlimitedFail(revErr)
	}
	if disputeID != "" {
		custID := ""
		if sub, sFound, _ := ps.GetPassSubscriptionByID(ctx, subID); sFound {
			custID = sub.StripeCustomerID
		}
		if fErr := ps.FreezeAccountOnPassDispute(ctx, acctID, custID); fErr != nil {
			return unlimitedFail(fErr)
		}
	}
	if subID != "" {
		if _, cErr := s.stripeClient.CancelSubscriptionNow(ctx, subID); cErr != nil {
			var apiErr *stripeAPIError
			if !errors.As(cErr, &apiErr) || apiErr.HTTPStatus != http.StatusNotFound {
				return unlimitedFail(cErr)
			}
		}
		_ = s.voidOpenUnlimitedInvoices(ctx, subID)
	}
	radarCfg := ps.PassPlanConfig().Radar
	if banCard && res.CardFingerprint != "" {
		s.addPassCardToRadarAsync(ps, billing.PassCardStateBanned, radarCfg.BannedCardListID, res.CardFingerprint)
	} else if res.CardFingerprint != "" {
		s.removePassCardFromActiveRadarAsync(radarCfg.ActiveCardListID, res.CardFingerprint)
	}
	return unlimitedEventResult{handled: true, product: stripePassProduct, accountID: acctID, revokeFreeTier: disputeID != "", recheckFreeTier: disputeID == ""}
}

func (s *Service) addPassCardToRadarAsync(ps PassCardStore, state, listID, fp string) {
	listID = strings.TrimSpace(listID)
	fp = strings.TrimSpace(fp)
	if listID == "" || fp == "" || s.stripeClient == nil {
		return
	}
	s.background.Add(1)
	go func() {
		defer s.background.Done()
		ctx, cancel := context.WithTimeout(context.Background(), passRadarCallCap)
		defer cancel()
		if err := s.stripeClient.AddRadarListItem(ctx, listID, fp); err != nil {
			s.cfg.Logger.Warn().Err(err).Str("state", state).Msg("pass radar: immediate add failed; reconciliation tick will retry")
			return
		}
		if err := ps.MarkPassCardRadarListed(ctx, state, fp); err != nil {
			s.cfg.Logger.Warn().Err(err).Str("state", state).Msg("pass radar: mark listed failed")
		}
	}()
}

func (s *Service) removePassCardFromActiveRadarAsync(activeListID, fp string) {
	activeListID = strings.TrimSpace(activeListID)
	fp = strings.TrimSpace(fp)
	if activeListID == "" || fp == "" || s.stripeClient == nil {
		return
	}
	s.background.Add(1)
	go func() {
		defer s.background.Done()
		ctx, cancel := context.WithTimeout(context.Background(), passRadarCallCap)
		defer cancel()
		if err := s.stripeClient.RemoveRadarListItem(ctx, activeListID, fp); err != nil {
			s.cfg.Logger.Warn().Err(err).Msg("pass radar: remove active card failed")
		}
	}()
}

// startPassCardRadarSync runs periodic reconciliation fallback for unlisted
// active and banned Pass card fingerprints.
func (s *Service) startPassCardRadarSync(ctx context.Context) {
	ps, _, ok := s.passCard()
	if !ok || !s.passRadarSync.TryLock() {
		return
	}
	radarCfg := ps.PassPlanConfig().Radar
	if strings.TrimSpace(radarCfg.ActiveCardListID) == "" && strings.TrimSpace(radarCfg.BannedCardListID) == "" {
		s.passRadarSync.Unlock()
		return
	}
	s.background.Add(1)
	go func() {
		defer s.background.Done()
		defer s.passRadarSync.Unlock()
		for _, item := range []struct {
			state  string
			listID string
		}{
			{billing.PassCardStateActive, strings.TrimSpace(radarCfg.ActiveCardListID)},
			{billing.PassCardStateBanned, strings.TrimSpace(radarCfg.BannedCardListID)},
		} {
			if item.listID == "" {
				continue
			}
			cards, err := ps.UnlistedPassCards(ctx, item.state, passRadarBatchSize)
			if err != nil {
				s.cfg.Logger.Warn().Err(err).Str("state", item.state).Msg("pass radar: unlisted card lookup failed")
				continue
			}
			for _, fp := range cards {
				callCtx, cancel := context.WithTimeout(ctx, passRadarCallCap)
				addErr := s.stripeClient.AddRadarListItem(callCtx, item.listID, fp)
				if addErr != nil {
					cancel()
					if radarItemRefused(addErr) {
						s.cfg.Logger.Warn().Err(addErr).Str("state", item.state).Msg("pass radar: stripe refused card fingerprint; skipping")
						continue
					}
					break
				}
				_ = ps.MarkPassCardRadarListed(callCtx, item.state, fp)
				cancel()
			}
		}
	}()
}
