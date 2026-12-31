package billing

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/requestlog"
)

const cardHoldHours = 720

func maturityConfig(minAge, cardHold int) SettlementConfig {
	return SettlementConfig{CadenceDays: 7, MinPayoutCredits: 1, MinCreditAgeHours: minAge, CardFundedHoldHours: cardHold}
}

// settleNow runs settlement for the window that ends now.
func settleNow(t *testing.T, store *Store, cfg SettlementConfig) {
	t.Helper()
	end := time.Now().UTC().Add(time.Second)
	if err := store.RunSettlement(context.Background(), cfg, end.AddDate(0, 0, -7), end); err != nil {
		t.Fatal(err)
	}
}

func cardDeposit(t *testing.T, store *Store, account, pi string, credits int64) {
	t.Helper()
	if _, err := store.CreditStripeDeposit(context.Background(), StripeDepositInput{
		EventID: "evt_" + pi, EventType: "payment_intent.succeeded", PaymentIntentID: pi,
		AccountID: account, StripeCustomerID: "cus_" + account, AmountCredits: credits,
	}, allowanceTestNow); err != nil {
		t.Fatal(err)
	}
}

func holdCardFunded(t *testing.T, store *Store, account, request string) bool {
	t.Helper()
	return scalar(t, store.db, `SELECT card_funded FROM prepaid_holds WHERE account_id = ? AND request_id = ?`, account, request) == 1
}

// fleetWork admits request for account, bills one attempt and ages its
// credit. It returns the credit's id and provider credits.
func fleetWork(t *testing.T, reqStore *requestlog.Store, store *Store, account, request, internalID, provider string, age time.Duration) (int64, int64) {
	t.Helper()
	if d := admitPrepaid(t, store, account, request, 10_000, true); !d.Held {
		t.Fatalf("%s not admitted: %+v", request, d)
	}
	writeAllowanceAttempt(t, reqStore, store, account, request, internalID, 0, provider)
	ageCredit(t, store, internalID, age)
	id := scalar(t, store.db, `SELECT id FROM ledger_request_credits WHERE request_id = ?`, internalID)
	return id, scalar(t, store.db, `SELECT provider_credits FROM ledger_request_credits WHERE id = ?`, id)
}

func ageCredit(t *testing.T, store *Store, internalID string, age time.Duration) {
	t.Helper()
	if _, err := store.db.Exec(`UPDATE ledger_request_credits SET ts_utc = ? WHERE request_id = ?`, sqliteTimeText(time.Now().Add(-age)), internalID); err != nil {
		t.Fatal(err)
	}
}

func creditSettled(t *testing.T, store *Store, id int64) bool {
	t.Helper()
	return scalar(t, store.db, `SELECT settled FROM ledger_request_credits WHERE id = ?`, id) == 1
}

