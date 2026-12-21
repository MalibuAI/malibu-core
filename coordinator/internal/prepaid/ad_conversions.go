package prepaid

import (
	"context"
	"strings"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/billing"
	"github.com/augstar/macprovider-coordinator/internal/conversions"
)

// AdConversionStore is optionally implemented by billing.Store to persist
// checkout attribution and enqueue server-side ad conversions.
type AdConversionStore interface {
	SaveAdCheckoutAttribution(ctx context.Context, rec billing.AdCheckoutAttribution, now time.Time) error
	BindAdAttributionSubscription(ctx context.Context, accountID, checkoutSessionID, stripeSubscriptionID string, now time.Time) error
	LookupAdAttributionForConversion(ctx context.Context, stripeSubscriptionID, accountID string, now time.Time) (billing.AdCheckoutAttribution, bool, error)
	EnqueueAdConversionEvents(ctx context.Context, events []billing.AdConversionEvent, now time.Time) (int, error)
}

func (s *Service) adConversionStore() (AdConversionStore, bool) {
	st, ok := s.store.(AdConversionStore)
	return st, ok
}

func (s *Service) saveUnlimitedCheckoutAttribution(ctx context.Context, req UnlimitedCheckoutRequest, sessionID string) {
	store, ok := s.adConversionStore()
	if !ok || strings.TrimSpace(sessionID) == "" {
		return
	}
	if req.Attribution == nil && strings.TrimSpace(req.BuyerEmail) == "" {
		return
	}
	var rec billing.AdCheckoutAttribution
	if req.Attribution != nil {
		rec = *req.Attribution
	}
	rec.CheckoutSessionID = sessionID
	rec.AccountID = req.AccountID
	rec.EmailSHA256 = billing.NormalizeAndHashEmail(req.BuyerEmail)
	if err := store.SaveAdCheckoutAttribution(ctx, rec, s.now().UTC()); err != nil {
		s.cfg.Logger.Warn().Err(err).Str("account_id", req.AccountID).Str("session_id", sessionID).Msg("unlimited checkout: save ad attribution failed")
	}
}

func (s *Service) bindUnlimitedAttributionSubscription(ctx context.Context, accountID, subID string) {
	store, ok := s.adConversionStore()
	if !ok || accountID == "" || subID == "" {
		return
	}
	if err := store.BindAdAttributionSubscription(ctx, accountID, "", subID, s.now().UTC()); err != nil {
		s.cfg.Logger.Warn().Err(err).Str("account_id", accountID).Str("subscription_id", subID).Msg("unlimited webhook: bind ad attribution subscription failed")
	}
}

func (s *Service) enqueueUnlimitedPaidConversions(ctx context.Context, inv stripeInvoice, st stripeSubscription, accountID string, now time.Time) {
	if !s.cfg.Conversions.AnyEnabled() || inv.AmountPaid <= 0 {
		return
	}
	store, ok := s.adConversionStore()
	if !ok {
		return
	}
	attr, found, err := store.LookupAdAttributionForConversion(ctx, st.ID, accountID, now)
	if err != nil {
		s.cfg.Logger.Warn().Err(err).Str("account_id", accountID).Str("invoice_id", inv.ID).Msg("unlimited webhook: ad attribution lookup failed")
		return
	}
	if !found || !attr.MarketingConsent {
		return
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
	eventID := inv.ID
	if isInitialCreate && strings.TrimSpace(attr.CheckoutSessionID) != "" {
		eventID = strings.TrimSpace(attr.CheckoutSessionID)
	}
	currency := strings.ToUpper(strings.TrimSpace(inv.Currency))
	if currency == "" {
		currency = "USD"
	}
	in := conversions.ConversionInput{
		EventName:   eventName,
		EventID:     eventID,
		EventTime:   now.UTC(),
		AmountCents: inv.AmountPaid,
		Currency:    currency,
		ContentID:   contentID,
		Attribution: attr,
	}

	var rows []billing.AdConversionEvent
	if s.cfg.Conversions.MetaEnabled() {
		if body, err := conversions.BuildMetaPayload(in, s.cfg.Conversions.MetaTestEventCode); err == nil {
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
				EventTimeSec:         now.UTC().Unix(),
				PayloadJSON:          string(body),
			})
		}
	}
	if s.cfg.Conversions.RedditEnabled() {
		if body, err := conversions.BuildRedditPayload(in, s.cfg.Conversions.RedditTestMode); err == nil {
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
				EventTimeSec:         now.UTC().Unix(),
				PayloadJSON:          string(body),
			})
		}
	}
	hasGoogleClickID := attr.GCLID != "" || attr.WBRAID != "" || attr.GBRAID != ""
	googleActionID := s.cfg.Conversions.GoogleActionIDForEvent(eventName)
	if s.cfg.Conversions.GoogleEnabled() && hasGoogleClickID && googleActionID != "" {
		gIn := in
		gIn.ActionID = googleActionID
		if body, err := conversions.BuildGooglePayload(s.cfg.Conversions.GoogleCustomerID, gIn); err == nil {
			rows = append(rows, billing.AdConversionEvent{
				EventKey:             conversions.ProviderGoogle + ":" + eventID,
				Provider:             conversions.ProviderGoogle,
				EventName:            eventName,
				EventID:              eventID,
				AccountID:            accountID,
				StripeSubscriptionID: st.ID,
				StripeInvoiceID:      inv.ID,
				CheckoutSessionID:    attr.CheckoutSessionID,
				AmountCents:          inv.AmountPaid,
				Currency:             currency,
				EventTimeSec:         now.UTC().Unix(),
				PayloadJSON:          string(body),
			})
		}
	}
	if len(rows) == 0 {
		return
	}
	if _, err := store.EnqueueAdConversionEvents(ctx, rows, now); err != nil {
		s.cfg.Logger.Warn().Err(err).Str("account_id", accountID).Str("invoice_id", inv.ID).Msg("unlimited webhook: enqueue ad conversions failed")
	}
}
