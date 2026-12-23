package billing

// Settlement maturity (SPEC-005 §7.9).
//
// A provider credit is qualified when it passes quarantine, receipt and
// compute-integrity rules (spec022_qualified_request_credits), and payable
// (spec022_payable_request_credits) when it is qualified and mature. Maturity
// has two periods, both read from the one-row settlement_maturity_settings
// table so that every reader of the database applies the same values:
//
//   - min_age_seconds applies to every credit;
//   - card_funded_hold_seconds applies to credits of requests whose Fleet
//     prepaid hold was funded by card top-ups (card_funded_request_credits).
//
// A card-funded credit also waits, whatever its age, while its buyer account
// is on a payment hold (card_payment_holds.go). A lost dispute keeps the hold:
// an operator releases credits or voids them for good
// (card_funding_review.go), which is stored on the credit's own row.
//
// A credit that is not mature yet is deferred: it stays unsettled and the
// first settlement run after it matures selects it. A settled credit is
// always mature, so neither a period nor a hold touches a payout that already
// exists; the payout runner releases a waiting row's credits when some of them
// are held (SPEC-016 §4.3). The buyer charge and other figures that do not
// describe provider payability read the qualified view.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

const (
	payableCreditsView   = "spec022_payable_request_credits"
	qualifiedCreditsView = "spec022_qualified_request_credits"
)

// ensureSettlementMaturityTables runs before the payable view, which names
// these tables, is rebuilt.
func (s *Store) ensureSettlementMaturityTables(ctx context.Context) error {
	// One transaction: each statement on its own would be a separate commit.
	return s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		if _, err := conn.ExecContext(ctx, `
CREATE TABLE IF NOT EXISTS settlement_maturity_settings (
    id INTEGER PRIMARY KEY CHECK(id = 1),
    min_age_seconds INTEGER NOT NULL CHECK(min_age_seconds >= 0),
    card_funded_hold_seconds INTEGER NOT NULL CHECK(card_funded_hold_seconds >= 0),
    updated_at_utc TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS card_funded_request_credits (
    request_credit_id INTEGER PRIMARY KEY,
    buyer_account_id TEXT NOT NULL,
    -- The last operator decision on the credit, and the newest hold reason it
    -- covered.
    resolution TEXT NOT NULL DEFAULT '' CHECK(resolution IN ('','released','voided')),
    decision_id INTEGER NOT NULL DEFAULT 0,
    covered_reason_id INTEGER NOT NULL DEFAULT 0,
    created_at_utc TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_cfrc_account ON card_funded_request_credits(buyer_account_id, resolution);
CREATE TRIGGER IF NOT EXISTS trg_cfrc_decision
BEFORE UPDATE ON card_funded_request_credits
WHEN OLD.resolution = 'voided'
  OR NEW.request_credit_id <> OLD.request_credit_id
  OR NEW.buyer_account_id <> OLD.buyer_account_id
  OR NEW.decision_id <= OLD.decision_id
  OR NOT EXISTS (
      SELECT 1 FROM card_funding_decisions d
       WHERE d.id = NEW.decision_id
         AND d.account_id = NEW.buyer_account_id
         AND d.hold_version = NEW.covered_reason_id
         AND d.action = CASE NEW.resolution WHEN 'released' THEN 'release_credits' WHEN 'voided' THEN 'void_credits' END)
BEGIN
    SELECT RAISE(ABORT, 'a card-funded credit changes only with a recorded decision');
END;
CREATE TRIGGER IF NOT EXISTS trg_cfrc_insert
BEFORE INSERT ON card_funded_request_credits
WHEN NEW.resolution <> '' OR NEW.decision_id <> 0 OR NEW.covered_reason_id <> 0
BEGIN
    SELECT RAISE(ABORT, 'a card-funded credit starts without a decision');
END;`+cardHoldSchema+cardFundingReviewSchema); err != nil {
			return fmt.Errorf("settlement maturity schema: %w", err)
		}
		return nil
	})
}

// settlementMaturityPeriodSQL is the longest period that applies to the
// credit alias, in seconds, from the settings alias.
func settlementMaturityPeriodSQL(alias, settings string) string {
	return `MAX(` + settings + `.min_age_seconds, CASE WHEN ` + settings + `.card_funded_hold_seconds > 0 AND EXISTS (
           SELECT 1 FROM card_funded_request_credits cfc WHERE cfc.request_credit_id = ` + alias + `.id
       ) THEN ` + settings + `.card_funded_hold_seconds ELSE 0 END)`
}

