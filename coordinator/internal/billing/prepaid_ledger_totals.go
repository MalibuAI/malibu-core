package billing

import (
	"context"
	"database/sql"
	"fmt"
	"log"
	"math"
	"sort"
	"strings"
	"time"
)

// Per-account running totals of the charge, promo, deposit and attribution
// ledgers that prepaidBalance and the crypto-headroom attribution used to
// re-sum on every paid admit and close (SPEC-005 §2.1d item 2).
//
// Every column but unlogged_usdc_credits equals one SUM over a source table.
// All but supplier_attributed_credits are kept by AFTER triggers on that
// table, so each insert, update or delete changes the total in the same
// transaction as the row, whichever code path writes it. Each trigger reads
// and writes only its own row and prepaid_ledger_totals: a trigger that named
// another source table would make SQLite's table-rebuild RENAME fail.
// supplier_attributed_credits sums routed_charge_suppliers joined to its
// routed charge's account; routed_charge_suppliers is append-only (BEFORE
// UPDATE/DELETE abort) and CloseRoutedHold, its only writer, adds the
// attribution in the same transaction (addSupplierAttributedTx).
// unlogged_usdc_credits is the USDC of routed and media
// settlements whose promo share was zero: those no longer write a
// promo_credit_charges row, and settlePromoHoldTx adds their USDC here
// instead, in the same transaction. It is derivable from the charge tables
// past the watermarks in prepaid_ledger_totals_meta (see
// prepaidLedgerUnloggedExpectedSQL).
//
// An integer overflow fails the write (CHECK typeof = 'integer'), as the
// old SUM raised "integer overflow", instead of storing a REAL.
//
// The triggers are versioned by name. Startup rebuilds the table from the
// source rows whenever any trigger of the current version is missing, which
// covers a first run, a table rebuild that dropped a trigger, and a database
// written by an older binary after its triggers were lost.
const prepaidLedgerTotalsSchema = `
CREATE TABLE IF NOT EXISTS prepaid_ledger_totals (
    account_id TEXT PRIMARY KEY,
    routed_prepaid_gross_credits INTEGER NOT NULL DEFAULT 0 CHECK(typeof(routed_prepaid_gross_credits) = 'integer'),
    media_prepaid_gross_credits INTEGER NOT NULL DEFAULT 0 CHECK(typeof(media_prepaid_gross_credits) = 'integer'),
    routed_promo_credits INTEGER NOT NULL DEFAULT 0 CHECK(typeof(routed_promo_credits) = 'integer'),
    media_promo_credits INTEGER NOT NULL DEFAULT 0 CHECK(typeof(media_promo_credits) = 'integer'),
    promo_usdc_credits INTEGER NOT NULL DEFAULT 0 CHECK(typeof(promo_usdc_credits) = 'integer'),
    unlogged_usdc_credits INTEGER NOT NULL DEFAULT 0 CHECK(typeof(unlogged_usdc_credits) = 'integer'),
    crypto_paid_credits INTEGER NOT NULL DEFAULT 0 CHECK(typeof(crypto_paid_credits) = 'integer'),
    affiliate_attributed_credits INTEGER NOT NULL DEFAULT 0 CHECK(typeof(affiliate_attributed_credits) = 'integer'),
    supplier_attributed_credits INTEGER NOT NULL DEFAULT 0 CHECK(typeof(supplier_attributed_credits) = 'integer')
) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS prepaid_ledger_totals_meta (
    name TEXT PRIMARY KEY,
    value INTEGER NOT NULL
) WITHOUT ROWID;`

// prepaidLedgerTotalsVersion names the trigger set below. Change it whenever
// a trigger body changes so startup rebuilds the totals.
const prepaidLedgerTotalsVersion = 1

// prepaidLedgerTotalsColumns are the counter columns in table order.
var prepaidLedgerTotalsColumns = []string{
	"routed_prepaid_gross_credits",
	"media_prepaid_gross_credits",
	"routed_promo_credits",
	"media_promo_credits",
	"promo_usdc_credits",
	"unlogged_usdc_credits",
	"crypto_paid_credits",
	"affiliate_attributed_credits",
	"supplier_attributed_credits",
}

// plTotalsAdd is one upsert that adds the given column deltas to an account's
// totals row. account and each delta are SQL expressions over NEW/OLD.
func plTotalsAdd(account string, deltas map[string]string) string {
	cols := make([]string, 0, len(deltas))
	vals := make([]string, 0, len(deltas))
	sets := make([]string, 0, len(deltas))
	for _, c := range prepaidLedgerTotalsColumns {
		d, ok := deltas[c]
		if !ok {
			continue
		}
		cols = append(cols, c)
		vals = append(vals, d)
		sets = append(sets, c+" = "+c+" + excluded."+c)
	}
	return `INSERT INTO prepaid_ledger_totals (account_id, ` + strings.Join(cols, ", ") + `)
    VALUES (` + account + `, ` + strings.Join(vals, ", ") + `)
    ON CONFLICT(account_id) DO UPDATE SET ` + strings.Join(sets, ", ") + `;`
}

type plTrigger struct {
	name, table, event, when, body string
}

func neg(expr string) string { return "-(" + expr + ")" }

