package billing

import (
	"context"
	"fmt"
	"regexp"
	"strings"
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
	b, err := s.passBoard(context.Background(), now)
	noErr(t, "board", err)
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
	if top := b.public.Top; len(top) != passBoardTop || top[0] != (PassLeader{passBoardName("acct_10"), 7}) || top[1].Name != passBoardName("acct_1") || top[9].Name != passBoardName("acct_9") {
		t.Fatalf("%+v", top)
	}
	for acct, want := range map[string]PassLeaderboardPlace{
		"acct_10": {Friends: 7, Rank: 1},
		"acct_9":  {Friends: 2, Rank: 10},
		"acct_11": {Friends: 1, Rank: 11, FriendsToTop: 2},
		"acct_12": {FriendsToTop: 3},
	} {
		want.Name = passBoardName(acct)
		if p := lineStatus(t, s, acct, now).Leaderboard; p == nil || *p != want {
			t.Fatalf("%s: %+v, want %+v", acct, p, want)
		}
	}
	e, err := s.PassPlanCatalogEntry(context.Background(), now)
	if err != nil || e.Leaderboard == nil || len(e.Leaderboard.Top) != passBoardTop {
		t.Fatalf("catalog %+v %v", e.Leaderboard, err)
	}
	for _, r := range e.Leaderboard.Recent {
		if at, err := time.Parse(time.RFC3339, r.AtUTC); err != nil || !at.Equal(at.Truncate(time.Hour)) {
			t.Fatalf("time %q", r.AtUTC)
		}
	}
	if old := readBoard(t, s, now.Add(passBoardRecentAge+time.Hour)); len(old.public.Recent) != 0 || len(old.public.Top) != passBoardTop {
		t.Fatalf("old news: %+v", old.public)
	}
}

func TestPassLeaderboardLeavesOut(t *testing.T) {
	s, _ := openPassLineStore(t, 1)
	fillLine(t, s, 14)
	now := lineT0.Add(time.Hour)
	for i := 1; i <= 13; i++ {
		countFriends(t, s, fmt.Sprintf("acct_%d", i), 1, now)
	}
	for _, q := range []string{
		`INSERT INTO prepaid_stripe_customers (account_id,stripe_customer_id,dispute_frozen,created_at_utc,updated_at_utc) VALUES ('acct_1','cus_1',1,'x','x')`,
		fmt.Sprintf(`INSERT INTO affiliate_attributions (referred_account_id,referrer_account_id,referral_code,attributed_at_utc,expires_at_utc,blocked_reason) VALUES ('fr_acct_2_%d','acct_2','c','x','x','self')`, now.UnixMilli()),
	} {
		if _, err := s.db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.CloseAccount(context.Background(), "acct_3", now); err != nil {
		t.Fatal(err)
	}
	b := readBoard(t, s, now)
	if len(b.friends) != 10 || b.friends["acct_1"]+b.friends["acct_2"]+b.friends["acct_3"] != 0 {
		t.Fatalf("%+v", b.friends)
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
	if b := readBoard(t, s, sale.Add(-time.Minute)); len(b.public.Top) != 10 {
		t.Fatalf("before: %+v", b.public)
	}
	runLine(t, s, sale)
	if b := readBoard(t, s, sale); len(b.friends) != 0 || len(b.public.Recent) != 0 {
		t.Fatalf("after: %+v", b)
	}
	countFriends(t, s, "acct_4", 1, sale)
	if b := readBoard(t, s, sale.Add(time.Minute)); b.friends["acct_4"] != 1 {
		t.Fatalf("new: %+v", b.friends)
	}
}

func TestPassLeaderboardOnlyWithTheLine(t *testing.T) {
	s, cfg := openPassLineStore(t, 1)
	fillLine(t, s, 1)
	cfg.Line.Enabled = false
	s.SetPassPlanConfig(cfg)
	if e, err := s.PassPlanCatalogEntry(context.Background(), lineT0); err != nil || e.Leaderboard != nil {
		t.Fatalf("%+v %v", e.Leaderboard, err)
	}
	if st := lineStatus(t, s, "acct_1", lineT0); st.Leaderboard != nil {
		t.Fatalf("%+v", st.Leaderboard)
	}
}

func TestPassBoardName(t *testing.T) {
	names := map[string]bool{}
	for i := 0; i < 500; i++ {
		acct := fmt.Sprintf("acct_%d", i)
		name := passBoardName(acct)
		if !regexp.MustCompile(`^[A-Z][a-z]+ [A-Z][a-z]+ [1-9][0-9]$`).MatchString(name) || strings.Contains(name, acct) || name != passBoardName(acct) {
			t.Fatalf("%q", name)
		}
		names[name] = true
	}
	if len(names) < 480 {
		t.Fatalf("only %d names", len(names))
	}
}
