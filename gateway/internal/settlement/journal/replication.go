package journal

// Read-only replication view of the journal.
//
// A peer may copy the journal byte for byte, but only the part that is on
// stable storage and holds complete records:
//
//   - Each segment has a durable offset. It advances only after a Sync() of
//     that segment succeeded: the group commit, the fsync before a rotation,
//     the fsync Prune issues after carrying records forward, and Close. A
//     segment that already existed when the journal was opened (an earlier
//     process wrote it) counts as durable up to its last newline.
//   - A failed Sync() caps the segment at its durable offset for good and
//     makes the next append start a new segment. The bytes the failed Sync()
//     should have covered include an effect whose WriteEffect returned an
//     error (its caller treats it as not journaled), so they must never reach
//     a peer, even if a later Sync() of the same file succeeds. Such a later
//     success proves nothing for bytes written before it either: writers
//     whose batch it covered past the cap get ErrSegmentCapped instead of
//     nil, and so does a Prune carry (which then keeps its source segment).
//   - A torn write the journal could not cut off caps the segment where that
//     write began (defense in depth: the newline rule below already stops a
//     half line, and the forced rotation stops later appends to it).
//   - Caps live in memory for the life of the process. A restarted journal
//     serves every segment it finds up to its last newline, exactly what its
//     own recovery scan reads from the same files.
//   - The served end is min(durable offset, cap), moved back to just after
//     the last '\n' at or below it, so a torn tail is never served.
//
// Reads use a fresh read-only descriptor, never the writer's handle, and take
// j.mu only to copy the offsets. The record format is unchanged.

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"syscall"
	"time"
)

// MaxReadDurableBytes bounds one ReadDurable chunk.
const MaxReadDurableBytes int64 = 1 << 20

// Replication read errors.
var (
	// ErrSegmentName: the name is not a segment name this journal writes.
	ErrSegmentName = errors.New("settlement journal: invalid segment name")
	// ErrSegmentNotServed: no such segment, or it is being pruned.
	ErrSegmentNotServed = errors.New("settlement journal: segment not served")
	// ErrOffsetRange: the offset lies past the segment's served end.
	ErrOffsetRange = errors.New("settlement journal: offset past the served end")
)

// segmentNameRe is every name ensureSegmentLocked can create:
// effects-<unixms>-<pid>[-rN][-adopt].jsonl.
var segmentNameRe = regexp.MustCompile(`^effects-[0-9]{1,19}-[0-9]{1,10}(-r[0-9]{1,4})?(-adopt)?\.jsonl$`)

// ValidSegmentName reports whether name is a bare segment file name (no
// directory part) of the shape the journal writes.
func ValidSegmentName(name string) bool {
	return len(name) <= 96 && segmentNameRe.MatchString(name) && filepath.Base(name) == name
}

// SegmentDurable is one segment as a peer may copy it.
type SegmentDurable struct {
	Name string
	// Size is the served end: durable, complete records only.
	Size    int64
	ModTime time.Time
}

// durableSeg is one segment's replication state. Guarded by j.mu.
type durableSeg struct {
	// end: every byte below it was covered by a successful Sync() (or existed,
	// newline-terminated, when the journal was opened).
	end int64
	// limit is where a failed Sync() or an uncut torn write capped the
	// segment; -1 when it is not capped.
	limit int64
	// syncFailed: a Sync() of this segment failed. A later Sync() of the
	// same file that succeeds proves nothing about bytes written before it
	// (the kernel may have dropped them with the failed writeback).
	syncFailed bool
}

func (d *durableSeg) served() int64 {
	if d.limit >= 0 && d.limit < d.end {
		return d.limit
	}
	return d.end
}

