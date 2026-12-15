package billing

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/config"
)

const (
	testTr = "0x9999999999999999999999999999999999999999"
	testBW = "0xAb5801a7D398351b8bE11C439e05C5B3259aeC9B"
)

type stubSTV struct {
	verified, invalidated   bool
	err, invalidatedErr     error
	block, lastMinBlock     uint64
	lastNonce, lastAmt      int64
	lastFrom, lastTo, lastC string
	blockCalls              int
}

func (s *stubSTV) CurrentBlockNumber(context.Context) (uint64, error) {
	s.blockCalls++
	if s.err != nil {
		return 0, s.err
	}
	if s.block == 0 {
		return 100, nil
	}
	return s.block, nil
}
func (s *stubSTV) VerifyBaseUSDCTransfer(_ context.Context, _, fr, to string, amt int64, mb uint64) (bool, error) {
	s.lastFrom, s.lastTo, s.lastAmt, s.lastMinBlock = fr, to, amt, mb
	return s.verified, s.err
}
func (s *stubSTV) VerifyBaseTxInvalidated(_ context.Context, _, fr string, n int64, cx string, mb uint64) (bool, error) {
	s.lastFrom, s.lastNonce, s.lastC, s.lastMinBlock = fr, n, cx, mb
	if s.invalidatedErr != nil {
		return false, s.invalidatedErr
	}
	return s.invalidated, s.err
}

func tA(c string) string { return "0x" + strings.Repeat(c, 40) }
func tX(c string) string { return "0x" + strings.Repeat(c, 64) }
func nf(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
func mx(t *testing.T, s *Store, q string, args ...any) {
	t.Helper()
	_, err := s.db.ExecContext(context.Background(), q, args...)
	nf(t, err)
}
func mb(t *testing.T, s *Store, acct, addr string, now time.Time) {
	t.Helper()
	_, err := s.BindSellerPayoutWallet(context.Background(), acct, addr, now)
	nf(t, err)
}
func ms(t *testing.T, s *Store, pid, tx string, now time.Time) SellerPayout {
	t.Helper()
	p, err := s.MarkSellerPayoutSubmitted(context.Background(), pid, tx, 0, now)
	nf(t, err)
	return p
}
func mp(t *testing.T, s *Store, acct string, amt int64, blk uint64, mode string, v BaseTransferVerifier, lim SellerPayoutLimits, now time.Time) SellerPayout {
	t.Helper()
	if v == nil && blk > 0 {
		v = &stubSTV{block: blk}
	}
	p, err := s.RequestSellerPayout(context.Background(), SellerPayoutRequest{SellerAccountID: acct, TreasuryAddress: testTr, AmountCredits: amt, MinBlockNumber: blk, Mode: mode, Verifier: v, Limits: lim, Now: now})
	nf(t, err)
	return p
}
func mp0(t *testing.T, s *Store, acct string, amt int64, blk uint64, mode string, v BaseTransferVerifier, now time.Time) SellerPayout {
	t.Helper()
	return mp(t, s, acct, amt, blk, mode, v, SellerPayoutLimits{}, now)
}
func we(t *testing.T, err, want error) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Fatalf("want %v got %v", want, err)
	}
}
func fundBC(t *testing.T, s *Store, payer, nonce, acct, txHash string, now time.Time) {
	t.Helper()
	ctx := context.Background()
	_, err := s.BeginPrepaidPayment(ctx, PrepaidPayment{Payer: payer, Nonce: nonce, AccountID: acct, PayTo: testTr, AmountCredits: 50_000_000, FromBlock: 10, ValidBefore: now.Add(time.Hour).Unix()}, now)
	nf(t, err)
	nf(t, s.CreditPrepaidPayment(ctx, payer, nonce, txHash, now))
}

// openSL opens a billing store whose open-track holds are zero, so the
// payout mechanics tests below see earnings mature at accrual; the hold
// tests in seller_accounts_test.go use the default policy.
func openSL(t *testing.T, stripe bool) *Store {
	t.Helper()
	var st *Store
	if stripe {
		st = newTestStripeBillingStore(t)
	} else {
		st = openTestBillingStore(t)
	}
	cfg := config.DefaultSellerLedgerConfig()
	cfg.HoldHours = config.SellerLevelValues{}
	_, err := st.SetSellerLedgerConfig(context.Background(), cfg)
	nf(t, err)
	return st
}
func settleH(t *testing.T, s *Store, bAcct, rID, f, oID, sAcct, sAddr string, tok, earned int64, now time.Time) RoutedCharge {
	t.Helper()
	ctx := context.Background()
	h, err := s.AdmitRoutedHold(ctx, RoutedHoldAdmission{AccountID: bAcct, RequestID: rID, Model: "m", NormalizedModel: "m", Funding: f, MaxPromptTokens: tok, MaxOutputTokens: tok, PromptRatePerMtok: 4_000_000, CompletionRateMtok: 6_000_000, GlobalMultiplierPPM: 1_000_000, Now: now})
	nf(t, err)
	cls, err := s.CloseRoutedHold(ctx, RoutedCloseInput{HoldID: h.HoldID, PromptTokens: tok, CompletionTokens: tok, SettleReason: "completed", SupplierOfferID: oID, SellerAccountID: sAcct, SellerPayoutAddress: sAddr, SellerEarnedCredits: earned, Now: now})
	nf(t, err)
	return cls
}
func settleSH(t *testing.T, s *Store, bAcct, rID, oID, sAcct, sAddr string, earned int64, now time.Time) RoutedCharge {
	return settleH(t, s, bAcct, rID, RoutedFundingPrepaid, oID, sAcct, sAddr, 1_000_000, earned, now)
}

