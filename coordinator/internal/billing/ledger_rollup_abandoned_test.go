package billing

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/config"
	"github.com/augstar/macprovider-coordinator/internal/verifiedarchive"
)

const abandonedTestHotWallet = "0x00000000000000000000000000000000000000Aa"

// createAbandonedRuleTables adds the payout pipeline tables the abandoned rule
// reads (the SPEC-016 payout migrations create them in production).
func createAbandonedRuleTables(t *testing.T, db *sql.DB) {
	t.Helper()
	createPayoutReadySiblingTables(t, db)
	for _, stmt := range []string{
		`CREATE TABLE IF NOT EXISTS provider_payout_addresses (
    provider_id      TEXT NOT NULL,
    chain            TEXT NOT NULL CHECK(chain = 'base-mainnet'),
    address          TEXT NOT NULL,
    payout_allowed   INTEGER NOT NULL DEFAULT 1 CHECK(payout_allowed IN (0,1)),
    pending_until_utc TEXT NULL,
    rotated_from     TEXT NULL,
    registered_at_utc TEXT NOT NULL,
    registered_against_hot_wallet TEXT NOT NULL,
    UNIQUE(provider_id, chain)
)`,
		`CREATE INDEX IF NOT EXISTS idx_ppa_provider ON provider_payout_addresses(provider_id)`,
		`CREATE TABLE IF NOT EXISTS payout_source_checks (
    payout_id          INTEGER PRIMARY KEY,
    state              TEXT NOT NULL CHECK(state IN ('on_hold', 'mismatch')),
    next_check_at_utc  TEXT NOT NULL,
    inputs             TEXT NOT NULL,
    paged_at_utc       TEXT NOT NULL DEFAULT ''
)`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
}

// abandonedFixture is a provider with one ready payout of three rolled-up
// candidates (plus the request holding its first verified verdict, kept hot
// for good), evidence archived, five completed windows later.
func abandonedFixture(t *testing.T) (*retentionFixture, int64) {
	t.Helper()
	f := newRetentionFixture(t, false)
	for _, suffix := range []string{"first", "a", "b", "c"} {
		f.seed(t, suffix)
	}
	f.settle(t)
	if _, err := f.store.RunEvidenceRetention(context.Background(), retentionTestOptions(t.TempDir(), nil)); err != nil {
		t.Fatal(err)
	}
	f.addLaterWindows(t, 6)
	createAbandonedRuleTables(t, f.store.db)
	if err := EnsureLedgerCreditIndexes(context.Background(), f.store.db); err != nil {
		t.Fatal(err)
	}
	return f, scalar(t, f.store.db, `SELECT id FROM ledger_payout_ready WHERE provider_id = ?`, f.base.ProviderID)
}

// setAge moves the clock to days after the payout window end.
func (f *retentionFixture) setAge(days int) {
	now := f.windowEnd.AddDate(0, 0, days)
	f.store.now = func() time.Time { return now }
}

func abandonedTestOptions(dir string) LedgerRollupOptions {
	opts := ledgerRollupTestOptions(dir)
	opts.AbandonedEnabled = true
	opts.AbandonedAfter = 180 * 24 * time.Hour
	opts.AbandonedMaxPayouts = 200
	opts.PayoutHotWallet = abandonedTestHotWallet
	return opts
}

func (f *retentionFixture) registerAddress(t *testing.T, allowed int, hotWallet string) {
	t.Helper()
	if _, err := f.store.db.Exec(`
INSERT INTO provider_payout_addresses (provider_id, chain, address, payout_allowed, registered_at_utc, registered_against_hot_wallet)
VALUES (?, 'base-mainnet', '0x1111111111111111111111111111111111111111', ?, '2026-01-01T00:00:00Z', ?)
ON CONFLICT(provider_id, chain) DO UPDATE SET payout_allowed = excluded.payout_allowed,
    registered_against_hot_wallet = excluded.registered_against_hot_wallet`, f.base.ProviderID, allowed, hotWallet); err != nil {
		t.Fatal(err)
	}
}

type payoutRowSnapshot struct {
	Status                                  string
	Count, Gross, Provider, Operator, MinPC int64
}

func readPayoutRow(t *testing.T, f *retentionFixture, id int64) payoutRowSnapshot {
	t.Helper()
	var p payoutRowSnapshot
	if err := f.store.db.QueryRow(`SELECT status, source_credit_count, gross_credits, provider_credits, operator_credits, min_payout_credits FROM ledger_payout_ready WHERE id = ?`, id).
		Scan(&p.Status, &p.Count, &p.Gross, &p.Provider, &p.Operator, &p.MinPC); err != nil {
		t.Fatal(err)
	}
	return p
}

func creatorEarningsSnapshot(t *testing.T, f *retentionFixture) []CreatorPoolEarnings {
	t.Helper()
	pool := scalarText(t, f.store.db, `SELECT COALESCE(MAX(pool_id), '') FROM settlement_evidence_archived_credits`)
	got, err := f.store.CreatorPoolEarnings(context.Background(), []string{f.base.ProviderID}, []string{pool, "pool-x"}, time.Time{}, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	return got
}

// SPEC-022 R-15.11a: an abandoned ready payout rolls up with every total
// unchanged, stays ready with its totals, cannot be voided, moves the cursor,
// records compat contract 22 and the unclaimed-liability row, and is paid in
// full once an address is registered.
func TestLedgerRollupAbandonedPayoutKeepsTotalsAndIsStillPaid(t *testing.T) {
	ctx := context.Background()
	f, payoutID := abandonedFixture(t)
	f.setAge(181)
	dir := t.TempDir()
	rowBefore := readPayoutRow(t, f, payoutID)
	before := snapshotLedgerReaders(t, f, f.base.ProviderID)
	creatorBefore := creatorEarningsSnapshot(t, f)

	// The rule off: a ready payout stays hot and pins the cursor, and the
	// report says so.
	report, err := f.store.RunLedgerRollup(ctx, ledgerRollupTestOptions(dir))
	if err != nil || report.RolledRequests != 0 || report.PayoutCursor != 0 || report.AbandonedPolicy != "off" ||
		report.SkippedReadyPayouts != 1 || report.SkippedReadyCredits != rowBefore.Count {
		t.Fatalf("rule off: %+v %v", report, err)
	}

	report, err = f.store.RunLedgerRollup(ctx, abandonedTestOptions(dir))
	if err != nil {
		t.Fatal(err)
	}
	if report.Status != ledgerRollupStatusRolledUp || report.RolledRequests != 3 || report.AbandonedRolledRequests != 3 ||
		report.AbandonedPayouts != 1 || report.AbandonedMarkedPayouts != 1 || report.PayoutCursor != payoutID ||
		report.AbandonedPolicy != "on" || report.SkippedReadyPayouts != 0 || report.KeptReasons[ledgerRollupSkipEvidenceKeptHot] == 0 {
		t.Fatalf("abandoned rollup report=%+v", report)
	}
	if got := readPayoutRow(t, f, payoutID); got != rowBefore {
		t.Fatalf("payout row changed: %+v -> %+v", rowBefore, got)
	}
	if got := scalar(t, f.store.db, `SELECT contract FROM billing_compat_floor WHERE id = 1`); got != billingCompatContractP15Retention || billingCompatContractP15Retention != 22 {
		t.Fatalf("floor after abandoned rollup=%d (P1.5 contract %d), want 22", got, billingCompatContractP15Retention)
	}
	var markedProvider string
	var markedGross, markedAfter int64
	if err := f.store.db.QueryRow(`SELECT provider_id, gross_credits, after_days FROM ledger_rollup_abandoned_payouts WHERE payout_id = ?`, payoutID).Scan(&markedProvider, &markedGross, &markedAfter); err != nil {
		t.Fatal(err)
	}
	if markedProvider != f.base.ProviderID || markedGross != rowBefore.Gross || markedAfter != 180 {
		t.Fatalf("marker provider=%s gross=%d after=%d", markedProvider, markedGross, markedAfter)
	}
	if after := snapshotLedgerReaders(t, f, f.base.ProviderID); !reflect.DeepEqual(before, after) {
		t.Fatalf("readers changed across the abandoned rollup:\nbefore %+v\nafter  %+v", before, after)
	}
	if got := creatorEarningsSnapshot(t, f); !reflect.DeepEqual(creatorBefore, got) {
		t.Fatalf("creator earnings changed: %+v -> %+v", creatorBefore, got)
	}
	// The record is append-only.
	if _, err := f.store.db.Exec(`UPDATE ledger_rollup_abandoned_payouts SET gross_credits = 0`); err == nil {
		t.Fatal("abandoned payout record was updatable")
	}
	if _, err := f.store.db.Exec(`DELETE FROM ledger_rollup_abandoned_payouts`); err == nil {
		t.Fatal("abandoned payout record was deletable")
	}
	// A second run rolls nothing twice and records nothing twice.
	report, err = f.store.RunLedgerRollup(ctx, abandonedTestOptions(dir))
	if err != nil || report.RolledRequests != 0 || report.AbandonedMarkedPayouts != 0 || report.PayoutCursor != payoutID {
		t.Fatalf("second run=%+v %v", report, err)
	}
	// Honoured forever: the row still revalidates, refuses a void (the
	// operator void and the runner's auto-release share VoidPayoutReadyTx)...
	if got := revalidate(t, f.store, payoutID); got != (PayoutReadyCheck{Ready: true, SourcesValid: true}) {
		t.Fatalf("source check after the abandoned rollup: %+v", got)
	}
	if _, err := voidPayout(t, f.store, payoutID); !errors.Is(err, ErrPayoutSourcesRolledUp) {
		t.Fatalf("void after the abandoned rollup: %v", err)
	}
	// ...and once an address is registered and the transfer confirms, the
	// claim is accepted for the full amount.
	f.registerAddress(t, 1, abandonedTestHotWallet)
	claimed, err := f.store.ClaimPayoutReady(ctx, payoutID, rowBefore.Gross, "ext-abandoned", "USDC")
	if err != nil || !claimed {
		t.Fatalf("claim of a rolled-up abandoned payout: claimed=%v err=%v", claimed, err)
	}
	if n := scalar(t, f.store.db, `SELECT COUNT(*) FROM ledger_rollup_abandoned_payouts`); n != 1 {
		t.Fatalf("%d records after the claim", n)
	}
}

// Both halves of the rule are required: an old payout whose provider has a
// usable address stays hot, and so does an address-less payout 179 days old.
// An address the runner cannot use (blocked, or registered against another
// hot wallet) counts as none.
func TestLedgerRollupAbandonedNeedsAgeAndNoUsableAddress(t *testing.T) {
	ctx := context.Background()
	for name, tc := range map[string]struct {
		age     int
		setup   func(*testing.T, *retentionFixture)
		rolled  int
		keptWhy string
	}{
		"179 days, no address":     {age: 179, rolled: 0, keptWhy: ledgerRollupSkipAbandonedTooNew},
		"181 days, usable address": {age: 181, setup: func(t *testing.T, f *retentionFixture) { f.registerAddress(t, 1, abandonedTestHotWallet) }, keptWhy: ledgerRollupSkipHasAddress},
		"wallet case ignored": {age: 181, setup: func(t *testing.T, f *retentionFixture) {
			f.registerAddress(t, 1, strings.ToLower(abandonedTestHotWallet))
		}, keptWhy: ledgerRollupSkipHasAddress},
		"181 days, blocked address": {age: 181, setup: func(t *testing.T, f *retentionFixture) { f.registerAddress(t, 0, abandonedTestHotWallet) }, rolled: 3},
		"181 days, old hot wallet": {age: 181, setup: func(t *testing.T, f *retentionFixture) {
			f.registerAddress(t, 1, "0x00000000000000000000000000000000000000Bb")
		}, rolled: 3},
		"181 days, no address": {age: 181, rolled: 3},
	} {
		t.Run(name, func(t *testing.T) {
			f, payoutID := abandonedFixture(t)
			f.setAge(tc.age)
			if tc.setup != nil {
				tc.setup(t, f)
			}
			report, err := f.store.RunLedgerRollup(ctx, abandonedTestOptions(t.TempDir()))
			if err != nil || report.RolledRequests != tc.rolled {
				t.Fatalf("report=%+v err=%v", report, err)
			}
			if tc.rolled == 0 {
				if report.SkippedReadyPayouts != 1 || report.PayoutCursor != 0 {
					t.Fatalf("kept payout report=%+v", report)
				}
				if n := scalar(t, f.store.db, `SELECT COUNT(*) FROM ledger_rollup_abandoned_payouts`); n != 0 {
					t.Fatal("a kept payout was recorded")
				}
				checker := (&ledgerRollupAbandonedPolicy{notAfter: f.store.nowUTC().Add(-180 * 24 * time.Hour), hotWallet: abandonedTestHotWallet,
					maxPayouts: 1, wide: map[int64]string{}, admitted: map[int64]bool{}}).checker()
				rows, err := queryArchiveRows(ctx, f.store.db, `SELECT * FROM ledger_payout_ready WHERE id = ?`, payoutID)
				if err != nil {
					t.Fatal(err)
				}
				if why, err := checker.payoutAbandoned(ctx, f.store.db, rows[0], f.store.nowUTC()); err != nil || why != tc.keptWhy {
					t.Fatalf("reason=%q err=%v want %q", why, err, tc.keptWhy)
				}
			}
		})
	}
}

// Each exclusion of R-15.11a keeps the payout hot; a voided payout's credits
// and unsettled credits are never rolled up.
func TestLedgerRollupAbandonedExclusions(t *testing.T) {
	ctx := context.Background()
	exec := func(t *testing.T, f *retentionFixture, q string, args ...any) {
		t.Helper()
		if _, err := f.store.db.Exec(q, args...); err != nil {
			t.Fatal(err)
		}
	}
	attempt := func(abandoned, txHash any) func(*testing.T, *retentionFixture, int64) {
		return func(t *testing.T, f *retentionFixture, id int64) {
			exec(t, f, `INSERT INTO payout_attempts (payout_id, attempt_seq, chain, from_address, to_address, amount_base_units, nonce, tx_hash, abandoned_at_utc, updated_at_utc)
VALUES (?, 1, 'base-mainnet', '0xa', '0xb', 1, 0, ?, ?, '2026-01-01T00:00:00Z')`, id, txHash, abandoned)
		}
	}
	for name, tc := range map[string]struct {
		setup  func(*testing.T, *retentionFixture, int64)
		opts   func(*LedgerRollupOptions)
		rolled int
		policy string
	}{
		"live attempt":                {setup: attempt(nil, nil)},
		"abandoned broadcast attempt": {setup: attempt("2026-01-02T00:00:00Z", "0xhash")},
		"abandoned unsent attempt":    {setup: attempt("2026-01-02T00:00:00Z", nil), rolled: 3},
		"abandoned attempt with broadcast time": {setup: func(t *testing.T, f *retentionFixture, id int64) {
			exec(t, f, `INSERT INTO payout_attempts (payout_id, attempt_seq, chain, from_address, to_address, amount_base_units, nonce, broadcast_at_utc, abandoned_at_utc, updated_at_utc)
VALUES (?, 1, 'base-mainnet', '0xa', '0xb', 1, 0, '2026-01-01T00:00:00Z', '2026-01-02T00:00:00Z', '2026-01-02T00:00:00Z')`, id)
		}},
		// A released card-funded credit is held again if its buyer gets a
		// newer hold reason, so any card-funded credit keeps the payout.
		"card-funded credit released": {setup: func(t *testing.T, f *retentionFixture, id int64) {
			exec(t, f, `DROP TRIGGER trg_cfrc_insert`)
			exec(t, f, `INSERT INTO card_funded_request_credits (request_credit_id, buyer_account_id, resolution, created_at_utc) VALUES (?, 'acct', 'released', '2026-01-01T00:00:00Z')`, f.creditID(t, "b"))
		}},
		"sources no longer match the row": {setup: func(t *testing.T, f *retentionFixture, id int64) {
			exec(t, f, `UPDATE ledger_payout_ready SET provider_credits = provider_credits + 1 WHERE id = ?`, id)
		}},
		"payout source check recorded": {setup: func(t *testing.T, f *retentionFixture, id int64) {
			exec(t, f, `INSERT INTO payout_source_checks (payout_id, state, next_check_at_utc, inputs) VALUES (?, 'on_hold', '2026-01-01T00:00:00Z', '')`, id)
		}},
		"held compute-integrity hold": {setup: func(t *testing.T, f *retentionFixture, id int64) {
			exec(t, f, `INSERT INTO compute_integrity_earnings_holds (provider_id, model_id, kind, window_start_utc, reason, status, created_at_utc) VALUES (?, 'm', 'recovery', '2026-01-01T00:00:00Z', 'test', 'held', '2026-01-01T00:00:00Z')`, f.base.ProviderID)
		}},
		"released compute-integrity hold": {setup: func(t *testing.T, f *retentionFixture, id int64) {
			exec(t, f, `INSERT INTO compute_integrity_earnings_holds (provider_id, model_id, kind, window_start_utc, reason, status, created_at_utc, released_at_utc) VALUES (?, 'm', 'recovery', '2026-01-01T00:00:00Z', 'test', 'released', '2026-01-01T00:00:00Z', '2026-01-02T00:00:00Z')`, f.base.ProviderID)
		}, rolled: 3},
		"card-funded credit undecided": {setup: func(t *testing.T, f *retentionFixture, id int64) {
			exec(t, f, `INSERT INTO card_funded_request_credits (request_credit_id, buyer_account_id, created_at_utc) VALUES (?, 'acct', '2026-01-01T00:00:00Z')`, f.creditID(t, "b"))
		}},
		"reorg compensation row": {setup: func(t *testing.T, f *retentionFixture, id int64) {
			exec(t, f, `UPDATE ledger_payout_ready SET idempotency_key = 'reorg_compensation:9:1' WHERE id = ?`, id)
		}},
		"no hot wallet":         {opts: func(o *LedgerRollupOptions) { o.PayoutHotWallet = " " }, policy: ledgerRollupAbandonedNoHotWallet},
		"no payout schema":      {setup: func(t *testing.T, f *retentionFixture, id int64) { exec(t, f, `DROP TABLE payout_source_checks`) }, policy: ledgerRollupAbandonedNoSchema},
		"rollup disabled whole": {opts: func(o *LedgerRollupOptions) { o.AbandonedEnabled = false }, policy: ledgerRollupAbandonedOff},
		"no settlement index": {setup: func(t *testing.T, f *retentionFixture, id int64) {
			exec(t, f, `DROP INDEX idx_lrc_settlement_request`)
		}, policy: ledgerRollupAbandonedNoIndex},
	} {
		t.Run(name, func(t *testing.T) {
			f, payoutID := abandonedFixture(t)
			f.setAge(400)
			if tc.setup != nil {
				tc.setup(t, f, payoutID)
			}
			opts := abandonedTestOptions(t.TempDir())
			if tc.opts != nil {
				tc.opts(&opts)
			}
			report, err := f.store.RunLedgerRollup(ctx, opts)
			if err != nil || report.RolledRequests != tc.rolled {
				t.Fatalf("report=%+v err=%v", report, err)
			}
			want := tc.policy
			if want == "" {
				want = ledgerRollupAbandonedOn
			}
			if report.AbandonedPolicy != want {
				t.Fatalf("policy=%q want %q", report.AbandonedPolicy, want)
			}
			if tc.rolled == 0 {
				if n := scalar(t, f.store.db, `SELECT COUNT(*) FROM ledger_rollup_abandoned_payouts`); n != 0 {
					t.Fatal("an excluded payout was recorded")
				}
				if got := scalar(t, f.store.db, `SELECT COALESCE(SUM(credit_count), 0) FROM ledger_settled_rollups`); got != 0 {
					t.Fatalf("%d credits rolled up", got)
				}
			}
		})
	}

	// A held request (or one reached through another payout) gets the same
	// payout-wide verdict as the walk: a card-funded credit elsewhere in the
	// payout keeps every request of it hot.
	t.Run("held request of a payout with a card-funded credit", func(t *testing.T) {
		f, _ := abandonedFixture(t)
		f.setAge(400)
		exec(t, f, `INSERT INTO card_funded_request_credits (request_credit_id, buyer_account_id, created_at_utc) VALUES (?, 'acct', '2026-01-01T00:00:00Z')`, f.creditID(t, "b"))
		exec(t, f, `INSERT INTO ledger_rollup_holds (request_id, reason, held_at_utc) VALUES (?, 'request_log_present', '2026-01-01T00:00:00Z')`, f.inputs["a"].RequestID)
		report, err := f.store.RunLedgerRollup(ctx, abandonedTestOptions(t.TempDir()))
		if err != nil || report.RolledRequests != 0 || report.AbandonedPayouts != 0 {
			t.Fatalf("report=%+v err=%v", report, err)
		}
		if n := scalar(t, f.store.db, `SELECT COUNT(*) FROM billing_compat_floor WHERE contract >= 22`); n != 0 {
			t.Fatal("floor 22 recorded")
		}
	})

	t.Run("voided payout and unsettled credits", func(t *testing.T) {
		f, payoutID := abandonedFixture(t)
		f.setAge(400)
		if _, err := voidPayout(t, f.store, payoutID); err != nil {
			t.Fatal(err)
		}
		report, err := f.store.RunLedgerRollup(ctx, abandonedTestOptions(t.TempDir()))
		if err != nil || report.RolledRequests != 0 || report.SkippedVoidedPayouts != 1 || report.PayoutCursor != payoutID {
			t.Fatalf("report=%+v err=%v", report, err)
		}
		if got := scalar(t, f.store.db, `SELECT COUNT(*) FROM ledger_request_credits WHERE settled = 0`); got != 4 {
			t.Fatalf("%d unsettled credits hot, want 4", got)
		}
	})
}

// The rule is re-checked under the write lock: a payout that gets an address
// or a transfer attempt between export and roll-up keeps its credits hot.
func TestLedgerRollupAbandonedRecheckedInsideTheWriteTransaction(t *testing.T) {
	ctx := context.Background()
	for name, change := range map[string]func(*testing.T, *retentionFixture, int64){
		"address registered": func(t *testing.T, f *retentionFixture, _ int64) { f.registerAddress(t, 1, abandonedTestHotWallet) },
		"source check recorded": func(t *testing.T, f *retentionFixture, id int64) {
			if _, err := f.store.db.Exec(`INSERT INTO payout_source_checks (payout_id, state, next_check_at_utc, inputs) VALUES (?, 'mismatch', '2026-01-01T00:00:00Z', '')`, id); err != nil {
				t.Fatal(err)
			}
		},
		"integrity hold placed": func(t *testing.T, f *retentionFixture, _ int64) {
			if _, err := f.store.db.Exec(`INSERT INTO compute_integrity_earnings_holds (provider_id, model_id, kind, window_start_utc, reason, status, created_at_utc) VALUES (?, 'm', 'failure', '2026-01-01T00:00:00Z', 'test', 'held', '2026-01-01T00:00:00Z')`, f.base.ProviderID); err != nil {
				t.Fatal(err)
			}
		},
		// Payout-wide conditions: the run's walk verdict is read again
		// under the lock, not reused.
		"card-funded credit appeared": func(t *testing.T, f *retentionFixture, _ int64) {
			if _, err := f.store.db.Exec(`INSERT INTO card_funded_request_credits (request_credit_id, buyer_account_id, created_at_utc) VALUES (?, 'acct', '2026-01-01T00:00:00Z')`, f.creditID(t, "first")); err != nil {
				t.Fatal(err)
			}
		},
		"kept credit quarantined": func(t *testing.T, f *retentionFixture, _ int64) {
			if _, err := f.store.db.Exec(`UPDATE ledger_request_credits SET quarantined = 1 WHERE id = ?`, f.creditID(t, "first")); err != nil {
				t.Fatal(err)
			}
		},
		"runner allocated an attempt": func(t *testing.T, f *retentionFixture, id int64) {
			if _, err := f.store.db.Exec(`INSERT INTO payout_attempts (payout_id, attempt_seq, chain, from_address, to_address, amount_base_units, nonce, updated_at_utc)
VALUES (?, 1, 'base-mainnet', '0xa', '0xb', 1, 0, '2026-01-01T00:00:00Z')`, id); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			f, payoutID := abandonedFixture(t)
			f.setAge(181)
			dir := t.TempDir()
			opts, err := abandonedTestOptions(dir).normalized()
			if err != nil {
				t.Fatal(err)
			}
			cutoff, _, err := f.store.ledgerRollupCutoff(ctx, opts)
			if err != nil {
				t.Fatal(err)
			}
			policy, _, err := f.store.ledgerRollupAbandonedPolicyFor(ctx, opts)
			if err != nil || policy == nil {
				t.Fatalf("policy %v %v", policy, err)
			}
			rec, _, err := f.store.exportLedgerRollupArchive(ctx, opts, cutoff, f.store.nowUTC().Add(time.Hour), policy, nil)
			if err != nil || rec == nil || rec.manifest.RequestCount != 3 {
				t.Fatalf("export: %+v %v", rec, err)
			}
			change(t, f, payoutID)
			// The same run applies the archive with the policy of its walk.
			verified, err := verifiedarchive.Verify(filepath.Join(opts.ArchiveDir, rec.fileName), rec.manifest, ledgerRollupKnownTable)
			if err != nil {
				t.Fatal(err)
			}
			opts.pacer = newRetentionPacer(ctx, f.store.db, "test", time.Minute, 0, 1)
			applied, err := f.store.applyLedgerRollupArchive(ctx, opts, rec.id, verified, cutoff, f.store.nowUTC().Add(time.Hour), policy)
			if err != nil || applied.rolled != 0 {
				t.Fatalf("applied=%+v err=%v", applied, err)
			}
			if n := scalar(t, f.store.db, `SELECT COUNT(*) FROM ledger_rollup_holds WHERE reason LIKE 'abandoned_%'`); n != 3 {
				t.Fatalf("%d requests held for a re-check, want 3", n)
			}
			if n := scalar(t, f.store.db, `SELECT COUNT(*) FROM ledger_rollup_abandoned_payouts`); n != 0 {
				t.Fatal("payout recorded as abandoned")
			}
			if n := scalar(t, f.store.db, `SELECT COUNT(*) FROM billing_compat_floor WHERE contract >= 22`); n != 0 {
				t.Fatal("floor 22 recorded without an abandoned rollup")
			}
		})
	}
}

// Turning the rule off (SIGHUP) stops it at the next batch: requests already
// exported stay hot, held for a re-check, and roll up once it is back on.
func TestLedgerRollupAbandonedKillSwitch(t *testing.T) {
	ctx := context.Background()
	f, payoutID := abandonedFixture(t)
	f.setAge(181)
	dir := t.TempDir()
	opts := abandonedTestOptions(dir)
	f.store.SetLedgerRollupOptions(opts)
	normalized, err := opts.normalized()
	if err != nil {
		t.Fatal(err)
	}
	cutoff, _, err := f.store.ledgerRollupCutoff(ctx, normalized)
	if err != nil {
		t.Fatal(err)
	}
	policy, _, err := f.store.ledgerRollupAbandonedPolicyFor(ctx, normalized)
	if err != nil {
		t.Fatal(err)
	}
	if rec, _, err := f.store.exportLedgerRollupArchive(ctx, normalized, cutoff, f.store.nowUTC().Add(time.Hour), policy, nil); err != nil || rec == nil {
		t.Fatalf("export: %v %v", rec, err)
	}
	// The switch goes off after the export; the run that applies the
	// archive, started with the rule on, rolls none of it up and exports no
	// more under the rule.
	off := opts
	off.AbandonedEnabled = false
	f.store.SetLedgerRollupOptions(off)
	report, err := f.store.RunLedgerRollup(ctx, opts)
	if err != nil || report.RolledRequests != 0 || report.Archives != 1 {
		t.Fatalf("switched off before apply: %+v %v", report, err)
	}
	if n := scalar(t, f.store.db, `SELECT COUNT(*) FROM ledger_rollup_holds WHERE reason = ?`, ledgerRollupSkipPayoutNotConsumed); n != 3 {
		t.Fatalf("%d requests held", n)
	}
	f.store.SetLedgerRollupOptions(opts)
	report, err = f.store.RunLedgerRollup(ctx, opts)
	if err != nil || report.RolledRequests != 3 || report.PayoutCursor != payoutID {
		t.Fatalf("switched back on: %+v %v", report, err)
	}
	if n := scalar(t, f.store.db, `SELECT COUNT(*) FROM ledger_rollup_holds`); n != 0 {
		t.Fatalf("%d holds left", n)
	}
}

// max_payouts_per_run defers the payouts past the cap to a later run, and the
// cursor stops before them.
func TestLedgerRollupAbandonedCapPerRun(t *testing.T) {
	ctx := context.Background()
	f := newRetentionFixture(t, false)
	for _, suffix := range []string{"first", "a", "b"} {
		f.seed(t, suffix)
	}
	f.settle(t)
	// "c" settles later into a second payout of the provider.
	f.seed(t, "c")
	if _, err := f.store.RunEvidenceRetention(ctx, retentionTestOptions(t.TempDir(), nil)); err != nil {
		t.Fatal(err)
	}
	f.addLaterWindows(t, 6)
	createAbandonedRuleTables(t, f.store.db)
	if err := EnsureLedgerCreditIndexes(ctx, f.store.db); err != nil {
		t.Fatal(err)
	}
	payoutID := scalar(t, f.store.db, `SELECT id FROM ledger_payout_ready`)
	if _, err := f.store.db.Exec(`
INSERT INTO ledger_payout_ready (provider_id, window_start_utc, window_end_utc, cadence_days, source_credit_count, gross_credits, provider_credits, operator_credits, min_payout_credits, status, idempotency_key, created_at_utc)
SELECT provider_id, window_start_utc || 'x', window_end_utc, cadence_days, 1, 1, 0, 1, 0, 'ready', 'second-key', created_at_utc FROM ledger_payout_ready WHERE id = ?`, payoutID); err != nil {
		t.Fatal(err)
	}
	second := payoutID + 1
	if _, err := f.store.db.Exec(`UPDATE ledger_request_credits SET settled = 1, settlement_id = ? WHERE request_id = ?`, second, f.inputs["c"].RequestID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.db.Exec(`UPDATE ledger_payout_ready SET (source_credit_count, gross_credits, provider_credits, operator_credits) =
    (SELECT COUNT(*), SUM(gross_credits), SUM(provider_credits), SUM(gross_credits - provider_credits) FROM ledger_request_credits WHERE settlement_id = ?1) WHERE id = ?1`, second); err != nil {
		t.Fatal(err)
	}
	f.setAge(400)
	opts := abandonedTestOptions(t.TempDir())
	opts.AbandonedMaxPayouts = 1
	report, err := f.store.RunLedgerRollup(ctx, opts)
	if err != nil || report.RolledRequests != 2 || report.AbandonedPayouts != 1 || report.AbandonedDeferredPayouts != 1 || report.PayoutCursor != payoutID {
		t.Fatalf("capped run=%+v %v", report, err)
	}
	if n := scalar(t, f.store.db, `SELECT COUNT(*) FROM ledger_request_credits WHERE request_id = ?`, f.inputs["c"].RequestID); n != 1 {
		t.Fatal("the deferred payout's credit was rolled up")
	}
	report, err = f.store.RunLedgerRollup(ctx, opts)
	if err != nil || report.RolledRequests != 1 || report.AbandonedPayouts != 1 || report.AbandonedDeferredPayouts != 0 || report.PayoutCursor != second {
		t.Fatalf("next run=%+v %v", report, err)
	}
}

// An archive exported before a crash is resumed by the next run, which
// re-checks and rolls up each request once.
func TestLedgerRollupAbandonedResumesAfterACrash(t *testing.T) {
	ctx := context.Background()
	f, payoutID := abandonedFixture(t)
	f.setAge(181)
	opts, err := abandonedTestOptions(t.TempDir()).normalized()
	if err != nil {
		t.Fatal(err)
	}
	opts.BatchSize = 1
	cutoff, _, err := f.store.ledgerRollupCutoff(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	policy, _, err := f.store.ledgerRollupAbandonedPolicyFor(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	rec, _, err := f.store.exportLedgerRollupArchive(ctx, opts, cutoff, f.store.nowUTC().Add(time.Hour), policy, nil)
	if err != nil || rec == nil {
		t.Fatalf("export: %v %v", rec, err)
	}
	// The process stops after the first request rolled up.
	path := filepath.Join(opts.ArchiveDir, rec.fileName)
	verified, err := verifiedarchive.Verify(path, rec.manifest, ledgerRollupKnownTable)
	if err != nil {
		t.Fatal(err)
	}
	var groups []verifiedarchive.Group
	if err := verifiedarchive.Stream(verified.Path, verified.Manifest, ledgerRollupKnownTable, func(g verifiedarchive.Group) error {
		groups = append(groups, g)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	pacer := newRetentionPacer(ctx, f.store.db, "test", time.Minute, 0, 1)
	if _, got, err := f.store.applyLedgerRollupBatch(ctx, pacer, rec.id, groups[:1], cutoff, policy); err != nil || got.rolled != 1 || got.abandonedMarked != 1 {
		t.Fatalf("first batch=%+v %v", got, err)
	}
	report, err := f.store.RunLedgerRollup(ctx, opts)
	if err != nil || report.RolledRequests != 2 || report.AbandonedRolledRequests != 2 || report.AbandonedMarkedPayouts != 0 {
		t.Fatalf("resumed run=%+v %v", report, err)
	}
	if got := scalar(t, f.store.db, `SELECT COALESCE(SUM(credit_count), 0) FROM ledger_settled_rollups WHERE settlement_id = ?`, payoutID); got != 3 {
		t.Fatalf("rolled %d credits, want 3 (each once)", got)
	}
}

// The options refuse a wait under the 120-day floor.
func TestLedgerRollupAbandonedOptionsFloor(t *testing.T) {
	opts := abandonedTestOptions(t.TempDir())
	opts.AbandonedAfter = 119 * 24 * time.Hour
	if _, err := opts.normalized(); err == nil || !strings.Contains(err.Error(), "120") {
		t.Fatalf("a 119-day wait: %v", err)
	}
	opts.AbandonedEnabled = false
	if _, err := opts.normalized(); err != nil {
		t.Fatalf("the floor applies only when the rule is on: %v", err)
	}
	d := config.Default()
	lo := LedgerRollupOptionsFromConfig(d.Billing.LedgerRollup, d.Billing.Retention, d.Settlement, 14, abandonedTestHotWallet)
	if lo.AbandonedEnabled || lo.AbandonedAfter != 180*24*time.Hour || lo.AbandonedMaxPayouts != 200 || lo.PayoutHotWallet != abandonedTestHotWallet {
		t.Fatalf("options from default config: %+v", lo)
	}
	// The hot wallet is fixed at the first set; a reload keeps it.
	s := &Store{}
	s.SetLedgerRollupOptions(lo)
	lo.PayoutHotWallet = "0xother"
	s.SetLedgerRollupOptions(lo)
	if got, _ := s.ledgerRollupOptions(); got.PayoutHotWallet != abandonedTestHotWallet {
		t.Fatalf("hot wallet after reload=%q", got.PayoutHotWallet)
	}
}
