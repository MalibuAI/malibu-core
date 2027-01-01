package billing

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"
)

// CardTopUpLimits are the rolling per-account card top-up limits in credits
// (SPEC-052-R008). They count paid top-ups by the amount charged, from
// checkout and auto-recharge together, and top-ups that were started and can
// still be paid. 0 turns a limit off.
type CardTopUpLimits struct {
	Per24hCredits int64
	Per30dCredits int64
}

const (
	cardTopUpDayWindow   = 24 * time.Hour
	cardTopUpMonthWindow = 30 * 24 * time.Hour
	// cardTopUpRetryDelay is how long auto-recharge waits before it checks an
	// account again after a limit or a disputed card held a charge back.
	cardTopUpRetryDelay = time.Hour

	// cardTopUpReservationTTL is how long a started top-up counts against the
	// limits. It outlasts the checkout session and the delivery of its
	// webhook.
	cardTopUpReservationTTL = CardCheckoutSessionTTL + 15*time.Minute
	// CardCheckoutSessionTTL is the life of a checkout session. Stripe asks
	// for at least 30 minutes when it receives the request; the rest is room
	// for a slow request and for clocks that differ.
	CardCheckoutSessionTTL = 35 * time.Minute
	// cardCheckoutResumeMin is the least time a session must have left for a
	// repeat under the same id to return it.
	cardCheckoutResumeMin = 2 * time.Minute

	// CardTopUpLimitCode is the stable code of a refusal by either limit.
	CardTopUpLimitCode = "topup_limit_reached"
	// CardTopUpReviewCode is the code of every refusal for a payment review,
	// at checkout and as the auto-recharge status.
	CardTopUpReviewCode = "stripe_account_frozen"
)

// card_topup_reservations holds the amount of a started card top-up until it
// is paid, given up or expired, so that the limits see it. A checkout repeated
// under the same id after its reservation ended gets a new row, the id with a
// "#n" suffix; a row never names two checkout sessions. For an auto-recharge
// attempt, first_sent_unix is when its first request went to Stripe (0 before)
// and no_repeat says that the buyer switched auto-recharge off since.
// options are the other choices of a checkout, which its id names too.
const cardTopUpReservationSchema = `
CREATE TABLE IF NOT EXISTS card_topup_reservations (
    reservation_id TEXT PRIMARY KEY,
    account_id TEXT NOT NULL,
    kind TEXT NOT NULL CHECK(kind IN ('checkout', 'auto_recharge')),
    amount_credits INTEGER NOT NULL CHECK(amount_credits > 0),
    options TEXT NOT NULL DEFAULT '',
    checkout_session_id TEXT NOT NULL DEFAULT '',
    payment_method_id TEXT NOT NULL DEFAULT '',
    first_sent_unix INTEGER NOT NULL DEFAULT 0,
    no_repeat INTEGER NOT NULL DEFAULT 0 CHECK(no_repeat IN (0, 1)),
    session_expires_unix INTEGER NOT NULL,
    expires_unix INTEGER NOT NULL,
    status TEXT NOT NULL CHECK(status IN ('open', 'paid', 'released')),
    created_at_utc TEXT NOT NULL,
    updated_at_utc TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_card_topup_reservations_open ON card_topup_reservations(account_id, expires_unix) WHERE status = 'open';
CREATE INDEX IF NOT EXISTS idx_card_topup_reservations_session ON card_topup_reservations(checkout_session_id) WHERE checkout_session_id <> '';
`

// ErrCardTopUpDisputedCard refuses a card top-up on an account that used a
// card with an open or lost dispute, on whichever account the dispute is,
// unless an operator released the card for the account.
var ErrCardTopUpDisputedCard = errors.New("prepaid: card has an open or lost dispute")

// ErrCardTopUpKeyReused refuses an id that already names a top-up of another
// amount or with other options, or a paid one.
var ErrCardTopUpKeyReused = errors.New("prepaid: idempotency key names another top-up")

