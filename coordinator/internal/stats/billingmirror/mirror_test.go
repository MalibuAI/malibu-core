package billingmirror

import (
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

func TestRunDryRunReadsSQLiteWithoutPostgresDSN(t *testing.T) {
	dbPath := seedSQLite(t)
	var out bytes.Buffer
	res, err := Run(context.Background(), Options{
		SQLitePath:  dbPath,
		DryRun:      true,
		BatchSize:   10,
		OverlapRows: 1,
		SweepRows:   1,
		Stdout:      &out,
	})
	if err != nil {
		t.Fatalf("Run(dry-run) error = %v", err)
	}
	if res.RequestRowsRead != 2 {
		t.Fatalf("RequestRowsRead = %d, want 2", res.RequestRowsRead)
	}
	if res.ProviderRowsRead != 1 {
		t.Fatalf("ProviderRowsRead = %d, want 1", res.ProviderRowsRead)
	}
	if res.LastRequestID != 2 {
		t.Fatalf("LastRequestID = %d, want 2", res.LastRequestID)
	}
	if got := out.String(); !strings.Contains(got, "would upsert 2 request credit rows and ensure 1 provider identities") {
		t.Fatalf("dry-run output = %q", got)
	}
}

func TestFetchRequestCreditsParsesEffectiveStatsColumns(t *testing.T) {
	dbPath := seedSQLite(t)
	db, err := OpenSQLite(dbPath)
	if err != nil {
		t.Fatalf("OpenSQLite() error = %v", err)
	}
	defer db.Close()

	rows, err := FetchRequestCredits(context.Background(), db, 0, 10)
	if err != nil {
		t.Fatalf("FetchRequestCredits() error = %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("len(rows) = %d, want 2", len(rows))
	}
	first := rows[0]
	if first.RequestID != "req-1" || first.AttemptN != 0 || first.ProviderID != "provider-a" {
		t.Fatalf("first identity = %#v", first)
	}
	if !first.PromptTokens.Valid || first.PromptTokens.Int64 != 100 {
		t.Fatalf("prompt tokens = %#v, want 100", first.PromptTokens)
	}
	if !first.CompletionTokens.Valid || first.CompletionTokens.Int64 != 200 {
		t.Fatalf("completion tokens = %#v, want 200", first.CompletionTokens)
	}
	if first.Quarantined {
		t.Fatal("first.Quarantined = true, want false")
	}
	if first.SettlementPolicyMode != "enforce" {
		t.Fatalf("first settlement policy = %q, want enforce", first.SettlementPolicyMode)
	}
	if !first.Spec022Verified {
		t.Fatal("first.Spec022Verified = false, want true")
	}
	second := rows[1]
	if second.UsageSource != "byte_estimated" {
		t.Fatalf("second usage source = %q, want byte_estimated", second.UsageSource)
	}
	if second.CompletionTokens.Valid {
		t.Fatalf("second completion tokens = %#v, want NULL", second.CompletionTokens)
	}
	if !second.EstimatedCompletionTokens.Valid || second.EstimatedCompletionTokens.Int64 != 44 {
		t.Fatalf("second estimated completion = %#v, want 44", second.EstimatedCompletionTokens)
	}
	if !second.Quarantined {
		t.Fatal("second.Quarantined = false, want true")
	}
	if second.Spec022Verified {
		t.Fatal("second.Spec022Verified = true, want false")
	}
}

func TestFetchRequestCreditsSupportsLegacySourceSchema(t *testing.T) {
	dbPath := seedLegacySQLite(t)
	db, err := OpenSQLite(dbPath)
	if err != nil {
		t.Fatalf("OpenSQLite() error = %v", err)
	}
	defer db.Close()

	rows, err := FetchRequestCredits(context.Background(), db, 0, 10)
	if err != nil {
		t.Fatalf("FetchRequestCredits() error = %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("len(rows) = %d, want 1", len(rows))
	}
	if got := rows[0].SettlementPolicyMode; got != "legacy" {
		t.Fatalf("SettlementPolicyMode = %q, want legacy", got)
	}
	if rows[0].Spec022Verified {
		t.Fatal("Spec022Verified = true, want false for legacy source schema")
	}
}

func TestFetchMaxRequestCreditID(t *testing.T) {
	dbPath := seedSQLite(t)
	db, err := OpenSQLite(dbPath)
	if err != nil {
		t.Fatalf("OpenSQLite() error = %v", err)
	}
	defer db.Close()

	maxID, err := FetchMaxRequestCreditID(context.Background(), db)
	if err != nil {
		t.Fatalf("FetchMaxRequestCreditID() error = %v", err)
	}
	if maxID != 2 {
		t.Fatalf("maxID = %d, want 2", maxID)
	}
}

func TestFetchRequestCreditsThroughReplaysOnlyBoundedOverlap(t *testing.T) {
	dbPath := seedSQLite(t)
	db, err := OpenSQLite(dbPath)
	if err != nil {
		t.Fatalf("OpenSQLite() error = %v", err)
	}
	defer db.Close()

	rows, err := FetchRequestCreditsThrough(context.Background(), db, 0, 1, 10)
	if err != nil {
		t.Fatalf("FetchRequestCreditsThrough() error = %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("len(rows) = %d, want 1", len(rows))
	}
	if rows[0].SQLiteID != 1 {
		t.Fatalf("SQLiteID = %d, want 1", rows[0].SQLiteID)
	}
}

func TestMaxSQLiteIDOnlyUsesSequentialNewRows(t *testing.T) {
	newRows := []RequestCredit{{SQLiteID: 11}, {SQLiteID: 12}}
	recentReplay := []RequestCredit{{SQLiteID: 99}}
	next := maxSQLiteID(newRows, 10)
	if next != 12 {
		t.Fatalf("next = %d, want 12", next)
	}
	if got := maxSQLiteID(recentReplay, next); got != 99 {
		t.Fatalf("sanity max = %d, want 99", got)
	}
	// Run intentionally calls maxSQLiteID before merging recentReplay so a
	// recently updated high-ID row cannot skip unfetched IDs 13..98.
}

func TestFetchProviderIdentitiesDoesNotRequireTokenHashes(t *testing.T) {
	dbPath := seedSQLite(t)
	db, err := OpenSQLite(dbPath)
	if err != nil {
		t.Fatalf("OpenSQLite() error = %v", err)
	}
	defer db.Close()

	providers, err := FetchProviderIdentities(context.Background(), db)
	if err != nil {
		t.Fatalf("FetchProviderIdentities() error = %v", err)
	}
	if len(providers) != 1 {
		t.Fatalf("len(providers) = %d, want 1", len(providers))
	}
	if providers[0].ProviderID != "provider-a" {
		t.Fatalf("provider id = %q, want provider-a", providers[0].ProviderID)
	}
	if providers[0].ProviderName != "Provider A" {
		t.Fatalf("provider name = %q, want Provider A", providers[0].ProviderName)
	}
	if !providers[0].LastUsedAt.Valid {
		t.Fatal("LastUsedAt.Valid = false, want true")
	}
}

func TestFetchProviderIdentitiesFailsWhenTrustSourceMissing(t *testing.T) {
	path := filepath.Join(t.TempDir(), "request-log.sqlite")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if _, err := db.Exec(`CREATE TABLE ledger_request_credits (id INTEGER PRIMARY KEY)`); err != nil {
		t.Fatalf("seed sqlite: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close sqlite: %v", err)
	}
	source, err := OpenSQLite(path)
	if err != nil {
		t.Fatalf("OpenSQLite() error = %v", err)
	}
	defer source.Close()
	_, err = FetchProviderIdentities(context.Background(), source)
	if err == nil || !strings.Contains(err.Error(), "provider_tokens") {
		t.Fatalf("FetchProviderIdentities() error = %v, want provider_tokens failure", err)
	}
}

func TestMergeRequestCreditsDeduplicatesNaturalKey(t *testing.T) {
	old := RequestCredit{SQLiteID: 10, RequestID: "req", AttemptN: 0, ProviderID: "p", ProviderCredits: 1}
	updated := old
	updated.ProviderCredits = 2
	rows := mergeRequestCredits([]RequestCredit{old}, []RequestCredit{updated})
	if len(rows) != 1 {
		t.Fatalf("len(rows) = %d, want 1", len(rows))
	}
	if rows[0].ProviderCredits != 2 {
		t.Fatalf("ProviderCredits = %d, want updated value 2", rows[0].ProviderCredits)
	}
}

func TestSyntheticTokenHashDoesNotExposeProviderID(t *testing.T) {
	got := syntheticTokenHash("provider-secret")
	if !strings.HasPrefix(got, "stats-mirror-sha256:") {
		t.Fatalf("hash = %q, want stats mirror prefix", got)
	}
	if strings.Contains(got, "provider-secret") {
		t.Fatalf("hash exposes provider id: %q", got)
	}
	if got != syntheticTokenHash("provider-secret") {
		t.Fatal("syntheticTokenHash is not deterministic")
	}
}

func seedSQLite(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "request-log.sqlite")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("open sqlite seed db: %v", err)
	}
	defer db.Close()
	if _, err := db.Exec(`
CREATE TABLE ledger_request_credits (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    request_id TEXT NOT NULL,
    attempt_n INTEGER NOT NULL,
    provider_id TEXT NOT NULL,
    ts_utc TEXT NOT NULL,
    created_at_utc TEXT NOT NULL,
    updated_at_utc TEXT NULL,
    prompt_tokens INTEGER NULL,
    completion_tokens INTEGER NULL,
    estimated_completion_tokens INTEGER NULL,
    usage_source TEXT NOT NULL,
    provider_credits INTEGER NOT NULL,
    fault_flag TEXT NOT NULL,
    quarantined INTEGER NOT NULL,
    settlement_policy_mode TEXT NOT NULL DEFAULT 'legacy',
    settlement_account_scope_hash TEXT NULL
);
CREATE VIEW spec022_payable_request_credits AS
SELECT *
  FROM ledger_request_credits
 WHERE quarantined = 0
   AND settlement_policy_mode = 'enforce';
CREATE TABLE settlement_receipt_verdicts (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    account_scope_hash TEXT NOT NULL,
    request_id TEXT NOT NULL,
    attempt_n INTEGER NOT NULL,
    provider_id TEXT NOT NULL,
    receipt_result TEXT NOT NULL,
    settlement_outcome TEXT NOT NULL,
    closed INTEGER NOT NULL
);
INSERT INTO settlement_receipt_verdicts (account_scope_hash, request_id, attempt_n, provider_id, receipt_result, settlement_outcome, closed)
VALUES ('scope-a', 'req-1', 0, 'provider-a', 'valid', 'verified', 1);
CREATE TABLE provider_tokens (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    token_hash TEXT NOT NULL UNIQUE,
    token_prefix TEXT NOT NULL,
    provider_id TEXT NOT NULL DEFAULT '',
    provider_name TEXT NOT NULL,
    created_at TEXT NOT NULL,
    revoked_at TEXT DEFAULT NULL,
    last_used_at TEXT DEFAULT NULL
);
INSERT INTO ledger_request_credits (
    request_id, attempt_n, provider_id, ts_utc, created_at_utc, updated_at_utc,
    prompt_tokens, completion_tokens, estimated_completion_tokens, usage_source,
    provider_credits, fault_flag, quarantined, settlement_policy_mode, settlement_account_scope_hash
) VALUES
    ('req-1', 0, 'provider-a', '2026-07-05T08:59:00Z', '2026-07-05T08:59:01Z', NULL,
     100, 200, NULL, 'provider_reported', 300, 'none', 0, 'enforce', 'scope-a'),
    ('req-2', 0, 'provider-a', '2026-07-05T09:01:00Z', '2026-07-05T09:01:01Z', '2026-07-05T09:02:00Z',
     33, NULL, 44, 'byte_estimated', 0, 'none', 1, 'enforce', 'scope-a');
INSERT INTO provider_tokens (token_hash, token_prefix, provider_id, provider_name, created_at, last_used_at)
VALUES ('hash-a', 'hash-a', 'provider-a', 'Provider A', '2026-07-05T08:00:00Z', '2026-07-05T09:00:00Z');
`); err != nil {
		t.Fatalf("seed sqlite: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close sqlite seed db: %v", err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("stat seed sqlite: %v", err)
	}
	return path
}

func seedLegacySQLite(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "legacy-request-log.sqlite")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("open legacy sqlite seed db: %v", err)
	}
	defer db.Close()
	if _, err := db.Exec(`
CREATE TABLE ledger_request_credits (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    request_id TEXT NOT NULL,
    attempt_n INTEGER NOT NULL,
    provider_id TEXT NOT NULL,
    ts_utc TEXT NOT NULL,
    created_at_utc TEXT NOT NULL,
    updated_at_utc TEXT NULL,
    prompt_tokens INTEGER NULL,
    completion_tokens INTEGER NULL,
    estimated_completion_tokens INTEGER NULL,
    usage_source TEXT NOT NULL,
    provider_credits INTEGER NOT NULL,
    fault_flag TEXT NOT NULL,
    quarantined INTEGER NOT NULL
);
INSERT INTO ledger_request_credits (
    request_id, attempt_n, provider_id, ts_utc, created_at_utc, updated_at_utc,
    prompt_tokens, completion_tokens, estimated_completion_tokens, usage_source,
    provider_credits, fault_flag, quarantined
) VALUES (
    'legacy-req', 0, 'provider-legacy', '2026-07-05T08:59:00Z', '2026-07-05T08:59:01Z', NULL,
    10, 20, NULL, 'provider_reported', 30, 'none', 0
);
`); err != nil {
		t.Fatalf("seed legacy sqlite: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close legacy sqlite seed db: %v", err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("stat legacy seed sqlite: %v", err)
	}
	return path
}

// SPEC-022 R-10.7: spec022_verified (and its verified audit record) derives
// only from the literal closed, valid verified verdict and the
// positive-verification predicate. A payable relay_blind_settled credit, a
// positive-verification-excluded credit, and a payable credit without a
// verified verdict all mirror as not verified.
func TestFetchRequestCreditsVerifiedOnlyFromLiteralVerifiedVerdict(t *testing.T) {
	path := filepath.Join(t.TempDir(), "request-log.sqlite")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`
CREATE TABLE ledger_request_credits (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    request_id TEXT NOT NULL, attempt_n INTEGER NOT NULL, provider_id TEXT NOT NULL,
    ts_utc TEXT NOT NULL, created_at_utc TEXT NOT NULL, updated_at_utc TEXT NULL,
    prompt_tokens INTEGER NULL, completion_tokens INTEGER NULL, estimated_completion_tokens INTEGER NULL,
    usage_source TEXT NOT NULL, provider_credits INTEGER NOT NULL, fault_flag TEXT NOT NULL, quarantined INTEGER NOT NULL,
    settlement_policy_mode TEXT NOT NULL DEFAULT 'legacy', settlement_account_scope_hash TEXT NULL,
    positive_verification_excluded INTEGER NOT NULL DEFAULT 0
);
CREATE VIEW spec022_payable_request_credits AS
SELECT * FROM ledger_request_credits WHERE quarantined = 0 AND settlement_policy_mode = 'enforce';
CREATE TABLE settlement_receipt_verdicts (
    id INTEGER PRIMARY KEY AUTOINCREMENT, account_scope_hash TEXT NOT NULL, request_id TEXT NOT NULL,
    attempt_n INTEGER NOT NULL, provider_id TEXT NOT NULL, receipt_result TEXT NOT NULL,
    settlement_outcome TEXT NOT NULL, closed INTEGER NOT NULL
);
INSERT INTO ledger_request_credits (request_id, attempt_n, provider_id, ts_utc, created_at_utc, usage_source,
    provider_credits, fault_flag, quarantined, settlement_policy_mode, settlement_account_scope_hash, positive_verification_excluded)
VALUES
    ('req-verified', 0, 'p', '2026-10-05T00:00:00Z', '2026-10-05T00:00:00Z', 'coordinator_observed', 10, 'none', 0, 'enforce', 'scope', 0),
    ('req-relay-blind', 0, 'p', '2026-10-05T00:00:00Z', '2026-10-05T00:00:00Z', 'coordinator_observed', 10, 'none', 0, 'enforce', 'scope', 1),
    ('req-relay-blind-unflagged', 0, 'p', '2026-10-05T00:00:00Z', '2026-10-05T00:00:00Z', 'coordinator_observed', 10, 'none', 0, 'enforce', 'scope', 0),
    ('req-excluded', 0, 'p', '2026-10-05T00:00:00Z', '2026-10-05T00:00:00Z', 'coordinator_observed', 10, 'none', 0, 'enforce', 'scope', 1),
    ('req-no-verdict', 0, 'p', '2026-10-05T00:00:00Z', '2026-10-05T00:00:00Z', 'coordinator_observed', 10, 'none', 0, 'enforce', 'scope', 0),
    ('req-other-scope', 0, 'p', '2026-10-05T00:00:00Z', '2026-10-05T00:00:00Z', 'coordinator_observed', 10, 'none', 0, 'enforce', 'scope-other', 0);
INSERT INTO settlement_receipt_verdicts (account_scope_hash, request_id, attempt_n, provider_id, receipt_result, settlement_outcome, closed)
VALUES
    ('scope', 'req-verified', 0, 'p', 'valid', 'verified', 1),
    ('scope', 'req-relay-blind', 0, 'p', 'valid', 'relay_blind_settled', 1),
    ('scope', 'req-relay-blind-unflagged', 0, 'p', 'valid', 'relay_blind_settled', 1),
    ('scope', 'req-excluded', 0, 'p', 'valid', 'verified', 1),
    ('scope', 'req-other-scope', 0, 'p', 'valid', 'verified', 1);
`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	source, err := OpenSQLite(path)
	if err != nil {
		t.Fatal(err)
	}
	defer source.Close()
	rows, err := FetchRequestCredits(context.Background(), source, 0, 10)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, row := range rows {
		got[row.RequestID] = row.Spec022Verified
	}
	want := map[string]bool{"req-verified": true, "req-relay-blind": false, "req-relay-blind-unflagged": false,
		"req-excluded": false, "req-no-verdict": false, "req-other-scope": false}
	for id, verified := range want {
		if got[id] != verified {
			t.Fatalf("%s spec022_verified=%v want %v (all=%v)", id, got[id], verified, got)
		}
	}
}

// SPEC-022 R-15.6: a credit whose verdict retention archived keeps
// spec022_verified from its tombstone; an unverified tombstone does not
// promote a credit.
func TestFetchRequestCreditsVerifiedFromArchivedEvidenceTombstone(t *testing.T) {
	path := filepath.Join(t.TempDir(), "request-log.sqlite")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`
CREATE TABLE ledger_request_credits (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    request_id TEXT NOT NULL, attempt_n INTEGER NOT NULL, provider_id TEXT NOT NULL,
    ts_utc TEXT NOT NULL, created_at_utc TEXT NOT NULL, updated_at_utc TEXT NULL,
    prompt_tokens INTEGER NULL, completion_tokens INTEGER NULL, estimated_completion_tokens INTEGER NULL,
    usage_source TEXT NOT NULL, provider_credits INTEGER NOT NULL, fault_flag TEXT NOT NULL, quarantined INTEGER NOT NULL,
    settlement_policy_mode TEXT NOT NULL DEFAULT 'legacy', settlement_account_scope_hash TEXT NULL,
    positive_verification_excluded INTEGER NOT NULL DEFAULT 0
);
CREATE VIEW spec022_payable_request_credits AS
SELECT * FROM ledger_request_credits WHERE quarantined = 0 AND settlement_policy_mode = 'enforce';
CREATE TABLE settlement_receipt_verdicts (
    id INTEGER PRIMARY KEY AUTOINCREMENT, account_scope_hash TEXT NOT NULL, request_id TEXT NOT NULL,
    attempt_n INTEGER NOT NULL, provider_id TEXT NOT NULL, receipt_result TEXT NOT NULL,
    settlement_outcome TEXT NOT NULL, closed INTEGER NOT NULL
);
CREATE TABLE settlement_evidence_archived_credits (
    request_credit_id INTEGER PRIMARY KEY, request_id TEXT NOT NULL, archive_id INTEGER NOT NULL,
    spec022_verified INTEGER NOT NULL, archived_at_utc TEXT NOT NULL
);
INSERT INTO ledger_request_credits (request_id, attempt_n, provider_id, ts_utc, created_at_utc, usage_source,
    provider_credits, fault_flag, quarantined, settlement_policy_mode, settlement_account_scope_hash, positive_verification_excluded)
VALUES
    ('req-archived-verified', 0, 'p', '2026-10-05T00:00:00Z', '2026-10-05T00:00:00Z', 'coordinator_observed', 10, 'none', 0, 'enforce', 'scope', 0),
    ('req-archived-unverified', 0, 'p', '2026-10-05T00:00:00Z', '2026-10-05T00:00:00Z', 'coordinator_observed', 10, 'none', 0, 'enforce', 'scope', 0),
    ('req-archived-excluded', 0, 'p', '2026-10-05T00:00:00Z', '2026-10-05T00:00:00Z', 'coordinator_observed', 10, 'none', 0, 'enforce', 'scope', 1);
INSERT INTO settlement_evidence_archived_credits (request_credit_id, request_id, archive_id, spec022_verified, archived_at_utc)
VALUES (1, 'req-archived-verified', 1, 1, '2026-10-30T00:00:00Z'),
       (2, 'req-archived-unverified', 1, 0, '2026-10-30T00:00:00Z'),
       (3, 'req-archived-excluded', 1, 1, '2026-10-30T00:00:00Z');
`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	source, err := OpenSQLite(path)
	if err != nil {
		t.Fatal(err)
	}
	defer source.Close()
	rows, err := FetchRequestCredits(context.Background(), source, 0, 10)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, row := range rows {
		got[row.RequestID] = row.Spec022Verified
	}
	want := map[string]bool{"req-archived-verified": true, "req-archived-unverified": false, "req-archived-excluded": false}
	for id, verified := range want {
		if got[id] != verified {
			t.Fatalf("%s spec022_verified=%v want %v (all=%v)", id, got[id], verified, got)
		}
	}
}

func TestRunDryRunIncludesRoutedBillingCharges(t *testing.T) {
	dbPath := seedSQLite(t)
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`
CREATE TABLE routed_billing_charges (
    charge_id INTEGER PRIMARY KEY AUTOINCREMENT,
    hold_id TEXT NOT NULL UNIQUE,
    request_id TEXT NOT NULL UNIQUE,
    account_id TEXT NOT NULL,
    model TEXT NOT NULL,
    normalized_model TEXT NOT NULL,
    funding TEXT NOT NULL,
    day TEXT NOT NULL,
    prompt_tokens INTEGER NOT NULL,
    completion_tokens INTEGER NOT NULL,
    cached_prompt_tokens INTEGER NOT NULL DEFAULT 0,
    prompt_rate_per_mtok INTEGER NOT NULL,
    completion_rate_per_mtok INTEGER NOT NULL,
    global_multiplier_ppm INTEGER NOT NULL,
    provider_share_bps INTEGER NOT NULL DEFAULT 0,
    gross_credits INTEGER NOT NULL,
    provider_credits INTEGER NOT NULL DEFAULT 0,
    operator_credits INTEGER NOT NULL,
    settle_reason TEXT NOT NULL,
    charged_at TEXT NOT NULL
);
INSERT INTO routed_billing_charges (
    hold_id, request_id, account_id, model, normalized_model, funding, day,
    prompt_tokens, completion_tokens, prompt_rate_per_mtok, completion_rate_per_mtok,
    global_multiplier_ppm, gross_credits, operator_credits, settle_reason, charged_at
) VALUES (
    'rh_1', 'routed-req-1', 'acct-secret', 'deepseek/deepseek-v4.1-flash-uncensored',
    'deepseek/deepseek-v4.1-flash-uncensored', 'prepaid', '2026-12-06',
    120, 80, 1000, 2000, 1000000, 28, 28, 'completed', '2026-12-06T12:00:00Z'
);`); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()

	var out bytes.Buffer
	res, err := Run(context.Background(), Options{
		SQLitePath:  dbPath,
		DryRun:      true,
		BatchSize:   10,
		OverlapRows: 1,
		SweepRows:   1,
		Stdout:      &out,
	})
	if err != nil {
		t.Fatalf("Run(dry-run) error = %v", err)
	}
	if res.RoutedRowsRead != 1 || res.LastRoutedChargeID != 1 {
		t.Fatalf("unexpected routed result: %+v", res)
	}
}

type recordedExec struct {
	query string
	args  []any
}

type recorderState struct {
	mu          sync.Mutex
	execs       []recordedExec
	failOnMatch string
	committed   int
	rolledBack  int
}

type recorderDriver struct {
	state *recorderState
}

func (d *recorderDriver) Open(string) (driver.Conn, error) {
	return &recorderConn{state: d.state}, nil
}

type recorderConn struct {
	state *recorderState
}

func (c *recorderConn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("unused") }
func (c *recorderConn) Close() error                        { return nil }
func (c *recorderConn) Begin() (driver.Tx, error)           { return &recorderTx{state: c.state}, nil }
func (c *recorderConn) BeginTx(context.Context, driver.TxOptions) (driver.Tx, error) {
	return &recorderTx{state: c.state}, nil
}

func (c *recorderConn) QueryContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Rows, error) {
	if strings.Contains(query, "pg_try_advisory_xact_lock") {
		return &singleBoolRow{val: true}, nil
	}
	return nil, fmt.Errorf("unexpected query: %s", query)
}

