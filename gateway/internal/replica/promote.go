package replica

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"

	_ "modernc.org/sqlite"
)

// ErrUnverified means the copy still has a .unverified flag and cannot be
// promoted until a verified sync clears it.
var ErrUnverified = errors.New("replica: copy is marked unverified")

// ErrSchemaAhead means a standby copy's database schema version exceeds what
// this binary understands; promotion refuses so an older binary cannot open or
// mutate a newer schema.
var ErrSchemaAhead = errors.New("replica: copy schema version is ahead of this binary")

// PromoteOptions configures Promote.
type PromoteOptions struct {
	// DryRun runs every safety check without modifying any file on disk.
	DryRun bool
	// MinGeneration, when non-zero, ensures the promoted source's generation is
	// at least MinGeneration (still strictly greater than marker.Generation).
	MinGeneration uint64
	// CheckSchema, when non-nil, verifies the copy's schema version using a
	// read-only handle before promotion. Any non-nil error aborts promotion.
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
}

// Promote turns a verified standby copy at dbPath into a primary database
// identity source. It holds the copy lock while checking that:
//   - dbPath and dbPath+".replica" exist as regular files (not symlinks);
//   - the marker records a known identity with an empty Refused field;
//   - dbPath+".unverified" is absent;
//   - dbPath+".replica-source" does not already exist;
//   - PRAGMA application_id in the copy equals marker.Epoch; and
//   - opts.CheckSchema (if provided) accepts the copy's schema version.
//
// When opts.DryRun is false, Promote atomically writes dbPath+".replica-source"
// with a bumped Generation (keeping Epoch equal to PRAGMA application_id so the
// next StartGeneration preserves the database ID), removes dbPath+".replica",
// and fsyncs the parent directory.
func Promote(ctx context.Context, dbPath string, opts PromoteOptions) (PromoteResult, error) {
	var res PromoteResult
	if dbPath == "" {
		return res, errors.New("replica: database path is required")
	}
	res.DBPath = dbPath
	res.DryRun = opts.DryRun

	unlock, err := lockCopy(dbPath)
	if err != nil {
		return res, err
	}
	defer unlock()

	if err := requireRegularFile(dbPath); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return res, fmt.Errorf("%w: database file %s missing", ErrNotReplica, dbPath)
		}
		return res, err
	}
	markerPath := dbPath + MarkerSuffix
	if err := requireRegularFile(markerPath); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return res, fmt.Errorf("%w: marker %s missing", ErrNotReplica, markerPath)
		}
		return res, err
	}
	raw, err := os.ReadFile(markerPath)
	if err != nil {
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
	sourcePath := dbPath + IdentitySuffix
	if _, err := os.Lstat(sourcePath); err == nil {
		return res, fmt.Errorf("replica: source identity file %s already exists", sourcePath)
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
	if uint32(appID) != id.Epoch {
		return res, fmt.Errorf("replica: copy epoch %d does not match marker epoch %d", uint32(appID), id.Epoch)
	}
	if opts.CheckSchema != nil {
		if err := opts.CheckSchema(ctx, db); err != nil {
			if errors.Is(err, ErrSchemaAhead) {
				return res, err
			}
			return res, fmt.Errorf("%w: %v", ErrSchemaAhead, err)
		}
		res.SchemaChecked = true
	}
	_ = db.Close()

	if id.Generation == math.MaxUint64 {
		return res, errors.New("replica: marker generation overflow")
	}
	nextGen := id.Generation + 1
	if opts.MinGeneration > nextGen {
		nextGen = opts.MinGeneration
	}
	promoted := Identity{
		ID:         id.ID,
		Generation: nextGen,
		Epoch:      id.Epoch,
	}
	res.Identity = promoted
	res.IDHex = encodeIdentityHex(promoted.ID)
	res.PreviousGeneration = id.Generation

	if opts.DryRun {
		return res, nil
	}

	// Write .replica-source first with mode 0600, then remove .replica and
	// fsync the directory. If removal fails after writing .replica-source,
	// refuse-on-existing prevents blind overwrite and an operator can inspect.
	if err := writeFileAtomicMode(sourcePath, encodeIdentity(promoted, true), 0o600); err != nil {
		return res, fmt.Errorf("replica: write source identity: %w", err)
	}
	if err := os.Remove(markerPath); err != nil {
		return res, fmt.Errorf("replica: remove standby marker: %w", err)
	}
	if err := syncDirNoFollow(filepath.Dir(dbPath)); err != nil {
		return res, fmt.Errorf("replica: fsync database dir: %w", err)
	}
	return res, nil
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