// prepaidLedgerTotalsTriggers are the triggers that keep prepaid_ledger_totals
// equal to its source sums. Rows that add nothing are skipped so a
// zero-amount write costs no totals write.
func prepaidLedgerTotalsTriggers() []plTrigger {
	const v = "plt1_"
	routedGross := func(r string) string {
		return "CASE WHEN " + r + ".funding = 'prepaid' THEN " + r + ".gross_credits ELSE 0 END"
	}
	mediaGross := routedGross
	promoBy := func(r, source string) string {
		return "CASE WHEN " + r + ".source_type = '" + source + "' THEN " + r + ".promo_credits ELSE 0 END"
	}
	crypto := func(r string) string {
		return "CASE WHEN " + r + ".status = 'credited' AND " + r + ".payer <> 'stripe' THEN " + r + ".amount_credits ELSE 0 END"
	}
	affiliate := func(r string) string {
		return "CASE WHEN " + r + ".status <> 'void' THEN " + r + ".paid_spend_credits ELSE 0 END"
	}
	pcc := func(r string, sign func(string) string) string {
		return plTotalsAdd(r+".account_id", map[string]string{
			"routed_promo_credits": sign(promoBy(r, "routed")),
			"media_promo_credits":  sign(promoBy(r, "media")),
			"promo_usdc_credits":   sign(r + ".usdc_credits"),
		})
	}
	id := func(s string) string { return s }
	return []plTrigger{
		// routed_billing_charges: prepaid gross.
		{v + "rbc_ins", "routed_billing_charges", "INSERT", routedGross("NEW") + " <> 0",
			plTotalsAdd("NEW.account_id", map[string]string{"routed_prepaid_gross_credits": routedGross("NEW")})},
		{v + "rbc_upd", "routed_billing_charges", "UPDATE",
			"OLD.account_id IS NOT NEW.account_id OR " + routedGross("OLD") + " IS NOT " + routedGross("NEW"),
			plTotalsAdd("OLD.account_id", map[string]string{"routed_prepaid_gross_credits": neg(routedGross("OLD"))}) + "\n" +
				plTotalsAdd("NEW.account_id", map[string]string{"routed_prepaid_gross_credits": routedGross("NEW")})},
		{v + "rbc_del", "routed_billing_charges", "DELETE", routedGross("OLD") + " <> 0",
			plTotalsAdd("OLD.account_id", map[string]string{"routed_prepaid_gross_credits": neg(routedGross("OLD"))})},

		// media_billing_charges: prepaid gross.
		{v + "mbc_ins", "media_billing_charges", "INSERT", mediaGross("NEW") + " <> 0",
			plTotalsAdd("NEW.account_id", map[string]string{"media_prepaid_gross_credits": mediaGross("NEW")})},
		{v + "mbc_upd", "media_billing_charges", "UPDATE",
			"OLD.account_id IS NOT NEW.account_id OR " + mediaGross("OLD") + " IS NOT " + mediaGross("NEW"),
			plTotalsAdd("OLD.account_id", map[string]string{"media_prepaid_gross_credits": neg(mediaGross("OLD"))}) + "\n" +
				plTotalsAdd("NEW.account_id", map[string]string{"media_prepaid_gross_credits": mediaGross("NEW")})},
		{v + "mbc_del", "media_billing_charges", "DELETE", mediaGross("OLD") + " <> 0",
			plTotalsAdd("OLD.account_id", map[string]string{"media_prepaid_gross_credits": neg(mediaGross("OLD"))})},

		// promo_credit_charges: routed and media promo, and USDC of every
		// source type. The settle upsert fires INSERT or UPDATE.
		{v + "pcc_ins", "promo_credit_charges", "INSERT", "NEW.promo_credits <> 0 OR NEW.usdc_credits <> 0", pcc("NEW", id)},
		{v + "pcc_upd", "promo_credit_charges", "UPDATE", "", pcc("OLD", neg) + "\n" + pcc("NEW", id)},
		{v + "pcc_del", "promo_credit_charges", "DELETE", "", pcc("OLD", neg)},
		// A routed or media promo row is never deleted: unlogged USDC is
		// derived from its absence (prepaidLedgerUnloggedExpectedSQL).
		{v + "pcc_del_guard", "promo_credit_charges", "DELETE", "OLD.source_type IN ('routed', 'media')",
			"SELECT RAISE(ABORT, 'routed and media promo_credit_charges rows are append-only');"},

		// prepaid_payments: credited non-Stripe deposits.
		{v + "pp_ins", "prepaid_payments", "INSERT", crypto("NEW") + " <> 0",
			plTotalsAdd("NEW.account_id", map[string]string{"crypto_paid_credits": crypto("NEW")})},
		{v + "pp_upd", "prepaid_payments", "UPDATE",
			"OLD.account_id IS NOT NEW.account_id OR " + crypto("OLD") + " IS NOT " + crypto("NEW"),
			plTotalsAdd("OLD.account_id", map[string]string{"crypto_paid_credits": neg(crypto("OLD"))}) + "\n" +
				plTotalsAdd("NEW.account_id", map[string]string{"crypto_paid_credits": crypto("NEW")})},
		{v + "pp_del", "prepaid_payments", "DELETE", crypto("OLD") + " <> 0",
			plTotalsAdd("OLD.account_id", map[string]string{"crypto_paid_credits": neg(crypto("OLD"))})},

		// affiliate_ledger: non-void paid spend, keyed by the referred
		// (buyer) account.
		{v + "al_ins", "affiliate_ledger", "INSERT", affiliate("NEW") + " <> 0",
			plTotalsAdd("NEW.referred_account_id", map[string]string{"affiliate_attributed_credits": affiliate("NEW")})},
		{v + "al_upd", "affiliate_ledger", "UPDATE",
			"OLD.referred_account_id IS NOT NEW.referred_account_id OR " + affiliate("OLD") + " IS NOT " + affiliate("NEW"),
			plTotalsAdd("OLD.referred_account_id", map[string]string{"affiliate_attributed_credits": neg(affiliate("OLD"))}) + "\n" +
				plTotalsAdd("NEW.referred_account_id", map[string]string{"affiliate_attributed_credits": affiliate("NEW")})},
		{v + "al_del", "affiliate_ledger", "DELETE", affiliate("OLD") + " <> 0",
			plTotalsAdd("OLD.referred_account_id", map[string]string{"affiliate_attributed_credits": neg(affiliate("OLD"))})},
	}
}