func TestSellerLedgerInstantAccrual(t *testing.T) {
	st, ctx, t0 := openSL(t, true), context.Background(), allowanceTestNow
	fundBC(t, st, tA("b")[:41]+"1", "0xn1", "b1", "0xh1", t0)
	cls := settleSH(t, st, "b1", "r1", "o1", "s1", tA("2"), 15_000_000, t0)
	wc := (cls.USDCChargeCredits * maxSellerShareBps) / 10_000
	if cls.SellerEarnedCredits != wc {
		t.Fatalf("clamp=%d", cls.SellerEarnedCredits)
	}
	nf(t, st.withImmediateTx(ctx, func(c *sql.Conn) error {
		return accrueSellerEarningTx(ctx, c, cls.ChargeID, cls.HoldID, "o1", "r1", "s1", wc, t0)
	}))
	si, err := st.GetSellerEarningsSummary(ctx, "s1", 20, t0)
	if err != nil || si.AvailableCredits != wc || si.PendingCredits != 0 || len(si.RecentEarnings) != 1 || !si.RecentEarnings[0].Matured || si.MinPayoutCredits != MinSellerPayoutCredits || si.HoldWindowHours != 0 {
		t.Fatalf("inst: %+v %v", si, err)
	}
	th := t0.Add(24 * time.Hour)
	mx(t, st, `INSERT INTO seller_earnings (charge_id,hold_id,offer_id,request_id,seller_account_id,amount_credits,created_at_utc,mature_at_utc) VALUES (999999,'hf','of','rf','s1',1000000,?,?)`, formatSellerLedgerTime(t0), formatSellerLedgerTime(th))
	if sb, err := st.GetSellerEarningsSummary(ctx, "s1", 20, th.Add(-time.Nanosecond)); err != nil || sb.PendingCredits != 1_000_000 || sb.AvailableCredits != wc {
		t.Fatalf("pend: %+v %v", sb, err)
	}
	if sa, err := st.GetSellerEarningsSummary(ctx, "s1", 20, th.Add(time.Second)); err != nil || sa.PendingCredits != 0 || sa.AvailableCredits != wc+1_000_000 {
		t.Fatalf("mat: %+v %v", sa, err)
	}
	for _, q := range []string{`UPDATE seller_earnings SET amount_credits=99 WHERE offer_id='o1'`, `DELETE FROM seller_earnings WHERE offer_id='o1'`} {
		if _, err := st.db.ExecContext(ctx, q); err == nil {
			t.Fatal(q)
		}
	}
	d, d0 := t0.Format("2006-01-02"), t0.Format("2006-01-02")+"T00:00:00Z"
	mx(t, st, `INSERT INTO allowance_refresh_runs VALUES (?,500000,1,100000,'t',1,50000,50000,1000000,1,?) ON CONFLICT(day) DO NOTHING`, d, d0)
	mx(t, st, `INSERT INTO allowance_grants VALUES ('b-al',?,402,1,50000,50000,?)`, d, d0)
	chk0 := func(b, rq, f, sa string) {
		if c := settleH(t, st, b, rq, f, "o_"+rq, sa, tA("2"), 1000, 2500, t0); c.SellerEarnedCredits != 0 {
			t.Fatalf("%s=%d", rq, c.SellerEarnedCredits)
		}
		if sa != "" {
			if sm, err := st.GetSellerEarningsSummary(ctx, sa, 10, t0); err != nil || sm.TotalEarned != 0 {
				t.Fatalf("%s sum: %+v %v", sa, sm, err)
			}
		}
	}
	chk0("b-al", "r-al", RoutedFundingAllowance, "s-al")
	chk0("b1", "r-bl", RoutedFundingPrepaid, "")
	_, err = st.BeginPrepaidPayment(ctx, PrepaidPayment{Payer: tA("c"), Nonce: "0xnp", AccountID: "b-pd", PayTo: testTr, AmountCredits: 50_000_000, FromBlock: 10, ValidBefore: t0.Add(time.Hour).Unix()}, t0)
	nf(t, err)
	if _, err := st.AdmitRoutedHold(ctx, RoutedHoldAdmission{AccountID: "b-pd", RequestID: "r-pd", Model: "m", NormalizedModel: "m", Funding: RoutedFundingPrepaid, MaxPromptTokens: 1000, MaxOutputTokens: 1000, PromptRatePerMtok: 4_000_000, CompletionRateMtok: 6_000_000, GlobalMultiplierPPM: 1_000_000, Now: t0}); err == nil {
		t.Fatal("unconfirmed payment funded hold")
	}
	_, err = st.CreditStripeDeposit(ctx, StripeDepositInput{EventID: "ev", EventType: "checkout.session.completed", PaymentIntentID: "pi", AccountID: "b-st", StripeCustomerID: "cu", AmountCredits: 50_000_000}, t0)
	nf(t, err)
	chk0("b-st", "r-st", RoutedFundingPrepaid, "s-st")
}

