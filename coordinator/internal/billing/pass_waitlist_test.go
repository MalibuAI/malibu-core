package billing

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/config"
)

// lineStep is when the line's step begins after a sale opens.
const lineStep = 24*time.Hour + passOfferPayGrace

var lineT0 = time.Date(2027, 1, 2, 9, 0, 0, 0, time.UTC)

func openPassLineStore(t *testing.T, seats int) (*Store, config.PassPlanConfig) {
	t.Helper()
	store, cfg := openPassTestStore(t)
	cfg.Line.Enabled = true
	cfg.Tiers.Pass.MaxActiveSubscribers, cfg.Tiers.PassPlus.MaxActiveSubscribers = seats, 0
	store.SetPassPlanConfig(cfg)
	aff := store.AffiliateConfig()
	aff.Enabled = true
	store.SetAffiliateConfig(aff)
	return store, cfg
}

// planSale plans a sale of tier pass that starts at start.
func planSale(s *Store, waitlist, open int, start time.Time) {
	cfg := s.PassPlanConfig()
	cfg.Line.Sale.StartsAt = start.Format(time.RFC3339)
	cfg.Line.Sale.Pass = config.PassSaleSeats{WaitlistSeats: waitlist, OpenSeats: open}
	s.SetPassPlanConfig(cfg)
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
	s.passLines.drop()
	s.passBoardCached.drop()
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
	// Without the check there is no number, and the joining date is kept.
	joinLine(t, s, "acct_early", PassWaitlistFacts{Eligible: 0}, lineT0)
	before := lineStatus(t, s, "acct_1", now).Tiers[0]
	if st := lineStatus(t, s, "acct_early", now); st.Tiers[0].Position != 0 || st.Tiers[0].Waiting != before.Waiting || st.Eligible == nil || *st.Eligible {
		t.Fatalf("a number before the check: %+v", st)
	}
	if _, err := s.GetPassWaitlistStatus(context.Background(), "acct_early", PassWaitlistFacts{Eligible: 1}, now); err != nil {
		t.Fatal(err)
	}
	if p := lineStatus(t, s, "acct_early", now).Tiers[0].Position; p != 1 {
		t.Fatalf("joining date lost: %d", p)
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
}

func runLine(t *testing.T, s *Store, at time.Time) PassWaitlistRun {
	t.Helper()
	r, err := s.RunPassWaitlist(context.Background(), at)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func openPage(s *Store, acct string, at time.Time) error {
	_, err := s.PassCheckoutPrecheck(context.Background(), acct, "pass", "", at)
	return err
}

func passCatalogTier(t *testing.T, s *Store, at time.Time) PassPlanCatalogTier {
	t.Helper()
	e, err := s.PassPlanCatalogEntry(context.Background(), at)
	if err != nil {
		t.Fatal(err)
	}
	if e.Tiers[0].SoldOut != (e.Tiers[0].SeatsLeft == 0) || !e.WaitlistLine {
		t.Fatalf("catalog %+v", e)
	}
	return e.Tiers[0]
}

func wantSoldOut(t *testing.T, what string, err error) {
	t.Helper()
	if !errors.Is(err, ErrPassSoldOut) {
		t.Fatalf("%s: %v", what, err)
	}
}

func noErr(t *testing.T, what string, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("%s: %v", what, err)
	}
}

func TestPassSaleRunsInThreeSteps(t *testing.T) {
	s, cfg := openPassLineStore(t, 5)
	price := cfg.Tiers.Pass.PriceCents
	fillLine(t, s, 5)
	joinLine(t, s, "acct_nogh", PassWaitlistFacts{Eligible: 0}, lineT0)
	start := lineT0.Add(time.Hour)

	// Without a sale nothing is sold, although seats are free.
	if r := runLine(t, s, start); len(r.Offers)+len(r.Sales) != 0 {
		t.Fatalf("%+v", r)
	}
	wantSoldOut(t, "no sale", openPage(s, "acct_1", start))
	planSale(s, 3, 2, start)
	early := start.Add(-time.Minute)
	if r := runLine(t, s, early); len(r.Offers)+len(r.Sales) != 0 {
		t.Fatalf("%+v", r)
	}
	if c := passCatalogTier(t, s, early); c.SeatsLeft != 0 || c.Sale == nil || c.Sale.Phase != PassSalePlanned || c.Sale.Seats != 5 || c.Sale.WaitlistSeats != 3 ||
		c.Sale.OpenStartsAtUTC != start.Add(lineStep+24*time.Hour).Format(time.RFC3339) {
		t.Fatalf("%+v %+v", c, c.Sale)
	}

	// 1. The first three numbers have a seat each, in any order of payment.
	if r := runLine(t, s, start); len(r.Sales) != 1 || r.Sales[0] != (PassSaleOpened{Tier: "pass", Seats: 5, LineSeats: 3, Planned: 5}) || len(r.Offers) != 3 || r.Offers[2].AccountID != "acct_3" {
		t.Fatalf("%+v", r)
	}
	if r := runLine(t, s, start.Add(time.Minute)); len(r.Offers)+len(r.Sales) != 0 {
		t.Fatalf("twice: %+v", r)
	}
	ends := start.Add(24 * time.Hour)
	if st := lineStatus(t, s, "acct_3", start).Tiers[0]; !st.CanBuy || !st.Guaranteed || st.BuyUntilUTC != ends.Format(time.RFC3339) {
		t.Fatalf("%+v", st)
	}
	if st := lineStatus(t, s, "acct_4", start).Tiers[0]; st.CanBuy || st.Position != 1 {
		t.Fatalf("%+v", st)
	}
	for _, acct := range []string{"acct_4", "acct_new", "acct_nogh"} {
		wantSoldOut(t, acct, openPage(s, acct, start))
		wantSoldOut(t, "pay "+acct, buyPass(s, acct, acct, price, start))
	}
	if c := passCatalogTier(t, s, start); c.SeatsLeft != 0 || c.Sale.Phase != PassSaleGuaranteed || c.Sale.WaitlistSeatsLeft != 3 {
		t.Fatalf("%+v %+v", c, c.Sale)
	}
	noErr(t, "page 3", openPage(s, "acct_3", start))
	noErr(t, "pay 3", buyPass(s, "acct_3", "3", price, ends.Add(-time.Minute)))

	// 2. The whole line may buy the two waitlist seats that are left.
	ends = start.Add(lineStep)
	noErr(t, "before the job", openPage(s, "acct_4", ends))
	if r := runLine(t, s, ends); r.Missed != 2 || len(r.Offers) != 0 {
		t.Fatalf("%+v", r)
	}
	if st := lineStatus(t, s, "acct_5", ends).Tiers[0]; !st.CanBuy || st.Guaranteed || st.Position != 2 || st.BuyUntilUTC != start.Add(lineStep+24*time.Hour).Format(time.RFC3339) {
		t.Fatalf("%+v", st)
	}
	// Who let the seat go is at the end, and can still buy in this sale.
	if st := lineStatus(t, s, "acct_1", ends).Tiers[0]; !st.CanBuy || st.Position != 3 || st.State != PassLineWaiting {
		t.Fatalf("%+v", st)
	}
	wantSoldOut(t, "not in line", openPage(s, "acct_new", ends))
	wantSoldOut(t, "no check", openPage(s, "acct_nogh", ends))
	joinLine(t, s, "acct_new", PassWaitlistFacts{Eligible: 1}, ends)
	noErr(t, "joined now", openPage(s, "acct_new", ends))
	noErr(t, "pay 5", buyPass(s, "acct_5", "5", price, ends))
	if c := passCatalogTier(t, s, ends); c.SeatsLeft != 0 || c.Sale.Phase != PassSaleLine || c.Sale.WaitlistSeatsLeft != 1 {
		t.Fatalf("%+v %+v", c, c.Sale)
	}

	// 3. The waitlist seats are sold, so the open sale starts early.
	noErr(t, "pay 1", buyPass(s, "acct_1", "1", price, ends))
	if c := passCatalogTier(t, s, ends); c.SeatsLeft != 2 || c.Sale.Phase != PassSaleOpen {
		t.Fatalf("%+v %+v", c, c.Sale)
	}
	noErr(t, "open page", openPage(s, "acct_x", ends))
	noErr(t, "open x", buyPass(s, "acct_x", "x", price, ends))
	noErr(t, "open y", buyPass(s, "acct_y", "y", price, ends))
	wantSoldOut(t, "last seat", buyPass(s, "acct_z", "z", price, ends))
	if c := passCatalogTier(t, s, ends); c.Sale != nil || c.SeatsLeft != 0 {
		t.Fatalf("%+v", c)
	}
	// A seat that becomes free waits for the next sale.
	if _, err := s.db.Exec(`UPDATE pass_subscriptions SET status = 'revoked' WHERE account_id = 'acct_x'`); err != nil {
		t.Fatal(err)
	}
	later := ends.Add(24 * time.Hour)
	runLine(t, s, later)
	wantSoldOut(t, "freed seat", openPage(s, "acct_z", later))
	planSale(s, 70, 30, later)
	if r := runLine(t, s, later); len(r.Sales) != 1 || r.Sales[0] != (PassSaleOpened{Tier: "pass", Seats: 1, LineSeats: 1, Planned: 100}) || len(r.Offers) != 1 || r.Offers[0].AccountID != "acct_4" {
		t.Fatalf("next sale: %+v", r)
	}
}

func TestPassSaleOpensAfterTheLinesTime(t *testing.T) {
	s, _ := openPassLineStore(t, 10)
	fillLine(t, s, 1)
	planSale(s, 7, 3, lineT0)
	start := lineT0.Add(time.Minute)
	if r := runLine(t, s, start); len(r.Offers) != 1 {
		t.Fatalf("%+v", r)
	}
	// Seats nobody was there for wait for people who join or pass the check now.
	wantSoldOut(t, "reserved", openPage(s, "acct_x", start))
	joinLine(t, s, "acct_late", PassWaitlistFacts{Eligible: 1}, start)
	if r := runLine(t, s, start.Add(20*time.Hour)); len(r.Offers) != 1 || r.Offers[0].AccountID != "acct_late" {
		t.Fatalf("%+v", r)
	}
	// It had only four hours, so it keeps its place; the first person does not.
	runLine(t, s, start.Add(lineStep))
	if a, b := lineStatus(t, s, "acct_late", start.Add(lineStep)).Tiers[0], lineStatus(t, s, "acct_1", start.Add(lineStep)).Tiers[0]; a.Position != 1 || b.Position != 2 {
		t.Fatalf("%+v %+v", a, b)
	}
	open := start.Add(lineStep + 24*time.Hour)
	wantSoldOut(t, "a minute early", openPage(s, "acct_x", open.Add(-time.Minute)))
	noErr(t, "open", openPage(s, "acct_x", open))
	if c := passCatalogTier(t, s, open); c.SeatsLeft != 10 {
		t.Fatalf("%+v", c)
	}
	// Without starts_at the sale is over, but a card page that is open can be paid.
	planSale(s, 7, 3, open)
	cfg := s.PassPlanConfig()
	cfg.Line.Sale.StartsAt = ""
	s.SetPassPlanConfig(cfg)
	wantSoldOut(t, "stopped", openPage(s, "acct_x", open))
	noErr(t, "open page paid", buyPass(s, "acct_x", "x", cfg.Tiers.Pass.PriceCents, open))
}

func TestPassSaleInviteCodeTakesAnOpenSeat(t *testing.T) {
	s, cfg := openPassLineStore(t, 2)
	ctx := context.Background()
	fillLine(t, s, 2)
	cfg = s.PassPlanConfig()
	cfg.ReputationGate.InviteCodesEnabled = true
	s.SetPassPlanConfig(cfg)
	planSale(s, 1, 1, lineT0)
	now := lineT0.Add(time.Minute)
	runLine(t, s, now)
	seat := func(invited bool) (passSeat, error) {
		return passSeatQ(ctx, s.db, s.PassPlanConfig(), "acct_inv", "pass", 0, 2, true, invited, now.UnixMilli())
	}
	_, err := seat(false)
	wantSoldOut(t, "no code", err)
	got, err := seat(true)
	if err != nil || got.lane != passSeatInvite {
		t.Fatalf("%+v %v", got, err)
	}
	if _, err := s.db.Exec(`INSERT INTO pass_sale_purchases (sale_id, account_id, lane, created_at_ms) VALUES (?, 'acct_i', 'invite', 1)`, got.saleID); err != nil {
		t.Fatal(err)
	}
	_, err = seat(true)
	wantSoldOut(t, "open seats are gone", err)
}

func TestPassLineOffIsUnchanged(t *testing.T) {
	s, cfg := openPassLineStore(t, 1)
	fillLine(t, s, 3)
	cfg.Line.Enabled = false
	s.SetPassPlanConfig(cfg)
	now := lineT0.Add(time.Hour)
	if r := runLine(t, s, now); r.Queued+len(r.Offers) != 0 {
		t.Fatalf("%+v", r)
	}
	if n, err := s.ListPassWaitlistNotices(context.Background(), false, 0, 10, now); err != nil || len(n) != 0 {
		t.Fatalf("%+v %v", n, err)
	}
	noErr(t, "page", openPage(s, "acct_new", now))
	noErr(t, "pay", buyPass(s, "acct_new", "n", cfg.Tiers.Pass.PriceCents, now))
}

// A seat is taken back from who cannot buy any more, and goes to the next person.
func TestPassSaleTakesSeatBack(t *testing.T) {
	s, _ := openPassLineStore(t, 1)
	joinLine(t, s, "acct_lock", PassWaitlistFacts{Eligible: 1}, lineT0.Add(-time.Minute))
	fillLine(t, s, 2)
	lock := func(acct string) {
		t.Helper()
		if _, err := s.LockPlanRenewal(context.Background(), acct, "pass", "operator", "period_end", "", "terms", lineT0); err != nil {
			t.Fatal(err)
		}
	}
	lock("acct_lock")
	planSale(s, 1, 0, lineT0)
	now := lineT0.Add(time.Minute)
	if r := runLine(t, s, now); len(r.Offers) != 1 || r.Offers[0].AccountID != "acct_1" {
		t.Fatalf("%+v", r)
	}
	if _, err := s.GetPassWaitlistStatus(context.Background(), "acct_1", PassWaitlistFacts{Eligible: 0}, now); err != nil {
		t.Fatal(err)
	}
	if r := runLine(t, s, now); r.Missed != 0 || len(r.Offers) != 1 || r.Offers[0].AccountID != "acct_2" {
		t.Fatalf("%+v", r)
	}
	if _, err := s.GetPassWaitlistStatus(context.Background(), "acct_1", PassWaitlistFacts{Eligible: 1}, now); err != nil {
		t.Fatal(err)
	}
	if st := lineStatus(t, s, "acct_1", now).Tiers[0]; st.State != PassLineWaiting || st.Position != 2 {
		t.Fatalf("place lost: %+v", st) // behind acct_lock only
	}
}

func TestPassSaleKeepsSeatOfALateRenewal(t *testing.T) {
	s, cfg := openPassLineStore(t, 1)
	planSale(s, 0, 1, lineT0)
	runLine(t, s, lineT0)
	noErr(t, "buy", buyPass(s, "acct_sub", "s", cfg.Tiers.Pass.PriceCents, lineT0))
	fillLine(t, s, 1)
	joinLine(t, s, "acct_sub", PassWaitlistFacts{Eligible: 1}, lineT0)
	end := lineT0.Add(30 * 24 * time.Hour)
	planSale(s, 1, 0, end)
	if r := runLine(t, s, end.Add(20*time.Second)); len(r.Sales)+len(r.Offers) != 0 {
		t.Fatalf("sold the seat of a renewal: %+v", r)
	}
	// Without a renewal the seat is sold after the grace.
	if r := runLine(t, s, end.Add(passRenewalGrace+time.Minute)); len(r.Offers) != 1 || r.Offers[0].AccountID != "acct_sub" {
		t.Fatalf("%+v", r)
	}
	if passRenewalGraceMsSQL != fmt.Sprint(passRenewalGrace.Milliseconds()) {
		t.Fatal("the two forms of the renewal grace differ")
	}
}

// A guaranteed seat is good even if the tier is full in the meantime.
func TestPassSaleGuaranteeSurvivesFullTier(t *testing.T) {
	s, cfg := openPassLineStore(t, 1)
	fillLine(t, s, 2)
	planSale(s, 1, 0, lineT0)
	runLine(t, s, lineT0)
	full := s.PassPlanConfig()
	full.Tiers.Pass.MaxActiveSubscribers = 0
	s.SetPassPlanConfig(full)
	now := lineT0.Add(time.Hour)
	noErr(t, "page", openPage(s, "acct_1", now))
	wantSoldOut(t, "no seat", openPage(s, "acct_2", now))
	noErr(t, "pay", buyPass(s, "acct_1", "1", cfg.Tiers.Pass.PriceCents, now))
}

// Who could not buy when the time was over keeps the place, also if the job ran late.
func TestPassSaleIneligibleKeepsPlaceWhenJobIsLate(t *testing.T) {
	s, _ := openPassLineStore(t, 1)
	ctx := context.Background()
	fillLine(t, s, 3)
	planSale(s, 1, 0, lineT0)
	runLine(t, s, lineT0)
	later := lineT0.Add(26 * time.Hour)
	for i, eligible := range []int{0, 1} {
		if _, err := s.GetPassWaitlistStatus(ctx, "acct_1", PassWaitlistFacts{Eligible: eligible}, later.Add(time.Duration(i)*time.Minute)); err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			if r := runLine(t, s, later); r.Missed != 0 {
				t.Fatalf("%+v", r)
			}
		}
	}
	if st := lineStatus(t, s, "acct_1", later.Add(time.Hour)).Tiers[0]; st.Position != 1 {
		t.Fatalf("%+v", st)
	}
}

