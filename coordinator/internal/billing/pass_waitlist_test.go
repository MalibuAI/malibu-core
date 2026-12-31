package billing

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/config"
)

var lineT0 = time.Date(2027, 1, 2, 9, 0, 0, 0, time.UTC)

func openPassLineStore(t *testing.T, seats int) (*Store, config.PassPlanConfig) {
	t.Helper()
	store, cfg := openPassTestStore(t)
	cfg.Line.Enabled, cfg.Line.OffersEnabled = true, true
	cfg.Tiers.Pass.MaxActiveSubscribers, cfg.Tiers.PassPlus.MaxActiveSubscribers = seats, 0
	store.SetPassPlanConfig(cfg)
	aff := store.AffiliateConfig()
	aff.Enabled = true
	store.SetAffiliateConfig(aff)
	return store, cfg
}

func joinLine(t *testing.T, s *Store, acct string, facts PassWaitlistFacts, now time.Time) {
	t.Helper()
	if err := s.JoinPassWaitlist(context.Background(), acct, "pass", "", facts, now); err != nil {
		t.Fatalf("join %s: %v", acct, err)
	}
}

func fillLine(t *testing.T, s *Store, n int) {
	t.Helper()
	for i := 1; i <= n; i++ {
		joinLine(t, s, fmt.Sprintf("acct_%d", i), PassWaitlistFacts{Eligible: 1}, lineT0.Add(time.Duration(i)*time.Second))
	}
}

func inviteFriend(t *testing.T, s *Store, by, friend string, age time.Duration, eligible int, now time.Time) {
	t.Helper()
	code, err := s.passReferralCode(context.Background(), by, now)
	if err != nil || code == "" {
		t.Fatalf("code %q %v", code, err)
	}
	if _, ok, err := s.AttributeReferral(context.Background(), friend, 0, code, now, "test", now); err != nil || !ok {
		t.Fatalf("attribute %s: %v %v", friend, ok, err)
	}
	joinLine(t, s, friend, PassWaitlistFacts{Eligible: eligible, AccountCreatedAt: now.Add(-age)}, now)
}

func lineStatus(t *testing.T, s *Store, acct string, now time.Time) PassWaitlistStatus {
	t.Helper()
	st, err := s.GetPassWaitlistStatus(context.Background(), acct, PassWaitlistFacts{Eligible: -1}, now)
	if err != nil || len(st.Tiers) != 1 {
		t.Fatalf("status %s: %+v %v", acct, st, err)
	}
	return st
}

func buyPass(s *Store, acct, sub string, cents int64, now time.Time) error {
	_, _, err := s.CheckAndMintPassInvoice(context.Background(), PassInvoiceInput{
		InvoiceID: "in_" + sub, SubscriptionID: "sub_" + sub, AccountID: acct, CustomerID: "cus_" + sub, Tier: "pass",
		PaymentIntentID: "pi_" + sub, AmountCents: cents, PeriodStartMs: now.UnixMilli(), PeriodEndMs: now.Add(30 * 24 * time.Hour).UnixMilli(),
		Card: PassCardTelemetry{Fingerprint: "fp_" + sub, Funding: "credit"},
	}, now)
	return err
}

