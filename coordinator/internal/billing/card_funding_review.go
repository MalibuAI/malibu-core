package billing

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// Operator review of card-funded credits and disputed cards (SPEC-005 §7.9,
// SPEC-052-R008). A decision is one append-only row; its idempotency key
// identifies the request that made it.

const (
	// CardCreditsRelease lets an account's held credits mature by age alone.
	CardCreditsRelease = "release_credits"
	// CardCreditsVoid keeps them out of every payout for good.
	CardCreditsVoid = "void_credits"
	cardRelease     = "release_card"

	cardReviewMaxRows = 200
)

var (
	// ErrCardReviewNothingHeld means the account has no credit the decision
	// covers, or is not on a payment hold.
	ErrCardReviewNothingHeld = errors.New("card review: no held credits")
	// ErrCardReviewDisputeOpen refuses a void before the dispute is decided.
	ErrCardReviewDisputeOpen = errors.New("card review: a dispute is still open")
	// ErrCardReviewAmountChanged means the held amount is not the one the
	// operator confirmed.
	ErrCardReviewAmountChanged = errors.New("card review: held amount differs")
	// ErrCardReviewHoldChanged means the account's hold reasons, or the card's
	// disputes, are not the ones the operator read.
	ErrCardReviewHoldChanged = errors.New("card review: hold reasons differ")
	// ErrCardReviewLimitTooSmall means the first held credit alone is above
	// the limit of a partial decision.
	ErrCardReviewLimitTooSmall = errors.New("card review: limit covers no credit")
	// ErrCardReviewCardNotBlocked means the card does not stop the account.
	ErrCardReviewCardNotBlocked = errors.New("card review: card does not block the account")
)

const cardFundingReviewSchema = `
CREATE TABLE IF NOT EXISTS card_funding_decisions (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    account_id TEXT NOT NULL CHECK(account_id <> ''),
    action TEXT NOT NULL CHECK(action IN ('release_credits','void_credits','release_card')),
    card_fingerprint TEXT NOT NULL DEFAULT '',
    credit_count INTEGER NOT NULL DEFAULT 0,
    provider_credits INTEGER NOT NULL DEFAULT 0,
    -- What the operator read and asked for: the newest hold reason, the whole
    -- held amount, and the most a partial decision may cover.
    hold_version INTEGER NOT NULL DEFAULT 0,
    held_provider_credits INTEGER NOT NULL DEFAULT 0,
    limit_provider_credits INTEGER,
    reason TEXT NOT NULL CHECK(reason <> ''),
    actor TEXT NOT NULL CHECK(actor <> ''),
    idempotency_key TEXT NOT NULL UNIQUE CHECK(idempotency_key <> ''),
    decided_at_utc TEXT NOT NULL,
    CHECK((action = 'release_card') = (card_fingerprint <> ''))
);
CREATE INDEX IF NOT EXISTS idx_card_funding_decisions_account ON card_funding_decisions(account_id, id);
CREATE TRIGGER IF NOT EXISTS trg_card_funding_decisions_no_update
BEFORE UPDATE ON card_funding_decisions BEGIN SELECT RAISE(ABORT, 'card_funding_decisions is append-only'); END;
CREATE TRIGGER IF NOT EXISTS trg_card_funding_decisions_no_delete
BEFORE DELETE ON card_funding_decisions BEGIN SELECT RAISE(ABORT, 'card_funding_decisions is append-only'); END;
CREATE TABLE IF NOT EXISTS card_dispute_releases (
    account_id TEXT NOT NULL,
    card_fingerprint TEXT NOT NULL,
    dispute_id TEXT NOT NULL,
    decision_id INTEGER NOT NULL,
    PRIMARY KEY (account_id, card_fingerprint, dispute_id)
);
CREATE TRIGGER IF NOT EXISTS trg_card_dispute_releases_insert
BEFORE INSERT ON card_dispute_releases
WHEN NOT EXISTS (
    SELECT 1 FROM card_funding_decisions d
     WHERE d.id = NEW.decision_id AND d.action = 'release_card'
       AND d.account_id = NEW.account_id AND d.card_fingerprint = NEW.card_fingerprint)
BEGIN SELECT RAISE(ABORT, 'a card release needs its recorded decision'); END;
CREATE TRIGGER IF NOT EXISTS trg_card_dispute_releases_no_update
BEFORE UPDATE ON card_dispute_releases BEGIN SELECT RAISE(ABORT, 'card_dispute_releases is append-only'); END;
CREATE TRIGGER IF NOT EXISTS trg_card_dispute_releases_no_delete
BEFORE DELETE ON card_dispute_releases BEGIN SELECT RAISE(ABORT, 'card_dispute_releases is append-only'); END;
`

