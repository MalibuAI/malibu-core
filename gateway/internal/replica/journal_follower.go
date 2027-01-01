package replica

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/augstar/macprovider-gateway/internal/instance"
	"github.com/augstar/macprovider-gateway/internal/settlement/journal"
)

// A standby's mirror of the primary's settlement journal.
//
// The mirror lives in JournalMirrorDir(main database path): a directory of
// the primary's segment files, byte for byte up to what the primary served,
// plus source.json and the lock file. It is never opened with journal.Open
// (Open creates and chmods segments and probes for writability); the
// follower writes raw files and the status reads it with journal.ScanDir.
//
// Rules (a primary serves only fsynced bytes ending in a complete record):
//   - The resume offset of a segment is its local size. A chunk is written
//     only when X-Journal-Start equals that size and the body matches
//     X-Journal-SHA256, then fsynced. A new segment is created O_EXCL and the
//     directory fsynced.
//   - At start and after a write error every segment is cut back to its last
//     '\n' (a crash mid-append leaves a partial record).
//   - Deletions are applied only at the end of a pass in which every listed
//     segment was copied up to its listed size, and only for segments absent
//     from that listing. A chunk 404 never deletes: the primary's Prune carries
//     seals forward, fsyncs, then unlinks, so a listing without a segment was
//     taken after the carried records were durable in the active segment.
//   - The mirror never grows past Cap; past it the follower stops writing and
//     reports last_error=full.
//   - source.json names the primary database the mirror follows. See
//     checkSourceLocked for when the mirror is archived and started afresh. A
//     mirror directory is renamed, never deleted.

// JournalMirrorDirName is the mirror directory's name, beside the main
// database. It is not an instance journal directory: no instance sweep or
// adoption reads it.
const JournalMirrorDirName = "settlement-journal-replica"

// JournalMirrorSourceFile names the primary database the mirror follows
// (JournalMirrorSource).
const JournalMirrorSourceFile = "source.json"

// JournalMirrorCap is the default mirror cap: the primary journal's hard cap
// (512 MiB) plus 10 %.
const JournalMirrorCap int64 = 512<<20 + (512<<20)/10

// Follower cadences and limits.
const (
	// JournalVerifyInterval is how often segments are checked against the
	// primary's prefix hash.
	JournalVerifyInterval = 5 * time.Minute
	// journalReverifyAfter re-checks a segment whose size did not change.
	journalReverifyAfter = time.Hour
	// journalUnsealedInterval bounds how often the mirror is scanned for the
	// unsealed count (a full read of the mirror).
	journalUnsealedInterval = time.Minute
	// journalManifestInterval re-reads the primary's database identity.
	journalManifestInterval = 30 * time.Second
	// journalMaxListingBytes and journalMaxListedSegments bound a listing.
	journalMaxListingBytes   = 1 << 20
	journalMaxListedSegments = 4096
	// journalTempPrefix marks a segment being fetched again from offset 0.
	// It does not start with "effects-", so no scan reads it.
	journalTempPrefix = ".tmp-"
	// journalRefetchChunks bounds one segment re-fetch.
	journalRefetchChunks = 1024
)

// JournalMirrorDir returns the mirror directory for the main database at
// mainDBPath.
func JournalMirrorDir(mainDBPath string) string {
	return filepath.Join(filepath.Dir(mainDBPath), JournalMirrorDirName)
}

// Follower errors.
var (
	// ErrJournalFollowerClosed: Close was called; the mirror is no longer
	// written.
	ErrJournalFollowerClosed = errors.New("replica: journal follower stopped")
	// ErrJournalUnsupported: the primary does not serve its journal (no
	// journal_enabled in its manifest, or a plain 404).
	ErrJournalUnsupported = errors.New("replica: primary does not serve its settlement journal")
	// ErrJournalMirrorFull: copying more would pass the mirror cap.
	ErrJournalMirrorFull = errors.New("replica: journal mirror is full")
	// ErrJournalSourceStale: the primary's generation is older than one the
	// mirror already followed (an old primary still running).
	ErrJournalSourceStale = errors.New("replica: journal source generation is older than the mirror's")
)

// JournalMirrorSource is source.json.
type JournalMirrorSource struct {
	Version int `json:"v"`
	// DatabaseID is the primary main database's ID, as the ID part of its
	// generation in GET /peer/v1/databases.
	DatabaseID string `json:"database_id"`
	// Generation is the primary's generation when the mirror started;
	// LastGeneration the newest one it followed.
	Generation     uint64    `json:"generation"`
	LastGeneration uint64    `json:"last_generation"`
	CreatedAt      time.Time `json:"created_at"`
}

// ReadJournalMirrorSource reads dir's source.json; ok is false when it is
// missing.
func ReadJournalMirrorSource(dir string) (JournalMirrorSource, bool, error) {
	raw, err := openAndReadRegular(filepath.Join(dir, JournalMirrorSourceFile), 64<<10, 0o600)
	if errors.Is(err, os.ErrNotExist) {
		return JournalMirrorSource{}, false, nil
	}
	if err != nil {
		return JournalMirrorSource{}, false, err
	}
	var s JournalMirrorSource
	if err := json.Unmarshal(raw, &s); err != nil || s.Version != 1 || s.DatabaseID == "" {
		return JournalMirrorSource{}, false, fmt.Errorf("replica: unreadable %s", JournalMirrorSourceFile)
	}
	return s, true, nil
}