// initDurable records the segments found at Open as durable up to their last
// newline. It never fails Open: a segment it cannot read is not served.
func (j *Journal) initDurable(files []segmentFile) {
	j.durable = make(map[string]*durableSeg, len(files))
	j.durableCh = make(chan struct{})
	for _, f := range files {
		if !ValidSegmentName(f.name) {
			// Never served: a peer could not ask for it by name.
			slog.Warn("gateway settlement journal segment has a name outside the segment pattern; not served to the peer",
				"segment", f.name)
			continue
		}
		d := &durableSeg{limit: -1}
		end, err := lastNewlineEndAt(filepath.Join(j.dir, f.name), f.size)
		if err != nil {
			slog.Warn("gateway settlement journal segment is not served to the peer: its end could not be read",
				"segment", f.name, "error", err)
			d.limit = 0
		} else {
			d.end = end
		}
		j.durable[f.name] = d
	}
}

// trackSegmentLocked starts the replication state of a segment the journal
// just opened for writing. A reopened file this journal did not know holds
// bytes of unknown durability and shape: it is never served. Caller holds
// j.mu.
func (j *Journal) trackSegmentLocked(name string, reopened bool) {
	if j.durable == nil {
		return
	}
	if _, ok := j.durable[name]; ok {
		return
	}
	d := &durableSeg{limit: -1}
	if reopened {
		d.limit = 0
	}
	j.durable[name] = d
}

// ErrSegmentCapped: the fsync covering a record succeeded, but an earlier
// fsync of the same segment failed first. That success does not prove the
// record is on disk, so its writer is told it was not journaled.
var ErrSegmentCapped = errors.New("settlement journal: an earlier fsync of this segment failed; record not durable")

// syncDoneLocked applies the result of a Sync() of the named segment that
// started once its first covered bytes were in the file. covered < 0 means
// the covered length is unknown (nothing advances). For a Sync() that
// succeeded it returns ErrSegmentCapped when it covered bytes past the cap an
// earlier failed Sync() left: the waiters of that batch must get an error,
// exactly as their bytes are never served. Caller holds j.mu.
func (j *Journal) syncDoneLocked(name string, covered int64, err error) error {
	if j.durable == nil || name == "" {
		return nil
	}
	d := j.durable[name]
	if d == nil {
		return nil
	}
	if err != nil {
		d.syncFailed = true
		// What this Sync() should have made durable may be lost, and it
		// includes records whose writers got an error: cap the segment
		// where the last good Sync() ended, and put later records in a new
		// segment so they can be served.
		j.capDurableLocked(name, d.end)
		if name == j.segmentName && j.file != nil {
			j.forceRotate = true
		}
		return nil
	}
	if covered > d.end {
		d.end = covered
		close(j.durableCh)
		j.durableCh = make(chan struct{})
	}
	if d.syncFailed && d.limit >= 0 && covered > d.limit {
		return fmt.Errorf("%w (segment %s)", ErrSegmentCapped, name)
	}
	return nil
}

// capDurableLocked caps the named segment's served end at off. Caller holds
// j.mu.
func (j *Journal) capDurableLocked(name string, off int64) {
	if j.durable == nil || name == "" {
		return
	}
	d := j.durable[name]
	if d == nil {
		d = &durableSeg{limit: -1}
		j.durable[name] = d
	}
	if off < 0 {
		off = 0
	}
	if d.limit < 0 || off < d.limit {
		d.limit = off
	}
}

// servedLimit is the named segment's served end before the newline check,
// and whether the segment is served at all.
func (j *Journal) servedLimit(name string) (int64, bool) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.durable == nil || (j.ix != nil && j.ix.unlinking[name]) {
		return 0, false
	}
	d, ok := j.durable[name]
	if !ok {
		return 0, false
	}
	return d.served(), true
}

// DurableChanged returns a channel that is closed the next time any durable
// offset advances.
func (j *Journal) DurableChanged() <-chan struct{} {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.durableCh == nil {
		j.durableCh = make(chan struct{})
	}
	return j.durableCh
}

