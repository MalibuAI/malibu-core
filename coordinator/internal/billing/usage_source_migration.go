package billing

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/sqliteutil"
)

// SPEC-022-R012.6a migration: widen the settlement_attempt_outputs.usage_source
// CHECK to the R-12.2 vocabulary without rewriting any existing row.
const (
	usageSourceCheckV01 = "CHECK(usage_source IN ('coordinator_observed','byte_estimated'))"
	usageSourceCheckV02 = "CHECK(usage_source IN ('coordinator_observed','byte_estimated','pool_operator_attested'))"
)

// ensureSettlementAttemptOutputUsageSourceVocabulary edits only the stored
// table definition (the SQLite writable_schema procedure for a constraint
// change that does not alter the on-disk row format). Every existing value
// already satisfies the wider CHECK, no row is read or written, and the
// schema cookie is bumped so every open connection reloads the definition.
// A database created at this version already carries the wide CHECK.
func (s *Store) ensureSettlementAttemptOutputUsageSourceVocabulary(ctx context.Context) error {
	if err := s.requireBillingCompatFloor(ctx); err != nil {
		return err
	}
	if err := s.widenSettlementAttemptOutputUsageSourceCheck(ctx); err != nil {
		return err
	}
	// Contract 2 only: contract 3 is recorded with the relay-blind outcome
	// widening it describes (ensureRelayBlindSettlementOutcomeVocabulary), so
	// a failed relay-blind migration leaves a contract-2 rollback target.
	return s.recordBillingCompatFloorAt(ctx, billingCompatContractPoolOperatorAttested)
}