// JournalFollowerStatus is a snapshot of the follower.
type JournalFollowerStatus struct {
	// Supported: the primary serves its journal. False until it said so.
	Supported bool
	// SourceDatabase is source.json's database id.
	SourceDatabase string
	// Segments is the number of mirror segments.
	Segments int
	// LagBytes is what the primary served that the mirror does not have,
	// as of the last listing and chunk.
	LagBytes int64
	// CaughtUpAt is when the mirror last had every byte the primary served.
	CaughtUpAt time.Time
	// Verified: every mirror segment matched the primary's prefix hash in
	// the last complete round, at VerifiedAt.
	Verified   bool
	VerifiedAt time.Time
	// Unsealed is the mirror's unsealed effect count at UnsealedAt (zero
	// time: not scanned yet).
	Unsealed   int
	UnsealedAt time.Time
	// LastError is a short code, "" after a good pass.
	LastError string
	// Unreachable: the last request to the primary failed in transport.
	Unreachable bool
	// Stopped: Close was called.
	Stopped bool
	// VerifyFailures counts prefix hash mismatches; PullErrors failed
	// requests and writes by code.
	VerifyFailures uint64
	PullErrors     map[string]uint64
}

// JournalFollower mirrors the primary's settlement journal into Dir. Pass,
// FinalPull and Close may be called from different goroutines; they are
// serialized.
type JournalFollower struct {
	// Dir is the mirror directory (JournalMirrorDir).
	Dir string
	// BaseURL and Client reach the primary's peer listener.
	BaseURL string
	Client  *http.Client
	// Database is the manifest generations key of the main database.
	Database string
	// Cap bounds the mirror's bytes (0: JournalMirrorCap).
	Cap int64
	// Wait is a pass's long-poll budget on the newest segment (0:
	// JournalMaxWait; negative: none).
	Wait time.Duration
	// VerifyInterval (0: JournalVerifyInterval), UnsealedInterval (0:
	// one minute), ManifestInterval (0: 30 s).
	VerifyInterval   time.Duration
	UnsealedInterval time.Duration
	ManifestInterval time.Duration
	// Now overrides the clock (tests).
	Now func() time.Time

	mu         sync.Mutex
	opened     bool
	closed     bool
	lock       *instance.Lock
	src        JournalMirrorSource
	haveSrc    bool
	pendingGen uint64
	// local is every mirror segment and its size.
	local      map[string]int64
	needTrim   bool
	manifestAt time.Time
	// verified is the size at which each segment last matched, and when.
	verifiedSize map[string]int64
	verifiedAt   map[string]time.Time
	verifyRound  time.Time
	writes       uint64
	scannedAt    uint64

	stMu sync.Mutex
	st   JournalFollowerStatus
}

func (f *JournalFollower) now() time.Time {
	if f.Now != nil {
		return f.Now()
	}
	return time.Now()
}

func (f *JournalFollower) capBytes() int64 {
	if f.Cap > 0 {
		return f.Cap
	}
	return JournalMirrorCap
}

func durOr(d, def time.Duration) time.Duration {
	if d > 0 {
		return d
	}
	return def
}

// Status returns a snapshot.
func (f *JournalFollower) Status() JournalFollowerStatus {
	f.stMu.Lock()
	defer f.stMu.Unlock()
	st := f.st
	st.PullErrors = make(map[string]uint64, len(f.st.PullErrors))
	for k, v := range f.st.PullErrors {
		st.PullErrors[k] = v
	}
	return st
}

func (f *JournalFollower) setStatus(fn func(*JournalFollowerStatus)) {
	f.stMu.Lock()
	fn(&f.st)
	f.stMu.Unlock()
}

// pullError counts a failure and records it as the last error.
func (f *JournalFollower) pullError(code string) {
	f.setStatus(func(st *JournalFollowerStatus) {
		if st.PullErrors == nil {
			st.PullErrors = map[string]uint64{}
		}
		st.PullErrors[code]++
		st.LastError = code
		st.Unreachable = code == "unreachable"
	})
}

// Close stops the follower for good and releases the mirror lock. It waits
// for a running pass; cancel the pass's context first to stop it sooner.
func (f *JournalFollower) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return nil
	}
	f.closed = true
	f.setStatus(func(st *JournalFollowerStatus) { st.Stopped = true })
	if f.lock != nil {
		err := f.lock.Unlock()
		f.lock = nil
		return err
	}
	return nil
}

// JournalPassResult describes one pass.
type JournalPassResult struct {
	// Written is the number of bytes appended to the mirror.
	Written int64
	// CaughtUp: at the end of the pass the mirror had every byte served.
	CaughtUp bool
}

// Pass runs one pass: it reads the primary's identity when due, copies
// every listed segment up to its listed size, applies deletions, then
// long-polls the newest segment for up to Wait. Prefix checks and the
// unsealed scan run when due.
func (f *JournalFollower) Pass(ctx context.Context) (JournalPassResult, error) {
	return f.pass(ctx, true)
}

// FinalPull is a pass without the long-poll, prefix checks or scan: a
// promotion's last copy. Bound it with ctx.
func (f *JournalFollower) FinalPull(ctx context.Context) (JournalPassResult, error) {
	return f.pass(ctx, false)
}

