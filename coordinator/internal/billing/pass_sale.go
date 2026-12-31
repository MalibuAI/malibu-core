package billing

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/config"
)

// A Pass sale (SPEC-005 §2.1m). Its seats are split into waitlist seats and open
// seats, and it runs on one clock for everyone:
//
//  1. guaranteed: the first numbers in the line each have a seat kept for them,
//     and passOfferPayGrace more to finish a payment.
//  2. line: everyone with a number may buy the waitlist seats that are left.
//  3. open: everyone may buy what is left of both. It begins early once the
//     waitlist seats are sold.
//
// Seats that become free during a sale go into the next one.

const (
	PassSalePlanned    = "planned"
	PassSaleGuaranteed = "guaranteed"
	PassSaleLine       = "line"
	PassSaleOpen       = "open"
	PassSaleWaiting    = "waiting" // only in PassSaleState

	passSeatLine   = "line"
	passSeatOpen   = "open"
	passSeatInvite = "invite"

	// passRenewalGrace keeps the seat of a Pass that should renew until its
	// renewal is recorded, also when that takes long.
	passRenewalGrace      = 72 * time.Hour
	passRenewalGraceMsSQL = "259200000"

	// passOfferMinLeft is how much of the guaranteed time must be left to hand
	// out a seat, and passOfferFairTime how long a person must have had it to
	// lose the place for not buying.
	passOfferMinLeft  = time.Hour
	passOfferFairTime = 12 * time.Hour
	// passOfferPayGrace is how long after its end a held seat still takes a
	// payment, for a card page opened in time. The line's step begins after it.
	passOfferPayGrace = 30 * time.Minute
	// maxPassOffersPerRun and maxPassSaleNotices bound one run of the job.
	maxPassOffersPerRun = 500
	maxPassSaleNotices  = 500
)

// PassSaleInfo is the public view of a planned or running sale of one tier.
type PassSaleInfo struct {
	Phase             string `json:"phase"`
	StartsAtUTC       string `json:"starts_at_utc"`
	LineStartsAtUTC   string `json:"line_starts_at_utc"`
	OpenStartsAtUTC   string `json:"open_starts_at_utc"`
	Seats             int    `json:"seats"`
	WaitlistSeats     int    `json:"waitlist_seats"`
	WaitlistSeatsLeft int    `json:"waitlist_seats_left"`
}

type passSale struct {
	// guaranteedUntilMs is the end of the step: held seats end
	// passOfferPayGrace earlier.
	id, startsAtMs, openedAtMs, guaranteedUntilMs, lineUntilMs int64

	seats, lineSeats int
	sold, lineSold   int
	current          bool // the config names it
}

// passSaleSQL reads the sale that the config names, or else the latest one.
const passSaleSQL = `
SELECT s.id, s.starts_at_ms, s.opened_at_ms, s.guaranteed_until_ms, s.line_until_ms, s.seats, s.line_seats,
       (SELECT COUNT(*) FROM pass_sale_purchases p WHERE p.sale_id = s.id),
       (SELECT COUNT(*) FROM pass_sale_purchases p WHERE p.sale_id = s.id AND p.lane = 'line')
  FROM pass_sales s WHERE s.tier = ?1
 ORDER BY s.starts_at_ms = ?2 DESC, s.id DESC LIMIT 1`

// passSaleQ returns the tier's sale. With named, only the one that the config
// names counts, so that removing or changing starts_at ends a sale; a payment
// for a card page opened before that is still accepted.
func passSaleQ(ctx context.Context, q allowanceDB, line config.PassWaitlistLineConfig, tier string, named bool) (passSale, bool, error) {
	var startMs int64
	start, planned := line.Sale.Start()
	if planned {
		startMs = start.UnixMilli()
	} else if named {
		return passSale{}, false, nil
	}
	var s passSale
	err := q.QueryRowContext(ctx, passSaleSQL, tier, startMs).Scan(&s.id, &s.startsAtMs, &s.openedAtMs, &s.guaranteedUntilMs, &s.lineUntilMs,
		&s.seats, &s.lineSeats, &s.sold, &s.lineSold)
	if unlimNoRows(err) {
		return passSale{}, false, nil
	}
	if err != nil {
		return passSale{}, false, fmt.Errorf("pass sale: read: %w", err)
	}
	s.current = planned && s.startsAtMs == startMs
	return s, !named || s.current, nil
}