// CardTopUpLimitError reports the limit a top-up would pass.
type CardTopUpLimitError struct {
	Window       time.Duration
	LimitCredits int64
	// RemainingCredits fits both limits. Checkouts of the account that are
	// open and can be replaced do not reduce it.
	RemainingCredits int64
	// RemainingBesideOpen is what fits while those checkouts stay.
	RemainingBesideOpen int64
	// Replaceable are those checkouts, set only when the top-up fits once
	// they are gone.
	Replaceable []CardTopUpReservation
	// PendingUntilUnix is set when the top-up would fit without started
	// top-ups that cannot be replaced: when the last of them stops counting.
	PendingUntilUnix int64
}

func (e *CardTopUpLimitError) Error() string {
	return fmt.Sprintf("prepaid: card top-up limit of %d credits per %s reached, %d remaining", e.LimitCredits, e.Window, e.RemainingCredits)
}

// CardTopUpReservation is a started card top-up.
type CardTopUpReservation struct {
	ID                string
	CheckoutSessionID string
	// SessionExpiresUnix is the expiry to give the checkout session.
	SessionExpiresUnix int64
	// ExpiresUnix is when the reservation stops counting.
	ExpiresUnix   int64
	AmountCredits int64
	// PaymentMethodID is the card of an auto-recharge attempt.
	PaymentMethodID string
	// Created is false when the same ID was already reserved: an earlier
	// request owns the reservation and may have a session at Stripe.
	Created bool
}

// ReserveCardTopUp checks a card top-up against limits and, in the same
// transaction, reserves its amount. It returns *CardTopUpLimitError or
// ErrCardTopUpDisputedCard when the top-up may not start. id identifies the
// top-up: the same id again returns the open reservation. It guards new
// charges only: a payment that already happened is always credited
// (CreditStripeDeposit never calls it). A closed account gets
// ErrStripeAccountFrozen.
func (s *Store) ReserveCardTopUp(ctx context.Context, id, accountID, options string, credits int64, limits CardTopUpLimits, now time.Time) (CardTopUpReservation, error) {
	id, accountID = strings.TrimSpace(id), strings.TrimSpace(accountID)
	if id == "" || accountID == "" || credits <= 0 {
		return CardTopUpReservation{}, ErrPrepaidInvalid
	}
	var out CardTopUpReservation
	err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		if closed, err := accountClosedQ(ctx, conn, accountID); err != nil {
			return err
		} else if closed {
			return ErrStripeAccountFrozen
		}
		var err error
		out, err = reserveCardTopUpTx(ctx, conn, id, accountID, "checkout", options, "", credits, limits, now)
		return err
	})
	if err != nil {
		return CardTopUpReservation{}, err
	}
	return out, nil
}

