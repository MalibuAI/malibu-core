package dbimport

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/augstar/macprovider-gateway/internal/storage/sqlite"
)

// Environment variables read by -import-db.
const (
	EnvURL         = "DB_IMPORT_URL"
	EnvKey         = "DB_IMPORT_KEY"
	EnvSHA256      = "DB_IMPORT_SHA256"
	EnvEventSocket = "DB_IMPORT_EVENT_SOCKET"
)

const (
	// MarkerName records a completed import next to gateway.db.
	MarkerName = ".db-import.json"
	// tempPrefix names this tool's own temp files (and their -wal/-shm).
	tempPrefix = ".gateway.db.import-"
	// freeSpaceSlack covers Migrate and the kill-switch write on top of the
	// plaintext itself (WAL growth, table rebuilds).
	freeSpaceSlack = 64 << 20
)

// Outcome is what -import-db decided.
type Outcome string

const (
	// OutcomeRestart: gateway.db exists and no import is configured.
	OutcomeRestart Outcome = "existing-database"
	// OutcomeFresh: no gateway.db and no import configured.
	OutcomeFresh Outcome = "fresh-start"
	// OutcomeAlreadyImported: gateway.db exists and its marker matches.
	OutcomeAlreadyImported Outcome = "already-imported"
	// OutcomeImported: this run imported the database.
	OutcomeImported Outcome = "imported"
)

// Env holds the raw import environment values.
type Env struct {
	URL         string
	Key         string
	SHA256      string
	EventSocket string
}

// EnvFrom reads the import environment through getenv.
func EnvFrom(getenv func(string) string) Env {
	return Env{
		URL:         strings.TrimSpace(getenv(EnvURL)),
		Key:         strings.TrimSpace(getenv(EnvKey)),
		SHA256:      strings.TrimSpace(getenv(EnvSHA256)),
		EventSocket: strings.TrimSpace(getenv(EnvEventSocket)),
	}
}

// Marker is the content of MarkerName: an informational copy of the import
// record that lives inside gateway.db. Nothing decides from it. It never
// holds the URL or the key.
type Marker sqlite.ImportRecord

// Options configures Import.
type Options struct {
	// DBPath is storage.db_path from the gateway config.
	DBPath             string
	Env                Env
	MaxCiphertextBytes int64
	Timeout            time.Duration
	Now                func() time.Time
	// Log receives progress lines (no secrets). nil discards.
	Log io.Writer

	// Test seams, unexported so no flag or env can reach them.
	downloader *downloader
	emitter    EventEmitter
	freeBytes  func(dir string) (uint64, error)
	bootID     BootIDFunc
}

type validEnv struct {
	url    string
	key    []byte
	sha    [sha256.Size]byte
	shaHex string
}

func (e Env) anySet() bool { return e.URL != "" || e.Key != "" || e.SHA256 != "" }
func (e Env) allSet() bool { return e.URL != "" && e.Key != "" && e.SHA256 != "" }

// validate never echoes a value: a malformed key or URL must not reach logs.
func (e Env) validate() (validEnv, error) {
	var out validEnv
	u, err := url.Parse(e.URL)
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return out, fmt.Errorf("%s must be an https URL", EnvURL)
	}
	out.url = e.URL
	key, err := base64.StdEncoding.DecodeString(e.Key)
	if err != nil || len(key) != KeySize {
		return out, fmt.Errorf("%s must be standard base64 of exactly %d bytes", EnvKey, KeySize)
	}
	out.key = key
	shaHex := strings.ToLower(e.SHA256)
	raw, err := hex.DecodeString(shaHex)
	if err != nil || len(raw) != sha256.Size {
		return out, fmt.Errorf("%s must be %d hex characters", EnvSHA256, 2*sha256.Size)
	}
	copy(out.sha[:], raw)
	out.shaHex = shaHex
	return out, nil
}

func (o *Options) logf(format string, args ...any) {
	if o.Log != nil {
		fmt.Fprintf(o.Log, "db-import: "+format+"\n", args...)
	}
}

