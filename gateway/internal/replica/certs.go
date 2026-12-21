package replica

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"
)

// C1 in-TEE ACME certificate replication (DESIGN.md D3).
//
// The primary is the sole ACME issuer and serves its Caddy storage subtree
// (<caddy-data>/caddy/certificates) over the mutual-TLS peer channel. The
// standby pulls and atomically installs those files into its own Caddy storage
// volume with owner-only permissions (0600 files, 0700 dirs) and prunes stale
// files not present in the verified bundle.
const (
	// CertsSubdir is the subtree inside XDG_DATA_HOME/caddy that holds ACME
	// certificates, private keys, and metadata JSON.
	CertsSubdir = "caddy/certificates"

	// MaxCertFileBytes bounds a single certificate, key, or metadata file.
	MaxCertFileBytes = 1 << 20
	// MaxCertBundleBytes bounds the total decoded content in one cert bundle.
	MaxCertBundleBytes = 8 << 20
	// MaxCertFiles bounds the number of files in one cert bundle.
	MaxCertFiles = 64
	// MaxCertPathLen bounds a single relative cert path.
	MaxCertPathLen = 256
	// MaxCertPathDepth bounds the number of slash-separated segments.
	MaxCertPathDepth = 6
	// maxCertWalkEntries bounds directory entries traversed in ReadCertBundle.
	maxCertWalkEntries = 512
)

// CertBundle is the JSON payload returned by GET /peer/v1/certs.
type CertBundle struct {
	Version int        `json:"v"`
	Files   []CertFile `json:"files"`
}

// CertFile is one file in a CertBundle.
type CertFile struct {
	Path       string `json:"path"`
	SHA256     string `json:"sha256"`
	ContentB64 string `json:"content_b64"`
}

// CertSyncStats reports the outcome of one certificate sync pass.
type CertSyncStats struct {
	Files    int
	Updated  int
	Pruned   int
	Duration time.Duration
	Verified bool
}

// ErrEmptyCerts means the source has no certificate files to serve yet.
var ErrEmptyCerts = errors.New("replica: no certificate files available yet")

// ErrCertsDisabled means the peer does not serve certificate replication.
var ErrCertsDisabled = errors.New("replica: certificate replication is disabled on the source")

// ValidateCertRelPath validates a relative POSIX path inside the Caddy data
// directory. Only clean paths under "caddy/certificates/" ending in .crt,
// .key, or .json are allowed.
func ValidateCertRelPath(p string) error {
	if p == "" || len(p) > MaxCertPathLen {
		return fmt.Errorf("replica: invalid cert path length")
	}
	if strings.ContainsAny(p, "\\\x00\r\n?#%") {
		return fmt.Errorf("replica: invalid character in cert path %q", p)
	}
	if strings.HasPrefix(p, "/") || strings.HasSuffix(p, "/") {
		return fmt.Errorf("replica: cert path %q must be relative and not end with /", p)
	}
	if path.Clean(p) != p {
		return fmt.Errorf("replica: cert path %q is not clean", p)
	}
	parts := strings.Split(p, "/")
	if len(parts) < 3 || len(parts) > MaxCertPathDepth {
		return fmt.Errorf("replica: cert path %q depth out of range", p)
	}
	if parts[0] != "caddy" || parts[1] != "certificates" {
		return fmt.Errorf("replica: cert path %q must be under %s/", p, CertsSubdir)
	}
	for _, seg := range parts {
		if seg == "" || seg == "." || seg == ".." {
			return fmt.Errorf("replica: cert path %q contains invalid segment", p)
		}
		for i := 0; i < len(seg); i++ {
			c := seg[i]
			ok := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') ||
				c == '.' || c == '_' || c == '-' || c == '@' || c == '+'
			if !ok {
				return fmt.Errorf("replica: cert path %q contains disallowed byte %q", p, c)
			}
		}
	}
	switch strings.ToLower(path.Ext(p)) {
	case ".crt", ".key", ".json":
	default:
		return fmt.Errorf("replica: cert path %q has disallowed extension", p)
	}
	return nil
}

