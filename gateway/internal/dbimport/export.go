// Package dbimport implements the one-time encrypted gateway.db transfer into
// a TEE staging CVM: -export-db on the operator side, -import-db as a one-shot
// step inside the CVM before the gateway starts, and the read-only
// -journal-status pre-check. Runbook: deploy/tee/DB-IMPORT.md.
package dbimport

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"

	"github.com/augstar/macprovider-gateway/internal/storage/sqlite"
)

// ExportResult is what the operator needs to configure the import. Key is
// secret: it is printed once to stdout and never logged.
type ExportResult struct {
	Key            []byte
	SHA256         [sha256.Size]byte
	PlaintextBytes uint64
}

// Export snapshots src (never writing it), encrypts the snapshot under a
// fresh random key into out (which must not exist), and removes the
// plaintext snapshot on every return path. The plaintext lives in a 0700
// directory created inside tmpDir; "" means src's own directory, which is
// already as private as the database. A shared temp directory is refused
// (CheckExportTmpDir).
func Export(ctx context.Context, src, out, tmpDir string) (ExportResult, error) {
	if src == "" || out == "" {
		return ExportResult{}, errors.New("export: -export-db and -export-out are both required")
	}
	absSrc, err := filepath.Abs(src)
	if err != nil {
		return ExportResult{}, err
	}
	absOut, err := filepath.Abs(out)
	if err != nil {
		return ExportResult{}, err
	}
	if absSrc == absOut {
		return ExportResult{}, errors.New("export: output must differ from the source database")
	}
	if tmpDir == "" {
		tmpDir = filepath.Dir(absSrc)
	}
	if err := CheckExportTmpDir(tmpDir); err != nil {
		return ExportResult{}, err
	}
	if err := checkExportSpace(absSrc, tmpDir, absOut); err != nil {
		return ExportResult{}, err
	}
	work, err := os.MkdirTemp(tmpDir, "malibu-db-export-")
	if err != nil {
		return ExportResult{}, fmt.Errorf("export: temp dir: %w", err)
	}
	defer os.RemoveAll(work)
	if err := os.Chmod(work, 0o700); err != nil {
		return ExportResult{}, err
	}
	plainPath := filepath.Join(work, "gateway.db")
	if err := sqlite.SnapshotInto(ctx, absSrc, plainPath); err != nil {
		return ExportResult{}, fmt.Errorf("export: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return ExportResult{}, err
	}

	sum, size, err := hashFile(plainPath)
	if err != nil {
		return ExportResult{}, fmt.Errorf("export: hash snapshot: %w", err)
	}
	key := make([]byte, KeySize)
	if _, err := io.ReadFull(rand.Reader, key); err != nil {
		return ExportResult{}, fmt.Errorf("export: generate key: %w", err)
	}

	in, err := os.Open(plainPath)
	if err != nil {
		return ExportResult{}, err
	}
	defer in.Close()
	dst, err := os.OpenFile(absOut, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return ExportResult{}, fmt.Errorf("export: create output: %w", err)
	}
	ok := false
	defer func() {
		if !ok {
			_ = dst.Close()
			_ = os.Remove(absOut)
		}
	}()
	if err := Encrypt(dst, ctxReader{ctx: ctx, r: in}, key, size, sum); err != nil {
		return ExportResult{}, fmt.Errorf("export: encrypt: %w", err)
	}
	if err := dst.Sync(); err != nil {
		return ExportResult{}, err
	}
	if err := dst.Close(); err != nil {
		return ExportResult{}, err
	}
	ok = true
	return ExportResult{Key: key, SHA256: sum, PlaintextBytes: size}, nil
}

// PrintExport writes the operator-facing values. This is the only place the
// key is ever rendered.
func PrintExport(w io.Writer, res ExportResult, out string) {
	fmt.Fprintf(w, "# Encrypted gateway.db written to %s\n", out)
	fmt.Fprintln(w, "# Store these as the CVM's ENCRYPTED env values; the key is shown only once.")
	fmt.Fprintf(w, "DB_IMPORT_KEY=%s\n", base64.StdEncoding.EncodeToString(res.Key))
	fmt.Fprintf(w, "DB_IMPORT_SHA256=%s\n", hex.EncodeToString(res.SHA256[:]))
	fmt.Fprintf(w, "# plaintext_bytes=%d\n", res.PlaintextBytes)
}

func hashFile(path string) ([sha256.Size]byte, uint64, error) {
	var sum [sha256.Size]byte
	f, err := os.Open(path)
	if err != nil {
		return sum, 0, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return sum, 0, err
	}
	copy(sum[:], h.Sum(nil))
	return sum, uint64(n), nil
}

// ctxReader stops a long stream promptly on SIGINT/SIGTERM so the deferred
// cleanup of the plaintext runs.
type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

// sharedTmpDirs are the well-known world-shared temp directories.
var sharedTmpDirs = []string{"/tmp", "/var/tmp", "/dev/shm", "/private/tmp", "/private/var/tmp"}

// CheckExportTmpDir refuses a directory other users can write into (the
// plaintext snapshot would sit in a shared namespace): the system temp
// directory, the well-known shared ones, and any world-writable directory.
func CheckExportTmpDir(dir string) error {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return fmt.Errorf("export: temp dir: %w", err)
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return fmt.Errorf("export: temp dir: %w", err)
	}
	if !info.IsDir() {
		return errors.New("export: temp dir is not a directory")
	}
	candidates := append([]string{os.TempDir()}, sharedTmpDirs...)
	for _, c := range candidates {
		cr, err := filepath.EvalSymlinks(c)
		if err != nil {
			continue
		}
		if filepath.Clean(cr) == filepath.Clean(resolved) {
			return fmt.Errorf("export: refusing shared temp directory %s for the plaintext snapshot; use -export-tmp with a private directory", dir)
		}
	}
	if info.Mode().Perm()&0o022 != 0 {
		return fmt.Errorf("export: refusing group- or world-writable temp directory %s for the plaintext snapshot", dir)
	}
	if st, ok := info.Sys().(*syscall.Stat_t); ok && int(st.Uid) != os.Geteuid() {
		return fmt.Errorf("export: temp directory %s is not owned by the exporting user; use -export-tmp with a private directory you own", dir)
	}
	return nil
}

