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

// Trial cards (SPEC-005 I.11). Stripe keeps its fee on a refunded payment, so
// a card that already had the $1 trial is refused before it is charged: every
// such card is copied to a Radar value list, and a Radar rule set up in Stripe
// blocks first subscription payments of under $2 with a card on it. The refund in
// handleUnlimitedInvoicePaid still covers a card the rule lets through.

const (
	trialCardBatchSize = 50
	trialCardPassCap   = 60 * time.Second
	trialCardRetryWait = 10 * time.Minute
	// trialCardRefusedWait is how long a card Stripe refused to list waits.
	trialCardRefusedWait = 24 * time.Hour
)

// AddRadarListItem puts value on a Radar value list. A value already on it
// counts as added.
func (c *stripeAPIClient) AddRadarListItem(ctx context.Context, listID, value string) error {
	form := url.Values{}
	form.Set("value_list", listID)
	form.Set("value", value)
	_, err := c.doUnlimited(ctx, http.MethodPost, "/v1/radar/value_list_items", form, "", nil)
	var apiErr *stripeAPIError
	conflict := errors.As(err, &apiErr) && apiErr.HTTPStatus == http.StatusConflict
	if err == nil || (!conflict && !radarItemRefused(err)) {
		return err
	}
	// The refusal may mean the item exists; the list itself tells. The filter
	// is a loose match, but fingerprints are random and of one length.
	q := url.Values{}
	q.Set("value_list", listID)
	q.Set("value", value)
	q.Set("limit", "100")
	var list struct {
		Data []struct {
			Value string `json:"value"`
		} `json:"data"`
	}
	if _, lErr := c.doUnlimited(ctx, http.MethodGet, "/v1/radar/value_list_items?"+q.Encode(), nil, "", &list); lErr != nil {
		// A transport error quotes the URL, which holds the value.
		var uErr *url.Error
		if errors.As(lErr, &uErr) {
			lErr = uErr.Err
		}
		return lErr
	}
	for _, it := range list.Data {
		if it.Value == value {
			return nil
		}
	}
	return err
}

// RemoveRadarListItem removes value from a Radar value list if present. A
// missing item counts as removed so callers are safely idempotent. Paginates
// through all matching pages up to a safe bound.
func (c *stripeAPIClient) RemoveRadarListItem(ctx context.Context, listID, value string) error {
	listID = strings.TrimSpace(listID)
	value = strings.TrimSpace(value)
	if listID == "" || value == "" {
		return nil
	}
	const maxPages = 50
	var toDelete []string
	startingAfter := ""
	for page := 0; page < maxPages; page++ {
		q := url.Values{}
		q.Set("value_list", listID)
		q.Set("value", value)
		q.Set("limit", "100")
		if startingAfter != "" {
			q.Set("starting_after", startingAfter)
		}
		var list struct {
			Data []struct {
				ID    string `json:"id"`
				Value string `json:"value"`
			} `json:"data"`
			HasMore bool `json:"has_more"`
		}
		if _, err := c.doUnlimited(ctx, http.MethodGet, "/v1/radar/value_list_items?"+q.Encode(), nil, "", &list); err != nil {
			var uErr *url.Error
			if errors.As(err, &uErr) {
				err = uErr.Err
			}
			return err
		}
		for _, it := range list.Data {
			if id := strings.TrimSpace(it.ID); it.Value == value && id != "" {
				toDelete = append(toDelete, id)
			}
		}
		if !list.HasMore || len(list.Data) == 0 {
			for _, id := range toDelete {
				apiErr, err := c.doUnlimited(ctx, http.MethodDelete, "/v1/radar/value_list_items/"+url.PathEscape(id), nil, "", nil)
				if apiErr != nil && apiErr.HTTPStatus == http.StatusNotFound {
					continue
				}
				if apiErr != nil {
					return apiErr
				}
				if err != nil {
					return err
				}
			}
			return nil
		}
		next := strings.TrimSpace(list.Data[len(list.Data)-1].ID)
		if next == "" || next == startingAfter {
			return errors.New("radar list pagination did not advance")
		}
		startingAfter = next
	}
	return errors.New("radar list pagination exceeded max pages")
}

// radarItemRefused reports whether Stripe refused this one item, rather than
// the key, the list, the request rate or a passing conflict.
func radarItemRefused(err error) bool {
	var apiErr *stripeAPIError
	return errors.As(err, &apiErr) && apiErr.Code != "resource_missing" && apiErr.HTTPStatus == http.StatusBadRequest
}

