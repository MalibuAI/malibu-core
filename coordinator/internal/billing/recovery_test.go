package billing

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/poolmanifest"
	"github.com/augstar/macprovider-coordinator/internal/requestlog"
)

// countingRecoveryQueryer counts every statement the prefilter sends through
// its read-only transaction.
type countingRecoveryQueryer struct {
	q       settlementReceiptCreditSyncDB
	queries int
}

func (c *countingRecoveryQueryer) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	c.queries++
	return c.q.ExecContext(ctx, query, args...)
}

func (c *countingRecoveryQueryer) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	c.queries++
	return c.q.QueryRowContext(ctx, query, args...)
}

func (c *countingRecoveryQueryer) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	c.queries++
	return c.q.QueryContext(ctx, query, args...)
}

// prefilterLedgerRequestRowsSerialForTest is the prefilter loop as it was
// before the batch lookups (origin/main f87265e7): one single-row read per
// row and lookup. It is the oracle for the batch's reads. It shares the
// comparison helpers (inspectExistingCreditRow, resolveRecoverySnapshotFrom,
// verifiedReceiptExpectedFromUsage) with the batch, so the comparison logic
// itself is proven by the write-path recovery tests, not by this oracle.
func prefilterLedgerRequestRowsSerialForTest(ctx context.Context, s *Store, tx settlementReceiptCreditSyncDB, in RecoverInput, ids []int64) (recoveryStats, []int64, error) {
	_ = in
	rows, err := queryRecoveryRequestRows(ctx, tx, ids)
	if err != nil {
		return recoveryStats{}, nil, err
	}
	var stats recoveryStats
	var dirtyIDs []int64
	for _, row := range rows {
		quarantineNoop := func() (bool, error) {
			mutable, err := hasMutableLedgerRowForRequestAttemptQueryer(ctx, tx, row.requestID, row.attemptN, row.assignedID)
			if err != nil || mutable {
				return false, err
			}
			exists, err := ledgerRowExistsForRequestAttemptQueryer(ctx, tx, row.requestID, row.attemptN, row.assignedID)
			if err != nil {
				return false, err
			}
			return exists, nil
		}
		ts, err := time.Parse(time.RFC3339Nano, row.tsText)
		if err != nil {
			noop, qErr := quarantineNoop()
			if qErr != nil {
				return recoveryStats{}, nil, qErr
			}
			if !noop {
				dirtyIDs = append(dirtyIDs, row.rlID)
				continue
			}
			stats.scanned++
			continue
		}
		if recoveryInvalidUsageReason(row) != "" {
			noop, qErr := quarantineNoop()
			if qErr != nil {
				return recoveryStats{}, nil, qErr
			}
			if !noop {
				dirtyIDs = append(dirtyIDs, row.rlID)
				continue
			}
			stats.scanned++
			continue
		}
		providerID, identityConfigSnapshotID, providerReportedPrompt, _, err := lookupRecoveryProviderIdentityQueryer(ctx, tx, row)
		if err != nil {
			if !errors.Is(err, sql.ErrNoRows) {
				return recoveryStats{}, nil, err
			}
			// Preserve existing insertQuarantineTx + quarantined++ semantics on
			// missing provider identity by deferring to the write path.
			dirtyIDs = append(dirtyIDs, row.rlID)
			continue
		}
		if row.cacheQuarantineReason.Valid && row.cacheQuarantineReason.String != "" {
			noop, qErr := quarantineNoop()
			if qErr != nil {
				return recoveryStats{}, nil, qErr
			}
			if !noop {
				dirtyIDs = append(dirtyIDs, row.rlID)
				continue
			}
			stats.scanned++
			continue
		}
		snapshotID, rewards, multiplier, share, _, err := resolveRecoverySnapshotQueryer(ctx, tx, row, ts, identityConfigSnapshotID)
		if err != nil {
			if !errors.Is(err, ErrNoSnapshot) {
				return recoveryStats{}, nil, err
			}
			noop, qErr := quarantineNoop()
			if qErr != nil {
				return recoveryStats{}, nil, qErr
			}
			if !noop {
				dirtyIDs = append(dirtyIDs, row.rlID)
				continue
			}
			stats.scanned++
			continue
		}
		settlementHash, settlementMode, settlementVersion, err := recoveredSettlementPolicyTx(ctx, tx, row.requestID, row.attemptN, providerID, row.accountID.String)
		if err != nil {
			return recoveryStats{}, nil, err
		}
		attemptID := SettlementReceiptIdentity{
			AccountScope: AccountScopeForSettlement(row.accountID.String),
			RequestID:    row.requestID,
			AttemptN:     int64(row.attemptN),
			ProviderID:   providerID,
		}
		rateEntry := RateFor(rewards.RateCard, row.model)
		isPool := false
		if poolRoute, _, isPoolRoute := recoveredPoolManifestRouteQueryer(ctx, tx, attemptID); isPoolRoute || poolmanifest.IsPoolModelID(row.model) {
			isPool = true
			rateEntry = RateCardEntry{}
			if isPoolRoute {
				rateEntry, _ = poolRoute.PoolModelRateEntry()
				multiplier, share, snapshotID, _ = poolRoute.PoolModelEconomics()
			}
		}
		input, result := buildRecoveryHotPathInput(row, ts, providerID, providerReportedPrompt, snapshotID, rewards, rateEntry, multiplier, share, settlementHash, settlementMode, settlementVersion)
		input.PoolManifestRoute = isPool
		input.LongContextPrefillTiers = s.LongContextPrefillTiers()
		_, actualGross, expectedGross, exists, mismatch, settledMismatchErr, err := inspectExistingCreditQueryer(ctx, tx, input, result)
		if err != nil {
			return recoveryStats{}, nil, err
		}
		// poolManifestBillable and recoveredLoopbackAttemptBillable only gate
		// creation of missing rows (!exists) in recoverLedgerRequestBatch;
		// existing credits take the early `if exists { ...; continue }` path.
		if !exists || mismatch || settledMismatchErr != nil {
			dirtyIDs = append(dirtyIDs, row.rlID)
			continue
		}
		stats.scanned++
		stats.buyerEquivalent += expectedGross
		stats.providerGross += actualGross
	}
	return stats, dirtyIDs, nil
}

func prefilterBoth(t *testing.T, store *Store, in RecoverInput, ids []int64) (batched, serial recoveryStats, batchedDirty, serialDirty []int64, batchedQueries, serialQueries int) {
	t.Helper()
	ctx := context.Background()
	run := func(f func(ctx context.Context, q settlementReceiptCreditSyncDB) (recoveryStats, []int64, error)) (recoveryStats, []int64, int) {
		tx, err := store.reader().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback() }()
		counter := &countingRecoveryQueryer{q: tx}
		stats, dirty, err := f(ctx, counter)
		if err != nil {
			t.Fatalf("prefilter: %v", err)
		}
		return stats, dirty, counter.queries
	}
	batched, batchedDirty, batchedQueries = run(func(ctx context.Context, q settlementReceiptCreditSyncDB) (recoveryStats, []int64, error) {
		return store.prefilterLedgerRequestRows(ctx, q, in, ids)
	})
	serial, serialDirty, serialQueries = run(func(ctx context.Context, q settlementReceiptCreditSyncDB) (recoveryStats, []int64, error) {
		return prefilterLedgerRequestRowsSerialForTest(ctx, store, q, in, ids)
	})
	return
}

func recoveryRequestLogIDs(t *testing.T, db *sql.DB, in RecoverInput) []int64 {
	t.Helper()
	rows, err := db.Query(`SELECT id FROM request_log WHERE ts_utc >= ? AND ts_utc < ? ORDER BY ts_utc, id`, sqliteTimeText(in.ScanFrom), sqliteTimeText(in.ScanTo))
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return ids
}