// checkNoSymlinks checks root and every relative path component below it for symlinks.
func checkNoSymlinks(root string, rel string) error {
	fi, err := os.Lstat(root)
	if err != nil {
		return err
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("replica: symlink refused at %s", root)
	}
	if rel == "" {
		return nil
	}
	cur := root
	for _, seg := range strings.Split(rel, "/") {
		cur = filepath.Join(cur, seg)
		fi, err := os.Lstat(cur)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return err
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("replica: symlink refused at %s", cur)
		}
	}
	return nil
}

// openAndReadRegular opens path with O_NOFOLLOW|O_NONBLOCK, verifies it is a
// regular file, enforces maxBytes during the read, and optionally applies mode
// via f.Chmod on the verified descriptor.
func openAndReadRegular(filePath string, maxBytes int64, enforceMode os.FileMode) ([]byte, error) {
	flags := os.O_RDONLY | syscall.O_NOFOLLOW | syscall.O_NONBLOCK
	f, err := os.OpenFile(filePath, flags, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("replica: %s is not a regular file", filePath)
	}
	if info.Size() > maxBytes {
		return nil, fmt.Errorf("replica: cert file %s exceeds %d bytes", filepath.Base(filePath), maxBytes)
	}
	if enforceMode != 0 && info.Mode().Perm() != enforceMode {
		if err := f.Chmod(enforceMode); err != nil {
			return nil, fmt.Errorf("replica: chmod %s: %w", filepath.Base(filePath), err)
		}
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) > maxBytes {
		return nil, fmt.Errorf("replica: cert file %s exceeds %d bytes", filepath.Base(filePath), maxBytes)
	}
	return raw, nil
}

// ReadCertBundle reads the certificate files under <caddyDataDir>/caddy/certificates
// into a deterministic, SHA-256-tagged CertBundle. Symlinks, FIFOs, excessive
// directory depth/entries, and oversized files are refused.
func ReadCertBundle(caddyDataDir string) (CertBundle, error) {
	if strings.TrimSpace(caddyDataDir) == "" {
		return CertBundle{}, ErrEmptyCerts
	}
	cleanRoot := filepath.Clean(caddyDataDir)
	fi, err := os.Lstat(cleanRoot)
	if errors.Is(err, os.ErrNotExist) {
		return CertBundle{}, ErrEmptyCerts
	}
	if err != nil {
		return CertBundle{}, err
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
		return CertBundle{}, fmt.Errorf("replica: cert root %s must be a real directory", cleanRoot)
	}
	certsRoot := filepath.Join(cleanRoot, filepath.FromSlash(CertsSubdir))
	for _, rel := range []string{"caddy", CertsSubdir} {
		if err := checkNoSymlinks(cleanRoot, rel); err != nil {
			return CertBundle{}, err
		}
	}
	cfi, err := os.Lstat(certsRoot)
	if errors.Is(err, os.ErrNotExist) {
		return CertBundle{}, ErrEmptyCerts
	}
	if err != nil {
		return CertBundle{}, err
	}
	if cfi.Mode()&os.ModeSymlink != 0 || !cfi.IsDir() {
		return CertBundle{}, fmt.Errorf("replica: %s must be a real directory", certsRoot)
	}

	var files []CertFile
	var totalBytes int64
	visited := 0
	err = filepath.WalkDir(certsRoot, func(full string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		visited++
		if visited > maxCertWalkEntries {
			return fmt.Errorf("replica: cert directory exceeds %d entries", maxCertWalkEntries)
		}
		if d.Type()&os.ModeSymlink != 0 {
			return fmt.Errorf("replica: symlink refused at %s", full)
		}
		relFS, err := filepath.Rel(cleanRoot, full)
		if err != nil {
			return err
		}
		rel := filepath.ToSlash(relFS)
		if len(strings.Split(rel, "/")) > MaxCertPathDepth {
			return fmt.Errorf("replica: cert directory exceeds depth %d", MaxCertPathDepth)
		}
		if d.IsDir() {
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}
		if err := ValidateCertRelPath(rel); err != nil {
			// Ignore non-cert sidecar files that Caddy may drop in its dir.
			ext := strings.ToLower(path.Ext(rel))
			if ext != ".crt" && ext != ".key" && ext != ".json" {
				return nil
			}
			return err
		}
		if len(files) >= MaxCertFiles {
			return fmt.Errorf("replica: cert bundle exceeds %d files", MaxCertFiles)
		}
		raw, err := openAndReadRegular(full, MaxCertFileBytes, 0)
		if err != nil {
			return err
		}
		totalBytes += int64(len(raw))
		if totalBytes > MaxCertBundleBytes {
			return fmt.Errorf("replica: cert bundle exceeds %d bytes", MaxCertBundleBytes)
		}
		sum := sha256.Sum256(raw)
		files = append(files, CertFile{
			Path:       rel,
			SHA256:     hex.EncodeToString(sum[:]),
			ContentB64: base64.StdEncoding.EncodeToString(raw),
		})
		return nil
	})
	if err != nil {
		return CertBundle{}, err
	}
	if len(files) == 0 {
		return CertBundle{}, ErrEmptyCerts
	}
	sort.Slice(files, func(i, j int) bool { return files[i].Path < files[j].Path })
	return CertBundle{Version: ProtocolVersion, Files: files}, nil
}