// SPEC-005 §7.9: a credit of a card-funded request waits for its period, is
// selected by the first run after it exactly once, and does not hold back the
// provider's other credits.
func TestCardFundedCreditSettlesOnceAfterThePeriod(t *testing.T) {
	reqStore, store := newRequestAndBillingStores(t)
	cardDeposit(t, store, "card", "pi_1", 1_000_000)
	prepaidAccount(t, store, "crypto", 1_000_000)
	cfg := maturityConfig(0, cardHoldHours)
	period := cardHoldHours * time.Hour

	cardID, cardCredits := fleetWork(t, reqStore, store, "card", "r1", "c-1", "provider-a", period-time.Hour)
	cryptoID, cryptoCredits := fleetWork(t, reqStore, store, "crypto", "r1", "c-2", "provider-a", time.Hour)
	if !holdCardFunded(t, store, "card", "r1") || holdCardFunded(t, store, "crypto", "r1") {
		t.Fatal("hold classification does not follow the funding")
	}

	settleNow(t, store, cfg)
	if creditSettled(t, store, cardID) || !creditSettled(t, store, cryptoID) {
		t.Fatal("first run: want only the crypto-funded credit settled")
	}
	if got := scalar(t, store.db, `SELECT SUM(provider_credits) FROM ledger_payout_ready`); got != cryptoCredits {
		t.Fatalf("first payout %d, want %d", got, cryptoCredits)
	}
	if got := scalar(t, store.db, `SELECT COUNT(*) FROM spec022_payable_request_credits WHERE id = ?`, cardID); got != 0 {
		t.Fatal("a deferred credit is shown as payable")
	}

	ageCredit(t, store, "c-1", period+time.Minute)
	for i := 0; i < 3; i++ {
		// Distinct windows, as consecutive weekly runs are.
		end := time.Now().UTC().Add(time.Duration(i+1) * time.Hour)
		if err := store.RunSettlement(context.Background(), cfg, end.AddDate(0, 0, -7), end); err != nil {
			t.Fatal(err)
		}
	}
	if !creditSettled(t, store, cardID) {
		t.Fatal("the matured credit was not settled")
	}
	if got := scalar(t, store.db, `SELECT SUM(provider_credits) FROM ledger_payout_ready`); got != cryptoCredits+cardCredits {
		t.Fatalf("payouts %d, want %d: each credit exactly once", got, cryptoCredits+cardCredits)
	}
	if got := scalar(t, store.db, `SELECT COUNT(*) FROM ledger_payout_ready`); got != 2 {
		t.Fatalf("%d payout rows, want 2", got)
	}
}

// The period changes only when a credit settles, never whether the buyer is
// charged for it.
func TestCardFundedPeriodDoesNotChangeTheBuyerCharge(t *testing.T) {
	reqStore, store := newRequestAndBillingStores(t)
	ctx := context.Background()
	cardDeposit(t, store, "card", "pi_1", 1_000_000)
	if err := store.ApplySettlementMaturity(ctx, maturityConfig(24, cardHoldHours)); err != nil {
		t.Fatal(err)
	}
	fleetWork(t, reqStore, store, "card", "r1", "c-1", "provider-a", time.Minute)
	gross := scalar(t, store.db, `SELECT gross_credits FROM ledger_request_credits`)
	if err := store.ClosePrepaidHold(ctx, "card", "r1", allowanceTestNow); err != nil {
		t.Fatal(err)
	}
	if n, err := store.ChargePrepaidHolds(ctx, allowanceTestNow.Add(prepaidChargeDelay), time.Hour); err != nil || n != 1 {
		t.Fatalf("charged %d holds err %v", n, err)
	}
	checkPrepaid(t, store, "card", PrepaidBalance{PaidCredits: 1_000_000, SpentCredits: gross})
	if got := scalar(t, store.db, `SELECT COUNT(*) FROM spec022_payable_request_credits`); got != 0 {
		t.Fatal("the credit is payable before its period")
	}
}

// Both switches off is the behaviour without the feature; a marker is still
// written, so turning the period on later covers earlier requests.
func TestSettlementMaturityOffAndTurnedOn(t *testing.T) {
	reqStore, store := newRequestAndBillingStores(t)
	cardDeposit(t, store, "card", "pi_1", 1_000_000)
	first, _ := fleetWork(t, reqStore, store, "card", "r1", "c-1", "provider-a", time.Minute)
	settleNow(t, store, maturityConfig(0, 0))
	if !creditSettled(t, store, first) {
		t.Fatal("period 0 deferred a credit")
	}
	if got := scalar(t, store.db, `SELECT COUNT(*) FROM settlement_maturity_settings`); got != 0 {
		t.Fatal("an unused setting was written")
	}

	second, _ := fleetWork(t, reqStore, store, "card", "r2", "c-2", "provider-b", time.Minute)
	settleNow(t, store, maturityConfig(0, cardHoldHours))
	if creditSettled(t, store, second) {
		t.Fatal("the period does not cover a request from before it was turned on")
	}
	if got := scalar(t, store.db, `SELECT COUNT(*) FROM spec022_payable_request_credits WHERE id = ?`, first); got != 1 {
		t.Fatal("a settled credit stopped being payable")
	}
	settleNow(t, store, maturityConfig(0, 0))
	if !creditSettled(t, store, second) {
		t.Fatal("turning the period off did not release the credit")
	}
}

