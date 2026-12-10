package sqlite

// One-time gateway.db transfer support (deploy/tee/DB-IMPORT.md). The store
// owns every SQL statement the importer runs, so the in-flight definitions
// below stay next to the queries that create those rows.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/augstar/macprovider-gateway/internal/storage"
)

// sqliteURIPath percent-encodes the characters SQLite's URI parser treats
// specially, so any filesystem path survives the file: URI form.
func sqliteURIPath(path string) string {
	r := strings.NewReplacer("%", "%25", "?", "%3f", "#", "%23")
	return "file:" + r.Replace(path)
}

// SnapshotInto writes a consistent copy of the database at src into dst
// (which must not exist) with VACUUM INTO over a normal read-only
// connection, so src's pages are never written. VACUUM INTO runs inside one
// read transaction, so against a live WAL writer it copies one point-in-time
// state, uncheckpointed frames included, without blocking the writer.
//
// Rule: always the normal (non-immutable) read connection. immutable=1 would
// be safe only with proof that no writer can start during the copy, and the
// absence of a -wal file is no such proof (a gateway can open the database a
// moment later). The cost: on a stopped database the read-only open creates
// empty -wal/-shm files that it cannot remove; the gateway reuses them on its
// next start, and the database file itself is unchanged.
//
// The copy is switched to rollback journal mode so it is one self-contained
// file that the importer's immutable open reads without a -wal or -shm.
func SnapshotInto(ctx context.Context, src, dst string) error {
	if src == "" || dst == "" {
		return errors.New("snapshot: source and destination must be set")
	}
	if _, err := os.Stat(src); err != nil {
		return fmt.Errorf("snapshot: source: %w", err)
	}
	params := "?mode=ro&_pragma=busy_timeout%3d5000"
	db, err := sql.Open("sqlite", sqliteURIPath(src)+params)
	if err != nil {
		return err
	}
	db.SetMaxOpenConns(1)
	if _, err := db.ExecContext(ctx, `VACUUM INTO ?`, dst); err != nil {
		_ = db.Close()
		return fmt.Errorf("snapshot: vacuum into: %w", err)
	}
	if err := db.Close(); err != nil {
		return err
	}
	out, err := sql.Open("sqlite", sqliteURIPath(dst))
	if err != nil {
		return err
	}
	out.SetMaxOpenConns(1)
	var mode string
	if err := out.QueryRowContext(ctx, `PRAGMA journal_mode = DELETE`).Scan(&mode); err != nil {
		_ = out.Close()
		return fmt.Errorf("snapshot: set rollback journal: %w", err)
	}
	if err := out.Close(); err != nil {
		return err
	}
	if !strings.EqualFold(mode, "delete") {
		return fmt.Errorf("snapshot: journal mode is %q, want delete", mode)
	}
	return nil
}

// ImportSnapshotReport is what InspectImportSnapshot found.
type ImportSnapshotReport struct {
	SchemaVersion int64
	// In-flight state; the import refuses unless all six are zero.
	ActiveQuotaReservations       int64
	ActiveConcurrencyReservations int64
	// ActiveSettlementHolds: status='active' AND settlement_hold=1 (an
	// open receipt-finality hold). Terminal 'stale_held' rows also carry
	// settlement_hold=1 by design and are NOT in flight; see StaleHeld.
	ActiveSettlementHolds int64
	// UnresolvedFallbackCandidates: candidates whose reservation is still
	// active (the lookupSettlementFallbackCandidate join). A candidate
	// is resolved by its reservation leaving 'active'; rows are never
	// deleted otherwise.
	UnresolvedFallbackCandidates int64
	// OpenWalletSessionReservations: wallet_session_reservations in
	// 'active', 'held' or 'quarantined'. held/quarantined keep their quota
	// reservation active with settlement_hold=1
	// (transitionWalletSessionReservationTx), so they are open money.
	// Terminal: settled, refunded, stale_held.
	OpenWalletSessionReservations int64
	// PendingWalletSessionReplays: wallet_session_replays in 'claimed',
	// 'dispatch_armed' or 'dispatched' (admitted, not yet terminal).
	PendingWalletSessionReplays int64
	// Informational only.
	StaleHeld int64
}

// InFlight reports whether any gating count is nonzero.
func (r ImportSnapshotReport) InFlight() bool {
	return r.ActiveQuotaReservations != 0 || r.ActiveConcurrencyReservations != 0 ||
		r.ActiveSettlementHolds != 0 || r.UnresolvedFallbackCandidates != 0 ||
		r.OpenWalletSessionReservations != 0 || r.PendingWalletSessionReplays != 0
}