func reserveCardTopUpTx(ctx context.Context, conn *sql.Conn, id, accountID, kind, options, paymentMethodID string, credits int64, limits CardTopUpLimits, now time.Time) (CardTopUpReservation, error) {
	r := CardTopUpReservation{ID: id}
	var owner, status, knownOptions string
	var rows int64
	// '$' follows '#', so the range holds exactly the rows of this id.
	err := conn.QueryRowContext(ctx, `
SELECT reservation_id, account_id, status, checkout_session_id, session_expires_unix, expires_unix, amount_credits, payment_method_id, options, COUNT(*) OVER ()
  FROM card_topup_reservations
 WHERE reservation_id = ?1 OR (reservation_id > ?1 || '#' AND reservation_id < ?1 || '$')
 ORDER BY length(reservation_id) DESC, reservation_id DESC LIMIT 1`, id).
		Scan(&r.ID, &owner, &status, &r.CheckoutSessionID, &r.SessionExpiresUnix, &r.ExpiresUnix, &r.AmountCredits, &r.PaymentMethodID, &knownOptions, &rows)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return r, fmt.Errorf("prepaid stripe: top-up reservation: %w", err)
	}
	known := err == nil
	if known && owner != accountID {
		return r, ErrPrepaidInvalid
	}
	if known && kind == "checkout" {
		if r.AmountCredits != credits || knownOptions != options || status == "paid" {
			return r, ErrCardTopUpKeyReused
		}
		// The request that owns an open reservation may still be at Stripe, or
		// its answer was lost. Its session is the one to return while that
		// can be paid.
		if status == "open" && r.SessionExpiresUnix >= now.Add(cardCheckoutResumeMin).Unix() {
			disputed, err := accountUsedDisputedCard(ctx, conn, accountID)
			if err == nil && disputed {
				err = ErrCardTopUpDisputedCard
			}
			return r, err
		}
		id = fmt.Sprintf("%s#%d", id, rows+1)
	}
	if err := checkCardTopUp(ctx, conn, accountID, id, credits, limits, now); err != nil {
		return r, err
	}
	stamp := now.UTC().Format(time.RFC3339Nano)
	r = CardTopUpReservation{ID: id, SessionExpiresUnix: now.Add(CardCheckoutSessionTTL).Unix(), ExpiresUnix: now.Add(cardTopUpReservationTTL).Unix(),
		AmountCredits: credits, PaymentMethodID: paymentMethodID, Created: true}
	if _, err := conn.ExecContext(ctx, `
INSERT INTO card_topup_reservations (reservation_id, account_id, kind, options, amount_credits, payment_method_id, session_expires_unix, expires_unix, status, created_at_utc, updated_at_utc)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, 'open', ?, ?)
ON CONFLICT(reservation_id) DO UPDATE SET amount_credits = excluded.amount_credits, payment_method_id = excluded.payment_method_id,
    session_expires_unix = excluded.session_expires_unix, expires_unix = excluded.expires_unix, status = 'open', updated_at_utc = excluded.updated_at_utc`,
		id, accountID, kind, options, credits, paymentMethodID, r.SessionExpiresUnix, r.ExpiresUnix, stamp, stamp); err != nil {
		return r, fmt.Errorf("prepaid stripe: reserve top-up: %w", err)
	}
	return r, nil
}

// AttachCardTopUpSession records the checkout session of a reservation, so
// that a later checkout can replace it. A reservation that ended meanwhile is
// opened again if its amount still fits the limits. On any error the session
// is not counted and must not be handed out.
func (s *Store) AttachCardTopUpSession(ctx context.Context, id, sessionID string, limits CardTopUpLimits, now time.Time) error {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return ErrPrepaidInvalid
	}
	return s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		var accountID, status, attached string
		var credits, sessionExpires, expires int64
		if err := conn.QueryRowContext(ctx, `
SELECT account_id, status, checkout_session_id, amount_credits, session_expires_unix, expires_unix FROM card_topup_reservations WHERE reservation_id = ?`, id).
			Scan(&accountID, &status, &attached, &credits, &sessionExpires, &expires); err != nil {
			return fmt.Errorf("prepaid stripe: attach checkout session: %w", err)
		}
		// An account closed since the reservation must not get a session that
		// can be paid; the closure expired only those it could see.
		if closed, err := accountClosedQ(ctx, conn, accountID); err != nil {
			return err
		} else if closed {
			return ErrStripeAccountFrozen
		}
		if attached != "" && attached != sessionID {
			return errors.New("prepaid stripe: attach checkout session: the reservation has another session")
		}
		if status == "paid" {
			return nil
		}
		if status != "open" || expires <= now.Unix() {
			if err := checkCardTopUp(ctx, conn, accountID, id, credits, limits, now); err != nil {
				return err
			}
		}
		expires = max(expires, sessionExpires+int64((cardTopUpReservationTTL-CardCheckoutSessionTTL)/time.Second), now.Add(cardTopUpReservationTTL-CardCheckoutSessionTTL).Unix())
		if _, err := conn.ExecContext(ctx, `
UPDATE card_topup_reservations SET checkout_session_id = ?, status = 'open', expires_unix = ?, updated_at_utc = ? WHERE reservation_id = ?`,
			sessionID, expires, now.UTC().Format(time.RFC3339Nano), id); err != nil {
			return fmt.Errorf("prepaid stripe: attach checkout session: %w", err)
		}
		return nil
	})
}

