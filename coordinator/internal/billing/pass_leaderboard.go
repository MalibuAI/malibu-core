package billing

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"sync"
	"time"
)

// The leaderboard of the Pass waitlist (SPEC-005 §2.1n): who brought in the most
// new friends since the last sale began. People appear under a made-up name, so
// the public page shows neither accounts nor text that someone typed.

const (
	passBoardTop       = 10
	passBoardMinPeople = 10 // fewer make the board look empty, so it is not shown
	passBoardRecent    = 3
	passBoardRecentAge = 3 * 24 * time.Hour
	passBoardCacheTTL  = 30 * time.Second
	passBoardMaxRows   = 50_000
)

// PassLeader is one public row of the leaderboard.
type PassLeader struct {
	Name    string `json:"name"`
	Friends int    `json:"friends"`
}

// PassFriendJoined says that a friend of Name joined. The time is a full hour.
type PassFriendJoined struct {
	Name  string `json:"name"`
	AtUTC string `json:"at_utc"`
}

// PassLeaderboard is the public leaderboard. Top is empty until enough people
// have brought in a friend.
type PassLeaderboard struct {
	Top    []PassLeader       `json:"top"`
	Recent []PassFriendJoined `json:"recent"`
}

// PassLeaderboardPlace is an account's own row. Rank is 0 while the account has
// no friend that counts or the leaderboard is not shown. FriendsToTop is how many
// more friends lead into the public rows.
type PassLeaderboardPlace struct {
	Name         string `json:"name"`
	Friends      int    `json:"friends"`
	Rank         int    `json:"rank"`
	FriendsToTop int    `json:"friends_to_top"`
}

// passBoardFriendSQL is true for a friend row f that counts: the invite was not
// blocked since, and the person who gets the credit is in good standing.
const passBoardFriendSQL = `NOT EXISTS (SELECT 1 FROM affiliate_attributions a WHERE a.referred_account_id = f.friend_account_id AND a.blocked_reason <> '')
   AND NOT EXISTS (SELECT 1 FROM account_closures c WHERE c.account_id = f.account_id)
   AND NOT EXISTS (SELECT 1 FROM prepaid_stripe_customers p WHERE p.account_id = f.account_id AND p.dispute_frozen <> 0)`

// passBoardSQL ranks people by friends since ?1. Who got there first goes first.
// The + keeps SQLite on the index by time.
const passBoardSQL = `
SELECT f.account_id, COUNT(*) AS friends
  FROM pass_waitlist_friends f
 WHERE f.created_at_ms >= ?1 AND ` + passBoardFriendSQL + `
 GROUP BY +f.account_id
 ORDER BY friends DESC, MAX(f.created_at_ms), f.account_id
 LIMIT ?2`

const passBoardRecentSQL = `
SELECT f.account_id, f.created_at_ms
  FROM pass_waitlist_friends f
 WHERE f.created_at_ms >= ?1 AND ` + passBoardFriendSQL + `
 ORDER BY f.created_at_ms DESC LIMIT ?2`

// Both tiers share one leaderboard, and their sales have the same start.
const passBoardSinceSQL = `SELECT COALESCE(MAX(starts_at_ms), 0) FROM pass_sales`

type passBoard struct {
	public  PassLeaderboard
	rank    map[string]int
	friends map[string]int
	toTop   int // friends that lead into the public rows
}

type passBoardCache struct {
	mu    sync.Mutex // held while the board is read, so that one request reads it
	at    time.Time
	board *passBoard
}

func (c *passBoardCache) drop() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.board = nil
}

var (
	passBoardAdjectives = [...]string{"Brave", "Bright", "Calm", "Clever", "Cosmic", "Curious", "Daring", "Eager", "Gentle", "Golden", "Happy", "Jolly", "Lucky", "Mellow", "Mighty", "Nimble", "Quick", "Quiet", "Silver", "Sunny", "Swift", "Tidal", "Warm", "Witty"}
	passBoardAnimals    = [...]string{"Albatross", "Beluga", "Crab", "Dolphin", "Heron", "Lobster", "Manatee", "Marlin", "Narwhal", "Octopus", "Orca", "Otter", "Pelican", "Penguin", "Puffin", "Ray", "Salmon", "Sandpiper", "Seahorse", "Seal", "Starfish", "Tern", "Turtle", "Walrus"}
)

