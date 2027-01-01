package billing

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Operator grants (SPEC-005 I.16): one free 30-day, one-seat Unlimited Plan
// period. The period is an ordinary plan_fee_charges row with price_credits 0
// and funding operator_grant, so entitlement, fair use, the subscriber cap and
// revocation treat it like any other period, while balance, sales, referral
// and first-purchase reads never see money that was not paid.

const (
	// UnlimitedFundingGrant marks a period an operator gave away.
	UnlimitedFundingGrant = "operator_grant"

	// unlimitedGrantKeyPrefix separates operator keys from buyer and Stripe
	// keys, which share the per-account unique index. It is not reserved: a
	// buyer key that starts with it makes the grant fail with
	// ErrPlanIdempotencyConflict, and another key works.
	unlimitedGrantKeyPrefix = "grant:"
)

const (
	planFeePriceCheckV1   = "CHECK(price_credits > 0)"
	planFeePriceCheckV2   = "CHECK(price_credits >= 0 AND (price_credits = 0) = (funding = 'operator_grant'))"
	planFeeFundingCheckV1 = "CHECK(funding IN ('balance','stripe_subscription'))"
	planFeeFundingCheckV2 = "CHECK(funding IN ('balance','stripe_subscription','operator_grant'))"
)

// planFeeGrantSchema keeps who-and-why evidence for each grant.
const planFeeGrantSchema = `
CREATE TABLE IF NOT EXISTS plan_fee_grants (
    charge_id INTEGER PRIMARY KEY REFERENCES plan_fee_charges(id),
    account_id TEXT NOT NULL CHECK(account_id <> ''),
    note TEXT NOT NULL CHECK(note <> ''),
    created_at_utc TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_plan_fee_grants_account ON plan_fee_grants(account_id);
CREATE TRIGGER IF NOT EXISTS plan_fee_grants_no_update
BEFORE UPDATE ON plan_fee_grants BEGIN SELECT RAISE(ABORT, 'plan_fee_grants is append-only'); END;
CREATE TRIGGER IF NOT EXISTS plan_fee_grants_no_delete
BEFORE DELETE ON plan_fee_grants BEGIN SELECT RAISE(ABORT, 'plan_fee_grants is append-only'); END;
`

var (
	// ErrUnlimitedGrantUnknownAccount means the account is closed or no
	// sign-in or account record is found for it, so the ID may be mistyped or deleted.
	ErrUnlimitedGrantUnknownAccount = errors.New("plans: no active account or sign-in record is found for this account")
	// ErrUnlimitedGrantPlanLive refuses a grant while the account has a
	// current or future Unlimited period or a live card subscription.
	ErrUnlimitedGrantPlanLive = errors.New("plans: the account already has a live unlimited plan")
	// ErrUnlimitedGrantBlocked refuses a grant to an account that is frozen,
	// has an open Stripe dispute or owes a clawback.
	ErrUnlimitedGrantBlocked = errors.New("plans: unlimited grant blocked by account freeze, stripe dispute or clawback")
)

// ensureUnlimitedGrants admits operator_grant rows. It runs after the funding
// column exists. Existing rows satisfy the wider CHECKs and none is rewritten.
// No compat floor is recorded: an older binary reads a grant row as a period
// that adds nothing to the balance, so a rollback stays safe.
func (s *Store) ensureUnlimitedGrants(ctx context.Context) error {
	if err := s.widenSchemaChecks(ctx, []schemaCheckWidening{
		{table: "plan_fee_charges", from: planFeeFundingCheckV1, to: planFeeFundingCheckV2},
		{table: "plan_fee_charges", from: planFeePriceCheckV1, to: planFeePriceCheckV2},
	}, 0); err != nil {
		return fmt.Errorf("unlimited grant: widen checks: %w", err)
	}
	if _, err := s.db.ExecContext(ctx, planFeeGrantSchema); err != nil {
		return fmt.Errorf("unlimited grant schema: %w", err)
	}
	return nil
}

