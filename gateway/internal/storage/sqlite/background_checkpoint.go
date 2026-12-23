package sqlite

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	modernc "modernc.org/sqlite"
)

const (
	// walCheckpointInterval is how long the background checkpointer rests
	// between two looks at the WAL. While a pass runs the write connection
	// cannot checkpoint, so the rest is also what lets its hard limit act when
	// the disk cannot keep up with the writes.
	walCheckpointInterval = time.Second
	// walCheckpointPasses bounds the passes of one look. Commits that land
	// during a pass leave a tail, and the WAL can only restart after a pass
	// without one. After the first passes they are short, and under dense
	// commits it takes several until one meets a gap.
	walCheckpointPasses = 10
	// walCheckpointMaxFailures in a row hand the checkpoints back to the write
	// connection.
	walCheckpointMaxFailures = 3
	// walCheckpointLogEvery is how many failures in a row pass between two log
	// lines: one a minute.
	walCheckpointLogEvery = int64(time.Minute / walCheckpointInterval)
	// walCheckpointPassLimit is how long a pass may run before writes stop at
	// the hard limit; see limitWAL.
	walCheckpointPassLimit = time.Minute
	// walCheckpointWait bounds a probe, and the wait for the write connection
	// when its threshold changes. The next look tries again.
	walCheckpointWait = 5 * time.Second
	// walCheckpointSlowStop is the wait in Close that is worth a log line.
	walCheckpointSlowStop = time.Second
)

// writeConnector opens the write connection. The driver drops a connection
// whose statement was interrupted, and a new one would start with SQLite's
// default wal_autocheckpoint, so the configured value goes into every open.
type writeConnector struct {
	driver.Connector
	dsn string
	wal atomic.Pointer[walSettings] // nil: the defaults
	// frozen: every new connection refuses writes (FreezeWrites).
	frozen atomic.Bool
}

// walSettings are the write connection's wal_autocheckpoint, in pages, and
// journal_size_limit, in bytes.
type walSettings struct{ pages, fileLimit int64 }

func newWriteConnector(dsn string) (*writeConnector, error) {
	base, err := modernc.NewConnector(dsn)
	if err != nil {
		return nil, err
	}
	return &writeConnector{Connector: base, dsn: dsn}, nil
}

func (c *writeConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.connect(ctx)
	if err != nil || !c.frozen.Load() {
		return conn, err
	}
	ex, ok := conn.(driver.ExecerContext)
	if !ok {
		_ = conn.Close()
		return nil, errWritesFrozen
	}
	if _, err := ex.ExecContext(ctx, "PRAGMA query_only = 1", nil); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return conn, nil
}

func (c *writeConnector) connect(ctx context.Context) (driver.Conn, error) {
	w := c.wal.Load()
	if w == nil {
		return c.Connector.Connect(ctx)
	}
	// Of two values for one pragma the driver does not promise which holds.
	limit := fmt.Sprintf("journal_size_limit%%3D%d", defaultJournalSizeLimitBytes)
	dsn := strings.Replace(c.dsn, limit, fmt.Sprintf("journal_size_limit%%3D%d", w.fileLimit), 1)
	base, err := modernc.NewConnector(fmt.Sprintf("%s&_pragma=wal_autocheckpoint(%d)", dsn, w.pages))
	if err != nil {
		return nil, err
	}
	return base.Connect(ctx)
}

// walCheckpointer copies the WAL back into the database on a connection of its
// own. It only runs PASSIVE checkpoints, which never wait for the writer or a
// reader and never make them wait for a lock. The disk is still shared: its
// fsyncs can slow other I/O.
//
// While it works, the write connection only checkpoints at hardLimit frames.
// After walCheckpointMaxFailures it gets the threshold pages back, until a pass
// succeeds again.
type walCheckpointer struct {
	store     *Store
	db        *sql.DB
	path      string // of the -wal file
	pages     int    // acts from this many WAL frames on
	hardLimit int    // the write connection's threshold, in frames
	sample    func() // runs right before every checkpoint; may be nil
	// passive runs one PASSIVE checkpoint. A field so tests can make it fail,
	// hang or panic.
	passive   func(context.Context) (busy bool, total, done int, err error)
	interval  time.Duration
	passLimit time.Duration
	poll      time.Duration // between two checks of limitWAL
	slowStop  time.Duration
	cancel    context.CancelFunc
	done      chan struct{}

	wake chan struct{}
	// owed asks for passes below the threshold until all is copied.
	owed atomic.Bool
	// handedBack: the write connection checkpoints at pages.
	handedBack atomic.Bool

	mu                        sync.Mutex
	runs, busyRuns, elsewhere int64
	failures, failedInARow    int64
	last, longest             time.Duration
	lastComplete              time.Time
	total, copied             int // WAL frames, and those in the database, when last seen
}

