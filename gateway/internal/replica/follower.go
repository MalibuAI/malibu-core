package replica

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"time"
)

// MarkerSuffix names the file that marks a database as a replica this package
// seeded. The follower writes it before it creates the copy, and refuses to
// touch a database without it, so a primary's database can never be
// overwritten by a misconfigured standby.
const MarkerSuffix = ".replica"

// ErrNotReplica means the local database exists but was not seeded by a
// follower (no marker file next to it).
var ErrNotReplica = errors.New("replica: local database exists but is not a replica (no " + MarkerSuffix + " marker); refusing to overwrite it")

// ErrPageSize means the local copy's page size differs from the source's; the
// copy must be deleted (with its -wal, -shm and marker) and seeded again.
var ErrPageSize = errors.New("replica: local page size differs from the source; delete the copy and reseed")

// Stats describes one pass.
type Stats struct {
	PageCount    int
	PagesWritten int
	Truncated    bool
	Changed      bool
	Verified     bool
	Duration     time.Duration

	checkpointed bool // the WAL was fully checkpointed after the commit
}

// Follower keeps one local copy in step with a source. Name selects the
// database on the source (for example "gateway" or "seller").
type Follower struct {
	Path       string
	Name       string
	BaseURL    string
	Client     *http.Client
	BlockPages int
}

func (f *Follower) blockPages() int {
	if f.BlockPages > 0 {
		return f.BlockPages
	}
	return DefaultBlockPages
}

