package replica

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"math/rand"
	"os"
	"path/filepath"
	"testing"

	_ "modernc.org/sqlite"
)

func openWALTestDB(t *testing.T) (*sql.DB, string) {
	t.Helper()
	p := filepath.Join(t.TempDir(), "test.db")
	db, err := sql.Open("sqlite", writableDSN(p))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(`PRAGMA journal_mode = WAL; PRAGMA wal_autocheckpoint = 10000; CREATE TABLE t (id INTEGER PRIMARY KEY, v BLOB);`); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 200; i++ {
		if _, err := db.Exec(`INSERT INTO t (id, v) VALUES (?, randomblob(500))`, i); err != nil {
			t.Fatal(err)
		}
	}
	return db, p
}

func TestWALAnchorAndDeltaSingleUpdate(t *testing.T) {
	db, p := openWALTestDB(t)
	walPath := p + "-wal"
	a0 := readWALAnchor(walPath, 4096)
	if !a0.valid || a0.frameCount == 0 {
		t.Fatalf("expected valid non-empty WAL anchor, got %+v", a0)
	}
	if _, err := db.Exec(`UPDATE t SET v = randomblob(500) WHERE id = 100`); err != nil {
		t.Fatal(err)
	}
	dirty, a1, _, ok := scanWALDelta(walPath, a0)
	if !ok {
		t.Fatal("scanWALDelta returned ok=false after single update")
	}
	if !a1.valid || a1.frameCount <= a0.frameCount {
		t.Fatalf("expected frameCount advance (%d -> %d)", a0.frameCount, a1.frameCount)
	}
	if len(dirty) == 0 || len(dirty) > 5 {
		t.Fatalf("expected 1..5 dirty pages for single-row update, got %v", dirty)
	}
	// No new writes: delta should be empty and still ok.
	dirty2, a2, _, ok := scanWALDelta(walPath, a1)
	if !ok || len(dirty2) != 0 || a2.frameCount != a1.frameCount {
		t.Fatalf("expected empty no-op delta, got ok=%v dirty=%v anchor=%+v", ok, dirty2, a2)
	}
}

