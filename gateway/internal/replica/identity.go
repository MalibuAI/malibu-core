package replica

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

// IdentitySuffix names the file next to a primary's database that holds the
// database's replication identity: a random ID, made once, and a generation
// the primary bumps every time it starts serving. A promotion (a later
// phase) must write it from the copy's marker, with a higher generation.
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

// Identity is a database's replication identity.
type Identity struct {
	ID         [16]byte
	Generation uint64
}

type identityFile struct {
	Version    int    `json:"v"`
	ID         string `json:"id"`
	Generation uint64 `json:"generation"`
}

func (i Identity) String() string {
	return fmt.Sprintf("%s/%d", hex.EncodeToString(i.ID[:])[:12], i.Generation)
}

func parseIdentity(raw []byte) (Identity, bool, error) {
	var f identityFile
	if err := json.Unmarshal(raw, &f); err != nil || f.Version != 1 {
		return Identity{}, false, errors.New("replica: unreadable identity record")
	}
	if f.ID == "" {
		return Identity{}, false, nil
	}
	b, err := hex.DecodeString(f.ID)
	if err != nil || len(b) != 16 {
		return Identity{}, false, errors.New("replica: unreadable identity record")
	}
	var id Identity
	copy(id.ID[:], b)
	id.Generation = f.Generation
	return id, true, nil
}

func encodeIdentity(id Identity, known bool) []byte {
	f := identityFile{Version: 1}
	if known {
		f.ID, f.Generation = hex.EncodeToString(id.ID[:]), id.Generation
	}
	b, _ := json.Marshal(f)
	return append(b, '\n')
}

// writeFileAtomic replaces path with data: temp file, fsync, rename, fsync
// of the directory.
func writeFileAtomic(path string, data []byte) error {
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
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

// StartGeneration loads the identity of the primary database at dbPath
// (making one on first use) and bumps its generation. A primary calls it
// once per start, before serving any pass.
func StartGeneration(dbPath string) (Identity, error) {
	path := dbPath + IdentitySuffix
	var id Identity
	raw, err := os.ReadFile(path)
	switch {
	case err == nil:
		var known bool
		if id, known, err = parseIdentity(raw); err != nil || !known {
			return Identity{}, fmt.Errorf("%s: unreadable identity record", path)
		}
	case errors.Is(err, os.ErrNotExist):
		if _, err := rand.Read(id.ID[:]); err != nil {
			return Identity{}, err
		}
	default:
		return Identity{}, err
	}
	id.Generation++
	if err := writeFileAtomic(path, encodeIdentity(id, true)); err != nil {
		return Identity{}, err
	}
	return id, nil
}

// lockCopy takes the exclusive lock of the copy at path, without waiting.
func lockCopy(path string) (func(), error) {
	f, err := os.OpenFile(path+MarkerSuffix+".lock", os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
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
