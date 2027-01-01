package prepaid

import (
	"context"
	"time"
)

const bannedCardCleanupTimeout = 10 * time.Second

// syncBannedCards keeps the cards of active bans on a Radar value list, where a
// Radar rule set up in Stripe can block subscription payments with them before
// they are charged. Without a list such a payment is charged and refunded. Cards
// that no longer count (or are on a rotated old list) leave the list they are
// on first, also when listID is unset.
func (s *Service) syncBannedCards(ctx context.Context, ls renewalLockStore, listID string) {
	if s.stripeClient == nil {
		return
	}
	// Unlist first so list rotation moves active cards off the old list before
	// listing them on the new one, with independent timeouts for each phase.
	lists, err := ls.BannedCardLists(ctx)
	if err != nil {
		if ctx.Err() == nil {
			s.cfg.Logger.Warn().Err(err).Msg("banned card lists not read; retrying later")
		}
	} else {
		unlistCtx, cancelUnlist := context.WithTimeout(ctx, trialCardPassCap)
		refusedBefore := s.now().Add(-trialCardRefusedWait)
		for _, list := range lists {
			cards, uErr := ls.ReleasedCardsToUnlist(ctx, list, listID, refusedBefore, trialCardBatchSize)
			if uErr != nil {
				if ctx.Err() == nil {
					s.cfg.Logger.Warn().Err(uErr).Msg("banned cards not unlisted; retrying later")
				}
				continue
			}
			for _, fp := range cards {
				if uErr = s.stripeClient.RemoveRadarListItem(unlistCtx, list, fp); uErr != nil {
					if radarItemRefused(uErr) {
						s.cfg.Logger.Warn().Err(uErr).Msg("stripe refused to unlist a banned card; retrying in a day")
						if rErr := ls.MarkBannedCardRemoveRefused(ctx, list, fp, s.now()); rErr != nil {
							s.cfg.Logger.Warn().Err(rErr).Msg("banned card unlist deferral not saved")
							break
						}
						continue
					}
					if ctx.Err() == nil {
						s.cfg.Logger.Warn().Err(uErr).Msg("banned cards not unlisted; retrying later")
					}
					break
				}
				if fErr := ls.ForgetReleasedCard(ctx, list, fp); fErr != nil {
					if ctx.Err() == nil {
						s.cfg.Logger.Warn().Err(fErr).Msg("banned card removal not saved; retrying later")
					}
					break
				}
			}
		}
		cancelUnlist()
	}

	if listID == "" {
		return
	}
	cards, err := ls.BannedCardsToList(ctx, listID, s.now().Add(-trialCardRefusedWait), trialCardBatchSize)
	if err != nil {
		if ctx.Err() == nil {
			s.cfg.Logger.Warn().Err(err).Msg("banned cards not listed; retrying later")
		}
		return
	}
	listCtx, cancelList := context.WithTimeout(ctx, trialCardPassCap)
	defer cancelList()
	for _, fp := range cards {
		claimed, cErr := ls.ClaimBannedCardToList(ctx, listID, fp)
		if cErr != nil {
			if ctx.Err() == nil {
				s.cfg.Logger.Warn().Err(cErr).Msg("banned card claim not saved; retrying later")
			}
			break
		}
		if !claimed {
			continue
		}
		if lErr := s.stripeClient.AddRadarListItem(listCtx, listID, fp); lErr != nil {
			if radarItemRefused(lErr) {
				s.cfg.Logger.Warn().Err(lErr).Msg("stripe refused to list a banned card; retrying in a day")
				if rErr := ls.MarkBannedCardAddRefused(ctx, listID, fp, s.now()); rErr != nil {
					s.cfg.Logger.Warn().Err(rErr).Msg("banned card list deferral not saved")
					break
				}
				continue
			}
			stillActive, rErr := ls.ReleaseBannedCardClaim(ctx, listID, fp)
			if rErr == nil && !stillActive {
				// Best-effort cleanup in case the failed POST landed in Stripe;
				// inactive rows keep listID until removal succeeds so later
				// passes retry if this call fails.
				rmCtx, rmCancel := context.WithTimeout(context.WithoutCancel(ctx), bannedCardCleanupTimeout)
				if rmErr := s.stripeClient.RemoveRadarListItem(rmCtx, listID, fp); rmErr != nil {
					s.cfg.Logger.Warn().Err(rmErr).Str("list_id", listID).Msg("banned card cleanup remove failed")
				} else if fErr := ls.ForgetReleasedCard(ctx, listID, fp); fErr != nil && ctx.Err() == nil {
					s.cfg.Logger.Warn().Err(fErr).Str("list_id", listID).Msg("banned card cleanup forget failed")
				}
				rmCancel()
			}
			if ctx.Err() == nil {
				s.cfg.Logger.Warn().Err(lErr).Msg("banned cards not listed; retrying later")
			}
			break
		}
	}
}
