package billing

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// SellerActorSystem names the moving-up job in the audit log.
const SellerActorSystem = "system"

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
	Failed   int                 `json:"failed"`
	// PolicyInvalid: the stored seller_ledger policy is invalid, so the pass
	// promoted nobody.
	PolicyInvalid bool `json:"policy_invalid"`
	Skipped       bool `json:"skipped"` // partner seed not applied yet
}

// PromoteSellerLevels is the moving-up job. It moves an unfrozen open seller
// new -> established after 7 clean days counted from
// max(first_accrual_at_utc, level_changed_at_utc), and established -> trusted
// after 14 clean days from level_changed_at_utc plus $100 of unvoided
// matured earnings (launch defaults of seller_ledger.promotion); at most one step per seller per pass. first_accrual_at_utc
// is the earliest non-voided earning (amount above its void allocations). A
// window is clean when no freeze of the seller falls in it, unless the next
// unfreeze restored the level (a false-positive report). Each seller moves in
// its own write transaction that re-reads the account, so the pass is safe to
// run from every colour at once. Until the one-time partner seed is applied
// the pass does nothing: creating a row for a listed partner would keep it
// open.
func (s *Store) PromoteSellerLevels(ctx context.Context, now time.Time) (SellerPromotionRun, error) {
	var run SellerPromotionRun
	seeded, err := sellerPartnerSeedAppliedTx(ctx, s.db)
	if err != nil {
		return run, err
	}
	if !seeded {
		run.Skipped = true
		return run, nil
	}
	if pol, err := sellerLedgerPolicyTx(ctx, s.db); err != nil {
		return run, err
	} else if pol.invalid {
		run.PolicyInvalid = true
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
	// One seller's error never stalls the rest: it is counted, the pass goes
	// on, and the errors are returned together at the end. Eligibility is read
	// without the write lock; only eligible sellers take a write transaction,
	// which checks again before moving them.
	var errs []error
	for _, sa := range ids {
		if err := ctx.Err(); err != nil {
			return run, errors.Join(append(errs, err)...)
		}
		run.Examined++
		if _, _, ok, err := sellerPromotionTx(ctx, s.db, sa, now); err != nil || !ok {
			if err != nil {
				run.Failed++
				errs = append(errs, fmt.Errorf("seller %s: %w", sa, err))
			}
			continue
		}
		ch, err := s.promoteSellerLevel(ctx, sa, now)
		if err != nil {
			run.Failed++
			errs = append(errs, fmt.Errorf("seller %s: %w", sa, err))
			continue
		}
		if ch != nil {
			run.Promoted = append(run.Promoted, *ch)
		}
	}
	return run, errors.Join(errs...)
}

// sellerPromotionTx decides whether sa moves one level now and to which.
func sellerPromotionTx(ctx context.Context, q allowanceDB, sa string, now time.Time) (from, to string, ok bool, err error) {
	pol, err := sellerLedgerPolicyTx(ctx, q)
	if err != nil || pol.invalid || pol.Promotion == nil {
		return "", "", false, err // an invalid stored policy promotes nobody
	}
	acct, err := getSellerAccountTx(ctx, q, sa)
	if err != nil {
		return "", "", false, err
	}
	from = acct.Level()
	if acct.Track != SellerTrackOpen || acct.Frozen || (from != SellerLevelNew && from != SellerLevelEstablished) {
		return from, "", false, nil
	}
	var first sql.NullString
	if err := q.QueryRowContext(ctx, `SELECT MIN(e.created_at_utc) FROM seller_earnings e WHERE e.seller_account_id=? AND e.amount_credits>COALESCE((SELECT SUM(a.amount_credits) FROM seller_void_allocations a WHERE a.earning_id=e.earning_id),0)`, sa).Scan(&first); err != nil {
		return from, "", false, slErr("promote first accrual", err)
	}
	if !first.Valid {
		return from, "", false, nil
	}
	start, days := acct.LevelChangedAtUTC, pol.Promotion.EstablishedAfterDays
	to = SellerLevelEstablished
	if from == SellerLevelNew {
		start = max(first.String, acct.LevelChangedAtUTC)
	} else {
		days, to = pol.Promotion.TrustedAfterDays, SellerLevelTrusted
	}
	// A void case of the seller restarts the window, even one that found
	// nothing left to void (the fraud case is the signal).
	var lastVoid sql.NullString
	if err := q.QueryRowContext(ctx, `SELECT MAX(created_at_utc) FROM seller_account_audit WHERE seller_account_id=? AND action IN ('void','void_nothing')`, sa).Scan(&lastVoid); err != nil {
		return from, "", false, slErr("promote voids", err)
	}
	if lastVoid.Valid {
		start = max(start, lastVoid.String)
	}
	after := time.Duration(days) * 24 * time.Hour
	t0, err := time.Parse(sellerLedgerTimeFormat, start)
	if err != nil {
		return from, "", false, slErr("promote window", err)
	}
	if now.Before(t0.Add(after)) {
		return from, "", false, nil
	}
	if clean, err := sellerWindowCleanTx(ctx, q, sa, start); err != nil || !clean {
		return from, "", false, err
	}
	if to == SellerLevelTrusted {
		b, err := sellerBalancesFullTx(ctx, q, sa, now)
		if err != nil {
			return from, "", false, err
		}
		if b.Matured < pol.Promotion.TrustedMinMaturedCredits {
			return from, "", false, nil
		}
	}
	return from, to, true, nil
}

func (s *Store) promoteSellerLevel(ctx context.Context, sa string, now time.Time) (*SellerLevelChange, error) {
	stamp := formatSellerLedgerTime(now)
	var out *SellerLevelChange
	err := s.withImmediateTx(ctx, func(c *sql.Conn) error {
		from, to, ok, err := sellerPromotionTx(ctx, c, sa, now)
		if err != nil || !ok {
			return err
		}
		if err := ensureSellerAccountRowTx(ctx, c, sa, stamp, "default"); err != nil {
			return err
		}
		pol, err := sellerLedgerPolicyTx(ctx, c)
		if err != nil {
			return err
		}
		days := pol.Promotion.EstablishedAfterDays
		if to == SellerLevelTrusted {
			days = pol.Promotion.TrustedAfterDays
		}
		reason := fmt.Sprintf("moving up: %d clean days", days)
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
// next unfreeze restored the pre-freeze level. A plain unfreeze already moves
// level_changed_at_utc past its freezes, so freezes recorded before the last
// plain unfreeze (by audit order, whatever the colour clocks say) never count.
// With today's freeze rules this is a backstop: it fires only if a window
// start predates a freeze that no unfreeze has handled.
func sellerWindowCleanTx(ctx context.Context, q allowanceDB, sa, start string) (bool, error) {
	dirty, err := txExists(ctx, q, `SELECT EXISTS(SELECT 1 FROM seller_account_audit f WHERE f.seller_account_id=?1 AND f.created_at_utc>=?2 AND f.action IN ('freeze','freeze_additional_case') AND f.audit_id>COALESCE((SELECT MAX(u.audit_id) FROM seller_account_audit u WHERE u.seller_account_id=?1 AND u.action='unfreeze' AND u.detail<>?3),0) AND COALESCE((SELECT u.detail FROM seller_account_audit u WHERE u.seller_account_id=?1 AND u.action='unfreeze' AND u.audit_id>f.audit_id ORDER BY u.audit_id LIMIT 1),'')<>?3)`, sa, start, sellerUnfreezeRestoredDetail)
	if err != nil {
		return false, slErr("promote clean window", err)
	}
	return !dirty, nil
}

// sellerPartnerSeedAppliedTx reports whether the one-time partner seed ran.
func sellerPartnerSeedAppliedTx(ctx context.Context, q allowanceDB) (bool, error) {
	ok, err := txExists(ctx, q, `SELECT EXISTS(SELECT 1 FROM seller_ledger_meta WHERE key='partner_seed_applied')`)
	return ok, slErr("partner seed marker", err)
}