// phase never goes back, because a purchase stays counted when its Pass ends.
func (s passSale) phase(nowMs int64) string {
	switch {
	case s.lineSold >= s.lineSeats || nowMs >= s.lineUntilMs:
		return PassSaleOpen
	case nowMs < s.guaranteedUntilMs:
		return PassSaleGuaranteed
	}
	return PassSaleLine
}

type passSeat struct {
	saleID int64
	lane   string
}

// passOfferPayMs is the time that the end of a held seat is compared with when
// its payment is checked: such an offer still counts as held.
func passOfferPayMs(nowMs int64) int64 { return nowMs - passOfferPayGrace.Milliseconds() }

const passHeldSeatsSQL = `SELECT COUNT(*) FROM pass_waitlist_offers WHERE tier = ? AND result = '' AND expires_at_ms > ?`

const passOpenOfferSQL = `SELECT sale_id, expires_at_ms FROM pass_waitlist_offers WHERE account_id = ? AND tier = ? AND result = '' AND expires_at_ms > ?`

// passOfferQ returns the sale and the end of the seat held for the account, or 0.
func passOfferQ(ctx context.Context, q allowanceDB, accountID, tier string, nowMs int64) (saleID, endsMs int64, err error) {
	err = q.QueryRowContext(ctx, passOpenOfferSQL, accountID, tier, nowMs).Scan(&saleID, &endsMs)
	if err != nil && !unlimNoRows(err) {
		return 0, 0, fmt.Errorf("pass waitlist: offer lookup: %w", err)
	}
	return saleID, endsMs, nil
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
		return 0, fmt.Errorf("pass sale: count renewals: %w", err)
	}
	return n + lapsed, nil
}

// passFreeSeatsQ counts the tier's seats that are neither taken nor held.
func passFreeSeatsQ(ctx context.Context, q allowanceDB, tier string, seats int, nowMs int64) (int, error) {
	n, err := passTakenSeatsQ(ctx, q, tier, nowMs)
	if err != nil {
		return 0, err
	}
	var held int
	if err := q.QueryRowContext(ctx, passHeldSeatsSQL, tier, passOfferPayMs(nowMs)).Scan(&held); err != nil {
		return 0, fmt.Errorf("pass sale: held seats: %w", err)
	}
	return seats - n - held, nil
}

const passHasNumberSQL = `SELECT EXISTS(SELECT 1 FROM pass_waitlist WHERE account_id = ? AND tier = ? AND eligible = 1 AND state <> 'bought')`

// passSeatQ returns the seat that the account can take of tier now, with n seats
// already taken, or ErrPassSoldOut. openPage is before the card page opens;
// without it a payment is checked.
func passSeatQ(ctx context.Context, q allowanceDB, cfg config.PassPlanConfig, accountID, tier string, n, seats int, openPage, invited bool, nowMs int64) (passSeat, error) {
	if !cfg.Line.Enabled {
		if n >= seats {
			return passSeat{}, ErrPassSoldOut
		}
		return passSeat{}, nil
	}
	// A guaranteed seat is good even if the tier filled up in the meantime, for
	// example by a renewal that was recorded very late.
	offerMs := nowMs
	if !openPage {
		offerMs = passOfferPayMs(nowMs)
	}
	if saleID, _, err := passOfferQ(ctx, q, accountID, tier, offerMs); err != nil {
		return passSeat{}, err
	} else if saleID > 0 {
		return passSeat{saleID, passSeatLine}, nil
	}
	free, err := passFreeSeatsQ(ctx, q, tier, seats, nowMs)
	if err != nil {
		return passSeat{}, err
	}
	if free <= 0 {
		return passSeat{}, ErrPassSoldOut
	}
	sale, on, err := passSaleQ(ctx, q, cfg.Line, tier, openPage)
	if err != nil {
		return passSeat{}, err
	}
	if !on || (invited && !sale.current) {
		if invited {
			return passSeat{}, nil // we give an invite code out for a seat that is free
		}
		return passSeat{}, ErrPassSoldOut
	}
	switch phase := sale.phase(nowMs); {
	case phase == PassSaleOpen && sale.sold < sale.seats:
		return passSeat{sale.id, passSeatOpen}, nil
	case phase == PassSaleOpen && invited:
		return passSeat{}, nil
	case phase == PassSaleLine:
		has, err := hasRow(ctx, q, "pass waitlist number", passHasNumberSQL, accountID, tier)
		if err != nil {
			return passSeat{}, err
		}
		if has {
			return passSeat{sale.id, passSeatLine}, nil
		}
	}
	// Before the open sale an invite code takes one of the open seats.
	if invited && sale.sold-sale.lineSold < sale.seats-sale.lineSeats {
		return passSeat{sale.id, passSeatInvite}, nil
	}
	return passSeat{}, ErrPassSoldOut
}