// ReleaseCardTopUp ends an open reservation whose top-up can no longer be
// paid. id with an empty sessionID ends it only while it has no session, id
// with a session only while it has that one, and a session alone names it.
func (s *Store) ReleaseCardTopUp(ctx context.Context, id, sessionID string, now time.Time) error {
	id, sessionID = strings.TrimSpace(id), strings.TrimSpace(sessionID)
	if id == "" && sessionID == "" {
		return ErrPrepaidInvalid
	}
	if _, err := s.db.ExecContext(ctx, `
UPDATE card_topup_reservations SET status = 'released', updated_at_utc = ?
 WHERE checkout_session_id = ? AND (? = '' OR reservation_id = ?) AND status = 'open'`,
		now.UTC().Format(time.RFC3339Nano), sessionID, id, id); err != nil {
		return fmt.Errorf("prepaid stripe: release top-up reservation: %w", err)
	}
	return nil
}

type cardTopUpExecer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

func endCardTopUp(ctx context.Context, q cardTopUpExecer, status, id, sessionID string, now time.Time) error {
	id, sessionID = strings.TrimSpace(id), strings.TrimSpace(sessionID)
	// A payment also converts a reservation that ended before: the payment
	// is counted from then on and the row says what became of it.
	from := `status = 'open'`
	if status == "paid" {
		from = `status <> 'paid'`
	}
	for col, val := range map[string]string{"reservation_id": id, "checkout_session_id": sessionID} {
		if val == "" {
			continue
		}
		if _, err := q.ExecContext(ctx, `
UPDATE card_topup_reservations SET status = ?, updated_at_utc = ? WHERE `+col+` = ? AND `+from, status, now.UTC().Format(time.RFC3339Nano), val); err != nil {
			return fmt.Errorf("prepaid stripe: end top-up reservation: %w", err)
		}
	}
	return nil
}

// clearCardTopUpDeferralTx drops the status a held-back auto-recharge left, so
// the account is checked again at the next pass.
func clearCardTopUpDeferralTx(ctx context.Context, conn *sql.Conn, accountID, stamp string) error {
	_, err := conn.ExecContext(ctx, `
UPDATE prepaid_stripe_auto_recharge SET last_error_code = '', cooldown_until_utc = '', updated_at_utc = ?
 WHERE account_id = ? AND last_error_code IN (?, ?)`, stamp, accountID, CardTopUpReviewCode, CardTopUpLimitCode)
	return err
}

type cardTopUpQueryer interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// checkCardTopUp reports whether accountID may start a card top-up of credits
// now. Paid top-ups and the open reservations of other top-ups count.
func checkCardTopUp(ctx context.Context, q cardTopUpQueryer, accountID, reservationID string, credits int64, limits CardTopUpLimits, now time.Time) error {
	disputed, err := accountUsedDisputedCard(ctx, q, accountID)
	if err != nil {
		return err
	}
	if disputed {
		return ErrCardTopUpDisputedCard
	}
	if limits.Per24hCredits <= 0 && limits.Per30dCredits <= 0 {
		return nil
	}
	day, month, err := cardTopUpsPaid(ctx, q, accountID, now)
	if err != nil {
		return err
	}
	reserved, reservedUntil, replaceable, err := openCardTopUps(ctx, q, accountID, reservationID, now)
	if err != nil {
		return err
	}
	var open int64
	for _, r := range replaceable {
		open += r.AmountCredits
	}
	// room is what fits both limits next to used credits of either kind.
	room := func(extra int64) int64 {
		out := int64(math.MaxInt64)
		if limits.Per24hCredits > 0 {
			out = limits.Per24hCredits - day - extra
		}
		if limits.Per30dCredits > 0 {
			out = min(out, limits.Per30dCredits-month-extra)
		}
		return out
	}
	if credits <= room(reserved+open) {
		return nil
	}
	out := &CardTopUpLimitError{Window: cardTopUpDayWindow, LimitCredits: limits.Per24hCredits, RemainingCredits: max(room(reserved), 0), RemainingBesideOpen: max(room(reserved+open), 0)}
	if limits.Per24hCredits <= 0 || credits <= limits.Per24hCredits-day-reserved-open {
		out.Window, out.LimitCredits = cardTopUpMonthWindow, limits.Per30dCredits
	}
	switch {
	case credits <= room(reserved):
		out.Replaceable = replaceable
	case credits <= room(0):
		out.PendingUntilUnix = reservedUntil
	}
	return out
}