// GrantUnlimitedInput asks for one free Unlimited period.
type GrantUnlimitedInput struct {
	AccountID string
	// Note says why the period is given (1 to 500 characters).
	Note string
	// IdempotencyKey is required, so a repeated call never grants twice.
	IdempotencyKey string
}

// GrantUnlimitedResult reports the granted period.
type GrantUnlimitedResult struct {
	AccountID      string `json:"account_id"`
	ChargeID       int64  `json:"charge_id"`
	PeriodStartUTC string `json:"period_start_utc"`
	PeriodEndUTC   string `json:"period_end_utc"`
	// Replayed means the key had already granted this period.
	Replayed  bool            `json:"replayed"`
	Unlimited UnlimitedStatus `json:"unlimited"`
}

// GrantUnlimited gives the account one free 30-day, one-seat Unlimited period
// starting now. It moves no money and never renews by itself. sales_enabled
// does not apply; max_active_subscribers does, and so does revocation_enabled:
// a mistaken grant must be reversible. Reusing an idempotency key with another
// note returns ErrPlanIdempotencyConflict.
func (s *Store) GrantUnlimited(ctx context.Context, in GrantUnlimitedInput, now time.Time) (GrantUnlimitedResult, error) {
	return s.grantUnlimitedWithPrefix(ctx, in, unlimitedGrantKeyPrefix, "", 0, now)
}