// settlement.min_credit_age_hours covers every credit; the longer of the two
// periods applies.
func TestSettlementMinimumAgeAppliesToEveryCredit(t *testing.T) {
	_, store := newRequestAndBillingStores(t)
	now := time.Now().UTC()
	insertCreditWithOperator(t, store.db, "young", "provider-a", now.Add(-23*time.Hour), 100)
	insertCreditWithOperator(t, store.db, "old", "provider-a", now.Add(-25*time.Hour), 200)
	insertCreditWithOperator(t, store.db, "old-card", "provider-a", now.Add(-25*time.Hour), 400)
	if _, err := store.db.Exec(`INSERT INTO card_funded_request_credits(request_credit_id, buyer_account_id, created_at_utc) SELECT id, 'buyer', created_at_utc FROM ledger_request_credits WHERE request_id = 'old-card'`); err != nil {
		t.Fatal(err)
	}
	settleNow(t, store, maturityConfig(24, 48))
	if got := scalar(t, store.db, `SELECT provider_credits FROM ledger_payout_ready`); got != 200 {
		t.Fatalf("payout %d, want 200", got)
	}
	if got := scalar(t, store.db, `SELECT SUM(provider_credits) FROM spec022_payable_request_credits`); got != 200 {
		t.Fatalf("payable %d, want 200", got)
	}
}

// Running a completed window again does not grow its payout with credits that
// matured after the row was written.
func TestSettlementRerunDoesNotAddLaterMaturities(t *testing.T) {
	_, store := newRequestAndBillingStores(t)
	cfg := maturityConfig(1, 0)
	end := time.Now().UTC().Add(time.Second)
	run := func(end time.Time) {
		t.Helper()
		if err := store.RunSettlement(context.Background(), cfg, end.AddDate(0, 0, -7), end); err != nil {
			t.Fatal(err)
		}
	}
	insertCreditWithOperator(t, store.db, "a", "provider-a", end.Add(-2*time.Hour), 100)
	run(end)
	// This credit matured half an hour ago; the row predates that.
	insertCreditWithOperator(t, store.db, "b", "provider-a", end.Add(-90*time.Minute), 200)
	if _, err := store.db.Exec(`UPDATE ledger_payout_ready SET created_at_utc = ?`, sqliteTimeText(end.Add(-45*time.Minute))); err != nil {
		t.Fatal(err)
	}
	run(end)
	if got := scalar(t, store.db, `SELECT provider_credits FROM ledger_payout_ready`); got != 100 {
		t.Fatalf("payout grew to %d on a rerun", got)
	}
	run(end.Add(time.Hour))
	if got := scalar(t, store.db, `SELECT SUM(provider_credits) FROM ledger_payout_ready`); got != 300 {
		t.Fatalf("payouts %d, want 300", got)
	}
}

// SPEC-052-R003: with both kinds of deposit, a hold is card-funded once the
// unspent crypto net of open holds does not cover it.
func TestPrepaidHoldClassificationMixedBalance(t *testing.T) {
	_, store := newRequestAndBillingStores(t)
	prepaidAccount(t, store, "mixed", 100_000)
	if d := admitPrepaid(t, store, "mixed", "before-card", 10_000, true); !d.Held || holdCardFunded(t, store, "mixed", "before-card") {
		t.Fatal("an account without card deposits got a card-funded hold")
	}
	cardDeposit(t, store, "mixed", "pi_1", 1_000_000)
	for _, step := range []struct {
		request string
		bound   int64
		want    bool
	}{
		{"covered", 60_000, false},  // 90,000 crypto left
		{"exact", 30_000, false},    // 30,000 left
		{"uncovered", 1, true},      // none left
		{"zero-bound", 0, true},     // nothing covers it
		{"card-only", 50_000, true}, //
	} {
		if d := admitPrepaid(t, store, "mixed", step.request, step.bound, true); !d.Held {
			t.Fatalf("%s: %+v", step.request, d)
		}
		if got := holdCardFunded(t, store, "mixed", step.request); got != step.want {
			t.Fatalf("%s: card_funded %v, want %v", step.request, got, step.want)
		}
	}
}

