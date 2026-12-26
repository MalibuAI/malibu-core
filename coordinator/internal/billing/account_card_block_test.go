package billing

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/config"
)

func TestCardBlockKeepsSpendingAndHistory(t *testing.T) {
	store := newTestStripeBillingStore(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	seedPrepaidAccount(t, store, "acct_c", 10_000_000)

	if _, err := store.BlockAccountCards(ctx, "acct_c", " ", now); !errors.Is(err, ErrPrepaidInvalid) {
		t.Fatalf("a note is required: %v", err)
	}
	if changed, err := store.BlockAccountCards(ctx, "acct_c", "crypto only", now); err != nil || !changed {
		t.Fatalf("block: %v %v", changed, err)
	}
	if changed, err := store.BlockAccountCards(ctx, "acct_c", "again", now); err != nil || changed {
		t.Fatalf("repeat block must be a no-op: %v %v", changed, err)
	}
	if err := store.CardPaymentsAllowed(ctx, "acct_c"); !errors.Is(err, ErrStripeCardsDisabled) {
		t.Fatalf("blocked account: %v", err)
	}
	if err := store.CardPaymentsAllowed(ctx, "acct_other"); err != nil {
		t.Fatalf("other account: %v", err)
	}
	// The balance is untouched and still spendable.
	bal, err := store.PrepaidBalanceFor(ctx, "acct_c")
	if err != nil || bal.StripeBlocked() || bal.Available() != 10_000_000 {
		t.Fatalf("blocked balance %+v err=%v", bal, err)
	}
	admitPrepaidOneToOne(t, store, "acct_c", "during", "", 1_000_000)

	// A freeze is the stronger state and is reported first.
	if _, err := store.FreezeAccount(ctx, "acct_c", "review", now); err != nil {
		t.Fatal(err)
	}
	if err := store.CardPaymentsAllowed(ctx, "acct_c"); !errors.Is(err, ErrStripeAccountFrozen) {
		t.Fatalf("frozen and blocked: %v", err)
	}
	// Releasing the freeze keeps the card block.
	if _, err := store.UnfreezeAccount(ctx, "acct_c", "ok", 0, now); err != nil {
		t.Fatal(err)
	}
	if err := store.CardPaymentsAllowed(ctx, "acct_c"); !errors.Is(err, ErrStripeCardsDisabled) {
		t.Fatalf("unfreeze cleared the card block: %v", err)
	}

	if changed, err := store.UnblockAccountCards(ctx, "acct_c", "agreed", now.Add(time.Hour)); err != nil || !changed {
		t.Fatalf("unblock: %v %v", changed, err)
	}
	if changed, err := store.UnblockAccountCards(ctx, "acct_c", "agreed", now); err != nil || changed {
		t.Fatalf("repeat unblock: %v %v", changed, err)
	}
	if err := store.CardPaymentsAllowed(ctx, "acct_c"); err != nil {
		t.Fatalf("after unblock: %v", err)
	}
	if _, err := store.BlockAccountCards(ctx, "acct_c", "second", now); err != nil {
		t.Fatal(err)
	}
	st, err := store.AccountCardBlockStatusFor(ctx, "acct_c")
	if err != nil || !st.CardsBlocked || st.UnspentPaidCredits != 9_000_000 || st.LiveCardSubscription || len(st.Blocks) != 2 ||
		st.Blocks[0].Note != "second" || st.Blocks[1].ReleaseNote != "agreed" || st.Blocks[1].ReleasedAtUTC == "" {
		t.Fatalf("status %+v %v", st, err)
	}
	for _, q := range []string{
		`DELETE FROM account_card_blocks`,
		`UPDATE account_card_blocks SET note = 'x'`,
		`UPDATE account_card_blocks SET released_at_utc = '' WHERE released_at_utc <> ''`,
		`UPDATE account_card_blocks SET release_note = 'x' WHERE released_at_utc <> ''`,
	} {
		if _, err := store.db.Exec(q); err == nil {
			t.Fatalf("block history must not be editable: %s", q)
		}
	}
}

func TestCardBlockStopsAutoRechargeAndUnlimitedCheckout(t *testing.T) {
	store := newTestStripeBillingStore(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	cfg := config.DefaultUnlimitedPlanConfig()
	cfg.SalesEnabled, cfg.RevocationEnabled = true, true
	store.SetUnlimitedPlanConfig(cfg)
	freezeDeposit(t, store, "acct_ar", "cus_ar", "pi_ar", 1_000_000, now)
	limits := AutoRechargeLimits{MinTopUpCredits: 9_000_000, MaxTopUpCredits: 500_000_000, MaxMonthlyCapCredit: 10_000_000_000}
	on, monthly := true, int64(200_000_000)
	patch := AutoRechargePatch{Enabled: &on, MonthlyCapCredits: &monthly}
	if _, err := store.PatchAutoRechargeSettings(ctx, "acct_ar", patch, limits, now); err != nil {
		t.Fatal(err)
	}
	for _, a := range []string{"acct_ar", "acct_nocus"} {
		if _, err := store.BlockAccountCards(ctx, a, "crypto only", now); err != nil {
			t.Fatal(err)
		}
		if _, err := store.UnlimitedCheckoutPrecheck(ctx, a, "monthly", 1, now); !errors.Is(err, ErrStripeCardsDisabled) {
			t.Fatalf("%s unlimited checkout: %v", a, err)
		}
	}
	if got, err := store.ClaimDueAutoRecharges(ctx, now, 10, time.Minute, CardTopUpLimits{}); err != nil || len(got) != 0 {
		t.Fatalf("claimed a blocked account: %+v %v", got, err)
	}
	if _, err := store.PatchAutoRechargeSettings(ctx, "acct_ar", patch, limits, now); !errors.Is(err, ErrStripeCardsDisabled) {
		t.Fatalf("enable while blocked: %v", err)
	}
	off := false
	if st, err := store.PatchAutoRechargeSettings(ctx, "acct_ar", AutoRechargePatch{Enabled: &off}, limits, now); err != nil || st.Enabled || !st.CardsBlocked {
		t.Fatalf("a blocked account may still turn auto-recharge off: %+v %v", st, err)
	}
	if _, err := store.UnblockAccountCards(ctx, "acct_ar", "ok", now); err != nil {
		t.Fatal(err)
	}
	if _, err := store.PatchAutoRechargeSettings(ctx, "acct_ar", patch, limits, now); err != nil {
		t.Fatal(err)
	}
	if got, err := store.ClaimDueAutoRecharges(ctx, now, 10, time.Minute, CardTopUpLimits{}); err != nil || len(got) != 1 {
		t.Fatalf("claim after unblock: %+v %v", got, err)
	} else {
		// Atomic last-check gate: blocking, freezing, disputing, or owing a
		// clawback after ClaimDueAutoRecharges stops MarkAutoRechargeSent.
		attempt := got[0].AttemptID
		if _, err := store.BlockAccountCards(ctx, "acct_ar", "race", now); err != nil {
			t.Fatal(err)
		}
		if sent, err := store.MarkAutoRechargeSent(ctx, "acct_ar", attempt, now); err != nil || sent {
			t.Fatalf("MarkAutoRechargeSent while card-blocked: sent=%v err=%v", sent, err)
		}
		if _, err := store.UnblockAccountCards(ctx, "acct_ar", "ok", now); err != nil {
			t.Fatal(err)
		}
		if _, err := store.FreezeAccount(ctx, "acct_ar", "race", now); err != nil {
			t.Fatal(err)
		}
		if sent, err := store.MarkAutoRechargeSent(ctx, "acct_ar", attempt, now); err != nil || sent {
			t.Fatalf("MarkAutoRechargeSent while frozen: sent=%v err=%v", sent, err)
		}
		if _, err := store.UnfreezeAccount(ctx, "acct_ar", "ok", 0, now); err != nil {
			t.Fatal(err)
		}
		if _, err := store.db.Exec(`UPDATE prepaid_stripe_customers SET dispute_frozen = 1 WHERE account_id = 'acct_ar'`); err != nil {
			t.Fatal(err)
		}
		if sent, err := store.MarkAutoRechargeSent(ctx, "acct_ar", attempt, now); err != nil || sent {
			t.Fatalf("MarkAutoRechargeSent while dispute-frozen: sent=%v err=%v", sent, err)
		}
		if _, err := store.db.Exec(`UPDATE prepaid_stripe_customers SET dispute_frozen = 0, clawback_owed_credits = 1 WHERE account_id = 'acct_ar'`); err != nil {
			t.Fatal(err)
		}
		if sent, err := store.MarkAutoRechargeSent(ctx, "acct_ar", attempt, now); err != nil || sent {
			t.Fatalf("MarkAutoRechargeSent with clawback owed: sent=%v err=%v", sent, err)
		}
		if _, err := store.db.Exec(`UPDATE prepaid_stripe_customers SET clawback_owed_credits = 0 WHERE account_id = 'acct_ar'`); err != nil {
			t.Fatal(err)
		}
		if sent, err := store.MarkAutoRechargeSent(ctx, "acct_ar", attempt, now); err != nil || !sent {
			t.Fatalf("MarkAutoRechargeSent after clearing gates: sent=%v err=%v", sent, err)
		}
		if _, err := store.CloseAccount(ctx, "acct_ar", now); err != nil {
			t.Fatal(err)
		}
		if _, err := store.db.Exec(`UPDATE prepaid_stripe_auto_recharge SET enabled = 1 WHERE account_id = 'acct_ar'`); err != nil {
			t.Fatal(err)
		}
		if sent, err := store.MarkAutoRechargeSent(ctx, "acct_ar", attempt, now); err != nil || sent {
			t.Fatalf("MarkAutoRechargeSent after the closure: sent=%v err=%v", sent, err)
		}
	}
}

func TestCardBlockStatusWarnsOperator(t *testing.T) {
	store := newTestStripeBillingStore(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	if st, err := store.AccountCardBlockStatusFor(ctx, "acct_typo"); err != nil || st.AccountKnown {
		t.Fatalf("unknown account %+v %v", st, err)
	}
	if _, err := store.BindStripeCustomer(ctx, "acct_o", "cus_o", now); err != nil {
		t.Fatal(err)
	}
	if st, err := store.AccountCardBlockStatusFor(ctx, "acct_o"); err != nil || !st.AccountKnown || st.SpendBlocked {
		t.Fatalf("customer without a balance %+v %v", st, err)
	}
	if _, err := store.CreditStripeDeposit(ctx, StripeDepositInput{
		EventID: "evt_o", EventType: "payment_intent.succeeded", PaymentIntentID: "pi_o",
		AccountID: "acct_o", StripeCustomerID: "cus_o", AmountCredits: 20_000_000,
	}, now); err != nil {
		t.Fatal(err)
	}
	admitPrepaidOneToOne(t, store, "acct_o", "used", "", 5_000_000)
	if _, err := store.ApplyStripeRefund(ctx, "evt_ro", "pi_o", 20_000_000, now); err != nil {
		t.Fatal(err)
	}
	if _, err := store.BlockAccountCards(ctx, "acct_o", "crypto only", now); err != nil {
		t.Fatal(err)
	}
	// Crypto does not pay off a clawback, so the operator has to see it.
	if st, err := store.AccountCardBlockStatusFor(ctx, "acct_o"); err != nil || !st.SpendBlocked || st.ClawbackOwedCredits != 5_000_000 {
		t.Fatalf("clawback %+v %v", st, err)
	}
}
