package dbimport

// Per-boot proof (deploy/tee/DB-IMPORT.md, "Per-boot proof"). dstack keeps
// /var/lib/docker on the data disk, so after an unclean shutdown dockerd can
// restart the gateway before compose runs -import-db, and the import event
// would not be re-measured before the gateway serves. -import-db therefore
// writes BootProofName once it has measured the imported database on this
// boot, and the gateway refuses to start on an imported database without a
// proof for the current boot.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/augstar/macprovider-gateway/internal/storage/sqlite"
)

// BootProofName is written next to gateway.db.
const BootProofName = ".db-import-boot"

// bootIDPath is the kernel's per-boot random id.
const bootIDPath = "/proc/sys/kernel/random/boot_id"

// BootIDFunc returns the current kernel boot id.
type BootIDFunc func() (string, error)

// KernelBootID reads /proc/sys/kernel/random/boot_id.
func KernelBootID() (string, error) {
	b, err := os.ReadFile(bootIDPath)
	if err != nil {
		return "", fmt.Errorf("read kernel boot id: %w", err)
	}
	id := strings.TrimSpace(string(b))
	if id == "" {
		return "", errors.New("read kernel boot id: empty")
	}
	return id, nil
}

// BootProof is the content of BootProofName.
type BootProof struct {
	BootID string `json:"boot_id"`
	SHA256 string `json:"sha256"`
}

// writeBootProof writes the proof atomically: a temp file (with this tool's
// temp prefix, so a crash leaves only a name the next run removes), fsync,
// rename, fsync the directory.
func writeBootProof(dir string, proof BootProof) error {
	data, err := json.Marshal(proof)
	if err != nil {
		return err
	}
	suffix, err := randomSuffix()
	if err != nil {
		return err
	}
	tmp := filepath.Join(dir, tempPrefix+"boot-"+suffix)
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("write boot proof: %w", err)
	}
	if _, err := f.Write(append(data, '\n')); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return fmt.Errorf("write boot proof: %w", err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return fmt.Errorf("fsync boot proof: %w", err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, filepath.Join(dir, BootProofName)); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("install boot proof: %w", err)
	}
	return syncDir(dir)
}

// ImportRecordReader is the store view CheckBootProof needs.
type ImportRecordReader interface {
	ImportRecord(ctx context.Context) (sqlite.ImportRecord, bool, error)
}

// ErrBootUnproven is wrapped when an imported database has no valid proof
// for this boot (missing, stale, mismatched, or the boot id is unreadable).
var ErrBootUnproven = errors.New("imported database not measured on this boot (run -import-db first)")

// ErrImportUndetermined is wrapped when the import record lookup fails, so
// the gate cannot tell whether the database was imported. It fails closed
// on any database, including one that was never imported.
var ErrImportUndetermined = errors.New("cannot determine whether the database was imported")

// CheckBootProof is the gateway's startup gate. A database without the
// import record needs nothing. A database with the record, or one whose
// record lookup fails, needs BootProofName next to dbPath with the current
// boot id and the record's sha256. A failed lookup returns
// ErrImportUndetermined; every other refusal ErrBootUnproven.
func CheckBootProof(ctx context.Context, store ImportRecordReader, dbPath string, bootID BootIDFunc) error {
	record, found, err := store.ImportRecord(ctx)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrImportUndetermined, err)
	}
	if !found {
		return nil
	}
	if bootID == nil {
		bootID = KernelBootID
	}
	current, err := bootID()
	if err != nil {
		return fmt.Errorf("%w: %v", ErrBootUnproven, err)
	}
	data, err := os.ReadFile(filepath.Join(filepath.Dir(dbPath), BootProofName))
	if err != nil {
		if os.IsNotExist(err) {
			return fmt.Errorf("%w: %s is missing", ErrBootUnproven, BootProofName)
		}
		return fmt.Errorf("%w: read %s: %v", ErrBootUnproven, BootProofName, err)
	}
	var proof BootProof
	if err := json.Unmarshal(data, &proof); err != nil {
		return fmt.Errorf("%w: decode %s: %v", ErrBootUnproven, BootProofName, err)
	}
	if proof.BootID != current {
		return fmt.Errorf("%w: %s is from another boot", ErrBootUnproven, BootProofName)
	}
	if record.SHA256 == "" || proof.SHA256 != record.SHA256 {
		return fmt.Errorf("%w: %s does not match the database's import sha256", ErrBootUnproven, BootProofName)
	}
	return nil
}
