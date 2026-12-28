package flop

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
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

func randDBTok(t *testing.T) string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func pgURL(u, p, h, port string) string {
	return (&url.URL{Scheme: "postgres", User: url.UserPassword(u, p), Host: h + ":" + port, Path: "ft", RawQuery: "sslmode=disable"}).String()
}

func TestPGStoreLiveMigrationUpgradeConcurrencyAndRollback(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	aTok, wTok := randDBTok(t), randDBTok(t)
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
	if err != nil || statsmigrations.Apply(ctx, adminDB) != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = adminDB.Close() })
	if _, err := adminDB.ExecContext(ctx, "ALTER ROLE flop_campaign_writer WITH LOGIN PASSWORD "+pq.QuoteLiteral(wTok)); err != nil {
		t.Fatal(err)
	}
	writerDB, err := sql.Open("postgres", pgURL("flop_campaign_writer", wTok, host, port.Port()))
	if err != nil {
		t.Fatal(err)
	}
	writerDB.SetMaxOpenConns(12)
	t.Cleanup(func() { _ = writerDB.Close() })

	pg, now := NewPGStore(writerDB), time.Date(2026, 12, 28, 15, 0, 0, 0, time.UTC)
	day := now.Truncate(24 * time.Hour)
	mA, mP, _ := testMinerKey(t, "pg1")
	pH, norm := ss58.CanonicalPubkeyHex(mP), billing.NormalizeModelKey(DefaultFlopModel)
	detID := DeterministicBridgeTelemetryID("0xcl", "0xtl")
	mkRec := func(id, hid, pub, addr, fund, buyer string, creds int64, gn float64, ch, tx string, at time.Time) RoutedExecutionRecord {
		return RoutedExecutionRecord{RequestID: id, HoldID: hid, PubkeyHex: pub, MinerSS58: addr, Model: DefaultFlopModel, NormalizedModel: norm, Funding: fund, BuyerAccountIDHash: buyer, PaidUSDCCredits: creds, FlopGN: gn, FlopChannelID: ch, FlopSettleTx: tx, BridgeProofVerified: true, ExecutedAt: at}
	}
	mkLedAt := func(pub, id string, d time.Time) *LedgerEntry {
		return &LedgerEntry{PubkeyHex: pub, EpochDay: d, Track: TrackActiveMalibuRouted, PointsMicro: 500 * PointsMicroPerPoint, IdempotencyKey: "active:" + id, SourceRef: "routed:" + id, Status: StatusUnclaimed, PolicyVersion: DefaultPolicyVersion}
	}
	mkLed := func(id string) *LedgerEntry { return mkLedAt(pH, id, day) }
	if r1, e := pg.RecordRoutedExecution(ctx, mkRec(detID, "", pH, mA, FundingBridgeTelemetry, "", 0, 75.5, "0xcl", "0xtl", now.Add(-10*time.Second)), nil, 0, 0, now); e != nil || r1.Duplicate || r1.UpgradedFromTelemetry || r1.MinerRoutedCount != 1 {
		t.Fatalf("r1=%+v/%v", r1, e)
	}
	if mm, e := pg.RecordRoutedExecution(ctx, mkRec(detID, "hm", pH, mA, "prepaid", "", 0, 0, "0xb", "0xtb", now), nil, 0, 0, now); e != nil || !mm.Duplicate || mm.UpgradedFromTelemetry {
		t.Fatalf("mm=%+v/%v", mm, e)
	}
	gate := make(chan struct{})
	var wg sync.WaitGroup
	var wins, reps atomic.Int32
	var aw atomic.Int64
	for i := 0; i < 6; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-gate
			if _, e := pg.RecordRoutedExecution(ctx, mkRec(detID, "", pH, mA, FundingBridgeTelemetry, "", 0, 75.5, "0xcl", "0xtl", now), nil, 0, 0, now); e != nil && !errors.Is(e, ErrProofReplayed) {
				t.Error(e)
			}
		}()
		go func(k int) {
			defer wg.Done()
			<-gate
			id := fmt.Sprintf("rl%d", k)
			r, e := pg.RecordRoutedExecution(ctx, mkRec(id, fmt.Sprintf("hl%d", k), pH, mA, "prepaid", fmt.Sprintf("b%d", k), 100_000, 75.5, "0xcl", "0xtl", now), mkLed(id), MaxSingleBuyerMinerDailyMicro, ConcentrationBypassMinDistinctBuyers, now)
			if errors.Is(e, ErrProofReplayed) {
				reps.Add(1)
			} else if e != nil {
				t.Error(e)
			} else {
				wins.Add(1)
				aw.Add(r.AwardedPointsMicro)
			}
		}(i)
	}
	close(gate)
	wg.Wait()
	if wins.Load() != 1 || reps.Load() != 5 || aw.Load() != 500*PointsMicroPerPoint {
		t.Fatalf("race=%d/%d/%d", wins.Load(), reps.Load(), aw.Load())
	}
	if pr, e := pg.RecordRoutedExecution(ctx, mkRec(detID, "", pH, mA, FundingBridgeTelemetry, "", 0, 75.5, "0xcl", "0xtl", now), nil, 0, 0, now); e != nil || !pr.Duplicate {
		t.Fatalf("pr=%+v/%v", pr, e)
	}
	if _, e := pg.RecordRoutedExecution(ctx, mkRec("rrep", "", pH, mA, "prepaid", "", 0, 0, "0xcl", "0xtl", now), nil, 0, 0, now); !errors.Is(e, ErrProofReplayed) {
		t.Fatalf("rep=%v", e)
	}
	var idxCnt int
	if e := adminDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM pg_indexes WHERE indexname IN ('idx_flop_routed_executions_channel_settle_tx','idx_flop_routed_executions_verified_pubkey')`).Scan(&idxCnt); e != nil || idxCnt != 2 {
		t.Fatalf("idx=%d/%v", idxCnt, e)
	}
	cCtx, cancelNow := context.WithCancel(ctx)
	cancelNow()
	_, _ = pg.RecordRoutedExecution(cCtx, mkRec("rab", "", pH, mA, "prepaid", "", 0, 0, "0xca", "0xta", now), mkLed("rab"), 0, 0, now)
	if _, _, _, _, tot, e := pg.LoadCampaignState(ctx, day); e != nil || tot.RoutedCountByPub[pH] != 1 || tot.RoutedGNByPub[pH] != 75.5 || tot.ActiveBridgeByPub[pH] != 500*PointsMicroPerPoint {
		t.Fatalf("tot=%+v/%v", tot, e)
	}
	m2A, m2P, _ := testMinerKey(t, "pgc")
	m2H := ss58.CanonicalPubkeyHex(m2P)
	cGate := make(chan struct{})
	var capWG sync.WaitGroup
	var capOK, capHit atomic.Int32
	var wCh, wTx string
	var wSeq uint64
	var chMu sync.Mutex
	for i := 0; i < 4; i++ {
		capWG.Add(1)
		go func(k int) {
			defer capWG.Done()
			<-cGate
			ch, tx := fmt.Sprintf("0xc%d", k), fmt.Sprintf("0xt%d", k)
			cr, ce := pg.RecordRoutedExecution(ctx, mkRec(DeterministicBridgeTelemetryID(ch, tx), "", m2H, m2A, FundingBridgeTelemetry, "", 0, 150_000_000, ch, tx, now), nil, 0, 0, now)
			if ce != nil {
				t.Error(ce)
			} else if cr.DailyTelemetryCapped {
				capHit.Add(1)
			} else {
				capOK.Add(1)
				chMu.Lock()
				wCh, wTx, wSeq = ch, tx, cr.MinerCommitSeq
				chMu.Unlock()
			}
		}(i)
	}
	close(cGate)
	capWG.Wait()
	if capOK.Load() != 1 || capHit.Load() != 3 {
		t.Fatalf("cap=%d/%d", capOK.Load(), capHit.Load())
	}
	t2 := time.Date(2026, 12, 29, 0, 2, 0, 0, time.UTC)
	if up, e := pg.RecordRoutedExecution(ctx, mkRec("rm2", "hm2", m2H, m2A, "prepaid", "bm2", 100_000, 150_000_000, wCh, wTx, t2), mkLedAt(m2H, "rm2", t2.Truncate(24*time.Hour)), 0, 0, t2); e != nil || !up.UpgradedFromTelemetry || up.MinerCommitSeq <= wSeq {
		t.Fatalf("m2u=%+v/%v", up, e)
	}
	if pc, e := pg.RecordRoutedExecution(ctx, mkRec(DeterministicBridgeTelemetryID("0xc2", "0xt2"), "", m2H, m2A, FundingBridgeTelemetry, "", 0, 150_000_000, "0xc2", "0xt2", now), nil, 0, 0, now); e != nil || !pc.DailyTelemetryCapped {
		t.Fatalf("pc=%+v/%v", pc, e)
	}
	if d2, e := pg.RecordRoutedExecution(ctx, mkRec(DeterministicBridgeTelemetryID("0xc3", "0xt3"), "", m2H, m2A, FundingBridgeTelemetry, "", 0, 150_000_000, "0xc3", "0xt3", t2), nil, 0, 0, t2); e != nil || d2.DailyTelemetryCapped {
		t.Fatalf("d2=%+v/%v", d2, e)
	}
	if _, err := pg.RecordRoutedExecution(ctx, mkRec(DeterministicBridgeTelemetryID("0x2p", "0xt2p"), "", pH, mA, FundingBridgeTelemetry, "", 0, 40, "0x2p", "0xt2p", now), nil, 0, 0, now); err != nil {
		t.Fatal(err)
	}
	var pWG sync.WaitGroup
	var pUpg, pRep atomic.Int32
	for _, id := range []string{"pa", "pb"} {
		pWG.Add(1)
		go func(id string) {
			defer pWG.Done()
			r, e := pg.RecordRoutedExecution(ctx, mkRec(id, "h"+id, pH, mA, "prepaid", "b"+id, 100_000, 40, "0x2p", "0xt2p", now), mkLed(id), 0, 0, now)
			if errors.Is(e, ErrProofReplayed) {
				pRep.Add(1)
			} else if e == nil && !r.Duplicate && r.UpgradedFromTelemetry && r.AwardedPointsMicro == 500*PointsMicroPerPoint {
				pUpg.Add(1)
			}
		}(id)
	}
	pWG.Wait()
	var pLed int
	if err := writerDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM flop_points_ledger WHERE idempotency_key IN ('active:pa','active:pb') AND points_micro = $1`, 500*PointsMicroPerPoint).Scan(&pLed); err != nil || pUpg.Load() != 1 || pRep.Load() != 1 || pLed != 1 {
		t.Fatalf("2p=%d/%d/%d/%v", pUpg.Load(), pRep.Load(), pLed, err)
	}
	_, _ = pg.RecordRoutedExecution(ctx, mkRec(DeterministicBridgeTelemetryID("0xud", "0xtud"), "", pH, mA, FundingBridgeTelemetry, "", 0, 9, "0xud", "0xtud", now), nil, 0, 0, now)
	holdTx, _ := writerDB.BeginTx(ctx, nil)
	defer func() { _ = holdTx.Rollback() }()
	_, _ = holdTx.ExecContext(ctx, `INSERT INTO flop_routed_executions (request_id,hold_id,pubkey_hex,miner_ss58,model,normalized_model,funding,buyer_account_id_hash,paid_usdc_credits,flop_gn,flop_channel_id,flop_settle_tx,bridge_proof_verified,executed_at) VALUES ('rid','hd0',$1,$2,'q',$3,'prepaid','bd0',1,1,'0xcd0','0xtd0',TRUE,$4)`, pH, mA, norm, now)
	dupCh := make(chan RoutedExecutionCommitResult, 2)
	go func() {
		r, _ := pg.RecordRoutedExecution(ctx, mkRec("rid", "hd1", pH, mA, "prepaid", "bd1", 100_000, 10, "0xcd1", "0xtd1", now), mkLed("rid"), 0, 0, now)
		dupCh <- r
	}()
	go func() {
		r, _ := pg.RecordRoutedExecution(ctx, mkRec("rid", "hd2", pH, mA, "prepaid", "bd2", 100_000, 9, "0xud", "0xtud", now), mkLed("rid"), 0, 0, now)
		dupCh <- r
	}()
	time.Sleep(40 * time.Millisecond)
	_ = holdTx.Commit()
	o1, o2 := <-dupCh, <-dupCh
	var lRows int
	if e := writerDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM flop_points_ledger WHERE idempotency_key='active:rid'`).Scan(&lRows); e != nil || !o1.Duplicate || !o2.Duplicate || lRows != 0 {
		t.Fatalf("dup=%+v/%+v/%v/%d", o1, o2, e, lRows)
	}
	m3A, m3P, m3Sk := testMinerKey(t, "pgo")
	m3H := ss58.CanonicalPubkeyHex(m3P)
	for i, a := range []string{ActionOptOut, ActionReenroll} {
		_ = pg.SaveChallenge(ctx, ChallengeRecord{NonceHash: fmt.Sprintf("n%d", i), Action: a, PubkeyHex: m3H, SS58Address: m3A, Message: a, ExpiresAt: now.Add(time.Hour)})
	}
	var oWG sync.WaitGroup
	oWG.Add(2)
	go func() {
		defer oWG.Done()
		_ = pg.OptOutMiner(ctx, "n0", m3H, m3A, signTestMessage(t, m3Sk, m3P, []byte(ActionOptOut), false), now)
		_ = pg.ReenrollMiner(ctx, "n1", m3H, m3A, signTestMessage(t, m3Sk, m3P, []byte(ActionReenroll), false), now)
	}()
	go func() {
		defer oWG.Done()
		_, _ = pg.RecordRoutedExecution(ctx, mkRec(DeterministicBridgeTelemetryID("0xo", "0xto"), "", m3H, m3A, FundingBridgeTelemetry, "", 0, 12, "0xo", "0xto", now), nil, 0, 0, now)
		_, _ = pg.RecordRoutedExecution(ctx, mkRec("ro2", "ho2", m3H, m3A, "prepaid", "bo2", 100_000, 15, "0xo", "0xto", now), nil, 0, 0, now)
	}()
	oWG.Wait()
	if c3, e := pg.LookupMinerClusterContext(ctx, m3H); e != nil || c3.OptOut {
		t.Fatalf("o3=%+v/%v", c3, e)
	}
}
