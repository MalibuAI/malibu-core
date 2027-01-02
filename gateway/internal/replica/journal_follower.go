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
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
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
//   - Only whole lines that decode as journal records are written.
//   - Deletions are applied only at the end of a pass in which every listed
//     segment was copied up to its listed size, and only for segments absent
//     from that listing. A chunk 404 never deletes: the primary's Prune carries
//     seals forward, fsyncs, then unlinks, so a listing without a segment was
//     taken after the carried records were durable in the active segment. A
//     segment about to go that still shows unresolved effects means the
//     primary lost records: the whole mirror is archived instead.
//   - The listed segments never grow past Cap; past it the follower stops
//     writing and reports last_error=full.
//   - Archiving is rate limited and bounded (rotateLocked).
//   - The journal follower and the database followers judge the source
//     separately: a database copy that stopped for an operator (say a
//     replaced primary database) does not stop the mirror, which archives
//     and follows the new database. Promotion refuses such a copy anyway.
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
	// journalRefetchEvery bounds how often one segment is fetched again.
	journalRefetchEvery = time.Minute
	// journalRotateEvery bounds how often the mirror is archived, and
	// JournalMaxArchives how many archives may exist: past either the
	// follower stops (rotate_wait, archive_limit) instead of archiving.
	// Archives are never deleted by the follower.
	journalRotateEvery = 10 * time.Minute
	JournalMaxArchives = 8
)

// journalDatabaseIDRe bounds the database id taken from the manifest.
var journalDatabaseIDRe = regexp.MustCompile(`^[0-9a-f]{1,64}$`)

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
	// Closed is set when this gateway was promoted with a final sync
	// (JournalClosedPlannedPromote): the primary was reachable and settles
	// its own effects, so the mirror holds nothing to keep. Seals the
	// primary never fsynced are missing from it and carried effects stay
	// unsealed in it on purpose; a later standby period therefore reuses
	// such a mirror (its old segments go at the end of a pass) instead of
	// archiving it. The waiver covers only ClosedSegments, the segments
	// the mirror held at the promotion; segments copied later are checked
	// as usual. Cleared once those segments are gone, and by a promote
	// without a final sync. Any other value is no mark.
	Closed         string   `json:"closed,omitempty"`
	ClosedSegments []string `json:"closed_segments,omitempty"`
	// DeleteBlocked: a pass-end deletion had to archive the mirror and
	// archiving was refused (rotate_wait, archive_limit). Until an archive
	// succeeds the follower writes nothing and retries the archive on each
	// pass. Kept here so a restart does not resume copying.
	DeleteBlocked bool `json:"delete_blocked,omitempty"`
}

// JournalClosedPlannedPromote is JournalMirrorSource.Closed after a promote
// with a final sync.
const JournalClosedPlannedPromote = "planned_promote"

// Adoption markers a promoted gateway writes in its mirror (cmd/gateway
// journal_adopt.go); foreign files to the follower.
const (
	JournalAdoptPendingFile = "adopt.pending"
	JournalAdoptBlockedFile = "adopt.blocked"
)

// JournalMirrorHeldDir is where the follower keeps a mirror that still
// carries an adoption marker (see JournalFollowerStatus.Held).
func JournalMirrorHeldDir(dir string) string { return filepath.Clean(dir) + ".held" }

// HasJournalAdoptMarker reports whether dir holds an adoption marker.
func HasJournalAdoptMarker(dir string) (bool, error) { return hasJournalAdoptMarker(dir) }

func hasJournalAdoptMarker(dir string) (bool, error) {
	for _, name := range []string{JournalAdoptPendingFile, JournalAdoptBlockedFile} {
		if _, err := os.Lstat(filepath.Join(dir, name)); err == nil {
			return true, nil
		} else if !errors.Is(err, os.ErrNotExist) {
			return false, err
		}
	}
	return false, nil
}

// CountJournalArchives counts the archives (<dir>.<unix-ts>[-N]) beside the
// mirror directory dir.
func CountJournalArchives(dir string) (int, error) { return countJournalArchives(dir) }