func passCheckoutOpen(cfg config.PassPlanConfig) bool {
	return cfg.SalesEnabled && cfg.RevocationEnabled
}

// passCanBuy reports whether a card page opens for the account without an invite
// code.
func (s *Store) passCanBuy(ctx context.Context, cfg config.PassPlanConfig, accountID, tier string, nowMs int64) (bool, error) {
	if !passCheckoutOpen(cfg) {
		return false, nil
	}
	tierCfg, _ := cfg.TierConfig(tier)
	n, err := countPassSubscribersTx(ctx, s.db, tier, nowMs)
	if err != nil {
		return false, err
	}
	_, err = passSeatQ(ctx, s.db, cfg, accountID, tier, n, tierCfg.MaxActiveSubscribers, true, false, nowMs)
	if errors.Is(err, ErrPassSoldOut) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return passMayBuyQ(ctx, s.db, accountID)
}

// passBoughtTx counts the seat in its sale and ends the account's wait. The other
// tier's seat, if one is held, goes to the next person.
func passBoughtTx(ctx context.Context, conn *sql.Conn, accountID, tier string, seat passSeat, nowMs int64) error {
	if seat.saleID > 0 {
		if _, err := conn.ExecContext(ctx, `INSERT INTO pass_sale_purchases (sale_id, account_id, lane, created_at_ms) VALUES (?, ?, ?, ?)`, seat.saleID, accountID, seat.lane, nowMs); err != nil {
			return fmt.Errorf("pass sale: count purchase: %w", err)
		}
	}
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

// passSaleInfo describes the tier's sale for the catalog, and how many seats
// anyone who passes the reputation gate can buy now. The sale is nil when none is
// planned or running, or when it sold out.
func passSaleInfo(ctx context.Context, q allowanceDB, cfg config.PassPlanConfig, tier string, seats int, nowMs int64) (*PassSaleInfo, int, error) {
	start, planned := cfg.Line.Sale.Start()
	if !planned || !passCheckoutOpen(cfg) {
		return nil, 0, nil
	}
	sale, on, err := passSaleQ(ctx, q, cfg.Line, tier, true)
	if err != nil {
		return nil, 0, err
	}
	if !on {
		plan := cfg.Line.Sale.Tier(tier)
		if plan.WaitlistSeats+plan.OpenSeats == 0 {
			return nil, 0, nil
		}
		// Announce no more than could be sold today. The sale stays planned after
		// its time until the job opens it, within a minute.
		free, err := passFreeSeatsQ(ctx, q, tier, seats, nowMs)
		if err != nil || free <= 0 {
			return nil, 0, err
		}
		total := min(plan.WaitlistSeats+plan.OpenSeats, free)
		lineSeats := min(plan.WaitlistSeats, total)
		lineStarts, openStarts := passSaleSteps(cfg.Line.Sale, start)
		return &PassSaleInfo{
			Phase: PassSalePlanned, StartsAtUTC: start.Format(time.RFC3339), LineStartsAtUTC: lineStarts.Format(time.RFC3339),
			OpenStartsAtUTC: openStarts.Format(time.RFC3339),
			Seats:           total, WaitlistSeats: lineSeats, WaitlistSeatsLeft: lineSeats,
		}, 0, nil
	}
	free, err := passFreeSeatsQ(ctx, q, tier, seats, nowMs)
	if err != nil {
		return nil, 0, err
	}
	left := 0
	if sale.phase(nowMs) == PassSaleOpen {
		if left = max(min(sale.seats-sale.sold, free), 0); left == 0 {
			return nil, 0, nil
		}
	}
	// Held seats are still for the waitlist, but renewals may have filled the tier.
	taken, err := passTakenSeatsQ(ctx, q, tier, nowMs)
	if err != nil {
		return nil, 0, err
	}
	return &PassSaleInfo{
		Phase: sale.phase(nowMs), StartsAtUTC: passUTC(sale.openedAtMs), LineStartsAtUTC: passUTC(sale.guaranteedUntilMs), OpenStartsAtUTC: passUTC(sale.lineUntilMs),
		Seats: sale.seats, WaitlistSeats: sale.lineSeats, WaitlistSeatsLeft: max(min(sale.lineSeats-sale.lineSold, seats-taken), 0),
	}, left, nil
}

// passSaleSteps returns when the line's step and the open step of a sale begin.
func passSaleSteps(sale config.PassSaleConfig, start time.Time) (line, open time.Time) {
	line = start.Add(time.Duration(sale.GuaranteedHours)*time.Hour + passOfferPayGrace)
	return line, line.Add(time.Duration(sale.LineHours) * time.Hour)
}

func passUTC(ms int64) string { return time.UnixMilli(ms).UTC().Format(time.RFC3339) }

const passOpenOffersSQL = `
SELECT o.id, o.account_id, COALESCE((SELECT w.eligible FROM pass_waitlist w WHERE w.account_id = o.account_id AND w.tier = o.tier), 0), o.offered_at_ms, o.expires_at_ms
  FROM pass_waitlist_offers o WHERE o.tier = ? AND o.result = ''`

const passOffersMadeSQL = `SELECT COUNT(*) FROM pass_waitlist_offers WHERE sale_id = ? AND result IN ('','bought','missed')`

// RunPassWaitlist does one step of the line's work: it ends the seats whose time
// is over, begins a sale that is due, holds the guaranteed seats, and queues
// emails.
func (s *Store) RunPassWaitlist(ctx context.Context, now time.Time) (PassWaitlistRun, error) {
	var run PassWaitlistRun
	cfg := s.PassPlanConfig()
	if !cfg.Line.Enabled {
		return run, nil
	}
	now = utcNow(now)
	defer s.passLines.drop()
	for _, tier := range []string{PassTierStandard, PassTierPlus} {
		n, err := s.endPassOffers(ctx, cfg, tier, now)
		run.Missed += n
		if err != nil {
			return run, err
		}
		if !passCheckoutOpen(cfg) {
			if err := s.pausePassOffers(ctx, tier, now); err != nil {
				return run, err
			}
			continue
		}
		opened, err := s.openPassSale(ctx, cfg, tier, now)
		if err != nil {
			return run, err
		}
		if opened != nil {
			run.Sales = append(run.Sales, *opened)
		}
		st, err := s.passSaleState(ctx, cfg, tier, now)
		if err != nil {
			return run, err
		}
		if st != nil {
			run.States = append(run.States, *st)
		}
		offers, err := s.offerPassSeats(ctx, cfg, tier, now)
		run.Offers = append(run.Offers, offers...)
		if err != nil {
			return run, err
		}
		n, err = s.queuePassSaleNotices(ctx, cfg, tier, now)
		run.Queued += n
		if err != nil {
			return run, err
		}
	}
	n, err := s.welcomePassWaitlist(ctx, now)
	run.Queued += n
	return run, err
}

// passSaleState describes the current sale for the log. A sale that is due but
// has not begun, because no seat is free, has the phase "waiting".
func (s *Store) passSaleState(ctx context.Context, cfg config.PassPlanConfig, tier string, now time.Time) (*PassSaleState, error) {
	start, planned := cfg.Line.Sale.Start()
	plan := cfg.Line.Sale.Tier(tier)
	if !planned || start.After(now) {
		return nil, nil
	}
	sale, on, err := passSaleQ(ctx, s.db, cfg.Line, tier, true)
	if err != nil || (!on && plan.WaitlistSeats+plan.OpenSeats == 0) {
		return nil, err
	}
	if !on {
		return &PassSaleState{Tier: tier, Phase: PassSaleWaiting, Seats: plan.WaitlistSeats + plan.OpenSeats}, nil
	}
	return &PassSaleState{Tier: tier, Phase: sale.phase(now.UnixMilli()), Seats: sale.seats, Sold: sale.sold, SoldOut: sale.sold >= sale.seats}, nil
}

// endPassOffers closes the held seats whose time is over, and takes back those
// of accounts that cannot buy any more: closed, frozen, banned, or found not to
// qualify.
func (s *Store) endPassOffers(ctx context.Context, cfg config.PassPlanConfig, tier string, now time.Time) (int, error) {
	rows, err := s.db.QueryContext(ctx, passOpenOffersSQL, tier)
	if err != nil {
		return 0, fmt.Errorf("pass waitlist: open offers: %w", err)
	}
	type offer struct {
		id                   int64
		acct                 string
		eligible             int
		offeredMs, expiresMs int64
	}
	var list []offer
	for rows.Next() {
		var o offer
		if err := rows.Scan(&o.id, &o.acct, &o.eligible, &o.offeredMs, &o.expiresMs); err != nil {
			_ = rows.Close()
			return 0, fmt.Errorf("pass waitlist: scan open offer: %w", err)
		}
		list = append(list, o)
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil {
		return 0, fmt.Errorf("pass waitlist: open offers: %w", err)
	}
	missed, nowMs := 0, now.UnixMilli()
	for _, o := range list {
		ended := o.expiresMs <= passOfferPayMs(nowMs)
		mayBuy := o.eligible == 1
		if mayBuy {
			if mayBuy, err = passMayBuyQ(ctx, s.db, o.acct); err != nil {
				return missed, err
			}
		}
		if !ended && mayBuy {
			continue
		}
		if err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
			// The place is kept by those who could not buy, or had little time to.
			keep := !mayBuy || !passCheckoutOpen(cfg) || !passOfferFair(o.offeredMs, o.expiresMs)
			lost, err := endPassOfferTx(ctx, conn, o.id, o.acct, tier, keep, now)
			if lost {
				missed++
			}
			return err
		}); err != nil {
			return missed, err
		}
	}
	return missed, nil
}