func TestSellerLedgerWithdrawCapsAndProof(t *testing.T) {
	st, ctx, t0 := openSL(t, true), context.Background(), allowanceTestNow
	tm := func(m int) time.Time { return t0.Add(time.Duration(m) * time.Minute) }
	const s, tr = "s-w", testTr
	var nl SellerPayoutLimits
	bA, v100, vT := tA("b")[:41]+"2", &stubSTV{block: 100}, &stubSTV{verified: true}
	fundBC(t, st, bA, "0xn2", "b2", "0xh2", t0)
	settleSH(t, st, "b2", "r2-0", "o2-0", s, tA("2"), 12_000_000, t0)
	settleSH(t, st, "b2", "r2-1", "o2-1", s, tA("2"), 12_000_000, t0)
	bind := func(a, w string) error { _, e := st.BindSellerPayoutWallet(ctx, a, w, t0); return e }
	failP := func(id, r string, ts time.Time) error {
		_, e := st.FailSellerPayoutAndRelease(ctx, id, r, ts)
		return e
	}
	payP := func(id, fr, tx string, ts time.Time, v BaseTransferVerifier) (SellerPayout, error) {
		return st.MarkSellerPayoutPaid(ctx, id, fr, tx, ts, v)
	}
	for _, blk := range []string{zeroEVMAddress, "0x833589fCD6eDb6E08f4c7C32D4f71b54bdA02913", "0x000000000000000000000000000000000000dEaD", "0xdead000000000000000000000000000000000000"} {
		we(t, bind(s, blk), ErrSellerLedgerInvalid)
	}
	reqP := func(amt int64, blk uint64, sL, gL int64, ts time.Time) error {
		var v BaseTransferVerifier
		if blk > 0 {
			v = &stubSTV{block: blk}
		}
		_, e := st.RequestSellerPayout(ctx, SellerPayoutRequest{SellerAccountID: s, TreasuryAddress: tr, AmountCredits: amt, MinBlockNumber: blk, Verifier: v, Limits: SellerPayoutLimits{MaxPerSeller24hCredits: sL, MaxGlobal24hCredits: gL}, Now: ts})
		return e
	}
	we(t, bind(s, bA), ErrSellerPayoutSelfDealing)
	mk := func(exp, trA string, amt int64, blk uint64, v BaseTransferVerifier, lim SellerPayoutLimits) SellerPayoutRequest {
		return SellerPayoutRequest{SellerAccountID: s, ExpectedPayoutAddress: exp, TreasuryAddress: trA, AmountCredits: amt, MinBlockNumber: blk, Verifier: v, Limits: lim, Now: t0}
	}
	reqs := func(r SellerPayoutRequest, w error) {
		t.Helper()
		_, e := st.RequestSellerPayout(ctx, r)
		we(t, e, w)
	}
	reqs(SellerPayoutRequest{SellerAccountID: s, MinBlockNumber: 100, Verifier: v100, Now: t0}, ErrSellerTransferVerifierUnavailable)
	reqs(mk("", "0x1234", 0, 100, v100, nl), ErrSellerLedgerInvalid)
	we(t, reqP(0, 100, 0, 0, t0), ErrSellerPayoutWalletRequired)
	mb(t, st, s, strings.ToLower(testBW), t0)
	for _, tc := range []struct {
		r SellerPayoutRequest
		w error
	}{
		{mk(tA("3"), tr, 0, 100, v100, nl), ErrSellerPayoutWalletMismatch},
		{mk("", testBW, 0, 100, v100, nl), ErrSellerLedgerInvalid},
		{mk("", tr, 6_000_000, 100, nil, nl), ErrSellerTransferVerifierUnavailable},
		{mk("", tr, 6_000_000, 50, v100, nl), ErrSellerLedgerInvalid},
		{mk("", tr, 6_000_000, 150, v100, nl), ErrSellerLedgerInvalid},
		{mk("", tr, 6_000_000, 0, v100, SellerPayoutLimits{MaxPerTxCredits: 5_500_000}), ErrSellerPayoutVelocityExceeded},
	} {
		reqs(tc.r, tc.w)
	}
	we(t, reqP(999_999, 100, 0, 0, t0), ErrSellerPayoutMinimumNotMet)
	we(t, reqP(6_000_000, 0, 0, 0, t0), ErrSellerTransferVerifierUnavailable)
	q1 := mp(t, st, s, 6_000_000, 0, "", v100, nl, t0)
	if q1.Status != SellerPayoutStatusQueued || q1.PayoutAddress != testBW || q1.MinBlockNumber != 100 {
		t.Fatalf("q1: %+v", q1)
	}
	we(t, bind(s, tA("7")), ErrSellerPayoutWalletLocked)
	we(t, reqP(5_000_000, 100, 0, 0, t0), ErrSellerPayoutAlreadyInFlight)
	for i := 0; i < 2; i++ {
		nf(t, failP(q1.PayoutID, "pre_err", tm(1)))
	}
	we(t, failP(q1.PayoutID, "other", tm(1)), ErrSellerPayoutStateInvalid)
	if sf, _ := st.GetSellerEarningsSummary(ctx, s, 10, tm(1)); sf.InFlightCredits != 0 || sf.AvailableCredits != sf.TotalEarned {
		t.Fatalf("rs: %+v", sf)
	}
	q2 := mp(t, st, s, 10_000_000, 120, "", nil, SellerPayoutLimits{MaxPerSeller24hCredits: 12_000_000, MaxGlobal24hCredits: 50_000_000}, tm(2))
	txH := tX("b")
	if sub := ms(t, st, q2.PayoutID, txH, tm(3)); sub.Status != SellerPayoutStatusSubmitted {
		t.Fatalf("sub: %+v", sub)
	}
	we(t, failP(q2.PayoutID, "no", tm(4)), ErrSellerPayoutStateInvalid)
	for _, tc := range []struct {
		fr, tx string
		v      BaseTransferVerifier
		w      error
	}{
		{tr, txH, nil, ErrSellerTransferVerifierUnavailable},
		{tr, txH, &stubSTV{verified: false}, ErrSellerTransferVerificationFailed},
		{tr, tX("c"), vT, ErrSellerPayoutStateInvalid},
		{tA("6"), txH, vT, ErrSellerPayoutStateInvalid},
	} {
		_, err := payP(q2.PayoutID, tc.fr, tc.tx, tm(5), tc.v)
		we(t, err, tc.w)
	}
	mx(t, st, `UPDATE seller_payouts SET treasury_address='' WHERE payout_id=?`, q2.PayoutID)
	_, err := payP(q2.PayoutID, tr, txH, tm(5), vT)
	we(t, err, ErrSellerTransferVerifierUnavailable)
	mx(t, st, `UPDATE seller_payouts SET treasury_address=? WHERE payout_id=?`, tr, q2.PayoutID)
	ver := &stubSTV{verified: true}
	paid, err := payP(q2.PayoutID, tr, txH, tm(6), ver)
	if err != nil || paid.Status != SellerPayoutStatusPaid || ver.lastAmt != 10_000_000 || ver.lastTo != testBW || ver.lastFrom != tr || ver.lastMinBlock != 120 {
		t.Fatalf("paid: %+v %+v %v", paid, ver, err)
	}
	if pr, err := payP(q2.PayoutID, tr, txH, tm(6), ver); err != nil || pr.PayoutID != paid.PayoutID || pr.Status != SellerPayoutStatusPaid {
		t.Fatalf("ret: %+v %v", pr, err)
	}
	_, err = payP(q2.PayoutID, tr, tX("c"), tm(6), ver)
	we(t, err, ErrSellerPayoutStateInvalid)
	we(t, reqP(5_000_000, 121, 12_000_000, 50_000_000, tm(7)), ErrSellerPayoutVelocityExceeded)
	we(t, reqP(5_000_001, 121, 50_000_000, 15_000_000, tm(7)), ErrSellerPayoutVelocityExceeded)
	mb(t, st, "b2", tA("8"), t0)
	we(t, bind(s, tA("8")), ErrSellerPayoutWalletLocked)
	we(t, bind("s-w2", tA("8")), ErrSellerPayoutSelfDealing)
	mx(t, st, `DELETE FROM seller_payout_wallets WHERE seller_account_id='b2'`)
	q3 := mp(t, st, s, 1_000_000, 121, "", nil, nl, tm(7))
	nf(t, st.SyncAccountWallet(ctx, "b2", "evm", testBW, t0))
	_, err = st.MarkSellerPayoutSubmitted(ctx, q3.PayoutID, tX("9"), 1, tm(8))
	we(t, err, ErrSellerPayoutSelfDealing)
	nf(t, failP(q3.PayoutID, "sd_rel", tm(8)))
	we(t, reqP(0, 121, 0, 0, tm(8)), ErrSellerPayoutSelfDealing)
}