// The batched prefilter must partition every edge case exactly as the
// per-row prefilter did: same clean stats, same dirty ids in the same order.
func TestPrefilterLedgerRequestBatchMatchesSerialOracle(t *testing.T) {
	ctx := context.Background()
	reqStore, store := newRequestAndBillingStores(t)
	baseInput, baseRow := testHotPathInput(t, store)
	base := time.Unix(7200, 0).UTC()
	// A later config snapshot: rows before and after it resolve different
	// snapshots through the snapshot-at path.
	later := testRewards()
	later.RateCard = map[string]RateCardEntry{"model-a": {PromptCreditsPerMtok: 3000000, CompletionCreditsPerMtok: 4000000}}
	if _, err := store.InsertConfigSnapshot(ctx, later, base.Add(30*time.Second)); err != nil {
		t.Fatal(err)
	}
	pub := make([]byte, 32)
	for i := range pub {
		pub[i] = byte(i + 1)
	}
	type fixture struct {
		name     string
		hotPath  bool // write the ledger credit too
		mutate   func(t *testing.T, reqID string)
		wantDirt bool
	}
	exec := func(t *testing.T, q string, args ...any) {
		t.Helper()
		if _, err := store.db.Exec(q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	creditID := func(t *testing.T, reqID string) int64 {
		return scalar(t, store.db, `SELECT id FROM ledger_request_credits WHERE request_id = ?`, reqID)
	}
	routeFor := func(t *testing.T, reqID string) {
		t.Helper()
		insertVerifiedNVIDIALoopbackRouteSnapshot(t, store, SettlementReceiptIdentity{
			AccountScope: AccountScopeForSettlement(""), RequestID: reqID, AttemptN: 0, ProviderID: baseInput.ProviderID,
		}, pub, strings.Repeat("c", 64))
	}
	fixtures := []fixture{
		{name: "clean-1", hotPath: true},
		{name: "clean-2", hotPath: true},
		{name: "missing-credit", wantDirt: true},
		{name: "gross-mismatch", hotPath: true, wantDirt: true, mutate: func(t *testing.T, id string) {
			exec(t, `UPDATE ledger_request_credits SET gross_credits = gross_credits + 1 WHERE request_id = ?`, id)
		}},
		{name: "settled-mismatch", hotPath: true, wantDirt: true, mutate: func(t *testing.T, id string) {
			exec(t, `UPDATE ledger_request_credits SET gross_credits = gross_credits + 1 WHERE request_id = ?`, id)
			exec(t, `UPDATE ledger_request_credits SET settled = 1 WHERE request_id = ?`, id)
		}},
		{name: "quarantined-credit", hotPath: true, mutate: func(t *testing.T, id string) {
			exec(t, `UPDATE ledger_request_credits SET quarantined = 1, quarantine_reason = 'x' WHERE request_id = ?`, id)
		}},
		{name: "missing-identity", wantDirt: true, mutate: func(t *testing.T, id string) {
			exec(t, `DELETE FROM ledger_provider_identity_snapshots WHERE request_id = ?`, id)
		}},
		{name: "invalid-usage-unsettled", hotPath: true, wantDirt: true, mutate: func(t *testing.T, id string) {
			exec(t, `UPDATE request_log SET prompt_tokens = -1 WHERE request_id = ?`, id)
		}},
		{name: "invalid-usage-settled", hotPath: true, mutate: func(t *testing.T, id string) {
			exec(t, `UPDATE request_log SET prompt_tokens = -1 WHERE request_id = ?`, id)
			exec(t, `UPDATE ledger_request_credits SET settled = 1 WHERE request_id = ?`, id)
		}},
		{name: "unparseable-ts-settled", hotPath: true, mutate: func(t *testing.T, id string) {
			exec(t, `UPDATE request_log SET ts_utc = '1970-01-01T02:00:00.5x' WHERE request_id = ?`, id)
			exec(t, `UPDATE ledger_request_credits SET settled = 1 WHERE request_id = ?`, id)
		}},
		{name: "cache-quarantine", hotPath: true, wantDirt: true, mutate: func(t *testing.T, id string) {
			exec(t, `UPDATE request_log SET cache_quarantine_reason = 'ambiguous_cache' WHERE request_id = ?`, id)
		}},
		{name: "missing-config-snapshot", hotPath: true, wantDirt: true, mutate: func(t *testing.T, id string) {
			exec(t, `UPDATE ledger_provider_identity_snapshots SET config_snapshot_id = 999999 WHERE request_id = ?`, id)
		}},
		{name: "snapshot-at-before", hotPath: true, mutate: func(t *testing.T, id string) {
			exec(t, `UPDATE ledger_provider_identity_snapshots SET config_snapshot_id = NULL WHERE request_id = ?`, id)
		}},
		{name: "snapshot-at-after", hotPath: true, wantDirt: true, mutate: func(t *testing.T, id string) {
			// Moved past the later snapshot: its rates differ from the credit.
			exec(t, `UPDATE ledger_provider_identity_snapshots SET config_snapshot_id = NULL WHERE request_id = ?`, id)
			exec(t, `UPDATE request_log SET ts_utc = ? WHERE request_id = ?`, sqliteTimeText(base.Add(45*time.Second)), id)
		}},
		{name: "operator-row-missing", hotPath: true, wantDirt: true, mutate: func(t *testing.T, id string) {
			exec(t, `DELETE FROM ledger_operator_credits WHERE request_id = ?`, id)
		}},
		{name: "archived-settled", hotPath: true, mutate: func(t *testing.T, id string) {
			exec(t, `UPDATE ledger_request_credits SET settled = 1 WHERE request_id = ?`, id)
			exec(t, `PRAGMA foreign_keys = OFF`)
			exec(t, `INSERT INTO settlement_evidence_archived_credits (request_credit_id, request_id, archive_id, spec022_verified, archived_at_utc) VALUES (?, ?, 1, 0, '2026-01-01T00:00:00Z')`, creditID(t, id), id)
		}},
		{name: "route-enforce", hotPath: true, mutate: func(t *testing.T, id string) { routeFor(t, id) }},
		{name: "route-claims-pool", hotPath: true, mutate: func(t *testing.T, id string) {
			routeFor(t, id)
			// A throwaway database: lift the immutability trigger to plant
			// snapshots the full load rejects.
			exec(t, `DROP TRIGGER IF EXISTS trg_srs_immutable`)
			exec(t, `UPDATE settlement_route_snapshots SET route_snapshot_json = json_set(route_snapshot_json, '$.expected_model_hash_source', 'pool_manifest') WHERE request_id = ?`, id)
		}},
		{name: "route-bad-json", hotPath: true, mutate: func(t *testing.T, id string) {
			routeFor(t, id)
			exec(t, `DROP TRIGGER IF EXISTS trg_srs_immutable`)
			exec(t, `UPDATE settlement_route_snapshots SET route_snapshot_json = '{' WHERE request_id = ?`, id)
		}},
		{name: "pool-model", hotPath: true, wantDirt: true},
		{name: "account-row", hotPath: true},
		{name: "dup-key-a", hotPath: true},
		{name: "dup-key-b", mutate: func(t *testing.T, id string) {
			// A second request_log row that resolves to dup-key-a's credit:
			// same request, same attempt ordinal, same provider.
			exec(t, `UPDATE request_log SET request_id = 'oracle-dup-key-a', attempt_n = 0 WHERE request_id = ?`, id)
			exec(t, `UPDATE ledger_provider_identity_snapshots SET request_id = 'oracle-dup-key-a' WHERE request_id = ?`, id)
		}},
	}
	var wantDirtyReq []string
	for i, f := range fixtures {
		reqID := "oracle-" + f.name
		row, input := baseRow, baseInput
		row.RequestID, input.RequestID = reqID, reqID
		row.ProviderAssignedID = fmt.Sprintf("oracle-assigned-%02d", i)
		input.ProviderAssignedID = row.ProviderAssignedID
		row.TSUtc = base.Add(time.Duration(i) * time.Second)
		input.TSUtc = row.TSUtc
		if f.name == "account-row" {
			row.AccountID = "buyer-a"
		}
		if f.name == "pool-model" {
			row.Model = "pool/QpsclmzwdJaWJTk3zowcXQ/creator-mlx"
			input.Model = row.Model
			input.RateEntry = RateFor(testRewards().RateCard, "default")
			if !poolmanifest.IsPoolModelID(row.Model) {
				t.Fatal("fixture model must be a pool model id")
			}
		}
		var err error
		if f.hotPath && f.name != "pool-model" {
			err = store.WriteHotPath(ctx, reqStore, row, input)
		} else {
			err = store.WriteRequestLogWithIdentity(ctx, reqStore, row, input)
			if err == nil && f.name == "pool-model" {
				insertValidLedgerCreditForTest(t, ctx, store, input)
			}
		}
		if err != nil {
			t.Fatalf("%s: %v", f.name, err)
		}
		if f.mutate != nil {
			f.mutate(t, reqID)
		}
		if f.wantDirt {
			wantDirtyReq = append(wantDirtyReq, reqID)
		}
	}
	exec(t, `PRAGMA foreign_keys = ON`)
	in := RecoverInput{ScanFrom: time.Unix(0, 0).UTC(), ScanTo: base.Add(time.Hour), Source: "nightly_reconcile"}
	ids := recoveryRequestLogIDs(t, store.db, in)
	if len(ids) != len(fixtures) {
		t.Fatalf("fixture rows=%d want %d", len(ids), len(fixtures))
	}
	batched, serial, batchedDirty, serialDirty, _, _ := prefilterBoth(t, store, in, ids)
	if batched != serial || !reflect.DeepEqual(batchedDirty, serialDirty) {
		t.Fatalf("batched stats=%+v dirty=%v, serial stats=%+v dirty=%v", batched, batchedDirty, serial, serialDirty)
	}
	var gotDirtyReq []string
	for _, id := range batchedDirty {
		var reqID string
		if err := store.db.QueryRow(`SELECT request_id FROM request_log WHERE id = ?`, id).Scan(&reqID); err != nil {
			t.Fatal(err)
		}
		gotDirtyReq = append(gotDirtyReq, reqID)
	}
	if !sameStringSet(gotDirtyReq, wantDirtyReq) {
		t.Fatalf("dirty rows=%v want %v", gotDirtyReq, wantDirtyReq)
	}
	if clean := int64(len(fixtures) - len(wantDirtyReq)); batched.scanned != clean || batched.providerGross <= 0 {
		t.Fatalf("clean stats=%+v want scanned=%d and positive gross", batched, clean)
	}
	// The dirty rows still recover through the authoritative write path
	// (without the settled mismatch, which fails a run by design).
	exec(t, `DELETE FROM request_log WHERE request_id = 'oracle-settled-mismatch'`)
	if err := store.RecoverLedger(ctx, in); err != nil {
		t.Fatalf("RecoverLedger: %v", err)
	}
	for _, c := range []struct {
		query string
		want  int64
	}{
		{`SELECT COUNT(*) FROM ledger_request_credits WHERE request_id = 'oracle-missing-credit' AND quarantined = 0 AND recovery_source = 'nightly_reconcile'`, 1},
		{`SELECT COUNT(*) FROM ledger_request_credits WHERE request_id = 'oracle-missing-identity' AND quarantined = 1 AND quarantine_reason = 'missing_provider_identity'`, 1},
		{`SELECT COUNT(*) FROM ledger_request_credits WHERE request_id = 'oracle-gross-mismatch' AND quarantined = 1 AND quarantine_reason = 'reconciliation_mismatch'`, 1},
		{`SELECT COUNT(*) FROM ledger_request_credits WHERE request_id = 'oracle-clean-1' AND quarantined = 0`, 1},
	} {
		if got := scalar(t, store.db, c.query); got != c.want {
			t.Fatalf("%s = %d want %d", c.query, got, c.want)
		}
	}
}

// The verified-receipt case end to end: a request_log row with an account,
// an enforce credit and a closed receipt whose bound usage prices it. The
// batched prefilter must agree with the per-row prefilter clean, and again
// once the credit no longer matches its receipt.
func TestPrefilterLedgerRequestBatchVerifiedReceiptMatchesSerialOracle(t *testing.T) {
	reqStore, store := newRequestAndBillingStores(t)
	requestID, ts := seedVerifiedReceiptRecoveryRow(t, reqStore, store)
	in := RecoverInput{ScanFrom: ts.Add(-time.Minute), ScanTo: ts.Add(time.Minute), Source: "startup_scan"}
	ids := recoveryRequestLogIDs(t, store.db, in)
	creditID := scalar(t, store.db, `SELECT id FROM ledger_request_credits WHERE request_id = ?`, requestID)
	if _, ok, err := queryVerifiedReceiptUsage(context.Background(), store.db, creditID); err != nil || !ok {
		t.Fatalf("fixture has no receipt-bound usage: ok=%v err=%v", ok, err)
	}
	batched, serial, batchedDirty, serialDirty, batchedQueries, _ := prefilterBoth(t, store, in, ids)
	if batched != serial || len(batchedDirty) != 0 || len(serialDirty) != 0 || batched.scanned != 1 || batched.providerGross != 4 || batched.buyerEquivalent != 4 {
		t.Fatalf("receipt-bound credit batched=%+v/%v serial=%+v/%v want clean 4/4", batched, batchedDirty, serial, serialDirty)
	}
	if batchedQueries != 8 {
		t.Fatalf("batched queries=%d want 8", batchedQueries)
	}
	if _, err := store.db.Exec(`UPDATE ledger_request_credits SET gross_credits = gross_credits + 1 WHERE id = ?`, creditID); err != nil {
		t.Fatal(err)
	}
	batched, serial, batchedDirty, serialDirty, _, _ = prefilterBoth(t, store, in, ids)
	if batched != serial || !reflect.DeepEqual(batchedDirty, serialDirty) || len(batchedDirty) != 1 {
		t.Fatalf("mismatched receipt-bound credit batched=%+v/%v serial=%+v/%v want one dirty", batched, batchedDirty, serial, serialDirty)
	}
}

func sameStringSet(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	seen := map[string]int{}
	for _, s := range a {
		seen[s]++
	}
	for _, s := range b {
		seen[s]--
	}
	for _, n := range seen {
		if n != 0 {
			return false
		}
	}
	return true
}

// The prefilter's statement count is fixed per batch, not per row, while
// the per-row prefilter it replaces sends several per row.
func TestPrefilterLedgerRequestBatchQueryCountIsPerBatch(t *testing.T) {
	counts := map[int][2]int{}
	for _, n := range []int{16, recoverLedgerBatchRows} {
		reqStore, store := newRequestAndBillingStores(t)
		in := seedCleanRecoveryFixture(t, reqStore, store, n)
		ids := recoveryRequestLogIDs(t, store.db, in)
		if len(ids) != n {
			t.Fatalf("rows=%d want %d", len(ids), n)
		}
		batched, serial, batchedDirty, serialDirty, batchedQueries, serialQueries := prefilterBoth(t, store, in, ids)
		if batched != serial || len(batchedDirty) != 0 || len(serialDirty) != 0 || batched.scanned != int64(n) {
			t.Fatalf("n=%d batched=%+v/%v serial=%+v/%v want all %d clean", n, batched, batchedDirty, serial, serialDirty, n)
		}
		counts[n] = [2]int{batchedQueries, serialQueries}
	}
	small, full := counts[16], counts[recoverLedgerBatchRows]
	// request rows, identities, route snapshots, credits, operator rows,
	// receipt usage, archive marks, one config snapshot.
	const perBatch = 8
	if small[0] != perBatch || full[0] != perBatch {
		t.Fatalf("batched prefilter queries: 16 rows=%d, %d rows=%d; want %d each", small[0], recoverLedgerBatchRows, full[0], perBatch)
	}
	if full[1] < 5*recoverLedgerBatchRows {
		t.Fatalf("serial oracle sent %d queries for %d rows; the count test no longer tells batched from per-row", full[1], recoverLedgerBatchRows)
	}
}

// Rows the batch did not load, and receipt evidence the single-row read
// would choose from arbitrarily, route to the write path.
func TestRecoveryPrefilterLookupsUnresolvedRoutesDirty(t *testing.T) {
	ctx := context.Background()
	l := &recoveryPrefilterLookups{
		identities:        map[recoveryIdentityKey]recoveryIdentity{},
		identitiesQueried: map[recoveryIdentityKey]bool{},
		routes:            map[SettlementReceiptIdentity]recoveryRouteRow{},
		routesQueried:     map[SettlementReceiptIdentity]bool{},
		credits:           map[recoveryCreditKey]existingCreditRow{},
		creditsQueried:    map[recoveryCreditKey]bool{},
		operatorSums:      map[int64]recoveryOperatorSum{},
		receipts:          map[int64]string{7: "{}"},
		receiptAmbiguous:  map[int64]bool{7: true},
		archived:          map[int64]bool{},
		evidenceQueried:   map[int64]bool{7: true},
	}
	input := HotPathInput{RequestID: "r", AttemptN: 0, ProviderID: "p"}
	if _, _, _, _, _, _, err := l.inspectExistingCredit(ctx, input, BilledRow{}); !errors.Is(err, errRecoveryPrefilterUnresolved) {
		t.Fatalf("unqueried credit err=%v want unresolved", err)
	}
	if _, _, _, ok := l.settlementPolicy(SettlementReceiptIdentity{RequestID: "r"}, ""); ok {
		t.Fatal("unqueried route resolved")
	}
	if _, _, err := l.receiptUsage(ctx, 7); !errors.Is(err, errRecoveryPrefilterUnresolved) {
		t.Fatalf("ambiguous receipt err=%v want unresolved", err)
	}
	if _, _, err := l.operatorCredits(ctx, 8); !errors.Is(err, errRecoveryPrefilterUnresolved) {
		t.Fatalf("unqueried operator rows err=%v want unresolved", err)
	}
	if _, err := l.evidenceArchived(ctx, 8); !errors.Is(err, errRecoveryPrefilterUnresolved) {
		t.Fatalf("unqueried archive err=%v want unresolved", err)
	}
	// A quarantined existing credit ends before any evidence read, as the
	// single-row read does.
	key := recoveryCreditKey{"r", 0, "p"}
	l.creditsQueried[key] = true
	l.credits[key] = existingCreditRow{id: 9, quarantined: 1}
	if id, gross, expected, exists, mismatch, settledErr, err := l.inspectExistingCredit(ctx, input, BilledRow{}); id != 9 || gross != 0 || expected != 0 || !exists || mismatch || settledErr != nil || err != nil {
		t.Fatalf("quarantined credit got id=%d gross=%d expected=%d exists=%v mismatch=%v settled=%v err=%v", id, gross, expected, exists, mismatch, settledErr, err)
	}
}

func TestRouteSnapshotJSONMayBePoolManifest(t *testing.T) {
	for raw, want := range map[string]bool{
		`{"expected_model_hash_source":"pool_manifest"}`: true,
		`{"expected_model_hash_source":"catalog"}`:       false,
		`{}`:                               false,
		`{`:                                true,
		`{"expected_model_hash_source":1}`: true,
	} {
		if got := routeSnapshotJSONMayBePoolManifest(raw); got != want {
			t.Errorf("%s: got %v want %v", raw, got, want)
		}
	}
}

// recoveryValuesScan is what a VALUES-keyed batch read may scan: the
// batch's own bound keys (the CTE k and its constant rows), never a table.
var recoveryValuesScan = []string{"k", fmt.Sprint(recoverLedgerBatchRows)}

// Every batched prefilter read and the orphan floor reads keep an indexed
// plan on the production schema, without statistics and after ANALYZE.
func TestRecoveryPrefilterBatchQueryPlans(t *testing.T) {
	n := recoverLedgerBatchRows
	ids := planPlaceholders(n)
	cases := []planCase{
		{name: "prefilter identities", class: "periodic", src: "code", sql: recoveryPrefilterIdentitySQL(recoveryValuesRows(n, 3)),
			want: []string{"SEARCH lpis USING INDEX", "(request_id=? AND attempt_n=? AND provider_assigned_id=?)"}, allowScan: recoveryValuesScan},
		{name: "prefilter route snapshots", class: "periodic", src: "code", sql: recoveryPrefilterRouteSQL(recoveryValuesRows(n, 4)),
			want: []string{"SEARCH srs USING INDEX", "(account_scope=? AND request_id=? AND attempt_n=? AND provider_id=?)"}, allowScan: recoveryValuesScan},
		{name: "prefilter credits", class: "periodic", src: "code", sql: recoveryPrefilterCreditSQL(recoveryValuesRows(n, 3)),
			want: []string{"SEARCH lrc USING INDEX", "(request_id=? AND attempt_n=? AND provider_id=?)"}, allowScan: recoveryValuesScan},
		{name: "prefilter operator rows", class: "periodic", src: "code", sql: recoveryPrefilterOperatorSQL(ids),
			want: []string{"(request_credit_id=?)"}},
		{name: "prefilter receipt usage", class: "periodic", src: "code", sql: recoveryPrefilterReceiptSQL(ids),
			want: []string{"SEARCH lrc USING INTEGER PRIMARY KEY (rowid=?)"}},
		{name: "prefilter archive marks", class: "periodic", src: "code", sql: recoveryPrefilterArchivedSQL(ids),
			want: []string{"INTEGER PRIMARY KEY (rowid=?)"}},
		{name: "prefilter snapshot at", class: "periodic", src: "code", sql: recoverySnapshotIDAtSQL,
			want: []string{"idx_lcs_effective_at (effective_at_utc<?)"}},
		{name: "orphan floor oldest request_log", class: "periodic", src: "code", sql: oldestRequestLogTSSQL,
			want: []string{"SEARCH request_log USING COVERING INDEX"}},
		{name: "orphan floor next request_log", class: "periodic", src: "code", sql: oldestRequestLogTSAfterSQL,
			want: []string{"SEARCH request_log USING COVERING INDEX", "(ts_utc>?)"}},
	}
	dbs := openPlanInventoryDBs(t)
	runPlanInventory(t, "no-stats", dbs, cases)
	for _, db := range dbs {
		planFillAndAnalyze(t, db, 1000, planFinishedRows)
	}
	runPlanInventory(t, "analyzed", dbs, cases)
}

// The batched reads repeat the single-row reads' columns and predicates;
// the query-plan inventory ties those single-row reads to recovery.go and
// snapshot.go, so an edit to either side that the other misses fails here.
func TestRecoveryPrefilterBatchSQLMatchesSingleRowReads(t *testing.T) {
	entries := map[string]string{}
	for _, c := range planResolve(t, planInventoryCoordinator()) {
		entries[c.name] = normaliseSQL(c.sql)
	}
	get := func(name string) string {
		t.Helper()
		s, ok := entries[name]
		if !ok {
			t.Fatalf("inventory entry %q missing", name)
		}
		return s
	}

	receipt := get("recovery existing credit verified receipt")
	receipt = strings.Replace(receipt, "SELECT sao.usage_canonical_json FROM ledger_request_credits lrc", "SELECT lrc.id, sao.usage_canonical_json FROM ledger_request_credits lrc NOT INDEXED", 1)
	receipt = strings.Replace(receipt, "WHERE lrc.id = ?", "WHERE lrc.id IN (?)", 1)
	receipt = strings.TrimSuffix(receipt, " LIMIT 1")
	if got := normaliseSQL(recoveryPrefilterReceiptSQL("?")); got != receipt {
		t.Errorf("batched receipt read drifted from the single-row read:\n got %s\nwant %s", got, receipt)
	}

	operator := get("recovery existing credit operator rows")
	if want := strings.Replace(strings.Replace(operator, "SELECT ", "SELECT request_credit_id, ", 1), "request_credit_id = ?", "request_credit_id IN (?) GROUP BY request_credit_id", 1); normaliseSQL(recoveryPrefilterOperatorSQL("?")) != want {
		t.Errorf("batched operator read drifted: got %s want %s", normaliseSQL(recoveryPrefilterOperatorSQL("?")), want)
	}

	at := get("recovery config snapshot at")
	if want := strings.Replace(at, "SELECT id, provider_share_bps, global_multiplier_ppm, rate_card_json", "SELECT id", 1); normaliseSQL(recoverySnapshotIDAtSQL) != want {
		t.Errorf("snapshot-at id read drifted: got %s want %s", normaliseSQL(recoverySnapshotIDAtSQL), want)
	}

	// The keyed reads: the batched read selects the single-row read's
	// columns (less any the prefilter does not use), matches on exactly its
	// WHERE keys, and drops only an ORDER BY/LIMIT that a UNIQUE key over
	// those columns makes moot.
	keyed := []struct {
		entry, table string
		batched      string
		unused       []string
	}{
		{"recovery provider identity", "ledger_provider_identity_snapshots", recoveryPrefilterIdentitySQL("(?, ?, ?)"), []string{"runtime_source"}},
		{"recovery settlement policy", "settlement_route_snapshots", recoveryPrefilterRouteSQL("(?, ?, ?, ?)"), nil},
		{"recovery existing credit", "ledger_request_credits", recoveryPrefilterCreditSQL("(?, ?, ?)"), nil},
	}
	dbs := openPlanInventoryDBs(t)
	for _, c := range keyed {
		cols, table, keys, tail := parseSingleRowRead(t, get(c.entry))
		if table != c.table {
			t.Errorf("%s: table %q want %q", c.entry, table, c.table)
		}
		if tail != "" && tail != "LIMIT 1" && tail != "ORDER BY id DESC LIMIT 1" {
			t.Errorf("%s: single-row read ends %q; the batched read does not reproduce it", c.entry, tail)
		}
		bcols, bkeys := parseBatchedRead(t, c.batched)
		if !sameStringSet(keys, bkeys) {
			t.Errorf("%s: single-row keys %v, batched keys %v", c.entry, keys, bkeys)
		}
		have := map[string]bool{}
		for _, col := range append(bcols, c.unused...) {
			have[col] = true
		}
		for _, col := range cols {
			if !have[col] {
				t.Errorf("%s: batched read lacks column %q", c.entry, col)
			}
		}
		if !tableHasUniqueKey(t, dbs[""], table, keys) {
			t.Errorf("%s: no UNIQUE key over %v on %s; the batched read cannot drop ORDER BY/LIMIT", c.entry, keys, table)
		}
	}
}

// parseSingleRowRead splits a normalised single-row keyed read
// "SELECT cols FROM table WHERE a = ? AND b = ? [tail]".
func parseSingleRowRead(t *testing.T, q string) (cols []string, table string, keys []string, tail string) {
	t.Helper()
	sel := strings.TrimPrefix(q, "SELECT ")
	from := strings.Index(sel, " FROM ")
	where := strings.Index(sel, " WHERE ")
	if from < 0 || where < from {
		t.Fatalf("unexpected single-row read %q", q)
	}
	cols = splitSQLList(sel[:from])
	table = strings.TrimSpace(sel[from+len(" FROM ") : where])
	pred := sel[where+len(" WHERE "):]
	for _, cut := range []string{" ORDER BY ", " LIMIT "} {
		if i := strings.Index(pred, cut); i >= 0 {
			tail = strings.TrimSpace(pred[i:])
			pred = pred[:i]
			break
		}
	}
	for _, term := range strings.Split(pred, " AND ") {
		term = strings.TrimSpace(term)
		if !strings.HasSuffix(term, " = ?") {
			t.Fatalf("single-row read %q has a non-key predicate %q; the batched read does not reproduce it", q, term)
		}
		keys = append(keys, strings.TrimSuffix(term, " = ?"))
	}
	return cols, table, keys, tail
}

// splitSQLList splits a select list at top-level commas, so an expression
// such as COALESCE(x, 0) stays whole.
func splitSQLList(list string) []string {
	var out []string
	depth, start := 0, 0
	for i, r := range list {
		switch r {
		case '(':
			depth++
		case ')':
			depth--
		case ',':
			if depth == 0 {
				out = append(out, strings.TrimSpace(list[start:i]))
				start = i + 1
			}
		}
	}
	return append(out, strings.TrimSpace(list[start:]))
}

// parseBatchedRead returns the table columns a VALUES-keyed batched read
// selects (alias stripped, k.* key echo dropped) and the columns its ON
// clause matches to k.
func parseBatchedRead(t *testing.T, q string) (cols, keys []string) {
	t.Helper()
	q = normaliseSQL(q)
	sel := q[strings.Index(q, " SELECT ")+len(" SELECT "):]
	from := strings.Index(sel, " FROM k ")
	on := strings.Index(sel, " ON ")
	if from < 0 || on < from {
		t.Fatalf("unexpected batched read %q", q)
	}
	for _, c := range splitSQLList(sel[:from]) {
		if strings.HasPrefix(c, "k.") {
			continue
		}
		if i := strings.Index(c, "."); i >= 0 && !strings.Contains(c[:i], "(") {
			c = c[i+1:]
		}
		c = strings.ReplaceAll(c, "lrc.", "")
		cols = append(cols, c)
	}
	for _, term := range strings.Split(sel[on+len(" ON "):], " AND ") {
		parts := strings.Split(strings.TrimSpace(term), " = ")
		if len(parts) != 2 || !strings.HasPrefix(parts[1], "k.") {
			t.Fatalf("batched read %q has a non-key ON term %q", q, term)
		}
		col := parts[0][strings.Index(parts[0], ".")+1:]
		if "k."+col != parts[1] {
			t.Fatalf("batched read %q matches %s to %s", q, parts[0], parts[1])
		}
		keys = append(keys, col)
	}
	return cols, keys
}

func tableHasUniqueKey(t *testing.T, db *sql.DB, table string, cols []string) bool {
	t.Helper()
	rows, err := db.Query(`SELECT name FROM pragma_index_list(?) WHERE "unique" = 1 AND partial = 0`, table)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		names = append(names, name)
	}
	_ = rows.Close()
	for _, name := range names {
		var idxCols []string
		r, err := db.Query(`SELECT name FROM pragma_index_info(?)`, name)
		if err != nil {
			t.Fatal(err)
		}
		for r.Next() {
			var c string
			if err := r.Scan(&c); err != nil {
				t.Fatal(err)
			}
			idxCols = append(idxCols, c)
		}
		_ = r.Close()
		if sameStringSet(idxCols, cols) {
			return true
		}
	}
	return false
}

// #766 item 1: raising request_log_retention_days moves the retention floor
// back across request_log rows the shorter retention already pruned. A
// credit there has lost its request_log to retention and must not be
// quarantined as missing_request_log; a credit inside the surviving
// request_log is still an orphan.
func TestRecoverLedger_RaisedRetentionDoesNotQuarantinePrunedCredits(t *testing.T) {
	ctx := context.Background()
	reqStore, store := newRequestAndBillingStores(t)
	now := time.Now().UTC()
	// The old 14-day retention pruned everything before now-14d; the
	// coordinator restarted with 30 days.
	store.SetRequestLogRetention(30 * 24 * time.Hour)
	input, row := testHotPathInput(t, store)
	oldest := now.Add(-14 * 24 * time.Hour)
	row.RequestID, input.RequestID = "surviving-oldest", "surviving-oldest"
	row.TSUtc, input.TSUtc = oldest, oldest
	if err := store.WriteHotPath(ctx, reqStore, row, input); err != nil {
		t.Fatal(err)
	}
	pruned := now.Add(-20 * 24 * time.Hour) // inside the new retention floor, before the surviving log
	orphan := now.Add(-5 * 24 * time.Hour)  // inside the surviving log: a real orphan
	insertCredit(t, store.db, "provider-pruned", pruned, 500)
	insertCredit(t, store.db, "provider-orphan", orphan, 500)
	in := RecoverInput{ScanFrom: now.Add(-40 * 24 * time.Hour), ScanTo: now.Add(-time.Hour), Source: "nightly_reconcile"}
	if err := store.RecoverLedger(ctx, in); err != nil {
		t.Fatal(err)
	}
	if got := scalar(t, store.db, `SELECT quarantined FROM ledger_request_credits WHERE provider_id = 'provider-pruned'`); got != 0 {
		t.Fatalf("credit whose request_log the old retention pruned quarantined=%d want 0", got)
	}
	if got := scalar(t, store.db, `SELECT COUNT(*) FROM ledger_request_credits WHERE provider_id = 'provider-orphan' AND quarantined = 1 AND quarantine_reason = 'missing_request_log'`); got != 1 {
		t.Fatalf("orphan inside the surviving request_log quarantined=%d want 1", got)
	}
	if got := scalar(t, store.db, `SELECT orphan_credit_rows_quarantined FROM ledger_reconciliation_runs ORDER BY id DESC LIMIT 1`); got != 1 {
		t.Fatalf("run orphan_credit_rows_quarantined=%d want 1", got)
	}
}

func TestOrphanScanInputFloorSources(t *testing.T) {
	ctx := context.Background()
	reqStore, store := newRequestAndBillingStores(t)
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	in := RecoverInput{ScanFrom: now.Add(-60 * 24 * time.Hour), ScanTo: now, Source: "nightly_reconcile"}

	// Unknown retention: no floor at all.
	if got, floor, err := store.orphanScanInput(ctx, in, now, time.Time{}); err != nil || floor.clamped || !got.ScanFrom.Equal(in.ScanFrom) {
		t.Fatalf("unknown retention got %v floor=%+v err=%v", got.ScanFrom, floor, err)
	}
	store.SetRequestLogRetention(30 * 24 * time.Hour)
	retentionFloor := now.Add(-29 * 24 * time.Hour)
	// Empty request_log: the retention floor alone.
	if got, floor, err := store.orphanScanInput(ctx, in, now, time.Time{}); err != nil || !floor.clamped || floor.source != orphanFloorSourceRetention || !got.ScanFrom.Equal(retentionFloor) {
		t.Fatalf("empty request_log got %v floor=%+v err=%v", got.ScanFrom, floor, err)
	}
	// Malformed values that sort first are stepped over.
	input, row := testHotPathInput(t, store)
	oldest := now.Add(-10 * 24 * time.Hour)
	for i, ts := range []time.Time{oldest, oldest.Add(time.Hour)} {
		row.RequestID = fmt.Sprintf("floor-%d", i)
		input.RequestID = row.RequestID
		row.TSUtc, input.TSUtc = ts, ts
		if err := store.WriteRequestLogWithIdentity(ctx, reqStore, row, input); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := store.db.Exec(`UPDATE request_log SET ts_utc = '0000-bad' WHERE request_id = 'floor-1'`); err != nil {
		t.Fatal(err)
	}
	byLog := oldest
	got, floor, err := store.orphanScanInput(ctx, in, now, time.Time{})
	if err != nil || !floor.clamped || floor.source != orphanFloorSourceOldestLog || !got.ScanFrom.Equal(byLog) {
		t.Fatalf("oldest-row floor got %v floor=%+v err=%v want %v", got.ScanFrom, floor, err, byLog)
	}
	// A whitespace-padded value sorts first and would parse to any time: it
	// counts as malformed.
	if _, err := store.db.Exec(`UPDATE request_log SET ts_utc = ' 2099-01-01T00:00:00Z' WHERE request_id = 'floor-1'`); err != nil {
		t.Fatal(err)
	}
	if got, floor, err := store.orphanScanInput(ctx, in, now, time.Time{}); err != nil || floor.source != orphanFloorSourceOldestLog || !got.ScanFrom.Equal(byLog) {
		t.Fatalf("padded value got %v floor=%+v err=%v want %v", got.ScanFrom, floor, err, byLog)
	}
	// More malformed values than the probe budget in front of a valid one:
	// the retention floor alone, with a Warn.
	for i := 0; i < recoverOrphanOldestLogProbes; i++ {
		row.RequestID = fmt.Sprintf("floor-bad-%d", i)
		input.RequestID = row.RequestID
		row.TSUtc, input.TSUtc = oldest, oldest
		if err := store.WriteRequestLogWithIdentity(ctx, reqStore, row, input); err != nil {
			t.Fatal(err)
		}
		if _, err := store.db.Exec(`UPDATE request_log SET ts_utc = ? WHERE request_id = ?`, fmt.Sprintf("0000-bad-%02d", i), row.RequestID); err != nil {
			t.Fatal(err)
		}
	}
	buf := captureSlog(t)
	orphanFloorProbeWarnedAt.Store(0)
	t.Cleanup(func() { orphanFloorProbeWarnedAt.Store(0) })
	if got, floor, err := store.orphanScanInput(ctx, in, now, time.Time{}); err != nil || floor.source != orphanFloorSourceRetention || !got.ScanFrom.Equal(retentionFloor) {
		t.Fatalf("probe budget exhausted got %v floor=%+v err=%v want retention floor", got.ScanFrom, floor, err)
	}
	if !strings.Contains(buf.String(), "level=WARN") || !strings.Contains(buf.String(), "do not parse") {
		t.Fatalf("probe exhaustion not logged: %q", buf.String())
	}
	// The next batch of the run does not warn again.
	buf.Reset()
	if _, _, err := store.orphanScanInput(ctx, in, now, time.Time{}); err != nil || strings.Contains(buf.String(), "do not parse") {
		t.Fatalf("probe exhaustion warned again: %q err=%v", buf.String(), err)
	}
	// Only malformed values: the retention floor alone.
	if _, err := store.db.Exec(`UPDATE request_log SET ts_utc = '0000-bad-' || id`); err != nil {
		t.Fatal(err)
	}
	if got, floor, err := store.orphanScanInput(ctx, in, now, time.Time{}); err != nil || floor.source != orphanFloorSourceRetention || !got.ScanFrom.Equal(retentionFloor) {
		t.Fatalf("malformed-only request_log got %v floor=%+v err=%v", got.ScanFrom, floor, err)
	}
	// The floor never moves back within a run.
	prev := now.Add(-3 * 24 * time.Hour)
	if got, floor, err := store.orphanScanInput(ctx, in, now, prev); err != nil || floor.source != orphanFloorSourcePreviousBatch || !got.ScanFrom.Equal(prev) {
		t.Fatalf("previous floor got %v floor=%+v err=%v want %v", got.ScanFrom, floor, err, prev)
	}
	// A window already inside the floor is left alone.
	inside := RecoverInput{ScanFrom: now.Add(-time.Hour), ScanTo: now}
	if got, floor, err := store.orphanScanInput(ctx, inside, now, time.Time{}); err != nil || floor.clamped || !got.ScanFrom.Equal(inside.ScanFrom) {
		t.Fatalf("inside window got %v floor=%+v err=%v", got.ScanFrom, floor, err)
	}
}

func captureSlog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &buf
}

// #766 item 2: with request_log_retention_days = nightly window + 1 day, the
// orphan floor raises every nightly window start by recovery_grace_seconds;
// that expected shape logs at Info. A larger raise (a resumed old window)
// stays a Warn.
func TestRecoverLedger_OrphanFloorLogLevel(t *testing.T) {
	const msg = "ledger recovery orphan scan starts inside the request_log window"
	for _, tc := range []struct {
		name      string
		windowAge time.Duration
		want      string
	}{
		{name: "nightly", windowAge: 7 * 24 * time.Hour, want: "level=INFO"},
		{name: "resumed-old-window", windowAge: 10 * 24 * time.Hour, want: "level=WARN"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, store := newRequestAndBillingStores(t)
			const grace = 900
			store.SetSettlementConfig(SettlementConfig{CadenceDays: 7, NightlyReconcileWindowDays: 7, RecoveryGraceSeconds: grace})
			store.SetRequestLogRetention(8 * 24 * time.Hour)
			buf := captureSlog(t)
			to := time.Now().UTC().Add(-grace * time.Second)
			in := RecoverInput{ScanFrom: to.Add(-tc.windowAge), ScanTo: to, Source: "nightly_reconcile"}
			if err := store.RecoverLedger(context.Background(), in); err != nil {
				t.Fatal(err)
			}
			var line string
			for _, l := range strings.Split(buf.String(), "\n") {
				if strings.Contains(l, msg) {
					line = l
				}
			}
			if line == "" {
				t.Fatalf("no orphan floor log line in %q", buf.String())
			}
			if !strings.Contains(line, tc.want) || !strings.Contains(line, "floor_source=retention") {
				t.Fatalf("orphan floor log %q want %s floor_source=retention", line, tc.want)
			}
		})
	}
}

