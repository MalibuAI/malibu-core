package replica

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"

	_ "modernc.org/sqlite"
)

const maxMarkerFileBytes = 64 << 10

// ErrUnverified means the copy still has a .unverified flag and cannot be
// promoted until a verified sync clears it.
var ErrUnverified = errors.New("replica: copy is marked unverified")

// ErrSchemaAhead means a standby copy's database schema version exceeds what
// this binary understands; promotion refuses so an older binary cannot open or
// mutate a newer schema.
var ErrSchemaAhead = errors.New("replica: copy schema version is ahead of this binary")

// ErrDirSync indicates .replica-source was written and .replica was removed,
// but fsyncing the parent directory failed; callers should retry the directory
// fsync without re-entering marker-based promotion.
var ErrDirSync = errors.New("replica: fsync database dir after promote")

// PromoteOptions configures Promote.
type PromoteOptions struct {
	// DryRun runs every safety check without modifying any file on disk.
	DryRun bool
	// MinGeneration, when non-zero, ensures the promoted source's generation is
	// at least MinGeneration (still strictly greater than marker.Generation).
	// Must be strictly less than math.MaxUint64 so the next StartGeneration
	// cannot overflow.
	MinGeneration uint64
	// CheckSchema, when non-nil, verifies the copy's schema version using a
	// read-only handle before promotion. Any non-nil error aborts promotion and
	// is returned verbatim so callers can distinguish ErrSchemaAhead from
	// transient DB/context errors.
	CheckSchema func(ctx context.Context, db *sql.DB) error
}

// PromoteResult describes a completed (or dry-run) promotion.
type PromoteResult struct {
	DBPath             string   `json:"db_path"`
	Identity           Identity `json:"identity"`
	IDHex              string   `json:"id"`
	PreviousGeneration uint64   `json:"previous_generation"`
	DryRun             bool     `json:"dry_run"`
	SchemaChecked      bool     `json:"schema_checked"`
	Recovered          bool     `json:"recovered,omitempty"`
}

// PromoteTarget describes one database in PromoteBatch.
type PromoteTarget struct {
	Name    string
	DBPath  string
	Options PromoteOptions
}

// PromoteBatchReport details which databases were promoted, failed, or left
// untouched during PromoteBatch so operators can recover cleanly on partial
// failure.
type PromoteBatchReport struct {
	Promoted       []string `json:"promoted"`
	DirSyncPending []string `json:"dir_sync_pending,omitempty"`
	Failed         string   `json:"failed,omitempty"`
	Untouched      []string `json:"untouched"`
	CommitStarted  bool     `json:"commit_started,omitempty"`
}

// SyncDBDir fsyncs the parent directory of dbPath without following symlinks.
func SyncDBDir(dbPath string) error {
	return syncDirNoFollow(filepath.Dir(dbPath))
}

// PromoteBatch acquires exclusive copy locks for every target in sorted Name
// order, runs Phase 1 preflight (DryRun: true) across all targets while holding
// all locks, and (when dryRun is false) commits promotion across all targets
// while still holding all locks.
func PromoteBatch(ctx context.Context, targets []PromoteTarget, dryRun bool) ([]PromoteResult, PromoteBatchReport, error) {
	sorted := make([]PromoteTarget, len(targets))
	copy(sorted, targets)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Name < sorted[j].Name })

	report := PromoteBatchReport{
		Promoted:  []string{},
		Untouched: []string{},
	}
	if len(sorted) == 0 {
		return nil, report, errors.New("replica: no databases configured")
	}

	unlocks := make([]func(), 0, len(sorted))
	defer func() {
		for i := len(unlocks) - 1; i >= 0; i-- {
			unlocks[i]()
		}
	}()
	for i, t := range sorted {
		if t.DBPath == "" {
			report.Failed = t.Name
			for j, rem := range sorted {
				if j != i {
					report.Untouched = append(report.Untouched, rem.Name)
				}
			}
			return nil, report, fmt.Errorf("replica: database path is required for %s", t.Name)
		}
		unlock, err := lockCopy(t.DBPath)
		if err != nil {
			report.Failed = t.Name
			for j, rem := range sorted {
				if j != i {
					report.Untouched = append(report.Untouched, rem.Name)
				}
			}
			return nil, report, fmt.Errorf("replica: lock %s (%s): %w", t.Name, t.DBPath, err)
		}
		unlocks = append(unlocks, unlock)
	}

	// Phase 1: preflight every target while holding all locks.
	preflight := make([]PromoteResult, len(sorted))
	for i, t := range sorted {
		opts := t.Options
		opts.DryRun = true
		res, err := promoteUnlocked(ctx, t.DBPath, opts)
		if err != nil {
			report.Failed = t.Name
			for _, rem := range sorted {
				if rem.Name != t.Name {
					report.Untouched = append(report.Untouched, rem.Name)
				}
			}
			return nil, report, fmt.Errorf("replica: preflight %s (%s): %w", t.Name, t.DBPath, err)
		}
		preflight[i] = res
	}
	if dryRun {
		return preflight, report, nil
	}

	// Phase 2: commit promotion across all targets while still holding all locks.
	report.CommitStarted = true
	results := make([]PromoteResult, len(sorted))
	for i, t := range sorted {
		opts := t.Options
		opts.DryRun = false
		res, err := promoteUnlocked(ctx, t.DBPath, opts)
		if err != nil {
			report.Failed = t.Name
			for j := i + 1; j < len(sorted); j++ {
				report.Untouched = append(report.Untouched, sorted[j].Name)
			}
			if errors.Is(err, ErrDirSync) {
				results[i] = res
				report.DirSyncPending = append(report.DirSyncPending, t.Name)
				return results[:i+1], report, fmt.Errorf("replica: promote %s (%s): %w", t.Name, t.DBPath, err)
			}
			return results[:i], report, fmt.Errorf("replica: promote %s (%s): %w", t.Name, t.DBPath, err)
		}
		results[i] = res
		report.Promoted = append(report.Promoted, t.Name)
	}
	return results, report, nil
}

