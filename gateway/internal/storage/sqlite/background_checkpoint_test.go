package sqlite

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/replica"
)

// ckptHarness is a store with a background checkpointer that only acts when a
// test calls look.
type ckptHarness struct {
	store   *Store
	path    string
	c       *walCheckpointer
	probe   *walCheckpointer // reads the WAL's state on a connection of its own
	samples int
	sample  func()
}

func newCkptHarness(t *testing.T, pages, hardLimit int) *ckptHarness {
	t.Helper()
	ctx := context.Background()
	h := &ckptHarness{path: filepath.Join(t.TempDir(), "gateway.db")}
	var err error
	if h.store, err = Open(ctx, h.path); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.store.Close() })
	<-h.store.backfillDone // Open's backfill writes too
	if _, err := h.store.db.Exec(`CREATE TABLE ckpt_test(id INTEGER PRIMARY KEY, x BLOB)`); err != nil {
		t.Fatal(err)
	}
	if err := h.store.startBackgroundCheckpoint(ctx, h.path, pages, hardLimit, func() {
		h.samples++
		if h.sample != nil {
			h.sample()
		}
	}, time.Hour); err != nil {
		t.Fatal(err)
	}
	h.c = h.store.checkpointer.Load()
	db, err := sql.Open("sqlite", h.path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	db.SetMaxOpenConns(1)
	h.probe = &walCheckpointer{db: db}
	h.write(t, 1)
	if _, err := h.store.db.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
		t.Fatal(err)
	}
	h.c.total, h.c.copied = 0, 0
	return h
}

// write commits n rows, each in its own transaction.
func (h *ckptHarness) write(t *testing.T, n int) {
	t.Helper()
	for i := 0; i < n; i++ {
		if _, err := h.store.db.Exec(`INSERT INTO ckpt_test(x) VALUES(randomblob(1000))`); err != nil {
			t.Fatal(err)
		}
	}
}

