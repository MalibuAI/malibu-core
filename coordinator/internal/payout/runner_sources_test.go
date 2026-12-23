package payout

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/hex"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/augstar/macprovider-coordinator/internal/billing"
)

// ledgerRunner is a runner on a billing database, with the billing store as
// its claimer.
type ledgerRunner struct {
	*goldenPayoutFixture
	runner *Runner
	logs   *bytes.Buffer
	now    time.Time
	mu     sync.Mutex
	sent   int
	// onNonceRead runs shortly before the row loop.
	onNonceRead func()
}

func newLedgerRunner(t *testing.T, maxRows int) *ledgerRunner {
	t.Helper()
	r := &ledgerRunner{goldenPayoutFixture: newGoldenPayoutFixture(t), logs: &bytes.Buffer{}, now: time.Now().UTC()}
	raw, _ := hex.DecodeString("59c6995e998f97a5a0044966f0945389dc9e86dae88c7a8412f4603b6b78690d")
	signer, err := NewLocalFileSignerFromKey(raw)
	if err != nil {
		t.Fatal(err)
	}
	quiet, _ := quietLogger()
	state, _, err := Acquire(context.Background(), r.db, testRunInterval, quiet)
	if err != nil {
		t.Fatal(err)
	}
	if err := UpsertNonceCursor(context.Background(), r.db, signer.FromAddress(), 0, 0, 0, NowUTC()); err != nil {
		t.Fatal(err)
	}
	send := func(_ context.Context, raw []byte) (string, error) {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.sent++
		return TxHash(raw), nil
	}
	// Every recorded attempt was accepted by the chain.
	next := func(ctx context.Context, _ string) (uint64, error) {
		if r.onNonceRead != nil {
			r.onNonceRead()
		}
		var n uint64
		err := r.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM payout_attempts`).Scan(&n)
		return n, err
	}
	primary, secondary := &mockRPCClient{label: "primary", sendFn: send, txCountFn: next}, &mockRPCClient{label: "secondary", sendFn: send, txCountFn: next}
	r.runner, err = NewRunner(RunnerOptions{
		DB: r.db, Security: SecurityConfig{HotWalletAddress: signer.FromAddress()},
		RPCs: TwoRPCs{Primary: primary, Secondary: secondary}, Signer: signer, Claimer: r.store,
		Logger: zerolog.New(r.logs), RunInterval: testRunInterval, MaxRowsPerRun: maxRows, ConfirmationBlocks: 5,
		PerPayoutCapBaseUnits: 1_000_000, PerDayCapBaseUnits: 10_000_000,
		ReceiptPollInterval: time.Millisecond, ReceiptPollTimeout: 5 * time.Millisecond,
		NowFn: func() time.Time { return r.now },
	}, state)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// credit adds one unsettled credit of 900. With an account it is card-funded,
// and old enough to settle.
func (r *ledgerRunner) credit(t *testing.T, provider, request, account string) {
	t.Helper()
	age := time.Hour
	if account != "" {
		age = 721 * time.Hour
	}
	ts := time.Now().UTC().Add(-age).Format("2006-01-02T15:04:05.000000000Z")
	r.exec(t, `INSERT INTO ledger_request_credits (
    request_id, attempt_n, provider_id, provider_assigned_id, ts_utc, model, status, stream, usage_source,
    prompt_rate_per_mtok, completion_rate_per_mtok, global_multiplier_ppm, gross_credits, provider_share_bps,
    provider_credits, fault_flag, recovery_source, created_at_utc)
VALUES (?, 0, ?, 'assigned', ?, 'model-a', 200, 0, 'provider_reported', 1, 1, 1000000, 1000, 9000, 900, 'none', 'hot_path', ?)`, request, provider, ts, ts)
	r.exec(t, `INSERT INTO ledger_operator_credits (
    request_credit_id, request_id, attempt_n, provider_id, ts_utc, gross_credits, operator_share_bps, operator_credits, fault_flag, created_at_utc)
SELECT id, request_id, attempt_n, provider_id, ts_utc, 1000, 1000, 100, 'none', created_at_utc FROM ledger_request_credits WHERE request_id = ?`, request)
	if account != "" {
		r.exec(t, `INSERT INTO card_funded_request_credits (request_credit_id, buyer_account_id, created_at_utc)
SELECT id, ?, created_at_utc FROM ledger_request_credits WHERE request_id = ?`, account, request)
	}
}

// payout adds one settled credit of 900 with its ready row.
func (r *ledgerRunner) payout(t *testing.T, provider string) int64 {
	t.Helper()
	insertPayoutAddress(t, r.db, provider, r.runner.opts.Security.HotWalletAddress)
	r.credit(t, provider, provider, "")
	r.settle(t)
	return r.int(t, `SELECT id FROM ledger_payout_ready WHERE provider_id = ?`, provider)
}

// mixedPayout adds a ready row of two credits, one of them paid by the card of
// buyer.
func (r *ledgerRunner) mixedPayout(t *testing.T, provider, buyer string) int64 {
	t.Helper()
	insertPayoutAddress(t, r.db, provider, r.runner.opts.Security.HotWalletAddress)
	if _, err := r.store.CreditStripeDeposit(context.Background(), billing.StripeDepositInput{
		EventID: "evt_" + buyer, EventType: "payment_intent.succeeded", PaymentIntentID: "pi_" + buyer,
		AccountID: buyer, StripeCustomerID: "cus_" + buyer, AmountCredits: 1_000_000,
	}, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	r.credit(t, provider, provider+"-free", "")
	r.credit(t, provider, provider+"-card", buyer)
	r.settle(t)
	return r.int(t, `SELECT id FROM ledger_payout_ready WHERE provider_id = ?`, provider)
}

func (r *ledgerRunner) dispute(t *testing.T, id, buyer string) {
	t.Helper()
	if _, err := r.store.ApplyStripeDisputeCreated(context.Background(), "evt_open_"+id, id, "pi_"+buyer, 1_000_000, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
}

func (r *ledgerRunner) disputeClosed(t *testing.T, id, status string) {
	t.Helper()
	if _, err := r.store.ApplyStripeDisputeClosed(context.Background(), "evt_closed_"+id, id, status, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
}

func (r *ledgerRunner) paidTotal(t *testing.T) int64 {
	return r.int(t, `SELECT COALESCE(SUM(p.provider_credits), 0) FROM ledger_payout_ready p WHERE EXISTS (SELECT 1 FROM payout_attempts a WHERE a.payout_id = p.id)`)
}

func (r *ledgerRunner) run(t *testing.T) {
	t.Helper()
	if _, err := r.runner.RunOnce(boundedContext(t)); err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
}

func (r *ledgerRunner) attempts(t *testing.T, id int64) int64 {
	return r.int(t, `SELECT COUNT(*) FROM payout_attempts WHERE payout_id = ?`, id)
}

// SPEC-016 §4.3 step 5a on the real ledger: rows that cannot be sent leave the
// run's row limit to the rows behind them and page once per 24 hours each.
func TestRunnerPassesRowsItCannotSend(t *testing.T) {
	r := newLedgerRunner(t, 1)
	first, second, overCap, good := r.payout(t, "p1"), r.payout(t, "p2"), r.payout(t, "p3"), r.payout(t, "p4")
	r.exec(t, `UPDATE ledger_payout_ready SET provider_credits = 901, gross_credits = 1001 WHERE id IN (?, ?)`, first, second)
	r.exec(t, `UPDATE ledger_payout_ready SET provider_credits = 2000000, gross_credits = 2000000 WHERE id = ?`, overCap)
	pages := func() int { return strings.Count(r.logs.String(), `"where":"source_credit_mismatch"`) }

	r.run(t)
	if r.attempts(t, good) != 1 || r.sent == 0 {
		t.Fatalf("the sendable row was not reached: %s", r.logs)
	}
	for _, id := range []int64{first, second, overCap} {
		if r.attempts(t, id) != 0 {
			t.Fatalf("payout %d got an attempt", id)
		}
	}
	if pages() != 2 {
		t.Fatalf("%d pages, want one per row", pages())
	}
	r.run(t)
	if pages() != 2 || strings.Count(r.logs.String(), `"event":"payout_capped"`) != 2 {
		t.Fatalf("%d pages after the next cycle, want no repeat", pages())
	}
	r.now = r.now.Add(24 * time.Hour)
	r.run(t)
	if pages() != 4 {
		t.Fatalf("%d pages a day later, want one more per row: %s", pages(), r.logs)
	}

	// A void repairs the row: the credit settles again and is sent.
	requireVoidReply(t, postVoidReady(r.voids, "k", voidBody(first, "p1", 901, "wrong total")), http.StatusOK, `"released_credit_count":1`)
	end := time.Now().UTC().Add(time.Hour)
	if err := r.store.RunSettlement(context.Background(), goldenSettlementConfig, end.AddDate(0, 0, -7), end); err != nil {
		t.Fatal(err)
	}
	again := r.int(t, `SELECT id FROM ledger_payout_ready WHERE provider_id = 'p1' AND status = 'ready' AND provider_credits = 900`)
	r.runner.opts.MaxRowsPerRun = 10
	r.run(t)
	if r.attempts(t, again) != 1 || r.attempts(t, first) != 0 {
		t.Fatal("the credit of the voided row was not sent once")
	}
}

// A void and a run at the same time: the payout is voided or has an attempt,
// never both.
func TestVoidAndAllocationExcludeEachOther(t *testing.T) {
	r := newLedgerRunner(t, 50)
	voided, sent := 0, 0
	const rounds = 12
	for i := 0; i < rounds; i++ {
		provider := "race-" + intString(int64(i))
		id := r.payout(t, provider)
		start, done := make(chan struct{}), make(chan int, 1)
		go func() {
			<-start
			time.Sleep(time.Duration(i) * 4 * time.Millisecond)
			done <- postVoidReady(r.voids, provider, voidBody(id, provider, 900, "x")).Code
		}()
		// In the first round the void is finished before the row loop, in the
		// last one it starts after the run; the others race.
		var once sync.Once
		code := 0
		r.onNonceRead = func() {
			once.Do(func() {
				if i < rounds-1 {
					close(start)
				}
				if i == 0 {
					code = <-done
				}
			})
		}
		r.run(t)
		if i == rounds-1 {
			close(start)
		}
		if i > 0 {
			code = <-done
		}
		attempts, status := r.attempts(t, id), payoutStatus(t, r.db, id)
		switch {
		case code == http.StatusOK && attempts == 0 && status == "voided":
			voided++
		case code == http.StatusConflict && attempts == 1 && status != "voided":
			sent++
		default:
			t.Fatalf("round %d: void %d, %d attempts, status %s", i, code, attempts, status)
		}
	}
	if voided == 0 || sent == 0 {
		t.Fatalf("%d voided, %d sent; want both", voided, sent)
	}
}

// SPEC-016 §4.3 step 5a: a held credit does not delay the others. The runner
// releases the row, the next settlement run pays the free credit, and the held
// one is paid once the dispute is won.
func TestRunnerReleasesARowWithAHeldCredit(t *testing.T) {
	r := newLedgerRunner(t, 1)
	id := r.mixedPayout(t, "p1", "buyer")
	other := r.payout(t, "p2")
	r.dispute(t, "dp_1", "buyer")

	r.run(t)
	if r.attempts(t, id) != 0 || payoutStatus(t, r.db, id) != "voided" || r.attempts(t, other) != 1 {
		t.Fatalf("want the held row released and the other sent: %s", r.logs)
	}
	if got := r.int(t, `SELECT COUNT(*) FROM payout_ready_voids WHERE payout_id = ? AND actor = 'payout_runner' AND idempotency_key = 'auto_release:' || payout_id
   AND released_provider_credits = 900 AND withheld_provider_credits = 900`, id); got != 1 {
		t.Fatal("the release has no audit record")
	}
	if n := strings.Count(r.logs.String(), `"event":"payout_ready_released"`); n != 1 || !strings.Contains(r.logs.String(), `"severity":"WARN"`) || !strings.Contains(r.logs.String(), `"released":1`) {
		t.Fatalf("%d release events: %s", n, r.logs)
	}
	r.runner.opts.MaxRowsPerRun = 10
	r.run(t)
	r.settle(t)
	r.settle(t)
	r.run(t)
	if got := r.paidTotal(t); got != 1800 {
		t.Fatalf("sent %d, want p2 and the free credit once", got)
	}
	r.disputeClosed(t, "dp_1", "won")
	for i := 0; i < 2; i++ {
		r.settle(t)
		r.run(t)
	}
	if got := r.paidTotal(t); got != 2700 {
		t.Fatalf("sent %d, want every credit once", got)
	}
	if got := r.int(t, `SELECT COUNT(*) FROM ledger_payout_void_releases`); got != 2 {
		t.Fatalf("%d credits released, want 2", got)
	}
}

// A source credit that stopped being payable is taken out the same way, and
// pages.
func TestRunnerReleasesARowWithAnUnpayableCredit(t *testing.T) {
	r := newLedgerRunner(t, 10)
	id := r.mixedPayout(t, "p1", "buyer")
	r.exec(t, `UPDATE ledger_request_credits SET quarantined = 1, quarantine_reason = 'review' WHERE request_id = 'p1-card'`)
	r.run(t)
	if payoutStatus(t, r.db, id) != "voided" || !strings.Contains(r.logs.String(), `"event":"payout_ready_released","severity":"PAGE"`) {
		t.Fatalf("status %s: %s", payoutStatus(t, r.db, id), r.logs)
	}
	r.settle(t)
	r.run(t)
	if got := r.paidTotal(t); got != 900 {
		t.Fatalf("sent %d, want the payable credit", got)
	}
}

// A row that cannot release its credits waits. It is listed for the operator,
// looked at once an hour, and sent when the hold has ended.
func TestRunnerKeepsAHeldRowItCannotRelease(t *testing.T) {
	r := newLedgerRunner(t, 10)
	rolled, tried := r.mixedPayout(t, "p1", "buyer"), r.mixedPayout(t, "p2", "buyer2")
	// p1 has a third credit that is kept only as an aggregate.
	r.exec(t, `INSERT INTO ledger_settled_rollups (settlement_id, provider_id, hour_utc, model, fault_flag, credit_count, gross_credits, provider_credits, operator_credits, min_ts_utc, max_ts_utc)
SELECT id, provider_id, '2026-01-01T00', 'model-a', 'none', 1, 1000, 900, 100, window_start_utc, window_start_utc FROM ledger_payout_ready WHERE id = ?`, rolled)
	r.exec(t, `UPDATE ledger_payout_ready SET source_credit_count = 3, gross_credits = 3000, provider_credits = 2700, operator_credits = 300 WHERE id = ?`, rolled)
	r.tx(t, func(conn *sql.Conn) error {
		return InsertAttempt(context.Background(), conn, tried, 1, r.runner.opts.Security.HotWalletAddress, r.runner.opts.Security.HotWalletAddress, 1800, 0, NowUTC())
	})
	r.exec(t, `UPDATE payout_attempts SET abandoned_at_utc = ?, abandoned_reason = 'test' WHERE payout_id = ?`, NowUTC(), tried)
	r.dispute(t, "dp_1", "buyer")
	r.dispute(t, "dp_2", "buyer2")
	r.run(t)
	for _, id := range []int64{rolled, tried} {
		if payoutStatus(t, r.db, id) != "ready" {
			t.Fatalf("payout %d was released", id)
		}
	}
	if r.attempts(t, rolled) != 0 || r.attempts(t, tried) != 1 {
		t.Fatalf("a held row was sent: %s", r.logs)
	}
	held, err := r.store.HeldPayouts(context.Background(), "")
	if err != nil || len(held) != 2 || !held[0].SourcesRolledUp || held[1].SourcesRolledUp || held[1].ProviderID != "p2" || held[1].HeldProviderCredits != 900 {
		t.Fatalf("held payouts %+v err %v", held, err)
	}
	// Checked again after an hour, or at once when a hold ended.
	due := func() string {
		t.Helper()
		var at string
		if err := r.db.QueryRow(`SELECT next_check_at_utc FROM payout_source_checks WHERE payout_id = ?`, rolled).Scan(&at); err != nil {
			t.Fatal(err)
		}
		return at
	}
	first := due()
	r.now = r.now.Add(sourceCheckEvery / 2)
	r.run(t)
	if due() != first {
		t.Fatal("the source check was repeated early")
	}
	r.now = r.now.Add(sourceCheckEvery / 2)
	r.run(t)
	if due() == first {
		t.Fatal("the source check was not repeated after an hour")
	}
	r.disputeClosed(t, "dp_1", "won")
	r.run(t)
	if r.attempts(t, rolled) != 1 || r.attempts(t, tried) != 1 {
		t.Fatalf("want the row without a hold sent in the next run: %s", r.logs)
	}

	// A signed transfer ends the wait: the row is neither listed nor decided on.
	r.exec(t, `UPDATE payout_attempts SET abandoned_at_utc = NULL, abandoned_reason = NULL, tx_hash = '0xsigned', raw_signed_tx = x'01', nonce = 999 WHERE payout_id = ?`, tried)
	if held, err := r.store.HeldPayouts(context.Background(), ""); err != nil || len(held) != 0 {
		t.Fatalf("held payouts after the transfer %+v err %v", held, err)
	}
	if review, err := r.store.CardReviewAccountFor(context.Background(), "buyer2"); err != nil || review.ReadyProviderCredits != 0 {
		t.Fatalf("review after the transfer %+v err %v", review, err)
	}
}

// The runner and an operator release one row at the same time: once.
func TestRunnerAndOperatorReleaseOnce(t *testing.T) {
	r := newLedgerRunner(t, 50)
	for i := 0; i < 8; i++ {
		provider := "both-" + intString(int64(i))
		id := r.mixedPayout(t, provider, "buyer-"+provider)
		r.dispute(t, "dp_"+provider, "buyer-"+provider)
		start, done := make(chan struct{}), make(chan int, 1)
		go func() {
			<-start
			time.Sleep(time.Duration(i) * 3 * time.Millisecond)
			done <- postVoidReady(r.voids, provider, voidBody(id, provider, 1800, "x")).Code
		}()
		var once sync.Once
		r.onNonceRead = func() { once.Do(func() { close(start) }) }
		r.run(t)
		if code := <-done; code != http.StatusOK && code != http.StatusConflict {
			t.Fatalf("round %d: void %d", i, code)
		}
		if payoutStatus(t, r.db, id) != "voided" || r.attempts(t, id) != 0 ||
			r.int(t, `SELECT COUNT(*) FROM payout_ready_voids WHERE payout_id = ?`, id) != 1 ||
			r.int(t, `SELECT COUNT(*) FROM ledger_payout_void_releases WHERE payout_id = ?`, id) != 2 {
			t.Fatalf("round %d: the row was not released once", i)
		}
	}
}