// passOfferFair reports whether a held seat costs the place when it is not bought.
func passOfferFair(offeredMs, expiresMs int64) bool {
	return expiresMs-offeredMs >= passOfferFairTime.Milliseconds()
}

// pausePassOffers moves the start of the held seats to now while nobody can buy,
// so that only the time after a pause counts as time to buy.
func (s *Store) pausePassOffers(ctx context.Context, tier string, now time.Time) error {
	return s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		if _, err := conn.ExecContext(ctx, `UPDATE pass_waitlist_offers SET offered_at_ms = ?1 WHERE tier = ?2 AND result = '' AND expires_at_ms > ?1 AND offered_at_ms < ?1`, now.UnixMilli(), tier); err != nil {
			return fmt.Errorf("pass waitlist: pause offers: %w", err)
		}
		return nil
	})
}

// endPassOfferTx closes an open offer and reports whether the account missed its
// seat. It waits on, with keepPlace where it was, otherwise at the end and
// without the friends who moved it up for this seat.
func endPassOfferTx(ctx context.Context, conn *sql.Conn, offerID int64, accountID, tier string, keepPlace bool, now time.Time) (bool, error) {
	result := "missed"
	if keepPlace {
		result = "withdrawn"
	}
	res, err := conn.ExecContext(ctx, `UPDATE pass_waitlist_offers SET result = ?, closed_at_ms = ? WHERE id = ? AND result = ''`, result, now.UnixMilli(), offerID)
	if err != nil {
		return false, fmt.Errorf("pass waitlist: end offer: %w", err)
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return false, nil // bought in the meantime
	}
	if _, err = conn.ExecContext(ctx, `UPDATE pass_waitlist SET state = 'waiting' WHERE account_id = ? AND tier = ? AND state = 'offered'`, accountID, tier); err != nil {
		return false, fmt.Errorf("pass waitlist: leave seat: %w", err)
	}
	if keepPlace {
		return false, nil
	}
	if _, err = conn.ExecContext(ctx, `UPDATE pass_waitlist SET created_at_utc = ? WHERE account_id = ? AND tier = ?`, now.Format(unlimTSFmt), accountID, tier); err != nil {
		return false, fmt.Errorf("pass waitlist: to the end: %w", err)
	}
	if _, err = conn.ExecContext(ctx, `UPDATE pass_waitlist SET friends_from_ms = ? WHERE account_id = ?`, now.UnixMilli(), accountID); err != nil {
		return false, fmt.Errorf("pass waitlist: use up friends: %w", err)
	}
	return true, nil
}