// ReplicationListing lists the segments a peer may copy, oldest first, with
// their served ends, leaving out segments Prune is unlinking.
//
// Prune carries a segment's records forward, fsyncs them, marks the segment
// unlinking (under j.mu) and only then unlinks it. So the listing opens the
// files FIRST and takes the offsets under j.mu AFTER: a segment missing from
// that snapshot was marked after its carried records were durable, and the
// snapshot's served end of the segment holding them already covers them. A
// segment still in the snapshot is read through the descriptor opened
// before, which stays readable if it is unlinked meanwhile. A segment that
// appears in the snapshot without an open descriptor because it was created
// in between (a rotation) restarts the listing; one that was known but could
// not be opened is gone and is left out.
func (j *Journal) ReplicationListing() ([]SegmentDurable, error) {
	for attempt := 0; attempt < listingAttempts; attempt++ {
		out, retry, err := j.replicationListingOnce()
		if err != nil || !retry {
			return out, err
		}
	}
	return nil, fmt.Errorf("%w: the journal kept changing during the listing", ErrListingBusy)
}

// listingAttempts bounds ReplicationListing's restarts.
const listingAttempts = 5

// ErrListingBusy: segments kept appearing while the listing was taken; retry.
var ErrListingBusy = errors.New("settlement journal: listing busy")

func (j *Journal) replicationListingOnce() ([]SegmentDurable, bool, error) {
	type opened struct{ f *os.File }
	j.mu.Lock()
	names := make([]string, 0, len(j.durable))
	for name := range j.durable {
		names = append(names, name)
	}
	j.mu.Unlock()
	files := make(map[string]opened, len(names))
	defer func() {
		for _, o := range files {
			_ = o.f.Close()
		}
	}()
	for _, name := range names {
		f, _, err := j.openSegmentRead(name)
		if errors.Is(err, ErrSegmentNotServed) {
			continue // gone: decided by the snapshot below
		}
		if err != nil {
			return nil, false, err
		}
		files[name] = opened{f: f}
	}
	if j.listingHook != nil {
		j.listingHook()
	}
	type snap struct {
		name  string
		limit int64
	}
	j.mu.Lock()
	snaps := make([]snap, 0, len(j.durable))
	for name, d := range j.durable {
		if j.ix != nil && j.ix.unlinking[name] {
			continue
		}
		snaps = append(snaps, snap{name: name, limit: d.served()})
	}
	j.mu.Unlock()
	listed := make(map[string]bool, len(names))
	for _, name := range names {
		listed[name] = true
	}
	kept := snaps[:0]
	for _, s := range snaps {
		if _, ok := files[s.name]; ok {
			kept = append(kept, s)
			continue
		}
		if !listed[s.name] {
			return nil, true, nil // created since the names were taken
		}
		// Known before the opens but no longer on disk, and not marked by
		// Prune (which marks before it unlinks): removed some other way.
		// Nothing of it can be served.
	}
	snaps = kept
	sort.Slice(snaps, func(a, b int) bool {
		as, _ := segmentStamp(snaps[a].name)
		bs, _ := segmentStamp(snaps[b].name)
		return segLess(as, snaps[a].name, bs, snaps[b].name)
	})
	out := make([]SegmentDurable, 0, len(snaps))
	for _, s := range snaps {
		o := files[s.name]
		// Stat again: the file may have grown since it was opened, and the
		// snapshot's limit can cover bytes appended since.
		info, err := o.f.Stat()
		if err != nil {
			return nil, false, fmt.Errorf("settlement journal: stat segment %s: %w", s.name, err)
		}
		end, err := servedEnd(o.f, info.Size(), s.limit)
		if err != nil {
			return nil, false, err
		}
		out = append(out, SegmentDurable{Name: s.name, Size: end, ModTime: info.ModTime()})
	}
	return out, false, nil
}

