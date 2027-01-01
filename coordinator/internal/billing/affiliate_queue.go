package billing

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/config"
)

// affiliate_queue holds each purchase of a referred account until it is decided
// once: does this Unlimited fee earn commission, does this purchase bring a
// buyer gift. Plan fees are picked up by id behind a cursor that only moves while
// the limited-term program is on; card top-ups are added when they are credited.
const affiliateQueueSchema = `
CREATE TABLE IF NOT EXISTS affiliate_queue (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    kind TEXT NOT NULL CHECK(kind IN ('commission','gift_unlimited','gift_topup')),
    ref TEXT NOT NULL,
    account_id TEXT NOT NULL,
    due_ms INTEGER NOT NULL,
    first_due_ms INTEGER NOT NULL,
    UNIQUE(kind, ref)
);
CREATE INDEX IF NOT EXISTS idx_affiliate_queue_due ON affiliate_queue(due_ms, id);
CREATE INDEX IF NOT EXISTS idx_affiliate_queue_account ON affiliate_queue(account_id, kind);
CREATE TABLE IF NOT EXISTS affiliate_cursors (
    name TEXT PRIMARY KEY,
    value INTEGER NOT NULL
);
`

const (
	affiliateQueueCommission    = "commission"
	affiliateQueueGiftUnlimited = "gift_unlimited"
	affiliateQueueGiftTopup     = "gift_topup"

	affiliateCursorCharges  = "charges"
	affiliateCursorReversal = "reversal"
	affiliateCursorGifts    = "gifts"

	// affiliateBatchRows bounds each step of one settlement run.
	affiliateBatchRows = 500
	// affiliateDecideRows is smaller: each decision or debt runs several statements.
	affiliateDecideRows = 50
	// A gift that cannot be decided yet is tried again until it is given up.
	affiliateGiftRetry  = 10 * time.Minute
	affiliateGiftGiveUp = 7 * 24 * time.Hour
	affiliateDueMsSQL   = `CAST(strftime('%s', p.created_at_utc) AS INTEGER) * 1000`
	// A fee skipped here never needs another look: AttributeReferral refuses an
	// account that already has a paid plan fee, so no referral follows its fee.
	affiliateChargesFrom = `
  FROM (SELECT * FROM plan_fee_charges WHERE id > ?1 ORDER BY id LIMIT ?2) p
  JOIN affiliate_attributions aa ON aa.referred_account_id = p.account_id
 WHERE aa.attributed_at_utc >= ?3 AND p.funding <> 'operator_grant'`
	affiliateEnqueueCommissionsSQL = `
INSERT OR IGNORE INTO affiliate_queue (kind, ref, account_id, due_ms, first_due_ms)
SELECT 'commission', p.id, p.account_id, p.period_start_ms, p.period_start_ms` + affiliateChargesFrom
	affiliateEnqueueGiftsSQL = `
INSERT OR IGNORE INTO affiliate_queue (kind, ref, account_id, due_ms, first_due_ms)
SELECT 'gift_unlimited', p.id, p.account_id, ` + affiliateDueMsSQL + `, ` + affiliateDueMsSQL + affiliateChargesFrom + ` AND instr(p.idempotency_key, ':seat:') = 0 AND strftime('%s', p.created_at_utc) IS NOT NULL`
	affiliateDueSQL = `SELECT id, kind, ref, first_due_ms FROM affiliate_queue WHERE due_ms <= ? ORDER BY due_ms, id LIMIT ?`
)

func affiliateCursorTx(ctx context.Context, conn *sql.Conn, name string) (int64, error) {
	var v int64
	if err := conn.QueryRowContext(ctx, `SELECT value FROM affiliate_cursors WHERE name = ?`, name).Scan(&v); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, fmt.Errorf("affiliate queue: cursor %s: %w", name, err)
	}
	return v, nil
}

func setAffiliateCursorTx(ctx context.Context, conn *sql.Conn, name string, old, value int64) error {
	if old == value {
		return nil
	}
	if _, err := conn.ExecContext(ctx, `
INSERT INTO affiliate_cursors (name, value) VALUES (?, ?)
ON CONFLICT(name) DO UPDATE SET value = excluded.value`, name, value); err != nil {
		return fmt.Errorf("affiliate queue: move cursor %s: %w", name, err)
	}
	return nil
}

