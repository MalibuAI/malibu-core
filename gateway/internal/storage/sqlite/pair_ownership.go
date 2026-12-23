package sqlite

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"time"
)

// Reservation owners of an automatic pair. The two gateways of a pair have
// their own databases, and after a handoff the old one still finishes its
// answers on the new one's. Each therefore stamps a random name of its own,
// so that a start of the new primary does not release what the old one still
// serves. The names share no value with the blue/green instances.

// PairOwnerPrefix starts every owner name of a pair.
const PairOwnerPrefix = "pair-"

var pairOwnerPattern = regexp.MustCompile(`^` + PairOwnerPrefix + `[0-9a-f]{16}$`)

// ValidPairOwner reports whether name is an owner name of a pair.
func ValidPairOwner(name string) bool { return pairOwnerPattern.MatchString(name) }

// NewPairOwner returns a new random owner name.
func NewPairOwner() (string, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return PairOwnerPrefix + hex.EncodeToString(b[:]), nil
}

// SetPairOwner sets the owner stamped on reservations this store admits. Like
// SetOwnerInstance, it must be called before the store serves any request.
func (s *Store) SetPairOwner(name string) error {
	if !ValidPairOwner(name) {
		return fmt.Errorf("invalid pair owner %q", name)
	}
	s.ownerInstance = name
	return nil
}

// orphanOwners returns the two owners whose rows from before this start are
// orphans. In a pair, a row without an owner is from an older version, which
// hands over only once none of its answers runs.
func (s *Store) orphanOwners() (string, string) {
	if ValidPairOwner(s.ownerInstance) {
		return s.ownerInstance, ""
	}
	return s.ownerInstance, s.ownerInstance
}

// ReleasePairOwner releases the active reservations of the pair's other
// gateway, which has said that none of its answers runs any more.
func (s *Store) ReleasePairOwner(ctx context.Context, owner string, now time.Time) (quota, concurrency int64, err error) {
	if !ValidPairOwner(owner) {
		return 0, 0, fmt.Errorf("invalid pair owner %q", owner)
	}
	return s.releaseOwnerReservations(ctx, owner, now)
}

// ReleaseOtherPairOwners releases the active reservations of every other
// gateway of the pair. The caller knows that none of them runs an answer.
func (s *Store) ReleaseOtherPairOwners(ctx context.Context, now time.Time) (quota, concurrency int64, err error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT owner_instance FROM quota_reservations WHERE status = 'active' AND owner_instance <> ?
		UNION SELECT owner_instance FROM concurrency_reservations WHERE status = 'active' AND owner_instance <> ?`,
		s.ownerInstance, s.ownerInstance)
	if err != nil {
		return 0, 0, err
	}
	defer rows.Close()
	var owners []string
	for rows.Next() {
		var owner string
		if err := rows.Scan(&owner); err != nil {
			return 0, 0, err
		}
		if ValidPairOwner(owner) {
			owners = append(owners, owner)
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return 0, 0, err
	}
	for _, owner := range owners {
		q, c, err := s.ReleasePairOwner(ctx, owner, now)
		if err != nil {
			return quota, concurrency, err
		}
		quota, concurrency = quota+q, concurrency+c
	}
	return quota, concurrency, nil
}

var errWritesFrozen = errors.New("database writes are frozen for a handoff")

// FreezeWrites closes or opens this handle for writes, in SQLite itself, so
// that no code path can miss it. It returns once no write runs.
func (s *Store) FreezeWrites(ctx context.Context, frozen bool) error {
	if s.connector == nil {
		return errReadOnlyStore
	}
	conn, err := s.db.Conn(ctx) // the only one: no write runs from here
	if err != nil {
		return err
	}
	defer conn.Close()
	if frozen {
		// First, so that a replacement of this connection is closed too.
		s.connector.frozen.Store(true)
	}
	if _, err := conn.ExecContext(ctx, fmt.Sprintf("PRAGMA query_only = %t", frozen)); err != nil {
		s.connector.frozen.Store(false)
		discardConn(conn) // its state is unknown
		return err
	}
	if !frozen {
		s.connector.frozen.Store(false)
	}
	return nil
}