func TestSellerLedgerAutoWithdrawAndDedup(t *testing.T) {
	st, ctx, t0 := openSL(t, true), context.Background(), allowanceTestNow
	tm := func(m int) time.Time { return t0.Add(time.Duration(m) * time.Minute) }
	sub := func(id, tx string, n int64, ts time.Time) error {
		_, e := st.MarkSellerPayoutSubmitted(ctx, id, tx, n, ts)
		return e
	}
	bTx, sW, tW, rW, vT := tX("a"), tA("5"), tA("3"), tA("4"), &stubSTV{verified: true}
	fundBC(t, st, tA("b")[:41]+"3", "0xn3", "b3", bTx, t0)
	settleSH(t, st, "b3", "r3-0", "o3-0", "s-a", sW, 9_500_000, t0)
	mb(t, st, "s-a", sW, t0)
	_, err := st.BindSellerPayoutWallet(ctx, "s-o", sW, t0)
	we(t, err, ErrSellerPayoutSelfDealing)
	qa := mp0(t, st, "s-a", 0, 0, "self_submit", &stubSTV{block: 100}, t0)
	if qa.AmountCredits != 9_500_000 || qa.Mode != "self_submit" {
		t.Fatalf("auto: %+v", qa)
	}
	fx, nx := tX("f"), tX("9")
	_, err = st.MarkSellerPayoutPaid(ctx, qa.PayoutID, testTr, fx, tm(1), vT)
	we(t, err, ErrSellerPayoutStateInvalid)
	mx(t, st, `CREATE TABLE IF NOT EXISTS payout_attempts (payout_id INTEGER NOT NULL,attempt_seq INTEGER NOT NULL,from_address TEXT NOT NULL,nonce INTEGER NOT NULL,tx_hash TEXT NULL,PRIMARY KEY(payout_id,attempt_seq));INSERT INTO payout_attempts VALUES (1,1,?,9,?);`, testTr, strings.ToUpper(nx))
	for _, tc := range []struct {
		tx string
		n  int64
		w  error
	}{{fx, -1, ErrSellerLedgerInvalid}, {bTx, 0, ErrSellerPayoutDuplicateTxHash}, {tX("2"), 9, ErrSellerPayoutDuplicateNonce}, {nx, 0, ErrSellerPayoutDuplicateTxHash}} {
		we(t, sub(qa.PayoutID, tc.tx, tc.n, tm(1)), tc.w)
	}
	_ = ms(t, st, qa.PayoutID, fx, tm(1))
	_ = ms(t, st, qa.PayoutID, fx, tm(1))
	we(t, sub(qa.PayoutID, fx, 1, tm(1)), ErrSellerPayoutStateInvalid)
	we(t, sub(qa.PayoutID, tX("d"), 0, tm(1)), ErrSellerPayoutStateInvalid)
	var cnt int
	if err := st.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM seller_payout_tx_attempts WHERE payout_id=?`, qa.PayoutID).Scan(&cnt); err != nil || cnt != 1 {
		t.Fatalf("cnt=%d %v", cnt, err)
	}
	vr := &stubSTV{verified: true}
	if paid, err := st.MarkSellerPayoutPaid(ctx, qa.PayoutID, "", fx, tm(2), vr); err != nil || paid.Status != SellerPayoutStatusPaid || vr.lastFrom != testTr {
		t.Fatalf("tr: %+v %s %v", paid, vr.lastFrom, err)
	}
	mx(t, st, `CREATE TRIGGER twu BEFORE INSERT ON seller_payout_wallets WHEN NEW.seller_account_id='s-trap' BEGIN SELECT RAISE(ABORT,'UNIQUE constraint failed: seller_payout_wallets.payout_address'); END;`)
	_, err = st.BindSellerPayoutWallet(ctx, "s-trap", tW, t0)
	we(t, err, ErrSellerPayoutSelfDealing)
	mx(t, st, `DROP TRIGGER twu`)
	settleSH(t, st, "b3", "r3-1", "o3-1", "s-r", tA("6"), 9_500_000, t0)
	mb(t, st, "s-r", rW, t0)
	qr := mp0(t, st, "s-r", 5_000_000, 0, "self_submit", &stubSTV{block: 100}, t0)
	we(t, sub(qr.PayoutID, fx, 0, tm(1)), ErrSellerPayoutDuplicateTxHash)
	rTx := tX("e")
	we(t, sub(qr.PayoutID, rTx, 0, tm(1)), ErrSellerPayoutDuplicateNonce)
	nf(t, sub(qr.PayoutID, rTx, 1, tm(1)))
	nf(t, st.SyncAccountWallet(ctx, "b3", "evm", rW, t0))
	_, err = st.MarkSellerPayoutPaid(ctx, qr.PayoutID, testTr, rTx, tm(2), vT)
	we(t, err, ErrSellerPayoutSelfDealing)
	_, err = st.OperatorReconcileSettledSelfDealingPaid(ctx, qr.PayoutID, testTr, rTx, "", tm(2), vT)
	we(t, err, ErrSellerLedgerInvalid)
	if rp, err := st.OperatorReconcileSettledSelfDealingPaid(ctx, qr.PayoutID, testTr, rTx, "t42", tm(2), vT); err != nil || rp.Status != SellerPayoutStatusPaid || rp.FailureReason != "operator_reconciled:t42" {
		t.Fatalf("rec: %+v %v", rp, err)
	}
	if got, err := st.GetSellerPayout(ctx, "s-a", qa.PayoutID); err != nil || got.PayoutID != qa.PayoutID {
		t.Fatalf("get: %+v %v", got, err)
	}
	_, err = st.GetSellerPayout(ctx, "s-o", qa.PayoutID)
	we(t, err, ErrSellerPayoutNotFound)
	if rows, err := st.ListSellerPayouts(ctx, "s-a", 10); err != nil || len(rows) != 1 || rows[0].SellerAccountID != "s-a" {
		t.Fatalf("list: %+v %v", rows, err)
	}
	mx(t, st, `INSERT INTO seller_payouts (payout_id,seller_account_id,payout_address,amount_credits,min_block_number,status,tx_hash,requested_at_utc,updated_at_utc) VALUES ('sp_c','s-a',?,5000000,100,'paid',?,?,?)`, sW, tX("1"), "2026-12-08T10:00:00Z", "2026-12-08T10:00:00Z")
	_, err = st.GetSellerEarningsSummary(ctx, "s-a", 10, tm(3))
	we(t, err, ErrSellerLedgerInvariant)
}

func TestSellerLedgerReleaseDropped(t *testing.T) {
	st, ctx, t0 := openSL(t, false), context.Background(), allowanceTestNow
	tm := func(m int) time.Time { return t0.Add(time.Duration(m) * time.Minute) }
	fundBC(t, st, tA("b")[:41]+"9", "0xn-d", "b-d", tX("5"), t0)
	settleSH(t, st, "b-d", "r-d", "o-d", "s-d", tA("8"), 5_000_000, t0)
	mb(t, st, "s-d", testBW, t0)
	q := mp0(t, st, "s-d", 2_000_000, 0, "", &stubSTV{block: 200}, t0)
	d1, d2, cTx := tX("6"), tX("7"), tX("8")
	_ = ms(t, st, q.PayoutID, d1, t0)
	rel := func(id, cx, r string, v BaseTransferVerifier, ts time.Time) (SellerPayout, error) {
		return st.OperatorReleaseDroppedSubmittedPayout(ctx, id, testTr, cx, r, ts, v)
	}
	for _, tc := range []struct {
		c, r string
		v    BaseTransferVerifier
		w    error
	}{
		{"", "", &stubSTV{invalidated: true}, ErrSellerLedgerInvalid},
		{"0x123", "d", &stubSTV{invalidated: true}, ErrSellerLedgerInvalid},
		{d1, "d", &stubSTV{invalidated: true}, ErrSellerPayoutStateInvalid},
		{"", "d", &stubSTV{invalidatedErr: errors.New("502")}, ErrSellerTransferVerifierUnavailable},
		{"", "d", &stubSTV{invalidated: false}, ErrSellerTransferVerificationFailed},
	} {
		_, err := rel(q.PayoutID, tc.c, tc.r, tc.v, tm(1))
		we(t, err, tc.w)
	}
	if a, err := rel(q.PayoutID, "", "rev", &stubSTV{invalidated: true}, tm(1)); err != nil || a.Status != SellerPayoutStatusFailed || a.FailureReason != "operator_dropped_released:rev" {
		t.Fatalf("rev: %+v %v", a, err)
	}
	q2 := mp0(t, st, "s-d", 2_000_000, 0, "", &stubSTV{block: 210}, tm(2))
	_, err := st.MarkSellerPayoutSubmitted(ctx, q2.PayoutID, d1, 7, tm(2))
	we(t, err, ErrSellerPayoutDuplicateTxHash)
	_, err = st.MarkSellerPayoutSubmitted(ctx, q2.PayoutID, d2, 7, tm(2))
	nf(t, err)
	_, err = rel(q2.PayoutID, cTx, "c", &stubSTV{invalidated: false}, tm(3))
	we(t, err, ErrSellerTransferVerificationFailed)
	vc := &stubSTV{invalidated: true}
	if _, err := rel(q2.PayoutID, cTx, "c", vc, tm(3)); err != nil || vc.lastFrom != testTr || vc.lastNonce != 7 || vc.lastC != cTx {
		t.Fatalf("canc: %+v %v", vc, err)
	}
	q3 := mp0(t, st, "s-d", 2_000_000, 0, "self_submit", &stubSTV{block: 220}, tm(4))
	_, err = st.MarkSellerPayoutSubmitted(ctx, q3.PayoutID, tX("1"), 0, tm(4))
	we(t, err, ErrSellerPayoutDuplicateNonce)
	for _, dup := range []string{d2, cTx} {
		_, err = st.MarkSellerPayoutSubmitted(ctx, q3.PayoutID, dup, 8, tm(4))
		we(t, err, ErrSellerPayoutDuplicateTxHash)
	}
	_, err = st.MarkSellerPayoutSubmitted(ctx, q3.PayoutID, tX("3"), 8, tm(4))
	nf(t, err)
	_, err = rel(q3.PayoutID, tX("a"), "ss", &stubSTV{invalidated: true}, tm(4))
	we(t, err, ErrSellerPayoutStateInvalid)
	wSD, wNew := tA("f"), "0x"+strings.Repeat("d", 39)+"1"
	mb(t, st, "s-iso", wSD, tm(4))
	_, err = st.BindSellerPayoutWallet(ctx, "s-iso", wNew, tm(4))
	we(t, err, ErrSellerPayoutWalletLocked)
	mx(t, st, `DELETE FROM seller_payout_wallets WHERE seller_account_id='s-iso'`) // operator wallet change
	mb(t, st, "s-iso", wNew, tm(4))
	var cnt int
	nf(t, st.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM account_wallet_links WHERE lower(wallet_key)=?`, wSD).Scan(&cnt))
	if cnt != 0 {
		t.Fatalf("awl=%d", cnt)
	}
	nf(t, st.SyncAccountWallet(ctx, "bv", "evm", wSD, tm(4)))
	fundBC(t, st, tA("b")[:41]+"8", "0xs2", "bv", tX("4"), tm(4))
	if cs := settleSH(t, st, "bv", "ri", "oi", "s-iso", wNew, 5_000_000, tm(4)); cs.SellerEarnedCredits != 0 {
		t.Fatalf("sd=%d", cs.SellerEarnedCredits)
	}
}