// A retry that adds card-funded bound marks the hold and the credits the
// request already has; a later crypto deposit never clears the mark, through
// retries, a charge and a reopen.
func TestCardFundedMarkIsSticky(t *testing.T) {
	reqStore, store := newRequestAndBillingStores(t)
	ctx := context.Background()
	prepaidAccount(t, store, "mixed", 100_000)
	cardDeposit(t, store, "mixed", "pi_1", 1_000_000)
	marks := func() int64 { return scalar(t, store.db, `SELECT COUNT(*) FROM card_funded_request_credits`) }

	if d := admitPrepaid(t, store, "mixed", "r", 90_000, true); !d.Held || holdCardFunded(t, store, "mixed", "r") {
		t.Fatal("first attempt is covered by crypto")
	}
	writeAllowanceAttempt(t, reqStore, store, "mixed", "r", "c-1", 0, "provider-a")
	if marks() != 0 {
		t.Fatal("a crypto-funded credit was marked")
	}
	if d := admitPrepaid(t, store, "mixed", "r", 90_000, false); !d.Held || !holdCardFunded(t, store, "mixed", "r") {
		t.Fatal("the retry's bound is not covered by crypto")
	}
	if marks() != 1 {
		t.Fatalf("%d credits marked after the retry, want the earlier one", marks())
	}
	writeAllowanceAttempt(t, reqStore, store, "mixed", "r", "c-2", 0, "provider-b")
	if marks() != 2 {
		t.Fatalf("%d credits marked, want both attempts", marks())
	}

	p := PrepaidPayment{Payer: "0xpayer", Nonce: "nonce-more", AccountID: "mixed", PayTo: "0xpayto", AmountCredits: 9_000_000, FromBlock: 10, ValidBefore: 20}
	if _, err := store.BeginPrepaidPayment(ctx, p, allowanceTestNow); err != nil {
		t.Fatal(err)
	}
	if err := store.CreditPrepaidPayment(ctx, p.Payer, p.Nonce, "0xtx-more", allowanceTestNow); err != nil {
		t.Fatal(err)
	}
	admitPrepaid(t, store, "mixed", "r", 10, false)
	for i := 0; i < 3; i++ {
		if err := store.ClosePrepaidHold(ctx, "mixed", "r", allowanceTestNow); err != nil {
			t.Fatal(err)
		}
	}
	if n, err := store.ChargePrepaidHolds(ctx, allowanceTestNow.Add(prepaidChargeDelay), time.Hour); err != nil || n != 1 {
		t.Fatalf("charged %d err %v", n, err)
	}
	admitPrepaid(t, store, "mixed", "r", 10, false)
	if !holdCardFunded(t, store, "mixed", "r") {
		t.Fatal("reopening a charged hold cleared the mark")
	}
	writeAllowanceAttempt(t, reqStore, store, "mixed", "r", "c-3", 0, "provider-a")
	if marks() != 3 {
		t.Fatalf("%d credits marked, want 3", marks())
	}
	if d := admitPrepaid(t, store, "mixed", "fresh", 10, true); !d.Held || holdCardFunded(t, store, "mixed", "fresh") {
		t.Fatal("a new request covered by the new crypto deposit was marked")
	}
}