// InstallCertBundle validates and atomically writes every file in bundle under
// caddyDataDir with 0700 directories and 0600 files, rejecting symlinks, path
// traversal, duplicate paths, size overruns, and hash mismatches, and prunes
// obsolete files under caddy/certificates/.
type decodedCertFile struct {
	rel  string
	data []byte
	sum  [sha256.Size]byte
}

func InstallCertBundle(caddyDataDir string, bundle CertBundle) (CertSyncStats, error) {
	start := time.Now()
	var st CertSyncStats
	if bundle.Version != ProtocolVersion {
		return st, fmt.Errorf("replica: unsupported cert bundle version %d", bundle.Version)
	}
	if len(bundle.Files) == 0 {
		return st, ErrEmptyCerts
	}
	if len(bundle.Files) > MaxCertFiles {
		return st, fmt.Errorf("replica: cert bundle exceeds %d files", MaxCertFiles)
	}
	cleanRoot := filepath.Clean(caddyDataDir)
	if !filepath.IsAbs(cleanRoot) {
		return st, fmt.Errorf("replica: cert root %q must be absolute", caddyDataDir)
	}
	if err := mkdirAllSecure(cleanRoot); err != nil {
		return st, err
	}
	if err := checkNoSymlinks(cleanRoot, ""); err != nil {
		return st, err
	}

	seen := make(map[string]struct{}, len(bundle.Files))
	decoded := make([]decodedCertFile, 0, len(bundle.Files))
	var totalBytes int64
	for _, f := range bundle.Files {
		if err := ValidateCertRelPath(f.Path); err != nil {
			return st, err
		}
		if _, dup := seen[f.Path]; dup {
			return st, fmt.Errorf("replica: duplicate cert path %q", f.Path)
		}
		seen[f.Path] = struct{}{}
		if len(f.ContentB64) > base64.StdEncoding.EncodedLen(MaxCertFileBytes) {
			return st, fmt.Errorf("replica: cert file %q exceeds %d bytes", f.Path, MaxCertFileBytes)
		}
		raw, err := base64.StdEncoding.DecodeString(f.ContentB64)
		if err != nil {
			return st, fmt.Errorf("replica: decode cert file %q: %w", f.Path, err)
		}
		if int64(len(raw)) > MaxCertFileBytes {
			return st, fmt.Errorf("replica: cert file %q exceeds %d bytes", f.Path, MaxCertFileBytes)
		}
		totalBytes += int64(len(raw))
		if totalBytes > MaxCertBundleBytes {
			return st, fmt.Errorf("replica: cert bundle exceeds %d bytes", MaxCertBundleBytes)
		}
		sum := sha256.Sum256(raw)
		wantSum, err := hex.DecodeString(strings.ToLower(strings.TrimSpace(f.SHA256)))
		if err != nil || len(wantSum) != sha256.Size || !bytes.Equal(wantSum, sum[:]) {
			return st, fmt.Errorf("replica: sha256 mismatch for cert file %q", f.Path)
		}
		if err := checkNoSymlinks(cleanRoot, f.Path); err != nil {
			return st, err
		}
		decoded = append(decoded, decodedCertFile{rel: f.Path, data: raw, sum: sum})
	}

	certsRoot := filepath.Join(cleanRoot, filepath.FromSlash(CertsSubdir))
	caddyDir := filepath.Dir(certsRoot)
	if err := mkdirAllSecureBelow(cleanRoot, caddyDir); err != nil {
		return st, err
	}
	unlock, err := lockCerts(caddyDir, filepath.Base(certsRoot))
	if err != nil {
		return st, err
	}
	defer unlock()
	if err := recoverCertsSwapDirs(caddyDir, certsRoot); err != nil {
		return st, err
	}

	// Fast path: if every bundle file already matches on disk with mode 0600,
	// directories have mode 0700, and no extra/obsolete files exist under
	// certsRoot, skip the swap.
	updated, pruned, needSwap, err := diffCertBundleOnDisk(cleanRoot, certsRoot, decoded, seen)
	if err != nil {
		return st, err
	}
	if !needSwap {
		st.Files = len(decoded)
		st.Verified = true
		st.Duration = time.Since(start)
		return st, nil
	}

	// Stage the complete new certificates tree into a sibling temp directory
	// under caddy/ (0700 dirs, 0600 files, fsynced & re-verified) and swap it
	// into place so a reader never observes a mismatched .crt/.key pair.
	nonce := make([]byte, 8)
	if _, err := rand.Read(nonce); err != nil {
		return st, fmt.Errorf("replica: generate cert staging nonce: %w", err)
	}
	tag := fmt.Sprintf("%019d-%s", time.Now().UTC().UnixNano(), hex.EncodeToString(nonce))
	stageDir := filepath.Join(caddyDir, filepath.Base(certsRoot)+".staging-"+tag)
	backupDir := filepath.Join(caddyDir, filepath.Base(certsRoot)+".prev-"+tag)
	if err := os.Mkdir(stageDir, 0o700); err != nil {
		return st, fmt.Errorf("replica: create cert staging dir: %w", err)
	}
	defer os.RemoveAll(stageDir)

	stageRelPrefix := CertsSubdir + "/"
	for _, df := range decoded {
		if !strings.HasPrefix(df.rel, stageRelPrefix) {
			return st, fmt.Errorf("replica: cert path %q outside %s", df.rel, CertsSubdir)
		}
		inner := strings.TrimPrefix(df.rel, stageRelPrefix)
		target := filepath.Join(stageDir, filepath.FromSlash(inner))
		if err := mkdirAllSecureBelow(stageDir, filepath.Dir(target)); err != nil {
			return st, err
		}
		if err := writeFileAtomicMode(target, df.data, 0o600); err != nil {
			return st, err
		}
	}
	// Re-verify every staged file on disk using O_NOFOLLOW|O_NONBLOCK before swap.
	for _, df := range decoded {
		inner := strings.TrimPrefix(df.rel, stageRelPrefix)
		target := filepath.Join(stageDir, filepath.FromSlash(inner))
		got, err := openAndReadRegular(target, MaxCertFileBytes, 0o600)
		if err != nil {
			return st, fmt.Errorf("replica: verify staged cert %q: %w", df.rel, err)
		}
		if sha256.Sum256(got) != df.sum {
			return st, fmt.Errorf("replica: staged cert %q failed sha256 verify", df.rel)
		}
	}
	// Fsync every directory under stageDir bottom-up so intermediate directory
	// entries survive power loss before the rename swap.
	if err := syncTreeDirsBottomUp(stageDir); err != nil {
		return st, err
	}

	hadExisting := false
	if fi, err := os.Lstat(certsRoot); err == nil {
		if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
			return st, fmt.Errorf("replica: %s must be a real directory", certsRoot)
		}
		hadExisting = true
	} else if !errors.Is(err, os.ErrNotExist) {
		return st, err
	}
	if hadExisting {
		if err := os.Rename(certsRoot, backupDir); err != nil {
			return st, fmt.Errorf("replica: move existing cert dir aside: %w", err)
		}
		if err := os.Rename(stageDir, certsRoot); err != nil {
			if rbErr := os.Rename(backupDir, certsRoot); rbErr != nil {
				return st, fmt.Errorf("replica: swap cert dir: %w (rollback failed: %v)", err, rbErr)
			}
			return st, fmt.Errorf("replica: swap cert dir: %w", err)
		}
		if err := syncDirNoFollow(caddyDir); err != nil {
			return st, err
		}
		if err := os.RemoveAll(backupDir); err != nil {
			return st, fmt.Errorf("replica: remove previous cert backup %s: %w", backupDir, err)
		}
	} else {
		if err := os.Rename(stageDir, certsRoot); err != nil {
			return st, fmt.Errorf("replica: install cert dir: %w", err)
		}
		if err := syncDirNoFollow(caddyDir); err != nil {
			return st, err
		}
	}

	st.Updated = updated
	st.Pruned = pruned
	st.Files = len(decoded)
	st.Verified = true
	st.Duration = time.Since(start)
	return st, nil
}

