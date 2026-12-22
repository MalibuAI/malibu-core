package billing

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/config"
)

// openSLDefault opens a store with the launch seller ledger policy
// (72 h / 24 h / 0 h holds, $25 / $150 / $500 caps).
func openSLDefault(t *testing.T) *Store {
	t.Helper()
	st := newTestStripeBillingStore(t)
	_, err := st.SetSellerLedgerConfig(context.Background(), config.DefaultSellerLedgerConfig())
	nf(t, err)
	return st
}

func accrueT(t *testing.T, st *Store, sa, offer, req string, amt int64, at time.Time) {
	t.Helper()
	nf(t, st.withImmediateTx(context.Background(), func(c *sql.Conn) error {
		var id int64
		if err := c.QueryRowContext(context.Background(), `SELECT COALESCE(MAX(charge_id),0)+1 FROM seller_earnings`).Scan(&id); err != nil {
			return err
		}
		return accrueSellerEarningTx(context.Background(), c, id, "h_"+req, offer, req, sa, amt, at)
	}))
}

func level(a SellerAccount) string {
	if a.TrustLevel == nil {
		return "<nil>"
	}
	return *a.TrustLevel
}

func TestSellerHoldsFollowTrackAndLevelAtAccrual(t *testing.T) {
	st, ctx, t0 := openSLDefault(t), context.Background(), allowanceTestNow
	accrueT(t, st, "open1", "o", "r1", 5_000_000, t0)
	sum, err := st.GetSellerEarningsSummary(ctx, "open1", 10, t0)
	nf(t, err)
	if sum.Track != SellerTrackOpen || level(SellerAccount{TrustLevel: sum.TrustLevel}) != SellerLevelNew || sum.HoldWindowHours != 72 || sum.PendingCredits != 5_000_000 || sum.AvailableCredits != 0 {
		t.Fatalf("open summary: %+v", sum)
	}
	if sum.NextMatureAtUTC == nil || *sum.NextMatureAtUTC != formatSellerLedgerTime(t0.Add(72*time.Hour)) {
		t.Fatalf("next mature: %v", sum.NextMatureAtUTC)
	}
	// A later track change never rewrites an existing hold.
	_, err = st.SetSellerTrack(ctx, SellerTrackChange{SellerAccountID: "open1", Track: SellerTrackPartner, Reason: "signed"}, t0)
	nf(t, err)
	accrueT(t, st, "open1", "o", "r2", 2_000_000, t0)
	sum, err = st.GetSellerEarningsSummary(ctx, "open1", 10, t0.Add(time.Minute))
	nf(t, err)
	if sum.HoldWindowHours != 0 || sum.TrustLevel != nil || sum.AvailableCredits != 2_000_000 || sum.PendingCredits != 5_000_000 {
		t.Fatalf("partner summary: %+v", sum)
	}
	sum, err = st.GetSellerEarningsSummary(ctx, "open1", 10, t0.Add(72*time.Hour))
	nf(t, err)
	if sum.AvailableCredits != 7_000_000 || sum.PendingCredits != 0 || sum.NextMatureAtUTC != nil {
		t.Fatalf("matured: %+v", sum)
	}
	// Established hold is 24 h.
	nf(t, st.withImmediateTx(ctx, func(c *sql.Conn) error {
		if err := ensureSellerAccountRowTx(ctx, c, "est", formatSellerLedgerTime(t0), "t"); err != nil {
			return err
		}
		_, err := c.ExecContext(ctx, `UPDATE seller_accounts SET trust_level='established' WHERE seller_account_id='est'`)
		return err
	}))
	accrueT(t, st, "est", "o", "r3", 1_000_000, t0)
	if s2, _ := st.GetSellerEarningsSummary(ctx, "est", 1, t0.Add(24*time.Hour)); s2.AvailableCredits != 1_000_000 || s2.HoldWindowHours != 24 {
		t.Fatalf("established: %+v", s2)
	}
}

func TestSellerPayoutCapByLevelOverrideAndPartner(t *testing.T) {
	pol, err := sellerLedgerPolicyTx(context.Background(), openSLDefault(t).db)
	nf(t, err)
	cap := int64(77)
	for _, tc := range []struct {
		a    SellerAccount
		want int64
	}{
		{SellerAccount{Track: SellerTrackOpen, TrustLevel: strPtr(SellerLevelNew)}, 25_000_000},
		{SellerAccount{Track: SellerTrackOpen, TrustLevel: strPtr(SellerLevelEstablished)}, 150_000_000},
		{SellerAccount{Track: SellerTrackOpen, TrustLevel: strPtr(SellerLevelTrusted)}, 500_000_000},
		{SellerAccount{Track: SellerTrackPartner}, DefaultMaxSellerPayoutPerSeller24hCredits},
		{SellerAccount{Track: SellerTrackPartner, PayoutCap24hCredits: &cap}, 77},
		{SellerAccount{Track: SellerTrackOpen, TrustLevel: strPtr(SellerLevelNew), PayoutCap24hCredits: &cap}, 77},
	} {
		if got := sellerPayoutCap24hFor(pol, tc.a, DefaultMaxSellerPayoutPerSeller24hCredits); got != tc.want {
			t.Fatalf("%+v: got %d want %d", tc.a, got, tc.want)
		}
	}
}

