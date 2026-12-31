package billing

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/config"
)

// The Pass waitlist as a line (SPEC-005 §2.1m). People wait in joining order. A
// new friend who joins through someone's referral link moves that person up. Free
// seats are held for people in the line, for a limited time each, and are not
// sold to anyone else while somebody waits.

const (
	PassLineWaiting = "waiting"
	PassLineOffered = "offered"
	PassLineBought  = "bought"
	PassLineMissed  = "missed"

	passLaneFront = "front" // a friend pays for Unlimited
	passLaneOrder = "order" // joining order
	passLaneMoved = "moved" // order after the moves

	PassWaitlistNoticeJoined = "joined"
	PassWaitlistNoticeFriend = "friend"
	PassWaitlistNoticeOffer  = "offer"

	// passOfferGrace keeps the seat after the offer ends, so that a card page
	// opened in the last minute can still be paid.
	passOfferGrace = 45 * time.Minute
	// passFriendNewWithin is how long after its creation an account may be
	// attributed and still be a new friend. It happens in the first sign-in.
	passFriendNewWithin = 24 * time.Hour
	// passFriendMinPaidCredits separates a paid Unlimited period from the $1 trial.
	passFriendMinPaidCredits = 10_000_000

	// passRenewalGrace keeps the seat of a Pass that should renew until its
	// renewal is recorded, also when that takes long.
	passRenewalGrace = 72 * time.Hour

	passLineCacheTTL        = 10 * time.Second
	passLineMaxRows         = 50_000
	passLineBatch           = 100
	passWaitlistNoticeAge   = 3 * 24 * time.Hour
	maxPassWaitlistNotices  = 500
	passWaitlistNoticeTiers = 2
	// maxPassWaitlistWelcomes bounds the welcome emails in the notice window, so
	// that the gateway, which reads 5,000 notices at a time, sees all of them.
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
CREATE TABLE IF NOT EXISTS pass_waitlist_offers (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    account_id TEXT NOT NULL,
    tier TEXT NOT NULL CHECK(tier IN ('pass','pass_plus')),
    lane TEXT NOT NULL CHECK(lane IN ('front','order','moved')),
    offered_at_ms INTEGER NOT NULL,
    expires_at_ms INTEGER NOT NULL CHECK(expires_at_ms > offered_at_ms),
    result TEXT NOT NULL DEFAULT '' CHECK(result IN ('','bought','missed','withdrawn')),
    closed_at_ms INTEGER NOT NULL DEFAULT 0
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_pass_waitlist_offers_open ON pass_waitlist_offers(account_id) WHERE result = '';
CREATE INDEX IF NOT EXISTS idx_pass_waitlist_offers_tier ON pass_waitlist_offers(tier, result, expires_at_ms);
CREATE INDEX IF NOT EXISTS idx_pass_waitlist_offers_lane ON pass_waitlist_offers(tier, lane);
CREATE TABLE IF NOT EXISTS pass_waitlist_notices (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    account_id TEXT NOT NULL,
    kind TEXT NOT NULL CHECK(kind IN ('joined','friend','offer')),
    ref TEXT NOT NULL,
    tier TEXT NOT NULL,
    created_at_ms INTEGER NOT NULL,
    UNIQUE(account_id, kind, ref)
);
CREATE INDEX IF NOT EXISTS idx_pass_waitlist_notices_kind ON pass_waitlist_notices(kind, created_at_ms);
`

func (s *Store) ensurePassWaitlistTables(ctx context.Context) error {
	for _, col := range []struct{ name, ddl string }{
		{"state", `ALTER TABLE pass_waitlist ADD COLUMN state TEXT NOT NULL DEFAULT 'waiting' CHECK(state IN ('waiting','offered','bought','missed'))`},
		// eligible: 1 may buy a Pass, 0 may not yet, -1 not checked yet.
		{"eligible", `ALTER TABLE pass_waitlist ADD COLUMN eligible INTEGER NOT NULL DEFAULT -1 CHECK(eligible IN (-1,0,1))`},
		// blocked: 1 while the job cannot offer a seat, for example because of a ban.
		{"blocked", `ALTER TABLE pass_waitlist ADD COLUMN blocked INTEGER NOT NULL DEFAULT 0 CHECK(blocked IN (0,1))`},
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
	// Position counts from 1; 0 means not in the line now.
	Position          int    `json:"position"`
	Waiting           int    `json:"waiting"`
	OfferExpiresAtUTC string `json:"offer_expires_at_utc,omitempty"`
}

// PassWaitlistStatus is an account's view of the Pass waitlist.
type PassWaitlistStatus struct {
	LineEnabled     bool                     `json:"line_enabled"`
	PlacesPerFriend int                      `json:"places_per_friend"`
	MaxFriends      int                      `json:"max_friends"`
	OfferHours      int                      `json:"offer_hours"`
	Friends         int                      `json:"friends"`
	Front           bool                     `json:"front"`
	Eligible        *bool                    `json:"eligible,omitempty"`
	ReferralCode    string                   `json:"referral_code,omitempty"`
	Tiers           []PassWaitlistTierStatus `json:"tiers"`
}

// PassWaitlistNotice is one email about the waitlist.
type PassWaitlistNotice struct {
	ID                int64  `json:"id"`
	AccountID         string `json:"account_id"`
	Kind              string `json:"kind"`
	Tier              string `json:"tier"`
	Position          int    `json:"position"`
	Friends           int    `json:"friends"`
	PlacesPerFriend   int    `json:"places_per_friend"`
	MaxFriends        int    `json:"max_friends"`
	OfferHours        int    `json:"offer_hours"`
	ReferralCode      string `json:"referral_code"`
	OfferExpiresAtUTC string `json:"offer_expires_at_utc,omitempty"`
	CreatedAtUTC      string `json:"created_at_utc"`
}

// PassWaitlistRun reports one run of the waitlist job.
type PassWaitlistRun struct {
	Welcomed int
	Missed   int
	Offers   []PassWaitlistOffer
}

// PassWaitlistOffer is a seat held for one account.
type PassWaitlistOffer struct {
	AccountID string
	Tier      string
	Lane      string
}

type passLineEntry struct {
	accountID string
	eligible  int
	blocked   bool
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

// passLineSQL lists who waits for a tier, in joining order. Someone who has a
// Pass cannot buy another one, so they are not in the line.
const passLineSQL = `
SELECT w.account_id, w.eligible, w.blocked,
       (SELECT COUNT(*) FROM pass_waitlist_friends f WHERE f.account_id = w.account_id AND f.created_at_ms > w.friends_from_ms),
       EXISTS(SELECT 1 FROM affiliate_attributions a
                JOIN plan_fee_charges c ON c.account_id = a.referred_account_id
               WHERE a.referrer_account_id = w.account_id AND a.blocked_reason = ''
                 AND c.funding <> 'operator_grant' AND c.price_credits >= ?2
                 AND (w.friends_from_ms = 0 OR a.attributed_at_utc > strftime('%Y-%m-%dT%H:%M:%fZ', w.friends_from_ms / 1000.0, 'unixepoch'))
                 AND NOT EXISTS (SELECT 1 FROM plan_fee_revocations r WHERE r.charge_id = c.id))
  FROM pass_waitlist w
 WHERE w.tier = ?1 AND w.state = 'waiting'
   AND NOT EXISTS (SELECT 1 FROM pass_subscriptions p
                    WHERE p.account_id = w.account_id AND p.status IN (` + passLiveStatusSQL + `) AND p.current_period_end_ms > ?3)
 ORDER BY w.created_at_utc, w.id
 LIMIT ?4`

const passHeldSeatsSQL = `SELECT COUNT(*) FROM pass_waitlist_offers WHERE tier = ? AND result = '' AND expires_at_ms > ?`

const passAnyoneWaitsSQL = `
SELECT EXISTS(SELECT 1 FROM pass_waitlist w
 WHERE w.tier = ?1 AND w.state = 'waiting' AND w.eligible <> 0 AND w.blocked = 0
   AND NOT EXISTS (SELECT 1 FROM pass_subscriptions p
                    WHERE p.account_id = w.account_id AND p.status IN (` + passLiveStatusSQL + `) AND p.current_period_end_ms > ?2))`

const passOpenOfferSQL = `SELECT id, tier, expires_at_ms FROM pass_waitlist_offers WHERE account_id = ? AND result = ''`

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
		if err := rows.Scan(&e.accountID, &e.eligible, &e.blocked, &e.friends, &e.front); err != nil {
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

func passHeldSeatsQ(ctx context.Context, q allowanceDB, tier string, nowMs int64) (int, error) {
	var n int
	if err := q.QueryRowContext(ctx, passHeldSeatsSQL, tier, nowMs-passOfferGrace.Milliseconds()).Scan(&n); err != nil {
		return 0, fmt.Errorf("pass waitlist: held seats: %w", err)
	}
	return n, nil
}

// passOfferQ returns when the account's open offer for tier ends, or 0.
func passOfferQ(ctx context.Context, q allowanceDB, accountID, tier string) (int64, error) {
	var id, expiresMs int64
	var offered string
	err := q.QueryRowContext(ctx, passOpenOfferSQL, accountID).Scan(&id, &offered, &expiresMs)
	if unlimNoRows(err) || (err == nil && offered != tier) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("pass waitlist: offer lookup: %w", err)
	}
	return expiresMs, nil
}

// passSeatFreeQ is nil when the account may take a seat of tier now, with n
// seats already taken. A held seat is only for the account it is held for. With
// openPage, which is before the card page opens, an offer must still run and
// nobody passes the line; at the payment the grace applies.
func passSeatFreeQ(ctx context.Context, q allowanceDB, cfg config.PassPlanConfig, accountID, tier string, n, seats int, openPage, invited bool, nowMs int64) error {
	if n >= seats {
		return ErrPassSoldOut
	}
	if !cfg.Line.Enabled {
		return nil
	}
	ends, err := passOfferQ(ctx, q, accountID, tier)
	if err != nil {
		return err
	}
	if !openPage {
		ends += passOfferGrace.Milliseconds()
	}
	if ends > nowMs {
		return nil
	}
	free, err := passFreeSeatsQ(ctx, q, tier, seats, nowMs)
	if err != nil {
		return err
	}
	if free <= 0 {
		return ErrPassSoldOut
	}
	if openPage && !invited {
		waits, err := hasRow(ctx, q, "pass waitlist", passAnyoneWaitsSQL, tier, nowMs)
		if err != nil {
			return err
		}
		if waits {
			return ErrPassSoldOut
		}
	}
	return nil
}

// passBoughtTx ends the account's wait after it bought a Pass.
func passBoughtTx(ctx context.Context, conn *sql.Conn, accountID, tier string, nowMs int64) error {
	if _, err := conn.ExecContext(ctx, `
UPDATE pass_waitlist_offers SET result = CASE WHEN tier = ? THEN 'bought' ELSE 'withdrawn' END, closed_at_ms = ?
 WHERE account_id = ? AND result = ''`, tier, nowMs, accountID); err != nil {
		return fmt.Errorf("pass waitlist: close offer: %w", err)
	}
	if _, err := conn.ExecContext(ctx, `UPDATE pass_waitlist SET state = 'bought', friends_from_ms = ? WHERE account_id = ?`, nowMs, accountID); err != nil {
		return fmt.Errorf("pass waitlist: leave line: %w", err)
	}
	return nil
}

// JoinPassWaitlist puts an account in the line for a Pass tier. Joining again
// keeps the place, unless the account bought a Pass or let a seat go: then it
// starts at the end.
func (s *Store) JoinPassWaitlist(ctx context.Context, accountID, tier, email string, facts PassWaitlistFacts, now time.Time) error {
	accountID = unlimTrim(accountID)
	normTier, ok := normalizePassTier(tier)
	if !unlimitedAccountIDPattern.MatchString(accountID) || !ok {
		return ErrPassInvalidTier
	}
	cfg := s.PassPlanConfig()
	if !cfg.WaitlistEnabled {
		return ErrPassWaitlistDisabled
	}
	now = utcNow(now)
	err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		if closed, err := accountClosedQ(ctx, conn, accountID); err != nil {
			return err
		} else if closed {
			return ErrPlanInvalidInput
		}
		if err := recordBillingCompatFloorExec(ctx, conn, billingCompatContractPassPlan); err != nil {
			return fmt.Errorf("pass: compat floor: %w", err)
		}
		// Someone who let a seat go may join again before the job has ended the offer.
		var offerID, endsMs int64
		var offered string
		if err := conn.QueryRowContext(ctx, passOpenOfferSQL, accountID).Scan(&offerID, &offered, &endsMs); err != nil && !unlimNoRows(err) {
			return fmt.Errorf("pass waitlist: offer lookup: %w", err)
		}
		if offerID > 0 && offered == normTier && endsMs <= now.UnixMilli() {
			tierCfg, _ := cfg.TierConfig(normTier)
			taken, err := passTakenSeatsQ(ctx, conn, normTier, now.UnixMilli())
			if err != nil {
				return err
			}
			if _, err := endPassOfferTx(ctx, conn, offerID, accountID, normTier, taken >= tierCfg.MaxActiveSubscribers, now.UnixMilli()); err != nil {
				return err
			}
		}
		if _, err := conn.ExecContext(ctx, `
INSERT INTO pass_waitlist (account_id, tier, email, created_at_utc)
VALUES (?, ?, ?, ?)
ON CONFLICT(account_id, tier) DO UPDATE SET
    email = CASE WHEN excluded.email <> '' THEN excluded.email ELSE pass_waitlist.email END,
    created_at_utc = CASE WHEN pass_waitlist.state IN ('bought','missed') THEN excluded.created_at_utc ELSE pass_waitlist.created_at_utc END,
    state = CASE WHEN pass_waitlist.state IN ('bought','missed') THEN 'waiting' ELSE pass_waitlist.state END`,
			accountID, normTier, strings.TrimSpace(email), now.Format(unlimTSFmt)); err != nil {
			return fmt.Errorf("pass waitlist: join: %w", err)
		}
		if !cfg.Line.Enabled {
			return nil
		}
		return s.notePassWaitlistFactsTx(ctx, conn, accountID, facts, now)
	})
	return err
}

// endPassOfferTx closes an open offer and reports whether the account missed its
// seat. With keepPlace it waits on in its old place, because it could not take
// the seat. Otherwise it leaves the line, and the friends it invited before,
// who moved it up for this seat, do not count again.
func endPassOfferTx(ctx context.Context, conn *sql.Conn, offerID int64, accountID, tier string, keepPlace bool, nowMs int64) (bool, error) {
	result := "missed"
	if keepPlace {
		result = "withdrawn"
	}
	res, err := conn.ExecContext(ctx, `UPDATE pass_waitlist_offers SET result = ?, closed_at_ms = ? WHERE id = ? AND result = ''`, result, nowMs, offerID)
	if err != nil {
		return false, fmt.Errorf("pass waitlist: end offer: %w", err)
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return false, nil // bought in the meantime
	}
	if keepPlace {
		_, err = conn.ExecContext(ctx, `UPDATE pass_waitlist SET state = 'waiting' WHERE account_id = ? AND tier = ? AND state = 'offered'`, accountID, tier)
	} else {
		_, err = conn.ExecContext(ctx, `UPDATE pass_waitlist SET state = 'missed', friends_from_ms = ? WHERE account_id = ? AND tier = ? AND state = 'offered'`, nowMs, accountID, tier)
	}
	if err != nil {
		return false, fmt.Errorf("pass waitlist: leave seat: %w", err)
	}
	return !keepPlace, nil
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
}

func passWaitlistRowsQ(ctx context.Context, q allowanceDB, accountID string) ([]passWaitlistRow, error) {
	rows, err := q.QueryContext(ctx, `SELECT tier, state, eligible FROM pass_waitlist WHERE account_id = ? ORDER BY tier LIMIT ?`, accountID, passWaitlistNoticeTiers)
	if err != nil {
		return nil, fmt.Errorf("pass waitlist: rows: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []passWaitlistRow
	for rows.Next() {
		var r passWaitlistRow
		if err := rows.Scan(&r.tier, &r.state, &r.eligible); err != nil {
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
	line := s.PassPlanConfig().Line
	out := PassWaitlistStatus{
		LineEnabled: line.Enabled, PlacesPerFriend: line.PlacesPerFriend, MaxFriends: line.MaxFriends, OfferHours: line.OfferHours,
		Tiers: []PassWaitlistTierStatus{},
	}
	mine, err := passWaitlistRowsQ(ctx, s.db, accountID)
	if err != nil || len(mine) == 0 {
		return out, err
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
	waits := false
	for _, r := range mine {
		st, place, err := s.passWaitlistTierStatus(ctx, line, accountID, r, now)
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

func (s *Store) passWaitlistTierStatus(ctx context.Context, line config.PassWaitlistLineConfig, accountID string, r passWaitlistRow, now time.Time) (PassWaitlistTierStatus, passLineEntry, error) {
	st, none := PassWaitlistTierStatus{Tier: r.tier, State: r.state}, passLineEntry{}
	cur, err := s.passLine(ctx, line, r.tier, now)
	if err != nil {
		return st, none, err
	}
	st.Waiting = len(cur.line)
	switch r.state {
	case PassLineWaiting:
		if st.Position = cur.index[accountID]; st.Position > 0 {
			return st, cur.line[st.Position-1], nil
		}
		// Joined after the cached line was read: at its end, for a few seconds.
		_, hasPass, err := currentPassSubscriptionTx(ctx, s.db, accountID, now.UnixMilli())
		if err != nil {
			return st, none, err
		}
		if !hasPass {
			st.Waiting++
			st.Position = st.Waiting
		}
	case PassLineOffered:
		ends, err := passOfferQ(ctx, s.db, accountID, r.tier)
		if err != nil {
			return st, none, err
		}
		if ends > now.UnixMilli() {
			st.OfferExpiresAtUTC = time.UnixMilli(ends).UTC().Format(time.RFC3339)
		} else {
			st.State = PassLineMissed // the job records it once the grace is over
		}
	}
	return st, none, nil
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

const passWelcomeSQL = `
SELECT w.account_id, MIN(w.tier) FROM pass_waitlist w
 WHERE w.tier IN ('pass','pass_plus') AND w.state = 'waiting'
   AND NOT EXISTS (SELECT 1 FROM pass_waitlist_notices n WHERE n.account_id = w.account_id AND n.kind = 'joined' AND n.ref = '')
 GROUP BY w.account_id LIMIT ?`

const passWelcomesSentSQL = `SELECT COUNT(*) FROM pass_waitlist_notices WHERE kind = 'joined' AND created_at_ms > ?`

const passOpenOffersSQL = `
SELECT o.id, o.account_id, COALESCE((SELECT w.eligible FROM pass_waitlist w WHERE w.account_id = o.account_id AND w.tier = o.tier), 0),
       EXISTS(SELECT 1 FROM pass_waitlist_offers b WHERE b.account_id = o.account_id AND b.tier = o.tier AND b.result = 'withdrawn')
  FROM pass_waitlist_offers o WHERE o.tier = ? AND o.result = ''`

const passEndedOffersSQL = `SELECT id, account_id, tier FROM pass_waitlist_offers WHERE tier = ? AND result = '' AND expires_at_ms <= ? ORDER BY expires_at_ms LIMIT ?`

// RunPassWaitlist does one step of the line's work: it queues the welcome
// email, ends offers that ran out, and holds free seats for the next people.
func (s *Store) RunPassWaitlist(ctx context.Context, now time.Time) (PassWaitlistRun, error) {
	var run PassWaitlistRun
	cfg := s.PassPlanConfig()
	if !cfg.Line.Enabled {
		return run, nil
	}
	now = utcNow(now)
	defer s.passLines.drop()
	var err error
	if run.Welcomed, err = s.welcomePassWaitlist(ctx, now); err != nil {
		return run, err
	}
	for _, tier := range []string{PassTierStandard, PassTierPlus} {
		if err := s.withdrawPassOffers(ctx, tier, now); err != nil {
			return run, err
		}
		tierCfg, _ := cfg.TierConfig(tier)
		n, err := s.endPassOffers(ctx, tier, tierCfg.MaxActiveSubscribers, now)
		run.Missed += n
		if err != nil {
			return run, err
		}
		if !cfg.Line.OffersEnabled || !cfg.SalesEnabled || !cfg.RevocationEnabled {
			continue
		}
		offers, err := s.offerPassSeats(ctx, cfg, tier, now)
		run.Offers = append(run.Offers, offers...)
		if err != nil {
			return run, err
		}
	}
	return run, nil
}

func (s *Store) passWaitlistPairs(ctx context.Context, query string, args ...any) ([][2]string, error) {
	rows, err := s.reader().QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("pass waitlist: list: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out [][2]string
	for rows.Next() {
		var p [2]string
		if err := rows.Scan(&p[0], &p[1]); err != nil {
			return nil, fmt.Errorf("pass waitlist: scan: %w", err)
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func (s *Store) welcomePassWaitlist(ctx context.Context, now time.Time) (int, error) {
	var sent int
	if err := s.reader().QueryRowContext(ctx, passWelcomesSentSQL, now.Add(-passWaitlistNoticeAge).UnixMilli()).Scan(&sent); err != nil {
		return 0, fmt.Errorf("pass waitlist: count welcomes: %w", err)
	}
	if sent >= maxPassWaitlistWelcomes {
		return 0, nil
	}
	people, err := s.passWaitlistPairs(ctx, passWelcomeSQL, passLineBatch)
	if err != nil || len(people) == 0 {
		return 0, err
	}
	affiliate := s.AffiliateConfig().Enabled
	err = s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		for _, p := range people {
			if affiliate {
				if _, err := ensureAffiliateProfileTx(ctx, conn, p[0], now); err != nil {
					return err
				}
			}
			if err := addPassWaitlistNoticeTx(ctx, conn, p[0], PassWaitlistNoticeJoined, "", p[1], now); err != nil {
				return err
			}
		}
		return nil
	})
	return len(people), err
}

// withdrawPassOffers takes back the seats held for accounts that cannot buy any
// more: closed, frozen, banned, or found not to qualify. They keep their place
// once; otherwise an account could hold a seat for as long as it likes.
func (s *Store) withdrawPassOffers(ctx context.Context, tier string, now time.Time) error {
	rows, err := s.db.QueryContext(ctx, passOpenOffersSQL, tier)
	if err != nil {
		return fmt.Errorf("pass waitlist: open offers: %w", err)
	}
	type offer struct {
		id       int64
		acct     string
		eligible int
		before   bool
	}
	var list []offer
	for rows.Next() {
		var o offer
		if err := rows.Scan(&o.id, &o.acct, &o.eligible, &o.before); err != nil {
			_ = rows.Close()
			return fmt.Errorf("pass waitlist: scan open offer: %w", err)
		}
		list = append(list, o)
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil {
		return fmt.Errorf("pass waitlist: open offers: %w", err)
	}
	for _, o := range list {
		if o.eligible != 0 {
			if ok, err := passMayBuyQ(ctx, s.db, o.acct); err != nil {
				return err
			} else if ok {
				continue
			}
		}
		if err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
			_, err := endPassOfferTx(ctx, conn, o.id, o.acct, tier, !o.before, now.UnixMilli())
			return err
		}); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) endPassOffers(ctx context.Context, tier string, seats int, now time.Time) (int, error) {
	cutoffMs := now.Add(-passOfferGrace).UnixMilli()
	rows, err := s.db.QueryContext(ctx, passEndedOffersSQL, tier, cutoffMs, passLineBatch)
	if err != nil {
		return 0, fmt.Errorf("pass waitlist: ended offers: %w", err)
	}
	type ended struct {
		id   int64
		acct string
	}
	var list []ended
	for rows.Next() {
		var e ended
		var t string
		if err := rows.Scan(&e.id, &e.acct, &t); err != nil {
			_ = rows.Close()
			return 0, fmt.Errorf("pass waitlist: scan ended offer: %w", err)
		}
		list = append(list, e)
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil || len(list) == 0 {
		return 0, err
	}
	n := 0
	err = s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		// With every seat sold, the people could not take theirs: they wait on.
		taken, err := passTakenSeatsQ(ctx, conn, tier, now.UnixMilli())
		if err != nil {
			return err
		}
		for _, e := range list {
			missed, err := endPassOfferTx(ctx, conn, e.id, e.acct, tier, taken >= seats, now.UnixMilli())
			if err != nil {
				return err
			}
			if missed {
				n++
			}
		}
		return nil
	})
	return n, err
}

// choosePassSeats picks who gets the next free seats. People whose friend pays
// for Unlimited come first. The others take turns, so that half of the seats go
// by joining order and half by the line after the moves; ordered and moved are
// how many seats each half got before. able tells whether an account can have a
// seat; it is asked only about people whose turn it is.
func choosePassSeats(line []passLineEntry, placesPerFriend, maxFriends, seats, ordered, moved int, able func(passLineEntry) (bool, error)) ([]PassWaitlistOffer, error) {
	done := map[string]bool{} // has a seat now, or cannot have one
	var out []PassWaitlistOffer
	var failed error
	next := func(from []passLineEntry, frontOnly bool) (string, bool) {
		for _, e := range from {
			if e.eligible == 0 || done[e.accountID] || (frontOnly && !e.front) {
				continue
			}
			done[e.accountID] = true
			ok, err := able(e)
			if err != nil {
				failed = err
				return "", false
			}
			if ok {
				return e.accountID, true
			}
		}
		return "", false
	}
	sorted := orderPassLine(line, placesPerFriend, maxFriends)
	for len(out) < seats {
		lane := passLaneFront
		id, ok := next(sorted, true)
		if !ok && failed == nil {
			if lane = passLaneOrder; ordered <= moved {
				id, ok = next(line, false)
				ordered++
			} else {
				lane = passLaneMoved
				id, ok = next(sorted, false)
				moved++
			}
		}
		if !ok {
			break
		}
		out = append(out, PassWaitlistOffer{AccountID: id, Lane: lane})
	}
	return out, failed
}

func (s *Store) offerPassSeats(ctx context.Context, cfg config.PassPlanConfig, tier string, now time.Time) ([]PassWaitlistOffer, error) {
	tierCfg, _ := cfg.TierConfig(tier)
	nowMs := now.UnixMilli()
	free, err := passFreeSeatsQ(ctx, s.db, tier, tierCfg.MaxActiveSubscribers, nowMs)
	if err != nil || free <= 0 {
		return nil, err
	}
	line, err := passLineQ(ctx, s.reader(), tier, nowMs)
	if err != nil || len(line) == 0 {
		return nil, err
	}
	var ordered, moved int
	if err := s.db.QueryRowContext(ctx, passLaneCountsSQL, tier).Scan(&ordered, &moved); err != nil {
		return nil, fmt.Errorf("pass waitlist: lanes: %w", err)
	}
	var changed []passLineEntry
	chosen, err := choosePassSeats(line, cfg.Line.PlacesPerFriend, cfg.Line.MaxFriends, min(free, passLineBatch), ordered, moved, func(e passLineEntry) (bool, error) {
		ok, err := passMayBeOfferedQ(ctx, s.reader(), e.accountID)
		if err == nil && e.blocked == ok {
			e.blocked = !ok
			changed = append(changed, e)
		}
		return ok, err
	})
	if err != nil {
		return nil, err
	}
	// Who cannot have a seat must not keep the others from buying one.
	for len(changed) > 0 {
		batch := changed[:min(len(changed), passLineBatch)]
		changed = changed[len(batch):]
		if err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
			for _, e := range batch {
				if _, err := conn.ExecContext(ctx, `UPDATE pass_waitlist SET blocked = ? WHERE account_id = ? AND tier = ?`, e.blocked, e.accountID, tier); err != nil {
					return fmt.Errorf("pass waitlist: mark blocked: %w", err)
				}
			}
			return nil
		}); err != nil {
			return nil, err
		}
	}
	var out []PassWaitlistOffer
	for _, o := range chosen {
		o.Tier = tier
		held, err := s.holdPassSeat(ctx, o, tierCfg.MaxActiveSubscribers, time.Duration(cfg.Line.OfferHours)*time.Hour, now)
		if err != nil {
			return out, err
		}
		if held {
			out = append(out, o)
		}
	}
	return out, nil
}

const passLapsedSeatsSQL = `
SELECT COUNT(*) FROM pass_subscriptions
 WHERE tier = ? AND status IN (` + passLiveStatusSQL + `) AND current_period_end_ms > ? AND current_period_end_ms <= ? AND cancel_at_period_end = 0`

// passTakenSeatsQ counts subscribers, and those whose period is over but whose
// renewal is not recorded yet: a renewal takes its seat back.
func passTakenSeatsQ(ctx context.Context, q allowanceDB, tier string, nowMs int64) (int, error) {
	n, err := countPassSubscribersTx(ctx, q, tier, nowMs)
	if err != nil {
		return 0, err
	}
	var lapsed int
	if err := q.QueryRowContext(ctx, passLapsedSeatsSQL, tier, nowMs-passRenewalGrace.Milliseconds(), nowMs).Scan(&lapsed); err != nil {
		return 0, fmt.Errorf("pass waitlist: count renewals: %w", err)
	}
	return n + lapsed, nil
}

// passFreeSeatsQ counts the seats that are neither taken nor held.
func passFreeSeatsQ(ctx context.Context, q allowanceDB, tier string, seats int, nowMs int64) (int, error) {
	n, err := passTakenSeatsQ(ctx, q, tier, nowMs)
	if err != nil {
		return 0, err
	}
	held, err := passHeldSeatsQ(ctx, q, tier, nowMs)
	return seats - n - held, err
}

// passMayBeOfferedQ reports whether a seat can be held for the account now.
func passMayBeOfferedQ(ctx context.Context, q allowanceDB, accountID string) (bool, error) {
	if open, err := hasRow(ctx, q, "pass offer", `SELECT EXISTS(SELECT 1 FROM pass_waitlist_offers WHERE account_id = ? AND result = '')`, accountID); err != nil || open {
		return false, err
	}
	return passMayBuyQ(ctx, q, accountID)
}

// passMayBuyQ reports whether the account could buy a Pass if it had a seat. The
// checkout makes the same checks again.
func passMayBuyQ(ctx context.Context, q allowanceDB, accountID string) (bool, error) {
	if closed, err := accountClosedQ(ctx, q, accountID); err != nil || closed {
		return false, err
	}
	if frozen, err := hasRow(ctx, q, "pass offer freeze", `SELECT EXISTS(SELECT 1 FROM prepaid_stripe_customers WHERE account_id = ? AND dispute_frozen <> 0)`, accountID); err != nil || frozen {
		return false, err
	}
	err := cardPaymentsAllowedQ(ctx, q, accountID)
	if err == nil {
		err = planPurchaseAllowedQ(ctx, q, accountID, RenewalLockPlanPass)
	}
	if err == nil {
		return true, nil
	}
	if _, _, refused := PlanRefusal(err); refused || errors.Is(err, ErrStripeCardsDisabled) || errors.Is(err, ErrStripeAccountFrozen) {
		return false, nil
	}
	return false, err
}

func (s *Store) holdPassSeat(ctx context.Context, o PassWaitlistOffer, seats int, length time.Duration, now time.Time) (bool, error) {
	nowMs, held := now.UnixMilli(), false
	err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		free, err := passFreeSeatsQ(ctx, conn, o.Tier, seats, nowMs)
		if err != nil || free <= 0 {
			return err
		}
		if ok, err := passMayBeOfferedQ(ctx, conn, o.AccountID); err != nil || !ok {
			return err
		}
		if _, active, err := currentPassSubscriptionTx(ctx, conn, o.AccountID, nowMs); err != nil || active {
			return err
		}
		res, err := conn.ExecContext(ctx, `UPDATE pass_waitlist SET state = 'offered' WHERE account_id = ? AND tier = ? AND state = 'waiting'`, o.AccountID, o.Tier)
		if err != nil {
			return fmt.Errorf("pass waitlist: offer seat: %w", err)
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return nil
		}
		ins, err := conn.ExecContext(ctx, `INSERT INTO pass_waitlist_offers (account_id, tier, lane, offered_at_ms, expires_at_ms) VALUES (?, ?, ?, ?, ?)`,
			o.AccountID, o.Tier, o.Lane, nowMs, now.Add(length).UnixMilli())
		if err != nil {
			return fmt.Errorf("pass waitlist: hold seat: %w", err)
		}
		id, err := ins.LastInsertId()
		if err != nil {
			return fmt.Errorf("pass waitlist: hold seat id: %w", err)
		}
		held = true
		return addPassWaitlistNoticeTx(ctx, conn, o.AccountID, PassWaitlistNoticeOffer, fmt.Sprint(id), o.Tier, now)
	})
	return held && err == nil, err
}

const passLaneCountsSQL = `
SELECT (SELECT COUNT(*) FROM pass_waitlist_offers WHERE tier = ?1 AND lane = 'order'),
       (SELECT COUNT(*) FROM pass_waitlist_offers WHERE tier = ?1 AND lane = 'moved')`

const passWaitlistNoticesSQL = `
SELECT n.id, n.account_id, n.kind, n.tier, n.created_at_ms,
       COALESCE((SELECT o.expires_at_ms FROM pass_waitlist_offers o WHERE n.kind = 'offer' AND o.id = CAST(n.ref AS INTEGER) AND o.result = ''), 0),
       (SELECT COUNT(*) FROM pass_waitlist_friends f WHERE f.account_id = n.account_id
           AND f.created_at_ms > (SELECT w.friends_from_ms FROM pass_waitlist w WHERE w.account_id = n.account_id AND w.tier = n.tier)),
       COALESCE((SELECT p.code FROM affiliate_profiles p WHERE p.account_id = n.account_id), '')
  FROM pass_waitlist_notices n
 WHERE n.kind IN (?4, ?5) AND n.created_at_ms > ?1 AND +n.id > ?2
   AND (n.kind <> 'offer' OR EXISTS (SELECT 1 FROM pass_waitlist_offers o WHERE o.id = CAST(n.ref AS INTEGER) AND o.result = '' AND o.expires_at_ms > ?6))
   AND EXISTS (SELECT 1 FROM pass_waitlist w WHERE w.account_id = n.account_id AND w.tier = n.tier
                AND w.state = CASE n.kind WHEN 'offer' THEN 'offered' ELSE 'waiting' END)
 ORDER BY +n.id LIMIT ?3`

// passWaitlistNoticeSQL reads the next notice by its ID, for the check right
// before each email.
var passWaitlistNoticeSQL = strings.NewReplacer("notices n\n", "notices n NOT INDEXED\n", "+n.id", "n.id").Replace(passWaitlistNoticesSQL)

// ListPassWaitlistNotices returns, by ascending id above afterID, the emails
// about the waitlist that still make sense: those about held seats, or all others.
// The gateway sends each one once.
func (s *Store) ListPassWaitlistNotices(ctx context.Context, offers bool, afterID int64, limit int, now time.Time) ([]PassWaitlistNotice, error) {
	if afterID < 0 || limit < 1 || limit > maxPassWaitlistNotices {
		return nil, ErrPlanInvalidInput
	}
	out := []PassWaitlistNotice{}
	line := s.PassPlanConfig().Line
	if !line.Enabled {
		return out, nil
	}
	now = utcNow(now)
	query, kinds := passWaitlistNoticesSQL, [2]string{PassWaitlistNoticeJoined, PassWaitlistNoticeFriend}
	if limit == 1 {
		query = passWaitlistNoticeSQL
	}
	if offers {
		kinds = [2]string{PassWaitlistNoticeOffer, PassWaitlistNoticeOffer}
	}
	rows, err := s.reader().QueryContext(ctx, query, now.Add(-passWaitlistNoticeAge).UnixMilli(), afterID, limit, kinds[0], kinds[1], now.UnixMilli())
	if err != nil {
		return nil, fmt.Errorf("pass waitlist: notices: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		n := PassWaitlistNotice{PlacesPerFriend: line.PlacesPerFriend, MaxFriends: line.MaxFriends, OfferHours: line.OfferHours}
		var createdMs, endsMs int64
		if err := rows.Scan(&n.ID, &n.AccountID, &n.Kind, &n.Tier, &createdMs, &endsMs, &n.Friends, &n.ReferralCode); err != nil {
			return nil, fmt.Errorf("pass waitlist: scan notice: %w", err)
		}
		n.CreatedAtUTC = time.UnixMilli(createdMs).UTC().Format(time.RFC3339)
		if n.Kind == PassWaitlistNoticeOffer {
			n.OfferExpiresAtUTC = time.UnixMilli(endsMs).UTC().Format(time.RFC3339)
		}
		out = append(out, n)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("pass waitlist: notices: %w", err)
	}
	for i := range out {
		if out[i].Kind == PassWaitlistNoticeOffer {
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
