package billing

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"
)

// Payment holds on card-funded credits (SPEC-005 §7.9).
//
// Each reason an account is on hold is one card_hold_reasons row: a card
// dispute that is open or lost, an active early fraud warning, a clawback that
// is owed. Triggers on the payment tables start and end reasons inside the
// write that changes them. Reason ids only grow, so an operator's release
// stores the newest id it covered on each credit, and a reason that starts
// later holds the credit again. card_funded_account_holds has one row per
// account with an active reason and carries the newest active id, so the
// payable view joins one row by its primary key.

const cardHoldSchema = `
CREATE TABLE IF NOT EXISTS card_hold_reasons (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    account_id TEXT NOT NULL,
    kind TEXT NOT NULL CHECK(kind IN ('dispute','early_fraud_warning','clawback_owed')),
    ref TEXT NOT NULL DEFAULT '',
    started_at_utc TEXT NOT NULL,
    ended_at_utc TEXT NOT NULL DEFAULT '',
    -- When the operator was paged, and for how much. Not part of the hold.
    paged_at_utc TEXT NOT NULL DEFAULT '',
    paged_provider_credits INTEGER NOT NULL DEFAULT 0,
    lost_paged_at_utc TEXT NOT NULL DEFAULT ''
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_chr_active ON card_hold_reasons(account_id, kind, ref) WHERE ended_at_utc = '';
CREATE INDEX IF NOT EXISTS idx_chr_unpaged ON card_hold_reasons(id) WHERE paged_at_utc = '';
CREATE INDEX IF NOT EXISTS idx_chr_unpaged_lost ON card_hold_reasons(id) WHERE kind = 'dispute' AND lost_paged_at_utc = '';
CREATE TRIGGER IF NOT EXISTS trg_chr_no_delete
BEFORE DELETE ON card_hold_reasons BEGIN SELECT RAISE(ABORT, 'card_hold_reasons is append-only'); END;
CREATE TABLE IF NOT EXISTS card_funded_account_holds (
    account_id TEXT PRIMARY KEY,
    held_since_utc TEXT NOT NULL,
    latest_reason_id INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS card_hold_reminders (
    id INTEGER PRIMARY KEY CHECK(id = 1),
    reminded_at_utc TEXT NOT NULL
);
`

// cardHoldSourcesSQL lists what holds the account that expr names, or every
// account when expr is empty. A freeze set by hand is not a payment reason.
func cardHoldSourcesSQL(expr string) string {
	and := func(alias string) string {
		if expr == "" {
			return ""
		}
		return ` AND ` + alias + `.account_id = ` + expr
	}
	return `(SELECT d.account_id AS account_id, 'dispute' AS kind, d.dispute_id AS ref FROM prepaid_stripe_disputes d WHERE d.status IN ('open','lost')` + and("d") + `
        UNION ALL SELECT f.account_id, 'early_fraud_warning', f.warning_id FROM account_freezes f WHERE f.source = '` + AccountFreezeSourceFraudWarning + `' AND f.released_at_utc = ''` + and("f") + `
        UNION ALL SELECT c.account_id, 'clawback_owed', '' FROM prepaid_stripe_customers c WHERE c.clawback_owed_credits > 0` + and("c") + `)`
}