// RecoverCertsSwap acquires the certs directory lock and recovers any
// interrupted staging/backup swap directories under caddyDataDir. Safe to call
// when the certs directory does not exist yet.
func RecoverCertsSwap(caddyDataDir string) error {
	if strings.TrimSpace(caddyDataDir) == "" {
		return nil
	}
	cleanRoot := filepath.Clean(caddyDataDir)
	if !filepath.IsAbs(cleanRoot) {
		return fmt.Errorf("replica: cert root %q must be absolute", caddyDataDir)
	}
	if err := checkNoSymlinks(cleanRoot, ""); err != nil {
		return err
	}
	certsRoot := filepath.Join(cleanRoot, filepath.FromSlash(CertsSubdir))
	caddyDir := filepath.Dir(certsRoot)
	if fi, err := os.Lstat(caddyDir); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	} else if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
		return fmt.Errorf("replica: %s must be a real directory", caddyDir)
	}
	unlock, err := lockCerts(caddyDir, filepath.Base(certsRoot))
	if err != nil {
		return err
	}
	defer unlock()
	return recoverCertsSwapDirs(caddyDir, certsRoot)
}

// CheckCertsSwapClean checks (without modifying any files) that caddyDataDir
// has no symlinked root/caddy directories or lock contention before promotion.
func CheckCertsSwapClean(caddyDataDir string) error {
	if strings.TrimSpace(caddyDataDir) == "" {
		return nil
	}
	cleanRoot := filepath.Clean(caddyDataDir)
	if !filepath.IsAbs(cleanRoot) {
		return fmt.Errorf("replica: cert root %q must be absolute", caddyDataDir)
	}
	if err := checkNoSymlinks(cleanRoot, ""); err != nil {
		return err
	}
	certsRoot := filepath.Join(cleanRoot, filepath.FromSlash(CertsSubdir))
	caddyDir := filepath.Dir(certsRoot)
	if fi, err := os.Lstat(caddyDir); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	} else if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
		return fmt.Errorf("replica: %s must be a real directory", caddyDir)
	}
	unlock, err := lockCerts(caddyDir, filepath.Base(certsRoot))
	if err != nil {
		return err
	}
	defer unlock()
	base := filepath.Base(certsRoot)
	entries, err := os.ReadDir(caddyDir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		name := e.Name()
		if !strings.HasPrefix(name, base+".staging-") && !strings.HasPrefix(name, base+".prev-") {
			continue
		}
		full := filepath.Join(caddyDir, name)
		fi, lerr := os.Lstat(full)
		if errors.Is(lerr, os.ErrNotExist) {
			continue
		}
		if lerr != nil {
			return lerr
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("replica: symlink refused at %s", full)
		}
		if strings.HasPrefix(name, base+".prev-") && !fi.IsDir() {
			return fmt.Errorf("replica: %s must be a real directory", full)
		}
	}
	return nil
}

