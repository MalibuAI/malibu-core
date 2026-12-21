package replica

import (
	"context"
	"database/sql"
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
	dirty, a1, ok := scanWALDelta(walPath, a0)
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
	dirty2, a2, ok := scanWALDelta(walPath, a1)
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
	dirty, a1, ok := scanWALDelta(walPath, a0)
	if !ok {
		t.Fatal("scanWALDelta failed after rollback")
	}
	if len(dirty) != 0 || a1.frameCount != a0.frameCount {
		t.Fatalf("rollback must not advance anchor or report dirty pages: dirty=%v a0=%d a1=%d", dirty, a0.frameCount, a1.frameCount)
	}
	if _, err := db.Exec(`UPDATE t SET v = randomblob(500) WHERE id = 180`); err != nil {
		t.Fatal(err)
	}
	dirty, a2, ok := scanWALDelta(walPath, a1)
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
	dirty, a1, ok := scanWALDelta(walPath, a0)
	_ = rtx.Rollback()
	if !ok || len(dirty) == 0 {
		t.Fatalf("PASSIVE checkpoint with pinned reader should keep anchor valid: ok=%v dirty=%v", ok, dirty)
	}
	// TRUNCATE / RESTART resets the WAL; delta must return ok=false.
	if _, err := db.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE t SET v = randomblob(500) WHERE id = 43`); err != nil {
		t.Fatal(err)
	}
	if _, _, ok := scanWALDelta(walPath, a1); ok {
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
	dirty, _, ok := scanWALDelta(corruptPath, a0)
	if ok && len(dirty) != 0 {
		t.Fatalf("corrupted frame must not be reported as committed dirty page: %v", dirty)
	}
	// Truncate trailing frame header.
	truncPath := filepath.Join(t.TempDir(), "trunc-wal")
	if err := os.WriteFile(truncPath, raw[:len(raw)-10], 0o600); err != nil {
		t.Fatal(err)
	}
	dirty, _, ok = scanWALDelta(truncPath, a0)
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
	if _, _, ok := scanWALDelta(linkPath, a0); ok {
		t.Fatal("scanWALDelta accepted symlink WAL")
	}
	// Wrong expected page size must be rejected.
	if a := readWALAnchor(walPath, 8192); a.valid {
		t.Fatal("readWALAnchor accepted mismatched page size")
	}
}