// cardHoldRefreshSQL brings the reasons and the hold row in line with the
// payment tables, for one account or for all. paged is the value a new reason
// starts with as its page time.
func cardHoldRefreshSQL(expr, paged string) string {
	own := func(alias string) string {
		if expr == "" {
			return ""
		}
		return alias + `.account_id = ` + expr + ` AND `
	}
	const newest = `(SELECT MAX(r.id) FROM card_hold_reasons r WHERE r.account_id = card_funded_account_holds.account_id AND r.ended_at_utc = '')`
	return `
    UPDATE card_hold_reasons SET ended_at_utc = ` + sqliteNowText + `
     WHERE ` + own("card_hold_reasons") + `ended_at_utc = ''
       AND NOT EXISTS (SELECT 1 FROM ` + cardHoldSourcesSQL(expr) + ` s
                        WHERE s.account_id = card_hold_reasons.account_id AND s.kind = card_hold_reasons.kind AND s.ref = card_hold_reasons.ref);
    INSERT INTO card_hold_reasons(account_id, kind, ref, started_at_utc, paged_at_utc, lost_paged_at_utc)
    SELECT s.account_id, s.kind, s.ref, ` + sqliteNowText + `, ` + paged + `,
           CASE WHEN EXISTS (SELECT 1 FROM prepaid_stripe_disputes l WHERE l.dispute_id = s.ref AND l.status = 'lost') THEN ` + paged + ` ELSE '' END
      FROM ` + cardHoldSourcesSQL(expr) + ` s
     WHERE NOT EXISTS (SELECT 1 FROM card_hold_reasons r
                        WHERE r.account_id = s.account_id AND r.kind = s.kind AND r.ref = s.ref AND r.ended_at_utc = '');
    DELETE FROM card_funded_account_holds WHERE ` + own("card_funded_account_holds") + newest + ` IS NULL;
    UPDATE card_funded_account_holds SET latest_reason_id = ` + newest + `
     WHERE ` + own("card_funded_account_holds") + `latest_reason_id <> ` + newest + `;
    INSERT INTO card_funded_account_holds(account_id, held_since_utc, latest_reason_id)
    SELECT r.account_id, MIN(r.started_at_utc), MAX(r.id)
      FROM card_hold_reasons r
     WHERE ` + own("r") + `r.ended_at_utc = ''
       AND NOT EXISTS (SELECT 1 FROM card_funded_account_holds h WHERE h.account_id = r.account_id)
     GROUP BY r.account_id;`
}

type namedTrigger struct{ name, ddl string }

// cardFundedCreditTriggers keep card_funded_request_credits current: a credit
// inserted for a request with a card-funded hold, a hold that becomes
// card-funded later, and a ledger row that leaves the table.
func cardFundedCreditTriggers() []namedTrigger {
	return []namedTrigger{
		{"trg_card_funded_credit_insert", `CREATE TRIGGER trg_card_funded_credit_insert AFTER INSERT ON ledger_request_credits
BEGIN
    INSERT OR IGNORE INTO card_funded_request_credits(request_credit_id, buyer_account_id, created_at_utc)
    SELECT NEW.id, ph.account_id, NEW.created_at_utc
      FROM request_log rl
      JOIN prepaid_holds ph ON ph.account_id = rl.account_id AND ph.request_id = rl.external_request_id
     WHERE rl.request_id = NEW.request_id
       AND ph.card_funded = 1
     LIMIT 1;
END`},
		{"trg_card_funded_hold_update", `CREATE TRIGGER trg_card_funded_hold_update AFTER UPDATE OF card_funded ON prepaid_holds
WHEN NEW.card_funded = 1 AND OLD.card_funded = 0
BEGIN
    INSERT OR IGNORE INTO card_funded_request_credits(request_credit_id, buyer_account_id, created_at_utc)
    SELECT lrc.id, NEW.account_id, lrc.created_at_utc
      FROM ledger_request_credits lrc
     WHERE lrc.id > NEW.after_credit_id
       AND lrc.settled = 0
       AND lrc.request_id IN (SELECT request_id FROM request_log WHERE account_id = NEW.account_id AND external_request_id = NEW.request_id);
END`},
		{"trg_card_funded_credit_delete", `CREATE TRIGGER trg_card_funded_credit_delete AFTER DELETE ON ledger_request_credits
BEGIN
    DELETE FROM card_funded_request_credits WHERE request_credit_id = OLD.id;
END`},
	}
}

// cardFundedHoldTriggers refresh an account's reasons after every write that
// can change them. A clawback that grows is a new reason: a release covers the
// amount that was owed when it was made.
func cardFundedHoldTriggers() []namedTrigger {
	refresh := cardHoldRefreshSQL("NEW.account_id", "''") + `
END`
	return []namedTrigger{
		{"trg_card_hold_dispute_insert", `CREATE TRIGGER trg_card_hold_dispute_insert AFTER INSERT ON prepaid_stripe_disputes
BEGIN` + refresh},
		{"trg_card_hold_dispute_update", `CREATE TRIGGER trg_card_hold_dispute_update AFTER UPDATE OF status ON prepaid_stripe_disputes
BEGIN` + refresh},
		{"trg_card_hold_freeze_insert", `CREATE TRIGGER trg_card_hold_freeze_insert AFTER INSERT ON account_freezes
BEGIN` + refresh},
		{"trg_card_hold_freeze_update", `CREATE TRIGGER trg_card_hold_freeze_update AFTER UPDATE OF released_at_utc ON account_freezes
BEGIN` + refresh},
		{"trg_card_hold_customer_insert", `CREATE TRIGGER trg_card_hold_customer_insert AFTER INSERT ON prepaid_stripe_customers
WHEN NEW.clawback_owed_credits > 0
BEGIN` + refresh},
		{"trg_card_hold_customer_update", `CREATE TRIGGER trg_card_hold_customer_update AFTER UPDATE OF clawback_owed_credits ON prepaid_stripe_customers
WHEN NEW.clawback_owed_credits > OLD.clawback_owed_credits OR (NEW.clawback_owed_credits = 0 AND OLD.clawback_owed_credits > 0)
BEGIN
    UPDATE card_hold_reasons SET ended_at_utc = ` + sqliteNowText + `
     WHERE account_id = NEW.account_id AND kind = 'clawback_owed' AND ended_at_utc = '';` + refresh},
	}
}