// CheckCopy reports whether path can be followed: either no database exists
// there yet, or it carries a readable replica marker. It changes nothing.
func CheckCopy(path string) error {
	raw, err := os.ReadFile(path + MarkerSuffix)
	if err == nil {
		_, _, err = parseIdentity(raw)
		return err
	}
	if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	for _, suffix := range []string{"", "-wal", "-journal"} {
		if _, err := os.Stat(path + suffix); err == nil {
			return ErrNotReplica
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

// marker is a copy's marker file as read at the start of a pass.
type marker struct {
	rec     record
	follows Identity
	known   bool
	created bool // this pass created the marker (a brand-new copy)
}

// ensureMarker creates the marker when there is no local copy yet, and
// otherwise requires it.
func (f *Follower) ensureMarker() (marker, error) {
	if err := CheckCopy(f.Path); err != nil {
		return marker{}, err
	}
	raw, err := os.ReadFile(f.Path + MarkerSuffix)
	if err == nil {
		rec, id, known, err := parseRecord(raw)
		return marker{rec: rec, follows: id, known: known}, err
	}
	if !errors.Is(err, os.ErrNotExist) {
		return marker{}, err
	}
	// A new copy starts unverified.
	if err := touch(f.Path + UnverifiedSuffix); err != nil {
		return marker{}, err
	}
	return marker{created: true}, writeFileAtomic(f.Path+MarkerSuffix, encodeRecord(record{}, Identity{}, false))
}

// acceptSource checks a pass's source identity against the one the copy
// follows, before anything is written to the copy. A new identity or a
// later generation is recorded in the marker. A refusal is recorded too and
// holds for every later pass, so a source that keeps restarting cannot
// outgrow it.
func (f *Follower) acceptSource(m marker, got Identity) error {
	var refuse error
	switch {
	case !m.known:
	case got.ID != m.follows.ID:
		refuse = ErrSourceChanged
	case got.Generation < m.follows.Generation:
		refuse = ErrSourceStale
	case got.Generation == m.follows.Generation && got.Epoch != m.follows.Epoch:
		// The same generation started twice: a restored primary.
		refuse = ErrSourceStale
	case got.Generation == m.follows.Generation:
		return nil
	}
	if refuse != nil {
		m.rec.Refused = fmt.Sprintf("%v (source %s, epoch %d)", refuse, got, got.Epoch)
		if err := writeFileAtomic(f.Path+MarkerSuffix, encodeRecord(m.rec, m.follows, true)); err != nil {
			// Still refused (and the standby stops), but the record of it
			// did not stick: say so.
			return errors.Join(refuse, fmt.Errorf("replica: the refusal could not be recorded in %s: %w", f.Path+MarkerSuffix, err))
		}
		return refuse
	}
	return writeFileAtomic(f.Path+MarkerSuffix, encodeRecord(m.rec, got, true))
}

// markVerified records when the copy last verified.
func (f *Follower) markVerified(now time.Time) error {
	raw, err := os.ReadFile(f.Path + MarkerSuffix)
	if err != nil {
		return err
	}
	rec, id, known, err := parseRecord(raw)
	if err != nil {
		return err
	}
	rec.VerifiedAt = now.UTC().Format(time.RFC3339)
	return writeFileAtomic(f.Path+MarkerSuffix, encodeRecord(rec, id, known))
}

// ErrUnknownDatabase means the source does not serve the database this
// follower asks for (the two gateways are configured differently).
var ErrUnknownDatabase = errors.New("replica: the source does not serve this database")

func writableDSN(path string) string {
	v := url.Values{}
	v.Add("_pragma", "busy_timeout=5000")
	return "file:" + path + "?" + v.Encode()
}

// SyncOnce runs one pass. On any error the local copy is left as it was
// before the pass.
func (f *Follower) SyncOnce(ctx context.Context) (Stats, error) {
	start := time.Now()
	var st Stats
	unlock, err := lockCopy(f.Path)
	if err != nil {
		return st, err
	}
	defer unlock()
	m, err := f.ensureMarker()
	if err != nil {
		return st, err
	}
	if m.rec.Refused != "" {
		return st, fmt.Errorf("%w: %s", ErrRefused, m.rec.Refused)
	}
	// Whether the copy was unverified before this pass; a pass that commits
	// nothing restores exactly that state.
	var prevUnverified bool
	if _, err := os.Stat(f.Path + UnverifiedSuffix); err == nil {
		prevUnverified = true
	} else if errors.Is(err, os.ErrNotExist) {
		prevUnverified = false
	} else {
		return st, err
	}
	// A copy whose database file is gone is not verified, whatever the flag
	// says. Create it owner-only before SQLite does (SQLite gives -wal and
	// -shm the database file's mode).
	if _, err := os.Stat(f.Path); errors.Is(err, os.ErrNotExist) {
		prevUnverified = true
		if err := touch(f.Path + UnverifiedSuffix); err != nil {
			return st, err
		}
		fh, err := os.OpenFile(f.Path, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
		if errors.Is(err, os.ErrExist) {
			// Another process created the database meanwhile: it is not
			// ours to write.
			return st, ErrNotReplica
		}
		if err != nil {
			return st, err
		}
		_ = fh.Close()
	} else if err != nil {
		return st, err
	}
	db, err := sql.Open("sqlite", writableDSN(f.Path))
	if err != nil {
		return st, err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	conn, err := db.Conn(ctx)
	if err != nil {
		return st, err
	}
	defer conn.Close()

	bp := f.blockPages()
	local, err := localManifest(ctx, conn, bp)
	if err != nil {
		return st, err
	}
	if local.PageCount == 0 {
		// An empty copy is not a verified snapshot, whatever the flag says.
		prevUnverified = true
	}
	body, err := json.Marshal(SyncRequest{Version: ProtocolVersion, BlockPages: bp, Hashes: encodeHashes(local.Hashes)})
	if err != nil {
		return st, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, f.BaseURL+"/peer/v1/sync/"+url.PathEscape(f.Name), bytes.NewReader(body))
	if err != nil {
		return st, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := f.Client.Do(req)
	if err != nil {
		return st, fmt.Errorf("replica: sync %s: %w", f.Name, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return st, fmt.Errorf("%w: %s", ErrUnknownDatabase, f.Name)
	}
	if resp.StatusCode == http.StatusServiceUnavailable {
		// The source names why in a header; each reason is a typed error.
		reason := resp.Header.Get(StatusHeader)
		for _, e := range []error{ErrSourceBusy, ErrCoolingDown, ErrEmptySource} {
			if reason == statusCode(e) {
				return st, fmt.Errorf("replica: sync %s: %w", f.Name, e)
			}
		}
	}
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return st, fmt.Errorf("replica: sync %s: source answered %d: %s", f.Name, resp.StatusCode, bytes.TrimSpace(msg))
	}
	if err := touch(f.Path + UnverifiedSuffix); err != nil {
		return st, err
	}
	accept := func(h wireHeader) error { return f.acceptSource(m, h.source) }
	st, hdr, err := apply(ctx, conn, local, accept, bufio.NewReaderSize(resp.Body, 256<<10))
	st.Duration = time.Since(start)
	if err != nil {
		if !st.Changed {
			// Nothing was committed: the copy is the verified one from the
			// previous pass, if that pass verified.
			return st, errors.Join(err, f.restoreVerifiedFlag(prevUnverified))
		}
		return st, err
	}
	_ = conn.Close()
	if !st.Changed {
		// A copy left longer than its database by an earlier pass whose
		// checkpoint was busy is cut once its WAL is empty.
		var busy, logFrames, done int
		ckErr := db.QueryRowContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`).Scan(&busy, &logFrames, &done)
		_ = db.Close()
		if ckErr == nil && busy == 0 && logFrames == done {
			if err := truncateCopy(f.Path, int64(local.PageCount)*int64(local.PageSize)); err != nil {
				return st, err
			}
		}
		// The manifest read at the start of the pass equalled the source
		// snapshot; check the copy again through a fresh connection before
		// declaring it verified, whatever happened since.
		if err := verifyCommitted(ctx, f.Path, hdr); err != nil {
			return st, err
		}
		if err := os.Remove(f.Path + UnverifiedSuffix); err != nil {
			return st, err
		}
		st.Verified = true
		return st, f.markVerified(time.Now())
	}
	_ = db.Close()
	if st.checkpointed {
		// sqlite_dbpage's size setting is undone by the page-1 write, so a
		// shrunk copy keeps its old pages past the end. With the WAL empty
		// and no connection open (the copy lock is held), cut them off.
		if err := truncateCopy(f.Path, int64(hdr.pageCount)*int64(hdr.pageSize)); err != nil {
			return st, err
		}
	}
	restrictCopy(f.Path)
	if err := verifyCommitted(ctx, f.Path, hdr); err != nil {
		return st, err // the .unverified flag stays until a pass verifies
	}
	if err := os.Remove(f.Path + UnverifiedSuffix); err != nil {
		return st, err
	}
	st.Verified = true
	st.Duration = time.Since(start)
	return st, f.markVerified(time.Now())
}

// UnverifiedSuffix names a flag file present while the copy has not been
// verified against a source snapshot (during a pass, and after a pass whose
// post-commit check failed). A copy with this flag must not be promoted.
const UnverifiedSuffix = ".unverified"

func touch(path string) error {
	fh, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE, 0o600)
	if err != nil {
		return err
	}
	if err := fh.Sync(); err != nil {
		_ = fh.Close()
		return err
	}
	return fh.Close()
}

// restoreVerifiedFlag is called when a pass committed nothing. The flag is
// cleared only if the previous state was verified, which the caller knew
// before this pass touched it.
func (f *Follower) restoreVerifiedFlag(prevUnverified bool) error {
	if prevUnverified {
		return nil
	}
	return os.Remove(f.Path + UnverifiedSuffix)
}

// localManifest reads the local copy's manifest in its own read transaction.
// A copy with no pages yet reports page count 0.
func localManifest(ctx context.Context, conn *sql.Conn, blockPages int) (Manifest, error) {
	tx, err := conn.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return Manifest{}, err
	}
	defer func() { _ = tx.Rollback() }()
	return readManifest(ctx, tx, blockPages)
}

// truncateCopy cuts the copy's file to size when it is longer.
func truncateCopy(path string, size int64) error {
	fi, err := os.Stat(path)
	if err != nil {
		return err
	}
	if fi.Size() <= size {
		return nil
	}
	fh, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	if err := fh.Truncate(size); err != nil {
		_ = fh.Close()
		return err
	}
	if err := fh.Sync(); err != nil {
		_ = fh.Close()
		return err
	}
	return fh.Close()
}

// restrictCopy keeps the copy readable by its owner only, like the marker.
func restrictCopy(path string) {
	for _, suffix := range []string{"", "-wal", "-shm"} {
		_ = os.Chmod(path+suffix, 0o600)
	}
}

type wireHeader struct {
	source                          Identity
	pageSize, pageCount, blockPages int
	hashes                          [][sha256.Size]byte
}

func readHeader(r io.Reader, wantBlockPages int) (wireHeader, error) {
	var h wireHeader
	var fixed [wireHeaderBytes]byte
	if _, err := io.ReadFull(r, fixed[:]); err != nil {
		return h, fmt.Errorf("replica: read header: %w", err)
	}
	if [4]byte(fixed[0:4]) != wireMagic {
		return h, errors.New("replica: bad stream magic")
	}
	if v := binary.BigEndian.Uint16(fixed[4:6]); v != ProtocolVersion {
		return h, fmt.Errorf("replica: source speaks protocol %d, this build %d", v, ProtocolVersion)
	}
	copy(h.source.ID[:], fixed[6:22])
	h.source.Generation = binary.BigEndian.Uint64(fixed[22:30])
	h.source.Epoch = binary.BigEndian.Uint32(fixed[30:34])
	h.pageSize = int(binary.BigEndian.Uint32(fixed[34:38]))
	h.pageCount = int(binary.BigEndian.Uint32(fixed[38:42]))
	h.blockPages = int(binary.BigEndian.Uint32(fixed[42:46]))
	n := int(binary.BigEndian.Uint32(fixed[46:50]))
	if h.source.ID == ([16]byte{}) || h.source.Generation == 0 || h.source.Epoch == 0 {
		return h, errors.New("replica: source sent no identity")
	}
	if h.pageSize < 512 || h.pageSize > MaxPageSize || h.pageSize&(h.pageSize-1) != 0 {
		return h, fmt.Errorf("replica: source page size %d is invalid", h.pageSize)
	}
	if h.pageCount < 1 || h.pageCount > MaxPageCount || int64(h.pageCount)*int64(h.pageSize) > MaxDatabaseBytes {
		return h, fmt.Errorf("replica: source size %d pages of %d bytes is out of range", h.pageCount, h.pageSize)
	}
	if h.blockPages != wantBlockPages || n != blocks(h.pageCount, h.blockPages) {
		return h, errors.New("replica: source block layout does not match the request")
	}
	h.hashes = make([][sha256.Size]byte, n)
	for i := range h.hashes {
		if _, err := io.ReadFull(r, h.hashes[i][:]); err != nil {
			return h, fmt.Errorf("replica: read hashes: %w", err)
		}
	}
	return h, nil
}

// apply reads one pass from r and applies it to the copy behind conn in one
// write transaction. accept (if not nil) vets the header before anything is
// written. Before anything is committed, every changed block must arrive
// complete and its pages must hash to the source's block hash; blocks the
// source did not send already hashed equal. Any bad stream rolls back.
func apply(ctx context.Context, conn *sql.Conn, local Manifest, accept func(wireHeader) error, r io.Reader) (Stats, wireHeader, error) {
	st := Stats{}
	h, err := readHeader(r, local.BlockPages)
	if err != nil {
		return st, h, err
	}
	if accept != nil {
		if err := accept(h); err != nil {
			return st, h, err
		}
	}
	st.PageCount = h.pageCount
	if local.PageCount > 0 && local.PageSize != h.pageSize {
		return st, h, ErrPageSize
	}
	differs := make([]bool, len(h.hashes))
	for i := range h.hashes {
		differs[i] = i >= len(local.Hashes) || local.Hashes[i] != h.hashes[i]
	}
	st.Truncated = local.PageCount > h.pageCount
	anyDiffers := false
	for _, d := range differs {
		anyDiffers = anyDiffers || d
	}
	if !anyDiffers && !st.Truncated {
		var num [4]byte
		if _, err := io.ReadFull(r, num[:]); err != nil || binary.BigEndian.Uint32(num[:]) != 0 {
			return st, h, errors.New("replica: source sent pages for an unchanged copy")
		}
		if local.PageCount != h.pageCount {
			return st, h, errors.New("replica: copy size differs but no block does")
		}
		return st, h, nil
	}
	if local.PageCount == 0 {
		if _, err := conn.ExecContext(ctx, fmt.Sprintf(`PRAGMA page_size = %d`, h.pageSize)); err != nil {
			return st, h, fmt.Errorf("replica: set page_size: %w", err)
		}
		if _, err := conn.ExecContext(ctx, `PRAGMA journal_mode = WAL`); err != nil {
			return st, h, fmt.Errorf("replica: set journal_mode: %w", err)
		}
	}
	if _, err := conn.ExecContext(ctx, `BEGIN IMMEDIATE`); err != nil {
		return st, h, fmt.Errorf("replica: begin write: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = conn.ExecContext(context.WithoutCancel(ctx), `ROLLBACK`)
		}
	}()

	// The stream must be exactly the pages of the changed blocks, in order.
	block, expect, blockLast := -1, 0, 0
	hasher := sha256.New()
	next := func() {
		for block++; block < len(differs) && !differs[block]; block++ {
		}
		if block < len(differs) {
			expect, blockLast = blockRange(block, h.blockPages, h.pageCount)
			hasher.Reset()
		} else {
			expect = -1
		}
	}
	next()
	var page1 []byte
	var num [4]byte
	for {
		if _, err := io.ReadFull(r, num[:]); err != nil {
			return st, h, fmt.Errorf("replica: read frame: %w", err)
		}
		pgno := int(binary.BigEndian.Uint32(num[:]))
		if pgno == 0 {
			break
		}
		if pgno != expect {
			return st, h, fmt.Errorf("replica: stream sent page %d, expected %d", pgno, expect)
		}
		data := make([]byte, h.pageSize)
		if _, err := io.ReadFull(r, data); err != nil {
			return st, h, fmt.Errorf("replica: read page %d: %w", pgno, err)
		}
		hashPage(hasher, pgno, data)
		st.PagesWritten++
		if pgno == 1 {
			page1 = data // written last: it carries the schema cookie and size
		} else if pgno == lockBytePage(h.pageSize) {
			// SQLite never stores data in the page holding the lock bytes
			// (byte offset 1 GiB) and refuses writes to it; it reads as
			// zeros on both sides.
		} else if _, err := conn.ExecContext(ctx, `INSERT INTO sqlite_dbpage(pgno, data) VALUES(?, ?)`, pgno, data); err != nil {
			return st, h, fmt.Errorf("replica: write page %d: %w", pgno, err)
		}
		if pgno == blockLast {
			if [sha256.Size]byte(hasher.Sum(nil)) != h.hashes[block] {
				return st, h, fmt.Errorf("replica: block %d does not match the source hash", block)
			}
			next()
		} else {
			expect++
		}
	}
	if expect != -1 {
		return st, h, fmt.Errorf("replica: stream ended before block %d was complete", block)
	}
	// Sets the database size to the source's page count: it truncates a
	// larger copy, and makes SQLite take pages written past the old end as
	// part of the database.
	if _, err := conn.ExecContext(ctx, `INSERT INTO sqlite_dbpage(pgno, data) VALUES(?, NULL)`, h.pageCount+1); err != nil {
		return st, h, fmt.Errorf("replica: set size to %d pages: %w", h.pageCount, err)
	}
	if page1 != nil {
		if err := checkPage1(page1, h.pageSize); err != nil {
			return st, h, err
		}
		if _, err := conn.ExecContext(ctx, `INSERT INTO sqlite_dbpage(pgno, data) VALUES(1, ?)`, page1); err != nil {
			return st, h, fmt.Errorf("replica: write page 1: %w", err)
		}
	}
	// Not cancellable: a cancel racing the commit could report failure for
	// a commit that happened. A commit error is treated as "may have
	// committed": the copy stays unverified until a pass verifies it.
	committed = true
	st.Changed = true
	if _, err := conn.ExecContext(context.WithoutCancel(ctx), `COMMIT`); err != nil {
		_, _ = conn.ExecContext(context.WithoutCancel(ctx), `ROLLBACK`)
		return st, h, fmt.Errorf("replica: commit: %w", err)
	}
	var busy, logFrames, done int
	if err := conn.QueryRowContext(context.WithoutCancel(ctx), `PRAGMA wal_checkpoint(TRUNCATE)`).Scan(&busy, &logFrames, &done); err == nil && busy == 0 && logFrames == done {
		st.checkpointed = true
	}
	return st, h, nil
}

// checkPage1 requires the database header of page 1 to agree with the pass:
// the SQLite magic, the page size, and WAL journal mode.
func checkPage1(p []byte, pageSize int) error {
	if len(p) < 100 || string(p[:16]) != "SQLite format 3\x00" {
		return errors.New("replica: source page 1 is not a SQLite header")
	}
	size := int(binary.BigEndian.Uint16(p[16:18]))
	if size == 1 {
		size = 65536
	}
	if size != pageSize || p[18] != 2 || p[19] != 2 {
		return errors.New("replica: source page 1 disagrees with the pass (page size or WAL mode)")
	}
	return nil
}

// verifyCommitted re-hashes the committed copy through a fresh connection and
// compares it with the source snapshot of the pass.
func verifyCommitted(ctx context.Context, path string, h wireHeader) error {
	db, err := sql.Open("sqlite", readOnlyDSN(path))
	if err != nil {
		return err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	got, err := localManifest(ctx, conn, h.blockPages)
	if err != nil {
		return err
	}
	if got.PageSize != h.pageSize || got.PageCount != h.pageCount || len(got.Hashes) != len(h.hashes) {
		return fmt.Errorf("replica: committed copy has %d pages of %d bytes, source %d of %d", got.PageCount, got.PageSize, h.pageCount, h.pageSize)
	}
	for i := range got.Hashes {
		if got.Hashes[i] != h.hashes[i] {
			return fmt.Errorf("replica: committed copy block %d differs from the source", i)
		}
	}
	return nil
}