// openCardTopUps splits the account's unexpired reservations, without the one
// named by except, into the checkouts a new checkout can replace and the sum
// of the others, with the time the last of those stops counting.
func openCardTopUps(ctx context.Context, q cardTopUpQueryer, accountID, except string, now time.Time) (fixed, fixedUntil int64, replaceable []CardTopUpReservation, err error) {
	rows, err := q.QueryContext(ctx, `
SELECT reservation_id, kind, checkout_session_id, session_expires_unix, expires_unix, amount_credits
  FROM card_topup_reservations
 WHERE account_id = ? AND status = 'open' AND expires_unix > ? AND reservation_id <> ?`, accountID, now.Unix(), except)
	if err != nil {
		return 0, 0, nil, fmt.Errorf("prepaid stripe: open top-ups: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var r CardTopUpReservation
		var kind string
		if err := rows.Scan(&r.ID, &kind, &r.CheckoutSessionID, &r.SessionExpiresUnix, &r.ExpiresUnix, &r.AmountCredits); err != nil {
			return 0, 0, nil, fmt.Errorf("prepaid stripe: open top-ups: %w", err)
		}
		if kind == "checkout" && r.CheckoutSessionID != "" {
			replaceable = append(replaceable, r)
		} else {
			fixed += r.AmountCredits
			fixedUntil = max(fixedUntil, r.ExpiresUnix)
		}
	}
	return fixed, fixedUntil, replaceable, rows.Err()
}

// cardTopUpsPaid sums the account's card top-ups by the amount charged: a
// refund or a clawback does not give room back. A payment leaves a window
// once it is exactly as old as the window.
func cardTopUpsPaid(ctx context.Context, q cardTopUpQueryer, accountID string, now time.Time) (day, month int64, err error) {
	now = now.UTC()
	// The stored text has a variable-length fraction, so the query bounds by
	// whole seconds and the exact comparison is on parsed times.
	rows, err := q.QueryContext(ctx, `
SELECT credited_credits, created_at_utc
  FROM prepaid_stripe_payments
 WHERE account_id = ? AND created_at_utc >= ?`,
		accountID, now.Add(-cardTopUpMonthWindow-time.Second).Format("2006-01-02T15:04:05"))
	if err != nil {
		return 0, 0, fmt.Errorf("prepaid stripe: top-up totals: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var credits int64
		var raw string
		if err := rows.Scan(&credits, &raw); err != nil {
			return 0, 0, fmt.Errorf("prepaid stripe: top-up totals: %w", err)
		}
		at, err := time.Parse(time.RFC3339Nano, raw)
		if err != nil {
			return 0, 0, fmt.Errorf("prepaid stripe: top-up time: %w", err)
		}
		age := now.Sub(at)
		if age < cardTopUpMonthWindow {
			month += credits
		}
		if age < cardTopUpDayWindow {
			day += credits
		}
	}
	return day, month, rows.Err()
}

// disputedCardsSQL ties open and lost disputes to cards, then to the account
// ?1 through its recorded cards. The disputed payment, a top-up or an Unlimited
// subscription invoice, names its card directly, or through its promo grant. A
// payment without a recorded card is matched through its account's cards where
// that is unambiguous. blocking leaves out what an operator released.
const disputedCardsSQL = `
WITH disputed AS (
    SELECT d.dispute_id, COALESCE(
             NULLIF((SELECT p.card_fingerprint FROM prepaid_stripe_payments p WHERE p.payment_intent_id = d.payment_intent_id), ''),
             NULLIF((SELECT i.card_fingerprint FROM unlimited_subscription_invoices i WHERE i.payment_intent_id = d.payment_intent_id AND i.payment_intent_id <> ''), ''),
             NULLIF((SELECT g.card_fingerprint FROM pending_promo_grants g WHERE g.payment_intent_id = d.payment_intent_id), ''),
             (SELECT MAX(f.card_fingerprint) FROM account_card_fingerprints f
               WHERE f.account_id = d.account_id
              HAVING COUNT(DISTINCT f.card_fingerprint) = 1)
           ) AS card_fingerprint
      FROM prepaid_stripe_disputes d
     WHERE d.status IN ('open', 'lost')
), blocking AS (
    SELECT disputed.dispute_id, disputed.card_fingerprint
      FROM disputed
      JOIN account_card_fingerprints mine ON mine.account_id = ?1 AND mine.card_fingerprint = disputed.card_fingerprint
     WHERE NOT EXISTS (
         SELECT 1 FROM card_dispute_releases r
          WHERE r.account_id = ?1 AND r.card_fingerprint = disputed.card_fingerprint AND r.dispute_id = disputed.dispute_id)
)`

// accountUsedDisputedCard reports whether a disputed card stops the account.
func accountUsedDisputedCard(ctx context.Context, q cardTopUpQueryer, accountID string) (bool, error) {
	var used bool
	if err := q.QueryRowContext(ctx, disputedCardsSQL+` SELECT EXISTS(SELECT 1 FROM blocking)`, accountID).Scan(&used); err != nil {
		return false, fmt.Errorf("prepaid stripe: disputed card lookup: %w", err)
	}
	return used, nil
}

// AccountUsedDisputedCard reports whether the account used a card with an open
// or lost dispute that no operator released for it.
func (s *Store) AccountUsedDisputedCard(ctx context.Context, accountID string) (bool, error) {
	return accountUsedDisputedCard(ctx, s.reader(), strings.TrimSpace(accountID))
}

// blockingCardDisputes lists the disputes through which a card stops the
// account.
func blockingCardDisputes(ctx context.Context, q cardTopUpQueryer, accountID, fingerprint string) ([]string, error) {
	rows, err := q.QueryContext(ctx, disputedCardsSQL+` SELECT dispute_id FROM blocking WHERE card_fingerprint = ?2`, accountID, fingerprint)
	if err != nil {
		return nil, fmt.Errorf("prepaid stripe: disputed card lookup: %w", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// recordStripePaymentCardTx keeps the card of one payment. The two webhooks
// of a checkout arrive in either order and only one of them knows the card.
func recordStripePaymentCardTx(ctx context.Context, conn *sql.Conn, paymentIntentID, fingerprint string) error {
	fp := strings.TrimSpace(fingerprint)
	if fp == "" || !cardFingerprintPattern.MatchString(fp) {
		return nil
	}
	if _, err := conn.ExecContext(ctx, `
UPDATE prepaid_stripe_payments SET card_fingerprint = ?, card_lookup_method_id = '' WHERE payment_intent_id = ? AND card_fingerprint = ''`, fp, paymentIntentID); err != nil {
		return fmt.Errorf("prepaid stripe: record payment card: %w", err)
	}
	return nil
}

// notePaymentCardLookupTx remembers the payment method of a payment whose card
// is not known yet, so that the lookup can be repeated.
func notePaymentCardLookupTx(ctx context.Context, conn *sql.Conn, paymentIntentID, paymentMethodID string) error {
	if _, err := conn.ExecContext(ctx, `
UPDATE prepaid_stripe_payments SET card_lookup_method_id = ? WHERE payment_intent_id = ? AND card_fingerprint = ''`, paymentMethodID, paymentIntentID); err != nil {
		return fmt.Errorf("prepaid stripe: note card lookup: %w", err)
	}
	return nil
}

const (
	// StripeCardLookupMaxTries is how often a card lookup is repeated. The wait
	// between two tries doubles from a minute to an hour, so that they span
	// about 45 hours.
	StripeCardLookupMaxTries   = 50
	stripeCardLookupMaxBackoff = time.Hour
)

// stripeCardLookupBackoff is the wait after tries failed lookups.
func stripeCardLookupBackoff(tries int) time.Duration {
	if tries > 6 {
		return stripeCardLookupMaxBackoff
	}
	return time.Minute << max(tries-1, 0)
}

// StripeCardLookup is a payment whose card is still to be looked up. Tries are
// the lookups made so far.
type StripeCardLookup struct {
	PaymentIntentID, PaymentMethodID, AccountID string
	Tries                                       int
}

// PendingStripeCardLookups lists payments recorded without their card whose
// next lookup is due. One is given up after StripeCardLookupMaxTries.
func (s *Store) PendingStripeCardLookups(ctx context.Context, limit int, now time.Time) ([]StripeCardLookup, error) {
	rows, err := s.reader().QueryContext(ctx, `
SELECT payment_intent_id, card_lookup_method_id, account_id, card_lookup_tries FROM prepaid_stripe_payments
 WHERE card_lookup_method_id <> '' AND card_lookup_tries < ? AND card_lookup_next_unix <= ?
 ORDER BY card_lookup_next_unix, payment_intent_id LIMIT ?`, StripeCardLookupMaxTries, now.Unix(), limit)
	if err != nil {
		return nil, fmt.Errorf("prepaid stripe: pending card lookups: %w", err)
	}
	defer rows.Close()
	var out []StripeCardLookup
	for rows.Next() {
		var l StripeCardLookup
		if err := rows.Scan(&l.PaymentIntentID, &l.PaymentMethodID, &l.AccountID, &l.Tries); err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

// FinishStripeCardLookup records the result of one repeated lookup. An empty
// fingerprint with final set gives the lookup up; without it, it stays pending.
func (s *Store) FinishStripeCardLookup(ctx context.Context, paymentIntentID, fingerprint string, final bool, now time.Time) error {
	return s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		if strings.TrimSpace(fingerprint) != "" {
			var accountID string
			if err := conn.QueryRowContext(ctx, `SELECT account_id FROM prepaid_stripe_payments WHERE payment_intent_id = ?`, paymentIntentID).Scan(&accountID); err != nil {
				return fmt.Errorf("prepaid stripe: card lookup: %w", err)
			}
			if err := recordAccountCardFingerprintTx(ctx, conn, accountID, fingerprint, "stripe_payg", now); err != nil {
				return err
			}
			if err := recordStripePaymentCardTx(ctx, conn, paymentIntentID, fingerprint); err != nil {
				return err
			}
			if err := reclaimDuplicateBuyerGiftsTx(ctx, conn, paymentIntentID, fingerprint, now); err != nil {
				return err
			}
			final = true
		}
		var tries int
		if err := conn.QueryRowContext(ctx, `SELECT card_lookup_tries + 1 FROM prepaid_stripe_payments WHERE payment_intent_id = ?`, paymentIntentID).Scan(&tries); err != nil {
			return fmt.Errorf("prepaid stripe: card lookup: %w", err)
		}
		// A closed account keeps no reference to its card once nothing uses it.
		if _, err := conn.ExecContext(ctx, `
UPDATE prepaid_stripe_payments
   SET card_lookup_tries = ?1, card_lookup_next_unix = ?2,
       card_lookup_method_id = CASE WHEN ?3 OR (?1 >= ?4 AND EXISTS (SELECT 1 FROM account_closures x WHERE x.account_id = prepaid_stripe_payments.account_id))
         THEN '' ELSE card_lookup_method_id END
 WHERE payment_intent_id = ?5`, tries, now.Add(stripeCardLookupBackoff(tries)).Unix(), final, StripeCardLookupMaxTries, paymentIntentID); err != nil {
			return fmt.Errorf("prepaid stripe: card lookup: %w", err)
		}
		return nil
	})
}
