package billing

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"
)

type apoVerifier struct {
	amount int64
	to     string
	err    error
}

func (v apoVerifier) CurrentBlockNumber(context.Context) (uint64, error) { return 1, nil }

func (v apoVerifier) VerifyBaseUSDCTransfer(_ context.Context, _, _, to string, credits int64, _ uint64) (bool, error) {
	return v.err == nil && to == v.to && credits == v.amount, v.err
}

func (v apoVerifier) VerifyBaseTxInvalidated(context.Context, string, string, int64, string, uint64) (bool, error) {
	return false, nil
}

const (
	apoWallet = "0x1111111111111111111111111111111111111111"
	apoFrom   = "0x2222222222222222222222222222222222222222"
	apoTx     = "0xaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	apoTx2    = "0xbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

func apoBind(t *testing.T, s *Store, acct, wallet string) {
	t.Helper()
	mx(t, s, `INSERT INTO account_payout_wallets (account_id, wallet_address, nonce, sig_hex, digest_hex, bound_at_utc) VALUES (?, ?, 'n', 's', 'd', 'x')`, acct, wallet)
}

// apoEarn gives an account available commission on a card spend.
func apoEarn(t *testing.T, s *Store, acct string, credits int64, at time.Time) {
	t.Helper()
	mx(t, s, `INSERT INTO affiliate_commission_ledger (kind, referrer_account_id, referred_account_id, spend_credits, rate_bps, commission_credits, status, accrued_at_utc, mature_at_utc)
VALUES ('card_usage', ?, 'buyer', ?, 500, ?, 'available', ?, ?)`, acct, credits*20, credits, at.Format(unlimTSFmt), at.Format(unlimTSFmt))
}

func apoReason(t *testing.T, s *Store, acct string, at time.Time) string {
	t.Helper()
	l, err := s.ListAffiliatePayouts(context.Background(), at)
	ok(t, err)
	for _, c := range l.Due {
		if c.AccountID == acct {
			return "due"
		}
	}
	for _, c := range l.Waiting {
		if c.AccountID == acct {
			return c.Reason
		}
	}
	return "below"
}

func TestAffiliatePayoutLifecycle(t *testing.T) {
	s, ctx, _ := auSetup(t)
	// Mid-month, so the days below stay inside it.
	now := time.Date(2027, 3, 10, 12, 0, 0, 0, time.UTC)
	cfg := s.AffiliateConfig()
	cfg.MinPayoutCredits = 50_000_000
	s.SetAffiliateConfig(cfg)

	apoEarn(t, s, "a", 49_999_999, now)
	if r := apoReason(t, s, "a", now); r != "below" {
		t.Fatal(r)
	}
	apoEarn(t, s, "a", 5_002, now) // 50.005001 in all
	if r := apoReason(t, s, "a", now); r != "no_wallet" {
		t.Fatal(r)
	}
	ok(t, e2(s.PrepareAffiliatePayout(ctx, "a", "operator", now)), ErrAffiliatePayoutNotDue)
	apoBind(t, s, "a", apoWallet)
	if r := apoReason(t, s, "a", now); r != "due" {
		t.Fatal(r)
	}
	ok(t, e2(s.PrepareAffiliatePayout(ctx, "a", "", now)), ErrAffiliatePayoutInvalid)
	p, err := s.PrepareAffiliatePayout(ctx, "a", "operator", now)
	ok(t, err)
	if p.AmountCredits != 50_000_000 || p.AmountUSDC != "50.00" || p.WalletAddress != apoWallet || p.Month != "2027-03" {
		t.Fatalf("%+v", p)
	}

	// The money set aside cannot be converted to credit or prepared again.
	ok(t, e2(s.ConvertAffiliateToCredit(ctx, "a", 1_000_000, now)), ErrAffiliateInsufficientFunds)
	apoEarn(t, s, "a", 60_000_000, now)
	if r := apoReason(t, s, "a", now); r != "open_payout" {
		t.Fatal(r)
	}
	ok(t, e2(s.PrepareAffiliatePayout(ctx, "a", "operator", now)), ErrAffiliatePayoutNotDue)

	good := apoVerifier{amount: 50_000_000, to: apoWallet}
	paid := func(id, tx string, v BaseTransferVerifier) error {
		return e2(s.MarkAffiliatePayoutPaid(ctx, id, tx, apoFrom, "operator", v, now))
	}
	ok(t, paid(p.ID, "0x12", good), ErrAffiliatePayoutInvalid)
	ok(t, paid("apo_none", apoTx, good), ErrAffiliatePayoutNotFound)
	ok(t, paid(p.ID, apoTx, nil), ErrAffiliatePayoutUnavailable)
	if err := paid(p.ID, apoTx, apoVerifier{err: errors.New("rpc")}); !errors.Is(err, ErrAffiliatePayoutUnavailable) {
		t.Fatal(err)
	}
	ok(t, paid(p.ID, apoTx, apoVerifier{amount: 49_000_000, to: apoWallet}), ErrAffiliatePayoutTxMismatch)
	ok(t, paid(p.ID, apoTx, good))
	ok(t, paid(p.ID, apoTx, good)) // repeating it changes nothing
	ok(t, paid(p.ID, apoTx2, good), ErrAffiliatePayoutClosed)
	ok(t, e2(s.CancelAffiliatePayout(ctx, p.ID, "operator", "oops", now)), ErrAffiliatePayoutClosed)

	d, err := s.GetAffiliateDashboard(ctx, "a", 0, 10, now)
	ok(t, err)
	if d.WithdrawnCredits != 50_000_000 || d.PreparedPayoutCredits != 0 || d.AvailableCredits != 60_005_001 ||
		d.LifetimeEarnedCredits != 110_005_001 || d.MinWithdrawalCredits != 50_000_000 || len(d.Payouts) != 1 || d.Payouts[0].ClosedBy != "" {
		t.Fatalf("%+v", d)
	}

	// One payout a month; the next month pays the rest, with its own transfer.
	if r := apoReason(t, s, "a", now.AddDate(0, 0, 20)); r != "paid_this_month" {
		t.Fatal(r)
	}
	now = now.AddDate(0, 1, 0)
	p, err = s.PrepareAffiliatePayout(ctx, "a", "operator", now)
	ok(t, err)
	good.amount = p.AmountCredits
	ok(t, paid(p.ID, apoTx, good), ErrAffiliatePayoutTxUsed)
	ok(t, paid(p.ID, apoTx2, good))
}

func TestAffiliatePayoutCancelReturnsMoney(t *testing.T) {
	s, ctx, now := auSetup(t)
	apoBind(t, s, "a", apoWallet)
	apoEarn(t, s, "a", 80_000_000, now)
	p, err := s.PrepareAffiliatePayout(ctx, "a", "operator", now)
	ok(t, err)
	// $10 of the commission turns out to be on a returned payment.
	mx(t, s, `UPDATE affiliate_commission_ledger SET reversed_credits = 10000000, owed_credits = 10000000 WHERE referrer_account_id = 'a'`)
	l, err := s.ListAffiliatePayouts(ctx, now)
	ok(t, err)
	if len(l.Prepared) != 1 || l.Prepared[0].OwedCredits != 10_000_000 {
		t.Fatalf("%+v", l.Prepared)
	}
	ok(t, e2(s.CancelAffiliatePayout(ctx, p.ID, "operator", "", now)), ErrAffiliatePayoutInvalid)
	ok(t, e2(s.CancelAffiliatePayout(ctx, p.ID, "operator", "not sent", now)))
	ok(t, e2(s.CancelAffiliatePayout(ctx, p.ID, "operator", "not sent", now))) // only once
	d, err := s.GetAffiliateDashboard(ctx, "a", 0, 10, now)
	ok(t, err)
	if d.AvailableCredits != 70_000_000 || d.LifetimeEarnedCredits != 70_000_000 || d.WithdrawnCredits != 0 || len(d.Payouts) != 0 || len(d.CommissionLedger) != 1 {
		t.Fatalf("%+v", d)
	}
	sum, err := s.GetAccountPayoutSummary(ctx, "a", 0, nil, nil, now)
	ok(t, err)
	if sum.AffiliateAvailableCredits != 70_000_000 || sum.MinWithdrawalCredits != 50_000_000 {
		t.Fatalf("%+v", sum)
	}
	// It can be prepared again in the same month, for the smaller amount.
	p, err = s.PrepareAffiliatePayout(ctx, "a", "operator", now)
	ok(t, err)
	if p.AmountCredits != 70_000_000 {
		t.Fatal(p.AmountCredits)
	}
}

func TestAffiliatePayoutBlockedCases(t *testing.T) {
	s, ctx, now := auSetup(t)
	for i, a := range []string{"frozen", "owes", "closing"} {
		apoBind(t, s, a, apoWallet[:41]+string(rune('5'+i)))
		apoEarn(t, s, a, 60_000_000, now)
	}
	ok(t, e2(s.FreezeAccount(ctx, "frozen", "check", now)))
	if r := apoReason(t, s, "frozen", now); r != "under_review" {
		t.Fatal(r)
	}
	ok(t, e2(s.PrepareAffiliatePayout(ctx, "frozen", "operator", now)), ErrAffiliatePayoutNotDue)

	// Debt comes off before the minimum is checked.
	mx(t, s, `INSERT INTO affiliate_commission_ledger (kind, referrer_account_id, referred_account_id, spend_credits, rate_bps, commission_credits, settled_credits, reversed_credits, owed_credits, status, accrued_at_utc, mature_at_utc)
VALUES ('card_usage', 'owes', 'buyer', 1, 500, 20000000, 20000000, 20000000, 20000000, 'converted', 'x', 'x')`)
	if r := apoReason(t, s, "owes", now); r != "below" {
		t.Fatal(r)
	}
	ok(t, e2(s.PrepareAffiliatePayout(ctx, "owes", "operator", now)), ErrAffiliatePayoutNotDue)

	// A payout on its way keeps the account from being closed.
	ok(t, e2(s.PrepareAffiliatePayout(ctx, "closing", "operator", now)))
	ok(t, s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		unpaid, _, _, err := accountClosureBlockersTx(ctx, conn, "closing", now)
		if unpaid != 60_000_000 {
			t.Errorf("unpaid %d", unpaid)
		}
		return err
	}))

	// Nothing can be prepared before the program starts.
	cfg := s.AffiliateConfig()
	cfg.NewTermsSinceUTC = now.Add(time.Hour).Format(time.RFC3339)
	s.SetAffiliateConfig(cfg)
	ok(t, e2(s.PrepareAffiliatePayout(ctx, "owes", "operator", now)), ErrAffiliateDisabled)
}
