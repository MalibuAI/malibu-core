package billing

import (
	"context"
	"database/sql"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/requestlog"
	"github.com/augstar/macprovider-coordinator/internal/sqliteutil"
)

// siblingAttemptBound is the request timeout these tests install; the
// whole-request bound is then the 24h floor. Lookups run siblingAgedLookupMS
// after the sibling rows, past the bound.
const (
	siblingAttemptBound = time.Minute
	siblingAgedLookupMS = int64((siblingExclusionMinAge + time.Hour) / time.Millisecond)
)

func insertExternalFinalityRequestLogStatus(t *testing.T, store *requestlog.Store, input SettlementVerifyInput, accountID, externalID, internalID string, ts int64, status int) {
	t.Helper()
	if err := store.Insert(context.Background(), requestlog.Row{
		TSUtc: time.UnixMilli(ts).UTC(), RequestID: internalID, ExternalRequestID: externalID,
		AccountID: accountID, Model: input.RouteSnapshot.ModelID,
		Status: status, Stream: true, BuyerIP: "127.0.0.1",
	}); err != nil {
		t.Fatal(err)
	}
}

func rejectedSiblingFixture(t *testing.T) (SettlementVerifyInput, string, string) {
	t.Helper()
	fixtures := loadSettlementVerifierFixtures(t)
	pubkey := decodeSettlementVerifierPubkey(t, fixtures.ProviderReceiptPubkeyB64)
	tuple := firstSettlementTupleWithTerminal(t, fixtures, "normal_done")
	input := settlementVerifierInputFromFixture(t, fixtures, tuple, pubkey)
	accountID, externalID := "acct_rejected_sibling", "external-rejected-sibling"
	input.AccountScope = AccountScopeForSettlement(accountID)
	input.RouteSnapshot.AccountScope = input.AccountScope
	input.RouteSnapshot.RouteSnapshotMode = RouteSnapshotModeEnforce
	return input, accountID, externalID
}

// siblingSetup seeds a verified bound attempt logged after a sibling whose
// request_log rows carry the given statuses, and installs the attempt bound.
func siblingSetup(t *testing.T, statuses ...int) (SettlementVerifyInput, *Store, string, string, string, int64) {
	t.Helper()
	input, accountID, externalID := rejectedSiblingFixture(t)
	reqStore, store := newRequestAndBillingStores(t)
	store.SetRelayBlindAttemptTimeout(siblingAttemptBound)
	seedFinalitySecurityVerdict(t, store, input, SettlementOutcomeVerified)
	now := input.TerminalStateTSUnixMS + 1
	siblingID := input.RequestID + "-sibling"
	for i, status := range statuses {
		insertExternalFinalityRequestLogStatus(t, reqStore, input, accountID, externalID, siblingID, now+int64(i), status)
	}
	insertExternalFinalityRequestLog(t, reqStore, input, accountID, externalID, input.RequestID, now+int64(len(statuses)))
	return input, store, accountID, externalID, siblingID, now
}

func boundSiblingLookup(t *testing.T, store *Store, accountID, externalID, requiredID string, lookupAt, notBefore int64) RequestSettlementFinality {
	t.Helper()
	finality, found, err := store.RequestSettlementFinalityForAccountBound(context.Background(), accountID, externalID, requiredID, lookupAt, notBefore)
	if err != nil || !found {
		t.Fatalf("bound lookup found=%v err=%v", found, err)
	}
	return finality
}

func assertSiblingKept(t *testing.T, finality RequestSettlementFinality) {
	t.Helper()
	if finality.Closed || finality.Outcome != SettlementOutcomePending || finality.TotalTokens != 0 {
		t.Fatalf("sibling was excluded from finality: %+v", finality)
	}
}

