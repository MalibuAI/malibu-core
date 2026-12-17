package sqliteutil

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

func openOptimizeTestDB(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", WithPragmas(path))
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func seedOptimizeTestDB(t *testing.T, db *sql.DB) {
	t.Helper()
	if _, err := db.Exec(`CREATE TABLE items(id INTEGER PRIMARY KEY, owner TEXT NOT NULL, kind TEXT NOT NULL);
CREATE INDEX idx_items_owner ON items(owner, kind);`); err != nil {
		t.Fatal(err)
	}
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 5000; i++ {
		if _, err := tx.Exec(`INSERT INTO items(owner, kind) VALUES (?, ?)`, i%50, i%3); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

func TestOptimizePlannerStatsWritesStatsAndRestoresConnection(t *testing.T) {
	db := openOptimizeTestDB(t, filepath.Join(t.TempDir(), "opt.db"))
	seedOptimizeTestDB(t, db)
	ctx := context.Background()
	var busyBefore, limitBefore int64
	if err := db.QueryRow(`PRAGMA busy_timeout`).Scan(&busyBefore); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`PRAGMA analysis_limit`).Scan(&limitBefore); err != nil {
		t.Fatal(err)
	}
	if err := OptimizePlannerStats(ctx, db, 50*time.Millisecond, 0); err != nil {
		t.Fatal(err)
	}
	var stat string
	if err := db.QueryRow(`SELECT stat FROM sqlite_stat1 WHERE idx = 'idx_items_owner'`).Scan(&stat); err != nil {
		t.Fatalf("no sqlite_stat1 row for idx_items_owner after optimize: %v", err)
	}
	var busyAfter, limitAfter int64
	if err := db.QueryRow(`PRAGMA busy_timeout`).Scan(&busyAfter); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`PRAGMA analysis_limit`).Scan(&limitAfter); err != nil {
		t.Fatal(err)
	}
	if busyAfter != busyBefore || limitAfter != limitBefore {
		t.Fatalf("connection settings not restored: busy %d->%d, analysis_limit %d->%d", busyBefore, busyAfter, limitBefore, limitAfter)
	}
	// A second run with nothing changed leaves the stats as they are.
	if err := OptimizePlannerStats(ctx, db, 50*time.Millisecond, 0); err != nil {
		t.Fatal(err)
	}
}

// A run that cannot get the write lock within lockWait returns
// ErrPlannerStatsBusy promptly and leaves the pool's connection usable.
func TestOptimizePlannerStatsYieldsToHeldWriteLock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "opt.db")
	db := openOptimizeTestDB(t, path)
	seedOptimizeTestDB(t, db)
	holder := openOptimizeTestDB(t, path)
	ctx := context.Background()
	conn, err := holder.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := BeginImmediate(ctx, conn); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	err = OptimizePlannerStats(ctx, db, 50*time.Millisecond, 0)
	if !errors.Is(err, ErrPlannerStatsBusy) {
		t.Fatalf("err=%v, want ErrPlannerStatsBusy", err)
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("busy run took %s", elapsed)
	}
	Rollback(conn)
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM items`).Scan(&n); err != nil || n != 5000 {
		t.Fatalf("pool connection unusable after a busy run: n=%d err=%v", n, err)
	}
	if err := OptimizePlannerStats(ctx, db, 50*time.Millisecond, 0); err != nil {
		t.Fatalf("run after the lock is released: %v", err)
	}
}
