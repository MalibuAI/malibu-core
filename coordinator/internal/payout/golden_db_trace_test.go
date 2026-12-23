package payout

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/billing"
	"github.com/augstar/macprovider-coordinator/internal/requestlog"
	"github.com/augstar/macprovider-coordinator/internal/sqliteutil"
)

type goldenPayoutTraceStep struct {
	Action string         `json:"action"`
	Before map[string]any `json:"before"`
	After  map[string]any `json:"after"`
}

func snapshotPayoutDB(t *testing.T, db *sql.DB, payoutID int64) map[string]any {
	t.Helper()
	ctx := context.Background()
	ledgerStatus := "none"
	_ = db.QueryRowContext(ctx, `SELECT status FROM ledger_payout_ready WHERE id = ?`, payoutID).Scan(&ledgerStatus)

	var activeAttempts int
	_ = db.QueryRowContext(ctx, `
SELECT COUNT(*) FROM payout_attempts
 WHERE payout_id = ? AND is_cancel_self_transfer = 0
   AND confirmed_at_utc IS NULL AND abandoned_at_utc IS NULL`, payoutID).Scan(&activeAttempts)

	attemptState := "none"
	var rawSigned, broadcastAt, confirmedAt, abandonedAt sql.NullString
	err := db.QueryRowContext(ctx, `
SELECT raw_signed_tx, broadcast_at_utc, confirmed_at_utc, abandoned_at_utc
  FROM payout_attempts
 WHERE payout_id = ? AND is_cancel_self_transfer = 0
 ORDER BY attempt_seq DESC LIMIT 1`, payoutID).Scan(&rawSigned, &broadcastAt, &confirmedAt, &abandonedAt)
	if err == nil {
		switch {
		case abandonedAt.Valid:
			attemptState = "abandoned"
		case confirmedAt.Valid:
			attemptState = "confirmed"
		case broadcastAt.Valid:
			attemptState = "broadcast"
		case rawSigned.Valid:
			attemptState = "signed"
		default:
			attemptState = "reserved"
		}
	}

	return map[string]any{
		"attempt_state":   attemptState,
		"ledger_status":   ledgerStatus,
		"active_attempts": activeAttempts,
	}
}

// goldenPayoutFixture is one credit in a billing database with the payout
// tables, followed from its request to its payout row.
type goldenPayoutFixture struct {
	db    *sql.DB
	store *billing.Store
	voids *VoidReadyService
	steps []goldenPayoutTraceStep
	runs  int
}