// settlementMaturesAtSQL is the instant the credit alias matures, in the text
// form of sqliteNowText: the end of its period, rounded up to a whole minute.
// Credits then mature together once a minute, so a read that spans several
// statements is not disturbed by a provider's steady flow of work.
func settlementMaturesAtSQL(alias, settings string) string {
	return `strftime('%Y-%m-%dT%H:%M:00.000Z', ` + alias + `.ts_utc, '+' || ` + settlementMaturityPeriodSQL(alias, settings) + ` || ' seconds', '+59.999 seconds')`
}

// settlementAgeImmatureSQL is true for a credit alias that has not reached its
// period at atExpr.
func settlementAgeImmatureSQL(alias, atExpr string) string {
	return `EXISTS (
       SELECT 1
         FROM settlement_maturity_settings sms
        WHERE sms.id = 1
          AND (sms.min_age_seconds > 0 OR sms.card_funded_hold_seconds > 0)
          AND ` + settlementMaturityPeriodSQL(alias, "sms") + ` > 0
          AND ` + settlementMaturesAtSQL(alias, "sms") + ` > ` + atExpr + `
   )`
}

// cardFundedHeldSQL is true for a credit alias on an account's payment hold
// that no release covers.
func cardFundedHeldSQL(alias string) string {
	return `EXISTS (
       SELECT 1
         FROM card_funded_request_credits cfh
         JOIN card_funded_account_holds cah ON cah.account_id = cfh.buyer_account_id
        WHERE cfh.request_credit_id = ` + alias + `.id
          AND cfh.resolution <> 'voided'
          AND cfh.covered_reason_id < cah.latest_reason_id
   )`
}

// cardFundedVoidedSQL is true for a credit alias an operator voided.
func cardFundedVoidedSQL(alias string) string {
	return `EXISTS (
       SELECT 1
         FROM card_funded_request_credits cfv
        WHERE cfv.request_credit_id = ` + alias + `.id
          AND cfv.resolution = 'voided'
   )`
}

// settlementImmatureSQL is true for a credit alias that may not settle at
// atExpr, whatever its settled flag.
func settlementImmatureSQL(alias, atExpr string) string {
	return `(` + settlementAgeImmatureSQL(alias, atExpr) + `
    OR ` + cardFundedHeldSQL(alias) + `
    OR ` + cardFundedVoidedSQL(alias) + `)`
}

// settlementMaturityPredicateSQL is the one maturity rule: the payable view
// evaluates it at the current time and the settlement selection at its
// snapshot time.
func settlementMaturityPredicateSQL(alias, atExpr string) string {
	return `(` + alias + `.settled = 1 OR NOT ` + settlementImmatureSQL(alias, atExpr) + `)`
}