func lockCerts(caddyDir, certsBase string) (func(), error) {
	lockPath := filepath.Join(caddyDir, certsBase+".lock")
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

// recoverCertsSwapDirs removes leftover staging directories and restores the
// newest backup directory if a prior swap crashed after moving certsRoot aside.
func recoverCertsSwapDirs(caddyDir, certsRoot string) error {
	base := filepath.Base(certsRoot)
	entries, err := os.ReadDir(caddyDir)
	if err != nil {
		return err
	}
	_, rootErr := os.Lstat(certsRoot)
	rootMissing := errors.Is(rootErr, os.ErrNotExist)
	if rootErr != nil && !rootMissing {
		return rootErr
	}
	type prevEntry struct {
		path    string
		name    string
		modTime time.Time
	}
	var prevDirs []prevEntry
	for _, e := range entries {
		name := e.Name()
		full := filepath.Join(caddyDir, name)
		switch {
		case strings.HasPrefix(name, base+".staging-"):
			fi, lerr := os.Lstat(full)
			if errors.Is(lerr, os.ErrNotExist) {
				continue
			}
			if lerr != nil {
				return lerr
			}
			if fi.Mode()&os.ModeSymlink != 0 {
				return fmt.Errorf("replica: symlink refused at %s", full)
			}
			if err := os.RemoveAll(full); err != nil {
				return fmt.Errorf("replica: remove leftover cert staging %s: %w", full, err)
			}
		case strings.HasPrefix(name, base+".prev-"):
			fi, lerr := os.Lstat(full)
			if errors.Is(lerr, os.ErrNotExist) {
				continue
			}
			if lerr != nil {
				return lerr
			}
			if fi.Mode()&os.ModeSymlink != 0 {
				return fmt.Errorf("replica: symlink refused at %s", full)
			}
			if !fi.IsDir() {
				return fmt.Errorf("replica: %s must be a real directory", full)
			}
			prevDirs = append(prevDirs, prevEntry{path: full, name: name, modTime: fi.ModTime()})
		}
	}
	sort.Slice(prevDirs, func(i, j int) bool {
		if prevDirs[i].name != prevDirs[j].name {
			return prevDirs[i].name < prevDirs[j].name
		}
		return prevDirs[i].modTime.Before(prevDirs[j].modTime)
	})
	if rootMissing && len(prevDirs) > 0 {
		latest := prevDirs[len(prevDirs)-1].path
		if err := os.Rename(latest, certsRoot); err != nil {
			return fmt.Errorf("replica: recover previous cert dir: %w", err)
		}
		if err := syncDirNoFollow(caddyDir); err != nil {
			return err
		}
		for _, old := range prevDirs[:len(prevDirs)-1] {
			if err := os.RemoveAll(old.path); err != nil {
				return fmt.Errorf("replica: remove stale cert backup %s: %w", old.path, err)
			}
		}
	} else {
		for _, old := range prevDirs {
			if err := os.RemoveAll(old.path); err != nil {
				return fmt.Errorf("replica: remove stale cert backup %s: %w", old.path, err)
			}
		}
	}
	return nil
}

func diffCertBundleOnDisk(cleanRoot, certsRoot string, decoded []decodedCertFile, keep map[string]struct{}) (updated, pruned int, needSwap bool, err error) {
	for _, df := range decoded {
		target := filepath.Join(cleanRoot, filepath.FromSlash(df.rel))
		fi, lerr := os.Lstat(target)
		if errors.Is(lerr, os.ErrNotExist) {
			updated++
			needSwap = true
			continue
		}
		if lerr != nil {
			return 0, 0, false, lerr
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			return 0, 0, false, fmt.Errorf("replica: symlink refused at %s", target)
		}
		if !fi.Mode().IsRegular() || fi.Mode().Perm() != 0o600 {
			updated++
			needSwap = true
			continue
		}
		existing, rerr := openAndReadRegular(target, MaxCertFileBytes, 0)
		if errors.Is(rerr, syscall.ELOOP) {
			return 0, 0, false, fmt.Errorf("replica: symlink refused at %s", target)
		}
		if errors.Is(rerr, os.ErrNotExist) {
			updated++
			needSwap = true
			continue
		}
		if rerr != nil {
			return 0, 0, false, rerr
		}
		if sha256.Sum256(existing) != df.sum {
			updated++
			needSwap = true
		}
	}
	if fi, serr := os.Lstat(certsRoot); serr == nil {
		if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
			return 0, 0, false, fmt.Errorf("replica: %s must be a real directory", certsRoot)
		}
		visited := 0
		werr := filepath.WalkDir(certsRoot, func(full string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			visited++
			if visited > maxCertWalkEntries {
				return fmt.Errorf("replica: cert directory exceeds %d entries", maxCertWalkEntries)
			}
			info, lerr := os.Lstat(full)
			if lerr != nil {
				return lerr
			}
			if info.Mode()&os.ModeSymlink != 0 {
				return fmt.Errorf("replica: symlink refused at %s", full)
			}
			if info.IsDir() {
				if info.Mode().Perm() != 0o700 {
					needSwap = true
				}
				return nil
			}
			if !info.Mode().IsRegular() {
				pruned++
				needSwap = true
				return nil
			}
			relFS, rerr := filepath.Rel(cleanRoot, full)
			if rerr != nil {
				return rerr
			}
			rel := filepath.ToSlash(relFS)
			if _, ok := keep[rel]; !ok {
				pruned++
				needSwap = true
			}
			return nil
		})
		if werr != nil {
			return 0, 0, false, werr
		}
	} else if !errors.Is(serr, os.ErrNotExist) {
		return 0, 0, false, serr
	}
	return updated, pruned, needSwap, nil
}

