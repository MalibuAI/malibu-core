package genesis

import (
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/pool"
	"github.com/augstar/macprovider-coordinator/internal/stats"
	"github.com/rs/zerolog"
)

func setupSnapshotsTestDB(t *testing.T) (*sql.DB, *sql.DB) {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "snapshots_test.db")
	writeDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open write db: %v", err)
	}
	t.Cleanup(func() { _ = writeDB.Close() })
	if err := InitSnapshotsTable(context.Background(), writeDB); err != nil {
		t.Fatalf("InitSnapshotsTable: %v", err)
	}
	readDB, err := sql.Open("sqlite", "file:"+dbPath+"?mode=ro")
	if err != nil {
		t.Fatalf("open read db: %v", err)
	}
	t.Cleanup(func() { _ = readDB.Close() })
	return readDB, writeDB
}

func TestRecordHourlySnapshotIdempotencyPruningAnd24hLookup(t *testing.T) {
	ctx := context.Background()
	readDB, writeDB := setupSnapshotsTestDB(t)

	base := time.Date(2026, 12, 9, 12, 5, 0, 0, time.UTC)

	// Old snapshot (15 days before base) should be pruned when recording base.
	oldTime := base.Add(-15 * 24 * time.Hour)
	if err := RecordHourlySnapshot(ctx, writeDB, oldTime, []SnapshotEntry{
		{ProviderID: "prov-old", Rank: 1, GenesisPoints: 100, WeeklyPoints: 100},
	}); err != nil {
		t.Fatalf("RecordHourlySnapshot old: %v", err)
	}

	// Snapshots at 37h, 30h, 23h, 20h, 17h before "now" (base + 37h).
	now := base.Add(37 * time.Hour)
	// Record 23h ago (rank 1 = p1, rank 2 = p2).
	if err := RecordHourlySnapshot(ctx, writeDB, now.Add(-23*time.Hour).Add(5*time.Minute), []SnapshotEntry{
		{ProviderID: "p1", Rank: 1, GenesisPoints: 500, WeeklyPoints: 500},
		{ProviderID: "p2", Rank: 2, GenesisPoints: 400, WeeklyPoints: 400},
	}); err != nil {
		t.Fatalf("RecordHourlySnapshot -23h: %v", err)
	}
	// Second call in the SAME UTC hour bucket must NOT overwrite.
	if err := RecordHourlySnapshot(ctx, writeDB, now.Add(-23*time.Hour).Add(45*time.Minute), []SnapshotEntry{
		{ProviderID: "p1", Rank: 9, GenesisPoints: 1, WeeklyPoints: 1},
	}); err != nil {
		t.Fatalf("RecordHourlySnapshot same hour: %v", err)
	}
	// Record 30h ago and 17h ago (outside/farther).
	if err := RecordHourlySnapshot(ctx, writeDB, now.Add(-30*time.Hour), []SnapshotEntry{
		{ProviderID: "p1", Rank: 5, GenesisPoints: 200, WeeklyPoints: 200},
	}); err != nil {
		t.Fatalf("RecordHourlySnapshot -30h: %v", err)
	}
	if err := RecordHourlySnapshot(ctx, writeDB, now.Add(-17*time.Hour), []SnapshotEntry{
		{ProviderID: "p1", Rank: 8, GenesisPoints: 300, WeeklyPoints: 300},
	}); err != nil {
		t.Fatalf("RecordHourlySnapshot -17h: %v", err)
	}
	// Trigger pruning relative to `now`.
	if err := RecordHourlySnapshot(ctx, writeDB, now, []SnapshotEntry{
		{ProviderID: "p2", Rank: 1, GenesisPoints: 900, WeeklyPoints: 900},
		{ProviderID: "p1", Rank: 2, GenesisPoints: 800, WeeklyPoints: 800},
	}); err != nil {
		t.Fatalf("RecordHourlySnapshot now: %v", err)
	}

	// Verify old row (>14d before now) was pruned.
	var oldCount int
	if err := readDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM genesis_leaderboard_snapshots WHERE provider_id = 'prov-old'`).Scan(&oldCount); err != nil {
		t.Fatalf("count old: %v", err)
	}
	if oldCount != 0 {
		t.Fatalf("expected old snapshot >14d to be pruned, got count=%d", oldCount)
	}

	// LoadRank24hAgo at `now` should pick the -23h bucket (closest to 24h in [18h, 36h]),
	// with the FIRST write preserved (p1=1, p2=2).
	ranks, err := LoadRank24hAgo(ctx, readDB, now)
	if err != nil {
		t.Fatalf("LoadRank24hAgo: %v", err)
	}
	if ranks["p1"] != 1 || ranks["p2"] != 2 {
		t.Fatalf("unexpected 24h ranks: %+v, want p1=1 p2=2", ranks)
	}
}

func TestServiceRefreshSnapshotsRankDeltasAndZeroDBReadHTTPGet(t *testing.T) {
	ctx := context.Background()
	readDB, writeDB := setupTestDB(t)

	t0 := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	t1 := t0.Add(24 * time.Hour)
	current := t0

	p := &stubPool{
		providers: []pool.Provider{
			{
				ProviderID:              "p-fast",
				State:                   pool.StateReady,
				AdmittedUnifiedMemoryGB: 128,
				AttestationStatus:       pool.AttestationStatusAttested,
				AttestationTier:         pool.AttestationTierHardware,
				AdmittedChipNormalized:  "apple m4 max",
				ThroughputTPSSinceLast:  50,
			},
			{
				ProviderID:              "p-slow",
				State:                   pool.StateReady,
				AdmittedUnifiedMemoryGB: 64,
				AttestationStatus:       pool.AttestationStatusAttested,
				AttestationTier:         pool.AttestationTierHardware,
				AdmittedChipNormalized:  "apple m4 pro",
				ThroughputTPSSinceLast:  10,
			},
		},
	}

	svc := NewService(Config{
		ReadDB:      readDB,
		SlotWriteDB: writeDB,
		LivePool:    p,
		Now:         func() time.Time { return current },
	})

	// Refresh 1 at t0: p-fast is #1, p-slow is #2. Snapshot recorded for t0 hour.
	if err := svc.Refresh(ctx); err != nil {
		t.Fatalf("Refresh t0: %v", err)
	}

	// Swap speeds at t1 (+24h) and add a new node p-new.
	current = t1
	p.providers[0].ThroughputTPSSinceLast = 5
	p.providers[0].AdmittedUnifiedMemoryGB = 24
	p.providers[1].ThroughputTPSSinceLast = 80
	p.providers[1].AdmittedUnifiedMemoryGB = 192
	p.providers = append(p.providers, pool.Provider{
		ProviderID:              "p-new",
		State:                   pool.StateReady,
		AdmittedUnifiedMemoryGB: 8,
		AttestationStatus:       pool.AttestationStatusAttested,
		AttestationTier:         pool.AttestationTierHardware,
		AdmittedChipNormalized:  "apple m2",
		ThroughputTPSSinceLast:  2,
	})

	if err := svc.Refresh(ctx); err != nil {
		t.Fatalf("Refresh t1: %v", err)
	}

	snap, err := svc.Snapshot()
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	byHandle := map[string]LeaderboardNode{}
	for _, n := range snap.Nodes {
		byHandle[n.Handle] = n
	}

	fastNode := byHandle[PseudonymizeNodeHandle("p-fast")]
	slowNode := byHandle[PseudonymizeNodeHandle("p-slow")]
	newNode := byHandle[PseudonymizeNodeHandle("p-new")]

	// p-slow moved from rank 2 -> rank 1 (+1); p-fast moved from rank 1 -> rank 2 (-1); p-new has nil delta.
	if slowNode.Rank != 1 || slowNode.RankDelta24h == nil || *slowNode.RankDelta24h != 1 {
		t.Fatalf("expected p-slow rank=1 delta=+1, got %+v", slowNode)
	}
	if fastNode.Rank != 2 || fastNode.RankDelta24h == nil || *fastNode.RankDelta24h != -1 {
		t.Fatalf("expected p-fast rank=2 delta=-1, got %+v", fastNode)
	}
	if newNode.Rank != 3 || newNode.RankDelta24h != nil {
		t.Fatalf("expected p-new rank=3 delta=nil, got %+v", newNode)
	}

	// Close both SQLite DBs, then hit HTTP GET /v1/stats/genesis-leaderboard:
	// MUST return 200 OK strictly from memory (zero DB reads/writes on GET).
	_ = readDB.Close()
	_ = writeDB.Close()

	mux := stats.NewMux(nil, stats.CORSConfig{}, "", "", nil, zerolog.Nop()).
		WithGenesisLeaderboard(svc.SnapshotForStats).Handler()
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/stats/genesis-leaderboard", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("HTTP GET after DB close = %d (%s), want 200 (zero DB I/O on GET)", rec.Code, rec.Body.String())
	}
}