// passBoardName returns the made-up name of an account. It is always the same
// for the account; two accounts may share one.
func passBoardName(accountID string) string {
	sum := sha256.Sum256([]byte("malibu-pass-leaderboard:" + accountID))
	n := binary.BigEndian.Uint64(sum[:8])
	adjectives, animals := uint64(len(passBoardAdjectives)), uint64(len(passBoardAnimals))
	return fmt.Sprintf("%s %s %d", passBoardAdjectives[n%adjectives], passBoardAnimals[n/adjectives%animals], 10+n/(adjectives*animals)%90)
}

// passBoard returns the leaderboard, read at most every passBoardCacheTTL.
func (s *Store) passBoard(ctx context.Context, now time.Time) (*passBoard, error) {
	c := &s.passBoardCached
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.board != nil && !now.Before(c.at) && now.Sub(c.at) < passBoardCacheTTL {
		return c.board, nil
	}
	b, err := passBoardQ(ctx, s.reader(), now)
	if err != nil {
		return nil, err
	}
	c.at, c.board = now, b
	return b, nil
}

func passBoardQ(ctx context.Context, q allowanceDB, now time.Time) (_ *passBoard, err error) {
	var since int64
	if err := q.QueryRowContext(ctx, passBoardSinceSQL).Scan(&since); err != nil {
		return nil, fmt.Errorf("pass leaderboard: start: %w", err)
	}
	b := &passBoard{public: PassLeaderboard{Top: []PassLeader{}, Recent: []PassFriendJoined{}}, rank: map[string]int{}, friends: map[string]int{}}
	rows, err := q.QueryContext(ctx, passBoardSQL, since, passBoardMaxRows)
	if err != nil {
		return nil, fmt.Errorf("pass leaderboard: read: %w", err)
	}
	defer func() { err = errors.Join(err, rows.Close()) }()
	for rows.Next() {
		var acct string
		var friends int
		if err := rows.Scan(&acct, &friends); err != nil {
			return nil, fmt.Errorf("pass leaderboard: scan: %w", err)
		}
		b.rank[acct], b.friends[acct] = len(b.rank)+1, friends
		if len(b.public.Top) < passBoardTop {
			b.public.Top = append(b.public.Top, PassLeader{Name: passBoardName(acct), Friends: friends})
			b.toTop = friends + 1 // the earlier one wins a tie
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("pass leaderboard: rows: %w", err)
	}
	if len(b.rank) < passBoardMinPeople {
		b.public.Top, b.rank = []PassLeader{}, map[string]int{}
	}
	recent, err := q.QueryContext(ctx, passBoardRecentSQL, max(since, now.Add(-passBoardRecentAge).UnixMilli()), passBoardRecent)
	if err != nil {
		return nil, fmt.Errorf("pass leaderboard: recent: %w", err)
	}
	defer func() { err = errors.Join(err, recent.Close()) }()
	for recent.Next() {
		var acct string
		var ms int64
		if err := recent.Scan(&acct, &ms); err != nil {
			return nil, fmt.Errorf("pass leaderboard: scan recent: %w", err)
		}
		b.public.Recent = append(b.public.Recent, PassFriendJoined{Name: passBoardName(acct), AtUTC: time.UnixMilli(ms).UTC().Truncate(time.Hour).Format(time.RFC3339)})
	}
	return b, recent.Err()
}

func (b *passBoard) place(accountID string) *PassLeaderboardPlace {
	p := &PassLeaderboardPlace{Name: passBoardName(accountID), Friends: b.friends[accountID], Rank: b.rank[accountID]}
	if len(b.public.Top) > 0 && (p.Rank == 0 || p.Rank > passBoardTop) {
		p.FriendsToTop = b.toTop - p.Friends
	}
	return p
}
