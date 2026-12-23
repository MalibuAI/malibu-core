package billing

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func decision(t *testing.T, store *Store, account, action, key string, held int64) CardReviewInput {
	t.Helper()
	return CardReviewInput{AccountID: account, Action: action, ProviderCredits: held, HoldVersion: holdVersion(t, store, account), Reason: "reviewed", Actor: "op", IdempotencyKey: key}
}

// SPEC-005 §7.9: a release covers the reasons of its time. A later one holds
// what is still unpaid again, and it can then be voided.
func TestReleaseCoversOnlyTheReasonsOfItsTime(t *testing.T) {
	reqStore, store := newRequestAndBillingStores(t)
	ctx := context.Background()
	cfg := maturityConfig(0, cardHoldHours)
	if err := store.ApplySettlementMaturity(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	cardDeposit(t, store, "card", "pi_1", 1_000_000)
	_, credits := fleetWork(t, reqStore, store, "card", "r1", "c-1", "provider-a", time.Hour)
	openDispute(t, store, "dp_1", "pi_1")

	read := decision(t, store, "card", CardCreditsRelease, "k1", credits)
	openDispute(t, store, "dp_2", "pi_1")
	if _, err := store.DecideCardFunding(ctx, read, allowanceTestNow); !errors.Is(err, ErrCardReviewHoldChanged) {
		t.Fatalf("a dispute that opened after the read: %v", err)
	}
	read = decision(t, store, "card", CardCreditsRelease, "k1", credits)
	if _, err := store.DecideCardFunding(ctx, read, allowanceTestNow); err != nil {
		t.Fatal(err)
	}
	if got := waiting(t, store, "provider-a"); got.held != 0 || got.ageing != credits {
		t.Fatalf("after the release %+v", got)
	}
	if e, err := cardHoldExposure(ctx, store.db, "card"); err != nil || e.Any() {
		t.Fatalf("exposure after the release %+v err %v", e, err)
	}

	openDispute(t, store, "dp_3", "pi_1")
	if got := waiting(t, store, "provider-a"); got.held != credits || got.ageing != 0 {
		t.Fatalf("after a later dispute %+v", got)
	}
	pages, err := store.DueCardHoldStarts(ctx)
	if err != nil || len(pages) != 1 || pages[0].Exposure.UnsettledProviderCredits != credits || strings.Join(pages[0].DisputeIDs, ",") != "dp_1,dp_2,dp_3" {
		t.Fatalf("pages %+v err %v", pages, err)
	}
	// Without the later one the earlier release stands again.
	closeDispute(t, store, "dp_3", "won")
	if got := waiting(t, store, "provider-a"); got.held != 0 {
		t.Fatalf("after it was won %+v", got)
	}

	// A clawback that grows is a new reason too.
	owe := func(credits int64) {
		t.Helper()
		if _, err := store.db.Exec(`UPDATE prepaid_stripe_customers SET clawback_owed_credits = ? WHERE account_id = 'card'`, credits); err != nil {
			t.Fatal(err)
		}
	}
	owe(0)
	owe(5)
	if _, err := store.DecideCardFunding(ctx, decision(t, store, "card", CardCreditsRelease, "k2", credits), allowanceTestNow); err != nil {
		t.Fatal(err)
	}
	owe(4)
	if got := waiting(t, store, "provider-a"); got.held != 0 {
		t.Fatal("a smaller clawback holds again")
	}
	owe(6)
	if got := waiting(t, store, "provider-a"); got.held != credits {
		t.Fatal("a larger clawback does not hold")
	}

	for _, id := range []string{"dp_1", "dp_2"} {
		closeDispute(t, store, id, "lost")
	}
	void, err := store.DecideCardFunding(ctx, decision(t, store, "card", CardCreditsVoid, "k3", credits), allowanceTestNow)
	if err != nil || void.ProviderCredits != credits {
		t.Fatalf("void of a released credit %+v err %v", void, err)
	}
	ageCredit(t, store, "c-1", cardPeriod+time.Hour)
	settleWindow(t, store, cfg, 1)
	if got := scalar(t, store.db, `SELECT COUNT(*) FROM ledger_payout_ready`); got != 0 {
		t.Fatal("a voided credit settled")
	}
}

// A partial decision covers the oldest held credits within its limit.
func TestPartialCardDecision(t *testing.T) {
	for _, tc := range []struct {
		action string
		want   []string
	}{
		{CardCreditsVoid, []string{"", "voided", "voided"}},
		{CardCreditsRelease, []string{"released", "released", ""}},
	} {
		t.Run(tc.action, func(t *testing.T) {
			reqStore, store := newRequestAndBillingStores(t)
			ctx := context.Background()
			cardDeposit(t, store, "card", "pi_1", 1_000_000)
			var ids []int64
			var credits int64
			for _, r := range []string{"1", "2", "3"} {
				id, c := fleetWork(t, reqStore, store, "card", "r"+r, "c-"+r, "provider-a", time.Hour)
				ids, credits = append(ids, id), c
			}
			openDispute(t, store, "dp_1", "pi_1")
			closeDispute(t, store, "dp_1", "lost")
			in := decision(t, store, "card", tc.action, "k1", 3*credits)
			small := credits - 1
			in.LimitCredits = &small
			if _, err := store.DecideCardFunding(ctx, in, allowanceTestNow); !errors.Is(err, ErrCardReviewLimitTooSmall) {
				t.Fatalf("limit below one credit: %v", err)
			}
			limit := 3*credits - 1
			in.LimitCredits = &limit
			out, err := store.DecideCardFunding(ctx, in, allowanceTestNow)
			if err != nil || out.CreditCount != 2 || out.ProviderCredits != 2*credits || out.HeldProviderCredits != 3*credits || *out.LimitProviderCredits != limit {
				t.Fatalf("partial %s %+v err %v", tc.action, out, err)
			}
			if again, err := store.DecideCardFunding(ctx, in, allowanceTestNow); err != nil || again.ID != out.ID {
				t.Fatalf("repeat %+v err %v", again, err)
			}
			for i, want := range tc.want {
				if got := scalarText(t, store.db, `SELECT resolution FROM card_funded_request_credits WHERE request_credit_id = ?`, ids[i]); got != want {
					t.Fatalf("credit %d is %q, want %q", i, got, want)
				}
			}
			if got := waiting(t, store, "provider-a"); got.held != credits {
				t.Fatalf("the rest %+v", got)
			}
		})
	}
}

// Decisions and what they decided cannot be changed without each other.
func TestCardDecisionsAreBoundToTheirRecord(t *testing.T) {
	reqStore, store := newRequestAndBillingStores(t)
	ctx := context.Background()
	creditCard(t, store, testTopUp{pi: "pi_1", account: "card", fingerprint: "fpShared1", credits: 20_000_000}, allowanceTestNow)
	_, credits := fleetWork(t, reqStore, store, "card", "r1", "c-1", "provider-a", time.Hour)
	openDispute(t, store, "dp_1", "pi_1")
	if _, err := store.DecideCardFunding(ctx, decision(t, store, "card", CardCreditsRelease, "k1", credits), allowanceTestNow); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ReleaseDisputedCard(ctx, CardReviewInput{AccountID: "card", CardFingerprint: "fpShared1", DisputeIDs: []string{"dp_1"}, Reason: "x", Actor: "op", IdempotencyKey: "k2"}, allowanceTestNow); err != nil {
		t.Fatal(err)
	}
	// A repeat names the same disputes, in any order; others make it a new request.
	for _, tc := range []struct {
		disputes []string
		want     error
	}{{[]string{"dp_1"}, nil}, {[]string{"dp_2"}, ErrPlanIdempotencyConflict}, {nil, ErrPlanIdempotencyConflict}} {
		if _, err := store.ReleaseDisputedCard(ctx, CardReviewInput{AccountID: "card", CardFingerprint: "fpShared1", DisputeIDs: tc.disputes, Reason: "x", Actor: "op", IdempotencyKey: "k2"}, allowanceTestNow); !errors.Is(err, tc.want) {
			t.Fatalf("repeat with %v: %v, want %v", tc.disputes, err, tc.want)
		}
	}
	for _, stmt := range []string{
		`UPDATE card_funded_request_credits SET resolution = 'voided'`,
		`UPDATE card_funded_request_credits SET resolution = 'voided', decision_id = 2`,
		`UPDATE card_funded_request_credits SET covered_reason_id = 99`,
		`INSERT INTO card_funded_request_credits (request_credit_id, buyer_account_id, resolution, created_at_utc) VALUES (999, 'card', 'released', 'x')`,
		`INSERT INTO card_dispute_releases VALUES ('card', 'fpShared1', 'dp_9', 1)`,
		`UPDATE card_dispute_releases SET dispute_id = 'dp_9'`,
		`DELETE FROM card_dispute_releases`,
		`DELETE FROM card_hold_reasons`,
	} {
		if _, err := store.db.Exec(stmt); err == nil {
			t.Fatalf("allowed: %s", stmt)
		}
	}
}

// A start finds holds that began under an older binary. They page when they
// leave credits unpaid, and a dispute that is lost later pages as such.
func TestHoldsFoundAtStart(t *testing.T) {
	_, store := newRequestAndBillingStores(t)
	ctx := context.Background()
	for _, account := range []string{"open", "lost"} {
		cardDeposit(t, store, account, "pi_"+account, 1_000_000)
		openDispute(t, store, "dp_"+account, "pi_"+account)
	}
	closeDispute(t, store, "dp_lost", "lost")
	for _, stmt := range []string{`DROP TRIGGER trg_chr_no_delete`, `DELETE FROM card_hold_reasons`, `DELETE FROM card_funded_account_holds`} {
		if _, err := store.db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if !accountHeld(t, store, "open") || !accountHeld(t, store, "lost") {
		t.Fatal("holds were not found")
	}
	starts, err := store.DueCardHoldStarts(ctx)
	if err != nil || len(starts) != 0 {
		t.Fatalf("starts %+v err %v", starts, err)
	}
	closeDispute(t, store, "dp_open", "lost")
	lost, err := store.DueLostCardDisputes(ctx)
	if err != nil || len(lost) != 1 || strings.Join(lost[0].DisputeIDs, ",") != "dp_open" {
		t.Fatalf("lost %+v err %v", lost, err)
	}
}

// Credits mature at whole minutes, so a read is repeated only when it spans
// one in which a credit of the provider matured.
func TestMaturityRaceCheck(t *testing.T) {
	_, store := newRequestAndBillingStores(t)
	ctx := context.Background()
	if err := store.ApplySettlementMaturity(ctx, maturityConfig(1, 0)); err != nil {
		t.Fatal(err)
	}
	// Three credits a second, each at the end of its period.
	now := time.Now().UTC()
	for i := 0; i < 540; i++ {
		insertCreditWithOperator(t, store.db, "r"+strings.Repeat("x", i), "provider-a", now.Add(-time.Hour-90*time.Second+time.Duration(i)*time.Second/3), 1)
	}
	matured := func(cutoff time.Time) bool {
		t.Helper()
		got, err := providerMaturedSince(ctx, store.db, "provider-a", cutoff.UTC().Format("2006-01-02T15:04:05.000Z"))
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	if !matured(time.Now().Add(-time.Minute)) {
		t.Fatal("a credit that matured since a minute ago was missed")
	}
	for start := time.Now(); ; start = time.Now() {
		if got := matured(start); !got {
			break
		} else if time.Now().Truncate(time.Minute).Equal(start.Truncate(time.Minute)) {
			t.Fatal("a read inside one minute counts as disturbed")
		}
	}
	// Steady work does not send reads to the view.
	drainRollup(t, store)
	for i := 0; i < 20; i++ {
		if _, ok, err := store.providerEarningsFromRollup(ctx, "provider-a", earningsWindows{}); err != nil || !ok {
			t.Fatalf("read %d ok=%v err=%v", i, ok, err)
		}
	}
}

// A reorg compensation has no source credits; a void would drop its amount.
func TestCompensationRowIsNotVoided(t *testing.T) {
	_, store := newRequestAndBillingStores(t)
	insertCreditWithOperator(t, store.db, "a", "provider-a", time.Now().Add(-time.Hour), 100)
	settleWindow(t, store, maturityConfig(0, 0), 1)
	if _, err := store.db.Exec(`INSERT INTO ledger_payout_ready (provider_id, cadence_days, min_payout_credits, window_start_utc, window_end_utc, gross_credits, provider_credits, operator_credits, source_credit_count, status, idempotency_key, created_at_utc)
SELECT provider_id, cadence_days, min_payout_credits, window_start_utc, window_end_utc || 'x', gross_credits, provider_credits, operator_credits, source_credit_count, status, 'reorg_compensation:1:2', created_at_utc FROM ledger_payout_ready`); err != nil {
		t.Fatal(err)
	}
	id := scalar(t, store.db, `SELECT MAX(id) FROM ledger_payout_ready`)
	if _, err := voidPayout(t, store, id); !errors.Is(err, ErrPayoutIsCompensation) {
		t.Fatalf("void: %v", err)
	}
}