// letTimePass moves one credit and its cached bucket into the past without the
// trigger of the write, as if that much time had passed with no write at all.
func letTimePass(t *testing.T, store *Store, requestID string, by time.Duration) {
	t.Helper()
	var ddl, ts, provider string
	if err := store.db.QueryRow(`SELECT sql FROM sqlite_master WHERE name = 'trg_per_lrc_update'`).Scan(&ddl); err != nil {
		t.Fatal(err)
	}
	if err := store.db.QueryRow(`SELECT ts_utc, provider_id FROM ledger_request_credits WHERE request_id = ?`, requestID).Scan(&ts, &provider); err != nil {
		t.Fatal(err)
	}
	at, err := time.Parse(time.RFC3339Nano, ts)
	if err != nil {
		t.Fatal(err)
	}
	past := at.Add(-by)
	if past.Truncate(time.Hour) != at.Truncate(time.Hour) {
		t.Fatal("the credit would change its bucket")
	}
	for _, step := range []struct {
		stmt string
		args []any
	}{
		{`DROP TRIGGER trg_per_lrc_update`, nil},
		{`UPDATE ledger_request_credits SET ts_utc = ? WHERE request_id = ?`, []any{sqliteTimeText(past), requestID}},
		{ddl, nil},
		{`UPDATE provider_earnings_rollup_buckets SET stale_at_utc = strftime('%Y-%m-%dT%H:%M:%fZ', stale_at_utc, ?) WHERE provider_id = ? AND bucket_hour = ?`,
			[]any{fmt.Sprintf("-%d seconds", int64(by/time.Second)), provider, earningsHourKey(at)}},
	} {
		if _, err := store.db.Exec(step.stmt, step.args...); err != nil {
			t.Fatalf("%s: %v", step.stmt, err)
		}
	}
}

// The payable view, the rollup, the summary and the settlement selection
// agree before and after maturity, also when nothing writes in between.
func TestMaturityRollupAndPayableViewAgree(t *testing.T) {
	_, store := newRequestAndBillingStores(t)
	ctx := context.Background()
	now := time.Now().UTC()
	// "soon" is mid-hour and its period ends in half a minute.
	soon := now.Add(-2 * time.Hour).Truncate(time.Hour).Add(30 * time.Minute)
	if _, err := store.db.Exec(`INSERT INTO settlement_maturity_settings VALUES (1, ?, 0, 'x')`, int64(now.Sub(soon)/time.Second)+30); err != nil {
		t.Fatal(err)
	}
	insertCreditWithOperator(t, store.db, "mature", "provider-a", now.Add(-4*time.Hour), 100)
	insertCreditWithOperator(t, store.db, "soon", "provider-a", soon, 200)
	insertCreditWithOperator(t, store.db, "later", "provider-a", now.Add(-time.Minute), 400)
	drainRollup(t, store)
	wins := rollupTestWindows(now.Truncate(24 * time.Hour))
	total := func() int64 {
		t.Helper()
		got, ok, err := store.providerEarningsFromRollup(ctx, "provider-a", earningsWindows{})
		if err != nil || !ok {
			t.Fatalf("rollup read ok=%v err=%v", ok, err)
		}
		return got.pending
	}
	if got := total(); got != 100 {
		t.Fatalf("pending %d, want 100", got)
	}
	letTimePass(t, store, "soon", 3*time.Minute)
	if got := total(); got != 300 {
		t.Fatalf("pending %d after maturity, want 300", got)
	}
	checkRollupMatchesView(t, store, []string{"provider-a"}, wins)
	drainRollup(t, store)
	checkRollupMatchesView(t, store, []string{"provider-a"}, wins)

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/admin/ledger/summary", nil)
	req.Header.Set("Authorization", "Bearer operator")
	store.Handlers("operator", fakeTokens{}, true, 60).ServeHTTP(rec, req)
	for _, want := range []string{`"maturing_provider_credits":400`, `"total_provider_credits":700`} {
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), want) {
			t.Fatalf("summary status=%d body=%s; missing %s", rec.Code, rec.Body.String(), want)
		}
	}

	// A changed period reaches cached buckets at once.
	if err := store.ApplySettlementMaturity(ctx, maturityConfig(0, 0)); err != nil {
		t.Fatal(err)
	}
	if got := total(); got != 700 {
		t.Fatalf("pending %d with the period off, want 700", got)
	}
	settleNow(t, store, maturityConfig(1, 0))
	if got := scalar(t, store.db, `SELECT provider_credits FROM ledger_payout_ready`); got != 300 {
		t.Fatalf("payout %d, want the 300 the view showed", got)
	}
	// Settled credits stay payable whatever the period becomes.
	if err := store.ApplySettlementMaturity(ctx, maturityConfig(48, 0)); err != nil {
		t.Fatal(err)
	}
	if got := total(); got != 300 {
		t.Fatalf("pending %d, want the 300 settled credits", got)
	}
	drainRollup(t, store)
	checkRollupMatchesView(t, store, []string{"provider-a"}, wins)
}

