package flop

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/billing"
	statsmigrations "github.com/augstar/macprovider-coordinator/internal/stats/migrations"
	"github.com/augstar/macprovider-ss58"
	"github.com/lib/pq"
	tc "github.com/testcontainers/testcontainers-go"
	tcpg "github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/wait"
)

func ephemeralDBToken(t *testing.T) string {
	t.Helper()
	var buf [16]byte
	if _, err := rand.Read(buf[:]); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(buf[:])
}

func buildTestPGURL(user, tok, host, port string) string {
	return (&url.URL{Scheme: "postgres", User: url.UserPassword(user, tok), Host: host + ":" + port, Path: "flop_t", RawQuery: "sslmode=disable"}).String()
}

func TestPGStoreLiveMigrationUpgradeConcurrencyAndRollback(t *testing.T) {
	if os.Getenv("CI") != "true" && os.Getenv("GITHUB_ACTIONS") != "true" && os.Getenv("MALIBU_RUN_LIVE_PG_TEST") != "1" {
		t.Skip("set MALIBU_RUN_LIVE_PG_TEST=1 (or CI=true) for live Postgres test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	adminTok := ephemeralDBToken(t)
	writerTok := ephemeralDBToken(t)
	const img = "postgres:16.4-alpine3.20@sha256:5660c2cbfea50c7a9127d17dc4e48543eedd3d7a41a595a2dfa572471e37e64c"
	c, err := tcpg.Run(ctx, img, tcpg.WithDatabase("flop_t"), tcpg.WithUsername("postgres"), tcpg.WithPassword(adminTok),
		tc.WithWaitStrategy(wait.ForLog("database system is ready to accept connections").WithOccurrence(2)))
	if err != nil {
		t.Fatalf("start pg: %v", err)
	}
	t.Cleanup(func() { _ = c.Terminate(context.Background()) })
	host, err := c.Host(ctx)
	if err != nil {
		t.Fatal(err)
	}
	port, err := c.MappedPort(ctx, "5432/tcp")
	if err != nil {
		t.Fatal(err)
	}
	adminDB, err := sql.Open("postgres", buildTestPGURL("postgres", adminTok, host, port.Port()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = adminDB.Close() })
	if err := statsmigrations.Apply(ctx, adminDB); err != nil {
		t.Fatal(err)
	}
	if _, err := adminDB.ExecContext(ctx, "ALTER ROLE flop_campaign_writer WITH LOGIN PASSWORD "+pq.QuoteLiteral(writerTok)); err != nil {
		t.Fatal(err)
	}
	writerDB, err := sql.Open("postgres", buildTestPGURL("flop_campaign_writer", writerTok, host, port.Port()))
	if err != nil {
		t.Fatal(err)
	}
	writerDB.SetMaxOpenConns(12)
	t.Cleanup(func() { _ = writerDB.Close() })

	pg := NewPGStore(writerDB)
	now := time.Date(2026, 12, 28, 15, 0, 0, 0, time.UTC)
	day := now.Truncate(24 * time.Hour)
	mAddr, mPub, _ := testMinerKey(t, "pg-live-1")
	pubHex, norm := ss58.CanonicalPubkeyHex(mPub), billing.NormalizeModelKey("qwen/qwen3-14b")
	detID, telAt := DeterministicBridgeTelemetryID("0xch_l", "0xtx_l"), now.Add(-10*time.Second)

	res1, err := pg.RecordRoutedExecution(ctx, RoutedExecutionRecord{
		RequestID: detID, PubkeyHex: pubHex, MinerSS58: mAddr, Model: "qwen/qwen3-14b", NormalizedModel: norm,
		Funding: FundingBridgeTelemetry, FlopGN: 75.5, FlopChannelID: "0xch_l", FlopSettleTx: "0xtx_l", BridgeProofVerified: true, ExecutedAt: telAt,
	}, nil, 0, 0, now)
	if err != nil || res1.Duplicate || res1.UpgradedFromTelemetry || res1.MinerRoutedCount != 1 || res1.MinerRoutedGN != 75.5 {
		t.Fatalf("telemetry insert: %+v err=%v", res1, err)
	}
	if mm, err := pg.RecordRoutedExecution(ctx, RoutedExecutionRecord{
		RequestID: detID, HoldID: "h_m", PubkeyHex: pubHex, MinerSS58: mAddr, Model: "Qwen/Qwen3-14B", NormalizedModel: norm,
		Funding: "prepaid", FlopChannelID: "0xbad", FlopSettleTx: "0xtbad", BridgeProofVerified: true, ExecutedAt: now,
	}, nil, 0, 0, now); err != nil || !mm.Duplicate || mm.UpgradedFromTelemetry {
		t.Fatalf("mismatched same request_id: %+v err=%v", mm, err)
	}

	gate := make(chan struct{})
	var wg sync.WaitGroup
	var wins, replays atomic.Int32
	var awarded atomic.Int64
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-gate
			_, e := pg.RecordRoutedExecution(ctx, RoutedExecutionRecord{
				RequestID: detID, PubkeyHex: pubHex, MinerSS58: mAddr, Model: "qwen/qwen3-14b", NormalizedModel: norm,
				Funding: FundingBridgeTelemetry, FlopGN: 75.5, FlopChannelID: "0xch_l", FlopSettleTx: "0xtx_l", BridgeProofVerified: true, ExecutedAt: now,
			}, nil, 0, 0, now)
			if e != nil && !errors.Is(e, ErrProofReplayed) {
				t.Errorf("telemetry race: %v", e)
			}
		}()
	}
	for i := 0; i < 6; i++ {
		i := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-gate
			reqID := fmt.Sprintf("req_l_%d", i)
			r, e := pg.RecordRoutedExecution(ctx, RoutedExecutionRecord{
				RequestID: reqID, HoldID: fmt.Sprintf("h_l_%d", i), PubkeyHex: pubHex, MinerSS58: mAddr, Model: "Qwen/Qwen3-14B", NormalizedModel: norm,
				Funding: "prepaid", BuyerAccountIDHash: fmt.Sprintf("b_%d", i), PaidUSDCCredits: 100_000, FlopGN: 75.5,
				FlopChannelID: "0xch_l", FlopSettleTx: "0xtx_l", BridgeProofVerified: true, ExecutedAt: now,
			}, &LedgerEntry{
				PubkeyHex: pubHex, EpochDay: day, Track: TrackActiveMalibuRouted, PointsMicro: 500 * PointsMicroPerPoint,
				IdempotencyKey: "active:" + reqID, SourceRef: "routed:" + reqID, Status: StatusUnclaimed, PolicyVersion: DefaultPolicyVersion,
			}, MaxSingleBuyerMinerDailyMicro, ConcentrationBypassMinDistinctBuyers, now)
			if errors.Is(e, ErrProofReplayed) {
				replays.Add(1)
				return
			}
			if e != nil {
				t.Errorf("paid race: %v", e)
				return
			}
			wins.Add(1)
			awarded.Add(r.AwardedPointsMicro)
		}()
	}
	close(gate)
	wg.Wait()
	if wins.Load() != 1 || replays.Load() != 5 || awarded.Load() != 500*PointsMicroPerPoint {
		t.Fatalf("race: wins=%d replays=%d awarded=%d", wins.Load(), replays.Load(), awarded.Load())
	}
	if pr, err := pg.RecordRoutedExecution(ctx, RoutedExecutionRecord{
		RequestID: detID, PubkeyHex: pubHex, MinerSS58: mAddr, Model: "qwen/qwen3-14b", NormalizedModel: norm,
		Funding: FundingBridgeTelemetry, FlopGN: 75.5, FlopChannelID: "0xch_l", FlopSettleTx: "0xtx_l", BridgeProofVerified: true, ExecutedAt: now,
	}, nil, 0, 0, now); err != nil || !pr.Duplicate {
		t.Fatalf("post-upgrade retry: %+v err=%v", pr, err)
	}
	if _, err := pg.RecordRoutedExecution(ctx, RoutedExecutionRecord{
		RequestID: "req_replay_after_upg", PubkeyHex: pubHex, MinerSS58: mAddr, Model: "m", NormalizedModel: norm,
		Funding: "prepaid", FlopChannelID: "0xch_l", FlopSettleTx: "0xtx_l", BridgeProofVerified: true, ExecutedAt: now,
	}, nil, 0, 0, now); !errors.Is(err, ErrProofReplayed) {
		t.Fatalf("expected ErrProofReplayed on duplicate (channel_id, settle_tx), got %v", err)
	}
	var hasIdx bool
	if err := adminDB.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM pg_indexes WHERE indexname = 'idx_flop_routed_executions_channel_settle_tx')`).Scan(&hasIdx); err != nil || !hasIdx {
		t.Fatalf("expected migration 039 index present (hasIdx=%t err=%v)", hasIdx, err)
	}
	cCtx, cancelNow := context.WithCancel(ctx)
	cancelNow()
	_, _ = pg.RecordRoutedExecution(cCtx, RoutedExecutionRecord{RequestID: "req_abrt", PubkeyHex: pubHex, MinerSS58: mAddr, Model: "m", NormalizedModel: norm, Funding: "prepaid", FlopChannelID: "0xc_abrt", FlopSettleTx: "0xt_abrt", BridgeProofVerified: true, ExecutedAt: now}, &LedgerEntry{PubkeyHex: pubHex, EpochDay: day, Track: TrackActiveMalibuRouted, PointsMicro: 500 * PointsMicroPerPoint, IdempotencyKey: "active:req_abrt", SourceRef: "routed:req_abrt", Status: StatusUnclaimed, PolicyVersion: DefaultPolicyVersion}, 0, 0, now)
	_, _, _, _, tot, err := pg.LoadCampaignState(ctx, day)
	if err != nil || tot.RoutedCountByPub[pubHex] != 1 || tot.RoutedGNByPub[pubHex] != 75.5 || tot.ActiveBridgeByPub[pubHex] != 500*PointsMicroPerPoint {
		t.Fatalf("final state: %+v err=%v", tot, err)
	}
}