// settlementMaturityRollupTriggers bump the earnings rollup for every write
// that changes maturity: a marker or its resolution, an account hold, a
// settings change that reaches a credit (all cached buckets), and the settled
// flag of a credit that is not mature.
func settlementMaturityRollupTriggers() []earningsRollupTrigger {
	const bumpEpoch = `UPDATE provider_earnings_rollup_state SET epoch = epoch + 1 WHERE id = 1;`
	// The card-funded period changes nothing while no credit is marked.
	const marked = `EXISTS (SELECT 1 FROM card_funded_request_credits)`
	held := func(r string) string {
		return earningsMarkSQL("card_funded_request_credits m CROSS JOIN ledger_request_credits c ON c.id = m.request_credit_id",
			"m.buyer_account_id = "+r+".account_id AND m.resolution <> 'voided' AND c.settled = 0")
	}
	return []earningsRollupTrigger{
		{"trg_per_cfc_insert", `CREATE TRIGGER trg_per_cfc_insert AFTER INSERT ON card_funded_request_credits
BEGIN
    ` + earningsMarkSQL("ledger_request_credits c", "c.id = NEW.request_credit_id") + `
END`},
		{"trg_per_cfc_delete", `CREATE TRIGGER trg_per_cfc_delete AFTER DELETE ON card_funded_request_credits
BEGIN
    ` + earningsMarkSQL("ledger_request_credits c", "c.id = OLD.request_credit_id") + `
END`},
		{"trg_per_cfc_update", `CREATE TRIGGER trg_per_cfc_update AFTER UPDATE OF resolution, covered_reason_id ON card_funded_request_credits
BEGIN
    ` + earningsMarkSQL("ledger_request_credits c", "c.id = NEW.request_credit_id") + `
END`},
		{"trg_per_cah_insert", `CREATE TRIGGER trg_per_cah_insert AFTER INSERT ON card_funded_account_holds
BEGIN
    ` + held("NEW") + `
END`},
		{"trg_per_cah_update", `CREATE TRIGGER trg_per_cah_update AFTER UPDATE OF latest_reason_id ON card_funded_account_holds
BEGIN
    ` + held("NEW") + `
END`},
		{"trg_per_cah_delete", `CREATE TRIGGER trg_per_cah_delete AFTER DELETE ON card_funded_account_holds
BEGIN
    ` + held("OLD") + `
END`},
		{"trg_per_sms_insert", `CREATE TRIGGER trg_per_sms_insert AFTER INSERT ON settlement_maturity_settings
WHEN NEW.min_age_seconds > 0 OR ` + marked + `
BEGIN
    ` + bumpEpoch + `
END`},
		{"trg_per_sms_update", `CREATE TRIGGER trg_per_sms_update AFTER UPDATE ON settlement_maturity_settings
WHEN OLD.min_age_seconds <> NEW.min_age_seconds OR ` + marked + `
BEGIN
    ` + bumpEpoch + `
END`},
		{"trg_per_sms_delete", `CREATE TRIGGER trg_per_sms_delete AFTER DELETE ON settlement_maturity_settings
WHEN OLD.min_age_seconds > 0 OR ` + marked + `
BEGIN
    ` + bumpEpoch + `
END`},
		{"trg_per_sms_lrc_settled", `CREATE TRIGGER trg_per_sms_lrc_settled AFTER UPDATE OF settled ON ledger_request_credits
WHEN OLD.settled IS NOT NEW.settled AND ` + settlementImmatureSQL("NEW", sqliteNowText) + `
BEGIN
    ` + earningsMarkBucketSQL("NEW.provider_id", "NEW.ts_utc") + `
END`},
	}
}

type maturityExecutor interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// ApplySettlementMaturity stores cfg's maturity periods for the payable view
// and the settlement selection. RunSettlement applies them too, inside its
// own transaction; the coordinator calls this at start and on reload so that
// displayed figures follow the configuration at once.
func (s *Store) ApplySettlementMaturity(ctx context.Context, cfg SettlementConfig) error {
	return s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		return applySettlementMaturityTx(ctx, conn, cfg)
	})
}

func applySettlementMaturityTx(ctx context.Context, q maturityExecutor, cfg SettlementConfig) error {
	minAge := int64(cfg.MinCreditAgeHours) * 3600
	cardHold := int64(cfg.CardFundedHoldHours) * 3600
	if minAge < 0 || cardHold < 0 {
		return errors.New("settlement maturity: periods must not be negative")
	}
	var curMin, curCard int64
	err := q.QueryRowContext(ctx, `SELECT min_age_seconds, card_funded_hold_seconds FROM settlement_maturity_settings WHERE id = 1`).Scan(&curMin, &curCard)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("settlement maturity: read settings: %w", err)
	}
	// An unchanged value is not written: every write resets the rollup cache.
	if curMin == minAge && curCard == cardHold {
		return nil
	}
	if _, err := q.ExecContext(ctx, `
INSERT INTO settlement_maturity_settings(id, min_age_seconds, card_funded_hold_seconds, updated_at_utc)
VALUES (1, ?, ?, `+sqliteNowText+`)
ON CONFLICT(id) DO UPDATE SET
    min_age_seconds = excluded.min_age_seconds,
    card_funded_hold_seconds = excluded.card_funded_hold_seconds,
    updated_at_utc = excluded.updated_at_utc`, minAge, cardHold); err != nil {
		return fmt.Errorf("settlement maturity: write settings: %w", err)
	}
	return nil
}

// waitingCredits are a provider's earned credits that are not payable yet.
// Credits an operator voided wait for nothing and are in neither sum.
type waitingCredits struct {
	// ageing credits wait for their period only; earliest is when the first of
	// them matures, "" when there is none.
	ageing   int64
	earliest string
	// held credits wait for an account's payment hold.
	held int64
}

