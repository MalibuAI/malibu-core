package prepaid

import (
	"context"
	"strings"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/billing"
	"github.com/augstar/macprovider-coordinator/internal/conversions"
)

var _ conversions.OutboxStore = (*billing.Store)(nil)
var _ AdConversionStore = (*billing.Store)(nil)

// AdConversionStore is optionally implemented by billing.Store to persist
// checkout attribution and enqueue server-side ad conversions.
type AdConversionStore interface {
	SaveAdCheckoutAttribution(ctx context.Context, rec billing.AdCheckoutAttribution, now time.Time) error
	BindAdAttributionSubscription(ctx context.Context, accountID, checkoutSessionID, stripeSubscriptionID string, now time.Time) error
	LookupAdAttributionForConversion(ctx context.Context, stripeSubscriptionID, accountID string, now time.Time) (billing.AdCheckoutAttribution, bool, error)
	IsFirstPaidPostTrialInvoice(ctx context.Context, stripeSubscriptionID, stripeInvoiceID string) (bool, error)
	EnqueueAdConversionEvents(ctx context.Context, events []billing.AdConversionEvent, now time.Time) (int, error)
	CancelAdConversionsBySubscription(ctx context.Context, stripeSubscriptionID, reason string, now time.Time) (int64, error)
}

func (s *Service) adConversionStore() (AdConversionStore, bool) {
	st, ok := s.store.(AdConversionStore)
	return st, ok
}

// saveUnlimitedCheckoutAttribution always writes a session row (defaulting
// marketing_consent=0 when req.Attribution is nil) so a later unconsented
// checkout can never inherit consent from an older abandoned checkout row.
func (s *Service) saveUnlimitedCheckoutAttribution(ctx context.Context, req UnlimitedCheckoutRequest, sessionID string) {
	store, ok := s.adConversionStore()
	if !ok || strings.TrimSpace(sessionID) == "" {
		return
	}
	var rec billing.AdCheckoutAttribution
	if req.Attribution != nil {
		rec = *req.Attribution
	}
	rec.CheckoutSessionID = sessionID
	rec.AccountID = req.AccountID
	if rec.MarketingConsent {
		rec.EmailSHA256 = billing.NormalizeAndHashEmail(req.BuyerEmail)
	} else {
		rec.EmailSHA256 = ""
	}
	if err := store.SaveAdCheckoutAttribution(ctx, rec, s.now().UTC()); err != nil {
		s.cfg.Logger.Warn().Err(err).Str("account_id", req.AccountID).Str("session_id", sessionID).Msg("unlimited checkout: save ad attribution failed")
	}
}

func (s *Service) bindUnlimitedAttributionSubscription(ctx context.Context, accountID, checkoutSessionID, subID string) error {
	store, ok := s.adConversionStore()
	if !ok || accountID == "" || checkoutSessionID == "" || subID == "" {
		return nil
	}
	if err := store.BindAdAttributionSubscription(ctx, accountID, checkoutSessionID, subID, s.now().UTC()); err != nil {
		s.cfg.Logger.Warn().Err(err).Str("account_id", accountID).Str("session_id", checkoutSessionID).Str("subscription_id", subID).Msg("unlimited webhook: bind ad attribution subscription failed")
		return err
	}
	return nil
}

func (s *Service) cancelUnlimitedSubscriptionConversions(ctx context.Context, subID, reason string) error {
	store, ok := s.adConversionStore()
	if !ok || strings.TrimSpace(subID) == "" {
		return nil
	}
	if _, err := store.CancelAdConversionsBySubscription(ctx, subID, reason, s.now().UTC()); err != nil {
		s.cfg.Logger.Warn().Err(err).Str("subscription_id", subID).Msg("unlimited webhook: cancel unsent ad conversions failed")
		return err
	}
	return nil
}