func TestOrphanScanFloorLogLevel(t *testing.T) {
	for _, tc := range []struct {
		shift, grace time.Duration
		want         slog.Level
	}{
		{shift: 900 * time.Second, grace: 900 * time.Second, want: slog.LevelInfo},
		{shift: 900*time.Second + recoverOrphanFloorLogSlack, grace: 900 * time.Second, want: slog.LevelInfo},
		{shift: 900*time.Second + recoverOrphanFloorLogSlack + time.Second, grace: 900 * time.Second, want: slog.LevelWarn},
		{shift: time.Minute, grace: 0, want: slog.LevelInfo},
		{shift: 24 * time.Hour, grace: 0, want: slog.LevelWarn},
		{shift: time.Minute, grace: -time.Hour, want: slog.LevelInfo},
	} {
		if got := orphanScanFloorLogLevel(tc.shift, tc.grace); got != tc.want {
			t.Errorf("shift=%v grace=%v got %v want %v", tc.shift, tc.grace, got, tc.want)
		}
	}
}

func newRecoveryPrefilterLookupsForTest(q snapshotQueryer) *recoveryPrefilterLookups {
	return &recoveryPrefilterLookups{
		identities:        map[recoveryIdentityKey]recoveryIdentity{},
		identitiesQueried: map[recoveryIdentityKey]bool{},
		routes:            map[SettlementReceiptIdentity]recoveryRouteRow{},
		routesQueried:     map[SettlementReceiptIdentity]bool{},
		credits:           map[recoveryCreditKey]existingCreditRow{},
		creditsQueried:    map[recoveryCreditKey]bool{},
		operatorSums:      map[int64]recoveryOperatorSum{},
		receipts:          map[int64]string{},
		receiptAmbiguous:  map[int64]bool{},
		archived:          map[int64]bool{},
		evidenceQueried:   map[int64]bool{},
		snapshots:         newCachedRecoverySnapshots(q),
	}
}