// ErrImportIntegrity is wrapped when PRAGMA integrity_check is not "ok".
var ErrImportIntegrity = errors.New("database integrity check failed")

// InspectImportSnapshot opens path read-only and immutable (no -wal, -shm or
// journal can be created), then checks integrity, the schema version gate
// this binary enforces at Open, and the in-flight state.
func InspectImportSnapshot(ctx context.Context, path string) (ImportSnapshotReport, error) {
	db, err := sql.Open("sqlite", sqliteURIPath(path)+"?mode=ro&immutable=1&_pragma=query_only(1)")
	if err != nil {
		return ImportSnapshotReport{}, err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)

	rows, err := db.QueryContext(ctx, `PRAGMA integrity_check`)
	if err != nil {
		return ImportSnapshotReport{}, fmt.Errorf("%w: %v", ErrImportIntegrity, err)
	}
	var results []string
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			_ = rows.Close()
			return ImportSnapshotReport{}, fmt.Errorf("%w: %v", ErrImportIntegrity, err)
		}
		results = append(results, line)
	}
	if err := rows.Close(); err != nil {
		return ImportSnapshotReport{}, err
	}
	if err := rows.Err(); err != nil {
		return ImportSnapshotReport{}, fmt.Errorf("%w: %v", ErrImportIntegrity, err)
	}
	if len(results) != 1 || results[0] != "ok" {
		// The detail names pages and tables, never row content.
		return ImportSnapshotReport{}, fmt.Errorf("%w: %d problem line(s)", ErrImportIntegrity, len(results))
	}

	tables := map[string]bool{}
	trows, err := db.QueryContext(ctx, `SELECT name FROM sqlite_master WHERE type = 'table'`)
	if err != nil {
		return ImportSnapshotReport{}, err
	}
	for trows.Next() {
		var name string
		if err := trows.Scan(&name); err != nil {
			_ = trows.Close()
			return ImportSnapshotReport{}, err
		}
		tables[name] = true
	}
	if err := trows.Close(); err != nil {
		return ImportSnapshotReport{}, err
	}
	for _, required := range []string{"schema_migrations", "runtime_config", "quota_reservations", "concurrency_reservations", "settlement_fallback_candidates"} {
		if !tables[required] {
			return ImportSnapshotReport{}, fmt.Errorf("not an importable gateway database: table %s is missing", required)
		}
	}

	// The same gate Open enforces: an older binary refuses a newer DB.
	if err := (&Store{db: db}).checkSchemaVersionGate(ctx); err != nil {
		return ImportSnapshotReport{}, err
	}
	var report ImportSnapshotReport
	var version sql.NullInt64
	if err := db.QueryRowContext(ctx, `SELECT MAX(version) FROM schema_migrations`).Scan(&version); err != nil {
		return ImportSnapshotReport{}, err
	}
	if !version.Valid || version.Int64 < 1 {
		return ImportSnapshotReport{}, errors.New("not an importable gateway database: schema_migrations is empty")
	}
	report.SchemaVersion = version.Int64

	counts := []struct {
		dst   *int64
		query string
	}{
		{&report.ActiveQuotaReservations, `SELECT COUNT(*) FROM quota_reservations WHERE status = 'active'`},
		{&report.ActiveConcurrencyReservations, `SELECT COUNT(*) FROM concurrency_reservations WHERE status = 'active'`},
		{&report.ActiveSettlementHolds, `SELECT COUNT(*) FROM quota_reservations WHERE status = 'active' AND settlement_hold = 1`},
		{&report.UnresolvedFallbackCandidates, `SELECT COUNT(*) FROM settlement_fallback_candidates c JOIN quota_reservations qr
			ON qr.account_id = c.account_id AND qr.request_id = c.request_id AND qr.created_at = c.reservation_created_at
			WHERE qr.status = 'active'`},
		{&report.StaleHeld, `SELECT COUNT(*) FROM quota_reservations WHERE status = 'stale_held'`},
	}
	// Both wallet tables arrived with schema v10; an older database has
	// neither, and so no wallet state in flight.
	if tables["wallet_session_reservations"] {
		counts = append(counts, struct {
			dst   *int64
			query string
		}{&report.OpenWalletSessionReservations, `SELECT COUNT(*) FROM wallet_session_reservations WHERE status IN ('active', 'held', 'quarantined')`})
	}
	if tables["wallet_session_replays"] {
		counts = append(counts, struct {
			dst   *int64
			query string
		}{&report.PendingWalletSessionReplays, `SELECT COUNT(*) FROM wallet_session_replays WHERE state IN ('claimed', 'dispatch_armed', 'dispatched')`})
	}
	for _, c := range counts {
		if err := db.QueryRowContext(ctx, c.query).Scan(c.dst); err != nil {
			return ImportSnapshotReport{}, err
		}
	}
	return report, nil
}