// syncTriggersTx creates each trigger, and replaces one whose stored text
// differs, so a changed definition reaches an existing database.
func syncTriggersTx(ctx context.Context, conn *sql.Conn, triggers []namedTrigger) error {
	for _, tr := range triggers {
		var stored string
		err := conn.QueryRowContext(ctx, `SELECT sql FROM sqlite_master WHERE type = 'trigger' AND name = ?`, tr.name).Scan(&stored)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("trigger %s: read: %w", tr.name, err)
		}
		if err == nil && stored == tr.ddl {
			continue
		}
		if _, err := conn.ExecContext(ctx, `DROP TRIGGER IF EXISTS `+tr.name+`;
`+tr.ddl); err != nil {
			return fmt.Errorf("trigger %s: create: %w", tr.name, err)
		}
	}
	return nil
}

// ensureCardFundedCreditTriggers installs the triggers above and brings the
// reasons in line with the payment tables. It runs after every ledger and
// prepaid table exists in its final form. A reason found here started before,
// so it pages only when it leaves credits unpaid.
func (s *Store) ensureCardFundedCreditTriggers(ctx context.Context) error {
	triggers := cardFundedHoldTriggers()
	marks := true
	for _, col := range []string{"account_id", "external_request_id"} {
		ok, err := s.columnExists(ctx, "request_log", col)
		if err != nil {
			return err
		}
		if !ok {
			// Without both columns no ledger row can be tied to a prepaid
			// hold, so there is nothing to mark.
			slog.Warn("card-funded credit triggers not installed: request_log has no such column", "column", col)
			marks = false
			break
		}
	}
	if marks {
		triggers = append(triggers, cardFundedCreditTriggers()...)
	}
	return s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		if err := syncTriggersTx(ctx, conn, triggers); err != nil {
			return fmt.Errorf("card-funded credits: %w", err)
		}
		if _, err := conn.ExecContext(ctx, cardHoldRefreshSQL("", sqliteNowText)); err != nil {
			return fmt.Errorf("card-funded credits: account holds: %w", err)
		}
		return nil
	})
}

// CardHoldReason is one active reason of an account's payment hold.
type CardHoldReason struct {
	ID           int64  `json:"id"`
	Kind         string `json:"kind"`
	Ref          string `json:"ref,omitempty"`
	StartedAtUTC string `json:"started_at_utc"`
}

