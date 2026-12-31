package billing

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/config"
)

// The Pass waitlist as a line (SPEC-005 §2.1m). People who may buy a Pass wait in
// joining order; the others keep their joining date and have no number yet. A new
// friend who joins through someone's referral link moves that person up. Seats are
// sold in sales (pass_sale.go), in which the front of the line goes first.

const (
	PassLineWaiting = "waiting"
	PassLineOffered = "offered"
	PassLineBought  = "bought"

	PassWaitlistNoticeJoined  = "joined"  // has a number
	PassWaitlistNoticeConnect = "connect" // has none until it adds GitHub
	PassWaitlistNoticeFriend  = "friend"
	PassWaitlistNoticeOffer   = "offer" // a guaranteed seat
	PassWaitlistNoticeLine    = "line"  // the whole line may buy now
	PassWaitlistNoticeOpen    = "open"  // everyone may buy now

	// passWaitlistNoticeSale is stored for both line and open: which of them it
	// says depends on the sale when it is read.
	passWaitlistNoticeSale = "sale"

	// passConnectReminderAfter is when an account without a number is told a
	// second and last time.
	passConnectReminderAfter = 3 * 24 * time.Hour
	passConnectReminderRef   = "reminder"

	// passFriendNewWithin is how long after its creation an account may be
	// attributed and still be a new friend. It happens in the first sign-in.
	passFriendNewWithin = 24 * time.Hour
	// passFriendMinPaidCredits separates a paid Unlimited period from the $1 trial.
	passFriendMinPaidCredits = 10_000_000

	passLineCacheTTL        = 10 * time.Second
	passLineMaxRows         = 50_000
	passLineBatch           = 100
	passWaitlistNoticeAge   = 3 * 24 * time.Hour
	maxPassWaitlistNotices  = 500
	passWaitlistNoticeTiers = 2
	// maxPassWaitlistWelcomes bounds the welcome emails in the notice window.
	maxPassWaitlistWelcomes = 4000
)

const passWaitlistSchema = `
CREATE INDEX IF NOT EXISTS idx_pass_waitlist_line ON pass_waitlist(tier, state, created_at_utc, id);
CREATE TABLE IF NOT EXISTS pass_waitlist_friends (
    friend_account_id TEXT PRIMARY KEY,
    account_id TEXT NOT NULL,
    created_at_ms INTEGER NOT NULL,
    CHECK(friend_account_id <> account_id)
);
CREATE INDEX IF NOT EXISTS idx_pass_waitlist_friends_account ON pass_waitlist_friends(account_id);
CREATE INDEX IF NOT EXISTS idx_pass_waitlist_friends_time ON pass_waitlist_friends(created_at_ms, account_id);
CREATE TABLE IF NOT EXISTS pass_sales (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    tier TEXT NOT NULL CHECK(tier IN ('pass','pass_plus')),
    starts_at_ms INTEGER NOT NULL,
    seats INTEGER NOT NULL CHECK(seats > 0),
    line_seats INTEGER NOT NULL CHECK(line_seats BETWEEN 0 AND seats),
    opened_at_ms INTEGER NOT NULL,
    guaranteed_until_ms INTEGER NOT NULL,
    line_until_ms INTEGER NOT NULL,
    UNIQUE(tier, starts_at_ms)
);
CREATE TABLE IF NOT EXISTS pass_sale_purchases (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    sale_id INTEGER NOT NULL,
    account_id TEXT NOT NULL,
    lane TEXT NOT NULL CHECK(lane IN ('line','open','invite')),
    created_at_ms INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_pass_sale_purchases_sale ON pass_sale_purchases(sale_id, lane);
CREATE TABLE IF NOT EXISTS pass_waitlist_offers (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    account_id TEXT NOT NULL,
    tier TEXT NOT NULL CHECK(tier IN ('pass','pass_plus')),
    sale_id INTEGER NOT NULL,
    offered_at_ms INTEGER NOT NULL,
    expires_at_ms INTEGER NOT NULL CHECK(expires_at_ms > offered_at_ms),
    result TEXT NOT NULL DEFAULT '' CHECK(result IN ('','bought','missed','withdrawn')),
    closed_at_ms INTEGER NOT NULL DEFAULT 0
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_pass_waitlist_offers_open ON pass_waitlist_offers(account_id, tier) WHERE result = '';
CREATE INDEX IF NOT EXISTS idx_pass_waitlist_offers_tier ON pass_waitlist_offers(tier, result, expires_at_ms);
CREATE INDEX IF NOT EXISTS idx_pass_waitlist_offers_sale ON pass_waitlist_offers(sale_id, result);
CREATE TABLE IF NOT EXISTS pass_waitlist_notices (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    account_id TEXT NOT NULL,
    kind TEXT NOT NULL CHECK(kind IN ('joined','connect','friend','offer','sale')),
    ref TEXT NOT NULL,
    tier TEXT NOT NULL,
    created_at_ms INTEGER NOT NULL,
    UNIQUE(account_id, kind, ref)
);
CREATE INDEX IF NOT EXISTS idx_pass_waitlist_notices_kind ON pass_waitlist_notices(kind, created_at_ms);
`