// billingCompatContract is the billing read contract this binary implements.
// 2 = SPEC-022 v0.2.0: settlement_attempt_outputs may hold
// pool_operator_attested rows that only a v0.2.0-aware verifier, finality,
// and report path may read. A coordinator refuses to open a database whose
// recorded floor is above its own contract, so a later rollback onto a binary
// that cannot read the newer rows fails closed at startup. Binaries that
// predate this floor cannot read it; SPEC-022-R012 (R-12.8) gates a
// downgrade to them with `coordinator pool-rollback-preflight`.
// 3 = SPEC-022 v0.3.0 (R-14.8): settlement_receipt_verdicts may hold
// relay_blind_settled rows with the relay-blind-settlement-v1 profile. A
// binary that cannot read them is not a rollback target; roll forward.
// 4 = SPEC-022 v0.4.0 (R-15.9): settled-evidence retention may delete
// evidence; archived credits are payable only through the archived-credit
// tombstones, which a contract-3 binary does not read. Recorded at open,
// before any retention run, and again in every deletion transaction.
// 5 = SPEC-022 v0.4.5 (R-15.9): retention may tombstone a credit before it
// settles; weekly settlement and nightly reconcile then read the tombstone
// instead of the evidence, which a contract-4 binary does not. Recorded in
// the deletion transaction that first tombstones an unsettled credit.
// 6 = SPEC-022 v0.4.6 (R-15.9, R-15.11): settled ledger detail rows may be
// replaced by ledger_settled_rollups aggregates, which a contract-5 binary
// does not add to payable totals or payout revalidation. Recorded in the
// first rollup transaction.
// 7 = SPEC-022 v0.4.9 (R-16): compute-integrity earnings holds withhold
// credits from the payable view and settlement, which a contract-6 binary
// would pay. Recorded in the transaction that writes the first hold, so a
// rollback stays possible until a hold exists and fails closed after.
// 8 = SPEC-005 v0.6.33 (D1c): isolated routed billing holds and charges share
// prepaid and stake-allowance availability checks. Recorded in the transaction
// that inserts the first routed hold, so rollback stays possible until one exists.
// 9 = SPEC-005 v0.6.34 (D1d): media generation holds and charges share the
// prepaid, promo, stake-allowance, and key-budget availability checks, which a
// contract-8 binary would not subtract. Recorded in the transaction that
// inserts the first media hold, so rollback stays possible until one exists.
// 10 = SPEC-005 v0.6.35 (D1d): crypto_only media holds reserve
// prepaid_crypto_headroom against concurrent non-crypto settlement, which a
// contract-9 binary would drain on Stripe/mixed accounts. Recorded in the
// transaction that inserts the first crypto_only media hold.
// 11 = SPEC-005 v0.6.49 (I.8): plan_fee_revocations rows end Unlimited Plan
// periods and restore fees to PAYG balance, which a contract-10 binary would
// ignore (re-granting entitlement and counting restored fees as spent).
// Recorded in the transaction that inserts the first revocation row.
// 12 = SPEC-005 I.9: plan_fee_charges.agents > 1, custom unlimited_plan.model,
// or unlimited_pace slow-lane rows require contract 12; a contract-11 binary
// ignores seats > 1, custom model lock-in, and the slow lane. Recorded lazily
// on the first fee row with agents > 1 or normalized model != UnlimitedModel, or
// before inserting into unlimited_pace.
// 13 = SPEC-005 I.10: unlimited_subscriptions, unlimited_trial_fingerprints,
// and plan_fee_charges.funding = 'stripe_subscription' are invisible to a
// contract-12 binary, which would count those fees as PAYG spend. Recorded
// lazily on the first subscription row, trial fingerprint, or stripe-funded
// fee, not when the empty tables are created.
// 14 = SPEC-005 §2.1d item 6: routed_holds.offline = 1 holds (late admit)
// skip affiliate and seller accrual and record routed_overdrafts on close; a
// contract-13 binary would close them as ordinary prepaid holds (accruing
// affiliate commission and seller share on unfunded spend, recording no
// overdraft). Recorded on the first offline hold insert.
// 15 = Promo Codes Phase 1: discounted Unlimited subscription invoices store
// invoice_kind, subtotal_cents, discount_cents and promo_code, and redeem
// promo_redemptions rows. A contract-14 binary classifies invoices strictly by
// amount_cents == list price and does not enforce promo redemptions. Recorded
// lazily on the first discounted invoice, not when the empty tables are created.
// 16 = Promo Codes Phase 2A: PAYG crypto promo codes grant promo_credit_events
// with source = 'promo_code' and record promo_crypto_claims / bonus_credits.
// A contract-15 binary does not recognize 'promo_code' promo_credit_events rows
// (promo_crypto_claims is unreferenced by contract 15). Recorded lazily on the
// first PAYG promo credit grant, not when empty tables or widened CHECKs are applied.
// 17 = Promo Codes Phase 2B: opt-in Stripe PAYG Spend-to-Unlock promos record
// pending_promo_grants and append-only promo_credit_clawbacks rows (reversing
// unspent promo_credit_balances.granted_credits on refunds/disputes). Recorded
// lazily on the first pending_promo_grants or promo_credit_clawbacks insert.
// 18 = SPEC-005 §2.1e item 12: media_holds and media_billing_charges rows of
// kind speech, transcription or realtime. A contract-17 binary cannot price or
// list those kinds. Recorded in the transaction that inserts the first voice
// hold, not when the CHECKs are widened.
// 19 = SPEC-005 v0.6.77 (Appendix I.9): plan_fee_charges.agents > 2 or
// unlimited_subscriptions.agents > 2 (up to UnlimitedMaxAgents = 5). A
// contract-18 binary downgrades agents > 2 to 1 seat and rejects Stripe updates
// above 2 seats. Recorded lazily in the transaction that writes agents > 2,
// not when the CHECK constraints are widened to CHECK(agents BETWEEN 1 AND 5).
// billingCompatContract is only checked as the read ceiling in
// requireBillingCompatFloor and is never written at startup.
// 20 = Malibu Pass (pass and pass_plus) tables and routed_holds.pass_applied.
// Recorded lazily on first Pass write so empty tables stay rollback-safe.
// 21 = SPEC-005 §2.1d routed hold retention: closed, charged routed_holds rows
// are deleted, and the admission guards, the idempotent close and the partner
// split read routed_billing_charges (and routed_charge_member_discounts)
// instead. A contract-20 binary would admit a deleted hold's request_id
// again, answer a repeated close with 404 and move member spend out of the
// member bucket. Recorded in the transaction that deletes the first hold.
// 22 = Epic #355 P1.5 retention stages, one shared contract. First: SPEC-022
// R-15.11a abandoned-payout rollup. The credits of a ready payout that can
// never be sent leave the hot store while the payout stays ready, and the
// payout is recorded in the append-only ledger_rollup_abandoned_payouts. A
// contract-21 binary does not maintain that record, and its operators'
// tools and specs assume a ready payout's credits are hot until it is paid.
// Recorded in the transaction that rolls up the first such request. The
// later P1.5 stages each record a contract of their own.
// 23 = SPEC-022 R-15.12 finality retention: frozen settlement finality rows
// are exported to a verified archive and deleted once older than
// billing.finality_retention.retention_days. A contract-22 binary's specs and
// tools treat those rows as permanent and would recreate the unconditional
// no-delete trigger only on a fresh table. Recorded in the transaction that
// deletes the first row.
// 24 = SPEC-022 R-15.13 never-payable evidence archive: evidence of credits
// that can never be paid is archived and deleted, and each such credit gets
// a marker in settlement_evidence_archived_unpayable_credits that refuses a
// later force-credit (evidence_archived_unpayable). A contract-23 binary's
// force-credit handler does not check the marker (the trigger still refuses
// the insert) and its specs and tools assume that evidence is hot. Recorded
// in the transaction that deletes the first such request.
const billingCompatContract = billingCompatContractUnpayableArchive