func (f *JournalFollower) pass(ctx context.Context, full bool) (JournalPassResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var res JournalPassResult
	if f.closed {
		return res, ErrJournalFollowerClosed
	}
	if !f.opened {
		if err := f.openLocked(); err != nil {
			f.pullError("mirror")
			return res, err
		}
	}
	if f.needTrim {
		if err := f.trimAllLocked(); err != nil {
			f.pullError("write")
			return res, err
		}
	}
	checked := false
	if f.manifestAt.IsZero() || f.now().Sub(f.manifestAt) >= durOr(f.ManifestInterval, journalManifestInterval) {
		if err := f.checkManifestLocked(ctx); err != nil {
			return res, err
		}
		checked = true
	}
	listing, err := f.fetchListing(ctx)
	if err != nil {
		return res, err
	}
	listed := make(map[string]int64, len(listing))
	fresh := false
	for _, seg := range listing {
		listed[seg.Name] = seg.Size
		if _, ok := f.local[seg.Name]; !ok && seg.Size > 0 {
			fresh = true
		}
	}
	// Bytes for a segment name the mirror has never seen come from a
	// primary process that may have started since the last identity check:
	// check it before writing them.
	if fresh && !checked {
		if err := f.checkManifestLocked(ctx); err != nil {
			return res, err
		}
	}
	if err := f.settleGenerationLocked(listed); err != nil {
		f.pullError("mirror")
		return res, err
	}

	// The mirror after this pass is the listing: refuse to start copying
	// what would not fit.
	var projected int64
	for name, size := range f.local {
		if s, ok := listed[name]; ok && s > size {
			size = s
		}
		projected += size
	}
	for name, s := range listed {
		if _, ok := f.local[name]; !ok {
			projected += s
		}
	}
	if projected > f.capBytes() {
		f.pullError("full")
		f.setLag(listing, listed)
		return res, ErrJournalMirrorFull
	}

	complete := true
	// firstErr is returned when the pass could not copy everything.
	var firstErr error
	durable := make(map[string]int64, len(listing))
	for _, seg := range listing {
		if err := ctx.Err(); err != nil {
			return res, err
		}
		name, size := seg.Name, seg.Size
		durable[name] = size
		if l, ok := f.local[name]; ok && size < l {
			// The primary serves less than the mirror holds: the copies
			// differ. Fetch the segment again.
			if err := f.refetchLocked(ctx, name); err != nil {
				complete = false
				if isFatalPass(err) {
					return res, err
				}
				firstErr = cmpOr(firstErr, err)
				continue
			}
		}
		for f.local[name] < size {
			r, err := f.pullChunkLocked(ctx, name, f.local[name], 0)
			res.Written += r.written
			if r.durable > durable[name] {
				durable[name] = r.durable
			}
			if err != nil {
				complete = false
				firstErr = cmpOr(firstErr, err)
				if errors.Is(err, errJournalRange) {
					if rerr := f.refetchLocked(ctx, name); rerr != nil && isFatalPass(rerr) {
						return res, rerr
					}
					break
				}
				if isFatalPass(err) {
					f.setLag(listing, durable)
					return res, err
				}
				break
			}
			if r.written == 0 {
				complete = false
				break
			}
		}
		if f.local[name] < size {
			complete = false
		}
	}
	if complete {
		if err := f.applyDeletionsLocked(listed); err != nil {
			f.pullError("write")
			return res, err
		}
	}
	lag := f.setLag(listing, durable)

	if full && complete && len(listing) > 0 && f.Wait >= 0 {
		newest := listing[len(listing)-1].Name
		deadline := f.now().Add(durOr(f.Wait, JournalMaxWait))
		for {
			wait := deadline.Sub(f.now())
			if wait <= 0 || ctx.Err() != nil {
				break
			}
			r, err := f.pullChunkLocked(ctx, newest, f.local[newest], wait)
			res.Written += r.written
			if r.durable > durable[newest] {
				durable[newest] = r.durable
			}
			if err != nil {
				if isFatalPass(err) {
					f.setLag(listing, durable)
					return res, err
				}
				break
			}
		}
		lag = f.setLag(listing, durable)
	}
	res.CaughtUp = complete && lag == 0
	if res.CaughtUp {
		now := f.now()
		f.setStatus(func(st *JournalFollowerStatus) { st.CaughtUpAt = now })
	}
	if full {
		f.verifyLocked(ctx, listed)
		f.scanLocked()
	}
	if err := ctx.Err(); err != nil {
		return res, err
	}
	if !complete {
		if firstErr == nil {
			firstErr = fmt.Errorf("%w: a listed segment was not copied to its listed size", errJournalBadResponse)
		}
		return res, firstErr
	}
	f.setStatus(func(st *JournalFollowerStatus) {
		if st.LastError != "verify_mismatch" {
			st.LastError = ""
		}
		st.Unreachable = false
	})
	return res, nil
}

func cmpOr(a, b error) error {
	if a != nil {
		return a
	}
	return b
}

