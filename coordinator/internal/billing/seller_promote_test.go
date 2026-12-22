package billing

import (
	"context"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/config"
)

const day = 24 * time.Hour

func promote(t *testing.T, st *Store, at time.Time) SellerPromotionRun {
	t.Helper()
	run, err := st.PromoteSellerLevels(context.Background(), at)
	nf(t, err)
	return run
}

func acctOf(t *testing.T, st *Store, sa string) SellerAccount {
	t.Helper()
	a, err := st.GetSellerAccount(context.Background(), sa)
	nf(t, err)
	return a
}

func TestSellerPromotionWaitsForPartnerSeed(t *testing.T) {
	st, t0 := openSLDefault(t), allowanceTestNow
	accrueT(t, st, "p1", "o", "r1", 1_000_000, t0)
	if run := promote(t, st, t0.Add(30*day)); !run.Skipped || run.Examined != 0 {
		t.Fatalf("unseeded run: %+v", run)
	}
	if a := acctOf(t, st, "p1"); a.exists {
		t.Fatalf("row created before seed: %+v", a)
	}
}

func TestSellerPromotionNewToEstablishedToTrusted(t *testing.T) {
	st, t0 := openSLSeeded(t), allowanceTestNow
	accrueT(t, st, "s", "o", "r1", 1_000_000, t0)
	if run := promote(t, st, t0.Add(7*day-time.Second)); len(run.Promoted) != 0 || run.Examined != 1 {
		t.Fatalf("early: %+v", run)
	}
	t1 := t0.Add(7 * day)
	run := promote(t, st, t1)
	if len(run.Promoted) != 1 || run.Promoted[0] != (SellerLevelChange{SellerAccountID: "s", From: SellerLevelNew, To: SellerLevelEstablished}) {
		t.Fatalf("established: %+v", run)
	}
	if a := acctOf(t, st, "s"); a.Level() != SellerLevelEstablished || a.LevelChangedAtUTC != formatSellerLedgerTime(t1) || a.LevelReason != "moving up: 7 clean days" {
		t.Fatalf("account: %+v", a)
	}
	// One step per pass, and established needs 14 more days plus $100 matured.
	if run := promote(t, st, t1); len(run.Promoted) != 0 {
		t.Fatalf("double step: %+v", run)
	}
	if run := promote(t, st, t1.Add(14*day)); len(run.Promoted) != 0 {
		t.Fatalf("trusted under $100: %+v", run)
	}
	accrueT(t, st, "s", "o", "r2", 99_000_000, t1) // held 24 h at established
	if run := promote(t, st, t1.Add(14*day)); len(run.Promoted) != 1 || run.Promoted[0].To != SellerLevelTrusted {
		t.Fatalf("trusted: %+v", run)
	}
	if run := promote(t, st, t1.Add(60*day)); len(run.Promoted) != 0 || run.Examined != 0 {
		t.Fatalf("trusted is the top: %+v", run)
	}
}

func TestSellerPromotionWindowStartsAtLaterOfFirstAccrualAndLevelChange(t *testing.T) {
	st, t0 := openSLSeeded(t), allowanceTestNow
	ctx := context.Background()
	_, err := st.SetSellerTrack(ctx, SellerTrackChange{SellerAccountID: "s", Track: SellerTrackOpen, Reason: "self-serve"}, t0)
	nf(t, err)
	accrueT(t, st, "s", "o", "r1", 1_000_000, t0.Add(3*day))
	if run := promote(t, st, t0.Add(8*day)); len(run.Promoted) != 0 {
		t.Fatalf("counted from the later first accrual: %+v", run)
	}
	if run := promote(t, st, t0.Add(10*day)); len(run.Promoted) != 1 {
		t.Fatalf("from first accrual: %+v", run)
	}
	// A seller whose only earning is fully voided has no first accrual.
	accrueT(t, st, "v", "o", "r2", 1_000_000, t0)
	_, err = st.VoidSellerEarnings(ctx, SellerVoidRequest{SellerAccountID: "v", CaseID: "k1", Reason: "fraud"}, t0)
	nf(t, err)
	// Partners never move.
	_, err = st.SetSellerTrack(ctx, SellerTrackChange{SellerAccountID: "p", Track: SellerTrackPartner, Reason: "deal"}, t0)
	nf(t, err)
	accrueT(t, st, "p", "o", "r3", 1_000_000, t0)
	if run := promote(t, st, t0.Add(30*day)); len(run.Promoted) != 0 {
		t.Fatalf("voided or partner promoted: %+v", run)
	}
	if a := acctOf(t, st, "v"); a.exists || a.Level() != SellerLevelNew {
		t.Fatalf("voided seller: %+v", a)
	}
}