func (t plTrigger) ddl() string {
	when := ""
	if t.when != "" {
		when = " WHEN " + t.when
	}
	return "CREATE TRIGGER " + t.name + " AFTER " + t.event + " ON " + t.table + " FOR EACH ROW" + when + " BEGIN\n" + t.body + "\nEND"
}

// prepaidLedgerUnloggedExpectedSQL derives unlogged_usdc_credits per account:
// prepaid routed and media charges past the watermarks that have no
// promo_credit_charges row. Every such charge settled with zero promo, so its
// USDC equals its gross (settlePromoHoldTx). This relies on request_id being
// UNIQUE in both charge tables (one settlement per request): a later promo
// row for the same request would hide an earlier zero-promo charge.
const prepaidLedgerUnloggedExpectedSQL = `
SELECT account_id, SUM(gross) AS unlogged FROM (
    SELECT rc.account_id, rc.gross_credits AS gross
      FROM routed_billing_charges rc
     WHERE rc.charge_id > ?1 AND rc.funding = 'prepaid' AND rc.gross_credits <> 0
       AND NOT EXISTS (SELECT 1 FROM promo_credit_charges p WHERE p.account_id = rc.account_id AND p.request_id = rc.request_id AND p.source_type = 'routed')
    UNION ALL
    SELECT mc.account_id, mc.gross_credits
      FROM media_billing_charges mc
     WHERE mc.charge_id > ?2 AND mc.funding = 'prepaid' AND mc.gross_credits <> 0
       AND NOT EXISTS (SELECT 1 FROM promo_credit_charges p WHERE p.account_id = mc.account_id AND p.request_id = mc.request_id AND p.source_type = 'media')
) GROUP BY account_id`

// prepaidLedgerExpectedSQL recomputes every totals column from the source
// tables with the sums prepaidBalance and cryptoAttributionTx used before the
// counters existed.
const prepaidLedgerExpectedSQL = `
SELECT account_id,
       SUM(rg), SUM(mg), SUM(rp), SUM(mp), SUM(pu), SUM(ul), SUM(cp), SUM(aa), SUM(sa)
  FROM (
    SELECT account_id, SUM(gross_credits) AS rg, 0 AS mg, 0 AS rp, 0 AS mp, 0 AS pu, 0 AS ul, 0 AS cp, 0 AS aa, 0 AS sa
      FROM routed_billing_charges WHERE funding = 'prepaid' GROUP BY account_id
    UNION ALL
    SELECT account_id, 0, SUM(gross_credits), 0, 0, 0, 0, 0, 0, 0
      FROM media_billing_charges WHERE funding = 'prepaid' GROUP BY account_id
    UNION ALL
    SELECT account_id, 0, 0,
           SUM(CASE WHEN source_type = 'routed' THEN promo_credits ELSE 0 END),
           SUM(CASE WHEN source_type = 'media' THEN promo_credits ELSE 0 END),
           SUM(usdc_credits), 0, 0, 0, 0
      FROM promo_credit_charges GROUP BY account_id
    UNION ALL
    SELECT account_id, 0, 0, 0, 0, 0, unlogged, 0, 0, 0 FROM (` + prepaidLedgerUnloggedExpectedSQL + `)
    UNION ALL
    SELECT account_id, 0, 0, 0, 0, 0, 0, SUM(amount_credits), 0, 0
      FROM prepaid_payments WHERE status = 'credited' AND payer <> 'stripe' GROUP BY account_id
    UNION ALL
    SELECT referred_account_id, 0, 0, 0, 0, 0, 0, 0, SUM(paid_spend_credits), 0
      FROM affiliate_ledger WHERE status <> 'void' GROUP BY referred_account_id
    UNION ALL
    SELECT rc.account_id, 0, 0, 0, 0, 0, 0, 0, 0, SUM(rcs.eligible_usdc_credits)
      FROM routed_charge_suppliers rcs JOIN routed_billing_charges rc ON rc.charge_id = rcs.charge_id
     GROUP BY rc.account_id
  )
 GROUP BY account_id`

// prepaidLedgerTotalsSourceTables must all exist before the triggers can be
// created; migrate creates them in ensureAllowanceTables.
var prepaidLedgerTotalsSourceTables = []string{
	"routed_billing_charges", "media_billing_charges", "promo_credit_charges",
	"prepaid_payments", "affiliate_ledger", "routed_charge_suppliers",
}