// isFatalPass reports errors that end the pass (the rest would fail too, or
// the pass was cancelled).
func isFatalPass(err error) bool {
	return errors.Is(err, ErrJournalMirrorFull) || errors.Is(err, errJournalWrite) ||
		errors.Is(err, errJournalUnreachable) || errors.Is(err, ErrJournalUnsupported) ||
		errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

// setLag records lag_bytes from the served ends the pass saw.
func (f *JournalFollower) setLag(listing []JournalSegment, served map[string]int64) int64 {
	var lag int64
	for _, seg := range listing {
		s := served[seg.Name]
		if s < seg.Size {
			s = seg.Size
		}
		if d := s - f.local[seg.Name]; d > 0 {
			lag += d
		}
	}
	n := len(f.local)
	f.setStatus(func(st *JournalFollowerStatus) {
		st.LagBytes = lag
		st.Segments = n
	})
	return lag
}

var (
	errJournalRange       = errors.New("replica: journal offset past the primary's served end")
	errJournalWrite       = errors.New("replica: journal mirror write failed")
	errJournalUnreachable = errors.New("replica: journal primary unreachable")
	errJournalBadResponse = errors.New("replica: bad journal response")
	errJournalGone        = errors.New("replica: journal segment gone on the primary")
	errJournalBusy        = errors.New("replica: journal primary busy")
)

// openLocked prepares the mirror directory: a real directory 0700, the
// lock, source.json, the segment sizes, and cuts torn tails.
func (f *JournalFollower) openLocked() error {
	if strings.TrimSpace(f.Dir) == "" {
		return errors.New("replica: journal mirror dir must be set")
	}
	if err := mkdirAllSecure(f.Dir); err != nil {
		return err
	}
	if err := os.Chmod(f.Dir, 0o700); err != nil {
		return err
	}
	lock, err := instance.TryLock(f.Dir)
	if err != nil {
		return fmt.Errorf("replica: journal mirror lock: %w", err)
	}
	src, ok, err := ReadJournalMirrorSource(f.Dir)
	if err != nil {
		_ = lock.Unlock()
		return err
	}
	local, err := readMirrorSegments(f.Dir)
	if err != nil {
		_ = lock.Unlock()
		return err
	}
	f.lock, f.src, f.haveSrc, f.local = lock, src, ok, local
	f.verifiedSize, f.verifiedAt = map[string]int64{}, map[string]time.Time{}
	f.opened = true
	if err := f.trimAllLocked(); err != nil {
		return err
	}
	f.setStatus(func(st *JournalFollowerStatus) {
		st.SourceDatabase = src.DatabaseID
		st.Segments = len(local)
	})
	return nil
}

// readMirrorSegments lists dir's segments and removes stale temp files.
// A segment name that is not a regular file stops the follower.
func readMirrorSegments(dir string) (map[string]int64, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	local := make(map[string]int64, len(entries))
	for _, e := range entries {
		name := e.Name()
		if strings.HasPrefix(name, journalTempPrefix) {
			if err := os.Remove(filepath.Join(dir, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
				return nil, err
			}
			continue
		}
		if !journal.ValidSegmentName(name) {
			continue
		}
		fi, err := os.Lstat(filepath.Join(dir, name))
		if err != nil {
			return nil, err
		}
		if !fi.Mode().IsRegular() {
			return nil, fmt.Errorf("replica: journal mirror segment %s is not a regular file", name)
		}
		local[name] = fi.Size()
	}
	return local, nil
}

// trimAllLocked cuts every segment back to its last '\n'.
func (f *JournalFollower) trimAllLocked() error {
	local, err := readMirrorSegments(f.Dir)
	if err != nil {
		return err
	}
	for name := range local {
		end, err := trimToLastNewline(filepath.Join(f.Dir, name))
		if err != nil {
			return fmt.Errorf("%w: trim %s: %w", errJournalWrite, name, err)
		}
		local[name] = end
	}
	f.local = local
	f.needTrim = false
	return nil
}

// trimToLastNewline truncates path just after its last '\n' (to 0 when it
// has none) and fsyncs when it cut anything. It returns the new size.
func trimToLastNewline(path string) (int64, error) {
	fd, err := os.OpenFile(path, os.O_RDWR|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return 0, err
	}
	defer fd.Close()
	fi, err := fd.Stat()
	if err != nil {
		return 0, err
	}
	if !fi.Mode().IsRegular() {
		return 0, fmt.Errorf("%s is not a regular file", path)
	}
	size := fi.Size()
	end, err := lastNewlineEnd(fd, size)
	if err != nil {
		return 0, err
	}
	if end == size {
		return size, nil
	}
	if err := fd.Truncate(end); err != nil {
		return 0, err
	}
	if err := fd.Sync(); err != nil {
		return 0, err
	}
	return end, nil
}

// lastNewlineEnd returns the offset just after the last '\n' in [0, size).
func lastNewlineEnd(r io.ReaderAt, size int64) (int64, error) {
	buf := make([]byte, 32<<10)
	for end := size; end > 0; {
		start := max(end-int64(len(buf)), 0)
		chunk := buf[:end-start]
		if _, err := r.ReadAt(chunk, start); err != nil && !errors.Is(err, io.EOF) {
			return 0, err
		}
		if i := bytes.LastIndexByte(chunk, '\n'); i >= 0 {
			return start + int64(i) + 1, nil
		}
		end = start
	}
	return 0, nil
}

// checkManifestLocked reads the primary's manifest: whether it serves its
// journal, and the identity of the database the mirror follows.
func (f *JournalFollower) checkManifestLocked(ctx context.Context) error {
	m, err := FetchDatabasesManifest(ctx, f.Client, f.BaseURL)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		f.pullError("unreachable")
		return fmt.Errorf("%w: %w", errJournalUnreachable, err)
	}
	if !m.JournalEnabled {
		f.markUnsupported()
		return ErrJournalUnsupported
	}
	id, gen, err := ParseGeneration(strings.TrimSpace(m.Generations[f.Database]))
	if err != nil {
		f.pullError("no_source_identity")
		return fmt.Errorf("%w: no identity for %q in the manifest", errJournalBadResponse, f.Database)
	}
	if err := f.checkSourceLocked(id, gen); err != nil {
		return err
	}
	f.manifestAt = f.now()
	f.setStatus(func(st *JournalFollowerStatus) { st.Supported = true })
	return nil
}

func (f *JournalFollower) markUnsupported() {
	f.setStatus(func(st *JournalFollowerStatus) {
		st.Supported = false
		st.LastError = "unsupported"
		st.Unreachable = false
	})
}

// checkSourceLocked compares the primary's main database identity with
// source.json.
//
//   - No source.json: an empty mirror starts following this database; a
//     mirror with segments but no source.json is of unknown origin and is
//     archived.
//   - Another database id (a new pair, a reseeded primary): the mirror is
//     archived (renamed settlement-journal-replica.<unix-ts>) and started
//     afresh.
//   - An older generation than the mirror followed: an old primary still
//     running. Nothing is written (ErrJournalSourceStale).
//   - A newer generation (a primary restart, or the other gateway after a
//     switch): settleGenerationLocked decides once the listing is read.
//
// A planned switch keeps the database id: the new primary is the former
// standby, promoted from a copy of the same database, with a newer
// generation. This gateway, the former primary, holds a mirror only if it
// was a standby before; that mirror is of the journal the other gateway
// wrote back then. When the new primary's listing shares no segment with it,
// the mirror is archived and started afresh (a role flip, or a primary whose
// old segments are all pruned since). When some segments are shared, the
// primary still serves them: the mirror goes on and the pass-end deletions
// make it equal to the listing, exactly as for a primary restart.
func (f *JournalFollower) checkSourceLocked(id string, gen uint64) error {
	switch {
	case !f.haveSrc:
		if len(f.local) > 0 {
			if err := f.rotateLocked("the mirror has no source record"); err != nil {
				return err
			}
		}
		return f.startSourceLocked(id, gen)
	case f.src.DatabaseID != id:
		if err := f.rotateLocked("the primary's database id changed"); err != nil {
			return err
		}
		return f.startSourceLocked(id, gen)
	case gen < f.src.LastGeneration:
		f.pullError("source_stale")
		return fmt.Errorf("%w: primary generation %d, mirror followed %d", ErrJournalSourceStale, gen, f.src.LastGeneration)
	case gen > f.src.LastGeneration:
		f.pendingGen = gen
	}
	return nil
}

// settleGenerationLocked finishes a generation change once the listing is
// known (see checkSourceLocked).
func (f *JournalFollower) settleGenerationLocked(listed map[string]int64) error {
	if f.pendingGen == 0 {
		return nil
	}
	gen := f.pendingGen
	f.pendingGen = 0
	overlap := false
	for name := range f.local {
		if _, ok := listed[name]; ok {
			overlap = true
			break
		}
	}
	if len(f.local) > 0 && !overlap {
		id := f.src.DatabaseID
		if err := f.rotateLocked("the primary's generation changed and it serves none of the mirror's segments"); err != nil {
			return err
		}
		return f.startSourceLocked(id, gen)
	}
	src := f.src
	src.LastGeneration = gen
	if err := writeFileAtomic(filepath.Join(f.Dir, JournalMirrorSourceFile), encodeJournalSource(src)); err != nil {
		return err
	}
	f.src = src
	return nil
}

func encodeJournalSource(s JournalMirrorSource) []byte {
	b, _ := json.Marshal(s)
	return append(b, '\n')
}

func (f *JournalFollower) startSourceLocked(id string, gen uint64) error {
	src := JournalMirrorSource{Version: 1, DatabaseID: id, Generation: gen, LastGeneration: gen, CreatedAt: f.now().UTC()}
	if err := writeFileAtomic(filepath.Join(f.Dir, JournalMirrorSourceFile), encodeJournalSource(src)); err != nil {
		return err
	}
	if err := os.Chmod(filepath.Join(f.Dir, JournalMirrorSourceFile), 0o600); err != nil {
		return err
	}
	f.src, f.haveSrc, f.pendingGen = src, true, 0
	f.setStatus(func(st *JournalFollowerStatus) { st.SourceDatabase = id })
	return nil
}

// rotateLocked renames the mirror directory to <dir>.<unix-ts> and starts
// an empty one, locked before the old lock is released.
func (f *JournalFollower) rotateLocked(reason string) error {
	base := f.Dir + "." + strconv.FormatInt(f.now().Unix(), 10)
	archive := base
	for i := 1; ; i++ {
		if _, err := os.Lstat(archive); errors.Is(err, os.ErrNotExist) {
			break
		} else if err != nil {
			return err
		}
		if i > 1000 {
			return fmt.Errorf("replica: no free archive name for %s", f.Dir)
		}
		archive = fmt.Sprintf("%s-%d", base, i)
	}
	if err := os.Rename(f.Dir, archive); err != nil {
		return fmt.Errorf("replica: archive journal mirror: %w", err)
	}
	if err := syncDirNoFollow(filepath.Dir(f.Dir)); err != nil {
		return err
	}
	if err := mkdirAllSecure(f.Dir); err != nil {
		return err
	}
	lock, err := instance.TryLock(f.Dir)
	if err != nil {
		return fmt.Errorf("replica: journal mirror lock: %w", err)
	}
	if f.lock != nil {
		_ = f.lock.Unlock()
	}
	slog.Warn("replication standby: journal mirror archived; starting a new one", "reason", reason, "archive", filepath.Base(archive))
	f.lock = lock
	f.local = map[string]int64{}
	f.verifiedSize, f.verifiedAt = map[string]int64{}, map[string]time.Time{}
	f.haveSrc, f.src = false, JournalMirrorSource{}
	f.writes++
	f.setStatus(func(st *JournalFollowerStatus) {
		st.SourceDatabase = ""
		st.Segments = 0
		st.Verified = false
		st.VerifiedAt = time.Time{}
	})
	return nil
}

func (f *JournalFollower) segmentURL(name string, q url.Values) string {
	return strings.TrimRight(f.BaseURL, "/") + JournalSegmentsPath + "/" + url.PathEscape(name) + "?" + q.Encode()
}

func (f *JournalFollower) get(ctx context.Context, u string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	resp, err := f.Client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		f.pullError("unreachable")
		return nil, fmt.Errorf("%w: %w", errJournalUnreachable, err)
	}
	return resp, nil
}