// SPEC-022 R-15.6: evidence that leaves while a credit is deferred leaves a
// tombstone, and the credit still settles after its period.
func TestDeferredCreditSettlesFromItsTombstone(t *testing.T) {
	_, store := newRequestAndBillingStores(t)
	now := time.Now().UTC()
	id := insertRollupCredit(t, store.db, rollupCredit{requestID: "archived", provider: "provider-a", ts: sqliteTimeText(now.Add(-2 * time.Hour)), model: "model-a", credits: 100, enforce: true})
	if _, err := store.db.Exec(`INSERT INTO ledger_operator_credits (request_credit_id, request_id, attempt_n, provider_id, ts_utc, gross_credits, operator_share_bps, operator_credits, fault_flag, created_at_utc)
SELECT id, request_id, attempt_n, provider_id, ts_utc, gross_credits, 10000 - provider_share_bps, gross_credits - provider_credits, fault_flag, created_at_utc FROM ledger_request_credits`); err != nil {
		t.Fatal(err)
	}
	ensureTestEvidenceArchive(t, store)
	if _, err := store.db.Exec(tombstoneSQL, "archived"); err != nil {
		t.Fatal(err)
	}
	if got := scalar(t, store.db, `SELECT COUNT(*) FROM spec022_qualified_request_credits WHERE id = ?`, id); got != 1 {
		t.Fatal("the tombstone does not qualify the credit")
	}
	settleNow(t, store, maturityConfig(3, 0))
	if creditSettled(t, store, id) {
		t.Fatal("settled before its period")
	}
	settleNow(t, store, maturityConfig(1, 0))
	if !creditSettled(t, store, id) {
		t.Fatal("not settled after its period")
	}
}