// CardReviewDecision is one recorded decision.
type CardReviewDecision struct {
	ID              int64  `json:"id"`
	AccountID       string `json:"account_id"`
	Action          string `json:"action"`
	CardFingerprint string `json:"card_fingerprint,omitempty"`
	CreditCount     int64  `json:"credit_count"`
	ProviderCredits int64  `json:"provider_credits"`
	// HeldProviderCredits is the whole held amount at the time of the decision
	// and LimitProviderCredits the bound of a partial one.
	HeldProviderCredits  int64  `json:"held_provider_credits,omitempty"`
	LimitProviderCredits *int64 `json:"limit_provider_credits,omitempty"`
	HoldVersion          int64  `json:"hold_version,omitempty"`
	Reason               string `json:"reason"`
	Actor                string `json:"actor"`
	DecidedAtUTC         string `json:"decided_at_utc"`
}

// CardReviewInput is an operator decision. For credits, ProviderCredits and
// HoldVersion are the held amount and the hold the operator read, and
// LimitCredits, when set, bounds a partial decision. For a card,
// CardFingerprint names it and DisputeIDs are the disputes the operator read.
type CardReviewInput struct {
	AccountID       string
	Action          string
	ProviderCredits int64
	HoldVersion     int64
	LimitCredits    *int64
	CardFingerprint string
	DisputeIDs      []string
	Reason          string
	Actor           string
	IdempotencyKey  string
}

const cardReviewDecisionColumns = `id, account_id, action, card_fingerprint, credit_count, provider_credits, held_provider_credits, limit_provider_credits, hold_version, reason, actor, decided_at_utc`

func scanCardReviewDecision(row interface{ Scan(...any) error }) (CardReviewDecision, error) {
	var d CardReviewDecision
	err := row.Scan(&d.ID, &d.AccountID, &d.Action, &d.CardFingerprint, &d.CreditCount, &d.ProviderCredits, &d.HeldProviderCredits, &d.LimitProviderCredits, &d.HoldVersion, &d.Reason, &d.Actor, &d.DecidedAtUTC)
	return d, err
}

func sameLimit(a, b *int64) bool {
	return a == b || (a != nil && b != nil && *a == *b)
}

