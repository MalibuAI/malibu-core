package billing

import (
	"errors"
	"testing"
	"time"
)

func walletDeposit(pi, account string, credits int64, seats int) StripeDepositInput {
	return StripeDepositInput{EventID: "evt_" + pi, EventType: "checkout.session.completed", PaymentIntentID: pi, AccountID: account, StripeCustomerID: "cus_" + account, Source: "checkout", AmountCredits: credits, UnlimitedSeats: seats}
}

func walletSales(s *Store) {
	cfg := s.unlimitedPlanConfig()
	cfg.WalletEnabled, cfg.RevocationEnabled = true, true
	s.SetUnlimitedPlanConfig(cfg)
}

// A failed purchase of the period undoes the credit too, so that Stripe's next
// delivery does both.
func TestWalletPeriodCreditAndPurchaseAreOneTransaction(t *testing.T) {
	s, ctx, now := uSetup(t)
	walletSales(s)
	_, err := s.db.Exec(`CREATE TRIGGER fail_fee BEFORE INSERT ON plan_fee_charges BEGIN SELECT RAISE(ABORT, 'disk trouble'); END`)
	ok(t, err)
	in := walletDeposit("pi_1", "acct_t", UnlimitedPriceCredits, 1)
	if _, err := s.CreditStripeDeposit(ctx, in, now); err == nil {
		t.Fatal("credit succeeded without its period")
	}
	if bal, err := s.PrepaidBalanceFor(ctx, "acct_t"); err != nil || bal.PaidCredits != 0 {
		t.Fatalf("credit kept after failure: %+v err=%v", bal, err)
	}
	_, err = s.db.Exec(`DROP TRIGGER fail_fee`)
	ok(t, err)
	res, err := s.CreditStripeDeposit(ctx, in, now)
	ok(t, err)
	st, err := s.GetUnlimitedStatus(ctx, "acct_t", now)
	ok(t, err)
	if res.AlreadyProcessed || res.UnlimitedRefusal != nil || !st.Active {
		t.Fatalf("retry: %+v active=%v", res, st.Active)
	}
}

func TestWalletPeriodQuoteCountsWhatTheAccountOwes(t *testing.T) {
	s, ctx, now := uSetup(t)
	walletSales(s)
	_, err := s.CreditStripeDeposit(ctx, walletDeposit("pi_0", "acct_o", 1_000_000, 0), now)
	ok(t, err)
	_, err = s.db.Exec(`UPDATE prepaid_stripe_customers SET clawback_owed_credits = 5000000 WHERE account_id = 'acct_o'`)
	ok(t, err)
	var short *UnlimitedPaymentShortError
	if _, _, err := s.QuoteUnlimitedPeriod(ctx, "acct_o", 1, now); !errors.As(err, &short) || short.ShortCredits != 4_000_000 {
		t.Fatalf("quote with debt: %v", err)
	}
	// Crypto on the balance does not settle a debt above the price.
	_, err = s.db.Exec(`UPDATE prepaid_stripe_customers SET clawback_owed_credits = 40000000 WHERE account_id = 'acct_o'`)
	ok(t, err)
	_, err = s.db.Exec(`UPDATE prepaid_balances SET paid_credits = paid_credits + 50000000 WHERE account_id = 'acct_o'`)
	ok(t, err)
	if _, _, err := s.QuoteUnlimitedPeriod(ctx, "acct_o", 1, now); !errors.As(err, &short) || short.ShortCredits != 11_000_000 {
		t.Fatalf("quote with a debt above the price: %v", err)
	}
	_, err = s.db.Exec(`UPDATE prepaid_stripe_customers SET clawback_owed_credits = 5000000 WHERE account_id = 'acct_o'`)
	ok(t, err)
	_, err = s.db.Exec(`UPDATE prepaid_balances SET paid_credits = paid_credits - 50000000 WHERE account_id = 'acct_o'`)
	ok(t, err)
	// Such a payment made anyway stays on the balance.
	res, err := s.CreditStripeDeposit(ctx, walletDeposit("pi_1", "acct_o", UnlimitedPriceCredits, 1), now)
	ok(t, err)
	if !errors.Is(res.UnlimitedRefusal, ErrPlanInsufficientDeposit) || res.NetPaidCredits != UnlimitedPriceCredits-5_000_000 {
		t.Fatalf("payment with debt: %+v", res)
	}
	// Settled now: a new payment covers the period.
	if seats, price, err := s.QuoteUnlimitedPeriod(ctx, "acct_o", 1, now); err != nil || seats != 1 || price != UnlimitedPriceCredits {
		t.Fatalf("quote after settling: %d %d %v", seats, price, err)
	}
}

// A buyer cannot take the key of a payment that is still to come.
func TestWalletPeriodKeyIsReserved(t *testing.T) {
	s, ctx, now := uSetup(t)
	_, err := s.CreditStripeDeposit(ctx, walletDeposit("pi_0", "acct_k", UnlimitedPriceCredits, 0), now)
	ok(t, err)
	if _, err := s.SubscribeUnlimitedAgents(ctx, "acct_k", 1, "stripe-period:pi_1", now); !errors.Is(err, ErrPlanInvalidInput) {
		t.Fatalf("reserved key: %v", err)
	}
}

func TestWalletPeriodPaymentEmailEvent(t *testing.T) {
	s, ctx, now := uSetup(t)
	walletSales(s)
	_, err := s.CreditStripeDeposit(ctx, walletDeposit("pi_plan", "acct_p", UnlimitedPriceCredits, 1), now)
	ok(t, err)
	_, err = s.CreditStripeDeposit(ctx, walletDeposit("pi_kept", "acct_p", UnlimitedPriceCredits, 1), now)
	ok(t, err)
	evs, err := s.ListRecentPaymentEvents(ctx, time.Hour, 10, PaymentEventCursor{}, now.Add(5*time.Minute))
	ok(t, err)
	kinds := map[string]RecentPaymentEvent{}
	for _, ev := range evs {
		kinds[ev.EventID] = ev
	}
	plan, kept := kinds["prepaid:stripe:tx:stripe:pi_plan"], kinds["prepaid:stripe:tx:stripe:pi_kept"]
	if len(evs) != 2 || plan.Kind != PaymentEventKindUnlimitedInvoice || plan.Rail != PaymentRailWallet || plan.EventType != "period" || plan.Tier != UnlimitedTier || plan.AmountCredits != UnlimitedPriceCredits {
		t.Fatalf("plan payment: %+v of %+v", plan, evs)
	}
	if kept.Kind != PaymentEventKindPrepaidTopUp {
		t.Fatalf("kept payment: %+v", kept)
	}
}