func TestSellerTrackChangesAndOverride(t *testing.T) {
	st, ctx, t0 := openSLDefault(t), context.Background(), allowanceTestNow
	_, err := st.SetSellerTrack(ctx, SellerTrackChange{SellerAccountID: "s", Track: "vip", Reason: "x"}, t0)
	we(t, err, ErrSellerTrackInvalid)
	_, err = st.SetSellerTrack(ctx, SellerTrackChange{SellerAccountID: "s", Track: SellerTrackPartner}, t0)
	we(t, err, ErrSellerLedgerInvalid)
	c := int64(9_000_000)
	a, err := st.SetSellerTrack(ctx, SellerTrackChange{SellerAccountID: "s", Track: SellerTrackPartner, PayoutCap24hCredits: &c, Reason: "deal"}, t0)
	nf(t, err)
	if a.Track != SellerTrackPartner || a.TrustLevel != nil || a.PayoutCap24hCredits == nil || *a.PayoutCap24hCredits != c || a.TrackReason != "deal" {
		t.Fatalf("partner: %+v", a)
	}
	t1 := t0.Add(time.Hour)
	a, err = st.SetSellerTrack(ctx, SellerTrackChange{SellerAccountID: "s", Track: SellerTrackOpen, Reason: "ended"}, t1)
	nf(t, err)
	// A demotion drops the partner's override unless the operator sets one.
	if level(a) != SellerLevelNew || a.LevelChangedAtUTC != formatSellerLedgerTime(t1) || a.PayoutCap24hCredits != nil {
		t.Fatalf("open drops override, level new: %+v", a)
	}
	c2 := int64(40_000_000)
	a, err = st.SetSellerTrack(ctx, SellerTrackChange{SellerAccountID: "s", Track: SellerTrackOpen, PayoutCap24hCredits: &c2, Reason: "raise"}, t1)
	nf(t, err)
	if a.PayoutCap24hCredits == nil || *a.PayoutCap24hCredits != c2 {
		t.Fatalf("open override set: %+v", a)
	}
	// Omitted on the same track keeps it; 0 clears it.
	a, err = st.SetSellerTrack(ctx, SellerTrackChange{SellerAccountID: "s", Track: SellerTrackOpen, Reason: "note"}, t1)
	nf(t, err)
	if a.PayoutCap24hCredits == nil {
		t.Fatalf("override kept on same track: %+v", a)
	}
	zero := int64(0)
	a, err = st.SetSellerTrack(ctx, SellerTrackChange{SellerAccountID: "s", Track: SellerTrackOpen, PayoutCap24hCredits: &zero, Reason: "clear"}, t1)
	nf(t, err)
	if a.PayoutCap24hCredits != nil {
		t.Fatalf("override not cleared: %+v", a)
	}
}

// TestSellerWithdrawLevelCapAndAllAvailable drives RequestSellerPayout into
// the $25 level cap: "all available" pays up to what the cap leaves, and an
// explicit amount above it is refused.
func TestSellerWithdrawLevelCapAndAllAvailable(t *testing.T) {
	st, t0 := openSL(t, false), allowanceTestNow
	v := &stubSTV{block: 100}
	req := func(sa string, amt int64, at time.Time) (SellerPayout, error) {
		return st.RequestSellerPayout(context.Background(), SellerPayoutRequest{SellerAccountID: sa, TreasuryAddress: testTr, AmountCredits: amt, Verifier: v, Now: at})
	}
	accrueT(t, st, "s-new", "o", "r1", 40_000_000, t0)
	mb(t, st, "s-new", tA("3"), t0)
	// An explicit amount above the $25 level cap is refused.
	_, err := req("s-new", 30_000_000, t0)
	we(t, err, ErrSellerPayoutVelocityExceeded)
	// "All available" pays what the cap leaves instead of refusing.
	p, err := req("s-new", 0, t0)
	nf(t, err)
	if p.AmountCredits != 25_000_000 {
		t.Fatalf("all available under the $25 cap: %+v", p)
	}
	mx(t, st, `UPDATE seller_payouts SET status='paid' WHERE payout_id=?`, p.PayoutID)
	// Cap used up: "all available" is a velocity refusal, not a minimum one.
	_, err = req("s-new", 0, t0.Add(time.Hour))
	we(t, err, ErrSellerPayoutVelocityExceeded)
}