func TestWALDeltaIgnoresRollbackAndCatchesOverwrite(t *testing.T) {
	db, p := openWALTestDB(t)
	walPath := p + "-wal"
	a0 := readWALAnchor(walPath, 4096)
	if !a0.valid {
		t.Fatal("expected valid anchor")
	}
	tx, err := db.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(`UPDATE t SET v = randomblob(500) WHERE id = 10`); err != nil {
		t.Fatal(err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	dirty, a1, _, ok := scanWALDelta(walPath, a0)
	if !ok {
		t.Fatal("scanWALDelta failed after rollback")
	}
	if len(dirty) != 0 || a1.frameCount != a0.frameCount {
		t.Fatalf("rollback must not advance anchor or report dirty pages: dirty=%v a0=%d a1=%d", dirty, a0.frameCount, a1.frameCount)
	}
	if _, err := db.Exec(`UPDATE t SET v = randomblob(500) WHERE id = 180`); err != nil {
		t.Fatal(err)
	}
	dirty, a2, _, ok := scanWALDelta(walPath, a1)
	if !ok || len(dirty) == 0 || a2.frameCount <= a1.frameCount {
		t.Fatalf("subsequent commit after rollback must be detected: ok=%v dirty=%v a1=%d a2=%d", ok, dirty, a1.frameCount, a2.frameCount)
	}
}

func TestWALDeltaCheckpoints(t *testing.T) {
	db, p := openWALTestDB(t)
	walPath := p + "-wal"
	a0 := readWALAnchor(walPath, 4096)
	if !a0.valid {
		t.Fatal("expected valid anchor")
	}
	// Hold a reader open so PASSIVE checkpoint leaves existing frames intact.
	reader, err := sql.Open("sqlite", readOnlyDSN(p))
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	rtx, err := reader.BeginTx(context.Background(), &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	var cnt int
	if err := rtx.QueryRow(`SELECT COUNT(*) FROM t`).Scan(&cnt); err != nil {
		_ = rtx.Rollback()
		t.Fatal(err)
	}
	if _, err := db.Exec(`PRAGMA wal_checkpoint(PASSIVE)`); err != nil {
		_ = rtx.Rollback()
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE t SET v = randomblob(500) WHERE id = 42`); err != nil {
		_ = rtx.Rollback()
		t.Fatal(err)
	}
	dirty, a1, _, ok := scanWALDelta(walPath, a0)
	_ = rtx.Rollback()
	if !ok || len(dirty) == 0 {
		t.Fatalf("PASSIVE checkpoint with pinned reader should keep anchor valid: ok=%v dirty=%v", ok, dirty)
	}
	// TRUNCATE drops the frames after the anchor; delta must return ok=false.
	if _, err := db.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE t SET v = randomblob(500) WHERE id = 43`); err != nil {
		t.Fatal(err)
	}
	if _, _, _, ok := scanWALDelta(walPath, a1); ok {
		t.Fatal("expected ok=false after TRUNCATE checkpoint")
	}
}

func TestWALRejectsCorruptTruncatedAndSymlink(t *testing.T) {
	db, p := openWALTestDB(t)
	walPath := p + "-wal"
	a0 := readWALAnchor(walPath, 4096)
	if !a0.valid {
		t.Fatal("expected valid anchor")
	}
	if _, err := db.Exec(`UPDATE t SET v = randomblob(500) WHERE id = 150`); err != nil {
		t.Fatal(err)
	}
	// Corrupt a byte inside the newly written frame data and verify checksum stops scan.
	raw, err := os.ReadFile(walPath)
	if err != nil {
		t.Fatal(err)
	}
	corrupt := append([]byte(nil), raw...)
	if len(corrupt) <= walHeaderSize+walFrameHeaderSize+10 {
		t.Fatal("WAL unexpectedly small")
	}
	corrupt[len(corrupt)-1] ^= 0xFF
	corruptPath := filepath.Join(t.TempDir(), "corrupt-wal")
	if err := os.WriteFile(corruptPath, corrupt, 0o600); err != nil {
		t.Fatal(err)
	}
	dirty, _, _, ok := scanWALDelta(corruptPath, a0)
	if ok && len(dirty) != 0 {
		t.Fatalf("corrupted frame must not be reported as committed dirty page: %v", dirty)
	}
	// Truncate trailing frame header.
	truncPath := filepath.Join(t.TempDir(), "trunc-wal")
	if err := os.WriteFile(truncPath, raw[:len(raw)-10], 0o600); err != nil {
		t.Fatal(err)
	}
	dirty, _, _, ok = scanWALDelta(truncPath, a0)
	if ok && len(dirty) != 0 {
		t.Fatalf("truncated frame must not be reported as committed dirty page: %v", dirty)
	}
	// Symlink WAL must be refused.
	linkPath := filepath.Join(t.TempDir(), "link-wal")
	if err := os.Symlink(walPath, linkPath); err != nil {
		t.Fatal(err)
	}
	if a := readWALAnchor(linkPath, 4096); a.valid {
		t.Fatal("readWALAnchor accepted symlink WAL")
	}
	if _, _, _, ok := scanWALDelta(linkPath, a0); ok {
		t.Fatal("scanWALDelta accepted symlink WAL")
	}
	// Wrong expected page size must be rejected.
	if a := readWALAnchor(walPath, 8192); a.valid {
		t.Fatal("readWALAnchor accepted mismatched page size")
	}
}

func TestReadSafeWALAnchorLagsOneCommit(t *testing.T) {
	db, p := openWALTestDB(t)
	walPath := p + "-wal"
	base := readWALAnchor(walPath, 4096)
	if !base.valid {
		t.Fatal("expected valid base anchor")
	}
	// Commit T1 and T2.
	if _, err := db.Exec(`UPDATE t SET v = randomblob(500) WHERE id = 50`); err != nil {
		t.Fatal(err)
	}
	afterT1 := readWALAnchor(walPath, 4096)
	if !afterT1.valid || afterT1.frameCount <= base.frameCount {
		t.Fatalf("expected frameCount advance after T1 (%d -> %d)", base.frameCount, afterT1.frameCount)
	}
	if _, err := db.Exec(`UPDATE t SET v = randomblob(500) WHERE id = 150`); err != nil {
		t.Fatal(err)
	}
	afterT2 := readWALAnchor(walPath, 4096)
	if !afterT2.valid || afterT2.frameCount <= afterT1.frameCount {
		t.Fatalf("expected frameCount advance after T2 (%d -> %d)", afterT1.frameCount, afterT2.frameCount)
	}

	// Safe anchor must lag one commit (end of T1, strictly before end of T2).
	safe := readSafeWALAnchorFrom(walPath, walAnchor{}, 4096)
	if !safe.valid || safe.frameCount != afterT1.frameCount || safe.frameCount >= afterT2.frameCount {
		t.Fatalf("expected safe anchor at T1 (%d), got %+v (T2=%d)", afterT1.frameCount, safe, afterT2.frameCount)
	}
	dirty, _, _, ok := scanWALDelta(walPath, safe)
	if !ok || len(dirty) == 0 {
		t.Fatalf("expected scanWALDelta from safe anchor to return T2 dirty pages: ok=%v dirty=%v", ok, dirty)
	}

	// Re-reading with no new commit must hold at safe.frameCount.
	safeSame := readSafeWALAnchorFrom(walPath, safe, 4096)
	if !safeSame.valid || safeSame.frameCount != safe.frameCount {
		t.Fatalf("expected safe anchor to stay at %d without new commit, got %+v", safe.frameCount, safeSame)
	}

	// Commit T3; safe2 advances strictly to end of T2.
	if _, err := db.Exec(`UPDATE t SET v = randomblob(500) WHERE id = 199`); err != nil {
		t.Fatal(err)
	}
	afterT3 := readWALAnchor(walPath, 4096)
	if !afterT3.valid || afterT3.frameCount <= afterT2.frameCount {
		t.Fatalf("expected frameCount advance after T3 (%d -> %d)", afterT2.frameCount, afterT3.frameCount)
	}
	safe2 := readSafeWALAnchorFrom(walPath, safe, 4096)
	if !safe2.valid || safe2.frameCount != afterT2.frameCount || safe2.frameCount >= afterT3.frameCount {
		t.Fatalf("expected safe2 at T2 (%d), got %+v (T1=%d, T3=%d)", afterT2.frameCount, safe2, safe.frameCount, afterT3.frameCount)
	}
}

// scanWALDelta is followWAL with a plain result.
func scanWALDelta(walPath string, from walAnchor) (dirty []int, last, safe walAnchor, ok bool) {
	dirty, last, safe, loss := followWAL(walPath, from)
	return dirty, last, safe, loss == ""
}

// TestFollowWALSizeTakenAfterHeader: a commit that extends the file and the
// restart after it both happen between opening the WAL and reading its header.
// The commit's pages must be reported.
func TestFollowWALSizeTakenAfterHeader(t *testing.T) {
	db, p := openWALTestDB(t)
	walPath := p + "-wal"
	pages := make(map[int][32]byte)
	commitPages(t, db, pages, `UPDATE t SET v = randomblob(500) WHERE id = 1`)
	from := readWALAnchor(walPath, 4096)
	var want map[int]struct{}
	hook := func(path string) {
		if path != walPath || want != nil {
			return
		}
		want = commitPages(t, db, pages, `UPDATE t SET v = randomblob(500) WHERE id = 190`)
		restartWAL(t, db)
		if _, err := db.Exec(`UPDATE t SET v = randomblob(500) WHERE id = 1`); err != nil {
			t.Error(err)
		}
	}
	walOpenedHook.Store(&hook)
	defer walOpenedHook.Store(nil)
	dirty, _, safe, loss := followWAL(walPath, from)
	if loss != "" || safe.salt1 != from.salt1+1 {
		t.Fatalf("restart not followed: loss %q, salt1 %d -> %d", loss, from.salt1, safe.salt1)
	}
	got := make(map[int]bool)
	for _, pg := range dirty {
		got[pg] = true
	}
	if len(want) == 0 {
		t.Fatal("the hook did not run")
	}
	for pg := range want {
		if !got[pg] {
			t.Errorf("page %d of the old generation's last commit was missed", pg)
		}
	}
}

// commitPages runs one write and returns the pages its commit changed,
// computed from the database content, not from the WAL.
func commitPages(t *testing.T, db *sql.DB, prev map[int][32]byte, query string, args ...any) map[int]struct{} {
	t.Helper()
	if _, err := db.Exec(query, args...); err != nil {
		t.Fatal(err)
	}
	changed := make(map[int]struct{})
	rows, err := db.Query(`SELECT pgno, data FROM sqlite_dbpage`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var pg int
		var data []byte
		if err := rows.Scan(&pg, &data); err != nil {
			t.Fatal(err)
		}
		if h := sha256.Sum256(data); prev[pg] != h {
			prev[pg] = h
			changed[pg] = struct{}{}
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return changed
}

// TestWALDeltaNeverMissesAPageAcrossRestarts writes at random through many WAL
// restarts and samples at random. Every sample must either report every page
// changed since the previous one or refuse.
func TestWALDeltaNeverMissesAPageAcrossRestarts(t *testing.T) {
	db, p := openWALTestDB(t)
	walPath := p + "-wal"
	rng := rand.New(rand.NewSource(1))
	if _, err := db.Exec(`PRAGMA wal_autocheckpoint = 40`); err != nil {
		t.Fatal(err)
	}
	pages := make(map[int][32]byte)
	commitPages(t, db, pages, `UPDATE t SET v = randomblob(500) WHERE id = 1`)
	pos := readSafeWALAnchorFrom(walPath, walAnchor{}, 4096)
	want := make(map[int]struct{})
	var crossed, refused int
	for i := 0; i < 1500; i++ {
		// Now and then a burst longer than a whole WAL generation.
		span := 1
		if rng.Intn(40) == 0 {
			span = 200
		}
		id := 1 + rng.Intn(200)
		for pg := range commitPages(t, db, pages, `UPDATE t SET v = randomblob(500) WHERE id BETWEEN ? AND ?`, id, id+span-1) {
			want[pg] = struct{}{}
		}
		if rng.Intn(12) != 0 {
			continue
		}
		dirty, _, safe, ok := scanWALDelta(walPath, pos)
		if !ok {
			refused++
			pos = readSafeWALAnchorFrom(walPath, walAnchor{}, 4096)
			clear(want)
			continue
		}
		got := make(map[int]struct{}, len(dirty))
		for _, pg := range dirty {
			got[pg] = struct{}{}
		}
		for pg := range want {
			if _, ok := got[pg]; !ok {
				t.Fatalf("step %d: page %d changed but was not reported (restarted=%v)", i, pg, safe.salt1 != pos.salt1)
			}
		}
		if safe.salt1 != pos.salt1 {
			crossed++
		}
		pos = safe
		clear(want)
	}
	t.Logf("samples across a restart: %d, refused: %d", crossed, refused)
	if crossed < 10 || refused == 0 {
		t.Fatalf("want both outcomes exercised, got crossed=%d refused=%d", crossed, refused)
	}
}

// restartWAL checkpoints the whole WAL, so the next commit restarts it.
func restartWAL(t *testing.T, db *sql.DB) {
	t.Helper()
	var busy, frames, done int
	if err := db.QueryRow(`PRAGMA wal_checkpoint(PASSIVE)`).Scan(&busy, &frames, &done); err != nil || busy != 0 || frames != done {
		t.Fatalf("checkpoint: busy=%d frames=%d done=%d err=%v", busy, frames, done, err)
	}
}

func TestWALDeltaRefusesWhatItCannotProve(t *testing.T) {
	update := func(t *testing.T, db *sql.DB, id int) {
		t.Helper()
		if _, err := db.Exec(`UPDATE t SET v = randomblob(500) WHERE id = ?`, id); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name string
		run  func(t *testing.T, db *sql.DB, walPath string)
		want walLoss
	}{
		{"one restart", func(t *testing.T, db *sql.DB, _ string) {
			restartWAL(t, db)
			update(t, db, 20)
		}, ""},
		{"two restarts", func(t *testing.T, db *sql.DB, _ string) {
			restartWAL(t, db)
			update(t, db, 20)
			restartWAL(t, db)
			update(t, db, 30)
		}, lossRestart},
		{"anchor frame overwritten", func(t *testing.T, db *sql.DB, _ string) {
			restartWAL(t, db)
			for i := 0; i < 600; i++ {
				update(t, db, 1+i%200)
			}
		}, lossOverwritten},
		{"old generation cut mid-frame", func(t *testing.T, db *sql.DB, walPath string) {
			restartWAL(t, db)
			update(t, db, 20)
			fi, err := os.Stat(walPath)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Truncate(walPath, fi.Size()-100); err != nil {
				t.Fatal(err)
			}
		}, lossCut},
		{"truncated", func(t *testing.T, db *sql.DB, _ string) {
			if _, err := db.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
				t.Fatal(err)
			}
		}, lossCut},
		{"removed", func(t *testing.T, _ *sql.DB, walPath string) {
			check(t, os.Rename(walPath, walPath+".gone"))
		}, lossReadError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, p := openWALTestDB(t)
			from := readSafeWALAnchorFrom(p+"-wal", walAnchor{}, 4096)
			update(t, db, 10) // after the anchor, before the restart
			tc.run(t, db, p+"-wal")
			dirty, _, safe, loss := followWAL(p+"-wal", from)
			if loss != tc.want {
				t.Fatalf("loss = %q, want %q", loss, tc.want)
			}
			if loss == "" && (safe.salt1 != from.salt1+1 || len(dirty) == 0) {
				t.Fatalf("did not follow the restart: %d dirty, salt1 %d -> %d", len(dirty), from.salt1, safe.salt1)
			}
		})
	}
}

// After a restart the file keeps frames of the earlier generation. They do not
// count against the limit on what is read.
func TestWALAnchorInALargeFileWithAShortGeneration(t *testing.T) {
	db, path := openWALTestDB(t)
	if _, err := db.Exec(`PRAGMA wal_autocheckpoint=0; PRAGMA journal_size_limit=-1; CREATE TABLE big(id INTEGER PRIMARY KEY, x BLOB)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO big VALUES(1, zeroblob(?))`, maxWALScanBytes+1<<20); err != nil {
		t.Fatal(err)
	}
	if a := readWALAnchor(path+"-wal", 4096); a.valid {
		t.Fatal("an anchor from more than one scan may read")
	}
	restartWAL(t, db)
	if _, err := db.Exec(`INSERT INTO t(v) VALUES(x'01')`); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(path + "-wal"); err != nil || fi.Size() <= maxWALScanBytes {
		t.Fatalf("the file was cut: %v %v", fi, err)
	}
	if a := readWALAnchor(path+"-wal", 4096); !a.valid || a.frameCount == 0 || a.frameCount > 100 {
		t.Fatalf("anchor of the short generation: valid %v, %d frames", a.valid, a.frameCount)
	}
}