func TestRequestSettlementFinalityExcludesOldRejectionOnlySiblingWithoutEvidence(t *testing.T) {
	for _, status := range []int{429, 503} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			input, store, accountID, externalID, siblingID, now := siblingSetup(t, status)
			lookupAt := now + siblingAgedLookupMS
			for _, required := range []string{"", input.RequestID} {
				var (
					finality RequestSettlementFinality
					found    bool
					err      error
				)
				if required == "" {
					finality, found, err = store.RequestSettlementFinalityForAccount(context.Background(), accountID, externalID, lookupAt, now)
				} else {
					finality, found, err = store.RequestSettlementFinalityForAccountBound(context.Background(), accountID, externalID, required, lookupAt, now)
				}
				if err != nil || !found {
					t.Fatalf("required=%q found=%v err=%v", required, found, err)
				}
				if finality.Outcome != SettlementOutcomeVerified || !finality.Closed || !finality.ModeScopeComplete ||
					finality.PendingAttempts != 0 || finality.VerifiedAttempts != 1 || finality.RequestID != externalID ||
					finality.RequiredInternalRequestID != required {
					t.Fatalf("required=%q: 429/503 sibling blocked the verified attempt: %+v", required, finality)
				}
			}
			// A lookup bound to the sibling itself never resolves.
			finality, found, err := store.RequestSettlementFinalityForAccountBound(context.Background(), accountID, externalID, siblingID, lookupAt, now)
			if err != nil {
				t.Fatal(err)
			}
			if found && (finality.Closed || finality.Outcome != SettlementOutcomePending) {
				t.Fatalf("bound lookup on the sibling resolved: %+v", finality)
			}
		})
	}
}

func TestRequestSettlementFinalityKeepsSiblingInsideWholeRequestBound(t *testing.T) {
	input, store, accountID, externalID, _, now := siblingSetup(t, 503)
	// The newest sibling row is within the whole-request bound.
	assertSiblingKept(t, boundSiblingLookup(t, store, accountID, externalID, input.RequestID, now+int64(siblingExclusionMinAge/time.Millisecond)-1, now))
}

func TestRequestSettlementFinalityKeepsSiblingStillInsideItsLatency(t *testing.T) {
	input, accountID, externalID := rejectedSiblingFixture(t)
	reqStore, store := newRequestAndBillingStores(t)
	store.SetRelayBlindAttemptTimeout(siblingAttemptBound)
	seedFinalitySecurityVerdict(t, store, input, SettlementOutcomeVerified)
	now := input.TerminalStateTSUnixMS + 1
	// ts_utc is the request start, older than the bound at lookup time, but
	// the request ran for 2h, so it ended inside the bound.
	if err := reqStore.Insert(context.Background(), requestlog.Row{
		TSUtc: time.UnixMilli(now).UTC(), RequestID: input.RequestID + "-sibling", ExternalRequestID: externalID,
		AccountID: accountID, Model: input.RouteSnapshot.ModelID, Status: 503, Stream: true, BuyerIP: "127.0.0.1",
		LatencyMs: float64(2 * time.Hour / time.Millisecond),
	}); err != nil {
		t.Fatal(err)
	}
	insertExternalFinalityRequestLog(t, reqStore, input, accountID, externalID, input.RequestID, now+1)
	lookupAt := now + siblingAgedLookupMS
	assertSiblingKept(t, boundSiblingLookup(t, store, accountID, externalID, input.RequestID, lookupAt, now))
	// Once the request's end is past the bound too, it leaves the aggregate.
	later := now + int64((2*time.Hour+siblingExclusionMinAge+time.Minute)/time.Millisecond)
	if finality := boundSiblingLookup(t, store, accountID, externalID, input.RequestID, later, now); finality.Outcome != SettlementOutcomeVerified {
		t.Fatalf("sibling past its end plus the bound was kept: %+v", finality)
	}
}

// attachSnapshotJournal configures a route-snapshot journal database on the
// store, as the coordinator does in production.
func attachSnapshotJournal(t *testing.T, store *Store) *sql.DB {
	t.Helper()
	journalDB, err := sql.Open("sqlite", sqliteutil.WithManualWALCheckpointPragmas(filepath.Join(t.TempDir(), "coordinator.db.route-snapshots")))
	if err != nil {
		t.Fatal(err)
	}
	journalDB.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = journalDB.Close() })
	store.SetRouteSnapshotJournalDB(journalDB)
	if err := store.InitRouteSnapshotJournal(context.Background()); err != nil {
		t.Fatal(err)
	}
	return journalDB
}