func TestSellerPartnerSeedAppliesOnce(t *testing.T) {
	st, ctx, t0 := openSLDefault(t), context.Background(), allowanceTestNow
	// Unset list: nothing seeded, no marker written, before or after the
	// ledger knows sellers, so setting the list later still applies it.
	for i := 0; i < 2; i++ {
		res, err := st.SeedSellerPartnerTracks(ctx, nil, false, t0)
		nf(t, err)
		if res.Applied || !res.Pending {
			t.Fatalf("unset seed: %+v", res)
		}
		accrueT(t, st, []string{"known", "p1"}[i], "o", []string{"r0", "r1"}[i], 1_000_000, t0)
	}
	// An operator track set before the seed is kept (DO NOTHING).
	_, err := st.SetSellerTrack(ctx, SellerTrackChange{SellerAccountID: "p2", Track: SellerTrackOpen, Reason: "demoted"}, t0)
	nf(t, err)
	res, err := st.SeedSellerPartnerTracks(ctx, []string{"p1", "p2"}, true, t0)
	nf(t, err)
	if !res.Applied || len(res.LedgerPartners) != 1 || res.LedgerPartners[0] != "p1" || len(res.UnknownSeedIDs) != 1 || res.UnknownSeedIDs[0] != "p2" {
		t.Fatalf("seed: %+v", res)
	}
	if a, _ := st.GetSellerAccount(ctx, "known"); a.Track != SellerTrackOpen || !a.exists || a.TrackReason == "" {
		t.Fatalf("known seller: %+v", a)
	}
	// Applied once: later boots, configured or not, change nothing.
	for _, configured := range []bool{true, false} {
		res, err = st.SeedSellerPartnerTracks(ctx, []string{"p1", "p2", "p3"}, configured, t0)
		nf(t, err)
		if res.Applied || res.Pending || len(res.LedgerPartners) != 1 || res.LedgerPartners[0] != "p1" {
			t.Fatalf("reseed configured=%v: %+v", configured, res)
		}
	}
	snaps, err := st.ListSellerAccountSnapshots(ctx)
	nf(t, err)
	if len(snaps) != 3 {
		t.Fatalf("snapshots: %+v", snaps)
	}
}

func TestSellerLedgerPolicyStoredInLedgerDB(t *testing.T) {
	st, ctx, t0 := openSLDefault(t), context.Background(), allowanceTestNow
	accrueT(t, st, "s", "o", "r1", 1_000_000, t0)
	cfg := config.DefaultSellerLedgerConfig()
	cfg.HoldHours.New, cfg.PayoutCap24hCredits.New = 6, 7_000_000
	w, err := st.SetSellerLedgerConfig(ctx, cfg)
	nf(t, err)
	if !w.Changed || w.Previous == "" || w.PreviousInvalid {
		t.Fatalf("policy write: %+v", w)
	}
	if w2, err := newUnmigratedStore(st.db).SetSellerLedgerConfig(ctx, cfg); err != nil || w2.Changed {
		t.Fatalf("same policy rewrite: %+v %v", w2, err)
	}
	// A second colour on the same database reads the same policy.
	other := newUnmigratedStore(st.db)
	pol, err := other.SellerLedgerPublicConfig(ctx)
	nf(t, err)
	if pol.HoldHours.New != 6 || pol.PayoutCap24hCredits.New != 7_000_000 {
		t.Fatalf("shared policy: %+v", pol)
	}
	accrueT(t, other, "s", "o", "r2", 2_000_000, t0)
	sum, err := st.GetSellerEarningsSummary(ctx, "s", 5, t0.Add(6*time.Hour))
	nf(t, err)
	// The 72 h hold set at the first accrual is not rewritten by the new policy.
	if sum.AvailableCredits != 2_000_000 || sum.PendingCredits != 1_000_000 || sum.HoldWindowHours != 6 || sum.PayoutCap24h != 7_000_000 {
		t.Fatalf("policy summary: %+v", sum)
	}
	// A corrupt or invalid stored policy reads as the strictest defaults
	// and withdraw fails closed until the row is rewritten.
	mb(t, st, "s", tA("3"), t0)
	for _, bad := range []string{`{`, `{"hold_hours":{"new":-1,"established":24,"trusted":0},"payout_cap_24h_credits":{"new":1,"established":1,"trusted":1}}`} {
		mx(t, st, `UPDATE seller_ledger_meta SET value=? WHERE key='policy'`, bad)
		if pol, err := st.SellerLedgerPublicConfig(ctx); err != nil || !pol.invalid || pol.HoldHours.Trusted != 72 || pol.PayoutCap24hCredits.Trusted != 25_000_000 {
			t.Fatalf("bad policy %q: %+v %v", bad, pol, err)
		}
		_, err := st.RequestSellerPayout(ctx, SellerPayoutRequest{SellerAccountID: "s", TreasuryAddress: testTr, AmountCredits: 1_000_000, Verifier: &stubSTV{block: 1}, Now: t0.Add(100 * time.Hour)})
		we(t, err, ErrSellerAccountsUnavailable)
	}
}