// ImportLockdownKillSwitch is the state an imported staging database must
// carry: every public API blocked, demo-only, instant signup off. A nonzero
// UpdatedAt is what makes router.loadRuntimeKillSwitch apply it over the
// measured config.
func ImportLockdownKillSwitch(now time.Time) storage.KillSwitchState {
	return storage.KillSwitchState{AllPublicAPI: true, DemoOnly: true, InstantSignupOff: true, UpdatedAt: now.UTC()}
}

// ImportLockdownMaxCapacityTier caps the imported capacity tier. Tiers keep
// their production meaning (tier >= 1 closes signup, tier >= 2 halves
// quotas), so the import keeps production's tier, but never above 2: the
// only automatic path that clears all_public_api is a de-escalation FROM
// tier 3 (router handleCapacityEvaluate calls setAllPublicPaused(false) only
// when previous == 3). From 2 or below, evaluate never clears it.
const ImportLockdownMaxCapacityTier = 2

// ImportLockdownCapacityTier is min(production tier, 2).
func ImportLockdownCapacityTier(prod storage.CapacityTier, now time.Time) storage.CapacityTier {
	tier := prod.Tier
	if tier > ImportLockdownMaxCapacityTier {
		tier = ImportLockdownMaxCapacityTier
	}
	if tier < 0 {
		tier = 0
	}
	signals := prod.Signals
	if tier != prod.Tier {
		signals = "db_import_lockdown"
	}
	return storage.CapacityTier{Tier: tier, Signals: signals, UpdatedAt: now.UTC()}
}

// importRecordKey is the runtime_config row that identifies an imported
// database. It lives INSIDE gateway.db, so it cannot outlive or be
// separated from the database it describes (unlike a sidecar marker file).
const importRecordKey = "db_import"

// ImportRecord identifies the import a database came from.
type ImportRecord struct {
	SHA256         string `json:"sha256"`
	SchemaVersion  int64  `json:"schema_version"`
	PlaintextBytes uint64 `json:"plaintext_bytes"`
	ImportedAt     string `json:"imported_at"`
	// OriginalCapacityTier is production's tier in the snapshot;
	// CapacityTier is what the import installed (min(original, 2)).
	// LockDownImportedDB fills both.
	OriginalCapacityTier int `json:"original_capacity_tier"`
	CapacityTier         int `json:"capacity_tier"`
}

