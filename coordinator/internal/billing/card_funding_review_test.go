package billing

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/computeintegrity"
	"github.com/augstar/macprovider-coordinator/internal/sqliteutil"
)

const cardPeriod = cardHoldHours * time.Hour

func openDispute(t *testing.T, store *Store, id, pi string) {
	t.Helper()
	if _, err := store.ApplyStripeDisputeCreated(context.Background(), "evt_open_"+id, id, pi, 1_000_000, allowanceTestNow); err != nil {
		t.Fatal(err)
	}
}

func closeDispute(t *testing.T, store *Store, id, status string) {
	t.Helper()
	if _, err := store.ApplyStripeDisputeClosed(context.Background(), "evt_close_"+id, id, status, allowanceTestNow); err != nil {
		t.Fatal(err)
	}
}

func accountHeld(t *testing.T, store *Store, account string) bool {
	t.Helper()
	return scalar(t, store.db, `SELECT COUNT(*) FROM card_funded_account_holds WHERE account_id = ?`, account) == 1
}

func holdVersion(t *testing.T, store *Store, account string) int64 {
	t.Helper()
	return scalar(t, store.db, `SELECT COALESCE(MAX(latest_reason_id), 0) FROM card_funded_account_holds WHERE account_id = ?`, account)
}

// waiting is the provider's waiting credits after the rollup caught up.
func waiting(t *testing.T, store *Store, provider string) waitingCredits {
	t.Helper()
	drainRollup(t, store)
	got, ok, err := store.providerWaitingCredits(context.Background(), provider)
	if err != nil || !ok {
		t.Fatalf("waiting credits ok=%v err=%v", ok, err)
	}
	return got
}