// ensurePrepaidLedgerTotals creates the totals table and, when any trigger of
// the current version is missing, rebuilds the totals from the source tables
// and installs the triggers, all in one write transaction so no charge can
// land between the backfill and the triggers.
func (s *Store) ensurePrepaidLedgerTotals(ctx context.Context) error {
	if _, err := s.db.ExecContext(ctx, prepaidLedgerTotalsSchema); err != nil {
		return fmt.Errorf("prepaid ledger totals: schema: %w", err)
	}
	triggers := prepaidLedgerTotalsTriggers()
	return s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		for _, t := range prepaidLedgerTotalsSourceTables {
			ok, err := tableExistsTx(ctx, conn, t)
			if err != nil {
				return err
			}
			if !ok {
				return fmt.Errorf("prepaid ledger totals: source table %s missing", t)
			}
		}
		present, err := prepaidLedgerTriggersPresent(ctx, conn, triggers)
		if err != nil {
			return err
		}
		if present {
			return nil
		}
		started := time.Now()
		accounts, err := rebuildPrepaidLedgerTotalsTx(ctx, conn, triggers)
		if err != nil {
			return err
		}
		log.Printf("prepaid ledger totals: rebuilt v%d for %d accounts in %s", prepaidLedgerTotalsVersion, accounts, time.Since(started).Round(time.Millisecond))
		return nil
	})
}

// installedPrepaidLedgerTriggers counts the current-version triggers that
// exist on their own table: a RENAME of a source table carries its triggers
// to the renamed table, and those do not count.
func installedPrepaidLedgerTriggers(ctx context.Context, q allowanceDB, triggers []plTrigger) (int, error) {
	names := make([]any, 0, len(triggers))
	marks := make([]string, 0, len(triggers))
	want := make(map[string]string, len(triggers))
	for _, t := range triggers {
		names = append(names, t.name)
		marks = append(marks, "?")
		want[t.name] = t.table
	}
	rows, err := q.QueryContext(ctx, `SELECT name, tbl_name FROM sqlite_master WHERE type = 'trigger' AND name IN (`+strings.Join(marks, ",")+`)`, names...)
	if err != nil {
		return 0, fmt.Errorf("prepaid ledger totals: list triggers: %w", err)
	}
	defer func() { _ = rows.Close() }()
	n := 0
	for rows.Next() {
		var name, table string
		if err := rows.Scan(&name, &table); err != nil {
			return 0, err
		}
		if want[name] == table {
			n++
		}
	}
	return n, rows.Err()
}

func prepaidLedgerTriggersPresent(ctx context.Context, conn *sql.Conn, triggers []plTrigger) (bool, error) {
	n, err := installedPrepaidLedgerTriggers(ctx, conn, triggers)
	if err != nil {
		return false, err
	}
	// version must match; force_rebuild is the operator's rebuild request
	// (INSERT INTO prepaid_ledger_totals_meta VALUES ('force_rebuild', 1));
	// supplier rows past supplier_watermark were written by a binary that
	// did not add them to supplier_attributed_credits (a rollback window).
	var version, force, supplierWM, supplierMax int64
	if err := conn.QueryRowContext(ctx, `
SELECT COALESCE((SELECT value FROM prepaid_ledger_totals_meta WHERE name = 'version'), 0),
       COALESCE((SELECT value FROM prepaid_ledger_totals_meta WHERE name = 'force_rebuild'), 0),
       COALESCE((SELECT value FROM prepaid_ledger_totals_meta WHERE name = 'supplier_watermark'), 0),
       COALESCE((SELECT MAX(charge_id) FROM routed_charge_suppliers), 0)`).Scan(&version, &force, &supplierWM, &supplierMax); err != nil {
		return false, fmt.Errorf("prepaid ledger totals: meta: %w", err)
	}
	if force != 0 {
		log.Printf("prepaid ledger totals: rebuild requested (force_rebuild)")
	}
	if supplierMax > supplierWM {
		log.Printf("prepaid ledger totals: supplier attributions past the watermark were written without the total; rebuilding")
	}
	return n == len(triggers) && version == prepaidLedgerTotalsVersion && force == 0 && supplierMax <= supplierWM, nil
}