// LockDownImportedDB opens path the way the gateway does (Open, which runs
// Migrate) and, through the store's own writers, sets
// ImportLockdownKillSwitch (SetKillSwitch), ImportLockdownCapacityTier
// (SetCapacityTier) and the import record (with the tiers filled in). It
// reads all three back, checkpoints the WAL and closes, and returns the
// record as written. It fails if a -wal or -shm survives the close, because
// the caller installs the main file alone.
func LockDownImportedDB(ctx context.Context, path string, now time.Time, record ImportRecord) (ImportRecord, error) {
	if record.SHA256 == "" {
		return ImportRecord{}, errors.New("import record needs a sha256")
	}
	store, err := Open(ctx, path)
	if err != nil {
		return ImportRecord{}, fmt.Errorf("open imported database: %w", err)
	}
	closed := false
	defer func() {
		if !closed {
			_ = store.Close()
		}
	}()
	if err := store.SetKillSwitch(ctx, ImportLockdownKillSwitch(now)); err != nil {
		return ImportRecord{}, fmt.Errorf("write kill switch: %w", err)
	}
	prodTier, err := store.GetCapacityTier(ctx)
	if err != nil {
		return ImportRecord{}, fmt.Errorf("read capacity tier: %w", err)
	}
	installTier := ImportLockdownCapacityTier(prodTier, now)
	if err := store.SetCapacityTier(ctx, installTier); err != nil {
		return ImportRecord{}, fmt.Errorf("cap capacity tier: %w", err)
	}
	record.OriginalCapacityTier = prodTier.Tier
	record.CapacityTier = installTier.Tier
	value, err := json.Marshal(record)
	if err != nil {
		return ImportRecord{}, err
	}
	if _, err := store.db.ExecContext(ctx, `
		INSERT INTO runtime_config(key, value, updated_at) VALUES(?, ?, ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at`,
		importRecordKey, string(value), encodeTime(now.UTC())); err != nil {
		return ImportRecord{}, fmt.Errorf("write import record: %w", err)
	}

	got, err := store.GetKillSwitch(ctx)
	if err != nil {
		return ImportRecord{}, fmt.Errorf("read back kill switch: %w", err)
	}
	if !got.AllPublicAPI || !got.DemoOnly || !got.InstantSignupOff || got.UpdatedAt.IsZero() {
		return ImportRecord{}, errors.New("kill switch read back does not match the lockdown state")
	}
	tier, err := store.GetCapacityTier(ctx)
	if err != nil || tier.Tier != installTier.Tier || tier.Tier > ImportLockdownMaxCapacityTier {
		return ImportRecord{}, fmt.Errorf("capacity tier read back does not match the lockdown tier (err=%v)", err)
	}
	back, found, err := readImportRecord(ctx, store.db)
	if err != nil || !found || back != record {
		return ImportRecord{}, fmt.Errorf("import record read back does not match (err=%v)", err)
	}
	if _, err := store.db.ExecContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
		return ImportRecord{}, fmt.Errorf("checkpoint imported database: %w", err)
	}
	closed = true
	if err := store.Close(); err != nil {
		return ImportRecord{}, fmt.Errorf("close imported database: %w", err)
	}
	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		if _, err := os.Lstat(path + suffix); err == nil {
			return ImportRecord{}, fmt.Errorf("imported database left a %s file after close", suffix)
		} else if !os.IsNotExist(err) {
			return ImportRecord{}, err
		}
	}
	return record, nil
}

func readImportRecord(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}) (ImportRecord, bool, error) {
	var value string
	err := q.QueryRowContext(ctx, `SELECT value FROM runtime_config WHERE key = ?`, importRecordKey).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return ImportRecord{}, false, nil
	}
	if err != nil {
		if strings.Contains(err.Error(), "no such table") {
			return ImportRecord{}, false, nil
		}
		return ImportRecord{}, false, err
	}
	var rec ImportRecord
	if err := json.Unmarshal([]byte(value), &rec); err != nil {
		return ImportRecord{}, false, fmt.Errorf("decode import record: %w", err)
	}
	return rec, true, nil
}

// HasImportRecord reports whether this database carries the import record
// written by -import-db. router.loadRuntimeKillSwitch uses it to fail closed
// when the kill switch of an imported database cannot be read.
func (s *Store) HasImportRecord(ctx context.Context) (bool, error) {
	_, found, err := s.ImportRecord(ctx)
	return found, err
}

// ImportRecord reads this database's import record; found is false for a
// database that was not produced by -import-db. The gateway's startup gate
// (dbimport.CheckBootProof) compares its sha256 with the per-boot proof.
func (s *Store) ImportRecord(ctx context.Context) (ImportRecord, bool, error) {
	return readImportRecord(ctx, s.db)
}

// ReadImportRecord reads the import record of an installed gateway.db over
// a read-only connection. found is false for a database that was not
// produced by -import-db.
func ReadImportRecord(ctx context.Context, path string) (ImportRecord, bool, error) {
	db, err := sql.Open("sqlite", sqliteURIPath(path)+"?mode=ro&_pragma=busy_timeout%3d5000&_pragma=query_only(1)")
	if err != nil {
		return ImportRecord{}, false, err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	return readImportRecord(ctx, db)
}

// ReadKillSwitch reads the runtime kill switch of an installed gateway.db
// over a read-only connection, with the gateway's own reader
// (Store.GetKillSwitch). -import-db calls it on every boot of an imported
// database and fails the boot if it errors.
func ReadKillSwitch(ctx context.Context, path string) (storage.KillSwitchState, error) {
	db, err := sql.Open("sqlite", sqliteURIPath(path)+"?mode=ro&_pragma=busy_timeout%3d5000&_pragma=query_only(1)")
	if err != nil {
		return storage.KillSwitchState{}, err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	return (&Store{db: db}).GetKillSwitch(ctx)
}