// waitingCreditsInHour computes them for one hour bucket of the earnings
// rollup, through the (provider_id, settled, ts_utc) index.
func waitingCreditsInHour(ctx context.Context, q sqlQueryer, providerID, from, to string) (waitingCredits, error) {
	var out waitingCredits
	var earliest sql.NullString
	if err := q.QueryRowContext(ctx, `
SELECT COALESCE(SUM(CASE WHEN held THEN 0 ELSE provider_credits END), 0),
       COALESCE(SUM(CASE WHEN held THEN provider_credits ELSE 0 END), 0),
       MIN(CASE WHEN held THEN NULL ELSE matures_at END)
  FROM (
    SELECT lrc.provider_credits AS provider_credits,
           `+cardFundedHeldSQL("lrc")+` AS held,
           (SELECT `+settlementMaturesAtSQL("lrc", "sms")+` FROM settlement_maturity_settings sms WHERE sms.id = 1) AS matures_at
      FROM spec022_qualified_request_credits lrc
     WHERE lrc.provider_id = ?
       AND lrc.settled = 0
       AND `+sqliteTimeRange("lrc.ts_utc")+`
       AND `+settlementImmatureSQL("lrc", sqliteNowText)+`
       AND NOT `+cardFundedVoidedSQL("lrc")+`)`, providerID, from, to).Scan(&out.ageing, &out.held, &earliest); err != nil {
		return waitingCredits{}, fmt.Errorf("waiting credits: %w", err)
	}
	out.earliest = earliest.String
	return out, nil
}

// waitingCreditsMaxLag is how long a matured bucket may wait to be computed
// again before providerWaitingCredits stops answering. The refresher normally
// takes seconds.
const waitingCreditsMaxLag = "-5 minutes"

// providerWaitingCredits sums the last computed hour buckets of one provider,
// or of all when providerID is empty. Its cost follows the hours with work,
// not the number of credits, and the refresher bounds how old a value can be.
// ok is false while buckets still have to be computed after a reset, where only
// the newest hours may be missing, and when a credit matured longer ago than
// waitingCreditsMaxLag in a bucket that was not computed since: it is payable
// already and must not be shown as waiting too.
func (s *Store) providerWaitingCredits(ctx context.Context, providerID string) (out waitingCredits, ok bool, err error) {
	var earliest sql.NullString
	where, args := "", []any{}
	if providerID != "" {
		where, args = ` AND b.provider_id = ?`, []any{providerID}
	}
	err = s.reader().QueryRowContext(ctx, `
SELECT COALESCE(SUM(CASE WHEN b.computed_epoch = st.epoch THEN b.ageing_credits END), 0),
       COALESCE(SUM(CASE WHEN b.computed_epoch = st.epoch THEN b.held_credits END), 0),
       MIN(CASE WHEN b.computed_epoch = st.epoch AND b.ageing_credits > 0 THEN b.ageing_earliest_utc END),
       st.backfill_complete = 1 AND COALESCE(SUM(b.computed_epoch <> st.epoch
           AND (b.computed_epoch > 0 OR b.bucket_hour < strftime('%Y-%m-%dT%H', 'now', '-2 hours'))), 0) = 0
           AND COALESCE(SUM(b.stale_at_utc IS NOT NULL AND b.stale_at_utc <= strftime('%Y-%m-%dT%H:%M:%fZ', 'now', '`+waitingCreditsMaxLag+`')), 0) = 0
  FROM provider_earnings_rollup_state st
  LEFT JOIN provider_earnings_rollup_buckets b ON b.bucket_hour <> ''`+where+`
 WHERE st.id = 1`, args...).Scan(&out.ageing, &out.held, &earliest, &ok)
	if err != nil {
		return waitingCredits{}, false, fmt.Errorf("waiting credits: %w", err)
	}
	if earliest.Valid && earliest.String != "" {
		at, err := time.Parse(time.RFC3339Nano, earliest.String)
		if err != nil {
			return waitingCredits{}, false, fmt.Errorf("waiting credits: %w", err)
		}
		out.earliest = at.UTC().Format(time.RFC3339)
	}
	return out, ok, nil
}