// openPassSale begins the sale that the config names, once, when it is due and a
// seat is free. Its size and times stay as they are then.
func (s *Store) openPassSale(ctx context.Context, cfg config.PassPlanConfig, tier string, now time.Time) (*PassSaleOpened, error) {
	start, planned := cfg.Line.Sale.Start()
	plan := cfg.Line.Sale.Tier(tier)
	if !planned || start.After(now) || plan.WaitlistSeats+plan.OpenSeats == 0 {
		return nil, nil
	}
	if _, on, err := passSaleQ(ctx, s.db, cfg.Line, tier, true); err != nil || on {
		return nil, err
	}
	tierCfg, _ := cfg.TierConfig(tier)
	var opened *PassSaleOpened
	err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		free, err := passFreeSeatsQ(ctx, conn, tier, tierCfg.MaxActiveSubscribers, now.UnixMilli())
		if err != nil || free <= 0 {
			return err
		}
		seats := min(plan.WaitlistSeats+plan.OpenSeats, free)
		lineStarts, openStarts := passSaleSteps(cfg.Line.Sale, now)
		res, err := conn.ExecContext(ctx, `
INSERT INTO pass_sales (tier, starts_at_ms, seats, line_seats, opened_at_ms, guaranteed_until_ms, line_until_ms) VALUES (?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(tier, starts_at_ms) DO NOTHING`, tier, start.UnixMilli(), seats, min(plan.WaitlistSeats, seats), now.UnixMilli(),
			lineStarts.UnixMilli(), openStarts.UnixMilli())
		if err != nil {
			return fmt.Errorf("pass sale: open: %w", err)
		}
		if n, _ := res.RowsAffected(); n == 1 {
			opened = &PassSaleOpened{Tier: tier, Seats: seats, LineSeats: min(plan.WaitlistSeats, seats), Planned: plan.WaitlistSeats + plan.OpenSeats}
		}
		return nil
	})
	return opened, err
}

