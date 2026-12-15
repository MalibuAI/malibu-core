package billing

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"
)

func TestSellerFreezeSavesPreFreezeOnceAndBlocksPayouts(t *testing.T) {
	st, ctx, t0 := openSLSeeded(t), context.Background(), allowanceTestNow
	s := "fz"
	nf(t, st.withImmediateTx(ctx, func(c *sql.Conn) error {
		if err := ensureSellerAccountRowTx(ctx, c, s, "2026-01-01T00:00:00.000000000Z", "t"); err != nil {
			return err
		}
		_, err := c.ExecContext(ctx, `UPDATE seller_accounts SET trust_level='trusted' WHERE seller_account_id=?`, s)
		return err
	}))
	accrueT(t, st, s, "o1", "r1", 30_000_000, t0)
	mb(t, st, s, testBW, t0)
	q := mp0(t, st, s, 5_000_000, 100, "", nil, t0)
	t1 := t0.Add(time.Minute)
	a, err := st.FreezeSeller(ctx, SellerFreeze{SellerAccountID: s, CaseID: "c1", Reason: "stolen key", Actor: SellerActorGateway}, false, t1)
	nf(t, err)
	if !a.Frozen || level(a) != SellerLevelNew || a.FrozenCaseID != "c1" || a.LevelChangedAtUTC != formatSellerLedgerTime(t1) || a.preFreezeLevel.String != SellerLevelTrusted {
		t.Fatalf("freeze: %+v", a)
	}
	if p, _ := st.GetSellerPayout(ctx, s, q.PayoutID); p.Status != SellerPayoutStatusFailed || p.FailureReason != SellerFrozenFailureReason {
		t.Fatalf("queued not failed: %+v", p)
	}
	// A second case never overwrites the pre-freeze state or primary metadata.
	a2, err := st.FreezeSeller(ctx, SellerFreeze{SellerAccountID: s, CaseID: "c2", Reason: "other", Actor: SellerActorOperator}, true, t1.Add(time.Minute))
	nf(t, err)
	if a2.FrozenCaseID != "c1" || a2.FrozenReason != "stolen key" || a2.preFreezeLevel.String != SellerLevelTrusted || a2.preFreezeLevelChangedAt.String != "2026-01-01T00:00:00.000000000Z" {
		t.Fatalf("second freeze changed state: %+v", a2)
	}
	var n int
	nf(t, st.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM seller_account_audit WHERE seller_account_id=? AND action='freeze_additional_case' AND case_id='c2'`, s).Scan(&n))
	if n != 1 {
		t.Fatalf("audit rows %d", n)
	}
	// Withdraw is refused before any Base RPC call; accrual continues.
	v := &stubSTV{block: 101}
	_, err = st.RequestSellerPayout(ctx, SellerPayoutRequest{SellerAccountID: s, TreasuryAddress: testTr, AmountCredits: 2_000_000, Verifier: v, Now: t1})
	we(t, err, ErrSellerFrozen)
	if v.blockCalls != 0 {
		t.Fatalf("RPC called while frozen")
	}
	accrueT(t, st, s, "o1", "r2", 1_000_000, t1)
	if sum, _ := st.GetSellerEarningsSummary(ctx, s, 5, t1); !sum.Frozen || sum.FrozenReason != "stolen key" || sum.TotalEarned != 31_000_000 {
		t.Fatalf("frozen summary: %+v", sum)
	}
	// Restore brings the pre-freeze level and timestamp back.
	u, err := st.UnfreezeSeller(ctx, SellerUnfreeze{SellerAccountID: s, CaseID: "c1", RestoreTrustLevel: true}, t1.Add(time.Hour))
	nf(t, err)
	if u.Frozen || level(u) != SellerLevelTrusted || u.LevelChangedAtUTC != "2026-01-01T00:00:00.000000000Z" {
		t.Fatalf("restore: %+v", u)
	}
	// Default unfreeze keeps new and restarts the window; a replayed case is a no-op.
	_, err = st.FreezeSeller(ctx, SellerFreeze{SellerAccountID: s, CaseID: "c3", Reason: "r", Actor: SellerActorOperator}, true, t1.Add(2*time.Hour))
	nf(t, err)
	t3 := t1.Add(3 * time.Hour)
	u, err = st.UnfreezeSeller(ctx, SellerUnfreeze{SellerAccountID: s, CaseID: "c3"}, t3)
	nf(t, err)
	if u.Frozen || level(u) != SellerLevelNew || u.LevelChangedAtUTC != formatSellerLedgerTime(t3) {
		t.Fatalf("default unfreeze: %+v", u)
	}
	if a, err := st.FreezeSeller(ctx, SellerFreeze{SellerAccountID: s, CaseID: "c1", Reason: "replay", Actor: SellerActorGateway}, false, t3); err != nil || a.Frozen {
		t.Fatalf("replayed case re-froze: %+v %v", a, err)
	}
}

func TestSellerFreezePartnerOnlyByOperator(t *testing.T) {
	st, ctx, t0 := openSLSeeded(t), context.Background(), allowanceTestNow
	_, err := st.SetSellerTrack(ctx, SellerTrackChange{SellerAccountID: "p", Track: SellerTrackPartner, Reason: "deal"}, t0)
	nf(t, err)
	_, err = st.FreezeSeller(ctx, SellerFreeze{SellerAccountID: "p", CaseID: "c", Reason: "r", Actor: SellerActorGateway}, false, t0)
	we(t, err, ErrSellerFreezeOperatorOnly)
	a, err := st.FreezeSeller(ctx, SellerFreeze{SellerAccountID: "p", CaseID: "c", Reason: "r", Actor: SellerActorOperator}, true, t0)
	nf(t, err)
	if !a.Frozen || a.Track != SellerTrackPartner || a.TrustLevel != nil {
		t.Fatalf("partner freeze: %+v", a)
	}
	if a, err = st.UnfreezeSeller(ctx, SellerUnfreeze{SellerAccountID: "p", CaseID: "c", RestoreTrustLevel: true}, t0); err != nil || a.Frozen || a.TrustLevel != nil {
		t.Fatalf("partner unfreeze: %+v %v", a, err)
	}
}

func TestSellerVoidClampsPendingFirstAndIsIdempotent(t *testing.T) {
	st, ctx, t0 := openSLSeeded(t), context.Background(), allowanceTestNow
	_, err := st.SetSellerTrack(ctx, SellerTrackChange{SellerAccountID: "v", Track: SellerTrackPartner, Reason: "deal"}, t0)
	nf(t, err)
	accrueT(t, st, "v", "oA", "r1", 10_000_000, t0)
	mb(t, st, "v", testBW, t0)
	p := mp0(t, st, "v", 4_000_000, 100, "", nil, t0)
	ms(t, st, p.PayoutID, tX("1"), t0)
	_, err = st.MarkSellerPayoutPaid(ctx, p.PayoutID, testTr, tX("1"), t0, &stubSTV{verified: true})
	nf(t, err)
	// open again: new earnings are held (pending), voids take pending first.
	_, err = st.SetSellerTrack(ctx, SellerTrackChange{SellerAccountID: "v", Track: SellerTrackOpen, Reason: "ended"}, t0)
	nf(t, err)
	accrueT(t, st, "v", "oB", "r2", 3_000_000, t0)
	v1, err := st.VoidSellerEarnings(ctx, SellerVoidRequest{SellerAccountID: "v", CaseID: "k1", OfferID: "oB", Reason: "stolen"}, t0)
	nf(t, err)
	if v1.AmountCredits != 3_000_000 || v1.OfferID == nil || *v1.OfferID != "oB" {
		t.Fatalf("offer void: %+v", v1)
	}
	sum, err := st.GetSellerEarningsSummary(ctx, "v", 5, t0)
	nf(t, err)
	if sum.PendingCredits != 0 || sum.AvailableCredits != 6_000_000 || sum.VoidedCredits != 3_000_000 {
		t.Fatalf("after pending void: %+v", sum)
	}
	// Seller-wide void clamps to remaining pending + available (paid excluded).
	v2, err := st.VoidSellerEarnings(ctx, SellerVoidRequest{SellerAccountID: "v", CaseID: "k2", Reason: "fraud"}, t0)
	nf(t, err)
	if v2.AmountCredits != 6_000_000 || v2.OfferID != nil {
		t.Fatalf("seller void: %+v", v2)
	}
	if again, err := st.VoidSellerEarnings(ctx, SellerVoidRequest{SellerAccountID: "v", CaseID: "k2", Reason: "fraud"}, t0); err != nil || again.AmountCredits != 6_000_000 {
		t.Fatalf("idempotent: %+v %v", again, err)
	}
	_, err = st.VoidSellerEarnings(ctx, SellerVoidRequest{SellerAccountID: "other", CaseID: "k2", Reason: "x"}, t0)
	we(t, err, ErrSellerVoidCaseConflict)
	// Nothing left: recorded as nothing, and the case stays locked.
	v3, err := st.VoidSellerEarnings(ctx, SellerVoidRequest{SellerAccountID: "v", CaseID: "k3", Reason: "x"}, t0)
	if err != nil || v3.Recorded || v3.AmountCredits != 0 {
		t.Fatalf("empty void: %+v %v", v3, err)
	}
	accrueT(t, st, "v", "oB", "r3", 2_000_000, t0)
	// The voided held earning (r2) never shortens r3's hold.
	sum, err = st.GetSellerEarningsSummary(ctx, "v", 5, t0)
	nf(t, err)
	if sum.PendingCredits != 2_000_000 || sum.AvailableCredits != 0 {
		t.Fatalf("new held earning after void: %+v", sum)
	}
	if v3b, err := st.VoidSellerEarnings(ctx, SellerVoidRequest{SellerAccountID: "v", CaseID: "k3", Reason: "x"}, t0); err != nil || v3b.AmountCredits != 0 {
		t.Fatalf("replayed empty case voided: %+v %v", v3b, err)
	}
	_, err = st.VoidSellerEarnings(ctx, SellerVoidRequest{SellerAccountID: "z", CaseID: "k3", Reason: "x"}, t0)
	we(t, err, ErrSellerVoidCaseConflict)
	// Held voids roll over once the hold ends without breaking the invariant.
	sum, err = st.GetSellerEarningsSummary(ctx, "v", 5, t0.Add(100*time.Hour))
	nf(t, err)
	if sum.AvailableCredits != 2_000_000 || sum.PendingCredits != 0 || sum.PaidCredits != 4_000_000 {
		t.Fatalf("matured after void: %+v", sum)
	}
	// An offer-scoped void never takes another offer's credit.
	if v4, err := st.VoidSellerEarnings(ctx, SellerVoidRequest{SellerAccountID: "v", CaseID: "k4", OfferID: "oA", Reason: "x"}, t0.Add(100*time.Hour)); err != nil || v4.Recorded {
		t.Fatalf("offer void took other offer: %+v %v", v4, err)
	}
	if _, err := st.VoidSellerEarnings(ctx, SellerVoidRequest{SellerAccountID: "v", CaseID: "k5\x1b[2J", Reason: "x"}, t0); !errors.Is(err, ErrSellerLedgerInvalid) {
		t.Fatalf("control char case id: %v", err)
	}
}

// One incident's case_id may freeze and then void the same seller, but never
// act on a second seller.
func TestSellerCaseIDSharedByFreezeAndVoid(t *testing.T) {
	st, ctx, t0 := openSLSeeded(t), context.Background(), allowanceTestNow
	accrueT(t, st, "s1", "o", "r1", 5_000_000, t0)
	_, err := st.FreezeSeller(ctx, SellerFreeze{SellerAccountID: "s1", CaseID: "inc", Reason: "stolen key", Actor: SellerActorGateway}, false, t0)
	nf(t, err)
	v, err := st.VoidSellerEarnings(ctx, SellerVoidRequest{SellerAccountID: "s1", CaseID: "inc", Reason: "stolen key"}, t0)
	if err != nil || v.AmountCredits != 5_000_000 {
		t.Fatalf("void after freeze, same case: %+v %v", v, err)
	}
	_, err = st.FreezeSeller(ctx, SellerFreeze{SellerAccountID: "s2", CaseID: "inc", Reason: "x", Actor: SellerActorOperator}, true, t0)
	we(t, err, ErrSellerVoidCaseConflict)
	// A void-first case still freezes the same seller.
	accrueT(t, st, "s3", "o", "r2", 2_000_000, t0)
	_, err = st.VoidSellerEarnings(ctx, SellerVoidRequest{SellerAccountID: "s3", CaseID: "inc2", Reason: "x"}, t0)
	nf(t, err)
	if a, err := st.FreezeSeller(ctx, SellerFreeze{SellerAccountID: "s3", CaseID: "inc2", Reason: "x", Actor: SellerActorOperator}, true, t0); err != nil || !a.Frozen {
		t.Fatalf("freeze after void, same case: %+v %v", a, err)
	}
}

// openSLSeeded applies an empty partner seed so Gateway freezes are allowed.
func openSLSeeded(t *testing.T) *Store {
	t.Helper()
	st := openSLDefault(t)
	_, err := st.SeedSellerPartnerTracks(context.Background(), nil, true, allowanceTestNow)
	nf(t, err)
	return st
}

func TestSellerGatewayFreezeWaitsForPartnerSeed(t *testing.T) {
	st, ctx, t0 := openSLDefault(t), context.Background(), allowanceTestNow
	_, err := st.FreezeSeller(ctx, SellerFreeze{SellerAccountID: "p1", CaseID: "c1", Reason: "report", Actor: SellerActorGateway}, false, t0)
	we(t, err, ErrSellerAccountsUnavailable)
	_, err = st.FreezeSeller(ctx, SellerFreeze{SellerAccountID: "p1", CaseID: "c0", Reason: "review", Actor: SellerActorOperator}, true, t0)
	we(t, err, ErrSellerAccountsUnavailable)
	res, err := st.SeedSellerPartnerTracks(ctx, []string{"p1"}, true, t0)
	nf(t, err)
	if !res.Applied {
		t.Fatalf("seed: %+v", res)
	}
	if a, _ := st.GetSellerAccount(ctx, "p1"); a.Track != SellerTrackPartner || a.Frozen {
		t.Fatalf("partner after refused freeze: %+v", a)
	}
	_, err = st.FreezeSeller(ctx, SellerFreeze{SellerAccountID: "p1", CaseID: "c1", Reason: "report", Actor: SellerActorGateway}, false, t0)
	we(t, err, ErrSellerFreezeOperatorOnly)
}

func TestSellerFrozenQueuedPayoutRefusedAtSubmit(t *testing.T) {
	st, ctx, t0 := openSLSeeded(t), context.Background(), allowanceTestNow
	_, err := st.SetSellerTrack(ctx, SellerTrackChange{SellerAccountID: "q", Track: SellerTrackPartner, Reason: "deal"}, t0)
	nf(t, err)
	accrueT(t, st, "q", "o", "r1", 10_000_000, t0)
	mb(t, st, "q", testBW, t0)
	p := mp0(t, st, "q", 6_000_000, 100, "", nil, t0)
	// An older colour can leave a queued row for a frozen seller: submit refuses it.
	_, err = st.db.ExecContext(ctx, `UPDATE seller_accounts SET frozen_at_utc=?,frozen_reason='x' WHERE seller_account_id='q'`, formatSellerLedgerTime(t0))
	nf(t, err)
	_, err = st.MarkSellerPayoutSubmitted(ctx, p.PayoutID, tX("1"), 7, t0)
	we(t, err, ErrSellerFrozen)
}

func TestSellerVoidedHeldEarningNeverShortensALaterHold(t *testing.T) {
	st, ctx, t0 := openSLSeeded(t), context.Background(), allowanceTestNow
	accrueT(t, st, "h", "o", "r1", 3_000_000, t0)
	_, err := st.VoidSellerEarnings(ctx, SellerVoidRequest{SellerAccountID: "h", CaseID: "k1", Reason: "fraud"}, t0)
	nf(t, err)
	if sum, err := st.GetSellerEarningsSummary(ctx, "h", 5, t0); err != nil || sum.NextMatureAtUTC != nil {
		t.Fatalf("fully voided held row reported as maturing: %+v %v", sum, err)
	}
	t1 := t0.Add(100 * time.Hour) // the voided earning has matured
	accrueT(t, st, "h", "o", "r2", 2_000_000, t1)
	sum, err := st.GetSellerEarningsSummary(ctx, "h", 5, t1)
	nf(t, err)
	if sum.PendingCredits != 2_000_000 || sum.AvailableCredits != 0 || sum.VoidedCredits != 3_000_000 || sum.NextMatureAtUTC == nil {
		t.Fatalf("later held earning: %+v", sum)
	}
}