// downgradeMaturitySchema removes everything the maturity migration adds.
func downgradeMaturitySchema(t *testing.T, db *sql.DB) {
	t.Helper()
	for _, stmt := range []string{
		`DROP VIEW spec022_payable_request_credits`,
		`DROP VIEW spec022_qualified_request_credits`,
		`DROP TRIGGER trg_card_funded_credit_insert`,
		`DROP TRIGGER trg_card_funded_credit_delete`,
		`DROP TRIGGER trg_card_funded_hold_update`,
		`DROP TRIGGER trg_per_sms_lrc_settled`,
		`DROP TRIGGER trg_card_hold_dispute_insert`,
		`DROP TRIGGER trg_card_hold_dispute_update`,
		`DROP TRIGGER trg_card_hold_freeze_insert`,
		`DROP TRIGGER trg_card_hold_freeze_update`,
		`DROP TRIGGER trg_card_hold_customer_insert`,
		`DROP TRIGGER trg_card_hold_customer_update`,
		`DROP TRIGGER trg_lrc_settled_link_immutable`,
		`DROP TABLE card_funded_account_holds`,
		`DROP TABLE ledger_payout_void_releases`,
		`DROP TRIGGER trg_cfrc_decision`,
		`DROP TRIGGER trg_cfrc_insert`,
		`DROP TABLE card_topup_reservations`,
		`ALTER TABLE prepaid_stripe_auto_recharge DROP COLUMN tracked_failures`,
		`DROP TABLE card_funding_decisions`,
		`DROP TABLE card_dispute_releases`,
		`DROP TABLE card_hold_reasons`,
		`DROP TABLE card_hold_reminders`,
		`DROP INDEX idx_prepaid_stripe_payments_card_lookup`,
		`DROP INDEX idx_prepaid_stripe_payments_card_fp`,
		`ALTER TABLE prepaid_stripe_payments DROP COLUMN card_lookup_method_id`,
		`ALTER TABLE prepaid_stripe_payments DROP COLUMN card_lookup_tries`,
		`ALTER TABLE prepaid_stripe_payments DROP COLUMN card_lookup_next_unix`,
		`DROP TABLE card_funded_request_credits`,
		`DROP TABLE settlement_maturity_settings`,
		`ALTER TABLE prepaid_holds DROP COLUMN card_funded`,
		`ALTER TABLE prepaid_stripe_payments DROP COLUMN card_fingerprint`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
}

// Rows from before the migration carry no marker and settle as before; the
// migration runs again without changing anything.
func TestSettlementMaturityMigrationOnAnOldDatabase(t *testing.T) {
	reqStore, store := newRequestAndBillingStores(t)
	ctx := context.Background()
	cardDeposit(t, store, "card", "pi_1", 1_000_000)
	old, _ := fleetWork(t, reqStore, store, "card", "old", "c-1", "provider-a", time.Minute)
	downgradeMaturitySchema(t, store.db)
	for i := 0; i < 2; i++ {
		if err := store.migrate(ctx); err != nil {
			t.Fatalf("migration run %d: %v", i+1, err)
		}
	}
	if holdCardFunded(t, store, "card", "old") {
		t.Fatal("the migration classified an old hold")
	}
	fresh, _ := fleetWork(t, reqStore, store, "card", "new", "c-2", "provider-a", time.Minute)
	if err := store.migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if !holdCardFunded(t, store, "card", "new") {
		t.Fatal("a later migration run lost a classification")
	}
	settleNow(t, store, maturityConfig(0, cardHoldHours))
	if !creditSettled(t, store, old) || creditSettled(t, store, fresh) {
		t.Fatal("want the old credit settled and the new one deferred")
	}
}

// A binary without this feature writes holds without the column and rebuilds
// only its own view; both work on a migrated database.
func TestSettlementMaturitySchemaAcceptsOlderWrites(t *testing.T) {
	reqStore, store := newRequestAndBillingStores(t)
	ctx := context.Background()
	if _, err := store.db.ExecContext(ctx, `
INSERT INTO prepaid_holds (account_id, request_id, model, bound_credits, after_credit_id, status, created_at_utc, process_epoch)
VALUES ('acct', 'r', 'model-a', 10, 0, 'active', '2026-12-01T00:00:00Z', 'p')`); err != nil {
		t.Fatal(err)
	}
	writeAllowanceAttempt(t, reqStore, store, "acct", "r", "c-1", 0, "provider-a")
	if err := store.ApplySettlementMaturity(ctx, maturityConfig(24, 0)); err != nil {
		t.Fatal(err)
	}
	ageCredit(t, store, "c-1", time.Minute)
	if _, err := store.db.ExecContext(ctx, spec022CreditsViewSQL(payableCreditsView, "")); err != nil {
		t.Fatal(err)
	}
	if got := scalar(t, store.db, `SELECT COUNT(*) FROM spec022_payable_request_credits`); got != 1 {
		t.Fatalf("payable %d under the older view, want 1", got)
	}
	if err := store.migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if got := scalar(t, store.db, `SELECT COUNT(*) FROM spec022_payable_request_credits`); got != 0 {
		t.Fatal("the current view was not restored")
	}
}

func TestSettlementMaturityRejectsNegativePeriods(t *testing.T) {
	_, store := newRequestAndBillingStores(t)
	if err := store.ApplySettlementMaturity(context.Background(), maturityConfig(-1, 0)); err == nil {
		t.Fatal("a negative period was accepted")
	}
}