func syncTreeDirsBottomUp(root string) error {
	var dirs []string
	err := filepath.WalkDir(root, func(full string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			dirs = append(dirs, full)
		}
		return nil
	})
	if err != nil {
		return err
	}
	for i := len(dirs) - 1; i >= 0; i-- {
		if err := syncDirNoFollow(dirs[i]); err != nil {
			return err
		}
	}
	return nil
}

func syncDirNoFollow(dir string) error {
	d, err := os.OpenFile(dir, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_DIRECTORY, 0)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

func mkdirAllSecure(dir string) error {
	if fi, err := os.Lstat(dir); err == nil {
		if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
			return fmt.Errorf("replica: %s must be a real directory", dir)
		}
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return os.MkdirAll(dir, 0o700)
}

func mkdirAllSecureBelow(root, target string) error {
	rel, err := filepath.Rel(root, target)
	if err != nil || strings.HasPrefix(rel, "..") {
		return fmt.Errorf("replica: target %s escapes root %s", target, root)
	}
	cur := root
	for _, seg := range strings.Split(filepath.ToSlash(rel), "/") {
		if seg == "" || seg == "." {
			continue
		}
		cur = filepath.Join(cur, seg)
		if fi, err := os.Lstat(cur); err == nil {
			if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
				return fmt.Errorf("replica: %s must be a real directory", cur)
			}
			if fi.Mode().Perm() != 0o700 {
				if err := os.Chmod(cur, 0o700); err != nil {
					return err
				}
			}
		} else if errors.Is(err, os.ErrNotExist) {
			if err := os.Mkdir(cur, 0o700); err != nil {
				return err
			}
		} else {
			return err
		}
	}
	return nil
}

