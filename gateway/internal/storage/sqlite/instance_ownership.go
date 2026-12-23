package sqlite

import (
	"context"
	"fmt"
	"time"

	"github.com/augstar/macprovider-gateway/internal/instance"
)

// Instance ownership (zero-downtime blue/green gateway deploys).
//
// During a blue/green swap two gateway processes share gateway.db for up to
// the old color's drain window. Every active quota/concurrency reservation is
// therefore stamped with the instance that admitted it, so neither process
// ever expires a reservation that the other is still serving:
//
//   - at boot, a process releases only ITS OWN instance's pre-boot rows
//     (ReleaseOrphanedReservations);
//   - a peer instance's rows are released only by a caller that has proven
//     the peer dead by taking the peer's exclusive instance lock
//     (ReleaseInstanceReservations).
//
// The empty instance "" is the legacy single-process gateway, and is what an
// older binary writes through the column DEFAULT. The column is additive and
// UNVERSIONED on purpose: an older gateway sharing or rolling back onto this
// database writes "" rows, which this binary treats as legacy-owned, so there
// is no data hazard that would justify maxKnownSchemaVersion refusing it, and
// refusing it would break binary rollback and the one-time legacy-to-color
// cutover (where the color starts while the legacy gateway still drains).
// An older binary must never START while a color runs: its own startup sweep
// is not owner-scoped.

// ValidateInstanceName reports whether name is a known gateway instance
// (internal/instance owns the set). The empty name is the legacy gateway.
func ValidateInstanceName(name string) error { return instance.Validate(name) }

// SetOwnerInstance sets the instance stamped on reservations this store
// admits. It must be called before the store serves any request.
func (s *Store) SetOwnerInstance(name string) error {
	if err := ValidateInstanceName(name); err != nil {
		return err
	}
	s.ownerInstance = name
	return nil
}

// OwnerInstance returns the instance stamped on reservations this store admits.
func (s *Store) OwnerInstance() string { return s.ownerInstance }

// ensureReservationOwnerInstanceColumns adds owner_instance to databases
// created before it was part of the table DDL (migrate.go owns the column
// definition; this is only the upgrade path), then the partial indexes that
// keep the per-sweep dead-peer probe off a full scan of these ever-growing
// tables.
func (s *Store) ensureReservationOwnerInstanceColumns(ctx context.Context) error {
	if err := s.addReservationOwnerInstanceColumns(ctx); err != nil {
		return err
	}
	for _, ddl := range []string{
		`CREATE INDEX IF NOT EXISTS idx_quota_active_owner ON quota_reservations(owner_instance) WHERE status = 'active'`,
		`CREATE INDEX IF NOT EXISTS idx_concurrency_active_owner ON concurrency_reservations(owner_instance) WHERE status = 'active'`,
	} {
		if _, err := s.db.ExecContext(ctx, ddl); err != nil {
			return fmt.Errorf("create owner_instance index: %w", err)
		}
	}
	return nil
}

func (s *Store) addReservationOwnerInstanceColumns(ctx context.Context) error {
	for _, table := range []string{"quota_reservations", "concurrency_reservations"} {
		found, err := s.tableHasColumn(ctx, table, "owner_instance")
		if err != nil {
			return err
		}
		if found {
			continue
		}
		if _, err := s.db.ExecContext(ctx, "ALTER TABLE "+table+" ADD COLUMN owner_instance TEXT NOT NULL DEFAULT ''"); err != nil {
			// A peer process may have added it between the probe and here.
			if found, probeErr := s.tableHasColumn(ctx, table, "owner_instance"); probeErr == nil && found {
				continue
			}
			return fmt.Errorf("add %s.owner_instance: %w", table, err)
		}
	}
	return nil
}

func (s *Store) tableHasColumn(ctx context.Context, table, column string) (bool, error) {
	rows, err := s.db.QueryContext(ctx, "PRAGMA table_info("+table+")")
	if err != nil {
		return false, err
	}
	defer rows.Close()
	found := false
	for rows.Next() {
		var cid, notNull, pk int
		var name, typ string
		var defaultValue any
		if err := rows.Scan(&cid, &name, &typ, &notNull, &defaultValue, &pk); err != nil {
			return false, err
		}
		if name == column {
			found = true
		}
	}
	return found, rows.Err()
}

// ReleaseInstanceReservations expires EVERY active reservation owned by
// owner, whatever its age. The caller must have proven that no live
// process owns that instance (by holding its exclusive lock for the
// duration of the call); otherwise it would cut a live stream's reservation.
//
// The transition is the reaper's ('expired', settled_tokens = 0) and the same
// rows are exempt as for ReleaseOrphanedReservations: settlement-held rows
// stay with the SPEC-022 reconciler, wallet-session-bound rows with the
// wallet-session recovery.
func (s *Store) ReleaseInstanceReservations(ctx context.Context, owner string, now time.Time) (quota, concurrency int64, err error) {
	if err := ValidateInstanceName(owner); err != nil {
		return 0, 0, err
	}
	return s.releaseOwnerReservations(ctx, owner, now)
}

func (s *Store) releaseOwnerReservations(ctx context.Context, owner string, now time.Time) (quota, concurrency int64, err error) {
	if owner == s.ownerInstance {
		return 0, 0, fmt.Errorf("refusing to release this process's own instance %q", owner)
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	// The sweeper calls this every recovery interval for every dead peer, and
	// a dead peer usually has nothing left. Probe on the partial indexes
	// first so the common case never takes the write lock.
	var pending int
	if err := s.db.QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM quota_reservations
			WHERE status = 'active' AND owner_instance = ? AND settlement_hold = 0
				AND NOT EXISTS (
					SELECT 1 FROM wallet_session_reservations sr
					WHERE sr.account_id = quota_reservations.account_id
						AND sr.request_id = quota_reservations.request_id
				)
		) OR EXISTS (SELECT 1 FROM concurrency_reservations WHERE status = 'active' AND owner_instance = ?)`,
		owner, owner).Scan(&pending); err != nil {
		return 0, 0, err
	}
	if pending == 0 {
		return 0, 0, nil
	}
	tx, err := s.beginImmediate(ctx)
	if err != nil {
		return 0, 0, err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, `
		UPDATE quota_reservations
		SET status = 'expired', settled_tokens = 0, settled_at = ?
		WHERE status = 'active' AND settlement_hold = 0 AND owner_instance = ?
			AND NOT EXISTS (
				SELECT 1
				FROM wallet_session_reservations sr
				WHERE sr.account_id = quota_reservations.account_id
					AND sr.request_id = quota_reservations.request_id
			)`,
		encodeTime(now.UTC()), owner)
	if err != nil {
		return 0, 0, err
	}
	if quota, err = res.RowsAffected(); err != nil {
		return 0, 0, err
	}
	res, err = tx.ExecContext(ctx, `
		UPDATE concurrency_reservations
		SET status = 'expired', released_at = ?
		WHERE status = 'active' AND owner_instance = ?`,
		encodeTime(now.UTC()), owner)
	if err != nil {
		return 0, 0, err
	}
	if concurrency, err = res.RowsAffected(); err != nil {
		return 0, 0, err
	}
	return quota, concurrency, tx.Commit()
}