// exportFreeBytes and exportFSID probe the filesystems; tests replace them.
var (
	exportFreeBytes = freeDiskBytes
	exportFSID      = fsID
)

func fsID(dir string) (uint64, error) {
	info, err := os.Stat(dir)
	if err != nil {
		return 0, err
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, errors.New("no device id")
	}
	return uint64(st.Dev), nil //nolint:unconvert // field type differs by OS
}

// checkExportSpace requires room for the plaintext snapshot in tmpDir (at
// most the source plus its WAL; VACUUM INTO writes no more) and for the
// ciphertext next to out (the snapshot plus the AEAD header and per-chunk
// tags), each plus 10%. When both are on one filesystem, the sum is
// required there, since both exist at once.
func checkExportSpace(src, tmpDir, out string) error {
	info, err := os.Stat(src)
	if err != nil {
		return fmt.Errorf("export: source: %w", err)
	}
	snap := uint64(info.Size())
	if wal, err := os.Stat(src + "-wal"); err == nil {
		snap += uint64(wal.Size())
	}
	ct := CiphertextSize(snap)
	outDir := filepath.Dir(out)
	check := func(dir, what string, need uint64) error {
		need += need / 10
		free, err := exportFreeBytes(dir)
		if err != nil {
			return fmt.Errorf("export: check free disk space: %w", err)
		}
		if free < need {
			return fmt.Errorf("export: not enough free disk space for %s: need %d bytes, have %d", what, need, free)
		}
		return nil
	}
	tmpFS, err1 := exportFSID(tmpDir)
	outFS, err2 := exportFSID(outDir)
	if err1 != nil || err2 != nil || tmpFS == outFS {
		// Unknown counts as shared: the stricter check.
		return check(tmpDir, "the snapshot and the ciphertext", snap+ct)
	}
	if err := check(tmpDir, "the snapshot", snap); err != nil {
		return err
	}
	return check(outDir, "the ciphertext", ct)
}