func TestSellerLedgerSelfDealingMixedCaseOtherWallet(t *testing.T) {
	st, ctx, t0 := openSL(t, true), context.Background(), allowanceTestNow
	wPayout := tA("5")
	fundBC(t, st, tA("b")[:41]+"c", "0xnc", "b-sol", tX("c"), t0)
	settleSH(t, st, "b-sol", "r-sol-1", "o-sol-1", "s-sol", wPayout, 5_000_000, t0)
	mb(t, st, "s-sol", wPayout, t0)

	solAddr := "So11111111111111111111111111111111111111112"
	nf(t, st.SyncAccountWallet(ctx, "b-sol", "solana", solAddr, t0))
	nf(t, st.SyncAccountWallet(ctx, "s-sol", "solana", solAddr, t0))

	_, err := st.RequestSellerPayout(ctx, SellerPayoutRequest{
		SellerAccountID: "s-sol",
		TreasuryAddress: testTr,
		AmountCredits:   1_000_000,
		Verifier:        &stubSTV{block: 100},
		Now:             t0,
	})
	we(t, err, ErrSellerPayoutSelfDealing)

	_, err = st.BindSellerPayoutWallet(ctx, "s-sol", tA("6"), t0)
	we(t, err, ErrSellerPayoutWalletLocked)
}