func (c *recorderConn) ExecContext(_ context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	copied := make([]any, len(args))
	for i, a := range args {
		copied[i] = a.Value
	}
	c.state.mu.Lock()
	c.state.execs = append(c.state.execs, recordedExec{query: query, args: copied})
	failMatch := c.state.failOnMatch
	c.state.mu.Unlock()
	if failMatch != "" && strings.Contains(query, failMatch) {
		return nil, errors.New("simulated batch failure")
	}
	return driver.RowsAffected(1), nil
}

type recorderTx struct{ state *recorderState }

func (t *recorderTx) Commit() error {
	t.state.mu.Lock()
	t.state.committed++
	t.state.mu.Unlock()
	return nil
}

func (t *recorderTx) Rollback() error {
	t.state.mu.Lock()
	t.state.rolledBack++
	t.state.mu.Unlock()
	return nil
}

type singleBoolRow struct {
	done bool
	val  bool
}

func (r *singleBoolRow) Columns() []string { return []string{"locked"} }
func (r *singleBoolRow) Close() error      { return nil }
func (r *singleBoolRow) Next(dest []driver.Value) error {
	if r.done {
		return io.EOF
	}
	r.done = true
	dest[0] = r.val
	return nil
}

var (
	recorderOnce   sync.Once
	recorderGlobal = &recorderState{}
)