// DecideCardFunding applies one operator decision and records it. Repeating a
// request returns its first result; the same key with other content is
// ErrPlanIdempotencyConflict.
//
// A release covers held credits, also those settled into a payout that waits,
// for the hold reasons that exist now: a reason that starts later holds what
// is still unpaid again. A void covers the unsettled ones for good.
//
// A dispute names a payment, but a credit is paid from the buyer's one
// balance, so no credit belongs to one payment. A partial decision therefore
// names an amount: it covers held credits one after the other for as long as
// their sum stays within the limit. A release starts at the oldest, as the
// account's earlier requests were paid before its later ones; a void starts at
// the newest.
func (s *Store) DecideCardFunding(ctx context.Context, in CardReviewInput, now time.Time) (CardReviewDecision, error) {
	in.AccountID, in.Reason = strings.TrimSpace(in.AccountID), strings.TrimSpace(in.Reason)
	in.Actor, in.IdempotencyKey = strings.TrimSpace(in.Actor), strings.TrimSpace(in.IdempotencyKey)
	in.CardFingerprint = strings.TrimSpace(in.CardFingerprint)
	credits := in.Action == CardCreditsRelease || in.Action == CardCreditsVoid
	if in.AccountID == "" || in.Actor == "" || in.IdempotencyKey == "" || len(in.IdempotencyKey) > 256 || !validAccountFreezeNote(in.Reason) ||
		(!credits && (in.Action != cardRelease || in.CardFingerprint == "" || in.LimitCredits != nil)) ||
		(credits && (in.CardFingerprint != "" || in.ProviderCredits < 0 || in.LimitCredits != nil && *in.LimitCredits <= 0)) {
		return CardReviewDecision{}, ErrPrepaidInvalid
	}
	var out CardReviewDecision
	err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		var disputes, read []string
		if !credits {
			read = slices.Clone(in.DisputeIDs)
			slices.Sort(read)
		}
		prior, err := scanCardReviewDecision(conn.QueryRowContext(ctx, `SELECT `+cardReviewDecisionColumns+` FROM card_funding_decisions WHERE idempotency_key = ?`, in.IdempotencyKey))
		if err == nil {
			if !credits {
				if disputes, err = releasedDisputesTx(ctx, conn, prior.ID); err != nil {
					return err
				}
			}
			if prior.AccountID != in.AccountID || prior.Action != in.Action || prior.CardFingerprint != in.CardFingerprint || prior.Reason != in.Reason ||
				!slices.Equal(disputes, read) ||
				(credits && (prior.HeldProviderCredits != in.ProviderCredits || prior.HoldVersion != in.HoldVersion || !sameLimit(prior.LimitProviderCredits, in.LimitCredits))) {
				return ErrPlanIdempotencyConflict
			}
			out = prior
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("card review: prior decision: %w", err)
		}
		var covered cardCreditsCover
		if credits {
			if covered, err = coverCardCreditsTx(ctx, conn, in); err != nil {
				return err
			}
		} else {
			if disputes, err = blockingCardDisputes(ctx, conn, in.AccountID, in.CardFingerprint); err != nil {
				return err
			}
			if len(disputes) == 0 {
				return ErrCardReviewCardNotBlocked
			}
			slices.Sort(disputes)
			if !slices.Equal(read, disputes) {
				return ErrCardReviewHoldChanged
			}
			in.ProviderCredits, in.HoldVersion = 0, 0
		}
		stamp := now.UTC().Format(time.RFC3339Nano)
		res, err := conn.ExecContext(ctx, `
INSERT INTO card_funding_decisions (account_id, action, card_fingerprint, credit_count, provider_credits, hold_version, held_provider_credits, limit_provider_credits, reason, actor, idempotency_key, decided_at_utc)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, in.AccountID, in.Action, in.CardFingerprint, covered.count, covered.providerCredits, in.HoldVersion, in.ProviderCredits, in.LimitCredits,
			in.Reason, in.Actor, in.IdempotencyKey, stamp)
		if err != nil {
			return fmt.Errorf("card review: record: %w", err)
		}
		id, err := res.LastInsertId()
		if err != nil {
			return err
		}
		if credits {
			resolution := "released"
			if in.Action == CardCreditsVoid {
				resolution = "voided"
			}
			heldSQL, hErr := heldCardFundedSQL(ctx, conn)
			if hErr != nil {
				return hErr
			}
			_, err = conn.ExecContext(ctx, `
UPDATE card_funded_request_credits SET resolution = ?2, decision_id = ?3, covered_reason_id = ?4
 WHERE request_credit_id IN (SELECT cfc.request_credit_id`+heldSQL+cardDecisionScopeSQL(in.Action)+` AND lrc.id BETWEEN ?5 AND ?6)`,
				in.AccountID, resolution, id, in.HoldVersion, covered.minID, covered.maxID)
		} else {
			for _, dispute := range disputes {
				if _, err = conn.ExecContext(ctx, `INSERT INTO card_dispute_releases (account_id, card_fingerprint, dispute_id, decision_id) VALUES (?, ?, ?, ?)`, in.AccountID, in.CardFingerprint, dispute, id); err != nil {
					break
				}
			}
			if err == nil {
				err = clearCardTopUpDeferralTx(ctx, conn, in.AccountID, stamp)
			}
		}
		if err != nil {
			return fmt.Errorf("card review: apply: %w", err)
		}
		out, err = scanCardReviewDecision(conn.QueryRowContext(ctx, `SELECT `+cardReviewDecisionColumns+` FROM card_funding_decisions WHERE id = ?`, id))
		return err
	})
	if err != nil {
		return CardReviewDecision{}, err
	}
	return out, nil
}

// cardDecisionScopeSQL narrows heldCardFundedSQL to what an action covers: a
// credit in a ready payout is released from it before it can be voided.
func cardDecisionScopeSQL(action string) string {
	if action == CardCreditsVoid {
		return ` AND lrc.settled = 0`
	}
	return ``
}

// cardCreditsCover is what a decision covers: the held credits in its scope
// with a ledger id from minID to maxID.
type cardCreditsCover struct {
	minID, maxID, count, providerCredits int64
}

// releasedDisputesTx returns the disputes a card release covered, sorted.
func releasedDisputesTx(ctx context.Context, conn *sql.Conn, decisionID int64) ([]string, error) {
	rows, err := conn.QueryContext(ctx, `SELECT dispute_id FROM card_dispute_releases WHERE decision_id = ?`, decisionID)
	if err != nil {
		return nil, fmt.Errorf("card review: released disputes: %w", err)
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
	slices.Sort(out)
	return out, rows.Err()
}

func coverCardCreditsTx(ctx context.Context, conn *sql.Conn, in CardReviewInput) (cardCreditsCover, error) {
	var out cardCreditsCover
	var version int64
	err := conn.QueryRowContext(ctx, `SELECT latest_reason_id FROM card_funded_account_holds WHERE account_id = ?`, in.AccountID).Scan(&version)
	if errors.Is(err, sql.ErrNoRows) {
		return out, ErrCardReviewNothingHeld
	}
	if err != nil {
		return out, fmt.Errorf("card review: hold: %w", err)
	}
	if version != in.HoldVersion {
		return out, ErrCardReviewHoldChanged
	}
	if in.Action == CardCreditsVoid {
		open, err := hasRow(ctx, conn, "open dispute", `SELECT EXISTS(SELECT 1 FROM prepaid_stripe_disputes WHERE account_id = ? AND status = 'open')`, in.AccountID)
		if err != nil {
			return out, err
		}
		if open {
			return out, ErrCardReviewDisputeOpen
		}
	}
	heldSQL, err := heldCardFundedSQL(ctx, conn)
	if err != nil {
		return out, err
	}
	order := ` ORDER BY lrc.id`
	if in.Action == CardCreditsVoid {
		order = ` ORDER BY lrc.id DESC`
	}
	rows, err := conn.QueryContext(ctx, `SELECT lrc.id, lrc.provider_credits`+heldSQL+cardDecisionScopeSQL(in.Action)+order, in.AccountID)
	if err != nil {
		return out, fmt.Errorf("card review: held credits: %w", err)
	}
	defer rows.Close()
	var held, total int64
	full := false
	for rows.Next() {
		var id, credits int64
		if err := rows.Scan(&id, &credits); err != nil {
			return out, err
		}
		held++
		total += credits
		full = full || in.LimitCredits != nil && total > *in.LimitCredits
		if !full {
			if held == 1 {
				out.minID, out.maxID = id, id
			}
			out.minID, out.maxID = min(out.minID, id), max(out.maxID, id)
			out.count, out.providerCredits = held, total
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return out, fmt.Errorf("card review: held credits: %w", err)
	}
	switch {
	case held == 0:
		return out, ErrCardReviewNothingHeld
	case total != in.ProviderCredits:
		return out, ErrCardReviewAmountChanged
	case out.count == 0:
		return out, ErrCardReviewLimitTooSmall
	}
	return out, nil
}

// ReleaseDisputedCard lets accountID use a card again although a dispute on
// that card is open or lost. It covers the disputes the card has now; a later
// dispute stops the account again.
func (s *Store) ReleaseDisputedCard(ctx context.Context, in CardReviewInput, now time.Time) (CardReviewDecision, error) {
	in.Action = cardRelease
	return s.DecideCardFunding(ctx, in, now)
}

// CardReviewAccount is an account's card review state for the operator.
type CardReviewAccount struct {
	AccountID    string `json:"account_id"`
	OnHold       bool   `json:"on_hold"`
	HeldSinceUTC string `json:"held_since_utc,omitempty"`
	// HoldVersion is the newest of Reasons; a decision names the version the
	// operator read.
	HoldVersion int64            `json:"hold_version,omitempty"`
	Reasons     []CardHoldReason `json:"reasons,omitempty"`
	// Unsettled credits wait for the hold; ready ones are in payout rows that
	// wait for it. A release covers both, a void only the unsettled ones.
	UnsettledCount           int64 `json:"unsettled_credit_count"`
	UnsettledProviderCredits int64 `json:"unsettled_provider_credits"`
	ReadyCount               int64 `json:"ready_credit_count"`
	ReadyProviderCredits     int64 `json:"ready_provider_credits"`
	// BlockedCards maps each disputed card that stops the account's top-ups
	// to its open or lost disputes.
	BlockedCards map[string][]string  `json:"blocked_cards,omitempty"`
	HeldPayouts  []HeldPayout         `json:"held_payouts,omitempty"`
	Disputes     []CardReviewDispute  `json:"disputes,omitempty"`
	Decisions    []CardReviewDecision `json:"decisions,omitempty"`
}

// CardReviewDispute is one dispute of an account's payments.
type CardReviewDispute struct {
	DisputeID    string `json:"dispute_id"`
	Status       string `json:"status"`
	CreatedAtUTC string `json:"created_at_utc"`
}

// HeldCardAccounts lists the accounts on a payment hold, newest first, without
// their disputes, cards, payouts and decisions.
func (s *Store) HeldCardAccounts(ctx context.Context) ([]CardReviewAccount, error) {
	rows, err := s.reader().QueryContext(ctx, `SELECT account_id FROM card_funded_account_holds ORDER BY held_since_utc DESC, account_id LIMIT ?`, cardReviewMaxRows)
	if err != nil {
		return nil, fmt.Errorf("card review: list: %w", err)
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		ids = append(ids, id)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	out := []CardReviewAccount{}
	for _, id := range ids {
		a, err := s.cardReviewTotals(ctx, id)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, nil
}

func (s *Store) cardReviewTotals(ctx context.Context, accountID string) (CardReviewAccount, error) {
	a := CardReviewAccount{AccountID: accountID}
	q := s.reader()
	err := q.QueryRowContext(ctx, `SELECT held_since_utc, latest_reason_id FROM card_funded_account_holds WHERE account_id = ?`, accountID).Scan(&a.HeldSinceUTC, &a.HoldVersion)
	if errors.Is(err, sql.ErrNoRows) {
		return a, nil
	}
	if err != nil {
		return a, fmt.Errorf("card review: hold: %w", err)
	}
	a.OnHold = true
	if a.Reasons, err = cardHoldReasons(ctx, q, accountID); err != nil {
		return a, err
	}
	e, err := cardHoldExposure(ctx, q, accountID)
	if err != nil {
		return a, err
	}
	a.UnsettledCount, a.UnsettledProviderCredits, a.ReadyCount, a.ReadyProviderCredits = e.UnsettledCount, e.UnsettledProviderCredits, e.ReadyCount, e.ReadyProviderCredits
	return a, nil
}

// CardReviewAccountFor returns one account's full card review state.
func (s *Store) CardReviewAccountFor(ctx context.Context, accountID string) (CardReviewAccount, error) {
	accountID = strings.TrimSpace(accountID)
	if accountID == "" {
		return CardReviewAccount{}, ErrPrepaidInvalid
	}
	a, err := s.cardReviewTotals(ctx, accountID)
	if err != nil {
		return a, err
	}
	if a.HeldPayouts, err = s.HeldPayouts(ctx, accountID); err != nil {
		return a, err
	}
	var cards, disputes string
	if err := s.reader().QueryRowContext(ctx, disputedCardsSQL+`
SELECT COALESCE((SELECT json_group_object(card_fingerprint, json(ids)) FROM (
           SELECT card_fingerprint, json_group_array(dispute_id) AS ids FROM blocking GROUP BY card_fingerprint)), '{}'),
       COALESCE((SELECT json_group_array(json_object('dispute_id', dispute_id, 'status', status, 'created_at_utc', created_at_utc)) FROM (
           SELECT dispute_id, status, created_at_utc FROM prepaid_stripe_disputes WHERE account_id = ?1 ORDER BY created_at_utc DESC LIMIT ?2)), '[]')`,
		accountID, cardReviewMaxRows).Scan(&cards, &disputes); err != nil {
		return a, fmt.Errorf("card review: disputes: %w", err)
	}
	if err := errors.Join(json.Unmarshal([]byte(cards), &a.BlockedCards), json.Unmarshal([]byte(disputes), &a.Disputes)); err != nil {
		return a, fmt.Errorf("card review: disputes: %w", err)
	}
	rows, err := s.reader().QueryContext(ctx, `SELECT `+cardReviewDecisionColumns+` FROM card_funding_decisions WHERE account_id = ? ORDER BY id DESC LIMIT ?`, accountID, cardReviewMaxRows)
	if err != nil {
		return a, fmt.Errorf("card review: decisions: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		d, err := scanCardReviewDecision(rows)
		if err != nil {
			return a, err
		}
		a.Decisions = append(a.Decisions, d)
	}
	return a, rows.Err()
}
