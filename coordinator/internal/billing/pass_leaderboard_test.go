package billing

import (
	"context"
	"fmt"
	"regexp"
	"testing"
	"time"
)

// countFriends stores n friends of acct, a minute apart from start.
func countFriends(t *testing.T, s *Store, acct string, n int, start time.Time) {
	t.Helper()
	for i := 0; i < n; i++ {
		at := start.Add(time.Duration(i) * time.Minute).UnixMilli()
		if _, err := s.db.Exec(`INSERT INTO pass_waitlist_friends (friend_account_id, account_id, created_at_ms) VALUES (?, ?, ?)`, fmt.Sprintf("fr_%s_%d", acct, at), acct, at); err != nil {
			t.Fatal(err)
		}
	}
}

func readBoard(t *testing.T, s *Store, now time.Time) *passBoard {
	t.Helper()
	s.passBoardCached.drop()
	b := s.passBoard(context.Background(), now)
	if b == nil {
		t.Fatal("no board")
	}
	return b
}

func TestPassLeaderboardRanksFriends(t *testing.T) {
	s, _ := openPassLineStore(t, 1)
	fillLine(t, s, 12)
	start := lineT0.Add(time.Hour)
	now := start.Add(5 * time.Hour)
	for i := 1; i <= 9; i++ {
		countFriends(t, s, fmt.Sprintf("acct_%d", i), 2, start.Add(time.Duration(i)*time.Second))
	}
	// Nine people are too few for a public list, but a new friend is news.
	b := readBoard(t, s, now)
	if len(b.public.Top) != 0 || len(b.public.Recent) != passBoardRecent {
		t.Fatalf("%+v", b.public)
	}
	if p := lineStatus(t, s, "acct_1", now).Leaderboard; p == nil || p.Rank != 0 || p.Friends != 2 || p.FriendsToTop != 0 {
		t.Fatalf("hidden: %+v", p)
	}
	countFriends(t, s, "acct_10", 7, start) // more than move a person up in the line
	countFriends(t, s, "acct_11", 1, start)
	b = readBoard(t, s, now)
	if top := b.public.Top; len(top) != passBoardTop || top[0] != (PassLeader{b.name("acct_10"), 7}) || top[1].Name != b.name("acct_1") || top[9].Name != b.name("acct_9") {
		t.Fatalf("%+v", top)
	}
	for acct, want := range map[string]PassLeaderboardPlace{
		"acct_10": {Friends: 7, Rank: 1},
		"acct_9":  {Friends: 2, Rank: 10},
		"acct_11": {Friends: 1, Rank: 11, FriendsToTop: 2},
		"acct_12": {FriendsToTop: 3},
	} {
		want.Name = b.name(acct)
		if p := lineStatus(t, s, acct, now).Leaderboard; p == nil || *p != want {
			t.Fatalf("%s: %+v, want %+v", acct, p, want)
		}
	}
	e, err := s.PassPlanCatalogEntry(context.Background(), now)
	if err != nil || e.Leaderboard == nil || len(e.Leaderboard.Top) != passBoardTop {
		t.Fatalf("catalog %+v %v", e.Leaderboard, err)
	}
	for _, r := range e.Leaderboard.Recent {
		if at, err := time.Parse(time.RFC3339, r); err != nil || !at.Equal(at.Truncate(time.Hour)) {
			t.Fatalf("time %q", r)
		}
	}
	if old := readBoard(t, s, now.Add(passBoardRecentAge+time.Hour)); len(old.public.Recent) != 0 || len(old.public.Top) != passBoardTop {
		t.Fatalf("old news: %+v", old.public)
	}
}