// Import applies the decision rule:
//
//	(a) some but not all of URL/KEY/SHA set          -> error
//	    import env set but no event socket           -> error (measurement is required)
//	(b) gateway.db exists, no import env             -> OutcomeRestart
//	    gateway.db exists, import env, the DB's own import record has
//	    the pinned sha                               -> OutcomeAlreadyImported
//	    gateway.db exists, import env, otherwise     -> error (never import over a DB)
//	(c) no gateway.db, no import env                 -> OutcomeFresh
//	(d) no gateway.db, import env                    -> import into an "empty" dir
//
// Whenever gateway.db is absent, this tool's own leftovers (temp files and
// the informational marker) are removed first, whatever the env says: they
// describe no database. Identity comes only from the import record INSIDE
// gateway.db (sqlite.ReadImportRecord), never from the marker file.
//
// Re-measurement: RTMR3 starts empty on every boot. So on every run where
// gateway.db exists and carries an import record, the import event is
// emitted again with the recorded sha. No socket configured, an unreadable
// runtime kill switch, or a failed emission, fails the run (closed). A database without a record (a normal,
// non-import deploy) needs no socket, and nothing is emitted for it even
// when one is configured.
//
// Per-boot proof: after a successful emission (and, on later boots, the
// kill-switch check), the run writes BootProofName with the kernel boot id
// and the sha. The gateway refuses to start on an imported database without
// a proof for the current boot (CheckBootProof). Nothing is written for a
// database without an import record.
func Import(ctx context.Context, opts Options) (Outcome, error) {
	if strings.TrimSpace(opts.DBPath) == "" {
		return "", errors.New("storage.db_path is not set")
	}
	dbPath, err := filepath.Abs(opts.DBPath)
	if err != nil {
		return "", err
	}
	dir := filepath.Dir(dbPath)
	env := opts.Env
	if env.anySet() && !env.allSet() {
		return "", fmt.Errorf("partial import configuration: %s, %s and %s must be set together", EnvURL, EnvKey, EnvSHA256)
	}
	var cfg validEnv
	if env.allSet() {
		if cfg, err = env.validate(); err != nil {
			return "", err
		}
	}
	emitter := opts.emitter
	if emitter == nil && env.EventSocket != "" {
		emitter = NewDstackEmitter(env.EventSocket)
	}
	if env.allSet() && emitter == nil {
		return "", fmt.Errorf("%s must be set when an import is configured: the import must be measured", EnvEventSocket)
	}
	opts.emitter = emitter
	if opts.bootID == nil {
		opts.bootID = KernelBootID
	}

	exists, err := pathExists(dbPath)
	if err != nil {
		return "", err
	}
	if exists {
		if err := removeTempFiles(dir); err != nil {
			return "", err
		}
		// Always read the record: an imported database must be measured
		// on every boot, so it must never start silently without the
		// socket.
		record, found, err := sqlite.ReadImportRecord(ctx, dbPath)
		if err != nil {
			return "", fmt.Errorf("read import record: %w", err)
		}
		if env.allSet() && (!found || record.SHA256 != cfg.shaHex) {
			return "", errors.New("volume already has a database; refusing to import over it (it does not carry this import's sha256)")
		}
		if found && emitter == nil {
			return "", fmt.Errorf("imported database requires the measurement socket: set %s", EnvEventSocket)
		}
		// Belt and braces for the gateway's fail-closed rule: an imported
		// database whose kill switch cannot be read, is missing, or has an
		// unparseable updated_at does not boot. The values are not checked:
		// the operator may lift the lockdown through the admin path, which
		// writes a valid row.
		if found {
			ks, err := sqlite.ReadKillSwitch(ctx, dbPath)
			if err != nil {
				return "", fmt.Errorf("imported database: read runtime kill switch: %w", err)
			}
			if ks.UpdatedAt.IsZero() {
				return "", errors.New("imported database: read runtime kill switch: no stored kill switch with a valid updated_at")
			}
		}
		if found && emitter != nil {
			if err := emitImportEvent(ctx, emitter, record.SHA256); err != nil {
				return "", err
			}
			opts.logf("re-emitted runtime event %s for the installed import", ImportEventName)
			// Only after the kill-switch check and the emission.
			if err := writeBootProofNow(&opts, dir, record.SHA256); err != nil {
				return "", err
			}
		}
		if env.allSet() {
			return OutcomeAlreadyImported, nil
		}
		return OutcomeRestart, nil
	}

	if err := removeLeftovers(dir); err != nil {
		return "", err
	}
	if !env.allSet() {
		return OutcomeFresh, nil
	}
	if err := prepareEmptyDir(dir); err != nil {
		return "", err
	}
	if err := importInto(ctx, &opts, dir, dbPath, cfg); err != nil {
		return "", err
	}
	return OutcomeImported, nil
}