func TestSellerPromotionNeedsACleanWindow(t *testing.T) {
	st, t0 := openSLSeeded(t), allowanceTestNow
	ctx := context.Background()
	for _, sa := range []string{"a", "b"} {
		accrueT(t, st, sa, "o", "r-"+sa, 1_000_000, t0)
	}
	frz := func(sa, cid string, at time.Time) {
		t.Helper()
		_, err := st.FreezeSeller(ctx, SellerFreeze{SellerAccountID: sa, CaseID: cid, Reason: "report", Actor: SellerActorGateway}, false, at)
		nf(t, err)
	}
	unf := func(sa, cid string, restore bool, at time.Time) {
		t.Helper()
		_, err := st.UnfreezeSeller(ctx, SellerUnfreeze{SellerAccountID: sa, CaseID: cid, RestoreTrustLevel: restore}, at)
		nf(t, err)
	}
	frz("a", "ka", t0.Add(2*day))
	frz("b", "kb", t0.Add(2*day))
	if run := promote(t, st, t0.Add(8*day)); len(run.Promoted) != 0 || run.Examined != 0 {
		t.Fatalf("frozen sellers examined or promoted: %+v", run)
	}
	// Default unfreeze restarts the window from the unfreeze.
	unf("a", "ka", false, t0.Add(3*day))
	if run := promote(t, st, t0.Add(9*day)); len(run.Promoted) != 0 {
		t.Fatalf("window not restarted: %+v", run)
	}
	if run := promote(t, st, t0.Add(10*day)); len(run.Promoted) != 1 || run.Promoted[0].SellerAccountID != "a" {
		t.Fatalf("after restarted window: %+v", run)
	}
	// A false-positive report unfrozen with restore keeps the window clean.
	unf("b", "kb", true, t0.Add(3*day))
	if a := acctOf(t, st, "b"); a.Level() != SellerLevelNew {
		t.Fatalf("restored level: %+v", a)
	}
	if run := promote(t, st, t0.Add(10*day)); len(run.Promoted) != 1 || run.Promoted[0].SellerAccountID != "b" {
		t.Fatalf("restored window: %+v", run)
	}
	// Freezes inside an established seller's window that were unfrozen with
	// restore do not block trusted; a current freeze does.
	accrueT(t, st, "b", "o", "r-b2", 150_000_000, t0.Add(10*day))
	frz("b", "kb2", t0.Add(12*day))
	unf("b", "kb2", true, t0.Add(13*day))
	frz("b", "kb3", t0.Add(15*day))
	unf("b", "kb3", true, t0.Add(16*day))
	if run := promote(t, st, t0.Add(25*day)); len(run.Promoted) != 1 || run.Promoted[0].To != SellerLevelTrusted {
		t.Fatalf("restored freezes disqualified: %+v", run)
	}
	frz("a", "ka2", t0.Add(11*day))
	unf("a", "ka2", true, t0.Add(11*day+time.Hour))
	frz("a", "ka3", t0.Add(12*day))
	if run := promote(t, st, t0.Add(40*day)); len(run.Promoted) != 0 {
		t.Fatalf("frozen established promoted: %+v", run)
	}
}

func TestSellerPromotionRestoreKeepsPreFreezeDaysForRowlessSeller(t *testing.T) {
	st, t0 := openSLSeeded(t), allowanceTestNow
	ctx := context.Background()
	accrueT(t, st, "s", "o", "r1", 1_000_000, t0)
	_, err := st.FreezeSeller(ctx, SellerFreeze{SellerAccountID: "s", CaseID: "k", Reason: "report", Actor: SellerActorGateway}, false, t0.Add(6*day))
	nf(t, err)
	_, err = st.UnfreezeSeller(ctx, SellerUnfreeze{SellerAccountID: "s", CaseID: "k", RestoreTrustLevel: true}, t0.Add(6*day+12*time.Hour))
	nf(t, err)
	if run := promote(t, st, t0.Add(7*day)); len(run.Promoted) != 1 {
		t.Fatalf("restored seller lost its clean days: %+v", run)
	}
}

func TestSellerTrackChangeClearsPreFreezeLevel(t *testing.T) {
	st, t0 := openSLSeeded(t), allowanceTestNow
	ctx := context.Background()
	accrueT(t, st, "s", "o", "r1", 1_000_000, t0)
	promote(t, st, t0.Add(7*day))
	_, err := st.FreezeSeller(ctx, SellerFreeze{SellerAccountID: "s", CaseID: "k", Reason: "review", Actor: SellerActorOperator}, true, t0.Add(8*day))
	nf(t, err)
	for _, tr := range []string{SellerTrackPartner, SellerTrackOpen} {
		_, err = st.SetSellerTrack(ctx, SellerTrackChange{SellerAccountID: "s", Track: tr, Reason: "x"}, t0.Add(9*day))
		nf(t, err)
	}
	_, err = st.UnfreezeSeller(ctx, SellerUnfreeze{SellerAccountID: "s", CaseID: "k", RestoreTrustLevel: true}, t0.Add(10*day))
	nf(t, err)
	if a := acctOf(t, st, "s"); a.Level() != SellerLevelNew {
		t.Fatalf("restore undid the operator's track change: %+v", a)
	}
}