// offerPassSeats holds the waitlist seats of a running sale for the first
// numbers in the line. Later it only fills seats that nobody was there for.
func (s *Store) offerPassSeats(ctx context.Context, cfg config.PassPlanConfig, tier string, now time.Time) ([]PassWaitlistOffer, error) {
	nowMs := now.UnixMilli()
	sale, on, err := passSaleQ(ctx, s.db, cfg.Line, tier, true)
	if err != nil || !on || sale.phase(nowMs) != PassSaleGuaranteed || passOfferPayMs(sale.guaranteedUntilMs)-nowMs < passOfferMinLeft.Milliseconds() {
		return nil, err
	}
	var made int
	if err := s.db.QueryRowContext(ctx, passOffersMadeSQL, sale.id).Scan(&made); err != nil {
		return nil, fmt.Errorf("pass sale: count offers: %w", err)
	}
	tierCfg, _ := cfg.TierConfig(tier)
	free, err := passFreeSeatsQ(ctx, s.db, tier, tierCfg.MaxActiveSubscribers, nowMs)
	left := min(sale.lineSeats-made, free, maxPassOffersPerRun)
	if err != nil || left <= 0 {
		return nil, err
	}
	line, err := passLineQ(ctx, s.reader(), tier, nowMs)
	if err != nil {
		return nil, err
	}
	var out []PassWaitlistOffer
	for _, e := range orderPassLine(line, cfg.Line.PlacesPerFriend, cfg.Line.MaxFriends) {
		if len(out) == left {
			break
		}
		held, err := s.holdPassSeat(ctx, sale, e.accountID, tier, tierCfg.MaxActiveSubscribers, now)
		if err != nil {
			return out, err
		}
		if held {
			out = append(out, PassWaitlistOffer{AccountID: e.accountID, Tier: tier})
		}
	}
	return out, nil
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

func (s *Store) holdPassSeat(ctx context.Context, sale passSale, accountID, tier string, seats int, now time.Time) (bool, error) {
	// Most people who are passed over are so for good: do not lock for them.
	if ok, err := passMayBuyQ(ctx, s.reader(), accountID); err != nil || !ok {
		return false, err
	}
	nowMs, held := now.UnixMilli(), false
	err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		free, err := passFreeSeatsQ(ctx, conn, tier, seats, nowMs)
		if err != nil || free <= 0 {
			return err
		}
		if ok, err := passMayBuyQ(ctx, conn, accountID); err != nil || !ok {
			return err
		}
		if _, active, err := currentPassSubscriptionTx(ctx, conn, accountID, nowMs); err != nil || active {
			return err
		}
		res, err := conn.ExecContext(ctx, `UPDATE pass_waitlist SET state = 'offered' WHERE account_id = ? AND tier = ? AND state = 'waiting' AND eligible = 1`, accountID, tier)
		if err != nil {
			return fmt.Errorf("pass waitlist: offer seat: %w", err)
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return nil
		}
		ins, err := conn.ExecContext(ctx, `INSERT INTO pass_waitlist_offers (account_id, tier, sale_id, offered_at_ms, expires_at_ms) VALUES (?, ?, ?, ?, ?)`,
			accountID, tier, sale.id, nowMs, passOfferPayMs(sale.guaranteedUntilMs))
		if err != nil {
			return fmt.Errorf("pass waitlist: hold seat: %w", err)
		}
		id, err := ins.LastInsertId()
		if err != nil {
			return fmt.Errorf("pass waitlist: hold seat id: %w", err)
		}
		held = true
		return addPassWaitlistNoticeTx(ctx, conn, accountID, PassWaitlistNoticeOffer, strconv.FormatInt(id, 10), tier, now)
	})
	return held && err == nil, err
}