func emitImportEvent(ctx context.Context, emitter EventEmitter, shaHex string) error {
	raw, err := hex.DecodeString(shaHex)
	if err != nil || len(raw) != sha256.Size {
		return errors.New("import record holds a malformed sha256")
	}
	// Payload is the raw 32-byte digest; on the wire (and in the event
	// log) it appears as the 64-char hex sha256.
	return emitter.Emit(ctx, ImportEventName, raw)
}

func pathExists(path string) (bool, error) {
	_, err := os.Lstat(path)
	if err == nil {
		return true, nil
	}
	if os.IsNotExist(err) {
		return false, nil
	}
	return false, err
}

func isTempName(name string) bool { return strings.HasPrefix(name, tempPrefix) }

// removeLeftovers deletes this tool's temp files, the marker and the boot
// proof. Called only
// when gateway.db is absent, where neither describes a database. A missing
// directory has no leftovers.
func removeLeftovers(dir string) error {
	if ok, err := pathExists(dir); err != nil || !ok {
		return err
	}
	if err := removeTempFiles(dir); err != nil {
		return err
	}
	if err := os.Remove(filepath.Join(dir, MarkerName)); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("remove stale import marker: %w", err)
	}
	if err := os.Remove(filepath.Join(dir, BootProofName)); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("remove stale boot proof: %w", err)
	}
	return syncDir(dir)
}

// allowedInEmptyDir: a filesystem's lost+found directory (a fresh ext4
// volume has one) is not data.
func allowedInEmptyDir(e os.DirEntry) bool {
	return e.Name() == "lost+found" && e.IsDir()
}

// prepareEmptyDir creates dir if missing and refuses any entry other than
// lost+found. Leftovers were already removed by removeLeftovers.
func prepareEmptyDir(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create database directory: %w", err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return fmt.Errorf("read database directory: %w", err)
	}
	var foreign []string
	for _, e := range entries {
		if allowedInEmptyDir(e) {
			continue
		}
		foreign = append(foreign, e.Name())
	}
	if len(foreign) > 0 {
		return fmt.Errorf("database directory is not empty (%d unexpected entr%s, e.g. %q); refusing to import",
			len(foreign), map[bool]string{true: "y", false: "ies"}[len(foreign) == 1], foreign[0])
	}
	return probeHardLinks(dir)
}

// probeHardLinks proves dir supports link(2), which install relies on to
// never replace an existing gateway.db, before any download or event. The
// probe names use the temp prefix, so a crash mid-probe leaves only names
// the next run removes.
func probeHardLinks(dir string) error {
	suffix, err := randomSuffix()
	if err != nil {
		return err
	}
	probe := filepath.Join(dir, tempPrefix+"probe-"+suffix)
	linked := probe + "-link"
	f, err := os.OpenFile(probe, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("database directory is not writable: %w", err)
	}
	_ = f.Close()
	defer os.Remove(probe)
	if err := os.Link(probe, linked); err != nil {
		return linkError(err)
	}
	return os.Remove(linked)
}

// linkError explains a link(2) failure that means "this filesystem cannot
// hard-link".
func linkError(err error) error {
	for _, errno := range []syscall.Errno{syscall.EPERM, syscall.ENOTSUP, syscall.EOPNOTSUPP, syscall.EXDEV, syscall.EMLINK} {
		if errors.Is(err, errno) {
			return fmt.Errorf("the database volume does not support hard links (%v); the import installs gateway.db with link(2) so it can never replace an existing file, so the volume must support hard links", errno)
		}
	}
	return fmt.Errorf("hard-link probe failed: %w", err)
}

func removeTempFiles(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if !isTempName(e.Name()) {
			continue
		}
		if err := os.RemoveAll(filepath.Join(dir, e.Name())); err != nil {
			return fmt.Errorf("remove leftover temp file: %w", err)
		}
	}
	return nil
}