func TestPassLeaderboardLeavesOut(t *testing.T) {
	s, _ := openPassLineStore(t, 1)
	fillLine(t, s, 16)
	now := lineT0.Add(time.Hour)
	for i := 1; i <= 16; i++ {
		countFriends(t, s, fmt.Sprintf("acct_%d", i), 1, now)
	}
	for _, q := range []string{
		`INSERT INTO prepaid_stripe_customers (account_id,stripe_customer_id,dispute_frozen,created_at_utc,updated_at_utc) VALUES ('acct_1','cus_1',1,'x','x')`,
		`INSERT INTO account_freezes (account_id,source,frozen_at_utc) VALUES ('acct_5','operator','x')`,
		`INSERT INTO subscription_bans (account_id,note,banned_at_utc) VALUES ('acct_6','x','x')`,
		fmt.Sprintf(`INSERT INTO affiliate_attributions (referred_account_id,referrer_account_id,referral_code,attributed_at_utc,expires_at_utc,blocked_reason) VALUES ('fr_acct_2_%d','acct_2','c','x','x','self')`, now.UnixMilli()),
	} {
		if _, err := s.db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	for _, acct := range []string{"acct_3", fmt.Sprintf("fr_acct_4_%d", now.UnixMilli())} {
		if _, err := s.CloseAccount(context.Background(), acct, now); err != nil {
			t.Fatal(err)
		}
	}
	b := readBoard(t, s, now)
	for i := 1; i <= 16; i++ {
		if got, want := b.friends[fmt.Sprintf("acct_%d", i)], min(i/7, 1); got != want {
			t.Fatalf("acct_%d: %d, want %d", i, got, want)
		}
	}
	// Who cannot be on the board is not told to bring in friends.
	for acct, shown := range map[string]bool{"acct_1": false, "acct_4": true, "acct_5": false, "acct_6": false, "acct_7": true} {
		if p := lineStatus(t, s, acct, now).Leaderboard; (p != nil) != shown {
			t.Fatalf("%s: %+v", acct, p)
		}
	}
}

func TestPassLeaderboardStartsAgainWithEachSale(t *testing.T) {
	s, _ := openPassLineStore(t, 3)
	fillLine(t, s, 12)
	start := lineT0.Add(time.Hour)
	for i := 1; i <= 10; i++ {
		countFriends(t, s, fmt.Sprintf("acct_%d", i), 1, start)
	}
	sale := start.Add(time.Hour)
	planSale(s, 1, 1, sale)
	before := readBoard(t, s, sale.Add(-time.Minute))
	if len(before.public.Top) != 10 {
		t.Fatalf("before: %+v", before.public)
	}
	runLine(t, s, sale)
	if b := readBoard(t, s, sale); len(b.friends) != 0 || len(b.public.Recent) != 0 || (b.name("acct_1") == before.name("acct_1") && b.name("acct_2") == before.name("acct_2")) {
		t.Fatalf("after: %+v", b)
	}
	countFriends(t, s, "acct_4", 1, sale)
	if b := readBoard(t, s, sale.Add(time.Minute)); b.friends["acct_4"] != 1 {
		t.Fatalf("new: %+v", b.friends)
	}
}

func TestPassLeaderboardOffSwitches(t *testing.T) {
	s, cfg := openPassLineStore(t, 1)
	fillLine(t, s, 1)
	check := func(name string, shown bool) {
		t.Helper()
		if e, err := s.PassPlanCatalogEntry(context.Background(), lineT0); err != nil || (e.Leaderboard != nil) != shown {
			t.Fatalf("%s: %+v %v", name, e.Leaderboard, err)
		}
		if st := lineStatus(t, s, "acct_1", lineT0); (st.Leaderboard != nil) != shown {
			t.Fatalf("%s: %+v", name, st.Leaderboard)
		}
	}
	check("on", true)
	cfg.Line.LeaderboardDisabled = true
	s.SetPassPlanConfig(cfg)
	check("board off", false)
	cfg.Line.Enabled, cfg.Line.LeaderboardDisabled = false, false
	s.SetPassPlanConfig(cfg)
	check("line off", false)
}

func TestPassLeaderboardIsReadOncePerHalfMinute(t *testing.T) {
	s, _ := openPassLineStore(t, 1)
	fillLine(t, s, 2)
	ctx, now := context.Background(), lineT0.Add(time.Hour)
	first := readBoard(t, s, now)
	countFriends(t, s, "acct_1", 1, now)
	for _, at := range []time.Duration{-time.Second, passBoardCacheTTL - time.Second} {
		if s.passBoard(ctx, now.Add(at)) != first {
			t.Fatalf("read again after %s", at)
		}
	}
	later := now.Add(passBoardCacheTTL)
	s.passBoardCached.refresh.Lock() // while another request reads
	if s.passBoard(ctx, later) != first {
		t.Fatal("did not get the board from before")
	}
	s.passBoardCached.refresh.Unlock()
	gone, cancel := context.WithCancel(ctx)
	cancel()
	if b := s.passBoard(gone, later); b == nil || b.friends["acct_1"] != 1 {
		t.Fatalf("a request that went away: %+v", b)
	}
	// Without the leaderboard the line and the catalog go on.
	if _, err := s.db.Exec(`DROP TABLE pass_leaderboard_key`); err != nil {
		t.Fatal(err)
	}
	if st := lineStatus(t, s, "acct_1", later); st.Leaderboard != nil || st.Tiers[0].Position != 1 {
		t.Fatalf("%+v", st)
	}
	if e, err := s.PassPlanCatalogEntry(ctx, later); err != nil || e.Leaderboard != nil {
		t.Fatalf("%+v %v", e, err)
	}
}

func TestPassBoardName(t *testing.T) {
	b, other, names := &passBoard{key: []byte("a")}, &passBoard{key: []byte("b")}, map[string]bool{}
	same := 0
	for i := 0; i < 500; i++ {
		acct := fmt.Sprintf("acct_%d", i)
		name := b.name(acct)
		if !regexp.MustCompile(`^[A-Z][a-z]+ [A-Z][a-z]+ [1-9][0-9]$`).MatchString(name) || name != b.name(acct) {
			t.Fatalf("%q", name)
		}
		if name == other.name(acct) {
			same++
		}
		names[name] = true
	}
	if len(names) < 480 || same > 5 {
		t.Fatalf("%d names, %d do not depend on the key", len(names), same)
	}
}