func TestSellerPromotionVoidRestartsWindow(t *testing.T) {
	st, t0 := openSLSeeded(t), allowanceTestNow
	ctx := context.Background()
	accrueT(t, st, "s", "o1", "r1", 1_000_000, t0)
	accrueT(t, st, "s", "o2", "r2", 1_000_000, t0)
	// A void case that found nothing to void restarts the window as well.
	accrueT(t, st, "n", "o1", "r3", 1_000_000, t0)
	_, err := st.VoidSellerEarnings(ctx, SellerVoidRequest{SellerAccountID: "n", CaseID: "k0", OfferID: "nope", Reason: "fraud case"}, t0.Add(4*day))
	nf(t, err)
	_, err = st.VoidSellerEarnings(ctx, SellerVoidRequest{SellerAccountID: "s", CaseID: "k", OfferID: "o2", Reason: "stolen key"}, t0.Add(3*day))
	nf(t, err)
	if run := promote(t, st, t0.Add(7*day)); len(run.Promoted) != 0 {
		t.Fatalf("void did not restart the window: %+v", run)
	}
	if run := promote(t, st, t0.Add(10*day)); len(run.Promoted) != 1 || run.Promoted[0].SellerAccountID != "s" {
		t.Fatalf("after restarted window: %+v", run)
	}
	if run := promote(t, st, t0.Add(11*day)); len(run.Promoted) != 1 || run.Promoted[0].SellerAccountID != "n" {
		t.Fatalf("empty void case: %+v", run)
	}
}

func TestSellerPromotionCleanWindowBackstop(t *testing.T) {
	st, t0 := openSLSeeded(t), allowanceTestNow
	ctx := context.Background()
	accrueT(t, st, "s", "o", "r1", 1_000_000, t0)
	// A freeze audit inside the window that no unfreeze handled blocks a move.
	_, err := st.db.ExecContext(ctx, `INSERT INTO seller_account_audit (seller_account_id,action,case_id,actor,reason,detail,created_at_utc) VALUES ('s','freeze','k','gateway','report','',?)`, formatSellerLedgerTime(t0.Add(day)))
	nf(t, err)
	if run := promote(t, st, t0.Add(8*day)); len(run.Promoted) != 0 {
		t.Fatalf("dirty window promoted: %+v", run)
	}
	_, err = st.db.ExecContext(ctx, `INSERT INTO seller_account_audit (seller_account_id,action,case_id,actor,reason,detail,created_at_utc) VALUES ('s','unfreeze','k','operator','false positive',?,?)`, sellerUnfreezeRestoredDetail, formatSellerLedgerTime(t0.Add(2*day)))
	nf(t, err)
	if run := promote(t, st, t0.Add(8*day)); len(run.Promoted) != 1 {
		t.Fatalf("restored freeze still dirty: %+v", run)
	}
}

func TestSellerPromotionUsesStoredPolicyAndSkipsBadSellers(t *testing.T) {
	st, t0 := openSLSeeded(t), allowanceTestNow
	ctx := context.Background()
	cfg := config.DefaultSellerLedgerConfig()
	cfg.Promotion.EstablishedAfterDays = 2
	_, err := st.SetSellerLedgerConfig(ctx, cfg)
	nf(t, err)
	for _, sa := range []string{"a", "b", "c"} {
		accrueT(t, st, sa, "o", "r-"+sa, 1_000_000, t0)
	}
	// A broken row for "b" fails that seller only.
	_, err = st.db.ExecContext(ctx, `INSERT INTO seller_accounts (seller_account_id,track,trust_level,level_changed_at_utc,level_reason,track_changed_at_utc,track_reason) VALUES ('b','open','new','not-a-time','x','x','x')`)
	nf(t, err)
	run, err := st.PromoteSellerLevels(ctx, t0.Add(2*day))
	if err == nil || run.Failed != 1 || len(run.Promoted) != 2 || run.Promoted[0].SellerAccountID != "a" || run.Promoted[1].SellerAccountID != "c" {
		t.Fatalf("pass: %+v %v", run, err)
	}
	// An invalid stored policy promotes nobody.
	_, err = st.db.ExecContext(ctx, `UPDATE seller_ledger_meta SET value='{}' WHERE key='policy'`)
	nf(t, err)
	accrueT(t, st, "d", "o", "r-d", 1_000_000, t0)
	if run, _ := st.PromoteSellerLevels(ctx, t0.Add(30*day)); len(run.Promoted) != 0 || !run.PolicyInvalid {
		t.Fatalf("invalid policy promoted: %+v", run)
	}
}