// fetchListing reads and checks the primary's segment listing. A listing
// with any bad entry is refused whole: nothing of it is copied or deleted.
func (f *JournalFollower) fetchListing(ctx context.Context) ([]JournalSegment, error) {
	resp, err := f.get(ctx, strings.TrimRight(f.BaseURL, "/")+JournalSegmentsPath)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusNotFound:
		f.markUnsupported()
		return nil, ErrJournalUnsupported
	case http.StatusServiceUnavailable:
		f.pullError("busy")
		return nil, errJournalBusy
	default:
		f.pullError("http_" + strconv.Itoa(resp.StatusCode))
		return nil, fmt.Errorf("%w: listing answered %d", errJournalBadResponse, resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, journalMaxListingBytes+1))
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		f.pullError("unreachable")
		return nil, fmt.Errorf("%w: %w", errJournalUnreachable, err)
	}
	var l JournalListing
	if len(raw) > journalMaxListingBytes || json.Unmarshal(raw, &l) != nil || len(l.Segments) > journalMaxListedSegments {
		f.pullError("bad_listing")
		return nil, fmt.Errorf("%w: unreadable listing", errJournalBadResponse)
	}
	seen := make(map[string]bool, len(l.Segments))
	for _, seg := range l.Segments {
		if !journal.ValidSegmentName(seg.Name) || seen[seg.Name] || seg.Size < 0 {
			f.pullError("bad_listing")
			return nil, fmt.Errorf("%w: listing entry %q refused", errJournalBadResponse, seg.Name)
		}
		seen[seg.Name] = true
	}
	return l.Segments, nil
}