// enqueueUnlimitedPaidConversions queues consent-gated server-side conversions
// for paid Unlimited invoices. Malibu Unlimited trials charge $1.00
// (billing.UnlimitedTrialFeeCents), so AmountPaid > 0 covers both trials and
// paid renewals; seat-upgrade prorations (subscription_update) are skipped.
func (s *Service) enqueueUnlimitedPaidConversions(ctx context.Context, inv stripeInvoice, st stripeSubscription, accountID string, now time.Time) error {
	if !s.cfg.Conversions.AnyEnabled() || inv.AmountPaid <= 0 {
		return nil
	}
	// Explicit allowlist: only initial subscriptions and recurring cycles
	// emit conversions (skip seat prorations, manual invoices, or empty).
	if inv.BillingReason != "subscription_create" && inv.BillingReason != "subscription_cycle" {
		return nil
	}
	store, ok := s.adConversionStore()
	if !ok {
		return nil
	}
	attr, found, err := store.LookupAdAttributionForConversion(ctx, st.ID, accountID, now)
	if err != nil {
		s.cfg.Logger.Warn().Err(err).Str("account_id", accountID).Str("invoice_id", inv.ID).Msg("unlimited webhook: ad attribution lookup failed")
		return err
	}
	// Require an exact subscription-bound row. If invoice.paid arrives before
	// checkout.session.completed binds the session, return nil and let
	// checkout.session.completed backfill the granted latest invoice after
	// binding (preventing cross-session consent bleed and duplicate event keys).
	if !found || !attr.MarketingConsent || attr.StripeSubscriptionID != st.ID {
		return nil
	}

	isInitialCreate := inv.BillingReason == "subscription_create"
	mode := strings.ToLower(strings.TrimSpace(st.Metadata["mode"]))
	eventName := conversions.EventPaid
	contentID := "unlimited_monthly"
	if mode == billing.UnlimitedModeAnnual {
		contentID = "unlimited_annual"
	}
	if isInitialCreate && mode == billing.UnlimitedModeTrial {
		eventName = conversions.EventTrialStarted
		contentID = "unlimited_trial"
	}
	// attr is guaranteed bound to st.ID, so initial subscription creation uses
	// checkout_session_id to match browser GTM event_id deduplication.
	eventID := inv.ID
	if isInitialCreate && strings.TrimSpace(attr.CheckoutSessionID) != "" {
		eventID = strings.TrimSpace(attr.CheckoutSessionID)
	}
	currency := strings.ToUpper(strings.TrimSpace(inv.Currency))
	if currency == "" {
		currency = "USD"
	}
	eventTime := inv.paidAtTime(now)
	in := conversions.ConversionInput{
		EventName:   eventName,
		EventID:     eventID,
		EventTime:   eventTime,
		AmountCents: inv.AmountPaid,
		Currency:    currency,
		ContentID:   contentID,
		ClientIP:    attr.ClientIP,
		Attribution: attr,
	}

	var rows []billing.AdConversionEvent
	if s.cfg.Conversions.MetaEnabled() {
		body, err := conversions.BuildMetaPayload(in, s.cfg.Conversions.MetaTestEventCode)
		if err != nil {
			s.cfg.Logger.Warn().Err(err).Str("invoice_id", inv.ID).Msg("unlimited webhook: meta payload marshal failed")
		} else {
			rows = append(rows, billing.AdConversionEvent{
				EventKey:             conversions.ProviderMeta + ":" + eventID,
				Provider:             conversions.ProviderMeta,
				EventName:            eventName,
				EventID:              eventID,
				AccountID:            accountID,
				StripeSubscriptionID: st.ID,
				StripeInvoiceID:      inv.ID,
				CheckoutSessionID:    attr.CheckoutSessionID,
				AmountCents:          inv.AmountPaid,
				Currency:             currency,
				EventTimeSec:         eventTime.Unix(),
				PayloadJSON:          string(body),
			})
		}
	}
	if s.cfg.Conversions.RedditEnabled() {
		body, err := conversions.BuildRedditPayload(in, s.cfg.Conversions.RedditTestMode)
		if err != nil {
			s.cfg.Logger.Warn().Err(err).Str("invoice_id", inv.ID).Msg("unlimited webhook: reddit payload marshal failed")
		} else {
			rows = append(rows, billing.AdConversionEvent{
				EventKey:             conversions.ProviderReddit + ":" + eventID,
				Provider:             conversions.ProviderReddit,
				EventName:            eventName,
				EventID:              eventID,
				AccountID:            accountID,
				StripeSubscriptionID: st.ID,
				StripeInvoiceID:      inv.ID,
				CheckoutSessionID:    attr.CheckoutSessionID,
				AmountCents:          inv.AmountPaid,
				Currency:             currency,
				EventTimeSec:         eventTime.Unix(),
				PayloadJSON:          string(body),
			})
		}
	}
	hasGoogleClickID := attr.GCLID != "" || attr.WBRAID != "" || attr.GBRAID != ""
	if s.cfg.Conversions.GoogleEnabled() && hasGoogleClickID {
		isPostTrialRenewal := inv.BillingReason == "subscription_cycle" && mode == billing.UnlimitedModeTrial
		var googleActionID, googleEventKey string
		switch {
		case eventName == conversions.EventTrialStarted:
			if id := strings.TrimSpace(s.cfg.Conversions.GoogleTrialActionID); id != "" {
				googleActionID = id
				googleEventKey = conversions.ProviderGoogle + ":" + eventID
			}
		case isPostTrialRenewal && strings.TrimSpace(s.cfg.Conversions.GooglePaidAfterTrialActionID) != "":
			// Fail closed and guard against an out-of-order Month-2+ renewal
			// arriving before Day-2 and claiming the per-subscription post-trial key.
			// Bounds are overflow-safe and asymmetric (-1h skew .. +7d after trial_end).
			line, ok := inv.recurringLine()
			if !ok || st.TrialEnd <= 0 || line.Period.Start <= 0 {
				s.cfg.Logger.Warn().Str("account_id", accountID).Str("invoice_id", inv.ID).Str("subscription_id", st.ID).Msg("unlimited webhook: skipping post-trial google conversion without recurring line or trial_end")
				break
			}
			if line.Period.Start < st.TrialEnd-3600 || line.Period.Start > st.TrialEnd+7*24*3600 {
				s.cfg.Logger.Info().Str("account_id", accountID).Str("invoice_id", inv.ID).Str("subscription_id", st.ID).Int64("period_start", line.Period.Start).Int64("trial_end", st.TrialEnd).Msg("unlimited webhook: skipping non-initial post-trial renewal cycle for google conversion")
				break
			}
			isFirst, err := store.IsFirstPaidPostTrialInvoice(ctx, st.ID, inv.ID)
			if err != nil {
				s.cfg.Logger.Warn().Err(err).Str("account_id", accountID).Str("invoice_id", inv.ID).Msg("unlimited webhook: first post-trial invoice check failed")
				return err
			}
			if isFirst {
				googleActionID = strings.TrimSpace(s.cfg.Conversions.GooglePaidAfterTrialActionID)
				googleEventKey = conversions.ProviderGoogle + ":paid_after_trial:" + st.ID
			}
		default:
			if id := strings.TrimSpace(s.cfg.Conversions.GooglePaidActionID); id != "" {
				googleActionID = id
				googleEventKey = conversions.ProviderGoogle + ":" + eventID
			}
		}
		if googleActionID != "" {
			gIn := in
			gIn.ActionID = googleActionID
			body, err := conversions.BuildGooglePayload(
				s.cfg.Conversions.GoogleCustomerID,
				s.cfg.Conversions.GoogleLoginCustomerID,
				gIn,
			)
			if err != nil {
				s.cfg.Logger.Warn().Err(err).Str("invoice_id", inv.ID).Msg("unlimited webhook: google payload marshal failed")
			} else {
				rows = append(rows, billing.AdConversionEvent{
					EventKey:             googleEventKey,
					Provider:             conversions.ProviderGoogle,
					EventName:            eventName,
					EventID:              eventID,
					AccountID:            accountID,
					StripeSubscriptionID: st.ID,
					StripeInvoiceID:      inv.ID,
					CheckoutSessionID:    attr.CheckoutSessionID,
					AmountCents:          inv.AmountPaid,
					Currency:             currency,
					EventTimeSec:         eventTime.Unix(),
					PayloadJSON:          string(body),
				})
			}
		}
	}
	if len(rows) == 0 {
		return nil
	}
	if _, err := store.EnqueueAdConversionEvents(ctx, rows, now); err != nil {
		s.cfg.Logger.Warn().Err(err).Str("account_id", accountID).Str("invoice_id", inv.ID).Msg("unlimited webhook: enqueue ad conversions failed")
		return err
	}
	return nil
}
