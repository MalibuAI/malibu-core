package sqlite

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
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

func newCkptHarness(t *testing.T, pages, backstop int) *ckptHarness {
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
	if err := h.store.startBackgroundCheckpoint(ctx, h.path, pages, backstop, func() {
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
	if total, done := h.frames(t); h.c.runs != 1 || h.samples != 1 || total < 50 || done != total || h.c.pagesLeft != 0 {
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
	if h.c.runs != 10 {
		t.Fatalf("%d passes, want 10", h.c.runs)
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
// each after its own sample. Only the last pass pauses the writer.
func TestBackgroundCheckpointCopiesTheTail(t *testing.T) {
	for _, tails := range []int{1, 2} {
		h := newCkptHarness(t, 50, 400)
		h.fill(t, 60)
		closeSnapshot := func() {}
		h.sample = func() {
			closeSnapshot()
			closeSnapshot = func() {}
			if h.samples <= tails {
				closeSnapshot = h.leaveTail(t)
			}
		}
		h.c.look(context.Background())
		want := tails + 1
		if total, done := h.frames(t); h.c.runs != int64(want) || h.samples != want || done != total {
			t.Fatalf("%d tails: %d passes, %d samples, %d of %d frames copied", tails, h.c.runs, h.samples, done, total)
		}
		if paused := heldBy(h.store, "pauseWriter").total > 0; paused != (want == walCheckpointPasses) {
			t.Fatalf("%d tails: writer paused = %v", tails, paused)
		}
		if n := h.store.db.Stats().InUse; n != 0 {
			t.Fatalf("%d tails: the write connection is still held", tails)
		}
	}
}

// The pause ends with the pass, or by itself when the pass takes long.
func TestBackgroundCheckpointPauseIsBounded(t *testing.T) {
	ctx := context.Background()
	h := newCkptHarness(t, 50, 400)
	inUse := func() int { return h.store.db.Stats().InUse }
	resume := h.c.pauseWriter(ctx, time.Hour)
	if inUse() != 1 {
		t.Fatal("the writer is not paused")
	}
	resume()
	if inUse() != 0 {
		t.Fatal("the writer is still paused")
	}
	resume = h.c.pauseWriter(ctx, time.Millisecond)
	h.write(t, 1) // waits until the pause ends by itself
	resume()
	stopped, cancel := context.WithCancel(ctx)
	cancel()
	h.c.pauseWriter(stopped, time.Hour)()
	if inUse() != 0 {
		t.Fatal("the write connection is still held")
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
		if h.c.runs != look+1 || h.c.pagesLeft == 0 {
			t.Fatalf("look %d under a snapshot: %d passes, %d pages left", look, h.c.runs, h.c.pagesLeft)
		}
	}
	h.fill(t, 450) // past the backstop: the writer cannot copy more either
	if _, done := h.frames(t); done > 20+5 {
		t.Fatalf("%d frames copied past the snapshot", done)
	}
	if n := count(); n != before {
		t.Fatalf("the snapshot changed: %d rows, then %d", before, n)
	}
	_ = tx.Rollback()
	h.c.look(ctx)
	if total, done := h.frames(t); done != total || h.c.pagesLeft != 0 {
		t.Fatalf("after the snapshot closed: %d of %d frames copied", done, total)
	}
}

// Without the task the writer's own checkpoint keeps the WAL bounded, also on a
// connection that replaced the first one.
func TestWriterBackstopWithoutTheTask(t *testing.T) {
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
		t.Error("a backstop at the threshold was accepted")
	}
	if err := store.StartBackgroundCheckpoint(ctx, path, 100, 20000, nil); err == nil {
		t.Error("a backstop above the limit was accepted")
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

// The prune leaves the checkpoint to the task.
func TestPruneCheckpointLeftToTheTask(t *testing.T) {
	h := newCkptHarness(t, 50, 400)
	h.fill(t, 60)
	if err := h.store.checkpointDemandPruneWALPassive(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, done := h.frames(t); done != 0 {
		t.Fatalf("the prune copied %d frames on the write connection", done)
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
		"gateway_db_wal_checkpoint_pages_left 0",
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