// StartBackgroundCheckpoint moves WAL checkpoints off the write connection
// until Close. Without it the commit that takes the WAL past
// wal_autocheckpoint copies the pages back and fsyncs the database while it
// holds the only write connection.
//
// The task checkpoints from pages WAL frames on. The writer checkpoints by
// itself only at hardLimit frames, or at pages again while the task fails.
// sample runs right before every checkpoint. path is the path given to Open. On
// an error the writer's threshold is unchanged and nothing runs.
func (s *Store) StartBackgroundCheckpoint(ctx context.Context, path string, pages, hardLimit int, sample func()) error {
	return s.startBackgroundCheckpoint(ctx, path, pages, hardLimit, sample, walCheckpointInterval)
}

func (s *Store) startBackgroundCheckpoint(ctx context.Context, path string, pages, hardLimit int, sample func(), interval time.Duration) error {
	if s.connector == nil {
		return errReadOnlyStore
	}
	if pages < 1 || pages >= hardLimit {
		return fmt.Errorf("background checkpoint at %d pages must be below the writer's %d", pages, hardLimit)
	}
	s.checkpointerMu.Lock() // also holds back Close
	defer s.checkpointerMu.Unlock()
	if s.closed {
		return errors.New("background checkpoint: the store is closed")
	}
	if s.checkpointer.Load() != nil {
		return errors.New("background checkpoint already started")
	}
	db, err := sql.Open("sqlite", sqliteDSN(path))
	if err != nil {
		return err
	}
	db.SetMaxOpenConns(1)
	runCtx, cancel := context.WithCancel(context.Background())
	c := &walCheckpointer{
		store: s, db: db, path: path + "-wal", pages: pages, hardLimit: hardLimit, sample: sample,
		interval: interval, passLimit: walCheckpointPassLimit, poll: walCheckpointInterval, slowStop: walCheckpointSlowStop,
		cancel: cancel, done: make(chan struct{}), wake: make(chan struct{}, 1),
	}
	c.passive = func(ctx context.Context) (bool, int, int, error) { return c.pragma(ctx, "PASSIVE") }
	c.total, c.copied, err = c.frames(ctx)
	if err == nil {
		err = s.SetWALAutoCheckpoint(ctx, hardLimit)
	}
	if err != nil {
		cancel()
		_ = db.Close()
		return err
	}
	s.checkpointer.Store(c)
	go c.run(runCtx)
	return nil
}

// stopBackgroundCheckpoint ends the task, closes its connection and refuses a
// later start. A copy under way is interrupted; an fsync under way is waited
// for.
func (s *Store) stopBackgroundCheckpoint() {
	s.checkpointerMu.Lock()
	defer s.checkpointerMu.Unlock()
	s.closed = true
	c := s.checkpointer.Load()
	if c == nil {
		return
	}
	c.cancel()
	<-c.done
}

// copySoon asks for passes until all that is in the WAL now is copied, whatever
// the threshold.
func (c *walCheckpointer) copySoon() {
	c.owed.Store(true)
	select {
	case c.wake <- struct{}{}:
	default:
	}
}

func (c *walCheckpointer) run(ctx context.Context) {
	defer close(c.done)
	defer c.db.Close()
	timer := time.NewTimer(c.interval)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		case <-c.wake:
		}
		c.look(ctx)
		timer.Reset(c.interval)
	}
}