// rebuildPrepaidLedgerTotalsTx drops every plt trigger, recomputes the totals
// and reinstalls the triggers. Watermarks already recorded are kept so
// unlogged USDC written since the first build is recounted; a first build
// sets them to the current highest charge ids (nothing unlogged yet).
func rebuildPrepaidLedgerTotalsTx(ctx context.Context, conn *sql.Conn, triggers []plTrigger) (int64, error) {
	rows, err := conn.QueryContext(ctx, `SELECT name FROM sqlite_master WHERE type = 'trigger' AND name GLOB 'plt[0-9]*_*'`)
	if err != nil {
		return 0, fmt.Errorf("prepaid ledger totals: list old triggers: %w", err)
	}
	var old []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			_ = rows.Close()
			return 0, err
		}
		old = append(old, name)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return 0, err
	}
	_ = rows.Close()
	for _, name := range old {
		if _, err := conn.ExecContext(ctx, `DROP TRIGGER IF EXISTS "`+strings.ReplaceAll(name, `"`, `""`)+`"`); err != nil {
			return 0, fmt.Errorf("prepaid ledger totals: drop trigger %s: %w", name, err)
		}
	}
	for _, mark := range []struct{ name, table string }{
		{"routed_watermark", "routed_billing_charges"},
		{"media_watermark", "media_billing_charges"},
	} {
		if _, err := conn.ExecContext(ctx, `
INSERT INTO prepaid_ledger_totals_meta (name, value)
SELECT ?, COALESCE(MAX(charge_id), 0) FROM `+mark.table+` WHERE true
ON CONFLICT(name) DO NOTHING`, mark.name); err != nil {
			return 0, fmt.Errorf("prepaid ledger totals: watermark %s: %w", mark.name, err)
		}
	}
	routedWM, mediaWM, err := prepaidLedgerWatermarksTx(ctx, conn)
	if err != nil {
		return 0, err
	}
	if _, err := conn.ExecContext(ctx, `DELETE FROM prepaid_ledger_totals`); err != nil {
		return 0, fmt.Errorf("prepaid ledger totals: clear: %w", err)
	}
	res, err := conn.ExecContext(ctx, `
INSERT INTO prepaid_ledger_totals (account_id, `+strings.Join(prepaidLedgerTotalsColumns, ", ")+`)
SELECT * FROM (`+prepaidLedgerExpectedSQL+`)`, routedWM, mediaWM)
	if err != nil {
		return 0, fmt.Errorf("prepaid ledger totals: backfill: %w", err)
	}
	accounts, _ := res.RowsAffected()
	for _, t := range triggers {
		if _, err := conn.ExecContext(ctx, t.ddl()); err != nil {
			return 0, fmt.Errorf("prepaid ledger totals: create trigger %s: %w", t.name, err)
		}
	}
	if _, err := conn.ExecContext(ctx, `
INSERT INTO prepaid_ledger_totals_meta (name, value) VALUES ('version', ?)
ON CONFLICT(name) DO UPDATE SET value = excluded.value`, prepaidLedgerTotalsVersion); err != nil {
		return 0, fmt.Errorf("prepaid ledger totals: version: %w", err)
	}
	if _, err := conn.ExecContext(ctx, `
INSERT INTO prepaid_ledger_totals_meta (name, value)
SELECT 'supplier_watermark', COALESCE(MAX(charge_id), 0) FROM routed_charge_suppliers WHERE true
ON CONFLICT(name) DO UPDATE SET value = excluded.value`); err != nil {
		return 0, fmt.Errorf("prepaid ledger totals: supplier watermark: %w", err)
	}
	if _, err := conn.ExecContext(ctx, `DELETE FROM prepaid_ledger_totals_meta WHERE name = 'force_rebuild'`); err != nil {
		return 0, fmt.Errorf("prepaid ledger totals: clear force_rebuild: %w", err)
	}
	return accounts, nil
}

func prepaidLedgerWatermarksTx(ctx context.Context, q allowanceDB) (routed, media int64, err error) {
	if err := q.QueryRowContext(ctx, `
SELECT COALESCE((SELECT value FROM prepaid_ledger_totals_meta WHERE name = 'routed_watermark'), 0),
       COALESCE((SELECT value FROM prepaid_ledger_totals_meta WHERE name = 'media_watermark'), 0)`).Scan(&routed, &media); err != nil {
		return 0, 0, fmt.Errorf("prepaid ledger totals: watermarks: %w", err)
	}
	return routed, media, nil
}

// addUnloggedUSDCTx records the USDC of a zero-promo routed or media
// settlement that wrote no promo_credit_charges row.
func addUnloggedUSDCTx(ctx context.Context, q allowanceDB, accountID string, usdc int64) error {
	if usdc == 0 {
		return nil
	}
	if _, err := q.ExecContext(ctx, `
INSERT INTO prepaid_ledger_totals (account_id, unlogged_usdc_credits) VALUES (?, ?)
ON CONFLICT(account_id) DO UPDATE SET unlogged_usdc_credits = unlogged_usdc_credits + excluded.unlogged_usdc_credits`, accountID, usdc); err != nil {
		return fmt.Errorf("prepaid ledger totals: unlogged usdc: %w", err)
	}
	return nil
}

// addSupplierAttributedTx adds a routed_charge_suppliers row's eligible USDC
// to the buyer account of its routed charge, and advances supplier_watermark
// to its charge_id (zero amounts included) so startup can tell rows written
// by a binary that kept no total.
func addSupplierAttributedTx(ctx context.Context, q allowanceDB, buyerAccountID string, chargeID, eligibleUSDC int64) error {
	if _, err := q.ExecContext(ctx, `
INSERT INTO prepaid_ledger_totals_meta (name, value) VALUES ('supplier_watermark', ?)
ON CONFLICT(name) DO UPDATE SET value = MAX(value, excluded.value)`, chargeID); err != nil {
		return fmt.Errorf("prepaid ledger totals: supplier watermark: %w", err)
	}
	if eligibleUSDC == 0 {
		return nil
	}
	if _, err := q.ExecContext(ctx, `
INSERT INTO prepaid_ledger_totals (account_id, supplier_attributed_credits) VALUES (?, ?)
ON CONFLICT(account_id) DO UPDATE SET supplier_attributed_credits = supplier_attributed_credits + excluded.supplier_attributed_credits`, buyerAccountID, eligibleUSDC); err != nil {
		return fmt.Errorf("prepaid ledger totals: supplier attribution: %w", err)
	}
	return nil
}