func (h *ckptHarness) frames(t *testing.T) (total, done int) {
	t.Helper()
	total, done, err := h.probe.frames(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return total, done
}

// fill writes until the WAL has at least n frames.
func (h *ckptHarness) fill(t *testing.T, n int) {
	t.Helper()
	for total, _ := h.frames(t); total < n; total, _ = h.frames(t) {
		h.write(t, 1)
	}
}

// A SQLite that does not know NOOP runs a PASSIVE checkpoint for it.
func TestBackgroundCheckpointProbeCopiesNothing(t *testing.T) {
	h := newCkptHarness(t, 50, 400)
	h.write(t, 5)
	for i := 0; i < 3; i++ {
		if total, done := h.frames(t); total < 5 || done != 0 {
			t.Fatalf("probe %d: %d frames, %d copied; want none copied", i, total, done)
		}
	}
}

func TestBackgroundCheckpointThreshold(t *testing.T) {
	ctx := context.Background()
	h := newCkptHarness(t, 50, 400)
	h.fill(t, 40)
	h.c.look(ctx)
	if h.c.runs != 0 || h.samples != 0 {
		t.Fatalf("below the threshold: %d passes, %d samples", h.c.runs, h.samples)
	}
	h.fill(t, 50)
	h.c.look(ctx)
	if total, done := h.frames(t); h.c.runs != 1 || h.samples != 1 || total < 50 || done != total || h.c.copied != h.c.total || h.c.lastComplete.IsZero() {
		t.Fatalf("at the threshold: %d passes, %d samples, %d of %d frames copied", h.c.runs, h.samples, done, total)
	}
	// Nothing left to copy, though the WAL is still as long.
	h.c.look(ctx)
	if h.c.runs != 1 || h.samples != 1 {
		t.Fatalf("a copied WAL was checkpointed again: %d passes, %d samples", h.c.runs, h.samples)
	}
}

// The writer copies nothing itself: before each look no frame is in the
// database, and after it the writer restarts the WAL.
func TestBackgroundCheckpointKeepsTheWriterFree(t *testing.T) {
	h := newCkptHarness(t, 50, 400)
	for gen := 1; gen <= 10; gen++ {
		h.fill(t, 300) // well past the threshold
		if _, done := h.frames(t); done != 0 {
			t.Fatalf("generation %d: the writer copied %d frames", gen, done)
		}
		h.c.look(context.Background())
		h.write(t, 1)
		if total, _ := h.frames(t); total >= 50 {
			t.Fatalf("generation %d: the WAL did not restart, %d frames", gen, total)
		}
	}
	if h.c.runs != 10 || h.c.elsewhere != 0 {
		t.Fatalf("%d passes, want 10; %d checkpoints elsewhere, want 0", h.c.runs, h.c.elsewhere)
	}
}

// leaveTail makes the pass after it leave a tail: a snapshot holds the pass back
// while 3 more commits land. The returned func closes the snapshot.
func (h *ckptHarness) leaveTail(t *testing.T) func() {
	t.Helper()
	ro, err := OpenReadOnly(context.Background(), h.path)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := ro.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	var n int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM ckpt_test`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	h.write(t, 3)
	return func() { _ = tx.Rollback(); _ = ro.Close() }
}

// Commits during a pass leave a tail, which more passes of the same look copy,
// each after its own sample and none with the write connection.
func TestBackgroundCheckpointCopiesTheTail(t *testing.T) {
	for _, tails := range []int{1, walCheckpointPasses - 1, walCheckpointPasses} {
		h := newCkptHarness(t, 50, 4000)
		h.fill(t, 60)
		closeSnapshot := func() {}
		h.sample = func() {
			closeSnapshot()
			closeSnapshot = func() {}
			if h.samples <= tails {
				closeSnapshot = h.leaveTail(t)
			}
		}
		passive := h.c.passive
		h.c.passive = func(ctx context.Context) (bool, int, int, error) {
			if n := h.store.db.Stats().InUse; n != 0 {
				t.Fatal("the write connection is held during a pass")
			}
			return passive(ctx)
		}
		h.c.look(context.Background())
		closeSnapshot()
		want := min(tails+1, walCheckpointPasses)
		if total, done := h.frames(t); h.c.runs != int64(want) || h.samples != want || (done == total) != (tails < walCheckpointPasses) {
			t.Fatalf("%d tails: %d passes, %d samples, %d of %d frames copied", tails, h.c.runs, h.samples, done, total)
		}
	}
}

func TestBackgroundCheckpointWithAnOpenSnapshot(t *testing.T) {
	ctx := context.Background()
	h := newCkptHarness(t, 50, 400)
	h.fill(t, 20)
	ro, err := OpenReadOnly(ctx, h.path)
	if err != nil {
		t.Fatal(err)
	}
	defer ro.Close()
	tx, err := ro.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	count := func() (n int) {
		if err := tx.QueryRow(`SELECT COUNT(*) FROM ckpt_test`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	before := count()
	h.fill(t, 200)
	for look := int64(1); look <= 3; look++ { // a pass without progress ends the look
		h.c.look(ctx)
		if h.c.runs != look+1 || h.c.copied == h.c.total {
			t.Fatalf("look %d under a snapshot: %d passes, %d pages left", look, h.c.runs, h.c.total-h.c.copied)
		}
	}
	h.fill(t, 450) // past the hard limit: the writer cannot copy more either
	if _, done := h.frames(t); done > 20+5 {
		t.Fatalf("%d frames copied past the snapshot", done)
	}
	if n := count(); n != before {
		t.Fatalf("the snapshot changed: %d rows, then %d", before, n)
	}
	_ = tx.Rollback()
	h.c.look(ctx)
	if total, done := h.frames(t); done != total || h.c.copied != h.c.total {
		t.Fatalf("after the snapshot closed: %d of %d frames copied", done, total)
	}
}

// Without the task the writer's own checkpoint keeps the WAL bounded, also on a
// connection that replaced the first one.
func TestWriterHardLimitWithoutTheTask(t *testing.T) {
	ctx := context.Background()
	h := newCkptHarness(t, 50, 200)
	h.store.stopBackgroundCheckpoint()
	conn, err := h.store.db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	discardConn(conn)
	var pages int
	if err := h.store.db.QueryRow(`PRAGMA wal_autocheckpoint`).Scan(&pages); err != nil || pages != 200 {
		t.Fatalf("wal_autocheckpoint of a new write connection = %d, %v; want 200", pages, err)
	}
	longest, restarts, prev := 0, 0, 0
	for i := 0; i < 1500; i++ {
		h.write(t, 1)
		total, _ := h.frames(t)
		if total < prev {
			restarts++
		}
		longest, prev = max(longest, total), total
	}
	if longest < 200 || longest > 220 || restarts < 5 {
		t.Fatalf("longest WAL %d frames, %d restarts; want about 200 and several", longest, restarts)
	}
	if h.c.runs != 0 {
		t.Fatalf("the stopped task ran %d passes", h.c.runs)
	}
}

// Page tracking follows every WAL restart that background checkpoints allow,
// and the tracked manifest equals a full hash.
func TestReplicaTrackingSurvivesBackgroundCheckpoints(t *testing.T) {
	ctx := context.Background()
	h := newCkptHarness(t, 50, 400)
	h.write(t, 500)
	id, _, err := replica.StartGeneration(ctx, h.path)
	if err != nil {
		t.Fatal(err)
	}
	src := replica.NewSource(h.path, id)
	defer src.Close()
	h.sample = src.SampleWAL
	h.fill(t, 10) // the first hash needs a WAL to start from
	if err := src.FullHash(ctx, 0); err != nil {
		t.Fatal(err)
	}
	rng := rand.New(rand.NewSource(1))
	restarts, prev, sampled := 0, 0, false
	for i := 0; i < 8000; i++ {
		if _, err := h.store.db.Exec(`UPDATE ckpt_test SET x = randomblob(1000) WHERE id = ?`, 1+rng.Intn(500)); err != nil {
			t.Fatal(err)
		}
		total, _ := h.frames(t)
		if total < prev {
			restarts++
			sampled = false
		}
		prev = total
		// Stands in for the source's own sampler: one read in each generation,
		// early and late in turn. Without the sample before each checkpoint the
		// late one finds the early one's place overwritten.
		if !sampled && total >= 5+25*(restarts%2) {
			src.SampleWAL()
			sampled = true
		}
		if rng.Intn(10) == 0 {
			h.c.look(ctx)
		}
		if i%2000 == 1999 { // compares the tracked pages with a full hash
			if err := src.FullHash(ctx, 0); err != nil {
				t.Fatal(err)
			}
		}
	}
	st := src.TrackingStats()
	for why, n := range st.Losses {
		if n != 0 {
			t.Errorf("tracking lost %d times: %s", n, why)
		}
	}
	if _, _, full := src.HashStats(); full != 5 || !st.Tracking || st.Mismatches != 0 || restarts < 50 {
		t.Fatalf("%d full hashes, %d restarts, %+v", full, restarts, st)
	}
}

func TestBackgroundCheckpointStartAndStop(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "gateway.db")
	store, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	if store.WALCheckpointPrometheus() != "" {
		t.Error("metrics without a background checkpointer")
	}
	if err := store.StartBackgroundCheckpoint(ctx, path, 400, 400, nil); err == nil {
		t.Error("a hard limit at the threshold was accepted")
	}
	if err := store.StartBackgroundCheckpoint(ctx, path, 100, maxWALAutoCheckpoint+1, nil); err == nil {
		t.Error("a hard limit above the maximum was accepted")
	}
	var pages int
	if err := store.db.QueryRow(`PRAGMA wal_autocheckpoint`).Scan(&pages); err != nil || pages != 1000 || store.checkpointer.Load() != nil {
		t.Errorf("after a failed start: wal_autocheckpoint %d, %v", pages, err)
	}
	if err := store.StartBackgroundCheckpoint(ctx, path, 100, 400, nil); err != nil {
		t.Fatal(err)
	}
	if err := store.StartBackgroundCheckpoint(ctx, path, 100, 400, nil); err == nil {
		t.Error("a second start was accepted")
	}
	c := store.checkpointer.Load()
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-c.done:
	default:
		t.Error("Close returned before the task ended")
	}
	if err := c.db.Ping(); err == nil {
		t.Error("the task's connection is still open")
	}
	// SQLite removes the WAL when the last connection closes.
	if _, err := os.Stat(path + "-wal"); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a connection was left open: stat -wal = %v", err)
	}
	if err := store.Close(); err != nil {
		t.Errorf("second Close: %v", err)
	}
	if err := store.StartBackgroundCheckpoint(ctx, path, 100, 400, nil); err == nil {
		t.Error("a start after Close was accepted")
	}
}

// The task looks on its own, again after a pass, until Close.
func TestBackgroundCheckpointLooksOnItsOwn(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "gateway.db")
	store, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err := store.startBackgroundCheckpoint(ctx, path, 1, 12288, nil, time.Millisecond); err != nil {
		t.Fatal(err)
	}
	c := store.checkpointer.Load()
	runs := func() int64 {
		c.mu.Lock()
		defer c.mu.Unlock()
		return c.runs
	}
	for i := 0; i < 3; i++ {
		before := runs()
		createAccount(t, store, "acct_ckpt_"+string(rune('a'+i)))
		for deadline := time.Now().Add(time.Minute); runs() == before; time.Sleep(time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("write %d was never checkpointed", i)
			}
		}
	}
}

// Close during a look waits for it, and the pass it cuts off is no failure.
func TestBackgroundCheckpointCloseDuringALook(t *testing.T) {
	h := newCkptHarness(t, 50, 400)
	h.fill(t, 60)
	_ = h.probe.db.Close()
	c := h.c
	ctx := contextOf(c)
	h.sample = c.cancel // what Close does first
	c.look(ctx)
	if err := h.store.Close(); err != nil {
		t.Fatal(err)
	}
	if c.runs != 0 || c.failures != 0 {
		t.Fatalf("%d passes, %d failures after a stop", c.runs, c.failures)
	}
}

// contextOf returns a context that ends when c is stopped.
func contextOf(c *walCheckpointer) context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	stop := c.cancel
	c.cancel = func() { cancel(); stop() }
	return ctx
}

func TestBackgroundCheckpointFailuresAreCountedNotFlooded(t *testing.T) {
	h := newCkptHarness(t, 50, 400)
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	defer slog.SetDefault(prev)
	_ = h.c.db.Close()
	for i := int64(0); i < 2*walCheckpointLogEvery; i++ {
		h.c.look(context.Background())
	}
	if n := strings.Count(logs.String(), "background WAL checkpoint failed"); h.c.failures != 2*walCheckpointLogEvery || n != 2 {
		t.Fatalf("%d failures, %d log lines; want %d and 2", h.c.failures, n, 2*walCheckpointLogEvery)
	}
}

// eventually waits for something another goroutine does.
func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(time.Minute); !ok(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("never happened: %s", what)
		}
	}
}

// writerPages returns the write connection's own checkpoint threshold.
func (h *ckptHarness) writerPages(t *testing.T) (pages int) {
	t.Helper()
	if err := h.store.db.QueryRow(`PRAGMA wal_autocheckpoint`).Scan(&pages); err != nil {
		t.Fatal(err)
	}
	return pages
}

// The prune wakes the task, which copies everything whatever the threshold.
func TestPruneCheckpointWakesTheTask(t *testing.T) {
	h := newCkptHarness(t, 300, 4000)
	h.fill(t, 60)
	if err := h.store.checkpointDemandPruneWALPassive(context.Background()); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the task copied the WAL", func() bool {
		total, done := h.frames(t)
		return done == total
	})
	if n := heldBy(h.store, "checkpointDemandPruneWALPassive").total; n != 0 {
		t.Fatalf("the prune held the write connection for %s", n)
	}
}

// A failed or cut-off pass still owes the prune's checkpoint.
func TestPruneCheckpointIsOwedUntilDone(t *testing.T) {
	ctx := context.Background()
	h := newCkptHarness(t, 300, 4000)
	h.fill(t, 60)
	closeSnapshot := h.leaveTail(t)
	h.c.owed.Store(true)
	passive := h.c.passive
	h.c.passive = func(context.Context) (bool, int, int, error) { return false, 0, 0, errors.New("disk") }
	h.c.look(ctx)
	h.c.passive = passive
	h.c.look(ctx)
	if total, done := h.frames(t); done == 0 || done == total || !h.c.owed.Load() {
		t.Fatalf("under a snapshot: %d of %d frames copied, owed %v", done, total, h.c.owed.Load())
	}
	closeSnapshot()
	h.c.look(ctx)
	if total, done := h.frames(t); done != total || h.c.owed.Load() {
		t.Fatalf("%d of %d frames copied, owed %v", done, total, h.c.owed.Load())
	}
	h.write(t, 1)
	runs := h.c.runs
	h.c.look(ctx)
	if h.c.runs != runs {
		t.Fatal("a pass below the threshold that nobody asked for")
	}
}

// A snapshot that closes over a backlog leaves it to the task: the commits
// before the next look copy nothing.
func TestSnapshotBacklogIsNotCopiedByTheWriter(t *testing.T) {
	ctx := context.Background()
	h := newCkptHarness(t, 50, 4000)
	closeSnapshot := h.leaveTail(t)
	h.fill(t, 1500) // 30 times the threshold
	h.c.look(ctx)
	_, before := h.frames(t)
	closeSnapshot()
	h.write(t, 200)
	if total, done := h.frames(t); done != before || total < 1500 {
		t.Fatalf("the writer checkpointed: %d frames copied, then %d of %d", before, done, total)
	}
	h.c.look(ctx)
	if total, done := h.frames(t); done != total || h.c.elsewhere != 0 {
		t.Fatalf("the task copied %d of %d frames, %d checkpoints elsewhere", done, total, h.c.elsewhere)
	}
}

// After repeated failures, panics included, the write connection checkpoints at
// the threshold again, and WAL and prune are its own. A pass that works undoes
// that.
func TestWriterCheckpointsWhileTheTaskFails(t *testing.T) {
	ctx := context.Background()
	for name, fail := range map[string]func(context.Context) (bool, int, int, error){
		"error": func(context.Context) (bool, int, int, error) { return false, 0, 0, errors.New("disk") },
		"panic": func(context.Context) (bool, int, int, error) { panic("bug") },
	} {
		t.Run(name, func(t *testing.T) {
			h := newCkptHarness(t, 100, 4000)
			h.fill(t, 150)
			passive := h.c.passive
			h.c.passive = fail
			for i := 1; i <= walCheckpointMaxFailures; i++ {
				if n := h.writerPages(t); n != 4000 {
					t.Fatalf("threshold %d after %d failures", n, i-1)
				}
				h.c.look(ctx)
			}
			if n := h.writerPages(t); n != 100 || !strings.Contains(h.store.WALCheckpointPrometheus(), "\ngateway_db_wal_checkpoint_active 0\n") {
				t.Fatalf("threshold %d after %d failures, want 100 and active 0", n, walCheckpointMaxFailures)
			}
			conn, err := h.store.db.Conn(ctx)
			if err != nil {
				t.Fatal(err)
			}
			discardConn(conn)
			if n := h.writerPages(t); n != 100 {
				t.Fatalf("threshold %d on a new write connection, want 100", n)
			}
			for i := 0; i < 500; i++ {
				h.write(t, 1)
				if total, _ := h.frames(t); total > 170 {
					t.Fatalf("the WAL grew to %d frames", total)
				}
				if i%50 == 0 {
					h.c.look(ctx)
				}
			}
			if h.c.elsewhere == 0 {
				t.Fatal("the writer's checkpoints were not noticed")
			}
			if err := h.store.checkpointDemandPruneWALPassive(ctx); err != nil {
				t.Fatal(err)
			}
			if total, done := h.frames(t); done != total {
				t.Fatalf("the prune copied %d of %d frames", done, total)
			}

			h.write(t, 1)
			h.c.passive = passive
			h.c.look(ctx)
			if n := h.writerPages(t); n != 4000 || h.c.handedBack.Load() || h.c.failedInARow != 0 {
				t.Fatalf("threshold %d after a good pass, want 4000", n)
			}
		})
	}
}

// Nothing can checkpoint while a pass hangs, so at the limit the writes wait.
func TestHungPassStopsWritesAtTheLimit(t *testing.T) {
	h := newCkptHarness(t, 50, 4000)
	h.fill(t, 60)
	h.c.passLimit, h.c.poll = time.Millisecond, time.Millisecond
	passive := h.c.passive
	hang := make(chan struct{})
	h.c.passive = func(ctx context.Context) (bool, int, int, error) { <-hang; return passive(ctx) }
	look := func() chan struct{} {
		done := make(chan struct{})
		go func() { defer close(done); h.c.look(context.Background()) }()
		return done
	}

	// Below the limit a slow pass leaves the writer alone.
	done := look()
	h.write(t, 20)
	close(hang)
	<-done
	if n := heldBy(h.store, "limitWAL").total; n != 0 {
		t.Fatal("writes were stopped below the limit")
	}

	h.write(t, 1) // restarts the WAL, which is copied
	h.fill(t, 60)
	h.c.hardLimit = 60
	hang = make(chan struct{})
	done = look()
	eventually(t, "the write connection is held", func() bool { return h.store.db.Stats().InUse == 1 })
	wrote := make(chan error, 1)
	waits := h.store.db.Stats().WaitCount
	go func() {
		_, err := h.store.db.Exec(`INSERT INTO ckpt_test(x) VALUES(1)`)
		wrote <- err
	}()
	eventually(t, "the write waits", func() bool { return h.store.db.Stats().WaitCount > waits })
	select {
	case err := <-wrote:
		t.Fatalf("a write got through: %v", err)
	default:
	}
	close(hang)
	<-done
	if err := <-wrote; err != nil {
		t.Fatal(err)
	}
	if n := heldBy(h.store, "limitWAL").total; n == 0 {
		t.Fatal("the hold was not recorded")
	}
}

// At the hard limit a look ends after one pass, so the write connection can
// checkpoint during the rest.
func TestLookEndsAtTheHardLimit(t *testing.T) {
	h := newCkptHarness(t, 50, 4000)
	h.c.hardLimit = 60
	h.fill(t, 60)
	passes := 0
	passive := h.c.passive
	h.c.passive = func(ctx context.Context) (bool, int, int, error) {
		passes++
		h.write(t, 1) // a commit during every pass leaves a tail
		_, total, done, err := passive(ctx)
		return false, total, done - 1, err
	}
	h.c.look(context.Background())
	if passes != 1 {
		t.Fatalf("%d passes at the hard limit, want 1", passes)
	}
}

// A pass that finds another connection checkpointing is no pass.
func TestBusyPassIsCountedApart(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	h := newCkptHarness(t, 50, 4000)
	h.fill(t, 60)
	closeSnapshot := h.leaveTail(t)
	h.c.look(ctx) // real passes, so that there are values to keep
	runs, last, longest := h.c.runs, h.c.last, h.c.longest
	if runs == 0 || h.c.busyRuns != 0 {
		t.Fatalf("alone: %d passes, %d busy; want some and none", runs, h.c.busyRuns)
	}
	other, err := sql.Open("sqlite", h.path+"?_pragma=busy_timeout(600000)")
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	ended := make(chan struct{})
	go func() { // keeps the checkpoint lock while it waits for the snapshot
		defer close(ended)
		for ctx.Err() == nil { // refused at once while the probe checkpoints
			_, _ = other.ExecContext(ctx, `PRAGMA wal_checkpoint(RESTART)`)
		}
	}()
	defer func() { cancel(); closeSnapshot(); <-ended }()
	// A look can make several passes. If it began before the lock is held, a
	// real pass could come before the busy one.
	eventually(t, "the other connection holds the checkpoint lock", func() bool {
		busy, _, _, err := h.probe.pragma(ctx, "PASSIVE")
		if err != nil {
			t.Fatal(err)
		}
		return busy
	})
	h.c.look(ctx)
	if h.c.busyRuns != 1 {
		t.Fatalf("%d busy passes, want 1", h.c.busyRuns)
	}
	if h.c.runs != runs || h.c.last != last || h.c.longest != longest || h.c.failures != 0 {
		t.Fatalf("a busy pass changed runs %d to %d, last %s to %s, longest %s to %s, or failures %d", runs, h.c.runs, last, h.c.last, longest, h.c.longest, h.c.failures)
	}
}

func TestCheckpointSettingsOnAReadOnlyStore(t *testing.T) {
	ctx := context.Background()
	h := newCkptHarness(t, 50, 4000)
	ro, err := OpenReadOnly(ctx, h.path)
	if err != nil {
		t.Fatal(err)
	}
	defer ro.Close()
	if err := ro.SetWALAutoCheckpoint(ctx, 4000); !errors.Is(err, errReadOnlyStore) {
		t.Errorf("SetWALAutoCheckpoint: %v", err)
	}
	if err := ro.StartBackgroundCheckpoint(ctx, h.path, 50, 4000, nil); !errors.Is(err, errReadOnlyStore) {
		t.Errorf("StartBackgroundCheckpoint: %v", err)
	}
}

// Starts that race with Close and each other leave at most one task, and none
// behind Close.
func TestBackgroundCheckpointStartAgainstClose(t *testing.T) {
	ctx := context.Background()
	for i := 0; i < 10; i++ {
		path := filepath.Join(t.TempDir(), "gateway.db")
		store, err := Open(ctx, path)
		if err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		var started atomic.Int64
		for j := 0; j < 2; j++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if store.StartBackgroundCheckpoint(ctx, path, 100, 4000, nil) == nil {
					started.Add(1)
				}
			}()
		}
		if err := store.Close(); err != nil {
			t.Fatal(err)
		}
		wg.Wait()
		c := store.checkpointer.Load()
		if n := started.Load(); n > 1 || (n == 1) != (c != nil) {
			t.Fatalf("%d starts succeeded", n)
		}
		if c != nil {
			select {
			case <-c.done:
			default:
				t.Fatal("a task outlived Close")
			}
		}
	}
}

func TestSlowStopIsLogged(t *testing.T) {
	h := newCkptHarness(t, 50, 4000)
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	defer slog.SetDefault(prev)
	h.c.slowStop = 0
	_ = h.probe.db.Close()
	if err := h.store.Close(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(logs.String(), "closing the database was slow") {
		t.Fatalf("logs: %s", logs.String())
	}
}

// Page tracking reads on in a WAL past its 64 MiB limit. Only when it was lost
// there, it starts again after the WAL has restarted.
func TestReplicaTrackingAbove64MiBOfWAL(t *testing.T) {
	ctx := context.Background()
	h := newCkptHarness(t, 4000, maxWALAutoCheckpoint)
	id, _, err := replica.StartGeneration(ctx, h.path)
	if err != nil {
		t.Fatal(err)
	}
	h.write(t, 1)
	src := replica.NewSource(h.path, id)
	defer src.Close()
	if err := src.FullHash(ctx, 0); err != nil {
		t.Fatal(err)
	}
	for total := 0; total < 18000; total, _ = h.frames(t) {
		if _, err := h.store.db.Exec(`INSERT INTO ckpt_test(x) VALUES(randomblob(4000000))`); err != nil {
			t.Fatal(err)
		}
		src.SampleWAL()
	}
	if err := src.FullHash(ctx, 0); err != nil {
		t.Fatal(err)
	}
	stillTracked := func(when string) {
		t.Helper()
		st := src.TrackingStats()
		for reason, n := range st.Losses {
			if n != 0 {
				t.Errorf("%s: tracking lost %d times: %s", when, n, reason)
			}
		}
		if !st.Tracking || st.Mismatches != 0 {
			t.Fatalf("%s: %+v", when, st)
		}
	}
	stillTracked("in a WAL past 64 MiB")

	lost := replica.NewSource(h.path, id) // knows nothing, like after a loss
	defer lost.Close()
	if err := lost.FullHash(ctx, 0); err != nil {
		t.Fatal(err)
	}
	if lost.TrackingStats().Tracking {
		t.Fatal("tracking started in a WAL past 64 MiB; the comments and the spec say it cannot")
	}
	h.c.look(ctx)
	src.SampleWAL()
	h.write(t, 2) // restarts the WAL
	if total, _ := h.frames(t); total > 100 {
		t.Fatalf("%d frames, the WAL did not restart", total)
	}
	if fi, err := os.Stat(h.path + "-wal"); err != nil || fi.Size() <= 64<<20 {
		t.Fatalf("the file was cut: %v %v", fi, err)
	}
	if err := src.FullHash(ctx, 0); err != nil {
		t.Fatal(err)
	}
	stillTracked("after the restart")
	if err := lost.FullHash(ctx, 0); err != nil {
		t.Fatal(err)
	}
	if st := lost.TrackingStats(); !st.Tracking {
		t.Fatalf("tracking did not start again after the WAL restarted: %+v", st)
	}
}

func TestWALCheckpointPrometheus(t *testing.T) {
	h := newCkptHarness(t, 50, 400)
	h.fill(t, 60)
	h.c.look(context.Background())
	out := h.store.WALCheckpointPrometheus()
	for _, want := range []string{
		"gateway_db_wal_checkpoint_runs_total 1",
		"gateway_db_wal_checkpoint_failures_total 0",
		"gateway_db_wal_checkpoint_last_seconds 0.",
		"gateway_db_wal_checkpoint_max_seconds 0.",
		"gateway_db_wal_checkpoint_active 1",
		"gateway_db_wal_checkpoint_busy_total 0",
		"gateway_db_wal_checkpoint_elsewhere_total 0",
		"gateway_db_wal_checkpoint_last_complete_timestamp_seconds 1",
		fmt.Sprintf("gateway_db_wal_frames %d", h.c.total),
		fmt.Sprintf("gateway_db_wal_copied_frames %d", h.c.total),
		"gateway_db_wal_bytes ",
	} {
		if !strings.Contains(out, "\n"+want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	if strings.Contains(out, "gateway_db_wal_bytes 0\n") {
		t.Error("WAL size is 0")
	}
}
