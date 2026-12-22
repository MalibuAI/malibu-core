package sqlite

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"sync"
	"sync/atomic"
	"time"

	modernc "modernc.org/sqlite"
)

const (
	// walCheckpointInterval is how long the background checkpointer rests
	// between two looks at the WAL. While a pass runs the write connection
	// cannot checkpoint, so the rest is also what lets its backstop act, and
	// slow the writes down, when the disk cannot keep up with them.
	walCheckpointInterval = time.Second
	// walCheckpointPasses bounds the passes of one look. Commits that land
	// during a pass leave a tail, and the WAL can only restart after a pass
	// without one. The first pass copies the bulk, the second a short tail.
	// Under dense writes that leaves one again, so the last pass pauses the
	// writer: otherwise the WAL would grow to the backstop every time.
	walCheckpointPasses = 3
	// walCheckpointPause is the longest the last pass keeps the write
	// connection. It is enough to copy a short tail. A pass that takes longer
	// goes on without it, and at worst leaves a tail for the next look.
	walCheckpointPause = 100 * time.Millisecond
	// walCheckpointLogEvery is how many failures in a row pass between two log
	// lines: one a minute.
	walCheckpointLogEvery = int64(time.Minute / walCheckpointInterval)
)

// writeConnector opens the write connection. The driver drops a connection
// whose statement was interrupted, and a new one would start with SQLite's
// default wal_autocheckpoint, so the configured value goes into every open.
type writeConnector struct {
	driver.Connector
	dsn   string
	pages atomic.Int64 // 0: SQLite's default
}

func newWriteConnector(dsn string) (*writeConnector, error) {
	base, err := modernc.NewConnector(dsn)
	if err != nil {
		return nil, err
	}
	return &writeConnector{Connector: base, dsn: dsn}, nil
}

func (c *writeConnector) Connect(ctx context.Context) (driver.Conn, error) {
	n := c.pages.Load()
	if n == 0 {
		return c.Connector.Connect(ctx)
	}
	base, err := modernc.NewConnector(fmt.Sprintf("%s&_pragma=wal_autocheckpoint(%d)", c.dsn, n))
	if err != nil {
		return nil, err
	}
	return base.Connect(ctx)
}

// walCheckpointer copies the WAL back into the database on a connection of its
// own. It only runs PASSIVE checkpoints, which never wait for the writer or a
// reader and never make them wait for a lock. The disk is still shared: its
// fsyncs can slow other I/O.
type walCheckpointer struct {
	db     *sql.DB
	writer *sql.DB     // the store's write connection, for pauseWriter
	holds  *writeHolds // of the store
	path   string      // of the -wal file
	pages  int         // acts from this many WAL frames on
	sample func()      // runs right before every checkpoint; may be nil
	cancel context.CancelFunc
	done   chan struct{}

	mu             sync.Mutex
	runs, failures int64
	last, longest  time.Duration
	pagesLeft      int
	failedInARow   int64
}

// StartBackgroundCheckpoint moves WAL checkpoints off the write connection
// until Close, except for a pause of at most walCheckpointPause when commits
// keep leaving a tail. Without it the commit that takes the WAL past
// wal_autocheckpoint copies the pages back and fsyncs the database while it
// holds the only write connection.
//
// The task checkpoints from pages WAL frames on. The writer keeps its automatic
// checkpoint at backstop frames, so the WAL stays bounded if the task fails.
// sample runs right before every checkpoint. path is the path given to Open. On
// an error the writer's threshold is unchanged and nothing runs.
func (s *Store) StartBackgroundCheckpoint(ctx context.Context, path string, pages, backstop int, sample func()) error {
	return s.startBackgroundCheckpoint(ctx, path, pages, backstop, sample, walCheckpointInterval)
}

func (s *Store) startBackgroundCheckpoint(ctx context.Context, path string, pages, backstop int, sample func(), interval time.Duration) error {
	if pages < 1 || pages >= backstop {
		return fmt.Errorf("background checkpoint at %d pages must be below the writer's %d", pages, backstop)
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
	c := &walCheckpointer{db: db, writer: s.db, holds: &s.writeHolds, path: path + "-wal", pages: pages, sample: sample, cancel: cancel, done: make(chan struct{})}
	_, _, err = c.frames(ctx)
	if err == nil {
		err = s.SetWALAutoCheckpoint(ctx, backstop)
	}
	if err != nil {
		cancel()
		_ = db.Close()
		return err
	}
	s.checkpointer.Store(c)
	go c.run(runCtx, interval)
	return nil
}

// stopBackgroundCheckpoint ends the task and closes its connection. A copy
// under way is interrupted; an fsync under way is waited for.
func (s *Store) stopBackgroundCheckpoint() {
	if c := s.checkpointer.Load(); c != nil {
		c.cancel()
		<-c.done
	}
}

func (c *walCheckpointer) run(ctx context.Context, interval time.Duration) {
	defer close(c.done)
	defer c.db.Close()
	timer := time.NewTimer(interval)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			c.look(ctx)
			timer.Reset(interval)
		}
	}
}