func TestSellerPayoutWalletBindsOnce(t *testing.T) {
	st, ctx, t0 := openSL(t, true), context.Background(), allowanceTestNow
	w1, w2 := tA("3"), tA("4")
	first, err := st.BindSellerPayoutWallet(ctx, "s-once", w1, t0)
	nf(t, err)
	again, err := st.BindSellerPayoutWallet(ctx, "s-once", strings.ToLower(w1), t0.Add(time.Hour))
	nf(t, err)
	if again != first {
		t.Fatalf("same-address bind changed the row: %+v vs %+v", again, first)
	}
	_, err = st.BindSellerPayoutWallet(ctx, "s-once", w2, t0.Add(time.Hour))
	we(t, err, ErrSellerPayoutWalletLocked)
	sum, err := st.GetSellerEarningsSummary(ctx, "s-once", 1, t0.Add(time.Hour))
	nf(t, err)
	if sum.Wallet == nil || sum.Wallet.PayoutAddress != first.PayoutAddress {
		t.Fatalf("wallet after refused rebind: %+v", sum.Wallet)
	}
	var hist int
	nf(t, st.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM seller_payout_wallet_history WHERE seller_account_id='s-once'`).Scan(&hist))
	if hist != 1 {
		t.Fatalf("history rows=%d", hist)
	}
	mx(t, st, `UPDATE seller_payout_wallets SET payout_address='' WHERE seller_account_id='s-once'`)
	if w, err := st.BindSellerPayoutWallet(ctx, "s-once", w2, t0.Add(2*time.Hour)); err != nil || w.PayoutAddress != w2 {
		t.Fatalf("an empty stored address must count as unbound: %+v %v", w, err)
	}
}

func TestSellerPayoutPrecheckSkipsRPC(t *testing.T) {
	st, ctx, t0 := openSL(t, true), context.Background(), allowanceTestNow
	v := &stubSTV{block: 100}
	req := func(sa, exp string, amt int64) error {
		_, err := st.RequestSellerPayout(ctx, SellerPayoutRequest{SellerAccountID: sa, ExpectedPayoutAddress: exp, TreasuryAddress: testTr, AmountCredits: amt, Verifier: v, Now: t0})
		return err
	}
	we(t, req("s-pre", "", 0), ErrSellerPayoutWalletRequired)
	mb(t, st, "s-pre", tA("3"), t0)
	we(t, req("s-pre", tA("4"), 0), ErrSellerPayoutWalletMismatch)
	we(t, req("s-pre", "", 0), ErrSellerPayoutMinimumNotMet)
	we(t, req("s-pre", "", 500_000), ErrSellerPayoutMinimumNotMet)
	we(t, req("s-pre", "", -1), ErrSellerLedgerInvalid)
	if v.blockCalls != 0 {
		t.Fatalf("block RPC called %d times on refused requests", v.blockCalls)
	}
}

func TestSellerTreasuryWorkerQueries(t *testing.T) {
	st, ctx := openSL(t, false), context.Background()
	ins := func(id, acct, tr, status, mode string, nonce int64, at string) {
		mx(t, st, `INSERT INTO seller_payouts (`+sellerPayoutCols+`) VALUES (?,?,?,?,1000000,10,?,?,'',?,'',?,?,'')`, id, acct, tA("2"), tr, status, mode, nonce, at, at)
	}
	ins("q2", "s2", testTr, "queued", "sponsored", -1, "2026-12-14T00:00:02.000000000Z")
	ins("q1", "s1", strings.ToUpper(testTr[:2])+testTr[2:], "queued", "sponsored", -1, "2026-12-14T00:00:01.000000000Z")
	ins("q3", "s3", testTr, "queued", "self_submit", -1, "2026-12-14T00:00:00.000000000Z")
	ins("q4", "s4", tA("8"), "queued", "sponsored", -1, "2026-12-14T00:00:00.000000000Z")
	ins("f1", "s5", testTr, "failed", "sponsored", 4, "2026-12-14T00:00:00.000000000Z")
	ins("x1", "s6", testTr, "submitted", "self_submit", 1<<40, "2026-12-14T00:00:00.000000000Z")
	ins("x2", "s7", testTr, "paid", "self_submit", 99, "2026-12-14T00:00:00.000000000Z")
	got, err := st.ListSponsoredSellerPayoutsForTreasury(ctx, SellerPayoutStatusQueued, strings.ToUpper(testTr), 10)
	nf(t, err)
	if len(got) != 2 || got[0].PayoutID != "q1" || got[1].PayoutID != "q2" {
		t.Fatalf("queued = %+v", got)
	}
	if got, err := st.ListSponsoredSellerPayoutsForTreasury(ctx, SellerPayoutStatusQueued, testTr, 1); err != nil || len(got) != 1 {
		t.Fatal(got, err)
	}
	for _, bad := range [][2]string{{SellerPayoutStatusPaid, testTr}, {SellerPayoutStatusQueued, " "}} {
		_, err := st.ListSponsoredSellerPayoutsForTreasury(ctx, bad[0], bad[1], 1)
		we(t, err, ErrSellerLedgerInvalid)
	}
	if n, err := st.MaxSellerTreasuryNonce(ctx, testTr); err != nil || n != 4 {
		t.Fatal(n, err)
	}
	if n, err := st.MaxSellerTreasuryNonce(ctx, tA("8")); err != nil || n != -1 {
		t.Fatal(n, err)
	}
	_, err = st.MaxSellerTreasuryNonce(ctx, "")
	we(t, err, ErrSellerLedgerInvalid)
}

func TestSellerWorkerLeaseAndControls(t *testing.T) {
	st, ctx := openSL(t, false), context.Background()
	t0 := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
	blue := SellerWorkerLease{Treasury: strings.ToUpper(testTr), Token: "blue", Host: "h", PID: 1}
	green := SellerWorkerLease{Treasury: testTr, Token: "green", Host: "h", PID: 2}
	acq := func(l SellerWorkerLease, at time.Time) SellerWorkerLeaseResult {
		t.Helper()
		r, err := st.AcquireSellerWorkerLease(ctx, l, time.Minute, at)
		nf(t, err)
		return r
	}
	if r := acq(blue, t0); !r.Held || r.TakenOver {
		t.Fatalf("fresh acquire = %+v", r)
	}
	if r := acq(green, t0.Add(30*time.Second)); r.Held || r.HolderPID != 1 {
		t.Fatalf("fresh holder must block: %+v", r)
	}
	if r := acq(blue, t0.Add(50*time.Second)); !r.Held {
		t.Fatal("renew failed")
	}
	if r := acq(green, t0.Add(100*time.Second)); r.Held {
		t.Fatal("renewed heartbeat must still block")
	}
	ins := func(id, acct, status, mode string, nonce int64, at string) {
		mx(t, st, `INSERT INTO seller_payouts (`+sellerPayoutCols+`) VALUES (?,?,?,?,1000000,10,?,?,'',?,'',?,?,'')`, id, acct, tA("2"), testTr, status, mode, nonce, at, at)
	}
	ins("q1", "s1", "queued", "sponsored", -1, "2026-12-14T00:00:01.000000000Z")
	_, err := st.MarkSellerPayoutSubmittedLeased(ctx, "q1", tX("a"), 0, t0, "green")
	we(t, err, ErrSellerWorkerLeaseLost)
	_, err = st.MarkSellerPayoutSubmittedLeased(ctx, "q1", tX("a"), 0, t0, "")
	we(t, err, ErrSellerWorkerLeaseLost)
	if r := acq(green, t0.Add(200*time.Second)); !r.Held || !r.TakenOver {
		t.Fatalf("stale holder must be taken over: %+v", r)
	}
	_, err = st.MarkSellerPayoutSubmittedLeased(ctx, "q1", tX("a"), 0, t0, "blue")
	we(t, err, ErrSellerWorkerLeaseLost)
	nf(t, st.ReleaseSellerWorkerLease(ctx, testTr, "blue")) // not the holder: no-op
	if r := acq(blue, t0.Add(201*time.Second)); r.Held {
		t.Fatal("release by a non-holder must not drop the lease")
	}
	nf(t, st.ReleaseSellerWorkerLease(ctx, testTr, "green"))
	if r := acq(blue, t0.Add(202*time.Second)); !r.Held || r.TakenOver {
		t.Fatalf("released lease must be free: %+v", r)
	}
	_, err = st.AcquireSellerWorkerLease(ctx, SellerWorkerLease{Treasury: testTr}, time.Minute, t0)
	we(t, err, ErrSellerLedgerInvalid)

	c, err := st.GetSellerWorkerControl(ctx, testTr)
	if err != nil || c.Paused || c.NonceFloor != -1 {
		t.Fatal(c, err)
	}
	_, err = st.SetSellerWorkerPaused(ctx, testTr, true, "", "x", t0)
	we(t, err, ErrSellerLedgerInvalid)
	if c, err = st.SetSellerWorkerPaused(ctx, strings.ToUpper(testTr), true, "ops", "incident", t0); err != nil || !c.Paused || c.Reason != "incident" {
		t.Fatal(c, err)
	}
	if c, err = st.RaiseSellerTreasuryNonceFloor(ctx, testTr, 12, "ops", "sweep", t0); err != nil || c.NonceFloor != 12 || !c.Paused {
		t.Fatal(c, err)
	}
	_, err = st.RaiseSellerTreasuryNonceFloor(ctx, testTr, 12, "ops", "again", t0)
	we(t, err, ErrSellerPayoutStateInvalid)
	acq(blue, t0.Add(300*time.Second))
	_, err = st.MarkSellerPayoutSubmittedLeased(ctx, "q1", tX("a"), 0, t0, "blue")
	we(t, err, ErrSellerWorkerPaused) // the kill switch is re-read inside the submit write
	if c, err = st.SetSellerWorkerPaused(ctx, testTr, false, "ops", "resolved", t0); err != nil || c.Paused || c.NonceFloor != 12 {
		t.Fatal(c, err)
	}
	_, err = st.RaiseSellerTreasuryNonceFloor(ctx, testTr, 20, "ops", "running", t0)
	we(t, err, ErrSellerPayoutStateInvalid) // the paused check is part of the floor write
	const freshTr = "0x00000000000000000000000000000000000000f1"
	_, err = st.RaiseSellerTreasuryNonceFloor(ctx, freshTr, 5, "ops", "wrong db", t0)
	we(t, err, ErrSellerPayoutStateInvalid)
	if used, err := st.SellerTreasuryWorkerHistory(ctx, freshTr); err != nil || used {
		t.Fatal("a refused raise must roll back its control row, else it unlocks the CLI's wrong-database guard:", used, err)
	}
	if c, err = st.GetSellerWorkerControl(ctx, testTr); err != nil || c.NonceFloor != 12 || c.Reason != "resolved" {
		t.Fatal("a refused raise must change nothing:", c, err)
	}
	for _, tbl := range []string{"seller_worker_controls (treasury,paused,updated_at_utc) VALUES (?,1,'t')", "seller_worker_leases (treasury,holder_token,holder_host,holder_pid,heartbeat_at_utc,acquired_at_utc) VALUES (?,'x','h',1,'t','t')"} {
		if _, err := st.db.ExecContext(ctx, `INSERT INTO `+tbl, "0xAb5801a7D398351b8bE11C439e05C5B3259aeC9B"); err == nil {
			t.Fatalf("mixed-case treasury must be refused, else a hand-written pause never matches: %s", tbl)
		}
	}
	_, err = st.MarkSellerPayoutSubmittedLeased(ctx, "q1", tX("a"), 0, t0, "blue")
	we(t, err, ErrSellerLedgerInvariant) // past the fence: unfunded fixture row is refused by the balance check
}

func TestSellerTreasuryPagingAndSelfSubmitNonces(t *testing.T) {
	st, ctx := openSL(t, false), context.Background()
	for i := 0; i < 120; i++ {
		at := time.Date(2026, 12, 14, 0, 0, i/2, 0, time.UTC).Format(sellerLedgerTimeFormat) // pairs share a timestamp
		mx(t, st, `INSERT INTO seller_payouts (`+sellerPayoutCols+`) VALUES (?,?,?,?,1000000,10,'submitted','sponsored',?,?,'',?,?,'')`, fmt.Sprintf("p%03d", i), fmt.Sprintf("s%03d", i), tA("2"), testTr, fmt.Sprintf("0x%064x", i+1), i, at, at)
	}
	var cur SellerPayoutCursor
	seen := map[string]bool{}
	for page := 0; ; page++ {
		got, err := st.ListSponsoredSellerPayoutsForTreasuryAfter(ctx, SellerPayoutStatusSubmitted, testTr, cur, 50)
		nf(t, err)
		for _, p := range got {
			if seen[p.PayoutID] {
				t.Fatalf("page %d repeats %s", page, p.PayoutID)
			}
			seen[p.PayoutID] = true
		}
		if len(got) < 50 {
			break
		}
		cur = SellerPayoutCursor{RequestedAtUTC: got[len(got)-1].RequestedAtUTC, PayoutID: got[len(got)-1].PayoutID}
	}
	if len(seen) != 120 {
		t.Fatalf("paging saw %d of 120 rows", len(seen))
	}
	mx(t, st, `INSERT INTO seller_payouts (`+sellerPayoutCols+`) VALUES ('x1','sx',?,?,1000000,10,'paid','self_submit',?,500,'','2026-12-14T00:00:00.000000000Z','2026-12-14T00:00:00.000000000Z','')`, tA("2"), strings.ToUpper(testTr), tX("e"))
	for _, c := range []struct{ from, want int64 }{{500, 1}, {501, 0}, {0, 1}} {
		if n, err := st.SelfSubmitTreasuryNoncesFrom(ctx, testTr, c.from); err != nil || n != c.want {
			t.Fatalf("from %d: %d, %v", c.from, n, err)
		}
	}
	_, err := st.SelfSubmitTreasuryNoncesFrom(ctx, testTr, -1)
	we(t, err, ErrSellerLedgerInvalid)
}
