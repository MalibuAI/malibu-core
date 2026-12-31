package prepaid

import "context"

// syncBannedCards keeps the cards of active bans on a Radar value list, where a
// Radar rule set up in Stripe can block subscription payments with them before
// they are charged. Without a list such a payment is charged and refunded. Cards
// that no longer count leave the list they are on, also when listID is unset.
func (s *Service) syncBannedCards(ctx context.Context, ls renewalLockStore, listID string) {
	callCtx, cancel := context.WithTimeout(ctx, trialCardPassCap)
	defer cancel()
	sync := func(what string, cards []string, err error, apply func(fp string) error) {
		for _, fp := range cards {
			if err = apply(fp); err != nil && !radarItemRefused(err) {
				break
			}
			if err != nil {
				s.cfg.Logger.Warn().Err(err).Msg("stripe refused a banned card")
				err = nil
			}
		}
		if err != nil && ctx.Err() == nil {
			s.cfg.Logger.Warn().Err(err).Msg("banned cards not " + what + "; retrying later")
		}
	}
	if listID != "" {
		cards, err := ls.BannedCardsToList(ctx, listID, trialCardBatchSize)
		sync("listed", cards, err, func(fp string) error {
			if err := s.stripeClient.AddRadarListItem(callCtx, listID, fp); err != nil {
				return err
			}
			return ls.MarkBannedCardListed(ctx, listID, fp)
		})
	}
	lists, err := ls.BannedCardLists(ctx)
	sync("unlisted", nil, err, nil)
	for _, list := range lists {
		cards, err := ls.ReleasedCardsToUnlist(ctx, list, trialCardBatchSize)
		sync("unlisted", cards, err, func(fp string) error {
			if err := s.stripeClient.RemoveRadarListItem(callCtx, list, fp); err != nil {
				return err
			}
			return ls.ForgetReleasedCard(ctx, fp)
		})
	}
}
