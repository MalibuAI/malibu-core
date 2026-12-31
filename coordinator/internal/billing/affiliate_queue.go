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
// once: does this Unlimited fee earn commission. Plan fees are picked up by id
// behind a cursor that only moves while the limited-term program is on. The other
// kinds and first_due_ms are reserved, as a CHECK cannot be changed later.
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
	affiliateCursorCharges  = "charges"
	affiliateCursorReversal = "reversal"

	// affiliateBatchRows bounds each step of one settlement run.
	affiliateBatchRows = 500
	// affiliateDecideRows is smaller: each decision or debt runs several statements.
	affiliateDecideRows = 50
	// A fee skipped here never needs another look: AttributeReferral refuses an
	// account that already has a paid plan fee, so no referral follows its fee.
	affiliateChargesFrom = `
  FROM (SELECT * FROM plan_fee_charges WHERE id > ?1 ORDER BY id LIMIT ?2) p
  JOIN affiliate_attributions aa ON aa.referred_account_id = p.account_id
 WHERE aa.attributed_at_utc >= ?3 AND p.funding <> 'operator_grant'`
	affiliateEnqueueCommissionsSQL = `
INSERT OR IGNORE INTO affiliate_queue (kind, ref, account_id, due_ms, first_due_ms)
SELECT 'commission', p.id, p.account_id, p.period_start_ms, p.period_start_ms` + affiliateChargesFrom
	affiliateDueSQL = `SELECT id, ref FROM affiliate_queue WHERE due_ms <= ? AND +kind = 'commission' ORDER BY due_ms, id LIMIT ?`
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
	if _, err := conn.ExecContext(ctx, affiliateEnqueueCommissionsSQL, after, affiliateBatchRows, since.Format(affiliateSinceLayout)); err != nil {
		return fmt.Errorf("affiliate queue: add plan fees: %w", err)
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
		id  int64
		ref string
	}
	var items []item
	for rows.Next() {
		var it item
		if err := rows.Scan(&it.id, &it.ref); err != nil {
			_ = rows.Close()
			return err
		}
		items = append(items, it)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return fmt.Errorf("affiliate queue: iterate due: %w", err)
	}
	for _, it := range items {
		id, _ := strconv.ParseInt(it.ref, 10, 64)
		if err := accrueUnlimitedChargeTx(ctx, conn, cfg, id, now); err != nil {
			return err
		}
		if _, err := conn.ExecContext(ctx, `DELETE FROM affiliate_queue WHERE id = ?`, it.id); err != nil {
			return fmt.Errorf("affiliate queue: finish: %w", err)
		}
	}
	return nil
}