// ReadDurable returns up to max bytes of the named segment from offset from,
// never past its served end, and the served end. from equal to the served end
// returns no bytes; past it returns ErrOffsetRange. max <= 0 or above
// MaxReadDurableBytes reads MaxReadDurableBytes.
func (j *Journal) ReadDurable(name string, from, max int64) ([]byte, int64, error) {
	if !ValidSegmentName(name) {
		return nil, 0, ErrSegmentName
	}
	if from < 0 {
		return nil, 0, ErrOffsetRange
	}
	if max <= 0 || max > MaxReadDurableBytes {
		max = MaxReadDurableBytes
	}
	limit, ok := j.servedLimit(name)
	if !ok {
		return nil, 0, ErrSegmentNotServed
	}
	f, info, err := j.openSegmentRead(name)
	if err != nil {
		return nil, 0, err
	}
	defer f.Close()
	end, err := servedEnd(f, info.Size(), limit)
	if err != nil {
		return nil, 0, err
	}
	if from > end {
		return nil, end, fmt.Errorf("%w: from %d, served end %d", ErrOffsetRange, from, end)
	}
	n := min(max, end-from)
	buf := make([]byte, n)
	if _, err := io.ReadFull(io.NewSectionReader(f, from, n), buf); err != nil {
		return nil, end, fmt.Errorf("settlement journal: read segment %s: %w", name, err)
	}
	return buf, end, nil
}

// DurablePrefixSHA256 returns the SHA-256 of the named segment's first n
// bytes, and its served end. n past the served end returns ErrOffsetRange.
func (j *Journal) DurablePrefixSHA256(name string, n int64) ([32]byte, int64, error) {
	var sum [32]byte
	if !ValidSegmentName(name) {
		return sum, 0, ErrSegmentName
	}
	if n < 0 {
		return sum, 0, ErrOffsetRange
	}
	limit, ok := j.servedLimit(name)
	if !ok {
		return sum, 0, ErrSegmentNotServed
	}
	f, info, err := j.openSegmentRead(name)
	if err != nil {
		return sum, 0, err
	}
	defer f.Close()
	end, err := servedEnd(f, info.Size(), limit)
	if err != nil {
		return sum, 0, err
	}
	if n > end {
		return sum, end, fmt.Errorf("%w: verify_to %d, served end %d", ErrOffsetRange, n, end)
	}
	h := sha256.New()
	if _, err := io.Copy(h, io.NewSectionReader(f, 0, n)); err != nil {
		return sum, end, fmt.Errorf("settlement journal: hash segment %s: %w", name, err)
	}
	copy(sum[:], h.Sum(nil))
	return sum, end, nil
}

// openSegmentRead opens a segment read-only on a fresh descriptor. It does
// not follow a symlink and refuses anything but a regular file.
func (j *Journal) openSegmentRead(name string) (*os.File, os.FileInfo, error) {
	if !ValidSegmentName(name) {
		return nil, nil, ErrSegmentName
	}
	f, err := os.OpenFile(filepath.Join(j.dir, name), os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil, ErrSegmentNotServed
		}
		return nil, nil, fmt.Errorf("settlement journal: open segment %s for reading: %w", name, err)
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, nil, fmt.Errorf("settlement journal: stat segment %s: %w", name, err)
	}
	if !info.Mode().IsRegular() {
		_ = f.Close()
		return nil, nil, ErrSegmentNotServed
	}
	return f, info, nil
}

// servedEnd is min(limit, size) moved back to just after the last '\n' at or
// below it (0 when there is none).
func servedEnd(f io.ReaderAt, size, limit int64) (int64, error) {
	return lastNewlineEnd(f, min(size, limit))
}

func lastNewlineEndAt(path string, limit int64) (int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return 0, err
	}
	return servedEnd(f, info.Size(), limit)
}

// lastNewlineEnd returns the offset just after the last '\n' in f[0:limit),
// or 0. The common case (limit already at a record end) reads one byte.
func lastNewlineEnd(f io.ReaderAt, limit int64) (int64, error) {
	const chunk = 64 << 10
	buf := make([]byte, 1, chunk)
	for hi := limit; hi > 0; {
		lo := max(hi-int64(cap(buf)), 0)
		if hi == limit {
			lo = hi - 1 // one byte first
		}
		buf = buf[:hi-lo]
		if n, err := f.ReadAt(buf, lo); n < len(buf) {
			if err == nil || errors.Is(err, io.EOF) {
				err = io.ErrUnexpectedEOF
			}
			return 0, err
		}
		if i := bytes.LastIndexByte(buf, '\n'); i >= 0 {
			return lo + int64(i) + 1, nil
		}
		hi = lo
	}
	return 0, nil
}