// billingCompatContractP15Retention is contract 22 (Epic #355 P1.5
// retention stages; SPEC-022 R-15.11a first).
const billingCompatContractP15Retention = 22

// billingCompatContractRoutedHoldRetention is contract 21 (SPEC-005 §2.1d).
const billingCompatContractRoutedHoldRetention = 21

// billingCompatContractPassPlan is contract 20 (Malibu Pass tiers & guards).
const billingCompatContractPassPlan = 20

// billingCompatContractUnlimitedMultiSeat is contract 19 (SPEC-005 I.9, 1-5 seats).
const billingCompatContractUnlimitedMultiSeat = 19

// billingCompatContractVoiceMedia is contract 18 (SPEC-005 §2.1e item 12).
const billingCompatContractVoiceMedia = 18

// billingCompatContractStripePaygPromos is contract 17 (Stripe PAYG Spend-to-Unlock & clawbacks).
const billingCompatContractStripePaygPromos = 17

// billingCompatContractPaygPromos is contract 16 (PAYG crypto promo bonus credits).
const billingCompatContractPaygPromos = 16

// billingCompatContractPromoCodes is contract 15 (Unlimited promo codes).
const billingCompatContractPromoCodes = 15

// billingCompatContractRoutedOffline is contract 14 (SPEC-005 §2.1d item 6).
const billingCompatContractRoutedOffline = 14

// billingCompatContractUnlimitedSubscriptions is contract 13 (SPEC-005 I.10).
const billingCompatContractUnlimitedSubscriptions = 13

// billingCompatContractUnlimitedAgents is contract 12 (SPEC-005 I.9).
const billingCompatContractUnlimitedAgents = 12

// billingCompatContractUnlimitedRevocation is contract 11 (SPEC-005 I.8).
const billingCompatContractUnlimitedRevocation = 11

// billingCompatContractCryptoOnlyMedia is contract 10 (SPEC-005 §2.1e).
const billingCompatContractCryptoOnlyMedia = 10

// billingCompatContractMediaBilling is contract 9 (SPEC-005 §2.1e, v0.6.34).
const billingCompatContractMediaBilling = 9

// billingCompatContractRoutedBilling is contract 8 (SPEC-005 §2.1d, v0.6.33).
const billingCompatContractRoutedBilling = 8

// billingCompatContractEarlyArchive is contract 5 (SPEC-022 R-15.9, v0.4.5).
const billingCompatContractEarlyArchive = 5

// billingCompatContractLedgerRollup is contract 6 (SPEC-022 R-15.11, v0.4.6).
const billingCompatContractLedgerRollup = 6

// billingCompatContractComputeIntegrityHold is contract 7, the floor the
// first SPEC-022 R-16 hold records (v0.4.9).
const billingCompatContractComputeIntegrityHold = 7

// billingCompatContractRelayBlind is contract 3, the floor the relay-blind
// outcome widening records.
const billingCompatContractRelayBlind = 3

// billingCompatContractEvidenceRetention is contract 4, the evidence
// retention floor (SPEC-022 R-15.9).
const billingCompatContractEvidenceRetention = 4

// billingCompatContractPoolOperatorAttested is contract 2, the floor the
// R-12.6a usage-source widening records.
const billingCompatContractPoolOperatorAttested = 2

// ErrBillingCompatFloor means the database was written under a newer billing
// contract than this binary implements.
var ErrBillingCompatFloor = errors.New("billing: database requires a newer coordinator billing contract")