func randomSuffix() (string, error) {
	var b [8]byte
	if _, err := io.ReadFull(rand.Reader, b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

// importInto runs the import. Ordering and crash behaviour:
//
//  1. decrypt into <dir>/.gateway.db.import-<rand> (0600), fsync
//  2. env sha pin, immutable integrity / schema / in-flight checks
//  3. lockdown: kill switch, capacity tier 0, and the import record (the
//     sha, inside the database); checkpoint, close (no -wal/-shm), fsync
//  4. emit the dstack event
//  5. write + fsync the informational marker, fsync dir
//  6. install: re-check that no gateway.db/-wal/-shm exists, then
//     link(temp, gateway.db) — which fails if gateway.db appeared — unlink
//     temp, fsync dir
//
// Any crash before 6 leaves no gateway.db. Every run that finds no
// gateway.db removes the temp files and the marker first (whatever the env
// says), so the rerun starts over; a rerun after a crash past 4 emits a
// second, identical event, which a verifier accepts. A crash between link
// and unlink leaves gateway.db (complete, with its import record) plus a
// second name for it; the next run sees gateway.db, removes the temp name,
// and decides from the record. The event is emitted before install, so a
// failed emission never leaves an unmeasured gateway.db in place.
func importInto(ctx context.Context, opts *Options, dir, dbPath string, cfg validEnv) (retErr error) {
	suffix, err := randomSuffix()
	if err != nil {
		return err
	}
	tmpPath := filepath.Join(dir, tempPrefix+suffix)
	markerPath := filepath.Join(dir, MarkerName)
	markerWritten := false
	defer func() {
		if retErr == nil {
			return
		}
		for _, p := range []string{tmpPath, tmpPath + "-wal", tmpPath + "-shm", tmpPath + "-journal"} {
			_ = os.Remove(p)
		}
		if markerWritten {
			_ = os.Remove(markerPath)
		}
		_ = syncDir(dir)
	}()

	dl := opts.downloader
	if dl == nil {
		dl = newDownloader(opts.MaxCiphertextBytes, opts.Timeout)
	}
	freeBytes := opts.freeBytes
	if freeBytes == nil {
		freeBytes = freeDiskBytes
	}
	now := time.Now
	if opts.Now != nil {
		now = opts.Now
	}

	opts.logf("downloading from %s", RedactURL(cfg.url))
	body, cancel, err := dl.open(ctx, cfg.url)
	if err != nil {
		return err
	}
	defer cancel()
	defer body.Close()

	f, err := os.OpenFile(tmpPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("create temp database: %w", err)
	}
	header, err := Decrypt(f, body, cfg.key, DecryptOptions{OnHeader: func(h Header) error {
		// Bound the length before any arithmetic on it.
		if dl.maxBytes <= 0 || h.PlaintextBytes > uint64(dl.maxBytes) || CiphertextSize(h.PlaintextBytes) > uint64(dl.maxBytes) {
			return fmt.Errorf("header plaintext length %d exceeds the download cap", h.PlaintextBytes)
		}
		free, err := freeBytes(dir)
		if err != nil {
			return fmt.Errorf("check free disk space: %w", err)
		}
		need := h.PlaintextBytes + h.PlaintextBytes/10 + freeSpaceSlack
		if free < need {
			return fmt.Errorf("not enough free disk space: need %d bytes, have %d", need, free)
		}
		return nil
	}})
	if err != nil {
		_ = f.Close()
		return fmt.Errorf("decrypt: %w", err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	// The header sha was verified against the plaintext; the env sha is the
	// operator's pin and stops replay of an older ciphertext under its key.
	if header.SHA256 != cfg.sha {
		return errors.New("decrypted database sha256 does not match " + EnvSHA256)
	}
	opts.logf("decrypted and verified %d bytes", header.PlaintextBytes)

	report, err := sqlite.InspectImportSnapshot(ctx, tmpPath)
	if err != nil {
		return fmt.Errorf("inspect imported database: %w", err)
	}
	for _, side := range []string{"-wal", "-shm", "-journal"} {
		if ok, _ := pathExists(tmpPath + side); ok {
			return fmt.Errorf("read-only inspection created a %s file", side)
		}
	}
	opts.logf("schema version %d; stale_held=%d (terminal, not in flight)", report.SchemaVersion, report.StaleHeld)
	if report.InFlight() {
		return fmt.Errorf("database has in-flight state; refusing to import (active quota reservations=%d, active concurrency reservations=%d, active settlement holds=%d, unresolved settlement fallback candidates=%d, open wallet session reservations=%d, pending wallet session replays=%d)",
			report.ActiveQuotaReservations, report.ActiveConcurrencyReservations,
			report.ActiveSettlementHolds, report.UnresolvedFallbackCandidates,
			report.OpenWalletSessionReservations, report.PendingWalletSessionReplays)
	}

	importedAt := now().UTC()
	record := sqlite.ImportRecord{
		SHA256:         cfg.shaHex,
		SchemaVersion:  report.SchemaVersion,
		PlaintextBytes: header.PlaintextBytes,
		ImportedAt:     importedAt.Format(time.RFC3339),
	}
	record, err = sqlite.LockDownImportedDB(ctx, tmpPath, importedAt, record)
	if err != nil {
		return fmt.Errorf("staging lockdown: %w", err)
	}
	if err := syncFile(tmpPath); err != nil {
		return err
	}
	opts.logf("locked: all_public_api, demo_only, instant_signup_off; capacity tier %d (production %d)", record.CapacityTier, record.OriginalCapacityTier)

	if err := emitImportEvent(ctx, opts.emitter, cfg.shaHex); err != nil {
		return err
	}
	opts.logf("emitted runtime event %s", ImportEventName)

	markerWritten = true
	if err := writeMarker(markerPath, Marker(record)); err != nil {
		return err
	}
	if err := syncDir(dir); err != nil {
		return err
	}
	if err := install(tmpPath, dbPath); err != nil {
		return err
	}
	// Installed: the database and its marker stay even if the final
	// directory fsync or the boot proof fails.
	markerWritten = false
	if err := syncDir(dir); err != nil {
		return fmt.Errorf("fsync database directory after install: %w", err)
	}
	return writeBootProofNow(opts, dir, cfg.shaHex)
}

// writeBootProofNow records that the imported database with sha was
// measured on this boot. Callers run it only after a successful emission.
func writeBootProofNow(opts *Options, dir, sha string) error {
	id, err := opts.bootID()
	if err != nil {
		return err
	}
	if err := writeBootProof(dir, BootProof{BootID: id, SHA256: sha}); err != nil {
		return err
	}
	opts.logf("wrote %s for this boot", BootProofName)
	return nil
}

// install puts tmp at dbPath without ever replacing an existing file:
// link(2) fails with EEXIST if dbPath appeared meanwhile, where rename(2)
// would silently replace it. A gateway's -wal/-shm without a gateway.db is
// refused too: they would be replayed into the imported file.
func install(tmp, dbPath string) error {
	for _, p := range []string{dbPath, dbPath + "-wal", dbPath + "-shm", dbPath + "-journal"} {
		if ok, err := pathExists(p); err != nil {
			return err
		} else if ok {
			return fmt.Errorf("install refused: %s appeared during the import", filepath.Base(p))
		}
	}
	if err := os.Link(tmp, dbPath); err != nil {
		if errors.Is(err, os.ErrExist) {
			return errors.New("install refused: gateway.db appeared during the import")
		}
		return fmt.Errorf("install imported database: %w", err)
	}
	if err := os.Remove(tmp); err != nil {
		return fmt.Errorf("remove temp name after install: %w", err)
	}
	return nil
}

func writeMarker(path string, m Marker) error {
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return fmt.Errorf("write import marker: %w", err)
	}
	if _, err := f.Write(append(data, '\n')); err != nil {
		_ = f.Close()
		return fmt.Errorf("write import marker: %w", err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return fmt.Errorf("fsync import marker: %w", err)
	}
	return f.Close()
}

// ReadMarker parses an import marker.
func ReadMarker(path string) (Marker, error) { return readMarker(path) }

func readMarker(path string) (Marker, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Marker{}, err
	}
	var m Marker
	if err := json.Unmarshal(data, &m); err != nil {
		return Marker{}, err
	}
	return m, nil
}

func syncFile(path string) error {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

func freeDiskBytes(dir string) (uint64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return 0, err
	}
	return uint64(st.Bavail) * uint64(st.Bsize), nil //nolint:unconvert // field types differ by OS
}