func openRecorderDB(t *testing.T) (*sql.DB, *recorderState) {
	t.Helper()
	recorderOnce.Do(func() {
		sql.Register("billingmirror_recorder", &recorderDriver{state: recorderGlobal})
	})
	recorderGlobal.mu.Lock()
	recorderGlobal.execs = nil
	recorderGlobal.failOnMatch = ""
	recorderGlobal.committed = 0
	recorderGlobal.rolledBack = 0
	recorderGlobal.mu.Unlock()
	db, err := sql.Open("billingmirror_recorder", "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db, recorderGlobal
}

func TestApplyWithRoutedBatchesUnnestUpserts(t *testing.T) {
	prev := upsertBatchSize
	upsertBatchSize = 2
	t.Cleanup(func() { upsertBatchSize = prev })

	db, st := openRecorderDB(t)
	loc := time.FixedZone("UTC+2", 2*3600)
	base := time.Date(2026, 12, 21, 12, 0, 0, 0, loc)
	providers := []ProviderIdentity{
		{ProviderID: "p1", ProviderName: `Prov "1"`, CreatedAt: base, LastUsedAt: sql.NullTime{Time: base.Add(time.Minute), Valid: true}},
		{ProviderID: "p2", ProviderName: `NULL`, CreatedAt: base},
		{ProviderID: "p3", ProviderName: `back\slash`, CreatedAt: base},
	}
	reqRows := make([]RequestCredit, 5)
	for i := range reqRows {
		reqRows[i] = RequestCredit{
			SQLiteID:     int64(i + 1),
			RequestID:    fmt.Sprintf("req-%d", i+1),
			AttemptN:     i % 2,
			ProviderID:   "p1",
			TSUTC:        base.Add(time.Duration(i) * time.Second),
			CreatedAtUTC: base.Add(time.Duration(i) * time.Second),
			UsageSource:  "provider_reported",
		}
		if i == 1 {
			reqRows[i].UpdatedAtUTC = sql.NullTime{Time: base.Add(time.Hour), Valid: true}
			reqRows[i].PromptTokens = sql.NullInt64{Int64: 123, Valid: true}
			reqRows[i].RequestID = "NULL"
		}
	}
	routedRows := make([]RoutedCharge, 5)
	for i := range routedRows {
		routedRows[i] = RoutedCharge{
			SQLiteChargeID:  int64(100 + i),
			HoldID:          fmt.Sprintf("rh-%d", i),
			RequestID:       fmt.Sprintf("rr-%d", i),
			Model:           "m",
			NormalizedModel: "m",
			Funding:         "prepaid",
			Day:             "2026-12-21",
			GrossCredits:    int64(50 + i),
			SettleReason:    "completed",
			ChargedAt:       base.Add(time.Duration(i) * time.Second),
		}
	}

	if err := ApplyWithRouted(context.Background(), db, reqRows, providers, State{LastRequestID: 5}, routedRows, 104); err != nil {
		t.Fatalf("ApplyWithRouted: %v", err)
	}
	if st.committed != 1 || st.rolledBack != 0 {
		t.Fatalf("tx committed=%d rolledBack=%d", st.committed, st.rolledBack)
	}

	var providerBatches, reqBatches, routedBatches, stateSaves int
	for _, ex := range st.execs {
		switch {
		case strings.Contains(ex.query, "stats_billing_mirror_ensure_provider"):
			providerBatches++
			if len(ex.args) != 5 {
				t.Fatalf("ensure_provider args=%d want 5", len(ex.args))
			}
			if !strings.Contains(ex.query, "WITH ORDINALITY") {
				t.Fatalf("missing WITH ORDINALITY in ensure_provider query")
			}
			if providerBatches == 1 {
				if got := fmt.Sprint(ex.args[2]); got != `{"Prov \"1\"","NULL"}` {
					t.Fatalf("unexpected provider_names batch 1: %q", got)
				}
				if got := fmt.Sprint(ex.args[4]); got != `{"2026-12-21T10:01:00Z",NULL}` {
					t.Fatalf("unexpected last_used_at batch 1: %q", got)
				}
			} else if providerBatches == 2 {
				if got := fmt.Sprint(ex.args[2]); got != `{"back\\slash"}` {
					t.Fatalf("unexpected provider_names batch 2: %q", got)
				}
			}
		case strings.Contains(ex.query, "stats_billing_mirror_upsert_request_credit"):
			reqBatches++
			if len(ex.args) != 20 {
				t.Fatalf("upsert_request_credit args=%d want 20", len(ex.args))
			}
			if reqBatches == 1 {
				// Second row has UpdatedAtUTC valid, PromptTokens=123, RequestID="NULL" quoted.
				if got := fmt.Sprint(ex.args[1]); !strings.Contains(got, `"NULL"`) {
					t.Fatalf("expected quoted NULL literal in request_ids array, got %q", got)
				}
				if got := fmt.Sprint(ex.args[4]); !strings.Contains(got, "2026-12-21T10:00:00Z") {
					t.Fatalf("expected UTC RFC3339 timestamp in ts_utc array, got %q", got)
				}
				if got := fmt.Sprint(ex.args[6]); !strings.HasPrefix(got, `{NULL,"2026-12-21T11:00:00Z"}`) {
					t.Fatalf("unexpected updated_at_utc array: %q", got)
				}
				if got := fmt.Sprint(ex.args[7]); got != `{NULL,123}` {
					t.Fatalf("unexpected prompt_tokens array: %q", got)
				}
				if got := fmt.Sprint(ex.args[8]); got != `{NULL,NULL}` {
					t.Fatalf("unexpected completion_tokens array: %q", got)
				}
				if got := fmt.Sprint(ex.args[13]); got != `{f,f}` {
					t.Fatalf("unexpected quarantined bool array: %q", got)
				}
			}
		case strings.Contains(ex.query, "stats_billing_mirror_upsert_routed_charge"):
			routedBatches++
			if len(ex.args) != 12 {
				t.Fatalf("upsert_routed_charge args=%d want 12", len(ex.args))
			}
			if routedBatches == 1 {
				if got := fmt.Sprint(ex.args[0]); got != `{100,101}` {
					t.Fatalf("unexpected routed charge_ids batch 1: %q", got)
				}
				if got := fmt.Sprint(ex.args[9]); got != `{50,51}` {
					t.Fatalf("unexpected routed gross_credits batch 1: %q", got)
				}
				if got := fmt.Sprint(ex.args[11]); got != `{"2026-12-21T10:00:00Z","2026-12-21T10:00:01Z"}` {
					t.Fatalf("unexpected routed charged_at batch 1: %q", got)
				}
			}
		case strings.Contains(ex.query, "stats_billing_mirror_save_state"):
			stateSaves++
		}
	}
	if providerBatches != 2 || reqBatches != 3 || routedBatches != 3 || stateSaves != 2 {
		t.Fatalf("batch counts: providers=%d req=%d routed=%d state=%d; want 2,3,3,2", providerBatches, reqBatches, routedBatches, stateSaves)
	}

	// Verify 0-row apply skips all upsert batches.
	st.execs = nil
	st.committed = 0
	if err := ApplyWithRouted(context.Background(), db, nil, nil, State{}, nil, 0); err != nil {
		t.Fatalf("ApplyWithRouted(empty): %v", err)
	}
	if len(st.execs) != 1 || !strings.Contains(st.execs[0].query, "stats_billing_mirror_save_state") {
		t.Fatalf("empty apply execs=%+v, want only SaveState", st.execs)
	}

	// Verify rollback on batch error.
	st.execs = nil
	st.committed = 0
	st.rolledBack = 0
	st.failOnMatch = "stats_billing_mirror_upsert_routed_charge"
	if err := ApplyWithRouted(context.Background(), db, reqRows, providers, State{LastRequestID: 5}, routedRows, 104); err == nil {
		t.Fatal("expected failure when routed charge batch errors")
	}
	if st.committed != 0 || st.rolledBack != 1 {
		t.Fatalf("on failure: committed=%d rolledBack=%d, want 0,1", st.committed, st.rolledBack)
	}

	// Verify attempt_n out of int32 range fails explicitly on both ends.
	st.failOnMatch = ""
	for _, badAttempt := range []int{math.MaxInt32 + 1, math.MinInt32 - 1} {
		if err := ApplyWithRouted(context.Background(), db, []RequestCredit{{
			SQLiteID: 1, RequestID: "ovf", AttemptN: badAttempt, ProviderID: "p1",
			TSUTC: base, CreatedAtUTC: base, UsageSource: "provider_reported",
		}}, nil, State{}, nil, 0); err == nil || !strings.Contains(err.Error(), "int32") {
			t.Fatalf("attempt_n=%d: expected int32 range error, got %v", badAttempt, err)
		}
	}
}

func TestApplyWithRoutedDefaultBatchSizeThroughput(t *testing.T) {
	prev := upsertBatchSize
	upsertBatchSize = DefaultUpsertBatchSize
	t.Cleanup(func() { upsertBatchSize = prev })

	db, st := openRecorderDB(t)
	now := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	reqRows := make([]RequestCredit, 5000)
	routedRows := make([]RoutedCharge, 5000)
	for i := 0; i < 5000; i++ {
		reqRows[i] = RequestCredit{SQLiteID: int64(i + 1), RequestID: fmt.Sprintf("r-%d", i), ProviderID: "p1", TSUTC: now, CreatedAtUTC: now, UsageSource: "provider_reported"}
		routedRows[i] = RoutedCharge{SQLiteChargeID: int64(i + 1), HoldID: fmt.Sprintf("h-%d", i), RequestID: fmt.Sprintf("rr-%d", i), Model: "m", NormalizedModel: "m", Funding: "prepaid", Day: "2026-12-21", ChargedAt: now}
	}
	if err := ApplyWithRouted(context.Background(), db, reqRows, nil, State{LastRequestID: 5000}, routedRows, 5000); err != nil {
		t.Fatalf("ApplyWithRouted(5000): %v", err)
	}
	// 10 request batches + 10 routed batches + 2 state saves = 22 total execs instead of 10,002.
	if len(st.execs) != 22 {
		t.Fatalf("execs = %d, want 22", len(st.execs))
	}
}

// TestApplyWithRoutedRealPostgres exercises the batched UNNEST(...) WITH
// ORDINALITY queries against a real PostgreSQL instance when
// STATS_BILLING_MIRROR_TEST_PG_DSN is set (superuser DSN for schema setup).
func TestApplyWithRoutedRealPostgres(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("STATS_BILLING_MIRROR_TEST_PG_DSN"))
	if dsn == "" {
		t.Skip("set STATS_BILLING_MIRROR_TEST_PG_DSN to run real PostgreSQL test")
	}
	prev := upsertBatchSize
	upsertBatchSize = 2
	t.Cleanup(func() { upsertBatchSize = prev })

	ctx := context.Background()
	db, err := OpenPostgres(dsn)
	if err != nil {
		t.Fatalf("OpenPostgres: %v", err)
	}
	defer db.Close()
	if err := EnsureSchema(ctx, db); err != nil {
		t.Fatalf("EnsureSchema: %v", err)
	}

	loc := time.FixedZone("UTC+2", 2*3600)
	base := time.Date(2026, 12, 21, 12, 0, 0, 123456000, loc)
	providers := []ProviderIdentity{
		{ProviderID: "p1", ProviderName: `Prov "1"`, CreatedAt: base, LastUsedAt: sql.NullTime{Time: base.Add(time.Minute), Valid: true}},
		{ProviderID: "p2", ProviderName: `NULL`, CreatedAt: base},
		{ProviderID: "p3", ProviderName: `back\slash`, CreatedAt: base},
	}
	// Include NULL timestamptz/bigint, literal "NULL" request_id, quotes,
	// backslashes, booleans, and duplicate natural key in one batch to verify
	// ORDER BY ord OFFSET 0 preserves last-write-wins for request credits and
	// first-write-wins (ON CONFLICT DO NOTHING) for routed charges.
	reqRows := []RequestCredit{
		{
			SQLiteID: 1, RequestID: "dup-req", AttemptN: 0, ProviderID: "p1",
			TSUTC: base, CreatedAtUTC: base, UpdatedAtUTC: sql.NullTime{},
			PromptTokens: sql.NullInt64{}, CompletionTokens: sql.NullInt64{Int64: 10, Valid: true},
			UsageSource: "provider_reported", ProviderCredits: 100, FaultFlag: "none",
			SettlementPolicyMode: "enforce", Spec022Verified: false,
			RequestedPrivacyMode: "none", EffectivePrivacyOutcome: "plaintext",
		},
		{
			SQLiteID: 2, RequestID: "dup-req", AttemptN: 0, ProviderID: "p1",
			TSUTC: base.Add(time.Second), CreatedAtUTC: base.Add(time.Second),
			UpdatedAtUTC: sql.NullTime{Time: base.Add(time.Hour), Valid: true},
			PromptTokens: sql.NullInt64{Int64: 42, Valid: true}, CompletionTokens: sql.NullInt64{},
			UsageSource: "provider_reported", ProviderCredits: 200, FaultFlag: "none",
			SettlementPolicyMode: "enforce", Spec022Verified: true,
			RequestedPrivacyMode: "none", EffectivePrivacyOutcome: "plaintext",
		},
		{
			SQLiteID: 3, RequestID: "NULL", AttemptN: 0, ProviderID: "p2",
			TSUTC: base, CreatedAtUTC: base,
			UsageSource: "byte_estimated", EstimatedCompletionTokens: sql.NullInt64{Int64: 7, Valid: true},
			ProviderCredits: 0, FaultFlag: "none", Quarantined: true,
			SettlementPolicyMode: "legacy", RequestedPrivacyMode: "none", EffectivePrivacyOutcome: "plaintext",
		},
	}
	routedRows := []RoutedCharge{
		{
			SQLiteChargeID: 1, HoldID: "rh-1", RequestID: "rr-dup", Model: "m", NormalizedModel: "m",
			Funding: "prepaid", Day: "2026-12-21", PromptTokens: 10, CompletionTokens: 20,
			GrossCredits: 111, SettleReason: "completed", ChargedAt: base,
		},
		{
			SQLiteChargeID: 2, HoldID: "rh-2", RequestID: "rr-dup", Model: "m", NormalizedModel: "m",
			Funding: "prepaid", Day: "2026-12-21", PromptTokens: 10, CompletionTokens: 20,
			GrossCredits: 222, SettleReason: "completed", ChargedAt: base.Add(time.Second),
		},
	}

	if err := ApplyWithRouted(ctx, db, reqRows, providers, State{LastRequestID: 3}, routedRows, 2); err != nil {
		t.Fatalf("ApplyWithRouted: %v", err)
	}
	// Re-apply to verify idempotency.
	if err := ApplyWithRouted(ctx, db, reqRows, providers, State{LastRequestID: 3}, routedRows, 2); err != nil {
		t.Fatalf("ApplyWithRouted(idempotent): %v", err)
	}

	var credits int64
	var verified bool
	var updated sql.NullTime
	var promptTok sql.NullInt64
	if err := db.QueryRowContext(ctx, `
		SELECT provider_credits, spec022_verified, updated_at_utc, prompt_tokens
		  FROM ledger_request_credits
		 WHERE request_id = 'dup-req' AND attempt_n = 0 AND provider_id = 'p1'`).Scan(&credits, &verified, &updated, &promptTok); err != nil {
		t.Fatalf("query dup-req: %v", err)
	}
	if credits != 200 || !verified || !updated.Valid || !promptTok.Valid || promptTok.Int64 != 42 {
		t.Fatalf("dup-req got credits=%d verified=%v updated=%v prompt=%v; want 200,true,valid,42", credits, verified, updated, promptTok)
	}

	var auditCount int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM ledger_request_credit_spec022_verified_audit WHERE request_id = 'dup-req'`).Scan(&auditCount); err != nil {
		t.Fatal(err)
	}
	if auditCount != 1 {
		t.Fatalf("audit count = %d, want 1", auditCount)
	}

	var nullReqID string
	var nullUpdated sql.NullTime
	var quarantined bool
	if err := db.QueryRowContext(ctx, `
		SELECT request_id, updated_at_utc, quarantined
		  FROM ledger_request_credits
		 WHERE request_id = 'NULL' AND attempt_n = 0 AND provider_id = 'p2'`).Scan(&nullReqID, &nullUpdated, &quarantined); err != nil {
		t.Fatalf("query literal NULL request_id: %v", err)
	}
	if nullReqID != "NULL" || nullUpdated.Valid || !quarantined {
		t.Fatalf("literal NULL row got id=%q updated=%v quarantined=%v", nullReqID, nullUpdated, quarantined)
	}

	var p1Name, p2Name, p3Name string
	var p2LastUsed sql.NullTime
	if err := db.QueryRowContext(ctx, `SELECT provider_name FROM provider_tokens WHERE provider_id = 'p1'`).Scan(&p1Name); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRowContext(ctx, `SELECT provider_name, last_used_at FROM provider_tokens WHERE provider_id = 'p2'`).Scan(&p2Name, &p2LastUsed); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRowContext(ctx, `SELECT provider_name FROM provider_tokens WHERE provider_id = 'p3'`).Scan(&p3Name); err != nil {
		t.Fatal(err)
	}
	if p1Name != `Prov "1"` || p2Name != "NULL" || p2LastUsed.Valid || p3Name != `back\slash` {
		t.Fatalf("providers got p1=%q p2=%q(last=%v) p3=%q", p1Name, p2Name, p2LastUsed, p3Name)
	}

	var routedGross int64
	if err := db.QueryRowContext(ctx, `SELECT gross_credits FROM routed_billing_charges WHERE request_id = 'rr-dup'`).Scan(&routedGross); err != nil {
		t.Fatal(err)
	}
	if routedGross != 111 {
		t.Fatalf("rr-dup gross_credits = %d, want 111 (first-write-wins ON CONFLICT DO NOTHING)", routedGross)
	}
}