// look checkpoints if needed and moves the writer's threshold when the task
// starts to fail or works again.
func (c *walCheckpointer) look(ctx context.Context) {
	passed, err := c.checkpoint(ctx)
	if ctx.Err() != nil {
		return // stopping
	}
	c.mu.Lock()
	if err != nil {
		c.failures++
		c.failedInARow++
	} else if passed {
		c.failedInARow = 0
	}
	n := c.failedInARow
	c.mu.Unlock()
	if err != nil && n%walCheckpointLogEvery == 1 {
		slog.Warn("background WAL checkpoint failed", "error", err, "failures_in_a_row", n)
	}
	switch handedBack := c.handedBack.Load(); {
	case !handedBack && n >= walCheckpointMaxFailures:
		if c.setWriter(ctx, c.pages) {
			c.handedBack.Store(true)
			slog.Error("background WAL checkpoints keep failing; the write connection checkpoints again", "pages", c.pages)
		}
	case handedBack && passed && err == nil:
		if c.setWriter(ctx, c.hardLimit) {
			c.handedBack.Store(false)
			slog.Info("background WAL checkpoints work again")
		}
	}
}

func (c *walCheckpointer) setWriter(ctx context.Context, pages int) bool {
	ctx, cancel := context.WithTimeout(ctx, walCheckpointWait)
	defer cancel()
	return c.store.SetWALAutoCheckpoint(ctx, pages) == nil
}

// checkpoint runs passes while the WAL is long enough and has frames left to
// copy, and reports whether one ran to its end. A panic is an error.
//
// The WAL cannot restart while frames are left to copy, and below its threshold
// the write connection copies none. So between two calls of sample the WAL
// restarts at most once, unless the write connection checkpoints as well; page
// tracking notices that and falls back to a full hash.
func (c *walCheckpointer) checkpoint(ctx context.Context) (passed bool, err error) {
	owed := c.owed.Swap(false)
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("panic: %v\n%s", r, debug.Stack())
		}
		if owed {
			c.owed.Store(true)
		}
	}()
	before := -1
	for i := 0; ; i++ {
		total, done, err := c.frames(ctx)
		if err != nil {
			return passed, err
		}
		if total < 0 { // a commit is under way: look again later
			return passed, nil
		}
		c.saw(total, done)
		if done >= total {
			owed = false
			return passed, nil
		}
		// done == before: an open read snapshot keeps the rest. Look again
		// later. After a hand-back any pass that works is wanted.
		if i == walCheckpointPasses || done == before || (total < c.pages && !owed && !c.handedBack.Load()) {
			return passed, nil
		}
		before = done
		if c.sample != nil {
			c.sample()
		}
		start := time.Now()
		busy, total, done, err := c.limitedPass(ctx)
		took := time.Since(start)
		if err != nil {
			return passed, err
		}
		c.mu.Lock()
		if busy { // another connection is checkpointing
			c.busyRuns++
			c.mu.Unlock()
			return passed, nil
		}
		c.runs++
		c.last, c.longest = took, max(c.longest, took)
		c.total, c.copied = total, done
		if done >= total {
			c.lastComplete = time.Now()
		}
		c.mu.Unlock()
		passed = true
		if total >= c.hardLimit {
			return true, nil // the rest lets the write connection checkpoint
		}
	}
}

// saw notes the state of the WAL and whether another connection checkpointed
// since the last time.
func (c *walCheckpointer) saw(total, done int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if total < c.total || done < c.copied { // restarted, which takes a complete copy
		if c.copied < c.total || done > 0 {
			c.elsewhere++
		}
	} else if done > c.copied {
		c.elsewhere++
	}
	c.total, c.copied = total, done
}

// limitedPass runs one pass. If it takes longer than passLimit, limitWAL bounds
// the WAL until it ends.
func (c *walCheckpointer) limitedPass(ctx context.Context) (busy bool, total, done int, err error) {
	running, end := context.WithCancel(context.Background())
	limited := make(chan struct{})
	timer := time.AfterFunc(c.passLimit, func() {
		defer close(limited)
		c.limitWAL(running)
	})
	defer func() {
		end()
		if !timer.Stop() {
			<-limited
		}
	}()
	return c.passive(ctx)
}