// startTrialCardListing runs listTrialCards beside the tick, one pass at a
// time.
func (s *Service) startTrialCardListing(ctx context.Context) {
	listID := strings.TrimSpace(s.cfg.Stripe.UnlimitedTrialCardListID)
	us, _, ok := s.unlimitedCard()
	if listID == "" || !ok || !s.trialCards.TryLock() {
		return
	}
	// The lock is held until the pass ends, so trialCardsRetryAt has one user.
	now := s.now()
	if now.Before(s.trialCardsRetryAt) {
		s.trialCards.Unlock()
		return
	}
	s.background.Add(1)
	go func() {
		defer s.background.Done()
		defer s.trialCards.Unlock()
		if !s.listTrialCards(ctx, us, listID) {
			s.trialCardsRetryAt = now.Add(trialCardRetryWait)
		}
	}()
}

// listTrialCards copies trial cards that are not on the Radar list yet to it,
// which also loads the cards from before the list was configured. It reports
// false when the pass failed; a card Stripe refuses waits on its own.
func (s *Service) listTrialCards(ctx context.Context, us UnlimitedCardStore, listID string) bool {
	cards, err := us.UnlistedUnlimitedTrialCards(ctx, listID, s.now().Add(-trialCardRefusedWait), trialCardBatchSize)
	if err != nil {
		if ctx.Err() == nil {
			s.cfg.Logger.Warn().Err(err).Msg("unlisted trial cards not read")
		}
		return false
	}
	callCtx, cancel := context.WithTimeout(ctx, trialCardPassCap)
	defer cancel()
	added, refused := 0, 0
	var lastErr error
	for _, fp := range cards {
		if err := s.stripeClient.AddRadarListItem(callCtx, listID, fp); err != nil {
			if !radarItemRefused(err) {
				lastErr = err
				break
			}
			s.cfg.Logger.Warn().Err(err).Msg("stripe refused to list a trial card; retrying in a day")
			if err := us.MarkUnlimitedTrialCardUnlistable(ctx, listID, fp, s.now()); err != nil {
				lastErr = err
				break
			}
			refused++
			continue
		}
		if err := us.MarkUnlimitedTrialCardListed(ctx, listID, fp); err != nil {
			lastErr = err
			break
		}
		added++
	}
	if ctx.Err() != nil {
		return false
	}
	if added > 0 {
		s.cfg.Logger.Info().Int("added", added).Msg("trial cards added to the stripe radar list")
	}
	if lastErr != nil {
		s.cfg.Logger.Warn().Err(lastErr).Int("refused", refused).Int("waiting", len(cards)-added-refused).Msg("trial cards not added to the stripe radar list; retrying later")
	}
	return lastErr == nil
}

// noteTrialCardRefused records a trial payment Radar blocked because its card
// already had a trial, so Console can tell the buyer. It reports false for any
// other failed charge.
func (s *Service) noteTrialCardRefused(ctx context.Context, eventID string, raw json.RawMessage, createdMs int64) (bool, error) {
	var ch struct {
		ID       string `json:"id"`
		Customer string `json:"customer"`
		Currency string `json:"currency"`
		Amount   int64  `json:"amount"`
		Outcome  struct {
			Type string `json:"type"`
		} `json:"outcome"`
		PaymentMethodDetails struct {
			Card struct {
				Fingerprint string `json:"fingerprint"`
			} `json:"card"`
		} `json:"payment_method_details"`
	}
	us, _, ok := s.unlimitedCard()
	if !ok || json.Unmarshal(raw, &ch) != nil || ch.Outcome.Type != "blocked" ||
		!strings.EqualFold(ch.Currency, "usd") || ch.Amount != billing.UnlimitedTrialFeeCents {
		return false, nil
	}
	at := s.now().UTC()
	if createdMs > 0 {
		at = time.UnixMilli(createdMs).UTC()
	}
	recorded, err := us.RecordUnlimitedTrialCardRefused(ctx, ch.Customer, ch.PaymentMethodDetails.Card.Fingerprint, ch.ID, at)
	if recorded {
		s.cfg.Logger.Info().Str("event_id", eventID).Str("charge_id", ch.ID).Msg("used trial card refused before charge")
	}
	return recorded, err
}