type chunkResult struct {
	written int64
	durable int64
}

// pullChunkLocked asks for segment name from offset from (long-polling up
// to wait) and appends what it gets. Only whole records are written unless
// the chunk holds none (a record longer than a chunk).
func (f *JournalFollower) pullChunkLocked(ctx context.Context, name string, from int64, wait time.Duration) (chunkResult, error) {
	q := url.Values{}
	q.Set("from", strconv.FormatInt(from, 10))
	q.Set("max", strconv.FormatInt(JournalMaxChunk, 10))
	if wait > 0 {
		q.Set("wait", strconv.FormatInt(min(wait, JournalMaxWait).Milliseconds(), 10))
	}
	data, durable, err := f.fetchChunk(ctx, name, q, from)
	if err != nil {
		return chunkResult{}, err
	}
	res := chunkResult{durable: durable}
	if len(data) == 0 {
		return res, nil
	}
	if i := bytes.LastIndexByte(data, '\n'); i >= 0 {
		data = data[:i+1]
	}
	if f.totalLocked()+int64(len(data)) > f.capBytes() {
		f.pullError("full")
		return res, ErrJournalMirrorFull
	}
	if err := f.appendLocked(name, from, data); err != nil {
		f.needTrim = true
		f.pullError("write")
		return res, fmt.Errorf("%w: %s: %w", errJournalWrite, name, err)
	}
	res.written = int64(len(data))
	return res, nil
}

// fetchChunk GETs one chunk and checks it: the start the follower asked
// for, a length that matches the headers, at most JournalMaxChunk, and the
// SHA-256 header.
func (f *JournalFollower) fetchChunk(ctx context.Context, name string, q url.Values, from int64) ([]byte, int64, error) {
	resp, err := f.get(ctx, f.segmentURL(name, q))
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusNotFound:
		if resp.Header.Get(StatusHeader) == JournalSegmentGone {
			// Never a deletion: only a listing deletes.
			f.pullError("segment_gone")
			return nil, 0, errJournalGone
		}
		f.markUnsupported()
		return nil, 0, ErrJournalUnsupported
	case http.StatusRequestedRangeNotSatisfiable:
		f.pullError("range")
		return nil, 0, errJournalRange
	case http.StatusServiceUnavailable:
		f.pullError("busy")
		return nil, 0, errJournalBusy
	default:
		f.pullError("http_" + strconv.Itoa(resp.StatusCode))
		return nil, 0, fmt.Errorf("%w: chunk answered %d", errJournalBadResponse, resp.StatusCode)
	}
	start, err1 := strconv.ParseInt(resp.Header.Get(JournalStartHeader), 10, 64)
	end, err2 := strconv.ParseInt(resp.Header.Get(JournalEndHeader), 10, 64)
	durable, err3 := strconv.ParseInt(resp.Header.Get(JournalDurableHeader), 10, 64)
	sum, err4 := hex.DecodeString(resp.Header.Get(JournalSHA256Header))
	if err1 != nil || err2 != nil || err3 != nil || err4 != nil || len(sum) != sha256.Size ||
		start != from || end < start || end-start > JournalMaxChunk || durable < end {
		f.pullError("bad_response")
		return nil, 0, fmt.Errorf("%w: chunk headers refused", errJournalBadResponse)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, JournalMaxChunk+1))
	if err != nil {
		if ctx.Err() != nil {
			return nil, 0, ctx.Err()
		}
		f.pullError("unreachable")
		return nil, 0, fmt.Errorf("%w: %w", errJournalUnreachable, err)
	}
	got := sha256.Sum256(data)
	if int64(len(data)) != end-start || !bytes.Equal(got[:], sum) {
		f.pullError("sha_mismatch")
		return nil, 0, fmt.Errorf("%w: chunk length or SHA-256 differs", errJournalBadResponse)
	}
	return data, durable, nil
}