const passBoughtBeforeSQL = `
UPDATE pass_waitlist SET state = 'bought'
 WHERE account_id IN (SELECT b.account_id FROM pass_subscriptions b
                       WHERE b.tier IN ('pass','pass_plus') AND b.status IN (` + passLiveStatusSQL + `) AND b.current_period_end_ms > ?1)
   AND EXISTS (SELECT 1 FROM pass_subscriptions p
                WHERE p.account_id = pass_waitlist.account_id AND p.status IN (` + passLiveStatusSQL + `)
                  AND p.current_period_end_ms > ?1 AND julianday(p.created_at_utc) >= julianday(pass_waitlist.created_at_utc))`

func (s *Store) ensurePassWaitlistTables(ctx context.Context) error {
	for _, col := range []struct{ name, ddl string }{
		{"state", `ALTER TABLE pass_waitlist ADD COLUMN state TEXT NOT NULL DEFAULT 'waiting' CHECK(state IN ('waiting','offered','bought'))`},
		// eligible: 1 may buy a Pass, 0 may not yet, -1 not checked yet.
		{"eligible", `ALTER TABLE pass_waitlist ADD COLUMN eligible INTEGER NOT NULL DEFAULT -1 CHECK(eligible IN (-1,0,1))`},
		// Friends move a person up for one seat: only those after this time count.
		{"friends_from_ms", `ALTER TABLE pass_waitlist ADD COLUMN friends_from_ms INTEGER NOT NULL DEFAULT 0`},
	} {
		exists, err := s.columnExists(ctx, "pass_waitlist", col.name)
		if err != nil {
			return fmt.Errorf("pass waitlist: check column %s: %w", col.name, err)
		}
		if exists {
			continue
		}
		if _, err := s.db.ExecContext(ctx, col.ddl); err != nil {
			return fmt.Errorf("pass waitlist: add column %s: %w", col.name, err)
		}
		if col.name == "state" {
			// Who bought a Pass before the line existed does not wait for one.
			if _, err := s.db.ExecContext(ctx, passBoughtBeforeSQL, time.Now().UnixMilli()); err != nil {
				return fmt.Errorf("pass waitlist: mark buyers: %w", err)
			}
		}
	}
	if _, err := s.db.ExecContext(ctx, passWaitlistSchema); err != nil {
		return fmt.Errorf("pass waitlist schema: %w", err)
	}
	return nil
}

// PassWaitlistFacts are what the gateway knows about the account that asks.
type PassWaitlistFacts struct {
	// Eligible is 1 when the account passes the Pass reputation gate, 0 when it
	// does not and -1 when the gateway could not tell.
	Eligible int
	// AccountCreatedAt is zero when unknown.
	AccountCreatedAt time.Time
}

// PassWaitlistTierStatus is an account's place in the line of one tier.
type PassWaitlistTierStatus struct {
	Tier  string `json:"tier"`
	State string `json:"state"`
	// Position counts from 1; 0 means that the account has no number now.
	Position int `json:"position"`
	Waiting  int `json:"waiting"`
	// CanBuy means that a card page opens for this account now, until BuyUntilUTC
	// if that is set. Guaranteed means that the seat is kept until then.
	CanBuy      bool   `json:"can_buy"`
	Guaranteed  bool   `json:"guaranteed"`
	BuyUntilUTC string `json:"buy_until_utc,omitempty"`
}

// PassWaitlistStatus is an account's view of the Pass waitlist.
type PassWaitlistStatus struct {
	LineEnabled     bool   `json:"line_enabled"`
	PlacesPerFriend int    `json:"places_per_friend"`
	MaxFriends      int    `json:"max_friends"`
	Friends         int    `json:"friends"`
	Front           bool   `json:"front"`
	Eligible        *bool  `json:"eligible,omitempty"`
	ReferralCode    string `json:"referral_code,omitempty"`
	// EmailMissing means that the account gave no email when it joined.
	EmailMissing bool `json:"email_missing"`
	// Leaderboard is the account's own row, while the waitlist is a line.
	Leaderboard *PassLeaderboardPlace    `json:"leaderboard,omitempty"`
	Tiers       []PassWaitlistTierStatus `json:"tiers"`
}

// PassWaitlistNotice is one email about the waitlist.
type PassWaitlistNotice struct {
	ID              int64  `json:"id"`
	AccountID       string `json:"account_id"`
	Kind            string `json:"kind"`
	Tier            string `json:"tier"`
	Position        int    `json:"position"`
	Friends         int    `json:"friends"`
	PlacesPerFriend int    `json:"places_per_friend"`
	MaxFriends      int    `json:"max_friends"`
	ReferralCode    string `json:"referral_code"`
	// BuyUntilUTC is the end of a guaranteed seat, or of the line's turn.
	BuyUntilUTC string `json:"buy_until_utc,omitempty"`
	// PriceCents is the monthly price, in notices about a seat to buy.
	PriceCents int64 `json:"price_cents,omitempty"`
	// KeepsPlace marks a guaranteed seat that may be let go without losing the place.
	KeepsPlace bool `json:"keeps_place,omitempty"`
	// Email is what the account gave when it joined. It may not be verified: the
	// gateway uses it only when no sign-in has an email.
	Email string `json:"email,omitempty"`
	// Reminder marks the second connect email.
	Reminder     bool   `json:"reminder,omitempty"`
	CreatedAtUTC string `json:"created_at_utc"`
}

