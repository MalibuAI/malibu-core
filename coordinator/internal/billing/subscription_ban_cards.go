package billing

import (
	"context"
	"database/sql"
	"fmt"
)

// Cards of banned accounts on a Stripe Radar value list (SPEC-005 §2.1k item
// 11). prepaid.Service.syncBannedCards adds them to the list and takes them off.

// BannedCardsToList returns cards of active bans that are not on Radar list
// listID yet; none while matching is off.
func (s *Store) BannedCardsToList(ctx context.Context, listID string, limit int) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT DISTINCT s.value FROM subscription_ban_signals s JOIN subscription_bans b ON b.id = s.ban_id
 WHERE s.kind = 'card' AND s.radar_list_id <> ? AND b.released_at_utc = '' AND `+banMatchingOnSQL+` LIMIT ?`, listID, limit)
	if err != nil {
		return nil, fmt.Errorf("subscription ban: cards to list: %w", err)
	}
	return scanStrings(rows)
}

// MarkBannedCardListed records that the card is on Radar list listID.
func (s *Store) MarkBannedCardListed(ctx context.Context, listID, fingerprint string) error {
	return s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		return txExec(ctx, conn, "mark banned card listed", `UPDATE subscription_ban_signals SET radar_list_id = ? WHERE kind = 'card' AND value = ?`, listID, fingerprint)
	})
}

// BannedCardLists returns the Radar lists that hold a card of a ban.
func (s *Store) BannedCardLists(ctx context.Context) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT radar_list_id FROM subscription_ban_signals WHERE radar_list_id <> ''`)
	if err != nil {
		return nil, fmt.Errorf("subscription ban: card lists: %w", err)
	}
	return scanStrings(rows)
}

// ReleasedCardsToUnlist returns listed cards that no active ban has any more,
// and every listed card while matching is off.
func (s *Store) ReleasedCardsToUnlist(ctx context.Context, listID string, limit int) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT DISTINCT s.value FROM subscription_ban_signals s
 WHERE s.kind = 'card' AND s.radar_list_id = ? AND NOT (`+banMatchingOnSQL+` AND EXISTS (
    SELECT 1 FROM subscription_ban_signals o JOIN subscription_bans b ON b.id = o.ban_id
     WHERE o.kind = 'card' AND o.value = s.value AND b.released_at_utc = '')) LIMIT ?`, listID, limit)
	if err != nil {
		return nil, fmt.Errorf("subscription ban: cards to unlist: %w", err)
	}
	return scanStrings(rows)
}

// ForgetReleasedCard drops a card that ReleasedCardsToUnlist returned, once it
// is off the Radar list.
func (s *Store) ForgetReleasedCard(ctx context.Context, fingerprint string) error {
	return s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		return txExec(ctx, conn, "forget released card", `
DELETE FROM subscription_ban_signals WHERE kind = 'card' AND value = ?
   AND (EXISTS (SELECT 1 FROM subscription_bans b WHERE b.id = subscription_ban_signals.ban_id AND b.released_at_utc <> '') OR NOT `+banMatchingOnSQL+`)`, fingerprint)
	})
}