func (f *JournalFollower) totalLocked() int64 {
	var n int64
	for _, s := range f.local {
		n += s
	}
	return n
}

// appendLocked writes data at offset off of segment name, which must be
// the file's size, and fsyncs it. A new segment is created O_EXCL and the
// directory fsynced.
func (f *JournalFollower) appendLocked(name string, off int64, data []byte) error {
	if !journal.ValidSegmentName(name) {
		return fmt.Errorf("invalid segment name %q", name)
	}
	path := filepath.Join(f.Dir, name)
	_, known := f.local[name]
	var (
		fd      *os.File
		err     error
		created bool
	)
	if !known {
		if off != 0 {
			return fmt.Errorf("new segment %s must start at 0, not %d", name, off)
		}
		fd, err = os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0o600)
		created = err == nil
	} else {
		fd, err = os.OpenFile(path, os.O_WRONLY|syscall.O_NOFOLLOW, 0)
	}
	if err != nil {
		return err
	}
	fi, err := fd.Stat()
	if err == nil && (!fi.Mode().IsRegular() || fi.Size() != off) {
		err = fmt.Errorf("segment %s is %d bytes, expected %d", name, fi.Size(), off)
	}
	if err == nil {
		_, err = fd.WriteAt(data, off)
	}
	if err == nil {
		err = fd.Sync()
	}
	if cerr := fd.Close(); err == nil {
		err = cerr
	}
	if err == nil && created {
		err = syncDirNoFollow(f.Dir)
	}
	if err != nil {
		return err
	}
	f.local[name] = off + int64(len(data))
	f.writes++
	return nil
}

// refetchLocked fetches segment name again from offset 0 into a temp file
// and renames it over the mirror's copy.
func (f *JournalFollower) refetchLocked(ctx context.Context, name string) error {
	tmp := filepath.Join(f.Dir, journalTempPrefix+name)
	if err := os.Remove(tmp); err != nil && !errors.Is(err, os.ErrNotExist) {
		f.needTrim = true
		return fmt.Errorf("%w: %w", errJournalWrite, err)
	}
	fd, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		f.pullError("write")
		return fmt.Errorf("%w: %w", errJournalWrite, err)
	}
	ok := false
	defer func() {
		if !ok {
			_ = fd.Close()
			_ = os.Remove(tmp)
		}
	}()
	base := f.totalLocked() - f.local[name]
	var off int64
	for i := 0; ; i++ {
		if i >= journalRefetchChunks {
			f.pullError("bad_response")
			return fmt.Errorf("%w: re-fetch of %s did not end", errJournalBadResponse, name)
		}
		q := url.Values{}
		q.Set("from", strconv.FormatInt(off, 10))
		q.Set("max", strconv.FormatInt(JournalMaxChunk, 10))
		data, durable, err := f.fetchChunk(ctx, name, q, off)
		if err != nil {
			return err
		}
		if base+off+int64(len(data)) > f.capBytes() {
			f.pullError("full")
			return ErrJournalMirrorFull
		}
		if _, err := fd.Write(data); err != nil {
			f.pullError("write")
			return fmt.Errorf("%w: %w", errJournalWrite, err)
		}
		off += int64(len(data))
		if len(data) == 0 || off >= durable {
			break
		}
	}
	if _, err := trimFileToLastNewline(fd, off); err != nil {
		f.pullError("write")
		return fmt.Errorf("%w: %w", errJournalWrite, err)
	}
	size, err := fd.Seek(0, io.SeekEnd)
	if err == nil {
		err = fd.Sync()
	}
	if cerr := fd.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp, filepath.Join(f.Dir, name))
	}
	if err == nil {
		err = syncDirNoFollow(f.Dir)
	}
	if err != nil {
		f.needTrim = true
		f.pullError("write")
		return fmt.Errorf("%w: %w", errJournalWrite, err)
	}
	ok = true
	f.local[name] = size
	delete(f.verifiedSize, name)
	delete(f.verifiedAt, name)
	f.writes++
	slog.Warn("replication standby: journal mirror segment fetched again", "segment", name, "bytes", size)
	return nil
}

func trimFileToLastNewline(fd *os.File, size int64) (int64, error) {
	end, err := lastNewlineEnd(fd, size)
	if err != nil {
		return 0, err
	}
	if end != size {
		if err := fd.Truncate(end); err != nil {
			return 0, err
		}
	}
	return end, nil
}