// PassWaitlistRun reports one run of the waitlist job.
type PassWaitlistRun struct {
	Queued int // emails
	Missed int
	Sales  []PassSaleOpened
	States []PassSaleState
	Offers []PassWaitlistOffer
}

// PassSaleOpened is a sale that has just begun.
type PassSaleOpened struct {
	Tier      string
	Seats     int
	LineSeats int
	Planned   int // seats in the config
}

// PassSaleState is where a tier's sale stands.
type PassSaleState struct {
	Tier    string
	Phase   string
	Seats   int
	Sold    int
	SoldOut bool
}

// PassWaitlistOffer is a seat held for one account.
type PassWaitlistOffer struct {
	AccountID string
	Tier      string
}

type passLineEntry struct {
	accountID string
	friends   int
	front     bool
	base      int // 1-based joining order among the people who wait now
}

type passLineCache struct {
	refresh sync.Mutex // one reader at a time rebuilds the line

	mu    sync.Mutex
	lines map[string]passCachedLine
}

type passCachedLine struct {
	at    time.Time
	line  []passLineEntry
	index map[string]int
}

func (c *passLineCache) drop() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.lines = nil
}

// passNoPassSQL is true for a waitlist row w whose account has no Pass at ?3, and
// none whose renewal may still be recorded: it cannot buy another one.
const passNoPassSQL = `NOT EXISTS (SELECT 1 FROM pass_subscriptions p
                    WHERE p.account_id = w.account_id AND p.status IN (` + passLiveStatusSQL + `)
                      AND (p.current_period_end_ms > ?3 OR (p.cancel_at_period_end = 0 AND p.current_period_end_ms > ?3 - ` + passRenewalGraceMsSQL + `)))`

// passWaitsSQL reports whether the account is in the line, for one that has a row.
const passWaitsSQL = `SELECT EXISTS(SELECT 1 FROM pass_waitlist w WHERE w.account_id = ?1 AND w.tier = ?2 AND ` + passNoPassSQL + `)`

// passLineSQL lists who has a number for a tier, in joining order.
const passLineSQL = `
SELECT w.account_id,
       (SELECT COUNT(*) FROM pass_waitlist_friends f WHERE f.account_id = w.account_id AND f.created_at_ms > w.friends_from_ms),
       EXISTS(SELECT 1 FROM affiliate_attributions a
                JOIN plan_fee_charges c ON c.account_id = a.referred_account_id
               WHERE a.referrer_account_id = w.account_id AND a.blocked_reason = ''
                 AND c.tier = 'unlimited' AND c.funding <> 'operator_grant' AND c.price_credits >= ?2
                 AND (w.friends_from_ms = 0 OR julianday(a.attributed_at_utc) > julianday(w.friends_from_ms / 1000.0, 'unixepoch'))
                 AND NOT EXISTS (SELECT 1 FROM plan_fee_revocations r WHERE r.charge_id = c.id))
  FROM pass_waitlist w
 WHERE w.tier = ?1 AND w.state = 'waiting' AND w.eligible = 1
   AND ` + passNoPassSQL + `
 ORDER BY w.created_at_utc, w.id
 LIMIT ?4`

// orderPassLine sorts entries that are in joining order into the line people
// see: first those whose friend pays for Unlimited, then by joining place less
// the places earned. Someone who moved up goes before someone who did not.
func orderPassLine(line []passLineEntry, placesPerFriend, maxFriends int) []passLineEntry {
	out := append([]passLineEntry(nil), line...)
	place := func(e passLineEntry) int { return e.base - placesPerFriend*min(e.friends, maxFriends) }
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.front != b.front {
			return a.front
		}
		if pa, pb := place(a), place(b); pa != pb {
			return pa < pb
		}
		return a.base > b.base
	})
	return out
}