// A sale that the operator stops leaves free seats for invite codes, at the card
// page and at the payment alike.
func TestPassSaleStoppedLeavesSeatsForInvites(t *testing.T) {
	s, _ := openPassLineStore(t, 2)
	fillLine(t, s, 2)
	planSale(s, 1, 0, lineT0)
	runLine(t, s, lineT0)
	cfg := s.PassPlanConfig()
	cfg.Line.Sale.StartsAt = ""
	s.SetPassPlanConfig(cfg)
	now := lineT0.Add(time.Hour).UnixMilli()
	for _, page := range []bool{true, false} {
		if got, err := passSeatQ(context.Background(), s.db, cfg, "acct_inv", "pass", 0, 2, page, true, now); err != nil || got.saleID != 0 {
			t.Fatalf("page %v: %+v %v", page, got, err)
		}
		_, err := passSeatQ(context.Background(), s.db, cfg, "acct_2", "pass", 0, 2, page, false, now)
		wantSoldOut(t, "no code", err)
	}
}

// The catalog never announces more seats than are free, and a sale that cannot
// begin is reported.
func TestPassSaleLargerThanFreeSeats(t *testing.T) {
	s, _ := openPassLineStore(t, 3)
	planSale(s, 5, 5, lineT0.Add(time.Hour))
	info, _, err := passSaleInfo(context.Background(), s.db, s.PassPlanConfig(), "pass", 3, lineT0.UnixMilli())
	if err != nil || info.Seats != 3 || info.WaitlistSeats != 3 || info.WaitlistSeatsLeft != 3 {
		t.Fatalf("%+v %v", info, err)
	}
	now := lineT0.Add(time.Hour)
	cfg := s.PassPlanConfig()
	cfg.Tiers.Pass.MaxActiveSubscribers = 0
	s.SetPassPlanConfig(cfg)
	if r := runLine(t, s, now); len(r.Sales) != 0 || len(r.States) != 1 || r.States[0].Phase != PassSaleWaiting {
		t.Fatalf("%+v", r)
	}
	cfg.Tiers.Pass.MaxActiveSubscribers = 3
	s.SetPassPlanConfig(cfg)
	if r := runLine(t, s, now); len(r.Sales) != 1 || r.Sales[0].Seats != 3 || r.Sales[0].Planned != 10 || r.States[0].Phase != PassSaleGuaranteed {
		t.Fatalf("%+v", r)
	}
}