func (s *Store) grantUnlimitedWithPrefix(ctx context.Context, in GrantUnlimitedInput, keyPrefix, keyUpper string, dailyLimit int, now time.Time) (GrantUnlimitedResult, error) {
	in.AccountID, in.Note, in.IdempotencyKey = strings.TrimSpace(in.AccountID), strings.TrimSpace(in.Note), strings.TrimSpace(in.IdempotencyKey)
	key := keyPrefix + in.IdempotencyKey
	if !unlimitedAccountIDPattern.MatchString(in.AccountID) || !validAccountFreezeNote(in.Note) ||
		in.IdempotencyKey == "" || len(key) > maxPlanIdempotencyKeyLen {
		return GrantUnlimitedResult{}, ErrPlanInvalidInput
	}
	now = utcNow(now)
	nowMs := now.UnixMilli()
	cfg := s.unlimitedPlanConfig()
	out := GrantUnlimitedResult{AccountID: in.AccountID}
	err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		finish := func(chargeID, startMs, endMs int64) error {
			out.ChargeID = chargeID
			out.PeriodStartUTC = time.UnixMilli(startMs).UTC().Format(time.RFC3339)
			out.PeriodEndUTC = time.UnixMilli(endMs).UTC().Format(time.RFC3339)
			st, err := unlimitedStatusTx(ctx, conn, cfg, in.AccountID, now)
			out.Unlimited = st
			return err
		}
		var chargeID, startMs, endMs int64
		var note string
		err := conn.QueryRowContext(ctx, `
SELECT c.id, c.period_start_ms, c.period_end_ms, COALESCE(g.note, '')
  FROM plan_fee_charges c LEFT JOIN plan_fee_grants g ON g.charge_id = c.id
 WHERE c.account_id = ? AND c.idempotency_key = ?`, in.AccountID, key).Scan(&chargeID, &startMs, &endMs, &note)
		if err == nil {
			if note != in.Note {
				return ErrPlanIdempotencyConflict
			}
			out.Replayed = true
			return finish(chargeID, startMs, endMs)
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("unlimited grant: idempotency lookup: %w", err)
		}
		// A free period is a plan too, also when support gives it.
		if err := planPurchaseAllowedQ(ctx, conn, in.AccountID, RenewalLockPlanUnlimited); err != nil {
			return err
		}
		// period_end_ms > cutoffMs leverages idx_plan_fee_charges_end (lossless under
		// CHECK(period_end_ms > period_start_ms)); operator_grant rows always set startMs = nowMs.
		if dailyLimit > 0 {
			var count int
			cutoffMs := nowMs - (24 * time.Hour).Milliseconds()
			if err := conn.QueryRowContext(ctx, `
SELECT COUNT(*)
  FROM plan_fee_charges
 WHERE period_end_ms > ?
   AND period_start_ms >= ?
   AND funding = ?
   AND idempotency_key >= ?
   AND idempotency_key < ?`,
				cutoffMs, cutoffMs, UnlimitedFundingGrant, keyPrefix, keyUpper,
			).Scan(&count); err != nil {
				return fmt.Errorf("unlimited grant: daily cap check: %w", err)
			}
			if count >= dailyLimit {
				return ErrSupportGrantDailyLimitExceeded
			}
		}
		if !cfg.RevocationEnabled {
			return ErrUnlimitedRevocationDisabled
		}

		known, err := accountHasSignInTx(ctx, conn, in.AccountID)
		if err != nil {
			return err
		}
		if !known {
			return ErrUnlimitedGrantUnknownAccount
		}
		live, err := hasRow(ctx, conn, "grant live plan", `SELECT EXISTS(SELECT 1 FROM unlimited_subscriptions WHERE account_id = ?1 AND status IN (`+unlimitedLiveStatusSQL+`))
    OR EXISTS(SELECT 1 FROM plan_fee_charges WHERE account_id = ?1 AND tier = 'unlimited' AND period_end_ms > ?2 AND `+unrevokedFeeSQL+`)`, in.AccountID, nowMs)
		if err != nil {
			return err
		}
		if live {
			return ErrUnlimitedGrantPlanLive
		}
		bal, err := prepaidBalance(ctx, conn, in.AccountID)
		if err != nil {
			return err
		}
		if bal.StripeBlocked() {
			return ErrUnlimitedGrantBlocked
		}
		n, err := countUnlimitedSubscribersTx(ctx, conn, nowMs)
		if err != nil {
			return err
		}
		if n >= cfg.MaxActiveSubscribers {
			return ErrUnlimitedSoldOut
		}

		model := unlimitedCoveredModel(cfg)
		if NormalizeModelKey(model) != NormalizeModelKey(UnlimitedModel) {
			// The same contract any fee row for a configured model records (I.9).
			if err := recordBillingCompatFloorExec(ctx, conn, billingCompatContractUnlimitedAgents); err != nil {
				return fmt.Errorf("unlimited grant: record billing compat floor: %w", err)
			}
		}
		if err := resetUnlimitedTrialCarryoverTx(ctx, conn, in.AccountID, nowMs, nowMs); err != nil {
			return err
		}
		startMs, endMs = nowMs, nowMs+PlanDuration.Milliseconds()
		stamp := now.Format(time.RFC3339Nano)
		res, err := conn.ExecContext(ctx, `
INSERT INTO plan_fee_charges (account_id, tier, event_type, model, price_credits, agents, funding, period_start_ms, period_end_ms, idempotency_key, created_at_utc)
VALUES (?, 'unlimited', 'subscribe', ?, 0, 1, ?, ?, ?, ?, ?)`,
			in.AccountID, model, UnlimitedFundingGrant, startMs, endMs, key, stamp)
		if err != nil {
			return fmt.Errorf("unlimited grant: insert period: %w", err)
		}
		if chargeID, err = res.LastInsertId(); err != nil {
			return fmt.Errorf("unlimited grant: period id: %w", err)
		}
		if _, err := conn.ExecContext(ctx, `
INSERT INTO plan_fee_grants (charge_id, account_id, note, created_at_utc) VALUES (?, ?, ?, ?)`,
			chargeID, in.AccountID, in.Note, stamp); err != nil {
			return fmt.Errorf("unlimited grant: insert note: %w", err)
		}
		return finish(chargeID, startMs, endMs)
	})
	if err != nil {
		return GrantUnlimitedResult{}, err
	}
	return out, nil
}