func writeFileAtomicMode(path string, data []byte, mode os.FileMode) error {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if err := f.Chmod(mode); err != nil {
		_ = f.Close()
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
	return syncDirNoFollow(dir)
}

// SyncCertsOnce fetches GET /peer/v1/certs from baseURL and installs the bundle
// into caddyDataDir.
func SyncCertsOnce(ctx context.Context, client *http.Client, baseURL, caddyDataDir string) (CertSyncStats, error) {
	var st CertSyncStats
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(baseURL, "/")+"/peer/v1/certs", nil)
	if err != nil {
		return st, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return st, fmt.Errorf("replica: fetch certs: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return st, ErrCertsDisabled
	}
	if resp.StatusCode == http.StatusServiceUnavailable {
		reason := resp.Header.Get(StatusHeader)
		if reason == "empty" {
			return st, ErrEmptyCerts
		}
		if reason == "busy" {
			return st, ErrSourceBusy
		}
	}
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return st, fmt.Errorf("replica: fetch certs: source answered %d: %s", resp.StatusCode, bytes.TrimSpace(msg))
	}
	// Base64 inflates size by 4/3 plus JSON envelope overhead.
	maxBody := int64(MaxCertBundleBytes)*4/3 + 1<<20
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil {
		return st, fmt.Errorf("replica: read certs: %w", err)
	}
	if int64(len(raw)) > maxBody {
		return st, fmt.Errorf("replica: cert bundle response exceeds %d bytes", maxBody)
	}
	var bundle CertBundle
	dec := json.NewDecoder(bytes.NewReader(raw))
	if err := dec.Decode(&bundle); err != nil {
		return st, fmt.Errorf("replica: decode cert bundle: %w", err)
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return st, errors.New("replica: cert bundle response has trailing data")
	}
	return InstallCertBundle(caddyDataDir, bundle)
}