// PrepaidLedgerDrift is the result of comparing prepaid_ledger_totals with
// the sums it replaces.
type PrepaidLedgerDrift struct {
	Accounts        int64 // accounts checked (union of totals rows and source rows)
	Drifted         int64 // accounts whose totals differ in any column
	Columns         map[string]int64
	MissingTriggers int // counter triggers of the current version not installed
}

// prepaidLedgerAccountSources lists every table that contributes an account to
// the drift check. routed_charge_suppliers joins routed_billing_charges on
// charge_id, so every account it can contribute is already present in
// routed_billing_charges. Every listed column is NOT NULL TEXT indexed as the
// leading key with BINARY collation.
var prepaidLedgerAccountSources = []struct {
	table string
	col   string
}{
	{"prepaid_ledger_totals", "account_id"},
	{"routed_billing_charges", "account_id"},
	{"media_billing_charges", "account_id"},
	{"promo_credit_charges", "account_id"},
	{"prepaid_payments", "account_id"},
	{"affiliate_ledger", "referred_account_id"},
}

// prepaidLedgerCheckAccountSQL reads one account's stored totals alongside the
// recomputed source sums in the caller's read snapshot so concurrent writes
// that commit before or after the snapshot never produce false-positive drift.
// Unlogged routed and media sums are returned separately so overflow is checked
// explicitly in Go instead of promoting to REAL in SQLite.
const prepaidLedgerCheckAccountSQL = `
SELECT COALESCE(t.routed_prepaid_gross_credits, 0),
       COALESCE(t.media_prepaid_gross_credits, 0),
       COALESCE(t.routed_promo_credits, 0),
       COALESCE(t.media_promo_credits, 0),
       COALESCE(t.promo_usdc_credits, 0),
       COALESCE(t.unlogged_usdc_credits, 0),
       COALESCE(t.crypto_paid_credits, 0),
       COALESCE(t.affiliate_attributed_credits, 0),
       COALESCE(t.supplier_attributed_credits, 0),
       COALESCE((SELECT SUM(gross_credits) FROM routed_billing_charges WHERE account_id = ?1 AND funding = 'prepaid'), 0),
       COALESCE((SELECT SUM(gross_credits) FROM media_billing_charges WHERE account_id = ?1 AND funding = 'prepaid'), 0),
       COALESCE(p.routed_promo, 0),
       COALESCE(p.media_promo, 0),
       COALESCE(p.promo_usdc, 0),
       COALESCE((SELECT SUM(rc.gross_credits) FROM routed_billing_charges rc
                  WHERE rc.account_id = ?1 AND rc.charge_id > ?2 AND rc.funding = 'prepaid' AND rc.gross_credits <> 0
                    AND NOT EXISTS (SELECT 1 FROM promo_credit_charges pc
                                     WHERE pc.account_id = rc.account_id AND pc.request_id = rc.request_id AND pc.source_type = 'routed')), 0),
       COALESCE((SELECT SUM(mc.gross_credits) FROM media_billing_charges mc
                  WHERE mc.account_id = ?1 AND mc.charge_id > ?3 AND mc.funding = 'prepaid' AND mc.gross_credits <> 0
                    AND NOT EXISTS (SELECT 1 FROM promo_credit_charges pc
                                     WHERE pc.account_id = mc.account_id AND pc.request_id = mc.request_id AND pc.source_type = 'media')), 0),
       COALESCE((SELECT SUM(amount_credits) FROM prepaid_payments WHERE account_id = ?1 AND status = 'credited' AND payer <> 'stripe'), 0),
       COALESCE((SELECT SUM(paid_spend_credits) FROM affiliate_ledger WHERE referred_account_id = ?1 AND status <> 'void'), 0),
       COALESCE((SELECT SUM(rcs.eligible_usdc_credits) FROM routed_billing_charges rc
                   JOIN routed_charge_suppliers rcs ON rcs.charge_id = rc.charge_id
                  WHERE rc.account_id = ?1), 0)
  FROM (SELECT 1) AS _
  LEFT JOIN prepaid_ledger_totals t ON t.account_id = ?1
  LEFT JOIN (
      SELECT SUM(CASE WHEN source_type = 'routed' THEN promo_credits ELSE 0 END) AS routed_promo,
             SUM(CASE WHEN source_type = 'media' THEN promo_credits ELSE 0 END) AS media_promo,
             SUM(usdc_credits) AS promo_usdc
        FROM promo_credit_charges
       WHERE account_id = ?1
  ) p ON 1 = 1`

