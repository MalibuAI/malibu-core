package billing

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

// Cards of banned accounts on a Stripe Radar value list (SPEC-005 §2.1k item
// 13). prepaid.Service.syncBannedCards adds them to the list and takes them off.

// BannedCardsToList returns cards of active bans that are not on any Radar list
// yet (empty while matching is off), skipping cards Stripe refused for listID
// after refusedBefore.
func (s *Store) BannedCardsToList(ctx context.Context, listID string, refusedBefore time.Time, limit int) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT s.value FROM subscription_ban_signals s JOIN subscription_bans b ON b.id = s.ban_id
 WHERE s.kind = 'card' AND s.radar_list_id = '' AND b.released_at_utc = ''
   AND NOT (s.radar_refused_list_id = ?1 AND s.radar_refused_ms > ?2)
   AND `+banMatchingOnSQL+`
 GROUP BY s.value
 ORDER BY MIN(s.radar_refused_ms), MIN(s.created_at_utc), s.value
 LIMIT ?3`, listID, refusedBefore.UnixMilli(), limit)
	if err != nil {
		return nil, fmt.Errorf("subscription ban: cards to list: %w", err)
	}
	return scanStrings(rows)
}

// ClaimBannedCardToList marks active-ban rows for fingerprint that are not on
// any list as belonging to listID before calling Stripe, preventing concurrent
// unban or matching-off deletes from stranding the card on Radar.
func (s *Store) ClaimBannedCardToList(ctx context.Context, listID, fingerprint string) (bool, error) {
	var claimed bool
	err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		res, err := conn.ExecContext(ctx, `
UPDATE subscription_ban_signals
   SET radar_list_id = ?1, radar_refused_list_id = '', radar_refused_ms = 0
 WHERE kind = 'card' AND value = ?2 AND radar_list_id = ''
   AND EXISTS (SELECT 1 FROM subscription_bans b WHERE b.id = subscription_ban_signals.ban_id AND b.released_at_utc = '')
   AND `+banMatchingOnSQL, listID, fingerprint)
		if err != nil {
			return fmt.Errorf("claim banned card listed: %w", err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		claimed = n > 0
		return nil
	})
	return claimed, err
}

// ReleaseBannedCardClaim clears listID after a transient Stripe add failure so
// the next pass retries it, dropping rows whose ban ended or while matching is
// off. It reports whether any active ban row still tracks the card.
func (s *Store) ReleaseBannedCardClaim(ctx context.Context, listID, fingerprint string) (bool, error) {
	var active bool
	err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		if err := txExec(ctx, conn, "release banned card claim", `
UPDATE subscription_ban_signals SET radar_list_id = ''
 WHERE kind = 'card' AND value = ?1 AND radar_list_id = ?2`, fingerprint, listID); err != nil {
			return err
		}
		if err := txExec(ctx, conn, "drop inactive released claim", `
DELETE FROM subscription_ban_signals
 WHERE kind = 'card' AND value = ?1 AND radar_list_id = ''
   AND (EXISTS (SELECT 1 FROM subscription_bans b WHERE b.id = subscription_ban_signals.ban_id AND b.released_at_utc <> '') OR NOT `+banMatchingOnSQL+`)`, fingerprint); err != nil {
			return err
		}
		var err error
		active, err = hasRow(ctx, conn, "active claimed card", `
SELECT EXISTS(SELECT 1 FROM subscription_ban_signals s JOIN subscription_bans b ON b.id = s.ban_id
 WHERE s.kind = 'card' AND s.value = ?1 AND b.released_at_utc = '' AND `+banMatchingOnSQL+`)`, fingerprint)
		return err
	})
	return active, err
}

// MarkBannedCardAddRefused records that Stripe refused to add fingerprint to
// listID, clears the claim, and drops rows that are already released or unused.
func (s *Store) MarkBannedCardAddRefused(ctx context.Context, listID, fingerprint string, now time.Time) error {
	return s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		if err := txExec(ctx, conn, "mark banned card add refused", `