// Promote turns a verified standby copy at dbPath into a primary database
// identity source. It holds the copy lock while checking that:
//   - dbPath and dbPath+".replica" exist as regular files (not symlinks);
//   - the marker records a known identity with an empty Refused field;
//   - dbPath+".unverified" is absent;
//   - dbPath+".replica-source" either does not exist, or matches the marker's
//     ID/Epoch with a strictly higher generation (crash-recovery completion);
//   - PRAGMA application_id in the copy equals marker.Epoch (positive 31-bit);
//   - Generation headroom exists for both promotion and the next StartGeneration;
//   - opts.CheckSchema (if provided) accepts the copy's schema version.
//
// When opts.DryRun is false, Promote atomically writes dbPath+".replica-source"
// with mode 0600 and a bumped Generation (keeping Epoch equal to PRAGMA
// application_id so the next StartGeneration preserves the database ID),
// removes dbPath+".replica", and fsyncs the parent directory.
func Promote(ctx context.Context, dbPath string, opts PromoteOptions) (PromoteResult, error) {
	if dbPath == "" {
		return PromoteResult{}, errors.New("replica: database path is required")
	}
	unlock, err := lockCopy(dbPath)
	if err != nil {
		return PromoteResult{}, err
	}
	defer unlock()
	return promoteUnlocked(ctx, dbPath, opts)
}