func TestPassLineMovesUpForNewFriends(t *testing.T) {
	s, _ := openPassLineStore(t, 0)
	fillLine(t, s, 64)
	now := lineT0.Add(time.Hour)
	if p := lineStatus(t, s, "acct_64", now).Tiers[0]; p.Position != 64 || p.Waiting != 64 {
		t.Fatalf("start %+v", p)
	}
	inviteFriend(t, s, "acct_64", "acct_f1", time.Minute, 1, now)
	if st := lineStatus(t, s, "acct_64", now); st.Tiers[0].Position != 54 || st.Friends != 1 || st.ReferralCode == "" {
		t.Fatalf("one friend %+v", st)
	}
	// An old account, or one that may not buy a Pass, is no new friend.
	inviteFriend(t, s, "acct_64", "acct_old", 48*time.Hour, 1, now)
	inviteFriend(t, s, "acct_64", "acct_nogh", time.Minute, 0, now)
	if st := lineStatus(t, s, "acct_64", now); st.Friends != 1 || st.Tiers[0].Position != 54 {
		t.Fatalf("not a friend %+v", st)
	}
	// It counts once GitHub is added, and only once.
	for range 2 {
		if _, err := s.GetPassWaitlistStatus(context.Background(), "acct_nogh", PassWaitlistFacts{Eligible: 1, AccountCreatedAt: now.Add(-time.Minute)}, now); err != nil {
			t.Fatal(err)
		}
	}
	if st := lineStatus(t, s, "acct_64", now); st.Friends != 2 || st.Tiers[0].Position != 44 {
		t.Fatalf("late friend %+v", st)
	}
	for i := range 6 {
		inviteFriend(t, s, "acct_64", fmt.Sprintf("acct_g%d", i), time.Minute, 1, now)
	}
	if st := lineStatus(t, s, "acct_64", now); st.Friends != 8 || st.Tiers[0].Position != 14 {
		t.Fatalf("five friends is the most: %+v", st)
	}
	if p := lineStatus(t, s, "acct_1", now).Tiers[0].Position; p != 1 {
		t.Fatalf("first in line is %d", p)
	}
}

func TestPassLineFriendOnUnlimitedGoesFirst(t *testing.T) {
	s, _ := openPassLineStore(t, 1)
	fillLine(t, s, 30)
	now := lineT0.Add(time.Hour)
	inviteFriend(t, s, "acct_30", "acct_f1", time.Minute, 1, now)
	pay := func(key string, credits int64) int64 {
		t.Helper()
		res, err := s.db.Exec(`INSERT INTO plan_fee_charges (account_id, tier, event_type, model, price_credits, funding, period_start_ms, period_end_ms, idempotency_key, created_at_utc)
VALUES ('acct_f1','unlimited','subscribe','m',?,'stripe_subscription',1,2,?,'2027-01-02T09:00:00Z')`, credits, key)
		if err != nil {
			t.Fatal(err)
		}
		id, _ := res.LastInsertId()
		return id
	}
	pay("trial", 1_000_000)
	s.passLines.drop()
	if st := lineStatus(t, s, "acct_30", now); st.Front || st.Tiers[0].Position != 20 {
		t.Fatalf("a trial is not a payment: %+v", st)
	}
	pay("full", 29_000_000)
	s.passLines.drop()
	if st := lineStatus(t, s, "acct_30", now); !st.Front || st.Tiers[0].Position != 1 {
		t.Fatalf("front %+v", st)
	}
	run, err := s.RunPassWaitlist(context.Background(), now)
	if err != nil || len(run.Offers) != 1 || run.Offers[0].AccountID != "acct_30" || run.Offers[0].Lane != passLaneFront {
		t.Fatalf("offer %+v %v", run, err)
	}
}

func TestChoosePassSeatsSharesSeats(t *testing.T) {
	line := make([]passLineEntry, 40)
	for i := range line {
		line[i] = passLineEntry{accountID: fmt.Sprint(i + 1), eligible: 1, base: i + 1}
	}
	for i := 35; i < 40; i++ {
		line[i].friends = 5
	}
	line[1].eligible = 0
	got := map[string]int{}
	var ids []string
	for _, o := range choosePassSeats(line, 10, 5, 10, 0, 0) {
		got[o.Lane]++
		ids = append(ids, o.AccountID)
	}
	if got[passLaneOrder] != 5 || got[passLaneMoved] != 5 || fmt.Sprint(ids) != "[1 36 3 37 4 38 5 39 6 40]" {
		t.Fatalf("%v %v", got, ids)
	}
	// Single seats alternate too.
	if o := choosePassSeats(line, 10, 5, 1, 3, 2); o[0].Lane != passLaneMoved {
		t.Fatalf("%+v", o)
	}
	if o := choosePassSeats(line[:1], 10, 5, 5, 0, 0); len(o) != 1 {
		t.Fatalf("%+v", o)
	}
}