func (s *Store) requireBillingCompatFloor(ctx context.Context) error {
	if _, err := s.db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS billing_compat_floor (
    id INTEGER PRIMARY KEY CHECK(id = 1),
    contract INTEGER NOT NULL CHECK(contract > 0),
    recorded_at_utc TEXT NOT NULL
)`); err != nil {
		return err
	}
	var floor int64
	err := s.db.QueryRowContext(ctx, `SELECT contract FROM billing_compat_floor WHERE id = 1`).Scan(&floor)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if floor > billingCompatContract {
		return fmt.Errorf("%w: floor %d > contract %d; roll forward instead", ErrBillingCompatFloor, floor, billingCompatContract)
	}
	return nil
}

// recordBillingCompatFloorAt raises the recorded floor to contract; it never
// lowers it.
func (s *Store) recordBillingCompatFloorAt(ctx context.Context, contract int64) error {
	return recordBillingCompatFloorExec(ctx, s.db, contract)
}

func recordBillingCompatFloorExec(ctx context.Context, db interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}, contract int64) error {
	_, err := db.ExecContext(ctx, `
INSERT INTO billing_compat_floor (id, contract, recorded_at_utc) VALUES (1, ?, ?)
ON CONFLICT(id) DO UPDATE SET contract = excluded.contract, recorded_at_utc = excluded.recorded_at_utc
 WHERE excluded.contract > billing_compat_floor.contract`,
		contract, time.Now().UTC().Format(time.RFC3339Nano))
	return err
}

func (s *Store) widenSettlementAttemptOutputUsageSourceCheck(ctx context.Context) error {
	var definition string
	if err := s.db.QueryRowContext(ctx, `SELECT sql FROM sqlite_master WHERE type = 'table' AND name = 'settlement_attempt_outputs'`).Scan(&definition); err != nil {
		return err
	}
	if strings.Contains(definition, usageSourceCheckV02) {
		return nil
	}
	if strings.Count(definition, usageSourceCheckV01) != 1 {
		return fmt.Errorf("settlement_attempt_outputs usage_source CHECK has an unexpected definition")
	}
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if err := sqliteutil.BeginImmediate(ctx, conn); err != nil {
		return err
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = conn.ExecContext(context.Background(), `PRAGMA writable_schema = OFF`)
			sqliteutil.Rollback(conn)
		}
	}()
	var schemaVersion int64
	if err := conn.QueryRowContext(ctx, `PRAGMA schema_version`).Scan(&schemaVersion); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, `PRAGMA writable_schema = ON`); err != nil {
		return err
	}
	res, err := conn.ExecContext(ctx, `UPDATE sqlite_master SET sql = replace(sql, ?, ?) WHERE type = 'table' AND name = 'settlement_attempt_outputs'`, usageSourceCheckV01, usageSourceCheckV02)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return fmt.Errorf("settlement_attempt_outputs usage_source CHECK migration updated %d definitions: %v", n, err)
	}
	if _, err := conn.ExecContext(ctx, fmt.Sprintf(`PRAGMA schema_version = %d`, schemaVersion+1)); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, `PRAGMA writable_schema = OFF`); err != nil {
		return err
	}
	if err := sqliteutil.Commit(ctx, conn); err != nil {
		return err
	}
	committed = true
	// Verify the edited definition only. A whole-database PRAGMA quick_check
	// reads every page (4.8 GB on Pearl) before the coordinator listens and
	// blew the updater's 60 s health window; the edit touches no row, so a
	// schema re-read plus a forced re-parse of the table is the right proof.
	var edited string
	if err := conn.QueryRowContext(ctx, `SELECT sql FROM sqlite_master WHERE type = 'table' AND name = 'settlement_attempt_outputs'`).Scan(&edited); err != nil {
		return err
	}
	if strings.Count(edited, usageSourceCheckV02) != 1 || strings.Contains(edited, usageSourceCheckV01) {
		return fmt.Errorf("settlement_attempt_outputs usage_source CHECK migration left an unexpected definition")
	}
	rows, err := conn.QueryContext(ctx, `SELECT usage_source FROM settlement_attempt_outputs LIMIT 0`)
	if err != nil {
		return fmt.Errorf("settlement_attempt_outputs usage_source CHECK migration: edited schema does not parse: %w", err)
	}
	if err := rows.Close(); err != nil {
		return err
	}
	return nil
}