func passLineQ(ctx context.Context, q allowanceDB, tier string, nowMs int64) ([]passLineEntry, error) {
	rows, err := q.QueryContext(ctx, passLineSQL, tier, passFriendMinPaidCredits, nowMs, passLineMaxRows)
	if err != nil {
		return nil, fmt.Errorf("pass waitlist: line: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []passLineEntry
	for rows.Next() {
		e := passLineEntry{base: len(out) + 1}
		if err := rows.Scan(&e.accountID, &e.friends, &e.front); err != nil {
			return nil, fmt.Errorf("pass waitlist: scan line: %w", err)
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// passLine returns the ordered line of a tier and each account's place in it.
// It is cached briefly, because everyone who waits looks at the same line. While
// one request rebuilds it, others get the line from before.
func (s *Store) passLine(ctx context.Context, cfg config.PassWaitlistLineConfig, tier string, now time.Time) (passCachedLine, error) {
	c, found := s.passLines.get(tier)
	if found && c.fresh(now) {
		return c, nil
	}
	if !s.passLines.refresh.TryLock() {
		if found {
			return c, nil
		}
		s.passLines.refresh.Lock()
	}
	defer s.passLines.refresh.Unlock()
	if c, found = s.passLines.get(tier); found && c.fresh(now) {
		return c, nil
	}
	line, err := passLineQ(ctx, s.reader(), tier, now.UnixMilli())
	if err != nil {
		return passCachedLine{}, err
	}
	c = passCachedLine{at: now, line: orderPassLine(line, cfg.PlacesPerFriend, cfg.MaxFriends), index: make(map[string]int, len(line))}
	for i, e := range c.line {
		c.index[e.accountID] = i + 1
	}
	s.passLines.put(tier, c)
	return c, nil
}

func (c passCachedLine) fresh(now time.Time) bool {
	return now.Sub(c.at) < passLineCacheTTL && !now.Before(c.at)
}

func (c *passLineCache) get(tier string) (passCachedLine, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	line, ok := c.lines[tier]
	return line, ok
}

func (c *passLineCache) put(tier string, line passCachedLine) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.lines == nil {
		c.lines = map[string]passCachedLine{}
	}
	c.lines[tier] = line
}

// JoinPassWaitlist puts an account in the line for a Pass tier. Joining again
// keeps the place, unless the account bought a Pass: then it starts at the end.
func (s *Store) JoinPassWaitlist(ctx context.Context, accountID, tier, email string, facts PassWaitlistFacts, now time.Time) error {
	accountID = unlimTrim(accountID)
	normTier, ok := normalizePassTier(tier)
	if !unlimitedAccountIDPattern.MatchString(accountID) || !ok {
		return ErrPassInvalidTier
	}
	cfg := s.PassPlanConfig()
	now, email = utcNow(now), strings.TrimSpace(email)
	err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		if !cfg.WaitlistEnabled {
			// Nobody can join, but who waits can still say where to send emails.
			if waits, err := hasRow(ctx, conn, "pass waitlist member", `SELECT EXISTS(SELECT 1 FROM pass_waitlist WHERE account_id = ? AND tier = ? AND state <> 'bought')`, accountID, normTier); err != nil {
				return err
			} else if !waits || email == "" {
				return ErrPassWaitlistDisabled
			}
		}
		if closed, err := accountClosedQ(ctx, conn, accountID); err != nil {
			return err
		} else if closed {
			return ErrPlanInvalidInput
		}
		if err := recordBillingCompatFloorExec(ctx, conn, billingCompatContractPassPlan); err != nil {
			return fmt.Errorf("pass: compat floor: %w", err)
		}
		if _, err := conn.ExecContext(ctx, `
INSERT INTO pass_waitlist (account_id, tier, email, created_at_utc, friends_from_ms, eligible)
VALUES (?1, ?2, ?3, ?4, COALESCE((SELECT MAX(friends_from_ms) FROM pass_waitlist WHERE account_id = ?1), 0),
        COALESCE((SELECT MAX(eligible) FROM pass_waitlist WHERE account_id = ?1), -1))
ON CONFLICT(account_id, tier) DO UPDATE SET
    email = CASE WHEN excluded.email <> '' THEN excluded.email ELSE pass_waitlist.email END,
    created_at_utc = CASE WHEN pass_waitlist.state = 'bought' THEN excluded.created_at_utc ELSE pass_waitlist.created_at_utc END,
    state = CASE WHEN pass_waitlist.state = 'bought' THEN 'waiting' ELSE pass_waitlist.state END`,
			accountID, normTier, email, now.Format(unlimTSFmt)); err != nil {
			return fmt.Errorf("pass waitlist: join: %w", err)
		}
		if email != "" {
			if _, err := conn.ExecContext(ctx, `UPDATE pass_waitlist SET email = ? WHERE account_id = ?`, email, accountID); err != nil {
				return fmt.Errorf("pass waitlist: email: %w", err)
			}
		}
		if !cfg.Line.Enabled {
			return nil
		}
		return s.notePassWaitlistFactsTx(ctx, conn, accountID, facts, now)
	})
	return err
}

// passFriendToCountSQL finds who invited a new friend. The two times are RFC
// 3339 in UTC and are compared in Go, because their fractions vary in length.
const passFriendToCountSQL = `
SELECT a.referrer_account_id, a.attributed_at_utc,
       COALESCE((SELECT w.tier FROM pass_waitlist w WHERE w.account_id = a.referrer_account_id AND w.state = 'waiting' ORDER BY w.tier LIMIT 1), '')
  FROM affiliate_attributions a
 WHERE a.referred_account_id = ?1 AND a.blocked_reason = ''
   AND NOT EXISTS (SELECT 1 FROM pass_waitlist_friends f WHERE f.friend_account_id = ?1)`

type passFriendMatch struct{ referrer, tier string }

// passFriendToCountQ returns the person who gets a move for this account: it
// must be new to Malibu, may buy a Pass, and came through their link.
func passFriendToCountQ(ctx context.Context, q allowanceDB, accountID string, facts PassWaitlistFacts) (passFriendMatch, bool, error) {
	if facts.Eligible != 1 || facts.AccountCreatedAt.IsZero() {
		return passFriendMatch{}, false, nil
	}
	var m passFriendMatch
	var at string
	err := q.QueryRowContext(ctx, passFriendToCountSQL, accountID).Scan(&m.referrer, &at, &m.tier)
	if unlimNoRows(err) {
		return passFriendMatch{}, false, nil
	}
	if err != nil {
		return passFriendMatch{}, false, fmt.Errorf("pass waitlist: friend lookup: %w", err)
	}
	attributed, err := time.Parse(time.RFC3339Nano, at)
	if err != nil || m.tier == "" || attributed.Sub(facts.AccountCreatedAt) > passFriendNewWithin {
		return passFriendMatch{}, false, nil
	}
	return m, true, nil
}

func (s *Store) notePassWaitlistFactsTx(ctx context.Context, conn *sql.Conn, accountID string, facts PassWaitlistFacts, now time.Time) error {
	if facts.Eligible == 0 || facts.Eligible == 1 {
		if _, err := conn.ExecContext(ctx, `UPDATE pass_waitlist SET eligible = ? WHERE account_id = ? AND eligible <> ?`, facts.Eligible, accountID, facts.Eligible); err != nil {
			return fmt.Errorf("pass waitlist: eligibility: %w", err)
		}
	}
	m, ok, err := passFriendToCountQ(ctx, conn, accountID, facts)
	if err != nil || !ok {
		return err
	}
	if _, err := conn.ExecContext(ctx, `INSERT INTO pass_waitlist_friends (friend_account_id, account_id, created_at_ms) VALUES (?, ?, ?)`, accountID, m.referrer, now.UnixMilli()); err != nil {
		return fmt.Errorf("pass waitlist: count friend: %w", err)
	}
	var friends int
	if err := conn.QueryRowContext(ctx, `
SELECT COUNT(*) FROM pass_waitlist_friends f JOIN pass_waitlist w ON w.account_id = f.account_id AND w.tier = ?
 WHERE f.account_id = ? AND f.created_at_ms > w.friends_from_ms`, m.tier, m.referrer).Scan(&friends); err != nil {
		return fmt.Errorf("pass waitlist: count friends: %w", err)
	}
	if friends > s.PassPlanConfig().Line.MaxFriends {
		return nil // no more places to earn, so nothing to tell
	}
	return addPassWaitlistNoticeTx(ctx, conn, m.referrer, PassWaitlistNoticeFriend, accountID, m.tier, now)
}

func addPassWaitlistNoticeTx(ctx context.Context, conn *sql.Conn, accountID, kind, ref, tier string, now time.Time) error {
	if _, err := conn.ExecContext(ctx, `
INSERT INTO pass_waitlist_notices (account_id, kind, ref, tier, created_at_ms) VALUES (?, ?, ?, ?, ?)
ON CONFLICT(account_id, kind, ref) DO NOTHING`, accountID, kind, ref, tier, now.UnixMilli()); err != nil {
		return fmt.Errorf("pass waitlist: add notice: %w", err)
	}
	return nil
}

type passWaitlistRow struct {
	tier, state string
	eligible    int
	email       string
}

func passWaitlistRowsQ(ctx context.Context, q allowanceDB, accountID string) ([]passWaitlistRow, error) {
	rows, err := q.QueryContext(ctx, `SELECT tier, state, eligible, email FROM pass_waitlist WHERE account_id = ? ORDER BY tier LIMIT ?`, accountID, passWaitlistNoticeTiers)
	if err != nil {
		return nil, fmt.Errorf("pass waitlist: rows: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []passWaitlistRow
	for rows.Next() {
		var r passWaitlistRow
		if err := rows.Scan(&r.tier, &r.state, &r.eligible, &r.email); err != nil {
			return nil, fmt.Errorf("pass waitlist: scan row: %w", err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// GetPassWaitlistStatus returns the account's places in the line. It first
// stores what the gateway learned about the account since it joined, for
// example a GitHub sign-in added later.
func (s *Store) GetPassWaitlistStatus(ctx context.Context, accountID string, facts PassWaitlistFacts, now time.Time) (PassWaitlistStatus, error) {
	accountID = unlimTrim(accountID)
	if !unlimitedAccountIDPattern.MatchString(accountID) {
		return PassWaitlistStatus{}, ErrPlanInvalidInput
	}
	now = utcNow(now)
	cfg := s.PassPlanConfig()
	line := cfg.Line
	out := PassWaitlistStatus{
		LineEnabled: line.Enabled, PlacesPerFriend: line.PlacesPerFriend, MaxFriends: line.MaxFriends,
		Tiers: []PassWaitlistTierStatus{},
	}
	mine, err := passWaitlistRowsQ(ctx, s.db, accountID)
	if err != nil || len(mine) == 0 {
		return out, err
	}
	out.EmailMissing = true
	for _, r := range mine {
		out.EmailMissing = out.EmailMissing && r.email == ""
	}
	if !line.Enabled {
		for _, r := range mine {
			out.Tiers = append(out.Tiers, PassWaitlistTierStatus{Tier: r.tier, State: r.state})
		}
		return out, nil
	}
	// Only a change is worth a write lock.
	_, count, err := passFriendToCountQ(ctx, s.db, accountID, facts)
	if err != nil {
		return PassWaitlistStatus{}, err
	}
	changed := count
	for i := range mine {
		if facts.Eligible >= 0 && mine[i].eligible != facts.Eligible {
			changed, mine[i].eligible = true, facts.Eligible
		}
	}
	if changed {
		if err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
			return s.notePassWaitlistFactsTx(ctx, conn, accountID, facts, now)
		}); err != nil {
			return PassWaitlistStatus{}, err
		}
	}
	if e := mine[0].eligible; e >= 0 {
		ok := e == 1
		out.Eligible = &ok
	}
	if out.ReferralCode, err = s.passReferralCode(ctx, accountID, now); err != nil {
		return PassWaitlistStatus{}, err
	}
	// The place in the line matters more than the leaderboard.
	if board, err := s.passBoard(ctx, now); err == nil {
		out.Leaderboard = board.place(accountID)
	}
	waits := false
	for _, r := range mine {
		st, place, err := s.passWaitlistTierStatus(ctx, cfg, accountID, r, now)
		if err != nil {
			return PassWaitlistStatus{}, err
		}
		out.Front = out.Front || place.front
		// With a place in both lines, show what a new friend can still add.
		if st.Position > 0 && (!waits || place.friends < out.Friends) {
			out.Friends, waits = place.friends, true
		}
		out.Tiers = append(out.Tiers, st)
	}
	return out, nil
}

func (s *Store) passWaitlistTierStatus(ctx context.Context, cfg config.PassPlanConfig, accountID string, r passWaitlistRow, now time.Time) (PassWaitlistTierStatus, passLineEntry, error) {
	st, place, nowMs := PassWaitlistTierStatus{Tier: r.tier, State: r.state}, passLineEntry{}, now.UnixMilli()
	cur, err := s.passLine(ctx, cfg.Line, r.tier, now)
	if err != nil {
		return st, place, err
	}
	st.Waiting = len(cur.line)
	if r.state == PassLineBought {
		return st, place, nil
	}
	if r.state == PassLineOffered {
		_, ends, err := passOfferQ(ctx, s.db, accountID, r.tier, nowMs)
		if err != nil {
			return st, place, err
		}
		if ends > 0 {
			st.CanBuy, st.Guaranteed, st.BuyUntilUTC = passCheckoutOpen(cfg), true, passUTC(ends)
			return st, place, nil
		}
		st.State = PassLineWaiting // the job puts it at the end within a minute
	}
	if r.eligible != 1 {
		return st, place, nil
	}
	if waits, err := hasRow(ctx, s.db, "pass waitlist waits", passWaitsSQL, accountID, r.tier, nowMs); err != nil || !waits {
		return st, place, err
	}
	if st.Position = cur.index[accountID]; st.Position > 0 {
		place = cur.line[st.Position-1]
	} else {
		// Joined after the cached line was read: at its end, for a few seconds.
		st.Waiting++
		st.Position = st.Waiting
	}
	sale, on, err := passSaleQ(ctx, s.db, cfg.Line, r.tier, true)
	if err != nil {
		return st, place, err
	}
	if on && sale.phase(nowMs) == PassSaleLine {
		st.CanBuy, err = s.passCanBuy(ctx, cfg, accountID, r.tier, nowMs)
		st.BuyUntilUTC = passUTC(sale.lineUntilMs)
	}
	return st, place, err
}

// passReferralCode returns the account's referral code and makes one if needed.
// It is "" while the affiliate program, which stores who invited whom, is off.
func (s *Store) passReferralCode(ctx context.Context, accountID string, now time.Time) (string, error) {
	if !s.AffiliateConfig().Enabled {
		return "", nil
	}
	var code string
	err := s.db.QueryRowContext(ctx, `SELECT code FROM affiliate_profiles WHERE account_id = ?`, accountID).Scan(&code)
	if err == nil {
		return code, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("pass waitlist: referral code: %w", err)
	}
	err = s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		p, err := ensureAffiliateProfileTx(ctx, conn, accountID, now)
		code = p.Code
		return err
	})
	return code, err
}

// passWelcomeSQL lists, in joining order, who was not told yet whether they have
// a number. Someone who was asked to add GitHub, and did, is told the number. An
// account that was not checked yet waits for the gateway's check.
const passWelcomeSQL = `
SELECT w.account_id, MIN(w.tier), CASE MAX(w.eligible) WHEN 1 THEN 'joined' ELSE 'connect' END, ''
  FROM pass_waitlist w
 WHERE w.tier IN ('pass','pass_plus') AND w.state = 'waiting' AND w.eligible IN (0, 1)
   AND NOT EXISTS (SELECT 1 FROM pass_waitlist_notices n
                    WHERE n.account_id = w.account_id AND n.kind = CASE w.eligible WHEN 1 THEN 'joined' ELSE 'connect' END AND n.ref = '')
 GROUP BY w.account_id ORDER BY MIN(w.created_at_utc) LIMIT ?1`

// passConnectAgainSQL lists who was asked to add GitHub between ?2 and ?3, has
// not, and was not reminded.
const passConnectAgainSQL = `
SELECT n.account_id, n.tier, 'connect', '` + passConnectReminderRef + `'
  FROM pass_waitlist_notices n
 WHERE n.kind = 'connect' AND n.created_at_ms > ?2 AND n.created_at_ms <= ?3 AND n.ref = ''
   AND EXISTS (SELECT 1 FROM pass_waitlist w WHERE w.account_id = n.account_id AND w.tier = n.tier AND w.state = 'waiting' AND w.eligible <> 1)
   AND NOT EXISTS (SELECT 1 FROM pass_waitlist_notices r WHERE r.account_id = n.account_id AND r.kind = 'connect' AND r.ref = '` + passConnectReminderRef + `')
 ORDER BY n.created_at_ms LIMIT ?1`

const passWelcomesSentSQL = `SELECT COUNT(*) FROM pass_waitlist_notices WHERE kind IN ('joined','connect') AND created_at_ms > ?`

// passWaitlistPairs runs a query for account and tier, and maybe kind and ref.
func (s *Store) passWaitlistPairs(ctx context.Context, query string, args ...any) ([][4]string, error) {
	rows, err := s.reader().QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("pass waitlist: list: %w", err)
	}
	defer func() { _ = rows.Close() }()
	cols, err := rows.Columns()
	if err != nil {
		return nil, fmt.Errorf("pass waitlist: columns: %w", err)
	}
	var out [][4]string
	for rows.Next() {
		var p [4]string
		if err := rows.Scan([]any{&p[0], &p[1], &p[2], &p[3]}[:len(cols)]...); err != nil {
			return nil, fmt.Errorf("pass waitlist: scan: %w", err)
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// welcomePassWaitlist queues the emails that say which number someone has, or
// how to get one, and one reminder of the latter.
func (s *Store) welcomePassWaitlist(ctx context.Context, now time.Time) (int, error) {
	var sent int
	if err := s.reader().QueryRowContext(ctx, passWelcomesSentSQL, now.Add(-passWaitlistNoticeAge).UnixMilli()).Scan(&sent); err != nil {
		return 0, fmt.Errorf("pass waitlist: count welcomes: %w", err)
	}
	if sent >= maxPassWaitlistWelcomes {
		return 0, nil
	}
	people, err := s.passWaitlistPairs(ctx, passWelcomeSQL, passLineBatch)
	if err != nil {
		return 0, err
	}
	asked := now.Add(-passConnectReminderAfter)
	again, err := s.passWaitlistPairs(ctx, passConnectAgainSQL, passLineBatch, asked.Add(-passConnectReminderAfter).UnixMilli(), asked.UnixMilli())
	if err != nil {
		return 0, err
	}
	if people = append(people, again...); len(people) == 0 {
		return 0, nil
	}
	affiliate := s.AffiliateConfig().Enabled
	err = s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		for _, p := range people {
			if affiliate && p[2] == PassWaitlistNoticeJoined {
				if _, err := ensureAffiliateProfileTx(ctx, conn, p[0], now); err != nil {
					return err
				}
			}
			if err := addPassWaitlistNoticeTx(ctx, conn, p[0], p[2], p[3], p[1], now); err != nil {
				return err
			}
		}
		return nil
	})
	return len(people), err
}

// passUncheckedSQL lists who waits without a number.
const passUncheckedSQL = `SELECT id, account_id, tier FROM pass_waitlist WHERE id > ? AND state = 'waiting' AND eligible <> 1 ORDER BY id LIMIT ?`

// ListPassWaitlistUnchecked returns, by ascending id above afterID, the accounts
// that wait without a number. The gateway looks at them again from time to time,
// because a GitHub account gets older and pay-as-you-go use grows.
func (s *Store) ListPassWaitlistUnchecked(ctx context.Context, afterID int64, limit int) ([]PassWaitlistNotice, error) {
	if afterID < 0 || limit < 1 || limit > maxPassWaitlistNotices {
		return nil, ErrPlanInvalidInput
	}
	out := []PassWaitlistNotice{}
	if !s.PassPlanConfig().Line.Enabled {
		return out, nil
	}
	rows, err := s.reader().QueryContext(ctx, passUncheckedSQL, afterID, limit)
	if err != nil {
		return nil, fmt.Errorf("pass waitlist: unchecked: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		n := PassWaitlistNotice{Kind: "check"}
		if err := rows.Scan(&n.ID, &n.AccountID, &n.Tier); err != nil {
			return nil, fmt.Errorf("pass waitlist: scan unchecked: %w", err)
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

const passWaitlistNoticesSQL = `
SELECT n.id, n.account_id, n.kind, n.tier, n.created_at_ms, n.ref = '` + passConnectReminderRef + `',
       COALESCE((SELECT o.expires_at_ms FROM pass_waitlist_offers o WHERE n.kind = 'offer' AND o.id = CAST(n.ref AS INTEGER) AND o.result = ''), 0),
       COALESCE((SELECT o.offered_at_ms FROM pass_waitlist_offers o WHERE n.kind = 'offer' AND o.id = CAST(n.ref AS INTEGER) AND o.result = ''), 0),
       COALESCE((SELECT w.email FROM pass_waitlist w WHERE n.kind <> 'connect' AND w.account_id = n.account_id AND w.tier = n.tier), ''),
       (SELECT COUNT(*) FROM pass_waitlist_friends f WHERE f.account_id = n.account_id
           AND f.created_at_ms > (SELECT w.friends_from_ms FROM pass_waitlist w WHERE w.account_id = n.account_id AND w.tier = n.tier)),
       COALESCE((SELECT p.code FROM affiliate_profiles p WHERE p.account_id = n.account_id), '')
  FROM pass_waitlist_notices n
 WHERE n.kind IN (?4, ?5, ?6) AND n.created_at_ms > ?1 AND +n.id > ?2
   AND (n.kind <> 'offer' OR EXISTS (SELECT 1 FROM pass_waitlist_offers o WHERE o.id = CAST(n.ref AS INTEGER) AND o.result = '' AND o.expires_at_ms > ?7))
   AND (n.kind <> 'sale' OR n.ref IN (?8, ?9))
   AND EXISTS (SELECT 1 FROM pass_waitlist w WHERE w.account_id = n.account_id AND w.tier = n.tier
                AND w.state = CASE n.kind WHEN 'offer' THEN 'offered' ELSE 'waiting' END
                AND (w.eligible = 1) = (n.kind <> 'connect'))
 ORDER BY +n.id LIMIT ?3`

// passWaitlistNoticeSQL reads the next notice by its ID, for the check right
// before each email.
var passWaitlistNoticeSQL = strings.NewReplacer("notices n\n", "notices n NOT INDEXED\n", "+n.id", "n.id").Replace(passWaitlistNoticesSQL)

// ListPassWaitlistNotices returns, by ascending id above afterID, the emails
// about the waitlist that still make sense: those about seats to buy now, or all others.
// The gateway sends each one once, and reads it alone (limit 1) right before that:
// then an email about a seat is held back from an account that cannot buy.
func (s *Store) ListPassWaitlistNotices(ctx context.Context, sale bool, afterID int64, limit int, now time.Time) ([]PassWaitlistNotice, error) {
	if afterID < 0 || limit < 1 || limit > maxPassWaitlistNotices {
		return nil, ErrPlanInvalidInput
	}
	out := []PassWaitlistNotice{}
	cfg := s.PassPlanConfig()
	line := cfg.Line
	if !line.Enabled {
		return out, nil
	}
	now = utcNow(now)
	query, kinds := passWaitlistNoticesSQL, [3]string{PassWaitlistNoticeJoined, PassWaitlistNoticeConnect, PassWaitlistNoticeFriend}
	if limit == 1 {
		query = passWaitlistNoticeSQL
	}
	// What the sale of each tier allows to say now, and until when it holds.
	var current [2]string
	says, until := map[string]string{}, map[string]int64{}
	if sale {
		if !passCheckoutOpen(cfg) {
			return out, nil
		}
		kinds = [3]string{PassWaitlistNoticeOffer, passWaitlistNoticeSale}
		for i, tier := range []string{PassTierStandard, PassTierPlus} {
			kind, cur, err := s.passSaleNoticeQ(ctx, s.reader(), cfg, tier, now)
			if err != nil {
				return nil, err
			}
			if kind != "" {
				current[i], says[tier] = strconv.FormatInt(cur.id, 10), kind
			}
			if kind == PassWaitlistNoticeLine {
				until[tier] = cur.lineUntilMs
			}
		}
	}
	rows, err := s.reader().QueryContext(ctx, query, now.Add(-passWaitlistNoticeAge).UnixMilli(), afterID, limit, kinds[0], kinds[1], kinds[2], now.UnixMilli(), current[0], current[1])
	if err != nil {
		return nil, fmt.Errorf("pass waitlist: notices: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		n := PassWaitlistNotice{PlacesPerFriend: line.PlacesPerFriend, MaxFriends: line.MaxFriends}
		var createdMs, endsMs, offeredMs int64
		if err := rows.Scan(&n.ID, &n.AccountID, &n.Kind, &n.Tier, &createdMs, &n.Reminder, &endsMs, &offeredMs, &n.Email, &n.Friends, &n.ReferralCode); err != nil {
			return nil, fmt.Errorf("pass waitlist: scan notice: %w", err)
		}
		n.CreatedAtUTC = passUTC(createdMs)
		n.KeepsPlace = n.Kind == PassWaitlistNoticeOffer && !passOfferFair(offeredMs, endsMs)
		if n.Kind == passWaitlistNoticeSale {
			n.Kind, endsMs = says[n.Tier], until[n.Tier]
		}
		if sale {
			tierCfg, _ := cfg.TierConfig(n.Tier)
			n.PriceCents = tierCfg.PriceCents
		}
		if endsMs > 0 {
			n.BuyUntilUTC = passUTC(endsMs)
		}
		out = append(out, n)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("pass waitlist: notices: %w", err)
	}
	if sale && limit == 1 && len(out) == 1 {
		if ok, err := passMayBuyQ(ctx, s.reader(), out[0].AccountID); err != nil || !ok {
			return []PassWaitlistNotice{}, err
		}
	}
	for i := range out {
		if sale || out[i].Kind == PassWaitlistNoticeConnect {
			continue
		}
		cur, err := s.passLine(ctx, line, out[i].Tier, now)
		if err != nil {
			return nil, err
		}
		out[i].Position = cur.index[out[i].AccountID]
	}
	return out, nil
}
