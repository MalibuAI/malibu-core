package flop

import (
	"context"
	"database/sql"
	"fmt"
	"testing"
	"time"

	statsmigrations "github.com/augstar/macprovider-coordinator/internal/stats/migrations"
	"github.com/lib/pq"
	tc "github.com/testcontainers/testcontainers-go"
	tcpg "github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/wait"
)

// TestPGStoreLivePersistRefreshBatched runs PersistRefresh against real
// Postgres with more than one batch of rows per table, duplicate keys inside a
// batch, and a second refresh that updates existing rows.
func TestPGStoreLivePersistRefreshBatched(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	aTok, wTok := randDBTok(), randDBTok()
	c, err := tcpg.Run(ctx, "postgres:16.4-alpine3.20@sha256:5660c2cbfea50c7a9127d17dc4e48543eedd3d7a41a595a2dfa572471e37e64c",
		tcpg.WithDatabase("ft"), tcpg.WithUsername("postgres"), tcpg.WithPassword(aTok),
		tc.WithWaitStrategy(wait.ForLog("database system is ready to accept connections").WithOccurrence(2)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Terminate(context.Background()) })
	host, _ := c.Host(ctx)
	port, _ := c.MappedPort(ctx, "5432/tcp")
	adminDB, err := sql.Open("postgres", pgURL("postgres", aTok, host, port.Port()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = adminDB.Close() })
	if err := statsmigrations.Apply(ctx, adminDB); err != nil {
		t.Fatal(err)
	}
	if _, err := adminDB.ExecContext(ctx, "ALTER ROLE flop_campaign_writer WITH LOGIN PASSWORD "+pq.QuoteLiteral(wTok)); err != nil {
		t.Fatal(err)
	}
	writerDB, err := sql.Open("postgres", pgURL("flop_campaign_writer", wTok, host, port.Port()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = writerDB.Close() })
	pg := NewPGStore(writerDB)

	const n = 2*persistBatchSize + 50 // three batches, last one partial
	now := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	day := now.Truncate(24 * time.Hour)
	pub := func(i int) string { return fmt.Sprintf("%064x", i+1) }

	build := func(gen int) ([]MinerUpsert, []DailySnapshotMetrics, []LedgerEntry) {
		var miners []MinerUpsert
		var daily []DailySnapshotMetrics
		var ledger []LedgerEntry
		for i := 0; i < n; i++ {
			snap := []byte(fmt.Sprintf(`{"gen":%d}`, gen))
			if i == 7 {
				snap = nil // must default to {}
			}
			miners = append(miners, MinerUpsert{PubkeyHex: pub(i), Handle: fmt.Sprintf("h%d-g%d", i, gen), SettledCount: int64(i + gen), WashStatus: "clean", SnapshotJSON: snap})
			var flags []string
			if i%2 == 0 {
				flags = []string{"f"}
			}
			daily = append(daily, DailySnapshotMetrics{PubkeyHex: pub(i), EpochDay: day.Add(3 * time.Hour), PollCount: i + gen, AnomalyFlags: flags})
			ledger = append(ledger, LedgerEntry{PubkeyHex: pub(i), EpochDay: day, Track: TrackPassivePioneer, PointsMicro: int64(gen*1000 + i), IdempotencyKey: fmt.Sprintf("k%d-g%d", i, gen), Status: StatusUnclaimed, PolicyVersion: DefaultPolicyVersion})
		}
		// Duplicate keys inside the first batch: upserts keep the last
		// value, the DO NOTHING ledger keeps the first.
		miners = append([]MinerUpsert{{PubkeyHex: pub(1), Handle: "stale", WashStatus: "clean"}}, miners...)
		miners = append(miners, MinerUpsert{PubkeyHex: pub(2), Handle: fmt.Sprintf("dup-last-g%d", gen), WashStatus: "clean", SnapshotJSON: []byte(`{}`)})
		daily = append([]DailySnapshotMetrics{{PubkeyHex: pub(1), EpochDay: day, PollCount: -1}}, daily...)
		daily = append(daily, DailySnapshotMetrics{PubkeyHex: pub(2), EpochDay: day.Add(time.Hour), PollCount: 9000 + gen})
		ledger = append(ledger, LedgerEntry{PubkeyHex: pub(5), EpochDay: day, Track: TrackPassivePioneer, PointsMicro: -1, IdempotencyKey: fmt.Sprintf("k0-g%d", gen), Status: StatusUnclaimed, PolicyVersion: DefaultPolicyVersion})
		return miners, daily, ledger
	}

	for gen := 1; gen <= 2; gen++ {
		m, d, l := build(gen)
		if err := pg.PersistRefresh(ctx, m, d, l, &LeaderboardPayload{}, now.Add(time.Duration(gen)*time.Minute)); err != nil {
			t.Fatalf("gen %d persist: %v", gen, err)
		}
		var cm, cd, cl int
		if err := adminDB.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM flop_miners_current),(SELECT COUNT(*) FROM flop_miner_daily_snapshots),(SELECT COUNT(*) FROM flop_points_ledger)`).Scan(&cm, &cd, &cl); err != nil {
			t.Fatal(err)
		}
		if cm != n || cd != n || cl != gen*n {
			t.Fatalf("gen %d counts miners=%d daily=%d ledger=%d", gen, cm, cd, cl)
		}
		var h1, h2, h7, snap7 string
		var settledLast int64
		if err := adminDB.QueryRowContext(ctx, `SELECT
			(SELECT handle FROM flop_miners_current WHERE pubkey_hex=$1),
			(SELECT handle FROM flop_miners_current WHERE pubkey_hex=$2),
			(SELECT handle FROM flop_miners_current WHERE pubkey_hex=$3),
			(SELECT snapshot_json::text FROM flop_miners_current WHERE pubkey_hex=$3),
			(SELECT settled_count FROM flop_miners_current WHERE pubkey_hex=$4)`, pub(1), pub(2), pub(7), pub(n-1)).Scan(&h1, &h2, &h7, &snap7, &settledLast); err != nil {
			t.Fatal(err)
		}
		if h1 != fmt.Sprintf("h1-g%d", gen) || h2 != fmt.Sprintf("dup-last-g%d", gen) || h7 != fmt.Sprintf("h7-g%d", gen) || snap7 != "{}" || settledLast != int64(n-1+gen) {
			t.Fatalf("gen %d miners h1=%q h2=%q h7=%q snap7=%q settledLast=%d", gen, h1, h2, h7, snap7, settledLast)
		}
		var p1, p2, pLast int
		var flags0, flags1 string
		if err := adminDB.QueryRowContext(ctx, `SELECT
			(SELECT poll_count FROM flop_miner_daily_snapshots WHERE pubkey_hex=$1 AND epoch_day=$4::date),
			(SELECT poll_count FROM flop_miner_daily_snapshots WHERE pubkey_hex=$2 AND epoch_day=$4::date),
			(SELECT poll_count FROM flop_miner_daily_snapshots WHERE pubkey_hex=$3 AND epoch_day=$4::date),
			(SELECT anomaly_flags::text FROM flop_miner_daily_snapshots WHERE pubkey_hex=$5 AND epoch_day=$4::date),
			(SELECT anomaly_flags::text FROM flop_miner_daily_snapshots WHERE pubkey_hex=$1 AND epoch_day=$4::date)`,
			pub(1), pub(2), pub(n-1), day.Format("2006-01-02"), pub(0)).Scan(&p1, &p2, &pLast, &flags0, &flags1); err != nil {
			t.Fatal(err)
		}
		if p1 != 1+gen || p2 != 9000+gen || pLast != n-1+gen || flags0 != `["f"]` || flags1 != "[]" {
			t.Fatalf("gen %d daily p1=%d p2=%d pLast=%d flags0=%s flags1=%s", gen, p1, p2, pLast, flags0, flags1)
		}
		var k0 int64
		if err := adminDB.QueryRowContext(ctx, `SELECT points_micro FROM flop_points_ledger WHERE idempotency_key=$1`, fmt.Sprintf("k0-g%d", gen)).Scan(&k0); err != nil || k0 != int64(gen*1000) {
			t.Fatalf("gen %d ledger k0=%d err=%v", gen, k0, err)
		}
	}

	// Replaying gen 2 ledger is a no-op; a failure in a later batch rolls back
	// the whole refresh, including earlier miner batches.
	m, d, l := build(2)
	bad := append([]MinerUpsert(nil), m...)
	bad[len(bad)-2].PubkeyHex = "short" // violates length CHECK in the last batch
	for i := range bad {
		if bad[i].PubkeyHex == pub(0) {
			bad[i].Handle = "must-roll-back"
		}
	}
	if err := pg.PersistRefresh(ctx, bad, d, l, nil, now.Add(time.Hour)); err == nil {
		t.Fatal("expected check violation")
	}
	var h0 string
	if err := adminDB.QueryRowContext(ctx, `SELECT handle FROM flop_miners_current WHERE pubkey_hex=$1`, pub(0)).Scan(&h0); err != nil || h0 != "h0-g2" {
		t.Fatalf("rollback: handle=%q err=%v", h0, err)
	}
}