UPDATE subscription_ban_signals
   SET radar_list_id = '', radar_refused_list_id = ?1, radar_refused_ms = ?2
 WHERE kind = 'card' AND value = ?3 AND (radar_list_id = '' OR radar_list_id = ?1)`, listID, now.UnixMilli(), fingerprint); err != nil {
			return err
		}
		return txExec(ctx, conn, "drop inactive refused card", `
DELETE FROM subscription_ban_signals
 WHERE kind = 'card' AND value = ?1 AND radar_list_id = ''
   AND (EXISTS (SELECT 1 FROM subscription_bans b WHERE b.id = subscription_ban_signals.ban_id AND b.released_at_utc <> '') OR NOT `+banMatchingOnSQL+`)`, fingerprint)
	})
}

// MarkBannedCardRemoveRefused records that Stripe refused to remove fingerprint
// from listID while keeping listID so it is retried after backoff.
func (s *Store) MarkBannedCardRemoveRefused(ctx context.Context, listID, fingerprint string, now time.Time) error {
	return s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		return txExec(ctx, conn, "mark banned card remove refused", `
UPDATE subscription_ban_signals
   SET radar_refused_list_id = ?1, radar_refused_ms = ?2
 WHERE kind = 'card' AND value = ?3 AND radar_list_id = ?1`, listID, now.UnixMilli(), fingerprint)
	})
}

// BannedCardLists returns the Radar lists that hold a card of a ban.
func (s *Store) BannedCardLists(ctx context.Context) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT radar_list_id FROM subscription_ban_signals WHERE kind = 'card' AND radar_list_id <> '' ORDER BY radar_list_id`)
	if err != nil {
		return nil, fmt.Errorf("subscription ban: card lists: %w", err)
	}
	return scanStrings(rows)
}

// ReleasedCardsToUnlist returns cards on listID that must be removed: those
// whose bans were released, all listed cards while matching is off, and cards
// on a rotated list when activeListID is non-empty and differs from listID.
// Cards Stripe refused to remove from listID after refusedBefore are deferred.
func (s *Store) ReleasedCardsToUnlist(ctx context.Context, listID, activeListID string, refusedBefore time.Time, limit int) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT s.value FROM subscription_ban_signals s
 WHERE s.kind = 'card' AND s.radar_list_id = ?1
   AND NOT (s.radar_refused_list_id = ?1 AND s.radar_refused_ms > ?3)
   AND ((?2 <> '' AND ?1 <> ?2) OR NOT (`+banMatchingOnSQL+` AND EXISTS (
       SELECT 1 FROM subscription_ban_signals o JOIN subscription_bans b ON b.id = o.ban_id
        WHERE o.kind = 'card' AND o.value = s.value AND b.released_at_utc = '')))
 GROUP BY s.value
 ORDER BY MIN(s.radar_refused_ms), MIN(s.created_at_utc), s.value
 LIMIT ?4`, listID, activeListID, refusedBefore.UnixMilli(), limit)
	if err != nil {
		return nil, fmt.Errorf("subscription ban: cards to unlist: %w", err)
	}
	return scanStrings(rows)
}

// ForgetReleasedCard clears listID from fingerprint once removed from Stripe
// and deletes rows whose ban is released or when matching is off. Any active
// row surviving (e.g. list rotation or matching re-enabled mid-remove) returns
// to radar_list_id = ” so the next pass re-lists it cleanly.
func (s *Store) ForgetReleasedCard(ctx context.Context, listID, fingerprint string) error {
	return s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		if err := txExec(ctx, conn, "clear unlisted card", `
UPDATE subscription_ban_signals
   SET radar_list_id = '', radar_refused_list_id = '', radar_refused_ms = 0
 WHERE kind = 'card' AND value = ?1 AND radar_list_id = ?2`, fingerprint, listID); err != nil {
			return err
		}
		return txExec(ctx, conn, "forget released card", `
DELETE FROM subscription_ban_signals
 WHERE kind = 'card' AND value = ?1 AND radar_list_id = ''
   AND (EXISTS (SELECT 1 FROM subscription_bans b WHERE b.id = subscription_ban_signals.ban_id AND b.released_at_utc <> '') OR NOT `+banMatchingOnSQL+`)`, fingerprint)
	})
}