func TestRequestSettlementFinalityKeepsSiblingWithJournalOnlySnapshot(t *testing.T) {
	input, store, accountID, externalID, siblingID, now := siblingSetup(t, 429)
	journalDB := attachSnapshotJournal(t, store)
	lookupAt := now + siblingAgedLookupMS
	if finality := boundSiblingLookup(t, store, accountID, externalID, input.RequestID, lookupAt, now); finality.Outcome != SettlementOutcomeVerified {
		t.Fatalf("setup: sibling without evidence was not excluded: %+v", finality)
	}
	// Copy the verified attempt's snapshot into the journal only, under the
	// sibling id and another scope.
	var cols []string
	rows, err := journalDB.Query(`SELECT name FROM pragma_table_info('settlement_route_snapshot_journal')`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		if name == "id" || scalar(t, store.db, `SELECT COUNT(*) FROM pragma_table_info('settlement_route_snapshots') WHERE name = ?`, name) == 0 {
			continue
		}
		cols = append(cols, name)
	}
	rows.Close()
	values := make([]any, len(cols))
	ptrs := make([]any, len(cols))
	for i := range values {
		ptrs[i] = &values[i]
	}
	if err := store.db.QueryRow(`SELECT `+strings.Join(cols, ", ")+` FROM settlement_route_snapshots WHERE request_id = ?`, input.RequestID).Scan(ptrs...); err != nil {
		t.Fatal(err)
	}
	for i, c := range cols {
		switch c {
		case "request_id":
			values[i] = siblingID
		case "account_scope":
			values[i] = AccountScopeForSettlement("acct_other_scope")
		}
	}
	if _, err := journalDB.Exec(`INSERT INTO settlement_route_snapshot_journal (`+strings.Join(cols, ", ")+`) VALUES (?`+strings.Repeat(", ?", len(cols)-1)+`)`, values...); err != nil {
		t.Fatal(err)
	}
	if got := scalar(t, store.db, `SELECT COUNT(*) FROM settlement_route_snapshots WHERE request_id = ?`, siblingID); got != 0 {
		t.Fatalf("snapshot reached the primary table: %d", got)
	}
	assertSiblingKept(t, boundSiblingLookup(t, store, accountID, externalID, input.RequestID, lookupAt, now))

	// An unreadable journal fails closed.
	if _, err := journalDB.Exec(`ALTER TABLE settlement_route_snapshot_journal RENAME TO settlement_route_snapshot_journal_gone`); err != nil {
		t.Fatal(err)
	}
	if excluded, err := store.rejectionOnlySiblingWithoutEvidence(context.Background(), siblingID, lookupAt); err == nil || excluded {
		t.Fatalf("journal read error excluded=%v err=%v, want error", excluded, err)
	}
}

func TestRequestSettlementFinalityKeepsSiblingWithOutputJournalOnlyRow(t *testing.T) {
	for _, poisoned := range []bool{false, true} {
		t.Run(strconv.FormatBool(poisoned), func(t *testing.T) {
			input, store, accountID, externalID, siblingID, now := siblingSetup(t, 503)
			var poisonedAt any
			if poisoned {
				poisonedAt = "2026-01-01T00:00:00Z"
			}
			if _, err := store.db.Exec(`
INSERT INTO settlement_attempt_output_journal (
    account_scope, request_id, attempt_n, provider_id, terminal_state, terminal_state_ts_unix_ms,
    output_prefix_start_byte, output_prefix_end_byte, usage_hash, usage_canonical_json, usage_source,
    payload_hash, created_at_utc, poisoned_at_utc
) VALUES (?, ?, 0, 'provider-x', 'provider_error', 1, 0, 0, ?, '{}', 'coordinator_observed', ?, '2026-01-01T00:00:00Z', ?)`,
				AccountScopeForSettlement("acct_other_scope"), siblingID, strings.Repeat("b", 64), strings.Repeat("c", 64), poisonedAt); err != nil {
				t.Fatal(err)
			}
			assertSiblingKept(t, boundSiblingLookup(t, store, accountID, externalID, input.RequestID, now+siblingAgedLookupMS, now))
		})
	}
}

func TestSiblingEvidenceChecksUseRequestIndexes(t *testing.T) {
	_, store := newRequestAndBillingStores(t)
	for _, table := range []string{
		"settlement_attempt_outputs", "settlement_attempt_output_journal",
		"settlement_receipt_verdicts", "settlement_evidence_archived_finality",
		"ledger_request_credits", "settlement_route_snapshots", "settlement_evidence_archived_credits", "request_log",
		"prepaid_holds", "routed_holds", "promo_credit_holds", "allowance_reservations", "media_holds",
	} {
		plan := explainQueryPlan(t, store.db, `SELECT EXISTS (SELECT 1 FROM `+table+` WHERE request_id = ?)`, "r")
		if strings.Contains(plan, "SCAN "+table) {
			t.Errorf("%s: request_id lookup scans the table: %s", table, plan)
		}
	}
}