// ReadJournalMirrorSource reads dir's source.json; ok is false when it is
// missing.
func ReadJournalMirrorSource(dir string) (JournalMirrorSource, bool, error) {
	// 1 MiB: closed_segments can name every listed segment.
	raw, err := openAndReadRegular(filepath.Join(dir, JournalMirrorSourceFile), 1<<20, 0o600)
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
	// Archives counts the mirror's archives (<dir>.<unix-ts>[-N]); at
	// JournalMaxArchives the follower stops archiving and an operator must
	// remove settled ones.
	Archives int
	// Held: a mirror with an adoption marker is kept at JournalMirrorHeldDir
	// until an operator acts on a primary; HeldSourceDatabase is its source.
	Held               bool
	HeldSourceDatabase string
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
	// RotateEvery bounds how often the mirror is archived (0: ten
	// minutes).
	RotateEvery time.Duration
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
	// listed is the current pass's listing: the cap counts only these.
	listed map[string]int64
	// foreign: the mirror held a file the follower does not write (a later
	// binary's adoption state): it is archived, never resumed.
	foreign    bool
	lastRotate time.Time
	refetchAt  map[string]time.Time
	// mismatch holds segments whose prefix check failed and that were not
	// fetched again yet.
	mismatch map[string]bool
	scanning sync.Mutex
	// deleteBlocked is JournalMirrorSource.DeleteBlocked.
	deleteBlocked bool
	// heldAt is the listing when a pass-end deletion was held (see
	// applyDeletionsLocked); nil when none is held.
	heldAt map[string]int64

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
// long-polls the newest segment for up to Wait. Prefix checks run when due.
// The unsealed count is ScanUnsealed's, outside the pass.
func (f *JournalFollower) Pass(ctx context.Context) (JournalPassResult, error) {
	return f.pass(ctx, true)
}

// FinalPull is a pass without the long-poll or prefix checks: a promotion's
// last copy. Bound it with ctx.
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
	f.listed = listed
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
		checked = true
	}
	if err := f.settleGenerationLocked(listed); err != nil {
		return res, err
	}
	if f.deleteBlocked {
		// Nothing is written until the mirror is archived. A promote's
		// final pull keeps the frozen mirror whole.
		if !full {
			return res, errJournalRotateWait
		}
		if err := f.archiveAndRestartLocked("a pass-end deletion was blocked"); err != nil {
			return res, err
		}
	}

	// The mirror after this pass is the listing: refuse to start copying
	// what would not fit. Segments the listing no longer has are left out:
	// they are deleted at the end of the pass, so a mirror holding them can
	// always catch up (the disk then holds at most them plus the cap).
	var projected int64
	for name, s := range listed {
		// Bounded per entry, so a hostile size cannot wrap the sum.
		projected += min(max(s, f.local[name]), f.capBytes()+1)
		if projected > f.capBytes() {
			break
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
	if complete && full && !checked && f.hasDeletions(listed) {
		// Deletions only against a primary whose identity was checked in
		// this pass: a restarted or reseeded primary with an empty listing
		// must archive the mirror, not empty it.
		if err := f.checkManifestLocked(ctx); err != nil {
			return res, err
		}
		if err := f.settleGenerationLocked(listed); err != nil {
			return res, err
		}
	}
	if complete && full {
		// FinalPull only copies: the deletions (and their read of the whole
		// mirror) wait for a later pass, so a promote is not slowed.
		if err := f.applyDeletionsLocked(listed); err != nil {
			if !errors.Is(err, errJournalRotateWait) && !errors.Is(err, errJournalArchives) {
				f.pullError("write")
			}
			return res, err
		}
		if err := f.clearClosedLocked(); err != nil {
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
			asked := f.now()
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
			if r.written == 0 && f.now().Sub(asked) < wait/2 {
				// An empty answer well before the wait: the primary does not
				// long-poll. Do not spin.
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
	if full && ctx.Err() == nil {
		f.verifyLocked(ctx, listed)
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
	mismatch := len(f.mismatch) > 0
	f.setStatus(func(st *JournalFollowerStatus) {
		st.LastError = ""
		if mismatch {
			st.LastError = "verify_mismatch"
		}
		st.Unreachable = false
	})
	return res, nil
}

// hasDeletions reports whether the mirror holds a segment the listing does
// not.
func (f *JournalFollower) hasDeletions(listed map[string]int64) bool {
	for name := range f.local {
		if _, ok := listed[name]; !ok {
			return true
		}
	}
	return false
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
	return errors.Is(err, ErrJournalMirrorFull) || errors.Is(err, errJournalWrite) || errors.Is(err, errJournalRotateWait) || errors.Is(err, errJournalArchives) ||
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
	errJournalRotateWait  = errors.New("replica: journal mirror archived too recently; not archiving again yet")
	errJournalArchives    = errors.New("replica: too many journal mirror archives; an operator must remove old ones")
	errJournalHeld        = errors.New("replica: a journal mirror awaiting adoption is already held; an operator must adopt or discard it on a primary")
	errJournalRefetchWait = errors.New("replica: journal segment fetched again too recently")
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
	local, foreign, err := readMirrorDir(f.Dir)
	if err != nil {
		_ = lock.Unlock()
		return err
	}
	f.lock, f.src, f.haveSrc, f.local, f.foreign = lock, src, ok, local, foreign
	f.deleteBlocked = src.DeleteBlocked
	f.verifiedSize, f.verifiedAt = map[string]int64{}, map[string]time.Time{}
	f.refetchAt, f.mismatch = map[string]time.Time{}, map[string]bool{}
	if err := f.trimAllLocked(); err != nil {
		// Not opened: the next pass takes the lock and cuts again.
		_ = lock.Unlock()
		f.lock = nil
		return err
	}
	f.opened = true
	archives, _ := countJournalArchives(f.Dir)
	held, heldSrc := false, ""
	if _, err := os.Lstat(JournalMirrorHeldDir(f.Dir)); err == nil {
		// The same predicate as the held slot in holdLocked.
		s, _, _ := ReadJournalMirrorSource(JournalMirrorHeldDir(f.Dir))
		held, heldSrc = true, s.DatabaseID
	}
	f.setStatus(func(st *JournalFollowerStatus) {
		st.SourceDatabase = src.DatabaseID
		st.Segments = len(local)
		st.Archives = archives
		st.Held, st.HeldSourceDatabase = held, heldSrc
	})
	return nil
}

// journalMirrorLockFile is instance.TryLock's lock file.
const journalMirrorLockFile = ".instance.lock"

// readMirrorDir lists dir's segments and removes the follower's stale temp
// files. foreign reports any other file (say a later binary's adoption
// marker): such a mirror is archived, never resumed. A segment name that is
// not a regular file stops the follower.
func readMirrorDir(dir string) (local map[string]int64, foreign bool, err error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, false, err
	}
	local = make(map[string]int64, len(entries))
	for _, e := range entries {
		name := e.Name()
		if strings.HasPrefix(name, journalTempPrefix) || strings.HasPrefix(name, JournalMirrorSourceFile+".tmp-") {
			if err := os.Remove(filepath.Join(dir, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
				return nil, false, err
			}
			continue
		}
		if name == JournalMirrorSourceFile || name == journalMirrorLockFile || name == ".DS_Store" || strings.HasPrefix(name, "._") {
			// A desktop's metadata files are neither segments nor
			// foreign; any other file is foreign.
			continue
		}
		if !journal.ValidSegmentName(name) {
			foreign = true
			continue
		}
		fi, err := os.Lstat(filepath.Join(dir, name))
		if err != nil {
			return nil, false, err
		}
		if !fi.Mode().IsRegular() {
			return nil, false, fmt.Errorf("replica: journal mirror segment %s is not a regular file", name)
		}
		local[name] = fi.Size()
	}
	return local, foreign, nil
}

// trimAllLocked cuts every segment back to its last '\n'.
func (f *JournalFollower) trimAllLocked() error {
	if f.foreign {
		// Never modified: it is archived whole at the identity check.
		f.needTrim = false
		return nil
	}
	f.needTrim = true
	local, _, err := readMirrorDir(f.Dir)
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
	if n, err := countJournalArchives(f.Dir); err == nil {
		f.setStatus(func(st *JournalFollowerStatus) { st.Archives = n })
	}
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
	if err == nil && !journalDatabaseIDRe.MatchString(id) {
		err = errors.New("malformed database id")
	}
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
	case f.foreign:
		marked, err := hasJournalAdoptMarker(f.Dir)
		if err != nil {
			return err
		}
		if marked {
			// Effects a former primary may still owe: kept, never archived.
			if err := f.holdLocked(); err != nil {
				return err
			}
			return f.startSourceLocked(id, gen)
		}
		if err := f.rotateLocked("the mirror holds files the follower does not write"); err != nil {
			return err
		}
		return f.startSourceLocked(id, gen)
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
	if len(f.local) > 0 && !overlap && !f.allClosedLocked() && !f.settledLocked() {
		// Another journal (the other gateway after a switch) while the
		// mirror still shows unsealed or quarantined effects: keep it aside.
		// A mirror with none is left to the pass-end deletions, as after
		// the primary pruned those segments.
		id := f.src.DatabaseID
		if err := f.rotateLocked("the primary's generation changed and it serves none of the mirror's segments"); err != nil {
			f.pendingGen = gen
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

// journalArchiveRe matches the follower's own archive names
// (<dir>.<unix-ts>[-N]); other copies next to the mirror are not counted.
var journalArchiveRe = regexp.MustCompile(`^[0-9]+(-[0-9]+)?$`)

// countJournalArchives counts dir's archives.
func countJournalArchives(dir string) (int, error) {
	entries, err := os.ReadDir(filepath.Dir(dir))
	if err != nil {
		return 0, err
	}
	prefix := filepath.Base(dir) + "."
	n := 0
	for _, e := range entries {
		if name := e.Name(); strings.HasPrefix(name, prefix) && journalArchiveRe.MatchString(name[len(prefix):]) {
			n++
		}
	}
	return n, nil
}

// settledLocked reports whether the mirror has no unsealed and no
// quarantined effect (a read-only scan). An unreadable mirror is not
// settled.
func (f *JournalFollower) settledLocked() bool {
	res, err := journal.ScanDir(f.Dir)
	return err == nil && len(res.Unsealed) == 0 && res.Quarantined == 0 && res.Malformed == 0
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
	f.deleteBlocked = false
	f.setStatus(func(st *JournalFollowerStatus) { st.SourceDatabase = id })
	return nil
}

// MarkPlannedPromote records in source.json that this gateway was promoted
// with a final sync (JournalMirrorSource.Closed). Call it after the final
// pull, before Close. It does nothing if the follower never opened.
func (f *JournalFollower) MarkPlannedPromote() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed || !f.opened || !f.haveSrc {
		return nil
	}
	if marked, err := hasJournalAdoptMarker(f.Dir); err != nil || marked {
		// An earlier promotion's unadopted effects: a planned mark would
		// make them un-adoptable. The new primary sees the stale marker.
		return err
	}
	src := f.src
	src.Closed = JournalClosedPlannedPromote
	src.ClosedSegments = sortedNames(f.local)
	if err := writeFileAtomic(filepath.Join(f.Dir, JournalMirrorSourceFile), encodeJournalSource(src)); err != nil {
		return err
	}
	f.src = src
	return nil
}

// ClearPlannedPromote drops a planned-promote mark left from an earlier
// promotion: call it on a promote without a final sync, whose mirror may
// hold the only copy of an unreachable primary's effects.
func (f *JournalFollower) ClearPlannedPromote() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		// Stopped by an earlier, partial promotion of this process: no pass
		// runs again, so the record is rewritten in place, under the
		// mirror lock that Close released: a mirror another follower
		// holds is left as it is.
		if _, ok, err := ReadJournalMirrorSource(f.Dir); err != nil || !ok {
			return err
		}
		lock, err := instance.TryLock(f.Dir)
		if err != nil {
			return fmt.Errorf("replica: journal mirror lock: %w", err)
		}
		defer func() { _ = lock.Unlock() }()
		src, ok, err := ReadJournalMirrorSource(f.Dir)
		if err != nil || !ok || (src.Closed == "" && len(src.ClosedSegments) == 0) {
			return err
		}
		src.Closed, src.ClosedSegments = "", nil
		return writeFileAtomic(filepath.Join(f.Dir, JournalMirrorSourceFile), encodeJournalSource(src))
	}
	if !f.opened {
		if err := f.openLocked(); err != nil {
			return err
		}
	}
	if f.src.Closed == "" && len(f.src.ClosedSegments) == 0 {
		return nil
	}
	return f.writeClosedLocked("", nil)
}

func (f *JournalFollower) writeClosedLocked(closed string, segs []string) error {
	src := f.src
	src.Closed, src.ClosedSegments = closed, segs
	if err := writeFileAtomic(filepath.Join(f.Dir, JournalMirrorSourceFile), encodeJournalSource(src)); err != nil {
		return err
	}
	f.src = src
	return nil
}

// closedSegLocked reports whether name is covered by a planned-promote
// mark.
func (f *JournalFollower) closedSegLocked(name string) bool {
	return f.src.Closed == JournalClosedPlannedPromote && slices.Contains(f.src.ClosedSegments, name)
}

// allClosedLocked reports whether every mirror segment is covered by a
// planned-promote mark.
func (f *JournalFollower) allClosedLocked() bool {
	if f.src.Closed != JournalClosedPlannedPromote {
		return false
	}
	for name := range f.local {
		if !f.closedSegLocked(name) {
			return false
		}
	}
	return true
}

// clearClosedLocked drops the planned-promote mark once the segments the
// mirror held at the promotion are gone.
func (f *JournalFollower) clearClosedLocked() error {
	if f.src.Closed == "" && len(f.src.ClosedSegments) == 0 {
		return nil
	}
	for _, name := range f.src.ClosedSegments {
		if _, ok := f.local[name]; ok {
			return nil
		}
	}
	return f.writeClosedLocked("", nil)
}

// archiveAndRestartLocked archives the mirror and follows the same source
// in a fresh one. A refused archive (rotate_wait, archive_limit) is kept in
// source.json: until one succeeds the follower writes nothing.
func (f *JournalFollower) archiveAndRestartLocked(reason string) error {
	id, gen := f.src.DatabaseID, f.src.LastGeneration
	if err := f.rotateLocked(reason); err != nil {
		if (errors.Is(err, errJournalRotateWait) || errors.Is(err, errJournalArchives)) && !f.src.DeleteBlocked && f.opened && f.haveSrc {
			src := f.src
			src.DeleteBlocked = true
			if werr := writeFileAtomic(filepath.Join(f.Dir, JournalMirrorSourceFile), encodeJournalSource(src)); werr == nil {
				f.src = src
			}
			f.deleteBlocked = true
		}
		return err
	}
	if id == "" {
		return nil
	}
	return f.startSourceLocked(id, gen)
}

// servedMore reports whether listed shows bytes that then did not: a
// segment grew or a new one appeared.
func servedMore(listed, then map[string]int64) bool {
	for name, size := range listed {
		if old, ok := then[name]; !ok || size > old {
			return true
		}
	}
	return false
}

func sortedNames(m map[string]int64) []string {
	names := make([]string, 0, len(m))
	for name := range m {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// rotateLocked renames the mirror directory to <dir>.<unix-ts> and starts
// an empty one, locked before the old lock is released.
//
// A mirror with no segment and no foreign file is not archived: it is
// reused. Archiving is rate limited (journalRotateEvery) and stops at
// JournalMaxArchives; the follower then writes nothing until an operator
// looks (rotate_wait, archive_limit). On a failure after the rename the
// follower is no longer opened: the next pass opens the new directory.
func (f *JournalFollower) rotateLocked(reason string) error {
	if len(f.local) == 0 && !f.foreign {
		// Reused: the old record goes, so a crash before the new one is
		// written leaves no stale identity.
		if err := os.Remove(filepath.Join(f.Dir, JournalMirrorSourceFile)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		f.haveSrc, f.src = false, JournalMirrorSource{}
		f.deleteBlocked = false
		return nil
	}
	if !f.lastRotate.IsZero() && f.now().Sub(f.lastRotate) < durOr(f.RotateEvery, journalRotateEvery) {
		f.pullError("rotate_wait")
		return fmt.Errorf("%w (%s)", errJournalRotateWait, reason)
	}
	n, err := countJournalArchives(f.Dir)
	if err != nil {
		return err
	}
	f.setStatus(func(st *JournalFollowerStatus) { st.Archives = n })
	if n >= JournalMaxArchives {
		if f.Status().LastError != "archive_limit" {
			slog.Error("replication standby: journal mirror has too many archives; it writes nothing until an operator removes settled ones",
				"archives", n, "reason", reason)
		}
		f.pullError("archive_limit")
		return fmt.Errorf("%w (%d; %s)", errJournalArchives, n, reason)
	}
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
		f.pullError("write")
		return fmt.Errorf("%w: archive journal mirror: %w", errJournalWrite, err)
	}
	f.lastRotate = f.now()
	f.setStatus(func(st *JournalFollowerStatus) { st.Archives = n + 1 })
	return f.startAfreshLocked("journal mirror archived; starting a new one", reason, archive)
}

// holdLocked moves a mirror carrying an adoption marker to
// JournalMirrorHeldDir and starts afresh. A pending adoption becomes a
// blocked one: a held mirror is adopted only on operator request. With the
// held slot taken the follower writes nothing until an operator acts.
func (f *JournalFollower) holdLocked() error {
	held := JournalMirrorHeldDir(f.Dir)
	// First, in any case: a marked mirror never stays pending, held or not.
	pending := filepath.Join(f.Dir, JournalAdoptPendingFile)
	if _, err := os.Lstat(pending); err == nil {
		blocked := filepath.Join(f.Dir, JournalAdoptBlockedFile)
		block := func() error { return os.Rename(pending, blocked) }
		if _, berr := os.Lstat(blocked); berr == nil {
			block = func() error { return os.Remove(pending) } // keep its reason
		}
		if err := block(); err != nil {
			f.pullError("write")
			return fmt.Errorf("%w: block held adoption: %w", errJournalWrite, err)
		}
		if err := syncDirNoFollow(f.Dir); err != nil {
			f.pullError("write")
			return fmt.Errorf("%w: %w", errJournalWrite, err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if _, err := os.Lstat(held); err == nil {
		if f.Status().LastError != "adoption_held" {
			slog.Error("replication standby: the journal mirror awaits adoption and another one is already held; it writes nothing until an operator adopts or discards the held one on a primary",
				"held", filepath.Base(held))
		}
		f.pullError("adoption_held")
		return errJournalHeld
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.Rename(f.Dir, held); err != nil {
		f.pullError("write")
		return fmt.Errorf("%w: hold journal mirror: %w", errJournalWrite, err)
	}
	src, _, _ := ReadJournalMirrorSource(held)
	f.setStatus(func(st *JournalFollowerStatus) { st.Held, st.HeldSourceDatabase = true, src.DatabaseID })
	return f.startAfreshLocked("journal mirror awaiting adoption held aside; starting a new one", "adoption marker", held)
}

// startAfreshLocked recreates the mirror directory after it was moved to
// moved, and takes its lock.
func (f *JournalFollower) startAfreshLocked(msg, reason, moved string) error {
	fail := func(err error) error {
		// The lock now locks the archive: drop it and open afresh.
		if f.lock != nil {
			_ = f.lock.Unlock()
			f.lock = nil
		}
		f.opened = false
		// Nothing describes the archived directory any more.
		f.local, f.foreign, f.deleteBlocked, f.heldAt = map[string]int64{}, false, false, nil
		f.haveSrc, f.src = false, JournalMirrorSource{}
		f.pullError("write")
		return fmt.Errorf("%w: %w", errJournalWrite, err)
	}
	if err := syncDirNoFollow(filepath.Dir(f.Dir)); err != nil {
		return fail(err)
	}
	if err := mkdirAllSecure(f.Dir); err != nil {
		return fail(err)
	}
	lock, err := instance.TryLock(f.Dir)
	if err != nil {
		return fail(fmt.Errorf("journal mirror lock: %w", err))
	}
	if f.lock != nil {
		_ = f.lock.Unlock()
	}
	slog.Warn("replication standby: "+msg, "reason", reason, "moved_to", filepath.Base(moved))
	f.lock = lock
	f.local = map[string]int64{}
	f.verifiedSize, f.verifiedAt = map[string]int64{}, map[string]time.Time{}
	f.refetchAt, f.mismatch = map[string]time.Time{}, map[string]bool{}
	f.haveSrc, f.src, f.foreign = false, JournalMirrorSource{}, false
	f.deleteBlocked, f.heldAt = false, nil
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
	// Adopter segment names (-adopt) are accepted: a blue/green peer sweep
	// writes them into an instance's journal, which that instance serves
	// once it runs again, so refusing them would stop the mirror for hours.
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
	data, err = wholeRecords(data)
	if err != nil {
		f.pullError("bad_record")
		return res, err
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

// totalLocked is the size of the mirror segments the current listing has
// (see the projection in pass).
func (f *JournalFollower) totalLocked() int64 {
	var n int64
	for name, s := range f.local {
		if _, ok := f.listed[name]; ok || f.listed == nil {
			n += s
		}
	}
	return n
}

// wholeRecords returns data up to its last '\n', after checking that each
// line is a journal record of a known version and kind. A chunk without a
// whole record (a record longer than JournalMaxChunk, which the journal
// never writes) is refused. Nothing the follower writes can make a later
// scan of the mirror log a malformed line.
func wholeRecords(data []byte) ([]byte, error) {
	i := bytes.LastIndexByte(data, '\n')
	if i < 0 {
		return nil, fmt.Errorf("%w: chunk holds no whole record", errJournalBadResponse)
	}
	data = data[:i+1]
	for rest := data; len(rest) > 0; {
		j := bytes.IndexByte(rest, '\n')
		var rec journal.Record
		if err := json.Unmarshal(rest[:j], &rec); err != nil || rec.Version != journal.RecordVersion ||
			(rec.Kind != journal.KindEffect && rec.Kind != journal.KindSeal && rec.Kind != journal.KindQuarantine) {
			return nil, fmt.Errorf("%w: chunk holds a line that is not a journal record", errJournalBadResponse)
		}
		rest = rest[j+1:]
	}
	return data, nil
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
	if t, ok := f.refetchAt[name]; ok && f.now().Sub(t) < journalRefetchEvery {
		f.pullError("refetch_wait")
		return errJournalRefetchWait
	}
	f.refetchAt[name] = f.now()
	tmp := filepath.Join(f.Dir, journalTempPrefix+name)
	if err := os.Remove(tmp); err != nil && !errors.Is(err, os.ErrNotExist) {
		f.needTrim = true
		return fmt.Errorf("%w: %w", errJournalWrite, err)
	}
	fd, err := os.OpenFile(tmp, os.O_RDWR|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0o600)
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
		if len(data) == 0 {
			break
		}
		if data, err = wholeRecords(data); err != nil {
			f.pullError("bad_record")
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
		if off >= durable {
			break
		}
	}
	size := off
	err = fd.Sync()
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
	delete(f.mismatch, name)
	f.writes++
	slog.Warn("replication standby: journal mirror segment fetched again", "segment", name, "bytes", size)
	return nil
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
	// The primary prunes only segments whose effects are all resolved, and
	// carries their resolutions forward before it unlinks them. After the
	// pass caught up, a segment about to go must therefore show nothing
	// unsealed or quarantined in the mirror. One that does means the
	// primary lost records (its journal replaced or emptied): keep the
	// whole mirror aside instead of deleting. It also happens, on the safe
	// side, when the primary pruned a segment together with the one
	// holding its seals before the mirror copied them (a standby away
	// longer than the retention): that too archives.
	//
	// The segments a planned-promote mark covers hold the old primary's
	// effects to settle: not checked.
	check := false
	for _, name := range gone {
		if !f.closedSegLocked(name) {
			check = true
		}
	}
	var segs []journal.SegmentState
	if check {
		scan, err := journal.ScanDir(f.Dir)
		if err != nil {
			return err
		}
		segs = scan.Segments
	}
	//
	// The primary does not fsync a seal, and its Prune unlinks a segment
	// without an fsync when it carries nothing: right after a prune the
	// listing can lack a segment whose seals are not served yet. So the
	// deletion is first held (nothing deleted, nothing archived) with the
	// listing of that moment, and the mirror is archived only when the
	// segment still shows unresolved effects after the primary served more
	// (an fsync, which makes every earlier seal durable). An idle or fenced
	// primary keeps the deletion held.
	for _, seg := range segs {
		if slices.Contains(gone, seg.Name) && !f.closedSegLocked(seg.Name) && (seg.Unsealed > 0 || seg.Quarantined > 0) {
			if f.heldAt == nil {
				f.heldAt = maps.Clone(listed)
				slog.Info("replication standby: journal mirror holds a deletion until the primary serves more", "segment", seg.Name)
				return nil
			}
			if !servedMore(listed, f.heldAt) {
				return nil
			}
			f.heldAt = nil
			return f.archiveAndRestartLocked("the primary no longer lists a mirror segment with unresolved effects")
		}
	}
	f.heldAt = nil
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
		delete(f.mismatch, name)
		delete(f.refetchAt, name)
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
	for name := range f.mismatch {
		if _, ok := f.local[name]; !ok {
			delete(f.mismatch, name)
		}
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
		f.mismatch[name] = true
		f.setStatus(func(st *JournalFollowerStatus) {
			st.VerifyFailures++
			st.Verified = false
			st.LastError = "verify_mismatch"
		})
		slog.Error("replication standby: journal mirror segment differs from the primary; fetching it again", "segment", name, "bytes", size)
		if err := f.refetchLocked(ctx, name); err != nil {
			slog.Warn("replication standby: journal mirror segment could not be fetched again", "segment", name, "error", err)
		}
	}
	if ctx.Err() != nil {
		return
	}
	f.verifyRound = now
	if allOK && len(f.mismatch) == 0 {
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

// ScanUnsealed counts the mirror's unsealed effects when due and something
// changed: a read-only journal.ScanDir, never journal.Open. It does not hold
// the pass lock while it reads, so a promote never waits for it; a pass
// running meanwhile only makes the count a little old.
func (f *JournalFollower) ScanUnsealed() {
	f.scanning.Lock()
	defer f.scanning.Unlock()
	f.mu.Lock()
	if f.closed || !f.opened {
		f.mu.Unlock()
		return
	}
	dir, writes, scanned := f.Dir, f.writes, f.scannedAt
	f.mu.Unlock()
	st := f.Status()
	if !st.UnsealedAt.IsZero() && writes == scanned && f.now().Sub(st.UnsealedAt) < journalReverifyAfter {
		return
	}
	if !st.UnsealedAt.IsZero() && f.now().Sub(st.UnsealedAt) < durOr(f.UnsealedInterval, journalUnsealedInterval) {
		return
	}
	res, err := journal.ScanDir(dir)
	if err != nil {
		slog.Warn("replication standby: journal mirror scan failed", "error", err)
		return
	}
	now := f.now()
	f.mu.Lock()
	f.scannedAt = writes
	f.mu.Unlock()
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
