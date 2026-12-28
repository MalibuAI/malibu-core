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
		t.Skip("CI-only live Postgres test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	adminTok, writerTok := ephemeralDBToken(t), ephemeralDBToken(t)
	c, err := tcpg.Run(ctx, "postgres:16.4-alpine3.20@sha256:5660c2cbfea50c7a9127d17dc4e48543eedd3d7a41a595a2dfa572471e37e64c",
		tcpg.WithDatabase("flop_t"), tcpg.WithUsername("postgres"), tcpg.WithPassword(adminTok),
		tc.WithWaitStrategy(wait.ForLog("database system is ready to accept connections").WithOccurrence(2)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Terminate(context.Background()) })
	host, hErr := c.Host(ctx)
	port, pErr := c.MappedPort(ctx, "5432/tcp")
	adminDB, aErr := sql.Open("postgres", buildTestPGURL("postgres", adminTok, host, port.Port()))
	if hErr != nil || pErr != nil || aErr != nil {
		t.Fatalf("conn=%v/%v/%v", hErr, pErr, aErr)
	}
	t.Cleanup(func() { _ = adminDB.Close() })
	if statsmigrations.Apply(ctx, adminDB) != nil {
		t.Fatal("apply migrations")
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

	pg, now := NewPGStore(writerDB), time.Date(2026, 12, 28, 15, 0, 0, 0, time.UTC)
	day := now.Truncate(24 * time.Hour)
	mAddr, mPub, _ := testMinerKey(t, "pg-1")
	pubHex, norm := ss58.CanonicalPubkeyHex(mPub), billing.NormalizeModelKey("qwen/qwen3-14b")
	detID := DeterministicBridgeTelemetryID("0xch_l", "0xtx_l")
	mkRec := func(reqID, holdID, pub, addr, fund, buyer string, creds int64, gn float64, ch, tx string, at time.Time) RoutedExecutionRecord {
		return RoutedExecutionRecord{RequestID: reqID, HoldID: holdID, PubkeyHex: pub, MinerSS58: addr, Model: "qwen/qwen3-14b", NormalizedModel: norm, Funding: fund, BuyerAccountIDHash: buyer, PaidUSDCCredits: creds, FlopGN: gn, FlopChannelID: ch, FlopSettleTx: tx, BridgeProofVerified: true, ExecutedAt: at}
	}
	mkLedger := func(reqID string) *LedgerEntry {
		return &LedgerEntry{PubkeyHex: pubHex, EpochDay: day, Track: TrackActiveMalibuRouted, PointsMicro: 500 * PointsMicroPerPoint, IdempotencyKey: "active:" + reqID, SourceRef: "routed:" + reqID, Status: StatusUnclaimed, PolicyVersion: DefaultPolicyVersion}
	}
	if r1, err := pg.RecordRoutedExecution(ctx, mkRec(detID, "", pubHex, mAddr, FundingBridgeTelemetry, "", 0, 75.5, "0xch_l", "0xtx_l", now.Add(-10*time.Second)), nil, 0, 0, now); err != nil || r1.Duplicate || r1.UpgradedFromTelemetry || r1.MinerRoutedCount != 1 {
		t.Fatalf("tel: %+v/%v", r1, err)
	}
	if mm, err := pg.RecordRoutedExecution(ctx, mkRec(detID, "h_m", pubHex, mAddr, "prepaid", "", 0, 0, "0xbad", "0xtbad", now), nil, 0, 0, now); err != nil || !mm.Duplicate || mm.UpgradedFromTelemetry {
		t.Fatalf("mismatch: %+v/%v", mm, err)
	}

	gate := make(chan struct{})
	var wg sync.WaitGroup
	var wins, replays atomic.Int32
	var awarded atomic.Int64
	for i := 0; i < 6; i++ {
		i := i
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-gate
			if _, e := pg.RecordRoutedExecution(ctx, mkRec(detID, "", pubHex, mAddr, FundingBridgeTelemetry, "", 0, 75.5, "0xch_l", "0xtx_l", now), nil, 0, 0, now); e != nil && !errors.Is(e, ErrProofReplayed) {
				t.Errorf("tel: %v", e)
			}
		}()
		go func() {
			defer wg.Done()
			<-gate
			id := fmt.Sprintf("req_l_%d", i)
			r, e := pg.RecordRoutedExecution(ctx, mkRec(id, fmt.Sprintf("h_l_%d", i), pubHex, mAddr, "prepaid", fmt.Sprintf("b_%d", i), 100_000, 75.5, "0xch_l", "0xtx_l", now), mkLedger(id), MaxSingleBuyerMinerDailyMicro, ConcentrationBypassMinDistinctBuyers, now)
			if errors.Is(e, ErrProofReplayed) {
				replays.Add(1)
			} else if e != nil {
				t.Errorf("paid: %v", e)
			} else {
				wins.Add(1)
				awarded.Add(r.AwardedPointsMicro)
			}
		}()
	}
	close(gate)
	wg.Wait()
	if wins.Load() != 1 || replays.Load() != 5 || awarded.Load() != 500*PointsMicroPerPoint {
		t.Fatalf("race=%d/%d/%d", wins.Load(), replays.Load(), awarded.Load())
	}
	if pr, err := pg.RecordRoutedExecution(ctx, mkRec(detID, "", pubHex, mAddr, FundingBridgeTelemetry, "", 0, 75.5, "0xch_l", "0xtx_l", now), nil, 0, 0, now); err != nil || !pr.Duplicate {
		t.Fatalf("retry: %+v/%v", pr, err)
	}
	if _, err := pg.RecordRoutedExecution(ctx, mkRec("req_rep", "", pubHex, mAddr, "prepaid", "", 0, 0, "0xch_l", "0xtx_l", now), nil, 0, 0, now); !errors.Is(err, ErrProofReplayed) {
		t.Fatalf("replay=%v", err)
	}
	var hasIdx bool
	if err := adminDB.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM pg_indexes WHERE indexname = 'idx_flop_routed_executions_channel_settle_tx')`).Scan(&hasIdx); err != nil || !hasIdx {
		t.Fatalf("idx=%t/%v", hasIdx, err)
	}
	cCtx, cancelNow := context.WithCancel(ctx)
	cancelNow()
	_, _ = pg.RecordRoutedExecution(cCtx, mkRec("req_abrt", "", pubHex, mAddr, "prepaid", "", 0, 0, "0xc_ab", "0xt_ab", now), mkLedger("req_abrt"), 0, 0, now)
	if _, _, _, _, tot, err := pg.LoadCampaignState(ctx, day); err != nil || tot.RoutedCountByPub[pubHex] != 1 || tot.RoutedGNByPub[pubHex] != 75.5 || tot.ActiveBridgeByPub[pubHex] != 500*PointsMicroPerPoint {
		t.Fatalf("state: %+v/%v", tot, err)
	}

	m2Addr, m2Pub, _ := testMinerKey(t, "pg-cap")
	m2Hex := ss58.CanonicalPubkeyHex(m2Pub)
	capGate := make(chan struct{})
	var capWG sync.WaitGroup
	var capOK, capHit atomic.Int32
	var winCh, winTx string
	var chMu sync.Mutex
	for i := 0; i < 4; i++ {
		i := i
		capWG.Add(1)
		go func() {
			defer capWG.Done()
			<-capGate
			ch, tx := fmt.Sprintf("0xc_%d", i), fmt.Sprintf("0xt_%d", i)
			cr, ce := pg.RecordRoutedExecution(ctx, mkRec(DeterministicBridgeTelemetryID(ch, tx), "", m2Hex, m2Addr, FundingBridgeTelemetry, "", 0, 1_500_000, ch, tx, now), nil, 0, 0, now)
			if ce != nil {
				t.Errorf("cap: %v", ce)
			} else if cr.DailyTelemetryCapped {
				capHit.Add(1)
			} else {
				capOK.Add(1)
				chMu.Lock()
				winCh, winTx = ch, tx
				chMu.Unlock()
			}
		}()
	}
	close(capGate)
	capWG.Wait()
	if capOK.Load() != 1 || capHit.Load() != 3 {
		t.Fatalf("cap=%d/%d", capOK.Load(), capHit.Load())
	}
	// Upgrading the 1.5M GN telemetry row to paid must NOT release the daily 2.5M GN telemetry cap in PGStore.
	if up, err := pg.RecordRoutedExecution(ctx, mkRec("req_m2_upg", "h_m2", m2Hex, m2Addr, "prepaid", "b_m2", 100_000, 1_500_000, winCh, winTx, now), nil, 0, 0, now); err != nil || !up.UpgradedFromTelemetry {
		t.Fatalf("m2 upgrade: %+v/%v", up, err)
	}
	if postCap, err := pg.RecordRoutedExecution(ctx, mkRec(DeterministicBridgeTelemetryID("0xc_after", "0xt_after"), "", m2Hex, m2Addr, FundingBridgeTelemetry, "", 0, 1_500_000, "0xc_after", "0xt_after", now), nil, 0, 0, now); err != nil || !postCap.DailyTelemetryCapped {
		t.Fatalf("expected DailyTelemetryCapped preserved after paid upgrade, got %+v/%v", postCap, err)
	}

	// Exercise INSERT unique-conflict branch directly under an uncommitted row lock (no advisory lock).
	holdTx, err := writerDB.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holdTx.Rollback() }()
	if _, err := holdTx.ExecContext(ctx, `INSERT INTO flop_routed_executions (request_id, hold_id, pubkey_hex, miner_ss58, model, normalized_model, funding, buyer_account_id_hash, paid_usdc_credits, flop_gn, flop_channel_id, flop_settle_tx, bridge_proof_verified, executed_at) VALUES ('req_idup', 'h_d0', $1, $2, 'qwen/qwen3-14b', $3, 'prepaid', 'b_d0', 100000, 10, '0xc_d0', '0xt_d0', TRUE, $4)`, pubHex, mAddr, norm, now); err != nil {
		t.Fatal(err)
	}
	type dupRes struct {
		r RoutedExecutionCommitResult
		e error
	}
	dupCh := make(chan dupRes, 1)
	go func() {
		r, e := pg.RecordRoutedExecution(ctx, mkRec("req_idup", "h_d1", pubHex, mAddr, "prepaid", "b_d1", 100_000, 10, "0xc_d1", "0xt_d1", now), mkLedger("req_idup"), MaxSingleBuyerMinerDailyMicro, ConcentrationBypassMinDistinctBuyers, now)
		dupCh <- dupRes{r, e}
	}()
	time.Sleep(40 * time.Millisecond)
	if err := holdTx.Commit(); err != nil {
		t.Fatal(err)
	}
	out := <-dupCh
	var lRows int
	if err := writerDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM flop_points_ledger WHERE idempotency_key = 'active:req_idup'`).Scan(&lRows); err != nil || out.e != nil || !out.r.Duplicate || out.r.AwardedPointsMicro != 0 || lRows != 0 {
		t.Fatalf("insert conflict: out=%+v qErr=%v lRows=%d", out, err, lRows)
	}
}