// An enforce credit with a closed receipt-bound verdict: the batched
// receipt read must return the usage the single-row read returns, the
// batched inspection must price from it exactly as the write path's
// inspection does, and two differing payable outputs route the row to the
// write path through the real statements.
func TestRecoveryPrefilterBatchVerifiedReceiptMatchesSingleRowRead(t *testing.T) {
	ctx := context.Background()
	f := seedRelayBlindAttempt(t, nil)
	f.ingest(t, f.input.Envelope)
	db := f.store.db
	creditID := scalar(t, db, `SELECT id FROM ledger_request_credits WHERE request_id = ?`, f.identity.RequestID)
	single, ok, err := queryVerifiedReceiptUsage(ctx, db, creditID)
	if err != nil || !ok || single == "" {
		t.Fatalf("fixture has no receipt-bound usage: ok=%v err=%v", ok, err)
	}

	input := HotPathInput{RequestID: f.identity.RequestID, AttemptN: int(f.identity.AttemptN), ProviderID: f.identity.ProviderID, Model: f.input.RouteSnapshot.ModelID}
	prompt, completion := int64(37), int64(9)
	input.PromptTokens, input.CompletionTokens = &prompt, &completion
	input.RateEntry = RateCardEntry{PromptCreditsPerMtok: 1, CompletionCreditsPerMtok: 1}
	input.MultiplierPPM, input.ProviderShareBps = 1000000, 10000
	expected := ComputeCreditsWithCache(input.PromptTokens, nil, input.CompletionTokens, nil, UsageProviderReported, FaultNone, input.RateEntry, input.MultiplierPPM, input.ProviderShareBps)
	type inspected struct {
		id, gross, expectedGross int64
		exists, mismatch         bool
		settledErr, err          string
	}
	pack := func(id, gross, expectedGross int64, exists, mismatch bool, settledErr, err error) inspected {
		s := func(e error) string {
			if e == nil {
				return ""
			}
			return e.Error()
		}
		return inspected{id, gross, expectedGross, exists, mismatch, s(settledErr), s(err)}
	}
	want := pack(inspectExistingCreditQueryer(ctx, db, input, expected))
	if !want.exists || want.err != "" {
		t.Fatalf("single-row inspection=%+v", want)
	}

	load := func() *recoveryPrefilterLookups {
		t.Helper()
		l := newRecoveryPrefilterLookupsForTest(db)
		key := recoveryCreditKey{input.RequestID, input.AttemptN, input.ProviderID}
		l.creditsQueried[key] = true
		if err := l.loadCredits(ctx, db, []recoveryCreditKey{key}); err != nil {
			t.Fatal(err)
		}
		l.evidenceQueried[creditID] = true
		if err := l.loadEvidence(ctx, db, []int64{creditID}); err != nil {
			t.Fatal(err)
		}
		return l
	}
	l := load()
	if got := l.receipts[creditID]; got != single || l.receiptAmbiguous[creditID] {
		t.Fatalf("batched receipt usage=%q ambiguous=%v want %q", got, l.receiptAmbiguous[creditID], single)
	}
	if got := pack(l.inspectExistingCredit(ctx, input, expected)); got != want {
		t.Fatalf("batched inspection=%+v want %+v", got, want)
	}
	// The receipt decides the result: without it the same credit compares
	// differently, so the equality above is not vacuous.
	delete(l.receipts, creditID)
	if got := pack(l.inspectExistingCredit(ctx, input, expected)); got == want {
		t.Fatalf("inspection without the receipt still %+v; fixture does not exercise the receipt path", got)
	}

	// A second payable output with different usage for the same credit
	// (another account scope, same snapshot digest): the single-row read's
	// LIMIT 1 would pick one arbitrarily, so the batch sends it to the write
	// path.
	for _, stmt := range []string{
		`DROP TRIGGER IF EXISTS trg_srs_immutable`,
		`CREATE TEMP TABLE dup_srs AS SELECT * FROM settlement_route_snapshots`,
		`UPDATE dup_srs SET id = NULL, account_scope = 'acct_sha256:other'`,
		`INSERT INTO settlement_route_snapshots SELECT * FROM dup_srs`,
		`CREATE TEMP TABLE dup_sao AS SELECT * FROM settlement_attempt_outputs`,
		`UPDATE dup_sao SET id = NULL, account_scope = 'acct_sha256:other', usage_canonical_json = replace(usage_canonical_json, '37', '38')`,
		`INSERT INTO settlement_attempt_outputs SELECT * FROM dup_sao`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	l = load()
	if !l.receiptAmbiguous[creditID] {
		t.Fatalf("two differing payable outputs not marked ambiguous: receipts=%v", l.receipts)
	}
	if _, _, _, _, _, _, err := l.inspectExistingCredit(ctx, input, expected); !errors.Is(err, errRecoveryPrefilterUnresolved) {
		t.Fatalf("ambiguous receipt inspection err=%v want unresolved", err)
	}
}

func TestRecoveryPrefilterBindArgsBounded(t *testing.T) {
	if recoveryPrefilterMaxBindArgs > 999 {
		t.Fatalf("a full batch binds %d values in one statement; SQLite's historical limit is 999: chunk the batch reads", recoveryPrefilterMaxBindArgs)
	}
	for width, sql := range map[int]string{
		3: recoveryPrefilterIdentitySQL(recoveryValuesRows(recoverLedgerBatchRows, 3)),
		4: recoveryPrefilterRouteSQL(recoveryValuesRows(recoverLedgerBatchRows, 4)),
	} {
		if got := strings.Count(sql, "?"); got != width*recoverLedgerBatchRows || got > recoveryPrefilterMaxBindArgs {
			t.Errorf("width %d: %d placeholders", width, got)
		}
	}
}

// The oldest-row floor must not switch the orphan scan off on a young
// request_log: an orphan planted next to the only request_log rows is still
// quarantined (the integration crash-recovery journey).
func TestRecoverLedger_OrphanFloorKeepsYoungOrphansInScope(t *testing.T) {
	ctx := context.Background()
	reqStore, store := newRequestAndBillingStores(t)
	store.SetRequestLogRetention(30 * 24 * time.Hour)
	now := time.Now().UTC()
	planted := now.Add(-2 * time.Minute)
	input, row := testHotPathInput(t, store)
	row.RequestID, input.RequestID = "young-log", "young-log"
	row.TSUtc, input.TSUtc = planted, planted
	if err := store.WriteHotPath(ctx, reqStore, row, input); err != nil {
		t.Fatal(err)
	}
	insertCredit(t, store.db, "provider-young-orphan", planted, 500)
	in := RecoverInput{ScanFrom: now.Add(-24 * time.Hour), ScanTo: now, Source: "startup_scan"}
	if err := store.RecoverLedger(ctx, in); err != nil {
		t.Fatal(err)
	}
	if got := scalar(t, store.db, `SELECT COUNT(*) FROM ledger_request_credits WHERE provider_id = 'provider-young-orphan' AND quarantined = 1 AND quarantine_reason = 'missing_request_log'`); got != 1 {
		t.Fatalf("young orphan quarantined=%d want 1", got)
	}
}

// seedVerifiedReceiptRecoveryRow plants the fixture of
// TestRecoverLedger_AcceptsVerifiedReceiptSyncedCompletionAboveEstimate: a
// request_log row with an account, its identity, an enforce credit and a
// closed verified receipt whose bound usage prices the credit. It returns
// the request id and timestamp.
func seedVerifiedReceiptRecoveryRow(t *testing.T, reqStore *requestlog.Store, store *Store) (string, time.Time) {
	t.Helper()
	cfg := RewardsConfig{
		GlobalMultiplier: 1.0,
		ProviderShare:    0.90,
		RateCard: map[string]RateCardEntry{
			"default": {PromptCreditsPerMtok: 500000, CompletionCreditsPerMtok: 1000000},
			"qwen3-8b": {
				PromptCreditsPerMtok:     13500,
				CompletionCreditsPerMtok: 27000,
			},
		},
	}
	ts := time.Date(2026, 8, 5, 9, 21, 42, 0, time.UTC)
	snapshotID, err := store.InsertConfigSnapshot(context.Background(), cfg, ts.Add(-time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	route := testRouteSnapshot()
	route.RequestID = "verified-receipt-recovery"
	route.ProviderID = "provider-qwen"
	route.ModelID = "mlx-community/Qwen3-8B-4bit"
	route.RouteSnapshotMode = RouteSnapshotModeEnforce
	route.RouteSnapshotPolicyVersion = RouteSnapshotPolicyVersion
	route.RouteDecisionTSUnixMS = ts.UnixMilli()
	route.RequestStartTSUnixMS = ts.UnixMilli()
	route.PendingDeadlineSeconds = 30
	route.AccountScope = "acct_sha256:" + strings.Repeat("7", 64)
	routeDigest, err := store.InsertRouteSnapshot(context.Background(), route)
	if err != nil {
		t.Fatal(err)
	}
	prompt, completion, estimate := int64(20), int64(120), int64(65)
	if err := reqStore.Insert(context.Background(), requestlog.Row{
		TSUtc:               ts,
		RequestID:           route.RequestID,
		AccountID:           "buyer-a",
		Model:               route.ModelID,
		ProviderAssignedID:  "assigned-qwen",
		PromptTokens:        &prompt,
		CompletionTokens:    &completion,
		EstimatedCompTokens: &estimate,
		Status:              200,
		BuyerIP:             "127.0.0.1",
	}); err != nil {
		t.Fatal(err)
	}
	input := HotPathInput{
		RequestID:                  route.RequestID,
		ProviderAssignedID:         "assigned-qwen",
		ProviderID:                 route.ProviderID,
		Model:                      route.ModelID,
		Status:                     200,
		TSUtc:                      ts,
		PromptTokens:               &prompt,
		CompletionTokens:           &completion,
		ConfigSnapshotID:           snapshotID,
		RateEntry:                  RateFor(cfg.RateCard, route.ModelID),
		RateCard:                   cfg.RateCard,
		MultiplierPPM:              ParseMultiplierPPM(cfg.GlobalMultiplier),
		ProviderShareBps:           ParseShareBps(cfg.ProviderShare),
		SettlementAccountScopeHash: SettlementAccountScopeHash(route.AccountScope),
		SettlementPolicyMode:       RouteSnapshotModeEnforce,
		SettlementPolicyVersion:    RouteSnapshotPolicyVersion,
	}
	result := ComputeCreditsWithCache(&prompt, nil, &completion, nil, UsageProviderReported, FaultNone, input.RateEntry, input.MultiplierPPM, input.ProviderShareBps)
	if result.GrossCredits != 4 || result.ProviderCredits != 4 {
		t.Fatalf("fixture credits=%d/%d want 4/4", result.GrossCredits, result.ProviderCredits)
	}
	requestCreditID, err := insertRequestCreditTx(context.Background(), store.db, input, result, "hot_path", ts.Format(time.RFC3339Nano), false, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := insertOperatorCreditTx(context.Background(), store.db, requestCreditID, input, result, ts.Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	if err := insertProviderIdentitySnapshotTx(context.Background(), store.db, input, ts.Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	usage := SettlementUsage{
		BillableInputTokens:  prompt,
		BillableOutputTokens: completion,
		DeliveredOutputBytes: 603,
		ObservedInputTokens:  prompt,
		ObservedOutputTokens: completion,
	}
	usageHash, usageCanonical, err := usage.Digest()
	if err != nil {
		t.Fatal(err)
	}
	outputHash := strings.Repeat("8", 64)
	if _, err := store.db.Exec(`
INSERT INTO settlement_attempt_outputs (
    account_scope, request_id, attempt_n, provider_id, terminal_state, terminal_state_ts_unix_ms,
    output_available, output_prefix_start_byte, output_prefix_end_byte,
    output_hash, usage_hash, usage_canonical_json, usage_source,
    overlapping_or_duplicate, created_at_utc
) VALUES (?, ?, 0, ?, ?, ?, 1, 0, 603, ?, ?, ?, ?, 0, ?)`,
		route.AccountScope, route.RequestID, route.ProviderID, TerminalStateNormalDone, ts.UnixMilli(),
		outputHash, usageHash, string(usageCanonical), UsageSourceCoordinatorObserved, ts.Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	deadline := ts.Add(time.Duration(route.PendingDeadlineSeconds) * time.Second).UnixMilli()
	if _, err := store.db.Exec(`
INSERT INTO settlement_receipt_verdicts (
    account_scope_hash, request_id, attempt_n, provider_id,
    receipt_present, receipt_version, receipt_result, settlement_outcome,
    reason, idempotency_status, closed, terminal_state, terminal_state_ts_unix_ms,
    pending_deadline_unix_ms, received_at_unix_ms, route_snapshot_digest,
    route_snapshot_policy_version, route_snapshot_mode, paid_entrypoint,
    spec008_hash_status, provider_reported_model_hash, provider_receipt_key_fingerprint,
    catalog_id, catalog_body_digest, expected_catalog_model_hash, model_id, model_hash,
    receipt_profile, buyer_debit_outcome, provider_settlement_outcome,
    payout_exclusion_outcome, prompt_hash, output_hash, usage_digest,
    receipt_tuple_canonical_sha256, checks_json, verifier_diagnostics_json,
    facts_json, created_at_utc
) VALUES (?, ?, 0, ?, 1, 'spec015-v0.4', 'valid', 'verified',
          'verified_settlement', 'first_terminal', 1, ?, ?, ?, ?, ?, ?, ?, ?,
          ?, ?, ?, ?, ?, ?, ?, NULL, 'spec015-v0.4', 'no_money_movement_step5',
          'no_money_movement_step5', 'excluded_until_spec022_verified',
          ?, ?, ?, NULL, '{}', '{}', NULL, ?)`,
		SettlementAccountScopeHash(route.AccountScope), route.RequestID, route.ProviderID,
		TerminalStateNormalDone, ts.UnixMilli(), deadline, ts.UnixMilli(), routeDigest,
		RouteSnapshotPolicyVersion, RouteSnapshotModeEnforce, route.PaidEntrypoint,
		route.Spec008HashStatus, route.ProviderReportedModelHash, route.ProviderReceiptKeyID,
		route.CatalogID, route.CatalogBodyDigest, route.ExpectedCatalogModelHash, route.ModelID,
		route.PromptHash, outputHash, usageHash, ts.Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}

	return route.RequestID, ts
}