func cardHoldReasons(ctx context.Context, q sqlQueryer, accountID string) ([]CardHoldReason, error) {
	rows, err := q.QueryContext(ctx, `SELECT id, kind, ref, started_at_utc FROM card_hold_reasons WHERE account_id = ? AND ended_at_utc = '' ORDER BY id`, accountID)
	if err != nil {
		return nil, fmt.Errorf("card holds: reasons: %w", err)
	}
	defer rows.Close()
	var out []CardHoldReason
	for rows.Next() {
		var r CardHoldReason
		if err := rows.Scan(&r.ID, &r.Kind, &r.Ref, &r.StartedAtUTC); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// heldCardFundedSQL selects the credits the hold of account ?1 keeps back and
// no payout has paid: unsettled ones, and settled ones whose row is still
// ready. Credits a release covered are in it again once a later reason starts.
func heldCardFundedSQL(ctx context.Context, q sqlQueryer) (string, error) {
	transferred, err := transferredPayoutSQL(ctx, q, "lpr")
	return `
  FROM card_funded_account_holds cah
  JOIN card_funded_request_credits cfc ON cfc.buyer_account_id = cah.account_id AND cfc.covered_reason_id < cah.latest_reason_id
  JOIN ledger_request_credits lrc ON lrc.id = cfc.request_credit_id
 WHERE cah.account_id = ?1
   AND cfc.resolution <> 'voided'
   AND (lrc.settled = 0 OR EXISTS (SELECT 1 FROM ledger_payout_ready lpr WHERE lpr.id = lrc.settlement_id AND lpr.status = 'ready' AND NOT ` + transferred + `))`, err
}

// transferredPayoutSQL is true for a payout row alias whose transfer is signed
// and not abandoned: its credits are paid, or about to be, whatever is decided.
// The attempts belong to the payout pipeline, which creates their table; a
// database without it has none.
func transferredPayoutSQL(ctx context.Context, q sqlQueryer, alias string) (string, error) {
	var exists bool
	if err := q.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = 'payout_attempts')`).Scan(&exists); err != nil {
		return "", fmt.Errorf("card holds: payout attempts: %w", err)
	}
	if !exists {
		return `0`, nil
	}
	return `EXISTS (SELECT 1 FROM payout_attempts pa WHERE pa.payout_id = ` + alias + `.id AND pa.tx_hash IS NOT NULL
            AND pa.abandoned_at_utc IS NULL AND pa.is_cancel_self_transfer = 0)`, nil
}

// CardHoldExposure is what a hold keeps back: card-funded provider credits
// that no transfer has paid yet.
type CardHoldExposure struct {
	UnsettledCount, UnsettledProviderCredits int64
	ReadyCount, ReadyProviderCredits         int64
}

// Any reports whether a decision is needed.
func (e CardHoldExposure) Any() bool { return e.UnsettledCount+e.ReadyCount > 0 }

func (e *CardHoldExposure) add(o CardHoldExposure) {
	e.UnsettledCount += o.UnsettledCount
	e.UnsettledProviderCredits += o.UnsettledProviderCredits
	e.ReadyCount += o.ReadyCount
	e.ReadyProviderCredits += o.ReadyProviderCredits
}

func cardHoldExposure(ctx context.Context, q sqlQueryer, accountID string) (CardHoldExposure, error) {
	var e CardHoldExposure
	heldSQL, err := heldCardFundedSQL(ctx, q)
	if err != nil {
		return e, err
	}
	if err := q.QueryRowContext(ctx, `
SELECT COALESCE(SUM(lrc.settled = 0), 0), COALESCE(SUM(CASE WHEN lrc.settled = 0 THEN lrc.provider_credits END), 0),
       COALESCE(SUM(lrc.settled = 1), 0), COALESCE(SUM(CASE WHEN lrc.settled = 1 THEN lrc.provider_credits END), 0)`+heldSQL, accountID).
		Scan(&e.UnsettledCount, &e.UnsettledProviderCredits, &e.ReadyCount, &e.ReadyProviderCredits); err != nil {
		return e, fmt.Errorf("card holds: exposure: %w", err)
	}
	return e, nil
}

// CardHoldPage is one page about an account's hold. It names the hold by its
// version, not the account.
type CardHoldPage struct {
	Version    int64
	Kinds      []string
	DisputeIDs []string
	Exposure   CardHoldExposure
	reasons    []int64
	lost       bool
}

type cardHoldPageRow struct {
	id                 int64
	account, kind, ref string
}

func cardHoldPageRows(ctx context.Context, q sqlQueryer, where string) (map[string][]cardHoldPageRow, []string, error) {
	rows, err := q.QueryContext(ctx, `SELECT r.id, r.account_id, r.kind, r.ref FROM card_hold_reasons r WHERE `+where+` ORDER BY r.id`)
	if err != nil {
		return nil, nil, fmt.Errorf("card holds: due pages: %w", err)
	}
	defer rows.Close()
	byAccount := map[string][]cardHoldPageRow{}
	var order []string
	for rows.Next() {
		var r cardHoldPageRow
		if err := rows.Scan(&r.id, &r.account, &r.kind, &r.ref); err != nil {
			return nil, nil, err
		}
		if byAccount[r.account] == nil {
			order = append(order, r.account)
		}
		byAccount[r.account] = append(byAccount[r.account], r)
	}
	return byAccount, order, rows.Err()
}

func (s *Store) cardHoldPages(ctx context.Context, where string, lost, onlyExposed bool) ([]CardHoldPage, error) {
	byAccount, order, err := cardHoldPageRows(ctx, s.reader(), where)
	if err != nil {
		return nil, err
	}
	var out []CardHoldPage
	for _, account := range order {
		p := CardHoldPage{lost: lost}
		if p.Exposure, err = cardHoldExposure(ctx, s.reader(), account); err != nil {
			return nil, err
		}
		if onlyExposed && !p.Exposure.Any() {
			continue
		}
		seen := map[string]bool{}
		for _, r := range byAccount[account] {
			p.Version = r.id
			p.reasons = append(p.reasons, r.id)
			if !seen[r.kind] {
				seen[r.kind] = true
				p.Kinds = append(p.Kinds, r.kind)
			}
			if r.kind == "dispute" {
				p.DisputeIDs = append(p.DisputeIDs, r.ref)
			}
		}
		out = append(out, p)
	}
	return out, nil
}

// DueCardHoldStarts lists the pages for holds that started, one per account,
// and for holds that had nothing unpaid when they were paged and have now: a
// request that was running when the hold started is charged after it.
func (s *Store) DueCardHoldStarts(ctx context.Context) ([]CardHoldPage, error) {
	started, err := s.cardHoldPages(ctx, `r.paged_at_utc = ''`, false, false)
	if err != nil {
		return nil, err
	}
	grown, err := s.cardHoldPages(ctx, `r.paged_at_utc <> '' AND r.ended_at_utc = '' AND r.paged_provider_credits = 0`, false, true)
	return append(started, grown...), err
}

// DueLostCardDisputes lists the pages for disputes that closed as lost.
func (s *Store) DueLostCardDisputes(ctx context.Context) ([]CardHoldPage, error) {
	return s.cardHoldPages(ctx, `r.kind = 'dispute' AND r.lost_paged_at_utc = ''
   AND EXISTS (SELECT 1 FROM prepaid_stripe_disputes d WHERE d.dispute_id = r.ref AND d.status = 'lost')`, true, false)
}

// MarkCardHoldPaged records that p was sent.
func (s *Store) MarkCardHoldPaged(ctx context.Context, p CardHoldPage, now time.Time) error {
	ph, args := int64Placeholders(p.reasons)
	stamp := now.UTC().Format(time.RFC3339Nano)
	stmt := `UPDATE card_hold_reasons SET paged_at_utc = ?, paged_provider_credits = ? WHERE id IN (` + ph + `)`
	amount := p.Exposure.UnsettledProviderCredits + p.Exposure.ReadyProviderCredits
	if p.Exposure.Any() {
		amount = max(amount, 1)
	}
	pre := []any{stamp, amount}
	if p.lost {
		stmt, pre = `UPDATE card_hold_reasons SET lost_paged_at_utc = ? WHERE id IN (`+ph+`)`, []any{stamp}
	}
	if _, err := s.db.ExecContext(ctx, stmt, append(pre, args...)...); err != nil {
		return fmt.Errorf("card holds: record page: %w", err)
	}
	return nil
}

const cardHoldReminderEvery = 24 * time.Hour

// CardHoldReminder sums the holds that have waited for a decision for a day.
type CardHoldReminder struct {
	Accounts       int64
	OldestSinceUTC string
	Exposure       CardHoldExposure
}

// DueCardHoldReminder returns the daily reminder, or nil when none is due.
func (s *Store) DueCardHoldReminder(ctx context.Context, now time.Time) (*CardHoldReminder, error) {
	var last string
	err := s.reader().QueryRowContext(ctx, `SELECT reminded_at_utc FROM card_hold_reminders WHERE id = 1`).Scan(&last)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("card holds: reminder: %w", err)
	}
	if at, perr := time.Parse(time.RFC3339Nano, last); err == nil && perr == nil && now.Sub(at) < cardHoldReminderEvery {
		return nil, nil
	}
	rows, err := s.reader().QueryContext(ctx, `SELECT account_id, held_since_utc FROM card_funded_account_holds ORDER BY held_since_utc`)
	if err != nil {
		return nil, fmt.Errorf("card holds: reminder: %w", err)
	}
	var accounts, since []string
	for rows.Next() {
		var a, at string
		if err := rows.Scan(&a, &at); err != nil {
			rows.Close()
			return nil, err
		}
		if t, perr := time.Parse(time.RFC3339Nano, at); perr != nil || now.Sub(t) >= cardHoldReminderEvery {
			accounts, since = append(accounts, a), append(since, at)
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	var out CardHoldReminder
	for i, account := range accounts {
		e, err := cardHoldExposure(ctx, s.reader(), account)
		if err != nil {
			return nil, err
		}
		if !e.Any() {
			continue
		}
		if out.Accounts++; out.OldestSinceUTC == "" {
			out.OldestSinceUTC = since[i]
		}
		out.Exposure.add(e)
	}
	if out.Accounts == 0 {
		return nil, nil
	}
	return &out, nil
}

// MarkCardHoldReminded records that the reminder was sent.
func (s *Store) MarkCardHoldReminded(ctx context.Context, now time.Time) error {
	if _, err := s.db.ExecContext(ctx, `
INSERT INTO card_hold_reminders (id, reminded_at_utc) VALUES (1, ?)
ON CONFLICT(id) DO UPDATE SET reminded_at_utc = excluded.reminded_at_utc`, now.UTC().Format(time.RFC3339Nano)); err != nil {
		return fmt.Errorf("card holds: record reminder: %w", err)
	}
	return nil
}

// HeldPayout is a ready payout row that waits for a payment hold on some of
// its credits.
type HeldPayout struct {
	PayoutID            int64  `json:"payout_id"`
	ProviderID          string `json:"provider_id"`
	ProviderCredits     int64  `json:"provider_credits"`
	HeldProviderCredits int64  `json:"held_provider_credits"`
	// Reason lists the kinds of the holds.
	Reason string `json:"reason"`
	// SourcesRolledUp rows cannot release their credits one by one.
	SourcesRolledUp bool `json:"sources_rolled_up"`
}

// HeldPayouts lists the ready rows with held credits, of one buyer account or
// of all when accountID is empty. A row whose transfer is signed does not wait.
func (s *Store) HeldPayouts(ctx context.Context, accountID string) ([]HeldPayout, error) {
	transferred, err := transferredPayoutSQL(ctx, s.reader(), "lpr")
	if err != nil {
		return nil, err
	}
	rows, err := s.reader().QueryContext(ctx, `
SELECT lpr.id, lpr.provider_id, lpr.provider_credits, SUM(lrc.provider_credits),
       (SELECT group_concat(k.kind) FROM (
           SELECT DISTINCT r.kind AS kind
             FROM card_hold_reasons r
            WHERE r.ended_at_utc = ''
              AND r.account_id IN (SELECT c2.buyer_account_id FROM ledger_request_credits l2 JOIN card_funded_request_credits c2 ON c2.request_credit_id = l2.id
                                    WHERE l2.provider_id = lpr.provider_id AND l2.settled = 1 AND l2.settlement_id = lpr.id)
            ORDER BY 1) k),
       EXISTS (SELECT 1 FROM ledger_settled_rollups lsr WHERE lsr.settlement_id = lpr.id)
  FROM card_funded_account_holds cah
  JOIN card_funded_request_credits cfc ON cfc.buyer_account_id = cah.account_id AND cfc.covered_reason_id < cah.latest_reason_id
  JOIN ledger_request_credits lrc ON lrc.id = cfc.request_credit_id AND lrc.settled = 1
  JOIN ledger_payout_ready lpr ON lpr.id = lrc.settlement_id AND lpr.status = 'ready'
 WHERE cfc.resolution <> 'voided' AND (? = '' OR cah.account_id = ?) AND NOT `+transferred+`
 GROUP BY lpr.id ORDER BY lpr.id LIMIT ?`, accountID, accountID, cardReviewMaxRows)
	if err != nil {
		return nil, fmt.Errorf("card holds: payouts: %w", err)
	}
	defer rows.Close()
	out := []HeldPayout{}
	for rows.Next() {
		var p HeldPayout
		var reason sql.NullString
		if err := rows.Scan(&p.PayoutID, &p.ProviderID, &p.ProviderCredits, &p.HeldProviderCredits, &reason, &p.SourcesRolledUp); err != nil {
			return nil, err
		}
		p.Reason = strings.ReplaceAll(reason.String, ",", ", ")
		out = append(out, p)
	}
	return out, rows.Err()
}