// look checkpoints if the WAL is long enough and has frames left to copy.
//
// A pass runs only after frames reported something left. The WAL cannot restart
// while that is so, and nothing else checkpoints it below the backstop, so it
// restarts at most once between two calls of sample.
func (c *walCheckpointer) look(ctx context.Context) {
	copied := -1
	for i := 0; ; i++ {
		total, done, err := c.frames(ctx)
		if err != nil {
			c.failed(ctx, err)
			return
		}
		c.mu.Lock()
		c.pagesLeft = max(total-done, 0)
		// done == copied: an open read snapshot keeps the rest. Look again
		// later.
		stop := i == walCheckpointPasses || total < c.pages || done >= total || done == copied
		if stop {
			c.failedInARow = 0
		}
		c.mu.Unlock()
		if stop {
			return
		}
		copied = done
		if c.sample != nil {
			c.sample()
		}
		resume := func() {}
		if i == walCheckpointPasses-1 {
			resume = c.pauseWriter(ctx, walCheckpointPause)
		}
		start := time.Now()
		_, _, err = c.pragma(ctx, "PASSIVE")
		resume()
		if err != nil {
			c.failed(ctx, err)
			return
		}
		took := time.Since(start)
		c.mu.Lock()
		c.runs++
		c.last, c.longest = took, max(c.longest, took)
		c.mu.Unlock()
	}
}

// pauseWriter keeps the write connection until resume is called, but at most
// for limit.
func (c *walCheckpointer) pauseWriter(ctx context.Context, limit time.Duration) (resume func()) {
	conn, err := c.writer.Conn(ctx)
	if err != nil {
		return func() {} // stopping: the pass fails too
	}
	hold := c.holds.start("pauseWriter")
	var once sync.Once
	release := func() {
		once.Do(func() {
			_ = conn.Close()
			hold.stop()
		})
	}
	timer := time.AfterFunc(limit, release)
	return func() {
		timer.Stop()
		release()
	}
}

// frames returns the frames in the current WAL and how many of them are in the
// database already. NOOP copies nothing and takes no lock. A SQLite without it
// would run a PASSIVE checkpoint instead;
// TestBackgroundCheckpointProbeCopiesNothing guards that.
func (c *walCheckpointer) frames(ctx context.Context) (total, done int, err error) {
	return c.pragma(ctx, "NOOP")
}

func (c *walCheckpointer) pragma(ctx context.Context, mode string) (total, done int, err error) {
	var busy int
	err = c.db.QueryRowContext(ctx, `PRAGMA wal_checkpoint(`+mode+`)`).Scan(&busy, &total, &done)
	return total, done, err
}

// failed counts an error, and logs the first of a row and then one a minute.
func (c *walCheckpointer) failed(ctx context.Context, err error) {
	if ctx.Err() != nil {
		return // stopping
	}
	c.mu.Lock()
	c.failures++
	c.failedInARow++
	n := c.failedInARow
	c.mu.Unlock()
	if n%walCheckpointLogEvery == 1 {
		slog.Warn("background WAL checkpoint failed; the write connection checkpoints at its own threshold", "error", err, "failures_in_a_row", n)
	}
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
	c.mu.Lock()
	defer c.mu.Unlock()
	return fmt.Sprintf("# HELP gateway_db_wal_checkpoint_runs_total Background WAL checkpoint passes that ran.\n"+
		"# TYPE gateway_db_wal_checkpoint_runs_total counter\n"+
		"gateway_db_wal_checkpoint_runs_total %d\n"+
		"# HELP gateway_db_wal_checkpoint_failures_total Background WAL checks or checkpoint passes that failed.\n"+
		"# TYPE gateway_db_wal_checkpoint_failures_total counter\n"+
		"gateway_db_wal_checkpoint_failures_total %d\n"+
		"# HELP gateway_db_wal_checkpoint_last_seconds Duration of the most recent background WAL checkpoint pass.\n"+
		"# TYPE gateway_db_wal_checkpoint_last_seconds gauge\n"+
		"gateway_db_wal_checkpoint_last_seconds %.6f\n"+
		"# HELP gateway_db_wal_checkpoint_max_seconds Longest background WAL checkpoint pass since the process started.\n"+
		"# TYPE gateway_db_wal_checkpoint_max_seconds gauge\n"+
		"gateway_db_wal_checkpoint_max_seconds %.6f\n"+
		"# HELP gateway_db_wal_checkpoint_pages_left WAL pages not yet copied into the database at the last check.\n"+
		"# TYPE gateway_db_wal_checkpoint_pages_left gauge\n"+
		"gateway_db_wal_checkpoint_pages_left %d\n"+
		"# HELP gateway_db_wal_bytes Size of the WAL file. The file keeps its size when the WAL restarts.\n"+
		"# TYPE gateway_db_wal_bytes gauge\n"+
		"gateway_db_wal_bytes %d\n", c.runs, c.failures, c.last.Seconds(), c.longest.Seconds(), c.pagesLeft, size)
}
