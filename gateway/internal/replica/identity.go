package replica

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"syscall"
)

// IdentitySuffix names the file next to a primary's database that holds the
// database's replication identity: a random ID, a generation the primary
// bumps every time it starts serving, and the epoch of that start. The epoch
// is also written into the database header (PRAGMA application_id), which
// ties the file to the database: when the two disagree (the database was
// replaced, reset, imported or restored without the file), the primary makes
// a new ID, and every standby refuses it. A promotion (a later phase) must
// write this file from the copy's marker, with a higher generation.
const IdentitySuffix = ".replica-source"

// ErrSourceChanged means the source serves a database with another identity
// than the one this copy follows (a new or replaced database on the primary,
// or a different primary). An operator must decide; the copy is untouched.
var ErrSourceChanged = errors.New("replica: source database identity differs from the one this copy follows; refusing to replace the copy")

// ErrSourceStale means the source's generation is older than one this copy
// has already followed (an old primary still running, or a primary restored
// from an older state). The pass is refused; the copy is untouched.
var ErrSourceStale = errors.New("replica: source generation is older than the copy's; refusing to go back")

// ErrBusy means another pass already holds the copy's lock.
var ErrBusy = errors.New("replica: another pass is running on this copy")

// ErrRefused means this copy refused a source earlier (ErrSourceChanged or
// ErrSourceStale) and stays refused until an operator deletes the copy and
// its marker files to reseed it.
var ErrRefused = errors.New("replica: this copy refused its source earlier; an operator must reseed it")

// Identity is a database's replication identity.
type Identity struct {
	ID         [16]byte
	Generation uint64
	Epoch      uint32
}

// record is the identity file of a primary and the marker of a copy.
type record struct {
	Version    int    `json:"v"`
	ID         string `json:"id"`
	Generation uint64 `json:"generation"`
	Epoch      uint32 `json:"epoch"`
	// Copy only.
	Refused    string `json:"refused,omitempty"`
	VerifiedAt string `json:"verified_at,omitempty"`
}

func (i Identity) String() string {
	return fmt.Sprintf("%s/%d", hex.EncodeToString(i.ID[:])[:12], i.Generation)
}

func parseRecord(raw []byte) (record, Identity, bool, error) {
	var r record
	if err := json.Unmarshal(raw, &r); err != nil || r.Version != 1 {
		return r, Identity{}, false, errors.New("replica: unreadable identity record")
	}
	if r.ID == "" {
		return r, Identity{}, false, nil
	}
	b, err := hex.DecodeString(r.ID)
	if err != nil || len(b) != 16 || r.Generation == 0 || r.Epoch == 0 {
		return r, Identity{}, false, errors.New("replica: unreadable identity record")
	}
	var id Identity
	copy(id.ID[:], b)
	id.Generation, id.Epoch = r.Generation, r.Epoch
	return r, id, true, nil
}

func parseIdentity(raw []byte) (Identity, bool, error) {
	_, id, known, err := parseRecord(raw)
	return id, known, err
}

func encodeRecord(r record, id Identity, known bool) []byte {
	r.Version = 1
	r.ID, r.Generation, r.Epoch = "", 0, 0
	if known {
		r.ID, r.Generation, r.Epoch = hex.EncodeToString(id.ID[:]), id.Generation, id.Epoch
	}
	b, _ := json.Marshal(r)
	return append(b, '\n')
}

func encodeIdentity(id Identity, known bool) []byte { return encodeRecord(record{}, id, known) }

// writeFileAtomic replaces path with data: temp file, fsync, rename, fsync
// of the directory.
func writeFileAtomic(path string, data []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp) // a no-op once renamed
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	d, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

// StartGeneration loads the identity of the primary database at dbPath and
// starts a new generation: a new random epoch is written into the database
// header, then the file. renewed reports that a new ID was made because the
// file was missing or did not match the database. A primary calls it once
// per start, after the database exists and before serving any pass.
func StartGeneration(ctx context.Context, dbPath string) (id Identity, renewed bool, err error) {
	path := dbPath + IdentitySuffix
	// mode=rw: an identity is only made for a database that exists.
	// A longer busy timeout than a pass: the primary's own writer may hold
	// the database briefly at startup.
	db, err := sql.Open("sqlite", "file:"+dbPath+"?mode=rw&_pragma=busy_timeout%3D30000")
	if err != nil {
		return Identity{}, false, err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	var header int64
	if err := db.QueryRowContext(ctx, `PRAGMA application_id`).Scan(&header); err != nil {
		return Identity{}, false, fmt.Errorf("replica: read database epoch: %w", err)
	}
	raw, err := os.ReadFile(path)
	switch {
	case err == nil:
		var known bool
		if id, known, err = parseIdentity(raw); err != nil || !known {
			return Identity{}, false, fmt.Errorf("%s: unreadable identity record", path)
		}
		if uint32(header) != id.Epoch {
			renewed = true
		}
	case errors.Is(err, os.ErrNotExist):
		renewed = true
	default:
		return Identity{}, false, err
	}
	if renewed {
		if _, err := rand.Read(id.ID[:]); err != nil {
			return Identity{}, false, err
		}
	}
	for id.Epoch == 0 || id.Epoch == uint32(header) {
		var b [4]byte
		if _, err := rand.Read(b[:]); err != nil {
			return Identity{}, false, err
		}
		// application_id is a signed 32-bit header field; keep it positive.
		id.Epoch = binary.BigEndian.Uint32(b[:]) & 0x7fffffff
	}
	if id.Generation == math.MaxUint64 {
		return Identity{}, false, errors.New("replica: source generation overflow")
	}
	id.Generation++
	// Database first: if the file write then fails, the two disagree and
	// the next start makes a new ID (refused by standbys), never a reuse.
	if _, err := db.ExecContext(ctx, fmt.Sprintf(`PRAGMA application_id = %d`, id.Epoch)); err != nil {
		return Identity{}, false, fmt.Errorf("replica: write database epoch: %w", err)
	}
	if err := writeFileAtomic(path, encodeIdentity(id, true)); err != nil {
		return Identity{}, false, err
	}
	return id, renewed, nil
}

// lockCopy takes the exclusive lock of the copy at path, without waiting.
func lockCopy(path string) (func(), error) {
	lockPath := path + MarkerSuffix + ".lock"
	f, err := os.OpenFile(lockPath, os.O_RDWR|os.O_CREATE|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0o600)
	if err != nil {
		return nil, err
	}
	fi, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		_ = f.Close()
		return nil, fmt.Errorf("replica: lock file %s must be a regular file", lockPath)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, ErrBusy
		}
		return nil, err
	}
	return func() { _ = f.Close() }, nil
}