func promoteUnlocked(ctx context.Context, dbPath string, opts PromoteOptions) (PromoteResult, error) {
	var res PromoteResult
	res.DBPath = dbPath
	res.DryRun = opts.DryRun

	if opts.MinGeneration >= math.MaxUint64 {
		return res, errors.New("replica: min generation must be less than math.MaxUint64")
	}
	if err := requireRegularFile(dbPath); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return res, fmt.Errorf("%w: database file %s missing", ErrNotReplica, dbPath)
		}
		return res, err
	}
	markerPath := dbPath + MarkerSuffix
	raw, err := openAndReadRegular(markerPath, maxMarkerFileBytes, 0)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return res, fmt.Errorf("%w: marker %s missing", ErrNotReplica, markerPath)
		}
		return res, err
	}
	rec, id, known, err := parseRecord(raw)
	if err != nil {
		return res, err
	}
	if !known {
		return res, fmt.Errorf("%w: marker has no verified source identity", ErrNotReplica)
	}
	if rec.Refused != "" {
		return res, fmt.Errorf("%w: %s", ErrRefused, rec.Refused)
	}
	unverifiedPath := dbPath + UnverifiedSuffix
	if _, err := os.Lstat(unverifiedPath); err == nil {
		return res, fmt.Errorf("%w: %s is present", ErrUnverified, unverifiedPath)
	} else if !errors.Is(err, os.ErrNotExist) {
		return res, err
	}

	// Refuse generation values that would leave no room for StartGeneration's
	// subsequent id.Generation++ (which would wrap to 0 and corrupt identity).
	if id.Generation >= math.MaxUint64-1 {
		return res, errors.New("replica: marker generation overflow")
	}

	sourcePath := dbPath + IdentitySuffix
	recoveringDualMarker := false
	var existingSource Identity
	if _, err := os.Lstat(sourcePath); err == nil {
		srcRaw, rerr := openAndReadRegular(sourcePath, maxMarkerFileBytes, 0o600)
		if rerr != nil {
			return res, fmt.Errorf("replica: existing source identity %s unreadable: %w", sourcePath, rerr)
		}
		srcID, srcKnown, perr := parseIdentity(srcRaw)
		if perr != nil || !srcKnown {
			return res, fmt.Errorf("replica: source identity file %s already exists (unreadable: %v)", sourcePath, perr)
		}
		if srcID.ID != id.ID || srcID.Epoch != id.Epoch || srcID.Generation <= id.Generation || srcID.Generation < opts.MinGeneration || srcID.Generation >= math.MaxUint64 {
			return res, fmt.Errorf("replica: source identity file %s already exists and does not match pending promotion of %s", sourcePath, markerPath)
		}
		recoveringDualMarker = true
		existingSource = srcID
	} else if !errors.Is(err, os.ErrNotExist) {
		return res, err
	}

	db, err := sql.Open("sqlite", readOnlyDSN(dbPath))
	if err != nil {
		return res, fmt.Errorf("replica: open copy read-only: %w", err)
	}
	db.SetMaxOpenConns(1)
	defer db.Close()

	var appID int64
	if err := db.QueryRowContext(ctx, `PRAGMA application_id`).Scan(&appID); err != nil {
		return res, fmt.Errorf("replica: read copy application_id: %w", err)
	}
	if appID <= 0 || appID > math.MaxInt32 || uint32(appID) != id.Epoch {
		return res, fmt.Errorf("replica: copy epoch %d does not match marker epoch %d", appID, id.Epoch)
	}
	if opts.CheckSchema != nil {
		if err := opts.CheckSchema(ctx, db); err != nil {
			return res, err
		}
		res.SchemaChecked = true
	}
	_ = db.Close()

	promoted := existingSource
	if !recoveringDualMarker {
		nextGen := id.Generation + 1
		if opts.MinGeneration > nextGen {
			nextGen = opts.MinGeneration
		}
		promoted = Identity{
			ID:         id.ID,
			Generation: nextGen,
			Epoch:      id.Epoch,
		}
	}
	res.Identity = promoted
	res.IDHex = encodeIdentityHex(promoted.ID)
	res.PreviousGeneration = id.Generation
	res.Recovered = recoveringDualMarker

	if opts.DryRun {
		return res, nil
	}

	// Write .replica-source first with mode 0600, then remove .replica and
	// fsync the directory. If removal fails after writing .replica-source,
	// re-running Promote completes removal idempotently when ID/Epoch/Gen match.
	if !recoveringDualMarker {
		if err := writeFileAtomicMode(sourcePath, encodeIdentity(promoted, true), 0o600); err != nil {
			return res, fmt.Errorf("replica: write source identity: %w", err)
		}
	}
	if err := os.Remove(markerPath); err != nil {
		return res, fmt.Errorf("replica: remove standby marker (source identity %s is written; re-run -promote to finish cleanup): %w", sourcePath, err)
	}
	if err := syncDirNoFollow(filepath.Dir(dbPath)); err != nil {
		return res, fmt.Errorf("%w: %v", ErrDirSync, err)
	}
	return res, nil
}

// ReadCopyIdentity reads the source identity recorded in dbPath+".replica"
// without following symlinks.
func ReadCopyIdentity(dbPath string) (Identity, bool, error) {
	raw, err := openAndReadRegular(dbPath+MarkerSuffix, maxMarkerFileBytes, 0)
	if err != nil {
		return Identity{}, false, err
	}
	return parseIdentity(raw)
}

// ReadSourceIdentity reads the primary identity recorded in
// dbPath+".replica-source" without following symlinks.
func ReadSourceIdentity(dbPath string) (Identity, bool, error) {
	raw, err := openAndReadRegular(dbPath+IdentitySuffix, maxMarkerFileBytes, 0o600)
	if err != nil {
		return Identity{}, false, err
	}
	return parseIdentity(raw)
}

func requireRegularFile(path string) error {
	fi, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("replica: %s must be a regular file", path)
	}
	return nil
}

func encodeIdentityHex(id [16]byte) string {
	const digits = "0123456789abcdef"
	var out [32]byte
	for i, b := range id {
		out[2*i] = digits[b>>4]
		out[2*i+1] = digits[b&0x0f]
	}
	return string(out[:])
}