// enqueueTopupGiftTx notes a card top-up of a referred account for its gift.
func enqueueTopupGiftTx(ctx context.Context, conn *sql.Conn, cfg config.AffiliateConfig, accountID, paymentIntentID string, now time.Time) error {
	if strings.TrimSpace(cfg.NewTermsSinceUTC) == "" {
		return nil
	}
	if _, err := conn.ExecContext(ctx, `
INSERT OR IGNORE INTO affiliate_queue (kind, ref, account_id, due_ms, first_due_ms)
SELECT 'gift_topup', ?2, ?1, ?3, ?3 WHERE EXISTS (SELECT 1 FROM affiliate_attributions WHERE referred_account_id = ?1 AND first_deposit_bonus_granted = 0)`,
		accountID, paymentIntentID, now.UnixMilli()); err != nil {
		return fmt.Errorf("affiliate queue: add top-up: %w", err)
	}
	return nil
}

// runAffiliateQueueTx picks up new plan fees and decides the purchases that are due.
func runAffiliateQueueTx(ctx context.Context, conn *sql.Conn, cfg config.AffiliateConfig, now time.Time) error {
	if !cfg.Enabled || strings.TrimSpace(cfg.NewTermsSinceUTC) == "" {
		return nil
	}
	since, ok := parseStamp(cfg.NewTermsSinceUTC)
	if !ok {
		return errors.New("affiliate queue: invalid new_terms_since_utc")
	}
	after, err := affiliateCursorTx(ctx, conn, affiliateCursorCharges)
	if err != nil {
		return err
	}
	for _, q := range []string{affiliateEnqueueCommissionsSQL, affiliateEnqueueGiftsSQL} {
		if _, err := conn.ExecContext(ctx, q, after, affiliateBatchRows, since.Format(affiliateSinceLayout)); err != nil {
			return fmt.Errorf("affiliate queue: add plan fees: %w", err)
		}
	}
	var last int64
	if err := conn.QueryRowContext(ctx, `
SELECT COALESCE(MAX(id), ?1) FROM (SELECT id FROM plan_fee_charges WHERE id > ?1 ORDER BY id LIMIT ?2)`, after, affiliateBatchRows).Scan(&last); err != nil {
		return fmt.Errorf("affiliate queue: last plan fee: %w", err)
	}
	if err := setAffiliateCursorTx(ctx, conn, affiliateCursorCharges, after, last); err != nil {
		return err
	}

	rows, err := conn.QueryContext(ctx, affiliateDueSQL, now.UnixMilli(), affiliateDecideRows)
	if err != nil {
		return fmt.Errorf("affiliate queue: list due: %w", err)
	}
	type item struct {
		id, firstDue int64
		kind, ref    string
	}
	var items []item
	for rows.Next() {
		var it item
		if err := rows.Scan(&it.id, &it.kind, &it.ref, &it.firstDue); err != nil {
			_ = rows.Close()
			return err
		}
		items = append(items, it)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return fmt.Errorf("affiliate queue: iterate due: %w", err)
	}
	for _, it := range items {
		retry := false
		if it.kind == affiliateQueueCommission {
			id, _ := strconv.ParseInt(it.ref, 10, 64)
			err = accrueUnlimitedChargeTx(ctx, conn, cfg, id, now)
		} else {
			retry, err = settleBuyerGiftTx(ctx, conn, cfg, it.kind, it.ref, since, now)
		}
		if err != nil {
			return err
		}
		if retry && now.Before(time.UnixMilli(it.firstDue).Add(affiliateGiftGiveUp)) {
			if _, err := conn.ExecContext(ctx, `UPDATE affiliate_queue SET due_ms = ? WHERE id = ?`, now.Add(affiliateGiftRetry).UnixMilli(), it.id); err != nil {
				return fmt.Errorf("affiliate queue: retry: %w", err)
			}
			continue
		}
		if _, err := conn.ExecContext(ctx, `DELETE FROM affiliate_queue WHERE id = ?`, it.id); err != nil {
			return fmt.Errorf("affiliate queue: finish: %w", err)
		}
	}
	return nil
}