func TestPassLineHoldsSeats(t *testing.T) {
	s, cfg := openPassLineStore(t, 1)
	ctx, price := context.Background(), cfg.Tiers.Pass.PriceCents
	fillLine(t, s, 3)
	now := lineT0.Add(time.Hour)
	precheck := func(acct string, at time.Time) error {
		_, err := s.PassCheckoutPrecheck(ctx, acct, "pass", "", at)
		return err
	}
	run := func(at time.Time) PassWaitlistRun {
		t.Helper()
		r, err := s.RunPassWaitlist(ctx, at)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	seatsLeft := func(at time.Time) int {
		t.Helper()
		e, err := s.PassPlanCatalogEntry(ctx, at)
		if err != nil {
			t.Fatal(err)
		}
		if e.Tiers[0].SoldOut != (e.Tiers[0].SeatsLeft == 0) || !e.WaitlistLine {
			t.Fatalf("catalog %+v", e)
		}
		return e.Tiers[0].SeatsLeft
	}
	// The seat is free, but people wait: nobody passes the line.
	if err := precheck("acct_new", now); !errors.Is(err, ErrPassSoldOut) || seatsLeft(now) != 0 {
		t.Fatalf("passed the line: %v", err)
	}
	if r := run(now); len(r.Offers) != 1 || r.Offers[0].AccountID != "acct_1" || r.Welcomed != 3 {
		t.Fatalf("%+v", r)
	}
	if r := run(now.Add(time.Minute)); len(r.Offers) != 0 || r.Welcomed != 0 {
		t.Fatalf("offered twice: %+v", r)
	}
	if err := precheck("acct_1", now); err != nil {
		t.Fatalf("offer refused: %v", err)
	}
	if err := precheck("acct_2", now); !errors.Is(err, ErrPassSoldOut) {
		t.Fatalf("%v", err)
	}
	if err := buyPass(s, "acct_2", "b", price, now); !errors.Is(err, ErrPassSoldOut) {
		t.Fatalf("paid for a held seat: %v", err)
	}
	st := lineStatus(t, s, "acct_1", now).Tiers[0]
	if st.State != PassLineOffered || st.OfferExpiresAtUTC != now.Add(48*time.Hour).Format(time.RFC3339) {
		t.Fatalf("%+v", st)
	}
	// After 48 hours no new card page opens, but an open one can still be paid.
	late := now.Add(48*time.Hour + time.Minute)
	if err := precheck("acct_1", late); !errors.Is(err, ErrPassSoldOut) {
		t.Fatalf("%v", err)
	}
	if r := run(late); r.Missed != 0 || len(r.Offers) != 0 {
		t.Fatalf("grace: %+v", r)
	}
	later := now.Add(49 * time.Hour)
	if r := run(later); r.Missed != 1 || len(r.Offers) != 1 || r.Offers[0].AccountID != "acct_2" {
		t.Fatalf("next person: %+v", r)
	}
	if err := buyPass(s, "acct_1", "a", price, later); !errors.Is(err, ErrPassSoldOut) {
		t.Fatalf("a missed seat was sold: %v", err)
	}
	if err := buyPass(s, "acct_2", "b", price, later); err != nil {
		t.Fatal(err)
	}
	if st := lineStatus(t, s, "acct_2", later).Tiers[0]; st.State != PassLineBought {
		t.Fatalf("%+v", st)
	}
	// Who missed a seat starts again at the end.
	joinLine(t, s, "acct_1", PassWaitlistFacts{Eligible: 1}, later)
	if st := lineStatus(t, s, "acct_1", later).Tiers[0]; st.Position != 2 || st.State != PassLineWaiting {
		t.Fatalf("%+v", st)
	}
	if r := run(later.Add(time.Minute)); len(r.Offers) != 0 {
		t.Fatalf("no seat is free: %+v", r)
	}
}

func TestPassLineOffIsUnchanged(t *testing.T) {
	s, cfg := openPassLineStore(t, 1)
	fillLine(t, s, 3)
	cfg.Line.Enabled = false
	s.SetPassPlanConfig(cfg)
	now := lineT0.Add(time.Hour)
	if r, err := s.RunPassWaitlist(context.Background(), now); err != nil || r.Welcomed+len(r.Offers) != 0 {
		t.Fatalf("%+v %v", r, err)
	}
	if n, err := s.ListPassWaitlistNotices(context.Background(), 0, 10, now); err != nil || len(n) != 0 {
		t.Fatalf("%+v %v", n, err)
	}
	if _, err := s.PassCheckoutPrecheck(context.Background(), "acct_new", "pass", "", now); err != nil {
		t.Fatal(err)
	}
	if err := buyPass(s, "acct_new", "n", cfg.Tiers.Pass.PriceCents, now); err != nil {
		t.Fatal(err)
	}
}

func TestPassLineSkipsWhoCannotBuy(t *testing.T) {
	s, _ := openPassLineStore(t, 1)
	joinLine(t, s, "acct_nogh", PassWaitlistFacts{Eligible: 0}, lineT0)
	joinLine(t, s, "acct_lock", PassWaitlistFacts{Eligible: 1}, lineT0.Add(time.Second))
	joinLine(t, s, "acct_unknown", PassWaitlistFacts{Eligible: -1}, lineT0.Add(2*time.Second))
	if _, err := s.LockPlanRenewal(context.Background(), "acct_lock", "pass", "operator", "period_end", "", "terms", lineT0); err != nil {
		t.Fatal(err)
	}
	r, err := s.RunPassWaitlist(context.Background(), lineT0.Add(time.Hour))
	if err != nil || len(r.Offers) != 1 || r.Offers[0].AccountID != "acct_unknown" {
		t.Fatalf("%+v %v", r, err)
	}
}

func TestPassWaitlistNotices(t *testing.T) {
	s, _ := openPassLineStore(t, 1)
	ctx, now := context.Background(), lineT0.Add(time.Hour)
	fillLine(t, s, 20)
	inviteFriend(t, s, "acct_20", "acct_f1", time.Minute, 1, now)
	if _, err := s.RunPassWaitlist(ctx, now); err != nil {
		t.Fatal(err)
	}
	list, err := s.ListPassWaitlistNotices(ctx, 0, 100, now)
	if err != nil {
		t.Fatal(err)
	}
	kinds := map[string]int{}
	for i, n := range list {
		kinds[n.Kind]++
		if i > 0 && n.ID <= list[i-1].ID {
			t.Fatal("not in order")
		}
		switch {
		case n.ReferralCode == "":
			t.Fatalf("no code: %+v", n)
		case n.Kind == "friend" && (n.AccountID != "acct_20" || n.Position != 9 || n.Friends != 1):
			t.Fatalf("%+v", n) // place 10 of 21, and the first person has a seat
		case n.Kind == "offer" && (n.AccountID != "acct_1" || n.OfferExpiresAtUTC == ""):
			t.Fatalf("%+v", n)
		}
	}
	// The person with the seat gets that email only.
	if kinds["friend"] != 1 || kinds["offer"] != 1 || kinds["joined"] != 20 {
		t.Fatalf("%v", kinds)
	}
	if list, err = s.ListPassWaitlistNotices(ctx, 0, 100, now.Add(4*24*time.Hour)); err != nil || len(list) != 0 {
		t.Fatalf("old notices: %d %v", len(list), err)
	}
}