// passSaleNoticeSQL lists who has a number and no notice for the sale yet. Each
// person gets one email per sale: about the line's turn, or about the open sale if
// that has begun when the email goes out.
const passSaleNoticeSQL = `
SELECT w.account_id, w.tier FROM pass_waitlist w
 WHERE w.tier = ?1 AND w.state = 'waiting' AND w.eligible = 1
   AND ` + passNoPassSQL + `
   AND NOT EXISTS (SELECT 1 FROM pass_waitlist_notices n WHERE n.account_id = w.account_id AND n.kind = 'sale' AND n.ref = ?2)
 ORDER BY w.created_at_utc, w.id LIMIT ?4`

// passSaleNoticeQ returns what a sale notice says in the sale's phase, or "" when
// none is sent.
func (s *Store) passSaleNoticeQ(ctx context.Context, q allowanceDB, cfg config.PassPlanConfig, tier string, now time.Time) (string, passSale, error) {
	nowMs := now.UnixMilli()
	sale, on, err := passSaleQ(ctx, q, cfg.Line, tier, true)
	if err != nil || !on || !passCheckoutOpen(cfg) {
		return "", sale, err
	}
	tierCfg, _ := cfg.TierConfig(tier)
	free, err := passFreeSeatsQ(ctx, q, tier, tierCfg.MaxActiveSubscribers, nowMs)
	if err != nil || free <= 0 {
		return "", sale, err
	}
	switch phase := sale.phase(nowMs); {
	case phase == PassSaleLine:
		return PassWaitlistNoticeLine, sale, nil
	case phase == PassSaleOpen && sale.sold < sale.seats:
		return PassWaitlistNoticeOpen, sale, nil
	}
	return "", sale, nil
}

func (s *Store) queuePassSaleNotices(ctx context.Context, cfg config.PassPlanConfig, tier string, now time.Time) (int, error) {
	kind, sale, err := s.passSaleNoticeQ(ctx, s.db, cfg, tier, now)
	if err != nil || kind == "" {
		return 0, err
	}
	ref := strconv.FormatInt(sale.id, 10)
	people, err := s.passWaitlistPairs(ctx, passSaleNoticeSQL, tier, ref, now.UnixMilli(), maxPassSaleNotices)
	if err != nil || len(people) == 0 {
		return 0, err
	}
	return len(people), s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		for _, p := range people {
			if err := addPassWaitlistNoticeTx(ctx, conn, p[0], passWaitlistNoticeSale, ref, tier, now); err != nil {
				return err
			}
		}
		return nil
	})
}