// CheckPrepaidLedgerTotals recomputes every total from the source tables using
// keyset-paginated per-account chunks and counts accounts whose stored totals
// differ. Each chunk runs inside its own short read-only snapshot so every
// account's stored totals, watermarks, and source sums are compared atomically
// without false-positive drift from concurrent writes, while releasing the WAL
// read snapshot and yielding cooperatively between chunks so WAL checkpoints
// and writers can progress.
//
// Note: an account inserted strictly behind the ascending keyset cursor after
// its chunk finishes is picked up on the next periodic run.
func (s *Store) CheckPrepaidLedgerTotals(ctx context.Context) (PrepaidLedgerDrift, error) {
	out := PrepaidLedgerDrift{Columns: map[string]int64{}}
	all := prepaidLedgerTotalsTriggers()
	chunkSize := prepaidLedgerCheckChunkAccounts
	if chunkSize <= 0 {
		chunkSize = 64
	}
	hasCursor := false
	cursor := ""
	checkedTriggers := false
	for {
		if err := ctx.Err(); err != nil {
			return out, err
		}
		last, hasMore, err := s.checkPrepaidLedgerChunk(ctx, &out, all, hasCursor, cursor, chunkSize, !checkedTriggers)
		if err != nil {
			return out, err
		}
		checkedTriggers = true
		if !hasMore {
			return out, nil
		}
		if hasCursor && last <= cursor {
			return out, fmt.Errorf("prepaid ledger totals check: non-monotonic keyset cursor")
		}
		hasCursor = true
		cursor = last
		if prepaidLedgerCheckBeforeYield != nil {
			prepaidLedgerCheckBeforeYield()
		}
		if prepaidLedgerCheckYield > 0 {
			timer := time.NewTimer(prepaidLedgerCheckYield)
			select {
			case <-ctx.Done():
				timer.Stop()
				return out, ctx.Err()
			case <-timer.C:
			}
		}
	}
}

func (s *Store) checkPrepaidLedgerChunk(
	ctx context.Context,
	out *PrepaidLedgerDrift,
	all []plTrigger,
	hasCursor bool,
	cursor string,
	chunkSize int,
	checkTriggers bool,
) (lastAccount string, hasMore bool, err error) {
	db := s.reader()
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return "", false, fmt.Errorf("prepaid ledger totals check: begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if checkTriggers {
		installed, err := installedPrepaidLedgerTriggers(ctx, tx, all)
		if err != nil {
			return "", false, err
		}
		out.MissingTriggers = len(all) - installed
	}
	routedWM, mediaWM, err := prepaidLedgerWatermarksTx(ctx, tx)
	if err != nil {
		return "", false, err
	}
	accounts, anyHitLimit, err := nextPrepaidLedgerAccountsTx(ctx, tx, hasCursor, cursor, chunkSize)
	if err != nil {
		return "", false, err
	}
	if len(accounts) == 0 {
		return "", false, nil
	}
	if len(accounts) > chunkSize {
		accounts = accounts[:chunkSize]
		hasMore = true
	} else if anyHitLimit {
		hasMore = true
	}

	stmt, err := tx.PrepareContext(ctx, prepaidLedgerCheckAccountSQL)
	if err != nil {
		return "", false, fmt.Errorf("prepaid ledger totals check: prepare: %w", err)
	}
	defer func() { _ = stmt.Close() }()

	var stored [9]int64
	var exp [9]int64
	for _, acct := range accounts {
		if err := ctx.Err(); err != nil {
			return "", false, err
		}
		var routedUnlogged, mediaUnlogged int64
		if err := stmt.QueryRowContext(ctx, acct, routedWM, mediaWM).Scan(
			&stored[0], &stored[1], &stored[2], &stored[3], &stored[4], &stored[5], &stored[6], &stored[7], &stored[8],
			&exp[0], &exp[1], &exp[2], &exp[3], &exp[4], &routedUnlogged, &mediaUnlogged, &exp[6], &exp[7], &exp[8],
		); err != nil {
			return "", false, fmt.Errorf("prepaid ledger totals check: scan account: %w", err)
		}
		if (mediaUnlogged > 0 && routedUnlogged > math.MaxInt64-mediaUnlogged) ||
			(mediaUnlogged < 0 && routedUnlogged < math.MinInt64-mediaUnlogged) {
			return "", false, fmt.Errorf("prepaid ledger totals check: unlogged usdc integer overflow")
		}
		exp[5] = routedUnlogged + mediaUnlogged
		out.Accounts++
		drifted := false
		for i, col := range prepaidLedgerTotalsColumns {
			if stored[i] != exp[i] {
				drifted = true
				out.Columns[col]++
			}
		}
		if drifted {
			out.Drifted++
		}
	}
	return accounts[len(accounts)-1], hasMore, nil
}

