package billing

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// Open-track moving up (SPEC-056-R007, SPEC-005 Appendix H.1). Launch values.
const (
	SellerActorSystem = "system"

	sellerEstablishedAfter        = 7 * 24 * time.Hour
	sellerTrustedAfter            = 14 * 24 * time.Hour
	sellerTrustedMinMaturedCredit = 100_000_000 // $100 of unvoided matured earnings
)

// SellerLevelChange is one level move made by the moving-up job.
type SellerLevelChange struct {
	SellerAccountID string `json:"seller_account_id"`
	From            string `json:"from"`
	To              string `json:"to"`
}

// SellerPromotionRun reports one pass of the moving-up job.
type SellerPromotionRun struct {
	Examined int                 `json:"examined"`
	Promoted []SellerLevelChange `json:"promoted"`
	Skipped  bool                `json:"skipped"` // partner seed not applied yet
}

// PromoteSellerLevels is the moving-up job. It moves an unfrozen open seller
// new -> established after 7 clean days counted from
// max(first_accrual_at_utc, level_changed_at_utc), and established -> trusted
// after 14 clean days from level_changed_at_utc plus $100 of unvoided
// matured earnings; at most one step per seller per pass. first_accrual_at_utc
// is the earliest non-voided earning (amount above its void allocations). A
// window is clean when no freeze of the seller falls in it, unless the next
// unfreeze restored the level (a false-positive report). Each seller moves in
// its own write transaction that re-reads the account, so the pass is safe to
// run from every colour at once. Until the one-time partner seed is applied
// the pass does nothing: creating a row for a listed partner would keep it
// open.
func (s *Store) PromoteSellerLevels(ctx context.Context, now time.Time) (SellerPromotionRun, error) {
	var run SellerPromotionRun
	seeded, err := txExists(ctx, s.db, `SELECT EXISTS(SELECT 1 FROM seller_ledger_meta WHERE key='partner_seed_applied')`)
	if err != nil {
		return run, slErr("promote seed", err)
	}
	if !seeded {
		run.Skipped = true
		return run, nil
	}
	rows, err := s.db.QueryContext(ctx, `SELECT seller_account_id FROM seller_accounts WHERE track='open' AND frozen_at_utc IS NULL AND trust_level IN ('new','established') UNION SELECT DISTINCT e.seller_account_id FROM seller_earnings e WHERE NOT EXISTS (SELECT 1 FROM seller_accounts a WHERE a.seller_account_id=e.seller_account_id) ORDER BY 1`)
	if err != nil {
		return run, slErr("promote candidates", err)
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return run, slErr("promote candidates", err)
		}
		ids = append(ids, id)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return run, slErr("promote candidates", err)
	}
	for _, sa := range ids {
		if err := ctx.Err(); err != nil {
			return run, err
		}
		run.Examined++
		ch, err := s.promoteSellerLevel(ctx, sa, now)
		if err != nil {
			return run, err
		}
		if ch != nil {
			run.Promoted = append(run.Promoted, *ch)
		}
	}
	return run, nil
}

func (s *Store) promoteSellerLevel(ctx context.Context, sa string, now time.Time) (*SellerLevelChange, error) {
	stamp := formatSellerLedgerTime(now)
	var out *SellerLevelChange
	err := s.withImmediateTx(ctx, func(c *sql.Conn) error {
		acct, err := getSellerAccountTx(ctx, c, sa)
		if err != nil {
			return err
		}
		from := acct.Level()
		if acct.Track != SellerTrackOpen || acct.Frozen || (from != SellerLevelNew && from != SellerLevelEstablished) {
			return nil
		}
		var first sql.NullString
		if err := c.QueryRowContext(ctx, `SELECT MIN(e.created_at_utc) FROM seller_earnings e WHERE e.seller_account_id=? AND e.amount_credits>COALESCE((SELECT SUM(a.amount_credits) FROM seller_void_allocations a WHERE a.earning_id=e.earning_id),0)`, sa).Scan(&first); err != nil {
			return slErr("promote first accrual", err)
		}
		if !first.Valid {
			return nil
		}
		start, after, to := acct.LevelChangedAtUTC, sellerEstablishedAfter, SellerLevelEstablished
		if from == SellerLevelNew {
			start = max(first.String, acct.LevelChangedAtUTC)
		} else {
			after, to = sellerTrustedAfter, SellerLevelTrusted
		}
		t0, err := time.Parse(sellerLedgerTimeFormat, start)
		if err != nil {
			return slErr("promote window", err)
		}
		if now.Before(t0.Add(after)) {
			return nil
		}
		if clean, err := sellerWindowCleanTx(ctx, c, sa, start); err != nil || !clean {
			return err
		}
		if to == SellerLevelTrusted {
			b, err := sellerBalancesFullTx(ctx, c, sa, now)
			if err != nil {
				return err
			}
			if b.Matured < sellerTrustedMinMaturedCredit {
				return nil
			}
		}
		if err := ensureSellerAccountRowTx(ctx, c, sa, stamp, "default"); err != nil {
			return err
		}
		reason := fmt.Sprintf("moving up: %d clean days", int(after/(24*time.Hour)))
		res, err := c.ExecContext(ctx, `UPDATE seller_accounts SET trust_level=?1,level_changed_at_utc=?2,level_reason=?3 WHERE seller_account_id=?4 AND track='open' AND frozen_at_utc IS NULL AND trust_level=?5`, to, stamp, reason, sa, from)
		if err != nil {
			return slErr("promote", err)
		}
		if n, err := res.RowsAffected(); err != nil || n != 1 {
			return slErr("promote", errors.Join(err, fmt.Errorf("rows=%d", n)))
		}
		if err := auditSellerAccountTx(ctx, c, sa, "level_change", "", SellerActorSystem, reason, "from="+from+" to="+to, stamp); err != nil {
			return err
		}
		out = &SellerLevelChange{SellerAccountID: sa, From: from, To: to}
		return nil
	})
	return out, err
}

// sellerWindowCleanTx reports whether no freeze of sa (including an extra
// case recorded while frozen) falls at or after start, except freezes whose
// next unfreeze restored the pre-freeze level.
func sellerWindowCleanTx(ctx context.Context, c *sql.Conn, sa, start string) (bool, error) {
	dirty, err := txExists(ctx, c, `SELECT EXISTS(SELECT 1 FROM seller_account_audit f WHERE f.seller_account_id=?1 AND f.action IN ('freeze','freeze_additional_case') AND f.created_at_utc>=?2 AND COALESCE((SELECT u.detail FROM seller_account_audit u WHERE u.seller_account_id=?1 AND u.action='unfreeze' AND u.audit_id>f.audit_id ORDER BY u.audit_id LIMIT 1),'')<>'restore_trust_level=true')`, sa, start)
	if err != nil {
		return false, slErr("promote clean window", err)
	}
	return !dirty, nil
}