// Who bought a Pass before the line existed does not get an old place back.
func TestPassWaitlistMarksEarlierBuyers(t *testing.T) {
	s, cfg := openPassLineStore(t, 3)
	ctx := context.Background()
	fillLine(t, s, 2)
	off := s.PassPlanConfig()
	off.Line.Enabled = false
	s.SetPassPlanConfig(off)
	noErr(t, "buy", buyPass(s, "acct_1", "1", cfg.Tiers.Pass.PriceCents, lineT0.Add(time.Hour)))
	if _, err := s.db.Exec(`UPDATE pass_waitlist SET state = 'waiting'`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(passBoughtBeforeSQL, lineT0.Add(2*time.Hour).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	for acct, want := range map[string]string{"acct_1": PassLineBought, "acct_2": PassLineWaiting} {
		rows, err := passWaitlistRowsQ(ctx, s.db, acct)
		if err != nil || len(rows) != 1 || rows[0].state != want {
			t.Fatalf("%s: %+v %v", acct, rows, err)
		}
	}
}

func TestPassWaitlistUnchecked(t *testing.T) {
	s, cfg := openPassLineStore(t, 1)
	ctx := context.Background()
	for i, e := range []int{1, 0, -1, 0} {
		joinLine(t, s, fmt.Sprintf("acct_%d", i), PassWaitlistFacts{Eligible: e}, lineT0)
	}
	first, err := s.ListPassWaitlistUnchecked(ctx, 0, 2)
	if err != nil || len(first) != 2 || first[0].AccountID != "acct_1" || first[1].AccountID != "acct_2" {
		t.Fatalf("%+v %v", first, err)
	}
	if rest, err := s.ListPassWaitlistUnchecked(ctx, first[1].ID, 2); err != nil || len(rest) != 1 || rest[0].AccountID != "acct_3" {
		t.Fatalf("%+v %v", rest, err)
	}
	cfg.Line.Enabled = false
	s.SetPassPlanConfig(cfg)
	if none, err := s.ListPassWaitlistUnchecked(ctx, 0, 2); err != nil || len(none) != 0 {
		t.Fatalf("%+v %v", none, err)
	}
}

func TestPassLineFriendsCountForOneSeat(t *testing.T) {
	s, _ := openPassLineStore(t, 1)
	fillLine(t, s, 30)
	now := lineT0.Add(time.Hour)
	inviteFriend(t, s, "acct_30", "acct_f1", time.Minute, 1, now)
	if _, err := s.db.Exec(`INSERT INTO plan_fee_charges (account_id, tier, event_type, model, price_credits, funding, period_start_ms, period_end_ms, idempotency_key, created_at_utc)
VALUES ('acct_f1','unlimited','subscribe','m',29000000,'stripe_subscription',1,2,'k','2027-01-02T09:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	planSale(s, 1, 0, now)
	if r := runLine(t, s, now); len(r.Offers) != 1 || r.Offers[0].AccountID != "acct_30" {
		t.Fatalf("%+v", r)
	}
	later := now.Add(lineStep)
	runLine(t, s, later)
	if st := lineStatus(t, s, "acct_30", later); st.Front || st.Friends != 0 || st.Tiers[0].Position != st.Tiers[0].Waiting {
		t.Fatalf("not at the end: %+v", st)
	}
	// Nor do they count in the other line, also when it is joined later.
	if err := s.JoinPassWaitlist(context.Background(), "acct_30", "pass_plus", "", PassWaitlistFacts{Eligible: -1}, later); err != nil {
		t.Fatal(err)
	}
	s.passLines.drop()
	st, err := s.GetPassWaitlistStatus(context.Background(), "acct_30", PassWaitlistFacts{Eligible: -1}, later)
	if err != nil || st.Front || st.Friends != 0 || len(st.Tiers) != 2 || st.Tiers[1].Position != 1 {
		t.Fatalf("%+v %v", st, err)
	}
	// A new friend moves the person up again.
	inviteFriend(t, s, "acct_30", "acct_f2", time.Minute, 1, later.Add(time.Minute))
	s.passLines.drop()
	if st, err = s.GetPassWaitlistStatus(context.Background(), "acct_30", PassWaitlistFacts{Eligible: -1}, later.Add(time.Minute)); err != nil || st.Friends != 1 {
		t.Fatalf("%+v %v", st, err)
	}
}

// One person can have a seat in both sales; buying one gives the other back.
func TestPassSaleBothTiers(t *testing.T) {
	s, cfg := openPassLineStore(t, 1)
	fillLine(t, s, 1)
	for i, acct := range []string{"acct_1", "acct_p"} {
		if err := s.JoinPassWaitlist(context.Background(), acct, "pass_plus", "", PassWaitlistFacts{Eligible: 1}, lineT0.Add(time.Duration(i)*time.Second)); err != nil {
			t.Fatal(err)
		}
	}
	planSale(s, 1, 0, lineT0)
	c := s.PassPlanConfig()
	c.Tiers.PassPlus.MaxActiveSubscribers = 1
	c.Line.Sale.PassPlus.WaitlistSeats = 1
	s.SetPassPlanConfig(c)
	if r := runLine(t, s, lineT0); len(r.Offers) != 2 || r.Offers[1] != (PassWaitlistOffer{"acct_1", "pass_plus"}) {
		t.Fatalf("%+v", r)
	}
	noErr(t, "buy", buyPass(s, "acct_1", "a", cfg.Tiers.Pass.PriceCents, lineT0))
	if r := runLine(t, s, lineT0.Add(time.Minute)); len(r.Offers) != 1 || r.Offers[0] != (PassWaitlistOffer{"acct_p", "pass_plus"}) {
		t.Fatalf("%+v", r)
	}
}

func TestPassWaitlistNotices(t *testing.T) {
	s, cfg := openPassLineStore(t, 3)
	ctx := context.Background()
	fillLine(t, s, 12)
	joinLine(t, s, "acct_nogh", PassWaitlistFacts{Eligible: 0}, lineT0)
	joinLine(t, s, "acct_unchecked", PassWaitlistFacts{Eligible: -1}, lineT0)
	list := func(sale bool, at time.Time) map[string][]PassWaitlistNotice {
		t.Helper()
		all, err := s.ListPassWaitlistNotices(ctx, sale, 0, 100, at)
		if err != nil {
			t.Fatal(err)
		}
		out := map[string][]PassWaitlistNotice{}
		for i, n := range all {
			if i > 0 && n.ID <= all[i-1].ID {
				t.Fatal("not in order")
			}
			// The check before each email reads the same notice by its ID.
			if one, err := s.ListPassWaitlistNotices(ctx, sale, n.ID-1, 1, at); err != nil || len(one) != 1 || one[0] != n {
				t.Fatalf("notice %+v read again: %+v %v", n, one, err)
			}
			out[n.Kind] = append(out[n.Kind], n)
		}
		return out
	}
	now := lineT0.Add(time.Hour)
	inviteFriend(t, s, "acct_12", "acct_f1", time.Minute, 1, now)
	runLine(t, s, now)
	got := list(false, now)
	if len(got["joined"]) != 13 || len(got["connect"]) != 1 || len(got["friend"]) != 1 {
		t.Fatalf("%+v", got)
	}
	if n := got["connect"][0]; n.AccountID != "acct_nogh" || n.Position != 0 {
		t.Fatalf("%+v", n)
	}
	if n := got["friend"][0]; n.AccountID != "acct_12" || n.Position != 2 || n.Friends != 1 || n.ReferralCode == "" {
		t.Fatalf("%+v", n)
	}
	if n := got["joined"][0]; n.AccountID != "acct_1" || n.Position != 1 || n.ReferralCode == "" {
		t.Fatalf("%+v", n)
	}
	// One reminder, three days after the first email, and no more.
	for i, want := range []int{0, 1, 1, 0} {
		at := now.Add([]time.Duration{71, 73, 100, 150}[i] * time.Hour)
		if i > 0 {
			runLine(t, s, at)
		}
		if at.Sub(now) > passWaitlistNoticeAge || i == 0 {
			if n := len(list(false, at)["connect"]); i > 0 && n != want {
				t.Fatalf("reminders after %s: %d", at.Sub(now), n)
			}
		}
	}
	// With GitHub added there is a number, so that email comes instead.
	start := now.Add(100 * time.Hour)
	if _, err := s.GetPassWaitlistStatus(ctx, "acct_nogh", PassWaitlistFacts{Eligible: 1}, start); err != nil {
		t.Fatal(err)
	}
	runLine(t, s, start)
	if got = list(false, start); len(got["connect"]) != 0 || len(got["joined"]) != 1 || got["joined"][0].AccountID != "acct_nogh" {
		t.Fatalf("%+v", got)
	}

	planSale(s, 2, 1, start)
	runLine(t, s, start)
	if got = list(true, start); len(got) != 1 || len(got["offer"]) != 2 || got["offer"][0].PriceCents != cfg.Tiers.Pass.PriceCents || got["offer"][0].BuyUntilUTC != start.Add(24*time.Hour).Format(time.RFC3339) {
		t.Fatalf("%+v", got)
	}
	second := start.Add(lineStep)
	if got = list(true, second); len(got) != 0 {
		t.Fatalf("ended offers: %+v", got)
	}
	runLine(t, s, second)
	if got = list(true, second); len(got) != 1 || len(got["line"]) != 14 || got["line"][0].BuyUntilUTC != start.Add(lineStep+24*time.Hour).Format(time.RFC3339) {
		t.Fatalf("%+v", got)
	}
	// Once the seats are gone, the notices that were not sent yet speak of the open
	// sale. They keep their IDs, so nobody gets two emails.
	ids := map[int64]bool{}
	for _, n := range got["line"] {
		ids[n.ID] = true
	}
	for _, a := range []string{"acct_5", "acct_6"} {
		noErr(t, "buy", buyPass(s, a, a, cfg.Tiers.Pass.PriceCents, second))
	}
	joinLine(t, s, "acct_last", PassWaitlistFacts{Eligible: 1}, second)
	runLine(t, s, second)
	if got = list(true, second); len(got) != 1 || len(got["open"]) != 13 || got["open"][0].BuyUntilUTC != "" {
		t.Fatalf("%+v", got)
	}
	for _, n := range got["open"] {
		if ids[n.ID] == (n.AccountID == "acct_last") {
			t.Fatalf("a second notice: %+v", n)
		}
	}
	noErr(t, "buy", buyPass(s, "acct_7", "7", cfg.Tiers.Pass.PriceCents, second))
	if got = list(true, second); len(got) != 0 {
		t.Fatalf("sold out: %+v", got)
	}
}

// Between its time and the job that opens it, a sale is still announced.
func TestPassSaleIsAnnouncedUntilItOpens(t *testing.T) {
	s, _ := openPassLineStore(t, 3)
	planSale(s, 2, 1, lineT0)
	late := lineT0.Add(59 * time.Second)
	if c := passCatalogTier(t, s, late); c.Sale == nil || c.Sale.Phase != PassSalePlanned || c.SeatsLeft != 0 {
		t.Fatalf("%+v", c)
	}
	runLine(t, s, late)
	if c := passCatalogTier(t, s, late); c.Sale == nil || c.Sale.Phase != PassSaleGuaranteed {
		t.Fatalf("%+v", c)
	}
}

// Closing the waitlist for new people does not hide a running sale.
func TestPassSaleRunsWithTheWaitlistClosed(t *testing.T) {
	s, _ := openPassLineStore(t, 3)
	ctx := context.Background()
	fillLine(t, s, 2)
	planSale(s, 1, 1, lineT0)
	runLine(t, s, lineT0)
	cfg := s.PassPlanConfig()
	cfg.WaitlistEnabled = false
	s.SetPassPlanConfig(cfg)
	e, err := s.PassPlanCatalogEntry(ctx, lineT0)
	if err != nil || !e.WaitlistLine || e.WaitlistEnabled || e.Tiers[0].Sale == nil {
		t.Fatalf("%+v %v", e, err)
	}
	if st := lineStatus(t, s, "acct_1", lineT0); !st.Tiers[0].CanBuy || !st.EmailMissing {
		t.Fatalf("%+v", st)
	}
	noErr(t, "page", openPage(s, "acct_1", lineT0))
	join := func(acct, email string) error {
		return s.JoinPassWaitlist(ctx, acct, "pass", email, PassWaitlistFacts{Eligible: 1}, lineT0)
	}
	for _, err := range []error{join("acct_9", "a@example.com"), join("acct_1", "")} {
		if !errors.Is(err, ErrPassWaitlistDisabled) {
			t.Fatal(err)
		}
	}
	noErr(t, "add an email", join("acct_1", "a@example.com"))
	if st := lineStatus(t, s, "acct_1", lineT0); st.EmailMissing || !st.Tiers[0].Guaranteed {
		t.Fatalf("%+v", st)
	}
	if n, err := s.ListPassWaitlistNotices(ctx, true, 0, 10, lineT0); err != nil || len(n) != 1 || n[0].Email != "a@example.com" {
		t.Fatalf("%+v %v", n, err)
	}
}

// Renewals may fill the tier during a sale: the seats left are what can be sold.
func TestPassSaleSeatsLeftFollowTheTier(t *testing.T) {
	s, _ := openPassLineStore(t, 4)
	fillLine(t, s, 4)
	planSale(s, 4, 0, lineT0)
	runLine(t, s, lineT0)
	left := func(seats int, at time.Time) int {
		t.Helper()
		info, _, err := passSaleInfo(context.Background(), s.db, s.PassPlanConfig(), "pass", seats, at.UnixMilli())
		if err != nil || info == nil {
			t.Fatalf("%+v %v", info, err)
		}
		return info.WaitlistSeatsLeft
	}
	end := lineT0.Add(lineStep)
	if a, b, c, d := left(4, lineT0), left(3, lineT0), left(3, end), left(0, end); a != 4 || b != 3 || c != 3 || d != 0 {
		t.Fatal(a, b, c, d)
	}
}

// Only the time after a stop counts as time to buy a guaranteed seat.
func TestPassSalePauseKeepsPlaces(t *testing.T) {
	for stop, keeps := range map[time.Duration]bool{2 * time.Hour: false, 13 * time.Hour: true} {
		s, _ := openPassLineStore(t, 1)
		fillLine(t, s, 2)
		planSale(s, 1, 0, lineT0)
		runLine(t, s, lineT0)
		cfg := s.PassPlanConfig()
		cfg.SalesEnabled = false
		s.SetPassPlanConfig(cfg)
		runLine(t, s, lineT0.Add(stop))
		cfg.SalesEnabled = true
		s.SetPassPlanConfig(cfg)
		at := lineT0.Add(stop + time.Minute)
		if n, err := s.ListPassWaitlistNotices(context.Background(), true, 0, 10, at); err != nil || len(n) != 1 || n[0].KeepsPlace != keeps {
			t.Fatalf("%s: %+v %v", stop, n, err)
		}
		r := runLine(t, s, lineT0.Add(lineStep))
		if pos := lineStatus(t, s, "acct_1", lineT0.Add(lineStep)).Tiers[0].Position; (r.Missed == 0) != keeps || (pos == 1) != keeps {
			t.Fatalf("%s: missed %d position %d", stop, r.Missed, pos)
		}
	}
}

// Who may not buy a Pass is not told to.
func TestPassSaleSkipsWhoMayNotBuy(t *testing.T) {
	s, _ := openPassLineStore(t, 3)
	ctx := context.Background()
	fillLine(t, s, 3)
	planSale(s, 1, 2, lineT0)
	runLine(t, s, lineT0)
	if _, err := s.LockPlanRenewal(ctx, "acct_2", "pass", "operator", "period_end", "", "terms", lineT0); err != nil {
		t.Fatal(err)
	}
	line := lineT0.Add(lineStep)
	runLine(t, s, line)
	for acct, can := range map[string]bool{"acct_2": false, "acct_3": true} {
		if st := lineStatus(t, s, acct, line).Tiers[0]; st.CanBuy != can {
			t.Fatalf("%s: %+v", acct, st)
		}
	}
	all, err := s.ListPassWaitlistNotices(ctx, true, 0, 10, line)
	if err != nil || len(all) != 3 {
		t.Fatalf("%+v %v", all, err)
	}
	for _, n := range all {
		one, err := s.ListPassWaitlistNotices(ctx, true, n.ID-1, 1, line)
		if err != nil || (len(one) == 1) != (n.AccountID != "acct_2") {
			t.Fatalf("%s: %+v %v", n.AccountID, one, err)
		}
	}
}

// A used-up friend stays used up, whatever the fraction of its second.
func TestPassLineFrontComparesTimes(t *testing.T) {
	s, _ := openPassLineStore(t, 1)
	inviteAt := lineT0.Add(time.Minute)
	joinLine(t, s, "acct_1", PassWaitlistFacts{Eligible: 1}, lineT0)
	inviteFriend(t, s, "acct_1", "acct_f", time.Minute, 1, inviteAt)
	if _, err := s.db.Exec(`INSERT INTO plan_fee_charges (account_id, tier, event_type, model, price_credits, period_start_ms, period_end_ms, created_at_utc) VALUES ('acct_f', 'unlimited', 'subscribe', 'm', 29000000, 1, 2, '2027-01-02T09:05:00Z')`); err != nil {
		t.Fatal(err)
	}
	for ms, front := range map[int64]bool{0: true, -1: true, 500: false} {
		from := inviteAt.UnixMilli() + ms
		if ms == 0 {
			from = 0
		}
		if _, err := s.db.Exec(`UPDATE pass_waitlist SET friends_from_ms = ? WHERE account_id = 'acct_1'`, from); err != nil {
			t.Fatal(err)
		}
		if st := lineStatus(t, s, "acct_1", inviteAt); st.Front != front {
			t.Fatalf("%d ms: front %v", ms, st.Front)
		}
	}
}

// A card page opened before the end of a guaranteed seat can be paid shortly after.
func TestPassSalePaymentGrace(t *testing.T) {
	s, cfg := openPassLineStore(t, 3)
	price := cfg.Tiers.Pass.PriceCents
	fillLine(t, s, 3)
	planSale(s, 2, 0, lineT0)
	runLine(t, s, lineT0)
	ends := lineT0.Add(24 * time.Hour)
	late := ends.Add(passOfferPayGrace - time.Second)
	noErr(t, "page in time", openPage(s, "acct_1", ends.Add(-time.Second)))
	if r := runLine(t, s, late); r.Missed != 0 || r.Queued != 0 {
		t.Fatalf("%+v", r)
	}
	// No new page after the end, and nobody else gets the seat yet.
	for _, acct := range []string{"acct_1", "acct_3"} {
		wantSoldOut(t, acct, openPage(s, acct, late))
		if st := lineStatus(t, s, acct, late).Tiers[0]; st.CanBuy || st.Guaranteed {
			t.Fatalf("%s: %+v", acct, st)
		}
	}
	wantSoldOut(t, "pay 3", buyPass(s, "acct_3", "3", price, late))
	if c := passCatalogTier(t, s, late); c.Sale.Phase != PassSaleGuaranteed || c.Sale.WaitlistSeatsLeft != 2 {
		t.Fatalf("%+v", c.Sale)
	}
	noErr(t, "pay 1", buyPass(s, "acct_1", "1", price, late))
	// Then the other seat goes to the line, and its holder to the end.
	line := ends.Add(passOfferPayGrace)
	if r := runLine(t, s, line); r.Missed != 1 {
		t.Fatalf("%+v", r)
	}
	if st := lineStatus(t, s, "acct_2", line).Tiers[0]; st.Position != 2 || !st.CanBuy {
		t.Fatalf("%+v", st)
	}
	noErr(t, "page 3", openPage(s, "acct_3", line))
	noErr(t, "pay 3", buyPass(s, "acct_3", "3", price, line))
	wantSoldOut(t, "pay 2", buyPass(s, "acct_2", "2", price, line))
}