func TestRequestSettlementFinalityKeepsSiblingWithMixedStatuses(t *testing.T) {
	input, store, accountID, externalID, _, now := siblingSetup(t, 429, 200)
	finality := boundSiblingLookup(t, store, accountID, externalID, input.RequestID, now+siblingAgedLookupMS, now)
	assertSiblingKept(t, finality)
	if finality.Reason != "missing_current_settlement_finality" {
		t.Fatalf("mixed-status sibling reason=%q", finality.Reason)
	}
}

func TestRequestSettlementFinalitySuccessStatusSiblingWithoutEvidenceStillBlocks(t *testing.T) {
	input, store, accountID, externalID, _, now := siblingSetup(t, 200)
	finality := boundSiblingLookup(t, store, accountID, externalID, input.RequestID, now+siblingAgedLookupMS, now)
	assertSiblingKept(t, finality)
	if finality.Reason != "missing_current_settlement_finality" {
		t.Fatalf("success-status sibling reason=%q", finality.Reason)
	}
}

// cloneEvidenceRow copies the verified attempt's row in table to the sibling
// id under another account scope, so each evidence type is tested alone and
// independently of scope.
func cloneEvidenceRow(t *testing.T, store *Store, table, scopeColumn, scopeValue, fromID, toID string) {
	t.Helper()
	tmp := "tmp_clone_" + table
	stmts := []string{
		`CREATE TEMP TABLE ` + tmp + ` AS SELECT * FROM ` + table + ` WHERE request_id = '` + fromID + `' LIMIT 1`,
		`UPDATE ` + tmp + ` SET id = NULL, request_id = '` + toID + `'` + func() string {
			if scopeColumn == "" {
				return ""
			}
			return `, ` + scopeColumn + ` = '` + scopeValue + `'`
		}(),
		`INSERT INTO ` + table + ` SELECT * FROM ` + tmp,
		`DROP TABLE ` + tmp,
	}
	for _, stmt := range stmts {
		if _, err := store.db.Exec(stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	var n int
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM `+table+` WHERE request_id = ?`, toID).Scan(&n); err != nil || n != 1 {
		t.Fatalf("clone %s rows=%d err=%v", table, n, err)
	}
}

func TestRequestSettlementFinalityAnyEvidenceKeepsRejectionOnlySibling(t *testing.T) {
	otherScope := AccountScopeForSettlement("acct_other_scope")
	otherHash := SettlementAccountScopeHash(otherScope)
	for _, tc := range []struct {
		name string
		seed func(t *testing.T, store *Store, verifiedID, siblingID string)
	}{
		{"ledger_credit", func(t *testing.T, store *Store, verifiedID, siblingID string) {
			cloneEvidenceRow(t, store, "ledger_request_credits", "settlement_account_scope_hash", otherHash, verifiedID, siblingID)
		}},
		{"route_snapshot", func(t *testing.T, store *Store, verifiedID, siblingID string) {
			cloneEvidenceRow(t, store, "settlement_route_snapshots", "account_scope", otherScope, verifiedID, siblingID)
		}},
		{"attempt_output", func(t *testing.T, store *Store, verifiedID, siblingID string) {
			cloneEvidenceRow(t, store, "settlement_attempt_outputs", "account_scope", otherScope, verifiedID, siblingID)
		}},
		{"receipt_verdict", func(t *testing.T, store *Store, verifiedID, siblingID string) {
			cloneEvidenceRow(t, store, "settlement_receipt_verdicts", "account_scope_hash", otherHash, verifiedID, siblingID)
		}},
		{"archived_credit", func(t *testing.T, store *Store, _, siblingID string) {
			insertSiblingArchive(t, store)
			if _, err := store.db.Exec(`
INSERT INTO settlement_evidence_archived_credits (request_credit_id, request_id, archive_id, spec022_verified, archived_at_utc)
VALUES (999999, ?, 1, 0, '')`, siblingID); err != nil {
				t.Fatal(err)
			}
		}},
		{"archived_finality", func(t *testing.T, store *Store, _, siblingID string) {
			insertSiblingArchive(t, store)
			if _, err := store.db.Exec(`
INSERT INTO settlement_evidence_archived_finality (account_scope_hash, request_id, archive_id, finality_json, archived_at_utc)
VALUES (?, ?, 1, '{}', '')`, otherHash, siblingID); err != nil {
				t.Fatal(err)
			}
		}},
		{"routed_charge_without_hold", func(t *testing.T, store *Store, _, siblingID string) {
			// Routed hold retention may delete the hold; its charge stays.
			seedPrepaidAccount(t, store, "acct-sibling-routed", 10_000_000)
			at := time.Now().UTC()
			holdRetentionClose(t, store, holdRetentionAdmit(t, store, "acct-sibling-routed", siblingID, "", at), at.Add(time.Millisecond))
			if _, err := store.db.Exec(`DELETE FROM routed_holds WHERE request_id = ?`, siblingID); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input, store, accountID, externalID, siblingID, now := siblingSetup(t, 429)
			lookupAt := now + siblingAgedLookupMS
			before := boundSiblingLookup(t, store, accountID, externalID, input.RequestID, lookupAt, now)
			if before.Outcome != SettlementOutcomeVerified {
				t.Fatalf("setup: sibling without evidence was not excluded: %+v", before)
			}
			tc.seed(t, store, input.RequestID, siblingID)
			excluded, err := store.rejectionOnlySiblingWithoutEvidence(context.Background(), siblingID, lookupAt)
			if err != nil || excluded {
				t.Fatalf("%s evidence under another scope did not keep the sibling: excluded=%v err=%v", tc.name, excluded, err)
			}
		})
	}
}

func insertSiblingArchive(t *testing.T, store *Store) {
	t.Helper()
	if _, err := store.db.Exec(`
INSERT INTO settlement_evidence_archives (file_name, sha256, size_bytes, request_count, row_counts_json, cutoff_window_end_utc, status, created_at_utc, updated_at_utc)
VALUES ('a.jsonl.gz', ?, 1, 1, '{}', '', 'deleted', '', '')`, strings.Repeat("a", 64)); err != nil {
		t.Fatal(err)
	}
}

func TestRequestSettlementFinalityExecutedSiblingsStillAggregate(t *testing.T) {
	input, accountID, externalID := rejectedSiblingFixture(t)
	reqStore, store := newRequestAndBillingStores(t)
	store.SetRelayBlindAttemptTimeout(siblingAttemptBound)
	seedFinalitySecurityVerdict(t, store, input, SettlementOutcomeVerified)
	second := input
	second.RequestID += "-second"
	second.RouteSnapshot.RequestID = second.RequestID
	seedFinalitySecurityVerdict(t, store, second, SettlementOutcomeVerified)
	now := input.TerminalStateTSUnixMS + 1
	insertExternalFinalityRequestLog(t, reqStore, input, accountID, externalID, input.RequestID, now)
	insertExternalFinalityRequestLog(t, reqStore, second, accountID, externalID, second.RequestID, now+1)
	lookupAt := now + siblingAgedLookupMS

	finality := boundSiblingLookup(t, store, accountID, externalID, second.RequestID, lookupAt, now)
	if finality.Outcome != SettlementOutcomeVerified || !finality.Closed || finality.VerifiedAttempts != 2 || finality.PendingAttempts != 0 {
		t.Fatalf("two executed siblings did not aggregate: %+v", finality)
	}

	// An executed sibling that logged a 503 after dispatch has a route
	// snapshot, so it still counts and holds the lookup pending.
	third := input
	third.RequestID += "-third"
	third.RouteSnapshot.RequestID = third.RequestID
	third.RouteSnapshot.RouteSnapshotMode = RouteSnapshotModeObserve
	if _, err := store.InsertRouteSnapshot(context.Background(), third.RouteSnapshot); err != nil {
		t.Fatal(err)
	}
	insertExternalFinalityRequestLogStatus(t, reqStore, third, accountID, externalID, third.RequestID, now+1, 503)
	assertSiblingKept(t, boundSiblingLookup(t, store, accountID, externalID, second.RequestID, lookupAt, now))
}

func TestRequestSettlementFinalitySiblingEvidenceCheckFailsClosed(t *testing.T) {
	input, store, accountID, externalID, siblingID, now := siblingSetup(t, 429)
	lookupAt := now + siblingAgedLookupMS
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if excluded, err := store.rejectionOnlySiblingWithoutEvidence(ctx, siblingID, lookupAt); err == nil || excluded {
		t.Fatalf("canceled evidence check excluded=%v err=%v, want error and kept", excluded, err)
	}
	// Break only the sibling check's status read: the lookup must error, not
	// resolve the verified attempt.
	if _, err := store.db.Exec(`ALTER TABLE request_log RENAME COLUMN status TO status_unavailable`); err != nil {
		t.Fatal(err)
	}
	finality, found, err := store.RequestSettlementFinalityForAccountBound(context.Background(), accountID, externalID, input.RequestID, lookupAt, now)
	if err == nil || found || finality.Closed {
		t.Fatalf("store error did not fail closed: finality=%+v found=%v err=%v", finality, found, err)
	}
}

func TestRequestSettlementFinalityPrunedRequestLogStaysNotFound(t *testing.T) {
	input, accountID, externalID := rejectedSiblingFixture(t)
	_, store := newRequestAndBillingStores(t)
	insertSiblingArchive(t, store)
	if _, err := store.db.Exec(`
INSERT INTO settlement_evidence_archived_finality (account_scope_hash, request_id, archive_id, finality_json, archived_at_utc)
VALUES (?, ?, 1, ?, '')`, SettlementAccountScopeHash(input.AccountScope), input.RequestID,
		`{"request_id":"`+input.RequestID+`","mode_scope_complete":true,"outcome":"verified","receipt_result":"valid","closed":true,"verified_attempts":1}`); err != nil {
		t.Fatal(err)
	}
	now := input.TerminalStateTSUnixMS + 1
	// No request_log rows: the archive alone cannot show every attempt of the
	// external request, so the bound lookup stays not found.
	if finality, found, err := store.RequestSettlementFinalityForAccountBound(context.Background(), accountID, externalID, input.RequestID, now, now); err != nil || found {
		t.Fatalf("pruned request log resolved from the archive: finality=%+v found=%v err=%v", finality, found, err)
	}
}

func TestRequestSettlementFinalityAdmissionHoldKeepsSibling(t *testing.T) {
	for _, tc := range []struct {
		name, stmt string
	}{
		{"prepaid_hold_closed", `INSERT INTO prepaid_holds (account_id, request_id, model, bound_credits, after_credit_id, status, created_at_utc, process_epoch)
			VALUES ('acct_other_scope', ?, 'm', 10, 0, 'closed', '2026-01-01T00:00:00Z', 'e')`},
		{"routed_hold_closed", `INSERT INTO routed_holds (hold_id, account_id, request_id, model, normalized_model, funding, day,
			max_prompt_tokens, max_output_tokens, bound_credits, prompt_rate_per_mtok, completion_rate_per_mtok, global_multiplier_ppm, status, created_at)
			VALUES ('hold-x', 'acct_other_scope', ?, 'm', 'm', 'prepaid', '2026-01-01', 1, 1, 10, 1, 1, 1, 'closed', '2026-01-01T00:00:00Z')`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input, store, accountID, externalID, siblingID, now := siblingSetup(t, 429)
			if _, err := store.db.Exec(tc.stmt, siblingID); err != nil {
				t.Fatal(err)
			}
			assertSiblingKept(t, boundSiblingLookup(t, store, accountID, externalID, input.RequestID, now+siblingAgedLookupMS, now))
		})
	}
	// An unreadable hold table fails closed.
	input, store, accountID, externalID, _, now := siblingSetup(t, 429)
	if _, err := store.db.Exec(`ALTER TABLE media_holds RENAME TO media_holds_gone`); err != nil {
		t.Fatal(err)
	}
	if finality, found, err := store.RequestSettlementFinalityForAccountBound(context.Background(), accountID, externalID, input.RequestID, now+siblingAgedLookupMS, now); err == nil || found || finality.Closed {
		t.Fatalf("hold read error did not fail closed: finality=%+v found=%v err=%v", finality, found, err)
	}
}