func revalidate(t *testing.T, store *Store, payoutID int64) PayoutReadyCheck {
	t.Helper()
	conn, err := store.db.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	got, err := store.RevalidatePayoutReadyTx(context.Background(), conn, payoutID, nil)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func voidPayout(t *testing.T, store *Store, payoutID int64) (PayoutVoid, error) {
	t.Helper()
	var out PayoutVoid
	err := store.withImmediateTx(context.Background(), func(conn *sql.Conn) error {
		var err error
		out, err = store.VoidPayoutReadyTx(context.Background(), conn, payoutID, nil)
		return err
	})
	return out, err
}

// settleWindow runs one of several distinct windows, as weekly runs are.
func settleWindow(t *testing.T, store *Store, cfg SettlementConfig, n int) {
	t.Helper()
	end := time.Now().UTC().Add(time.Duration(n) * time.Hour)
	if err := store.RunSettlement(context.Background(), cfg, end.AddDate(0, 0, -7), end); err != nil {
		t.Fatal(err)
	}
}

// SPEC-005 §7.9: an open dispute holds a credit that is past its period. The
// view, the rollup, the settlement and the check before a transfer agree, and
// a dispute closed in our favour lets the credit settle once.
func TestDisputeHoldsMaturedCreditsUntilItIsWon(t *testing.T) {
	reqStore, store := newRequestAndBillingStores(t)
	ctx := context.Background()
	cardDeposit(t, store, "card", "pi_1", 1_000_000)
	cfg := maturityConfig(0, cardHoldHours)
	if err := store.ApplySettlementMaturity(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	matured, credits := fleetWork(t, reqStore, store, "card", "r1", "c-1", "provider-a", cardPeriod+time.Hour)
	young, _ := fleetWork(t, reqStore, store, "card", "r2", "c-2", "provider-a", time.Hour)
	wins := rollupTestWindows(time.Now().UTC().Truncate(24 * time.Hour))
	pending := func(want int64) {
		t.Helper()
		for i := 0; i < 2; i++ {
			got, ok, err := store.providerEarningsFromRollup(ctx, "provider-a", earningsWindows{})
			if err != nil || !ok || got.pending != want {
				t.Fatalf("pending %d ok=%v err=%v, want %d", got.pending, ok, err, want)
			}
			checkRollupMatchesView(t, store, []string{"provider-a"}, wins)
			drainRollup(t, store)
		}
	}
	drainRollup(t, store)
	pending(credits)

	openDispute(t, store, "dp_1", "pi_1")
	pending(0)
	ageCredit(t, store, "c-2", cardPeriod+time.Hour)
	pending(0)
	settleWindow(t, store, cfg, 1)
	if creditSettled(t, store, matured) || creditSettled(t, store, young) {
		t.Fatal("a held credit settled")
	}

	closeDispute(t, store, "dp_1", "won")
	if accountHeld(t, store, "card") {
		t.Fatal("a won dispute kept the hold")
	}
	pending(2 * credits)
	for n := 2; n < 5; n++ {
		settleWindow(t, store, cfg, n)
	}
	if got := scalar(t, store.db, `SELECT SUM(provider_credits) FROM ledger_payout_ready`); got != 2*credits {
		t.Fatalf("payouts %d, want %d", got, 2*credits)
	}
	pending(2 * credits)
}

// A hold applies when both periods are off too.
func TestDisputeHoldsWithoutAPeriod(t *testing.T) {
	reqStore, store := newRequestAndBillingStores(t)
	cardDeposit(t, store, "card", "pi_1", 1_000_000)
	id, _ := fleetWork(t, reqStore, store, "card", "r1", "c-1", "provider-a", time.Hour)
	openDispute(t, store, "dp_1", "pi_1")
	settleWindow(t, store, maturityConfig(0, 0), 1)
	if creditSettled(t, store, id) {
		t.Fatal("a held credit settled")
	}
}

// Every payment reason holds the account; a freeze set by hand does not.
func TestAccountHoldFollowsItsReasons(t *testing.T) {
	_, store := newRequestAndBillingStores(t)
	ctx := context.Background()
	for _, account := range []string{"warned", "manual", "owing", "lost"} {
		cardDeposit(t, store, account, "pi_"+account, 1_000_000)
	}
	if _, frozen, err := store.FreezeOnFraudWarning(ctx, "issfr_1", "pi_warned", "misc", allowanceTestNow); err != nil || !frozen {
		t.Fatalf("frozen %v err %v", frozen, err)
	}
	if _, err := store.FreezeAccount(ctx, "manual", "check", allowanceTestNow); err != nil {
		t.Fatal(err)
	}
	if !accountHeld(t, store, "warned") || accountHeld(t, store, "manual") || accountHeld(t, store, "owing") {
		t.Fatal("holds do not follow the freezes")
	}
	if _, err := store.UnfreezeAccount(ctx, "warned", "checked", 0, allowanceTestNow); err != nil {
		t.Fatal(err)
	}
	if accountHeld(t, store, "warned") {
		t.Fatal("a released freeze kept the hold")
	}
	set := func(owed int64) {
		t.Helper()
		if _, err := store.db.Exec(`UPDATE prepaid_stripe_customers SET clawback_owed_credits = ? WHERE account_id = 'owing'`, owed); err != nil {
			t.Fatal(err)
		}
	}
	set(5)
	if !accountHeld(t, store, "owing") {
		t.Fatal("an owed clawback does not hold")
	}
	set(3)
	set(0)
	if accountHeld(t, store, "owing") {
		t.Fatal("a repaid clawback kept the hold")
	}
	openDispute(t, store, "dp_lost", "pi_lost")
	closeDispute(t, store, "dp_lost", "lost")
	if !accountHeld(t, store, "lost") {
		t.Fatal("a lost dispute ended the hold")
	}

	// A start on a database whose hold rows are missing or left over brings
	// them in line.
	if _, err := store.db.Exec(`DELETE FROM card_funded_account_holds; INSERT INTO card_funded_account_holds VALUES ('manual', 'x', 1)`); err != nil {
		t.Fatal(err)
	}
	if err := store.migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if !accountHeld(t, store, "lost") || accountHeld(t, store, "manual") {
		t.Fatal("holds were not brought in line at start")
	}
}

// Credits of a lost payment stay out until an operator releases them or voids
// them for good; each decision is recorded once.
func TestOperatorDecidesOnCreditsOfALostDispute(t *testing.T) {
	reqStore, store := newRequestAndBillingStores(t)
	ctx := context.Background()
	cfg := maturityConfig(0, cardHoldHours)
	ids, credits := map[string]int64{}, map[string]int64{}
	for _, account := range []string{"freed", "ended"} {
		cardDeposit(t, store, account, "pi_"+account, 1_000_000)
		ids[account], credits[account] = fleetWork(t, reqStore, store, account, "r1", "c-"+account, "provider-a", cardPeriod+time.Hour)
		openDispute(t, store, "dp_"+account, "pi_"+account)
	}
	in := func(account, action string) CardReviewInput {
		return CardReviewInput{AccountID: account, Action: action, ProviderCredits: credits[account], HoldVersion: holdVersion(t, store, account), Reason: "reviewed", Actor: "operator_key", IdempotencyKey: account + action}
	}
	if _, err := store.DecideCardFunding(ctx, in("ended", CardCreditsVoid), allowanceTestNow); !errors.Is(err, ErrCardReviewDisputeOpen) {
		t.Fatalf("void with an open dispute: %v", err)
	}
	closeDispute(t, store, "dp_freed", "lost")
	closeDispute(t, store, "dp_ended", "lost")
	settleWindow(t, store, cfg, 1)
	if creditSettled(t, store, ids["freed"]) || creditSettled(t, store, ids["ended"]) {
		t.Fatal("credits of a lost payment settled on their own")
	}
	if got := waiting(t, store, "provider-a"); got != (waitingCredits{held: credits["freed"] + credits["ended"]}) {
		t.Fatalf("waiting %+v", got)
	}

	wrong := in("freed", CardCreditsRelease)
	wrong.ProviderCredits++
	if _, err := store.DecideCardFunding(ctx, wrong, allowanceTestNow); !errors.Is(err, ErrCardReviewAmountChanged) {
		t.Fatalf("other amount: %v", err)
	}
	first, err := store.DecideCardFunding(ctx, in("freed", CardCreditsRelease), allowanceTestNow)
	if err != nil || first.CreditCount != 1 || first.ProviderCredits != credits["freed"] {
		t.Fatalf("release %+v err %v", first, err)
	}
	again, err := store.DecideCardFunding(ctx, in("freed", CardCreditsRelease), allowanceTestNow)
	if err != nil || again != first {
		t.Fatalf("repeat %+v err %v", again, err)
	}
	other := in("freed", CardCreditsRelease)
	other.Reason = "something else"
	if _, err := store.DecideCardFunding(ctx, other, allowanceTestNow); !errors.Is(err, ErrPlanIdempotencyConflict) {
		t.Fatalf("same key, other request: %v", err)
	}
	if _, err := store.DecideCardFunding(ctx, in("ended", CardCreditsVoid), allowanceTestNow); err != nil {
		t.Fatal(err)
	}
	late := in("ended", CardCreditsRelease)
	if _, err := store.DecideCardFunding(ctx, late, allowanceTestNow); !errors.Is(err, ErrCardReviewNothingHeld) {
		t.Fatalf("release after a void: %v", err)
	}
	closeDispute(t, store, "dp_ended", "won")
	for n := 2; n < 4; n++ {
		settleWindow(t, store, cfg, n)
	}
	if !creditSettled(t, store, ids["freed"]) || creditSettled(t, store, ids["ended"]) {
		t.Fatal("want the released credit settled and the voided one not")
	}
	if got := waiting(t, store, "provider-a"); got != (waitingCredits{}) {
		t.Fatalf("waiting %+v", got)
	}
	for _, stmt := range []string{
		`UPDATE card_funding_decisions SET reason = 'y'`, `DELETE FROM card_funding_decisions`,
		`UPDATE card_funded_request_credits SET resolution = 'released' WHERE resolution = 'voided'`,
	} {
		if _, err := store.db.Exec(stmt); err == nil {
			t.Fatalf("%s was allowed", stmt)
		}
	}
	acct, err := store.CardReviewAccountFor(ctx, "freed")
	if err != nil || !acct.OnHold || len(acct.Disputes) != 1 || len(acct.Decisions) != 1 || acct.UnsettledCount+acct.ReadyCount != 0 {
		t.Fatalf("account %+v err %v", acct, err)
	}
}

// A dispute after settlement stops the transfer of the ready row, not the
// record of a transfer that happened; a release lets it go.
func TestDisputeHoldsAReadyPayout(t *testing.T) {
	reqStore, store := newRequestAndBillingStores(t)
	ctx := context.Background()
	cardDeposit(t, store, "card", "pi_1", 1_000_000)
	_, credits := fleetWork(t, reqStore, store, "card", "r1", "c-1", "provider-a", cardPeriod+time.Hour)
	settleWindow(t, store, maturityConfig(0, cardHoldHours), 1)
	id := scalar(t, store.db, `SELECT id FROM ledger_payout_ready`)
	if got := revalidate(t, store, id); got != (PayoutReadyCheck{Ready: true, SourcesValid: true}) {
		t.Fatalf("before the dispute: %+v", got)
	}
	openDispute(t, store, "dp_1", "pi_1")
	if got := revalidate(t, store, id); got != (PayoutReadyCheck{Ready: true, SourcesValid: true, OnHold: true}) {
		t.Fatalf("during the dispute: %+v", got)
	}
	pages, err := store.DueCardHoldStarts(ctx)
	if err != nil || len(pages) != 1 || pages[0].Exposure != (CardHoldExposure{ReadyCount: 1, ReadyProviderCredits: credits}) {
		t.Fatalf("pages %+v err %v", pages, err)
	}
	held, err := store.HeldPayouts(ctx, "")
	if err != nil || len(held) != 1 || held[0].PayoutID != id || held[0].ProviderID != "provider-a" || held[0].HeldProviderCredits != credits || held[0].Reason != "clawback_owed, dispute" {
		t.Fatalf("held payouts %+v err %v", held, err)
	}
	if _, err := store.DecideCardFunding(ctx, CardReviewInput{AccountID: "card", Action: CardCreditsRelease, ProviderCredits: credits, HoldVersion: holdVersion(t, store, "card"), Reason: "ok", Actor: "op", IdempotencyKey: "k"}, allowanceTestNow); err != nil {
		t.Fatal(err)
	}
	if got := revalidate(t, store, id); got.OnHold {
		t.Fatal("the released credit still holds the payout")
	}
	openDispute(t, store, "dp_2", "pi_1")
	if got := revalidate(t, store, id); !got.OnHold {
		t.Fatal("a later dispute does not hold the released credit")
	}
	gross := scalar(t, store.db, `SELECT gross_credits FROM ledger_payout_ready`)
	if claimed, err := store.ClaimPayoutReady(ctx, id, gross, "0xtx", "USDC-BASE"); err != nil || !claimed {
		t.Fatalf("claim after a transfer: %v err %v", claimed, err)
	}
}

// SPEC-005 §7.10: a void releases the source credits, and a later window
// settles each of them exactly once.
func TestVoidReleasesCreditsForOneLaterSettlement(t *testing.T) {
	_, store := newRequestAndBillingStores(t)
	ctx := context.Background()
	now := time.Now().UTC()
	cfg := maturityConfig(0, 0)
	insertCreditWithOperator(t, store.db, "a", "provider-a", now.Add(-time.Hour), 100)
	insertCreditWithOperator(t, store.db, "b", "provider-a", now.Add(-time.Hour), 200)
	insertCreditWithOperator(t, store.db, "held-back", "provider-a", now.Add(-time.Hour), 400)
	end := now.Add(time.Second)
	run := func(end time.Time) {
		t.Helper()
		if err := store.RunSettlement(ctx, cfg, end.AddDate(0, 0, -7), end); err != nil {
			t.Fatal(err)
		}
	}
	run(end)
	id := scalar(t, store.db, `SELECT id FROM ledger_payout_ready`)
	unlink := `UPDATE ledger_request_credits SET settled = 0, settlement_id = NULL WHERE request_id = 'a'`
	if _, err := store.db.Exec(unlink); err == nil {
		t.Fatal("a settled credit was unlinked without a void")
	}
	// The third credit fails the source check, so the row cannot be sent.
	if _, err := store.db.Exec(`UPDATE ledger_request_credits SET quarantined = 1, quarantine_reason = 'review' WHERE request_id = 'held-back'`); err != nil {
		t.Fatal(err)
	}
	if got := revalidate(t, store, id); got.SourcesValid {
		t.Fatalf("check %+v", got)
	}
	drainRollup(t, store)
	void, err := voidPayout(t, store, id)
	if err != nil || void != (PayoutVoid{Voided: true, ReleasedCount: 2, ReleasedProviderCredits: 300, WithheldCount: 1, WithheldProviderCredits: 400}) {
		t.Fatalf("void %+v err %v", void, err)
	}
	if again, err := voidPayout(t, store, id); err != nil || again.Voided {
		t.Fatalf("second void %+v err %v", again, err)
	}
	checkRollupMatchesView(t, store, []string{"provider-a"}, rollupTestWindows(now.Truncate(24*time.Hour)))
	if got := scalar(t, store.db, `SELECT SUM(provider_credits) FROM spec022_payable_request_credits`); got != 300 {
		t.Fatalf("payable %d after the void, want 300", got)
	}
	run(end) // the voided window again
	if got := scalar(t, store.db, `SELECT COUNT(*) FROM ledger_payout_ready WHERE status = 'ready'`); got != 0 {
		t.Fatal("the voided window was settled again")
	}
	for i := 1; i < 4; i++ {
		run(end.Add(time.Duration(i) * time.Hour))
	}
	if got := scalar(t, store.db, `SELECT SUM(provider_credits) FROM ledger_payout_ready WHERE status = 'ready'`); got != 300 {
		t.Fatalf("settled %d after the void, want 300 once", got)
	}
	next := scalar(t, store.db, `SELECT id FROM ledger_payout_ready WHERE status = 'ready'`)
	if got := revalidate(t, store, next); !got.SourcesValid {
		t.Fatalf("new row %+v", got)
	}
	if claimed, err := store.ClaimPayoutReady(ctx, id, 700, "0xtx", "USDC-BASE"); err != nil || claimed {
		t.Fatalf("a voided payout was claimed: %v err %v", claimed, err)
	}
	if claimed, err := store.ClaimPayoutReady(ctx, next, 300, "0xtx", "USDC-BASE"); err != nil || !claimed {
		t.Fatalf("claim: %v err %v", claimed, err)
	}
	for _, stmt := range []string{
		unlink,
		`INSERT INTO ledger_payout_void_releases SELECT settlement_id, id, provider_credits, 'x' FROM ledger_request_credits WHERE request_id = 'a'`,
		`DELETE FROM ledger_payout_void_releases`,
	} {
		if _, err := store.db.Exec(stmt); err == nil {
			t.Fatalf("allowed on a consumed payout: %s", stmt)
		}
	}
}

// A credit inside a held compute-integrity hold is not reported as released:
// once unsettled it waits for that hold.
func TestVoidCountsIntegrityHeldCreditsApart(t *testing.T) {
	_, store := newRequestAndBillingStores(t)
	now := time.Now().UTC()
	insertCreditWithOperator(t, store.db, "free", "provider-a", now.Add(-3*time.Hour), 100)
	insertCreditWithOperator(t, store.db, "inside", "provider-a", now.Add(-time.Hour), 200)
	settleNow(t, store, maturityConfig(0, 0))
	id := scalar(t, store.db, `SELECT id FROM ledger_payout_ready`)
	end := now
	if _, err := store.OpenComputeIntegrityHold(context.Background(), "provider-a", "model-a", computeintegrity.HoldKindFailure, now.Add(-2*time.Hour), &end, "test", now); err != nil {
		t.Fatal(err)
	}
	void, err := voidPayout(t, store, id)
	if err != nil || void != (PayoutVoid{Voided: true, ReleasedCount: 1, ReleasedProviderCredits: 100, IntegrityHeldCount: 1, IntegrityHeldProviderCredits: 200}) {
		t.Fatalf("void %+v err %v", void, err)
	}
	if got := scalar(t, store.db, `SELECT SUM(provider_credits) FROM spec022_payable_request_credits`); got != 100 {
		t.Fatalf("payable %d after the void, want the 100 reported as released", got)
	}
}

// Released credits settle in the next run below the minimum, a provider without
// one still waits for it, and the small row can be claimed.
func TestReleasedCreditsSettleBelowTheMinimum(t *testing.T) {
	_, store := newRequestAndBillingStores(t)
	ctx := context.Background()
	now := time.Now().UTC()
	cfg := maturityConfig(0, 0)
	cfg.MinPayoutCredits = 500
	insertCreditWithOperator(t, store.db, "small", "provider-a", now.Add(-time.Hour), 100)
	insertCreditWithOperator(t, store.db, "large", "provider-a", now.Add(-time.Hour), 400)
	insertCreditWithOperator(t, store.db, "other", "provider-b", now.Add(-time.Hour), 499)
	settleNow(t, store, cfg)
	id := scalar(t, store.db, `SELECT id FROM ledger_payout_ready`)
	if _, err := store.db.Exec(`UPDATE ledger_request_credits SET quarantined = 1, quarantine_reason = 'review' WHERE request_id = 'large'`); err != nil {
		t.Fatal(err)
	}
	if void, err := voidPayout(t, store, id); err != nil || void.ReleasedProviderCredits != 100 {
		t.Fatalf("void %+v err %v", void, err)
	}
	end := now.Add(time.Hour)
	if err := store.RunSettlement(ctx, cfg, end.AddDate(0, 0, -7), end); err != nil {
		t.Fatal(err)
	}
	if got := scalar(t, store.db, `SELECT COUNT(*) FROM ledger_payout_ready WHERE status = 'ready'`); got != 1 {
		t.Fatalf("%d ready rows, want the released one only", got)
	}
	next := scalar(t, store.db, `SELECT id FROM ledger_payout_ready WHERE status = 'ready' AND provider_id = 'provider-a' AND provider_credits = 100 AND min_payout_credits = 0`)
	if got := revalidate(t, store, next); !got.Ready || !got.SourcesValid {
		t.Fatalf("small row %+v", got)
	}
	if claimed, err := store.ClaimPayoutReady(ctx, next, 100, "0xtx", "USDC-BASE"); err != nil || !claimed {
		t.Fatalf("claim: %v err %v", claimed, err)
	}
}

// Released credits of nothing make no payout row.
func TestReleasedZeroCreditsDoNotSettle(t *testing.T) {
	_, store := newRequestAndBillingStores(t)
	now := time.Now().UTC()
	insertCreditWithOperator(t, store.db, "zero", "provider-a", now.Add(-time.Hour), 0)
	insertCreditWithOperator(t, store.db, "paid", "provider-a", now.Add(-time.Hour), 600)
	cfg := maturityConfig(0, 0)
	cfg.MinPayoutCredits = 500
	settleNow(t, store, cfg)
	if _, err := store.db.Exec(`UPDATE ledger_request_credits SET quarantined = 1, quarantine_reason = 'review' WHERE request_id = 'paid'`); err != nil {
		t.Fatal(err)
	}
	if void, err := voidPayout(t, store, scalar(t, store.db, `SELECT id FROM ledger_payout_ready`)); err != nil || void.ReleasedCount != 1 || void.ReleasedProviderCredits != 0 {
		t.Fatalf("void %+v err %v", void, err)
	}
	end := now.Add(time.Hour)
	if err := store.RunSettlement(context.Background(), cfg, end.AddDate(0, 0, -7), end); err != nil {
		t.Fatal(err)
	}
	if got := scalar(t, store.db, `SELECT COUNT(*) FROM ledger_payout_ready WHERE status = 'ready'`); got != 0 {
		t.Fatalf("%d ready rows, want none", got)
	}
}

// The source check and the void find the credits through an index.
func TestPayoutSourceReadsUseTheProviderIndex(t *testing.T) {
	_, store := newRequestAndBillingStores(t)
	var id, parent, unused int
	var detail string
	if err := store.db.QueryRow(`EXPLAIN QUERY PLAN SELECT COUNT(*) FROM ledger_request_credits WHERE provider_id = 'p' AND settlement_id = 1`).Scan(&id, &parent, &unused, &detail); err != nil {
		t.Fatal(err)
	}
	if len(detail) < 6 || detail[:6] != "SEARCH" {
		t.Fatalf("plan %q", detail)
	}
}

// A run started with older settings uses the ones a reload stored meanwhile.
func TestSettlementUsesReloadedPeriods(t *testing.T) {
	_, store := newRequestAndBillingStores(t)
	ctx := context.Background()
	insertCreditWithOperator(t, store.db, "a", "provider-a", time.Now().Add(-2*time.Hour), 100)
	started, reloaded := maturityConfig(0, 0), maturityConfig(24, cardHoldHours)
	store.SetSettlementConfig(reloaded)
	if err := store.ApplySettlementMaturity(ctx, reloaded); err != nil {
		t.Fatal(err)
	}
	settleWindow(t, store, started, 1)
	if got := scalar(t, store.db, `SELECT COUNT(*) FROM ledger_payout_ready`); got != 0 {
		t.Fatal("the run settled under the older periods")
	}
	if got := store.SettlementConfig(started); got != reloaded {
		t.Fatalf("configuration %+v, want the reloaded one", got)
	}
	if got := scalar(t, store.db, `SELECT min_age_seconds FROM settlement_maturity_settings`); got != 24*3600 {
		t.Fatalf("stored period %d", got)
	}
}

// Ledger recovery writes the credit long after the request; it is marked like
// one from the hot path.
func TestRecoveredCreditIsMarkedCardFunded(t *testing.T) {
	reqStore, store := newRequestAndBillingStores(t)
	ctx := context.Background()
	cardDeposit(t, store, "card", "pi_1", 1_000_000)
	if d := admitPrepaid(t, store, "card", "r1", 10_000, true); !d.Held {
		t.Fatalf("%+v", d)
	}
	input, row := testHotPathInput(t, store)
	row.AccountID, row.ExternalRequestID = "card", "r1"
	if err := store.WriteRequestLogWithIdentity(ctx, reqStore, row, input); err != nil {
		t.Fatal(err)
	}
	if err := store.RecoverLedger(ctx, RecoverInput{ScanFrom: row.TSUtc.Add(-time.Minute), ScanTo: row.TSUtc.Add(time.Minute), Source: "startup_scan"}); err != nil {
		t.Fatal(err)
	}
	if got := scalar(t, store.db, `SELECT COUNT(*) FROM ledger_request_credits`); got != 1 {
		t.Fatalf("%d credits recovered", got)
	}
	if got := scalar(t, store.db, `SELECT COUNT(*) FROM card_funded_request_credits WHERE buyer_account_id = 'card'`); got != 1 {
		t.Fatal("the recovered credit is not marked")
	}
}

// A charge that crypto deposits do not cover marks the request, also when the
// bound at admission was covered.
func TestChargeAboveTheBoundMarksTheRequest(t *testing.T) {
	reqStore, store := newRequestAndBillingStores(t)
	ctx := context.Background()
	prepaidAccount(t, store, "mixed", 5)
	cardDeposit(t, store, "mixed", "pi_1", 1_000_000)
	if d := admitPrepaid(t, store, "mixed", "r1", 5, true); !d.Held || holdCardFunded(t, store, "mixed", "r1") {
		t.Fatalf("the bound is covered: %+v", d)
	}
	if gross := writeAllowanceAttempt(t, reqStore, store, "mixed", "r1", "c-1", 0, "provider-a"); gross <= 5 {
		t.Fatalf("fixture gross %d", gross)
	}
	if err := store.ClosePrepaidHold(ctx, "mixed", "r1", allowanceTestNow); err != nil {
		t.Fatal(err)
	}
	if n, err := store.ChargePrepaidHolds(ctx, allowanceTestNow.Add(prepaidChargeDelay), time.Hour); err != nil || n != 1 {
		t.Fatalf("charged %d err %v", n, err)
	}
	if !holdCardFunded(t, store, "mixed", "r1") || scalar(t, store.db, `SELECT COUNT(*) FROM card_funded_request_credits`) != 1 {
		t.Fatal("the charged request is not marked")
	}
}

// The maturing figure names when the first credit matures by age.
func TestProviderMaturingCredits(t *testing.T) {
	reqStore, store := newRequestAndBillingStores(t)
	ctx := context.Background()
	cardDeposit(t, store, "card", "pi_1", 1_000_000)
	if err := store.ApplySettlementMaturity(ctx, maturityConfig(0, cardHoldHours)); err != nil {
		t.Fatal(err)
	}
	fleetWork(t, reqStore, store, "card", "r1", "c-1", "provider-a", time.Hour)
	_, credits := fleetWork(t, reqStore, store, "card", "r2", "c-2", "provider-a", 48*time.Hour)
	fleetWork(t, reqStore, store, "card", "r3", "c-3", "provider-a", cardPeriod+time.Hour)
	got := waiting(t, store, "provider-a")
	if got.ageing != 2*credits || got.held != 0 {
		t.Fatalf("waiting %+v, want %d", got, 2*credits)
	}
	at, err := time.Parse(time.RFC3339, got.earliest)
	want := time.Now().Add(cardPeriod - 48*time.Hour)
	if err != nil || at.Before(want.Add(-time.Minute)) || at.After(want.Add(2*time.Minute)) {
		t.Fatalf("earliest %q, want about %s", got.earliest, want)
	}
	earnings := func() map[string]any {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/providers/provider-a/earnings", nil)
		req.Header.Set("Authorization", "Bearer good")
		rec := httptest.NewRecorder()
		store.Handlers("operator", fakeTokens{"good": "provider-a"}, true, 60).ServeHTTP(rec, req)
		var out map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || rec.Code != http.StatusOK {
			t.Fatalf("status %d err %v: %s", rec.Code, err, rec.Body)
		}
		return out
	}
	if out := earnings(); out["maturing_credits"] != float64(2*credits) || out["total_credits"] != float64(credits) || out["maturing_earliest_at_utc"] != got.earliest || out["usdc_maturing"] == nil {
		t.Fatalf("earnings %v", out)
	}
	// A bucket whose first credit matured and that is not computed again stops
	// the figures; the others stay.
	for _, tc := range []struct {
		ago   string
		shown bool
	}{{"-2 minutes", true}, {"-6 minutes", false}} {
		if _, err := store.db.Exec(`UPDATE provider_earnings_rollup_buckets SET stale_at_utc = strftime('%Y-%m-%dT%H:%M:%fZ', 'now', ?) WHERE ageing_credits > 0`, tc.ago); err != nil {
			t.Fatal(err)
		}
		if out := earnings(); (out["maturing_credits"] != nil) != tc.shown || (out["held_credits"] != nil) != tc.shown || out["total_credits"] != float64(credits) {
			t.Fatalf("matured %s: %v", tc.ago, out)
		}
	}
	// On hold they are counted apart, and there is no date to name.
	openDispute(t, store, "dp_1", "pi_1")
	drainRollup(t, store)
	if out := earnings(); out["maturing_credits"] != float64(0) || out["held_credits"] != float64(3*credits) || out["maturing_earliest_at_utc"] != nil {
		t.Fatalf("earnings on hold %v", out)
	}
}

// A changed trigger definition reaches a database that has an older one.
func TestChangedTriggersAreReplacedAtStart(t *testing.T) {
	reqStore, store := newRequestAndBillingStores(t)
	if _, err := store.db.Exec(`DROP TRIGGER trg_card_funded_credit_insert;
CREATE TRIGGER trg_card_funded_credit_insert AFTER INSERT ON ledger_request_credits BEGIN SELECT 1; END;`); err != nil {
		t.Fatal(err)
	}
	if err := store.migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	cardDeposit(t, store, "card", "pi_1", 1_000_000)
	fleetWork(t, reqStore, store, "card", "r1", "c-1", "provider-a", time.Hour)
	if got := scalar(t, store.db, `SELECT COUNT(*) FROM card_funded_request_credits`); got != 1 {
		t.Fatal("the older trigger stayed")
	}
}

// Two writers, a void and a settlement run, leave every credit in one row.
func TestVoidDuringSettlementKeepsCreditsInOnePayout(t *testing.T) {
	_, store := newRequestAndBillingStores(t)
	insertCreditWithOperator(t, store.db, "a", "provider-a", time.Now().Add(-time.Hour), 100)
	settleWindow(t, store, maturityConfig(0, 0), 1)
	id := scalar(t, store.db, `SELECT id FROM ledger_payout_ready`)
	done := make(chan error, 1)
	go func() {
		conn, err := store.db.Conn(context.Background())
		if err == nil {
			defer conn.Close()
			if err = sqliteutil.BeginImmediate(context.Background(), conn); err == nil {
				if _, err = store.VoidPayoutReadyTx(context.Background(), conn, id, nil); err == nil {
					err = sqliteutil.Commit(context.Background(), conn)
				}
			}
		}
		done <- err
	}()
	settleWindow(t, store, maturityConfig(0, 0), 2)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	settleWindow(t, store, maturityConfig(0, 0), 3)
	if got := scalar(t, store.db, `SELECT SUM(provider_credits) FROM ledger_payout_ready WHERE status = 'ready'`); got != 100 {
		t.Fatalf("ready credits %d, want 100", got)
	}
}