// limitWAL keeps the write connection from the hard limit on, until the pass
// ends. A pass that hangs in the disk cannot be interrupted, and nothing else
// can checkpoint meanwhile, so only stopping the writes bounds the WAL. Without
// the background task they would wait for the same disk. The write connection
// asks for the length itself: the file keeps its size when the WAL restarts.
func (c *walCheckpointer) limitWAL(running context.Context) {
	slog.Warn("background WAL checkpoint pass is slow", "running_for", c.passLimit)
	var conn *sql.Conn
	for {
		var err error
		if conn, err = c.store.db.Conn(running); err != nil {
			return // the pass ended
		}
		var busy, total, done int
		if err = conn.QueryRowContext(running, `PRAGMA wal_checkpoint(NOOP)`).Scan(&busy, &total, &done); err == nil && total >= c.hardLimit {
			break
		}
		_ = conn.Close()
		select {
		case <-running.Done():
			return
		case <-time.After(c.poll):
		}
	}
	hold := c.store.writeHolds.start("limitWAL")
	slog.Error("the WAL is at its limit and the background checkpoint pass has not ended; writes wait for it")
	<-running.Done()
	hold.stop()
	_ = conn.Close()
}

// frames returns the frames in the current WAL and how many of them are in the
// database already, or -1 while the WAL index is being written. NOOP copies
// nothing and takes no lock. A SQLite without it
// would run a PASSIVE checkpoint instead;
// TestBackgroundCheckpointProbeCopiesNothing guards that.
func (c *walCheckpointer) frames(ctx context.Context) (total, done int, err error) {
	ctx, cancel := context.WithTimeout(ctx, walCheckpointWait)
	defer cancel()
	_, total, done, err = c.pragma(ctx, "NOOP")
	return total, done, err
}

func (c *walCheckpointer) pragma(ctx context.Context, mode string) (busy bool, total, done int, err error) {
	err = c.db.QueryRowContext(ctx, `PRAGMA wal_checkpoint(`+mode+`)`).Scan(&busy, &total, &done)
	return busy, total, done, err
}

// WALCheckpointPrometheus renders the background checkpointer's metrics, or
// nothing when it was not started.
func (s *Store) WALCheckpointPrometheus() string {
	c := s.checkpointer.Load()
	if c == nil {
		return ""
	}
	var size int64
	if fi, err := os.Stat(c.path); err == nil {
		size = fi.Size()
	}
	active := 1
	if c.handedBack.Load() {
		active = 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	var complete float64
	if !c.lastComplete.IsZero() {
		complete = float64(c.lastComplete.UnixMilli()) / 1000
	}
	var out strings.Builder
	for _, m := range []struct{ name, kind, help, value string }{
		{"checkpoint_active", "gauge", "1 while the background task checkpoints the WAL, 0 while it fails and the write connection does it.", fmt.Sprint(active)},
		{"checkpoint_runs_total", "counter", "Background WAL checkpoint passes that ran.", fmt.Sprint(c.runs)},
		{"checkpoint_busy_total", "counter", "Background WAL checkpoint passes refused because another connection was checkpointing.", fmt.Sprint(c.busyRuns)},
		{"checkpoint_failures_total", "counter", "Background WAL checks or checkpoint passes that failed.", fmt.Sprint(c.failures)},
		{"checkpoint_elsewhere_total", "counter", "Times the background task found the WAL checkpointed by another connection, normally the write connection. Several between two looks count once.", fmt.Sprint(c.elsewhere)},
		{"checkpoint_last_seconds", "gauge", "Duration of the most recent background WAL checkpoint pass.", fmt.Sprintf("%.6f", c.last.Seconds())},
		{"checkpoint_max_seconds", "gauge", "Longest background WAL checkpoint pass since the process started.", fmt.Sprintf("%.6f", c.longest.Seconds())},
		{"checkpoint_last_complete_timestamp_seconds", "gauge", "When a background pass last copied everything committed before it, 0 if none did.", fmt.Sprintf("%.3f", complete)},
		{"frames", "gauge", "Frames (pages) in the WAL at the last check.", fmt.Sprint(c.total)},
		{"copied_frames", "gauge", "Frames of gateway_db_wal_frames already copied into the database.", fmt.Sprint(c.copied)},
		{"bytes", "gauge", "Size of the WAL file. The file can stay larger than the WAL after a restart.", fmt.Sprint(size)},
	} {
		fmt.Fprintf(&out, "# HELP gateway_db_wal_%s %s\n# TYPE gateway_db_wal_%s %s\ngateway_db_wal_%s %s\n", m.name, m.help, m.name, m.kind, m.name, m.value)
	}
	return out.String()
}
