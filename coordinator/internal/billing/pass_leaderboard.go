package billing

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"
)

// The leaderboard of the Pass waitlist (SPEC-005 §2.1n): who brought in the most
// new friends since the last sale began. People appear under a made-up name that
// changes with each sale, so the public page shows neither accounts nor text that
// someone typed.

const (
	passBoardTop       = 10
	passBoardMinPeople = 10 // fewer make the board look empty, so it is not shown
	passBoardRecent    = 3
	passBoardRecentAge = 3 * 24 * time.Hour
	passBoardCacheTTL  = 30 * time.Second
	passBoardMaxRows   = 50_000
	passBoardTimeout   = 2 * time.Second
)

// The key keeps a name from being worked out from an account ID.
const passBoardSchema = `
CREATE TABLE IF NOT EXISTS pass_leaderboard_key (
    id INTEGER PRIMARY KEY CHECK(id = 1),
    key BLOB NOT NULL CHECK(length(key) = 32)
);
INSERT OR IGNORE INTO pass_leaderboard_key (id, key) VALUES (1, randomblob(32));
`

// PassLeader is one public row of the leaderboard.
type PassLeader struct {
	Name    string `json:"name"`
	Friends int    `json:"friends"`
}

// PassLeaderboard is the public leaderboard. Top is empty until enough people
// have brought in a friend. Recent says when the latest friends joined, cut to the
// full hour, and names nobody: a new row could show whose link was used.
type PassLeaderboard struct {
	Top    []PassLeader `json:"top"`
	Recent []string     `json:"recent"`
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

// passBoardStandingSQL is true for a row f whose account may be on the
// leaderboard: it is not closed, frozen or banned from plans.
const passBoardStandingSQL = `NOT EXISTS (SELECT 1 FROM account_closures c WHERE c.account_id = f.account_id)
   AND NOT EXISTS (SELECT 1 FROM account_freezes z WHERE z.account_id = f.account_id AND z.released_at_utc = '')
   AND NOT EXISTS (SELECT 1 FROM subscription_bans b WHERE b.account_id = f.account_id AND b.released_at_utc = '')
   AND NOT EXISTS (SELECT 1 FROM prepaid_stripe_customers p WHERE p.account_id = f.account_id AND p.dispute_frozen <> 0)`

const passBoardMayRankSQL = `SELECT EXISTS(SELECT 1 FROM pass_waitlist f WHERE f.account_id = ? AND ` + passBoardStandingSQL + `)`

// passBoardFriendSQL is true for a friend row f that counts: the invite was not
// blocked since, the friend did not close the account, and the person who gets the
// credit may be on the leaderboard.
const passBoardFriendSQL = `NOT EXISTS (SELECT 1 FROM affiliate_attributions a WHERE a.referred_account_id = f.friend_account_id AND a.blocked_reason <> '')
   AND NOT EXISTS (SELECT 1 FROM account_closures x WHERE x.account_id = f.friend_account_id)
   AND ` + passBoardStandingSQL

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
SELECT f.created_at_ms
  FROM pass_waitlist_friends f
 WHERE f.created_at_ms >= ?1 AND ` + passBoardFriendSQL + `
 ORDER BY f.created_at_ms DESC LIMIT ?2`

// Both tiers share one leaderboard, and their sales have the same start.
const passBoardSinceSQL = `SELECT key, (SELECT COALESCE(MAX(starts_at_ms), 0) FROM pass_sales) FROM pass_leaderboard_key`

type passBoard struct {
	key     []byte
	since   int64
	public  PassLeaderboard
	rank    map[string]int
	friends map[string]int
	toTop   int // friends that lead into the public rows
}

type passBoardCache struct {
	refresh sync.Mutex // one request at a time reads the board

	mu    sync.Mutex
	at    time.Time
	board *passBoard // nil when the last read failed
}

// get returns what the last read gave, whether there was one, and whether it is
// still fresh. Requests that overlap have slightly different times.
func (c *passBoardCache) get(now time.Time) (b *passBoard, found, fresh bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	found = !c.at.IsZero()
	return c.board, found, found && now.Sub(c.at).Abs() < passBoardCacheTTL
}

func (c *passBoardCache) put(now time.Time, b *passBoard) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.at, c.board = now, b
}

func (c *passBoardCache) drop() { c.put(time.Time{}, nil) }

var (
	passBoardAdjectives = [...]string{"Brave", "Bright", "Calm", "Clever", "Cosmic", "Curious", "Daring", "Eager", "Gentle", "Golden", "Happy", "Jolly", "Lucky", "Mellow", "Mighty", "Nimble", "Quick", "Quiet", "Silver", "Sunny", "Swift", "Tidal", "Warm", "Witty"}
	passBoardAnimals    = [...]string{"Albatross", "Beluga", "Crab", "Dolphin", "Heron", "Lobster", "Manatee", "Marlin", "Narwhal", "Octopus", "Orca", "Otter", "Pelican", "Penguin", "Puffin", "Ray", "Salmon", "Sandpiper", "Seahorse", "Seal", "Starfish", "Tern", "Turtle", "Walrus"}
)

// name returns the made-up name of an account: the same one until the next sale.
// Two accounts may share a name.
func (b *passBoard) name(accountID string) string {
	h := hmac.New(sha256.New, b.key)
	_, _ = fmt.Fprintf(h, "%d:%s", b.since, accountID)
	n := binary.BigEndian.Uint64(h.Sum(nil)[:8])
	adjectives, animals := uint64(len(passBoardAdjectives)), uint64(len(passBoardAnimals))
	return fmt.Sprintf("%s %s %d", passBoardAdjectives[n%adjectives], passBoardAnimals[n/adjectives%animals], 10+n/(adjectives*animals)%90)
}

// passBoard returns the leaderboard, read at most every passBoardCacheTTL. While
// one request reads it, others get the one from before. It is nil when it is
// turned off or could not be read: sales and the line do not depend on it.
func (s *Store) passBoard(ctx context.Context, now time.Time) *passBoard {
	if line := s.PassPlanConfig().Line; !line.Enabled || line.LeaderboardDisabled {
		return nil
	}
	c := &s.passBoardCached
	b, found, fresh := c.get(now)
	if fresh {
		return b
	}
	if !c.refresh.TryLock() {
		if found {
			return b
		}
		c.refresh.Lock()
	}
	defer c.refresh.Unlock()
	if b, _, fresh = c.get(now); fresh {
		return b
	}
	// A request that goes away does not spoil the read for the others.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), passBoardTimeout)
	defer cancel()
	b, err := passBoardQ(ctx, s.reader(), now)
	if err != nil {
		slog.Warn("pass leaderboard: not shown", "error", err)
		b = nil
	}
	c.put(now, b)
	return b
}

func passBoardQ(ctx context.Context, q allowanceDB, now time.Time) (*passBoard, error) {
	b := &passBoard{public: PassLeaderboard{Top: []PassLeader{}, Recent: []string{}}, rank: map[string]int{}, friends: map[string]int{}}
	if err := q.QueryRowContext(ctx, passBoardSinceSQL).Scan(&b.key, &b.since); err != nil {
		return nil, fmt.Errorf("start: %w", err)
	}
	if err := b.readRanks(ctx, q); err != nil {
		return nil, fmt.Errorf("ranks: %w", err)
	}
	if len(b.rank) < passBoardMinPeople {
		b.public.Top, b.rank = []PassLeader{}, map[string]int{}
	}
	if err := b.readRecent(ctx, q, now); err != nil {
		return nil, fmt.Errorf("recent: %w", err)
	}
	return b, nil
}

func (b *passBoard) readRanks(ctx context.Context, q allowanceDB) (err error) {
	rows, err := q.QueryContext(ctx, passBoardSQL, b.since, passBoardMaxRows)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, rows.Close()) }()
	for rows.Next() {
		var acct string
		var friends int
		if err := rows.Scan(&acct, &friends); err != nil {
			return err
		}
		b.rank[acct], b.friends[acct] = len(b.rank)+1, friends
		if len(b.public.Top) < passBoardTop {
			b.public.Top = append(b.public.Top, PassLeader{Name: b.name(acct), Friends: friends})
			b.toTop = friends + 1 // the earlier one wins a tie
		}
	}
	return rows.Err()
}

func (b *passBoard) readRecent(ctx context.Context, q allowanceDB, now time.Time) (err error) {
	rows, err := q.QueryContext(ctx, passBoardRecentSQL, max(b.since, now.Add(-passBoardRecentAge).UnixMilli()), passBoardRecent)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, rows.Close()) }()
	for rows.Next() {
		var ms int64
		if err := rows.Scan(&ms); err != nil {
			return err
		}
		b.public.Recent = append(b.public.Recent, passUTC(time.UnixMilli(ms).Truncate(time.Hour).UnixMilli()))
	}
	return rows.Err()
}

// passBoardPlace returns the account's own row, or nil without a leaderboard and
// for an account that cannot be on it.
func (s *Store) passBoardPlace(ctx context.Context, accountID string, now time.Time) *PassLeaderboardPlace {
	b := s.passBoard(ctx, now)
	if b == nil {
		return nil
	}
	may, err := hasRow(ctx, s.reader(), "pass leaderboard standing", passBoardMayRankSQL, accountID)
	if err != nil {
		slog.Warn("pass leaderboard: own row not shown", "error", err)
	}
	if err != nil || !may {
		return nil
	}
	p := &PassLeaderboardPlace{Name: b.name(accountID), Friends: b.friends[accountID], Rank: b.rank[accountID]}
	if len(b.public.Top) > 0 && (p.Rank == 0 || p.Rank > passBoardTop) {
		p.FriendsToTop = b.toTop - p.Friends
	}
	return p
}