func newGoldenPayoutFixture(t *testing.T) *goldenPayoutFixture {
	t.Helper()
	reqStore, err := requestlog.OpenStore(filepath.Join(t.TempDir(), "golden.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reqStore.Close() })
	store, err := billing.NewStore(reqStore.DB())
	if err != nil {
		t.Fatal(err)
	}
	if err := Migrate(context.Background(), reqStore.DB()); err != nil {
		t.Fatal(err)
	}
	logger, _ := quietLogger()
	voids, err := NewVoidReadyService(VoidReadyOptions{DB: reqStore.DB(), Voider: store, Logger: logger})
	if err != nil {
		t.Fatal(err)
	}
	return &goldenPayoutFixture{db: reqStore.DB(), store: store, voids: voids}
}

func (f *goldenPayoutFixture) int(t *testing.T, query string, args ...any) int64 {
	t.Helper()
	var n int64
	if err := f.db.QueryRow(query, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return n
}

func (f *goldenPayoutFixture) exec(t *testing.T, stmt string, args ...any) {
	t.Helper()
	if _, err := f.db.Exec(stmt, args...); err != nil {
		t.Fatalf("%s: %v", stmt, err)
	}
}

// payoutID is the fixture's payout row, 0 before settlement.
func (f *goldenPayoutFixture) payoutID(t *testing.T) int64 {
	return f.int(t, `SELECT COALESCE(MAX(id), 0) FROM ledger_payout_ready`)
}

func (f *goldenPayoutFixture) tx(t *testing.T, fn func(*sql.Conn) error) {
	t.Helper()
	conn, err := f.db.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := sqliteutil.BeginImmediate(context.Background(), conn); err != nil {
		t.Fatal(err)
	}
	if err := fn(conn); err != nil {
		sqliteutil.Rollback(conn)
		t.Fatal(err)
	}
	if err := sqliteutil.Commit(context.Background(), conn); err != nil {
		t.Fatal(err)
	}
}

func (f *goldenPayoutFixture) snapshot(t *testing.T) map[string]any {
	t.Helper()
	id := f.payoutID(t)
	out := snapshotPayoutDB(t, f.db, id)
	funding, sourcesValid := "none", true
	if f.int(t, `SELECT COUNT(*) FROM ledger_request_credits`) > 0 {
		funding = "crypto"
		if f.int(t, `SELECT card_funded FROM prepaid_holds`) == 1 {
			funding = "card"
		}
	}
	f.tx(t, func(conn *sql.Conn) error {
		check, err := f.store.RevalidatePayoutReadyTx(context.Background(), conn, id, nil)
		sourcesValid = !check.Ready || check.SourcesValid
		return err
	})
	out["credit_funding"] = funding
	due := time.Now().UTC().Add(-time.Duration(goldenSettlementConfig.CardFundedHoldHours) * time.Hour).Format("2006-01-02T15:04:05.000000000Z")
	matured := funding == "crypto" || f.int(t, `SELECT COUNT(*) FROM ledger_request_credits WHERE ts_utc <= ?`, due) == 1
	settled := f.int(t, `SELECT COUNT(*) FROM ledger_request_credits WHERE settled = 1`) == 1
	hold, resolution := "none", "none"
	// since is when the first hold reason that no release covers started.
	var since sql.NullString
	if err := f.db.QueryRow(`
SELECT MIN(r.started_at_utc)
  FROM card_funded_request_credits c
  JOIN card_hold_reasons r ON r.account_id = c.buyer_account_id AND r.ended_at_utc = '' AND r.id > c.covered_reason_id
 WHERE c.resolution <> 'voided'`).Scan(&since); err != nil {
		t.Fatal(err)
	}
	if since.Valid {
		hold = "unsettled"
		if settled && f.int(t, `SELECT COUNT(*) FROM ledger_payout_ready WHERE id = ? AND created_at_utc < ?`, id, since.String) == 1 {
			hold = "ready"
			if f.int(t, `SELECT COUNT(*) FROM (SELECT MIN(updated_at_utc) AS at FROM payout_attempts WHERE payout_id = ?) WHERE at < ?`, id, since.String) == 1 {
				hold = "attempted"
			}
		}
	}
	if f.int(t, `SELECT COUNT(*) FROM card_funded_request_credits WHERE resolution <> ''`) == 1 {
		if err := f.db.QueryRow(`SELECT resolution FROM card_funded_request_credits`).Scan(&resolution); err != nil {
			t.Fatal(err)
		}
	}
	// The payable view must agree with the state it is derived from.
	payable := settled || (funding != "none" && matured && resolution != "voided" && hold == "none")
	if got := f.int(t, `SELECT COUNT(*) FROM spec022_payable_request_credits`) == 1; got != payable {
		t.Fatalf("payable %v, want %v: matured=%v settled=%v hold=%s resolution=%s", got, payable, matured, settled, hold, resolution)
	}
	out["credit_matured"] = matured
	out["credit_settled"] = settled
	out["sources_valid"] = sourcesValid
	out["operator_voided"] = f.int(t, `SELECT COUNT(*) FROM payout_ready_voids WHERE payout_id = ?`, id) == 1
	out["account_hold"] = hold
	out["credit_resolution"] = resolution
	return out
}

// step runs fn and records it as action.
func (f *goldenPayoutFixture) step(t *testing.T, action string, fn func()) {
	t.Helper()
	before := f.snapshot(t)
	fn()
	// Hold times have millisecond precision; keep steps apart.
	time.Sleep(3 * time.Millisecond)
	f.steps = append(f.steps, goldenPayoutTraceStep{Action: action, Before: before, After: f.snapshot(t)})
}

// unchanged runs fn, which must leave the modeled state as it is.
func (f *goldenPayoutFixture) unchanged(t *testing.T, what string, fn func()) {
	t.Helper()
	before := f.snapshot(t)
	fn()
	if after := f.snapshot(t); !reflect.DeepEqual(before, after) {
		t.Fatalf("%s changed the state from %v to %v", what, before, after)
	}
}

// recordCredit admits one prepaid request and writes its credit.
func (f *goldenPayoutFixture) recordCredit(t *testing.T, age time.Duration) {
	t.Helper()
	ctx, now := context.Background(), time.Now().UTC()
	if d, err := f.store.AdmitPrepaid(ctx, "acct", "ext-1", "model-a", 1_000, true, now); err != nil || !d.Held {
		t.Fatalf("admission %+v err %v", d, err)
	}
	ts := now.Add(-age).Format("2006-01-02T15:04:05.000000000Z")
	f.exec(t, `INSERT INTO request_log (ts_utc, request_id, account_id, external_request_id, model, latency_ms, routing_ms, status, stream, buyer_ip)
VALUES (?, 'req-1', 'acct', 'ext-1', 'model-a', 1, 1, 200, 0, '')`, ts)
	f.exec(t, `INSERT INTO ledger_request_credits (
    request_id, attempt_n, provider_id, provider_assigned_id, ts_utc, model, status, stream, usage_source,
    prompt_rate_per_mtok, completion_rate_per_mtok, global_multiplier_ppm, gross_credits, provider_share_bps,
    provider_credits, fault_flag, recovery_source, created_at_utc)
VALUES ('req-1', 0, 'prov-golden', 'assigned', ?, 'model-a', 200, 0, 'provider_reported', 1, 1, 1000000, 1000, 9000, 900, 'none', 'hot_path', ?)`, ts, ts)
	f.exec(t, `INSERT INTO ledger_operator_credits (
    request_credit_id, request_id, attempt_n, provider_id, ts_utc, gross_credits, operator_share_bps, operator_credits, fault_flag, created_at_utc)
SELECT id, request_id, attempt_n, provider_id, ts_utc, 1000, 1000, 100, 'none', created_at_utc FROM ledger_request_credits`)
}

func (f *goldenPayoutFixture) settle(t *testing.T) {
	t.Helper()
	// Every run is its own window, as weekly runs are.
	f.runs++
	end := time.Now().UTC().Add(time.Duration(f.runs) * time.Second)
	if err := f.store.RunSettlement(context.Background(), goldenSettlementConfig, end.AddDate(0, 0, -7), end); err != nil {
		t.Fatal(err)
	}
}

var goldenSettlementConfig = billing.SettlementConfig{CadenceDays: 7, MinPayoutCredits: 1, CardFundedHoldHours: 720}

func (f *goldenPayoutFixture) verify(t *testing.T) {
	t.Helper()
	repoRoot, err := filepath.Abs(filepath.Join("..", "..", ".."))
	if err != nil {
		t.Fatalf("resolve repo root: %v", err)
	}
	traceFile := filepath.Join(t.TempDir(), "trace.jsonl")
	file, err := os.Create(traceFile)
	if err != nil {
		t.Fatalf("create trace file: %v", err)
	}
	enc := json.NewEncoder(file)
	for _, step := range f.steps {
		if err := enc.Encode(step); err != nil {
			_ = file.Close()
			t.Fatalf("encode step: %v", err)
		}
	}
	_ = file.Close()
	cmd := exec.Command("python3", filepath.Join(repoRoot, "scripts", "golden", "verify_specs.py"), "--verify-trace", filepath.Join(repoRoot, "golden", "specs", "provider-payouts.spec.json"), traceFile)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("DB trace failed formal spec verification: %v\n%s", err, string(out))
	}
}

// TestGoldenDBTrace_ProviderPayouts records real SQLite transitions of one
// credit, from its request to its payout, through the production functions and
// verifies them against golden/specs/provider-payouts.spec.json.
func TestGoldenDBTrace_ProviderPayouts(t *testing.T) {
	ctx := context.Background()

	t.Run("card_funded_credit_is_paid", func(t *testing.T) {
		f := newGoldenPayoutFixture(t)
		if err := f.store.ApplySettlementMaturity(ctx, goldenSettlementConfig); err != nil {
			t.Fatal(err)
		}
		if _, err := f.store.CreditStripeDeposit(ctx, billing.StripeDepositInput{
			EventID: "evt_1", EventType: "payment_intent.succeeded", PaymentIntentID: "pi_1",
			AccountID: "acct", StripeCustomerID: "cus_1", AmountCredits: 1_000_000,
		}, time.Now().UTC()); err != nil {
			t.Fatal(err)
		}
		f.step(t, "RecordCardFundedCredit", func() { f.recordCredit(t, time.Hour) })
		f.unchanged(t, "an early settlement run", func() { f.settle(t) })
		f.step(t, "MatureCredit", func() {
			f.exec(t, `UPDATE ledger_request_credits SET ts_utc = ?`, time.Now().UTC().Add(-721*time.Hour).Format("2006-01-02T15:04:05.000000000Z"))
		})
		f.step(t, "SettleCredit", func() { f.settle(t) })
		f.step(t, "SourcesChange", func() { f.exec(t, `UPDATE ledger_payout_ready SET provider_credits = 901, gross_credits = 1001`) })
		f.step(t, "SourcesCorrected", func() { f.exec(t, `UPDATE ledger_payout_ready SET provider_credits = 900, gross_credits = 1000`) })

		id, now := f.payoutID(t), NowUTC()
		f.step(t, "ReserveAttempt", func() {
			f.tx(t, func(conn *sql.Conn) error {
				return InsertAttempt(ctx, conn, id, 1, "0xfrom", "0xto", 900, 1, now)
			})
		})
		f.unchanged(t, "an operator void after an attempt", func() {
			requireVoidReply(t, postVoidReady(f.voids, "k", voidBody(id, "prov-golden", 900, "x")), http.StatusConflict, "attempt_exists")
		})
		f.step(t, "SignAttempt", func() {
			f.tx(t, func(conn *sql.Conn) error {
				return CASPersistSignedTx(ctx, conn, id, 1, []byte{0xde, 0xad, 0xbe, 0xef}, "0xtx1", now)
			})
		})
		f.step(t, "BroadcastAttempt", func() {
			if err := StampBroadcastAt(ctx, f.db, id, 1, now); err != nil {
				t.Fatalf("StampBroadcastAt: %v", err)
			}
		})
		f.step(t, "ConfirmAndClaimPayout", func() {
			f.tx(t, func(conn *sql.Conn) error {
				_, err := MarkConfirmedAtTx(ctx, conn, id, 1, 100, 21000, now)
				return err
			})
			if claimed, err := f.store.ClaimPayoutReady(ctx, id, 1000, "0xtx1", "USDC-BASE"); err != nil || !claimed {
				t.Fatalf("claim %v err %v", claimed, err)
			}
		})
		f.verify(t)
	})

	t.Run("crypto_funded_credit_is_voided", func(t *testing.T) {
		f := newGoldenPayoutFixture(t)
		if err := f.store.ApplySettlementMaturity(ctx, goldenSettlementConfig); err != nil {
			t.Fatal(err)
		}
		now := time.Now().UTC()
		p := billing.PrepaidPayment{Payer: "0xpayer", Nonce: "n1", AccountID: "acct", PayTo: "0xpayto", AmountCredits: 1_000_000, FromBlock: 10, ValidBefore: 20}
		if _, err := f.store.BeginPrepaidPayment(ctx, p, now); err != nil {
			t.Fatal(err)
		}
		if err := f.store.CreditPrepaidPayment(ctx, p.Payer, p.Nonce, "0xtx", now); err != nil {
			t.Fatal(err)
		}
		f.step(t, "RecordCryptoFundedCredit", func() { f.recordCredit(t, time.Hour) })
		f.step(t, "SettleCredit", func() { f.settle(t) })
		id := f.payoutID(t)
		f.step(t, "OperatorVoidPayoutReady", func() {
			requireVoidReply(t, postVoidReady(f.voids, "k", voidBody(f.payoutID(t), "prov-golden", 900, "x")), http.StatusOK, "voided_at_utc")
		})
		f.step(t, "SettleCredit", func() { f.settle(t) })
		if next := f.payoutID(t); next == id || payoutStatus(t, f.db, id) != "voided" {
			t.Fatalf("the credit settled into payout %d again", next)
		}
		f.unchanged(t, "another settlement run", func() { f.settle(t) })
		f.verify(t)
	})

	t.Run("dispute_holds_a_card_funded_credit", func(t *testing.T) {
		r := newLedgerRunner(t, 10)
		f := r.goldenPayoutFixture
		if err := f.store.ApplySettlementMaturity(ctx, goldenSettlementConfig); err != nil {
			t.Fatal(err)
		}
		now := time.Now().UTC()
		if _, err := f.store.CreditStripeDeposit(ctx, billing.StripeDepositInput{
			EventID: "evt_1", EventType: "payment_intent.succeeded", PaymentIntentID: "pi_1",
			AccountID: "acct", StripeCustomerID: "cus_1", AmountCredits: 1_000_000,
		}, now); err != nil {
			t.Fatal(err)
		}
		dispute := func(id string) {
			t.Helper()
			if _, err := f.store.ApplyStripeDisputeCreated(ctx, "evt_open_"+id, id, "pi_1", 1_000_000, now); err != nil {
				t.Fatal(err)
			}
		}
		closed := func(id, status string) {
			t.Helper()
			if _, err := f.store.ApplyStripeDisputeClosed(ctx, "evt_closed_"+id, id, status, now); err != nil {
				t.Fatal(err)
			}
		}
		f.step(t, "RecordCardFundedCredit", func() { f.recordCredit(t, time.Hour) })
		f.step(t, "HoldStartsBeforeSettlement", func() { dispute("dp_1") })
		f.step(t, "MatureCredit", func() {
			f.exec(t, `UPDATE ledger_request_credits SET ts_utc = ?`, now.Add(-721*time.Hour).Format("2006-01-02T15:04:05.000000000Z"))
		})
		f.unchanged(t, "a settlement run during the hold", func() { f.settle(t) })
		f.step(t, "HoldEnds", func() { closed("dp_1", "won") })
		f.step(t, "SettleCredit", func() { f.settle(t) })
		f.step(t, "HoldStartsOnReadyPayout", func() { dispute("dp_2") })
		insertPayoutAddress(t, f.db, "prov-golden", r.runner.opts.Security.HotWalletAddress)
		f.step(t, "RunnerReleasesReadyPayoutOnHold", func() { r.run(t) })
		f.unchanged(t, "a settlement run during the second hold", func() { f.settle(t) })
		f.unchanged(t, "the loss of the dispute", func() { closed("dp_2", "lost") })
		decide := func(action string) {
			t.Helper()
			account, err := f.store.CardReviewAccountFor(ctx, "acct")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := f.store.DecideCardFunding(ctx, billing.CardReviewInput{AccountID: "acct", Action: action, ProviderCredits: 900, HoldVersion: account.HoldVersion, Reason: "x", Actor: "op", IdempotencyKey: action}, now); err != nil {
				t.Fatal(err)
			}
		}
		f.step(t, "OperatorReleasesCredit", func() { decide(billing.CardCreditsRelease) })
		f.step(t, "SettleCredit", func() { f.settle(t) })
		f.step(t, "HoldStartsOnReadyPayout", func() { dispute("dp_3") })
		f.step(t, "OperatorVoidPayoutReadyOnHold", func() {
			requireVoidReply(t, postVoidReady(f.voids, "k", voidBody(f.payoutID(t), "prov-golden", 900, "x")), http.StatusOK, "voided_at_utc")
		})
		f.unchanged(t, "the loss of the third dispute", func() { closed("dp_3", "lost") })
		f.step(t, "OperatorVoidsCredit", func() { decide(billing.CardCreditsVoid) })
		f.unchanged(t, "a settlement run after the void", func() { f.settle(t) })
		f.verify(t)
	})
}