// applyDeletionsLocked removes the mirror segments the listing does not
// have. Called only after every listed segment reached its listed size.
func (f *JournalFollower) applyDeletionsLocked(listed map[string]int64) error {
	var gone []string
	for name := range f.local {
		if _, ok := listed[name]; !ok {
			gone = append(gone, name)
		}
	}
	if len(gone) == 0 {
		return nil
	}
	sort.Strings(gone)
	for _, name := range gone {
		if !journal.ValidSegmentName(name) {
			continue
		}
		if err := os.Remove(filepath.Join(f.Dir, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		delete(f.local, name)
		delete(f.verifiedSize, name)
		delete(f.verifiedAt, name)
	}
	f.writes++
	return syncDirNoFollow(f.Dir)
}

// verifyLocked compares mirror segments with the primary's prefix hashes
// when due. A mismatch fetches the segment again.
func (f *JournalFollower) verifyLocked(ctx context.Context, listed map[string]int64) {
	now := f.now()
	if !f.verifyRound.IsZero() && now.Sub(f.verifyRound) < durOr(f.VerifyInterval, JournalVerifyInterval) {
		return
	}
	names := make([]string, 0, len(f.local))
	for name := range f.local {
		if _, ok := listed[name]; ok {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	allOK := true
	for _, name := range names {
		if ctx.Err() != nil {
			return
		}
		size := f.local[name]
		if size == 0 {
			continue
		}
		if vs, ok := f.verifiedSize[name]; ok && vs == size && now.Sub(f.verifiedAt[name]) < journalReverifyAfter {
			continue
		}
		match, err := f.verifySegmentLocked(ctx, name, size)
		switch {
		case err != nil && errors.Is(err, errJournalRange):
			match = false
		case err != nil:
			// Busy, gone or unreachable: try again at the next round.
			allOK = false
			continue
		}
		if match {
			f.verifiedSize[name], f.verifiedAt[name] = size, now
			continue
		}
		allOK = false
		f.setStatus(func(st *JournalFollowerStatus) {
			st.VerifyFailures++
			st.Verified = false
			st.LastError = "verify_mismatch"
		})
		slog.Error("replication standby: journal mirror segment differs from the primary; fetching it again", "segment", name, "bytes", size)
		_ = f.refetchLocked(ctx, name)
	}
	if ctx.Err() != nil {
		return
	}
	f.verifyRound = now
	if allOK {
		f.setStatus(func(st *JournalFollowerStatus) {
			st.Verified = true
			st.VerifiedAt = now
			if st.LastError == "verify_mismatch" {
				st.LastError = ""
			}
		})
	}
}

// verifySegmentLocked asks for the primary's hash of [0, size) of name and
// compares it with the mirror's.
func (f *JournalFollower) verifySegmentLocked(ctx context.Context, name string, size int64) (bool, error) {
	q := url.Values{}
	q.Set("verify_to", strconv.FormatInt(size, 10))
	resp, err := f.get(ctx, f.segmentURL(name, q))
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
	switch resp.StatusCode {
	case http.StatusNoContent:
	case http.StatusRequestedRangeNotSatisfiable:
		return false, errJournalRange
	case http.StatusNotFound:
		return false, errJournalGone
	case http.StatusServiceUnavailable:
		return false, errJournalBusy
	default:
		return false, fmt.Errorf("%w: verify answered %d", errJournalBadResponse, resp.StatusCode)
	}
	want, err := hex.DecodeString(resp.Header.Get(JournalSHA256Header))
	if err != nil || len(want) != sha256.Size || resp.Header.Get(JournalVerifyToHeader) != strconv.FormatInt(size, 10) {
		return false, fmt.Errorf("%w: verify headers refused", errJournalBadResponse)
	}
	got, err := prefixSHA256(filepath.Join(f.Dir, name), size)
	if err != nil {
		// The mirror's copy cannot be read as far as it should reach:
		// it differs.
		slog.Warn("replication standby: journal mirror segment unreadable for its prefix check", "segment", name, "error", err)
		return false, nil
	}
	return bytes.Equal(got[:], want), nil
}

func prefixSHA256(path string, n int64) ([32]byte, error) {
	fd, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return [32]byte{}, err
	}
	defer fd.Close()
	h := sha256.New()
	if _, err := io.CopyN(h, fd, n); err != nil {
		return [32]byte{}, err
	}
	var out [32]byte
	copy(out[:], h.Sum(nil))
	return out, nil
}

// scanLocked counts the mirror's unsealed effects when due and something
// changed: a read-only journal.ScanDir, never journal.Open.
func (f *JournalFollower) scanLocked() {
	st := f.Status()
	if !st.UnsealedAt.IsZero() && f.writes == f.scannedAt && f.now().Sub(st.UnsealedAt) < journalReverifyAfter {
		return
	}
	if !st.UnsealedAt.IsZero() && f.now().Sub(st.UnsealedAt) < durOr(f.UnsealedInterval, journalUnsealedInterval) {
		return
	}
	res, err := journal.ScanDir(f.Dir)
	if err != nil {
		slog.Warn("replication standby: journal mirror scan failed", "error", err)
		return
	}
	now := f.now()
	f.scannedAt = f.writes
	f.setStatus(func(st *JournalFollowerStatus) {
		st.Unsealed = len(res.Unsealed)
		st.UnsealedAt = now
	})
}

// IsJournalUnreachable reports whether err is a transport failure to the
// primary.
func IsJournalUnreachable(err error) bool {
	var ne net.Error
	return errors.Is(err, errJournalUnreachable) || errors.As(err, &ne)
}