// nextPrepaidLedgerAccountsTx returns the sorted distinct account IDs strictly
// greater than cursor (or from the start when hasCursor is false) across all
// prepaid ledger source tables using loose index scans (recursive CTE skip
// scans) so heavy accounts with millions of rows cost one B-tree seek per
// distinct account instead of scanning duplicates.
func nextPrepaidLedgerAccountsTx(ctx context.Context, tx *sql.Tx, hasCursor bool, cursor string, limit int) ([]string, bool, error) {
	seen := make(map[string]struct{}, limit*2)
	anyHitLimit := false
	for _, src := range prepaidLedgerAccountSources {
		var (
			rows *sql.Rows
			err  error
		)
		if !hasCursor {
			q := `WITH RECURSIVE next_acct(acct) AS (
    SELECT (SELECT MIN(` + src.col + `) FROM ` + src.table + `)
    UNION ALL
    SELECT (SELECT MIN(` + src.col + `) FROM ` + src.table + ` WHERE ` + src.col + ` > acct)
      FROM next_acct
     WHERE acct IS NOT NULL
     LIMIT ?1
)
SELECT acct FROM next_acct WHERE acct IS NOT NULL`
			rows, err = tx.QueryContext(ctx, q, limit)
		} else {
			q := `WITH RECURSIVE next_acct(acct) AS (
    SELECT (SELECT MIN(` + src.col + `) FROM ` + src.table + ` WHERE ` + src.col + ` > ?1)
    UNION ALL
    SELECT (SELECT MIN(` + src.col + `) FROM ` + src.table + ` WHERE ` + src.col + ` > acct)
      FROM next_acct
     WHERE acct IS NOT NULL
     LIMIT ?2
)
SELECT acct FROM next_acct WHERE acct IS NOT NULL`
			rows, err = tx.QueryContext(ctx, q, cursor, limit)
		}
		if err != nil {
			return nil, false, fmt.Errorf("prepaid ledger totals check: list accounts %s: %w", src.table, err)
		}
		count := 0
		for rows.Next() {
			var acct string
			if err := rows.Scan(&acct); err != nil {
				_ = rows.Close()
				return nil, false, fmt.Errorf("prepaid ledger totals check: scan account %s: %w", src.table, err)
			}
			seen[acct] = struct{}{}
			count++
		}
		rowErr := rows.Err()
		_ = rows.Close()
		if rowErr != nil {
			return nil, false, fmt.Errorf("prepaid ledger totals check: iterate accounts %s: %w", src.table, rowErr)
		}
		if count >= limit {
			anyHitLimit = true
		}
	}
	if len(seen) == 0 {
		return nil, false, nil
	}
	out := make([]string, 0, len(seen))
	for acct := range seen {
		out = append(out, acct)
	}
	sort.Strings(out)
	return out, anyHitLimit, nil
}

// prepaidLedgerCheckTimeout bounds one drift check so a slow scan never
// holds a reader snapshot (and the WAL) for long.
const (
	prepaidLedgerCheckTimeout       = 15 * time.Minute
	defaultPrepaidLedgerCheckChunks = 64
)

var (
	// prepaidLedgerCheckChunkAccounts bounds the number of accounts checked
	// per read-only snapshot. Overridable in tests.
	prepaidLedgerCheckChunkAccounts = defaultPrepaidLedgerCheckChunks
	// prepaidLedgerCheckYield pauses cooperatively between chunk snapshots so
	// SQLite WAL checkpoints and concurrent writers can progress. Overridable
	// in tests.
	prepaidLedgerCheckYield = 25 * time.Millisecond
	// prepaidLedgerCheckBeforeYield is an optional test synchronization hook
	// called after a chunk snapshot has been released and before yielding.
	prepaidLedgerCheckBeforeYield func()
)

// RunPrepaidLedgerTotalsCheck logs the drift check once after startDelay and
// then every interval until ctx ends. Drift and missing triggers are logged,
// never fatal; the operator rebuilds by inserting ('force_rebuild', 1) into
// prepaid_ledger_totals_meta and restarting (SPEC-005 §2.1d item 2).
func (s *Store) RunPrepaidLedgerTotalsCheck(ctx context.Context, startDelay, interval time.Duration) {
	if interval <= 0 {
		interval = 24 * time.Hour
	}
	timer := time.NewTimer(startDelay)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		started := time.Now()
		checkCtx, cancel := context.WithTimeout(ctx, prepaidLedgerCheckTimeout)
		drift, err := s.CheckPrepaidLedgerTotals(checkCtx)
		cancel()
		switch {
		case err != nil && ctx.Err() != nil:
			return
		case err != nil:
			log.Printf("prepaid ledger totals check: error: %v", err)
		case drift.Drifted > 0 || drift.MissingTriggers > 0:
			log.Printf("prepaid ledger totals check: DRIFT accounts=%d drifted=%d columns=%v missing_triggers=%d took=%s; set force_rebuild in prepaid_ledger_totals_meta and restart to rebuild", drift.Accounts, drift.Drifted, drift.Columns, drift.MissingTriggers, time.Since(started).Round(time.Millisecond))
		default:
			log.Printf("prepaid ledger totals check: ok accounts=%d took=%s", drift.Accounts, time.Since(started).Round(time.Millisecond))
		}
		timer.Reset(interval)
	}
}

// selfDealingLookupIndexes cover the lower(...) address lookups in
// isSelfDealingSupplierTx that had no matching index; seller_payout_wallets
// and account_payout_wallets already index lower(address).
var selfDealingLookupIndexes = []string{
	`CREATE INDEX IF NOT EXISTS idx_awl_wallet_key_lower ON account_wallet_links(lower(wallet_key))`,
	`CREATE INDEX IF NOT EXISTS idx_awl_wallet_address_lower ON account_wallet_links(lower(wallet_address))`,
	`CREATE INDEX IF NOT EXISTS idx_prepaid_payments_payer_lower ON prepaid_payments(lower(payer))`,
	`CREATE INDEX IF NOT EXISTS idx_pdi_sender_lower ON prepaid_deposit_intents(lower(sender_address))`,
}

func (s *Store) ensureSelfDealingLookupIndexes(ctx context.Context) error {
	for _, ddl := range selfDealingLookupIndexes {
		if _, err := s.db.ExecContext(ctx, ddl); err != nil {
			return fmt.Errorf("billing: self-dealing lookup index: %w", err)
		}
	}
	return nil
}
