package billing

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"
)

// lateAdmitZeroBoundTx records, inside LateAdmitRoutedHold's transaction and
// after its idempotency checks, an offline hold of a zero-bound class
// (offline_admit_version 2, SPEC-005 §2.1d item 6):
//
//   - unlimited: the account's Unlimited Plan period active at servedAt
//     covers the model. The hold is an Unlimited hold (bound 0, no
//     provisional charge) marked offline, so its close records the request's
//     exact fair-use usage. It skips the slot and pacing refusals: the
//     request was already served.
//   - free_access: free access is on, model is the free model and the
//     account was entitled at servedAt. The hold is a free access hold marked
//     offline; it takes one request from the account's and the global daily
//     counts of servedAt's UTC day, and is not eligible once either count is
//     at its limit (a close that served no tokens gives it back).
//
// Not covered: ErrRoutedLateAdmitNotEligible, which the gateway seals
// without any charge. The gateway counted no credit exposure for these
// classes, so they are never charged at prepaid rates.
func (s *Store) lateAdmitZeroBoundTx(ctx context.Context, conn *sql.Conn, in RoutedLateAdmission, day string, servedAt time.Time, offlineAdmittedAt string, clockSkew bool) (RoutedHold, string, bool, error) {
	notEligible := func() (RoutedHold, string, bool, error) {
		return RoutedHold{}, RoutedLateAdmitOutcomeNotEligible, false, ErrRoutedLateAdmitNotEligible
	}
	// As online: an open dispute, a clawback owed or an operator freeze
	// blocks both classes (the request is sealed uncharged and unrecorded).
	if bal, err := prepaidBalance(ctx, conn, in.AccountID); err != nil {
		return RoutedHold{}, RoutedLateAdmitOutcomeError, false, err
	} else if bal.StripeBlocked() {
		return notEligible()
	}
	unlimitedApplied, freeApplied := 0, 0
	var agents int
	switch in.OfflineClass {
	case RoutedOfflineClassUnlimited:
		covered, a, err := s.unlimitedCoversAtTx(ctx, conn, in.AccountID, in.Model, in.NormalizedModel, servedAt)
		if err != nil {
			return RoutedHold{}, RoutedLateAdmitOutcomeError, false, err
		}
		if !covered {
			return notEligible()
		}
		unlimitedApplied, agents = 1, a
	case RoutedOfflineClassFreeAccess:
		cfg := s.freeAccessConfig()
		if !cfg.Enabled || !isFreeAccessModelFor(cfg, in.Model) {
			return notEligible()
		}
		entitled, err := freeAccessEntitledTx(ctx, conn, in.AccountID, servedAt)
		if err != nil {
			return RoutedHold{}, RoutedLateAdmitOutcomeError, false, err
		}
		if !entitled {
			return notEligible()
		}
		// The daily counts follow the day the request was served; the
		// hold's day is that day too, so a no-token close gives back the
		// same day's request. The counts never pass the daily limits: once
		// the account's or the global count is at its limit the request
		// (already served, free) is not recorded and the gateway seals it
		// uncharged, so gateways admitting offline from their own
		// snapshots can never push the day's usage past either limit.
		day = freeAccessDay(servedAt)
		used, err := freeAccessCountTx(ctx, conn, day, in.AccountID)
		if err != nil {
			return RoutedHold{}, RoutedLateAdmitOutcomeError, false, err
		}
		global, err := freeAccessCountTx(ctx, conn, day, freeAccessGlobalAccount)
		if err != nil {
			return RoutedHold{}, RoutedLateAdmitOutcomeError, false, err
		}
		if used >= cfg.PerAccountDailyRequests || global >= cfg.GlobalDailyRequests {
			return notEligible()
		}
		if err := freeAccessAddTx(ctx, conn, day, in.AccountID, 1); err != nil {
			return RoutedHold{}, RoutedLateAdmitOutcomeError, false, err
		}
		if err := freeAccessAddTx(ctx, conn, day, freeAccessGlobalAccount, 1); err != nil {
			return RoutedHold{}, RoutedLateAdmitOutcomeError, false, err
		}
		freeApplied = 1
	default:
		return RoutedHold{}, RoutedLateAdmitOutcomeInvalid, false, fmt.Errorf("%w: unknown offline_class", ErrRoutedInvalid)
	}
	// Key attribution without any refusal, as for a prepaid late admit.
	ka, err := s.storePrepareKeyAdmissionNoRefuseTx(ctx, conn, in.AccountID, in.RequestID, in.KeyID, in.Model, in.Now)
	if err != nil {
		return RoutedHold{}, RoutedLateAdmitOutcomeError, false, err
	}
	// Contract 14: a contract-13 binary would close an offline hold as an
	// ordinary prepaid hold.
	if err := recordBillingCompatFloorExec(ctx, conn, billingCompatContractRoutedOffline); err != nil {
		return RoutedHold{}, RoutedLateAdmitOutcomeError, false, fmt.Errorf("routed billing: compat floor: %w", err)
	}
	cacheRate := effectiveRoutedCacheRate(in.PromptRatePerMtok, in.PromptCacheHitRatePerMtok)
	createdAt := in.Now.UTC().Format(time.RFC3339Nano)
	if _, err := conn.ExecContext(ctx, `
INSERT INTO routed_holds (
    hold_id, account_id, request_id, model, normalized_model, funding, day,
    max_prompt_tokens, max_output_tokens, bound_credits, promo_bound_credits, stripe_funded,
    prompt_rate_per_mtok, prompt_cache_hit_rate_per_mtok, completion_rate_per_mtok, global_multiplier_ppm,
    wholesale_applied, unlimited_applied, unlimited_provisional_units, free_access_applied,
    offline, offline_admitted_at, status, created_at
) VALUES (?, ?, ?, ?, ?, 'prepaid', ?, ?, ?, 0, 0, 0, ?, ?, ?, ?, 0, ?, 0, ?, 1, ?, 'active', ?)`,
		in.HoldID, in.AccountID, in.RequestID, in.Model, in.NormalizedModel, day,
		in.MaxPromptTokens, in.MaxOutputTokens,
		in.PromptRatePerMtok, cacheRate, in.CompletionRateMtok, in.GlobalMultiplierPPM,
		unlimitedApplied, freeApplied,
		offlineAdmittedAt, createdAt); err != nil {
		return RoutedHold{}, RoutedLateAdmitOutcomeError, false, fmt.Errorf("routed billing: insert offline %s hold: %w", in.OfflineClass, err)
	}
	var alertEnqueued bool
	if ka.keyID != "" {
		_, enqueued, err := syncRequestKeyTx(ctx, conn, in.AccountID, in.RequestID, in.Now)
		if err != nil {
			return RoutedHold{}, RoutedLateAdmitOutcomeError, false, err
		}
		alertEnqueued = enqueued
	}
	return RoutedHold{
		HoldID:                    in.HoldID,
		AccountID:                 in.AccountID,
		RequestID:                 in.RequestID,
		Model:                     in.Model,
		NormalizedModel:           in.NormalizedModel,
		Funding:                   RoutedFundingPrepaid,
		Day:                       day,
		MaxPromptTokens:           in.MaxPromptTokens,
		MaxOutputTokens:           in.MaxOutputTokens,
		PromptRatePerMtok:         in.PromptRatePerMtok,
		PromptCacheHitRatePerMtok: cacheRate,
		CompletionRateMtok:        in.CompletionRateMtok,
		GlobalMultiplierPPM:       in.GlobalMultiplierPPM,
		UnlimitedApplied:          unlimitedApplied == 1,
		UnlimitedAgents:           agents,
		FreeAccessApplied:         freeApplied == 1,
		Offline:                   true,
		OfflineAdmittedAt:         offlineAdmittedAt,
		OfflineClass:              in.OfflineClass,
		offlineClockSkew:          clockSkew,
		Status:                    "active",
		CreatedAt:                 createdAt,
	}, RoutedLateAdmitOutcomeAdmitted, alertEnqueued, nil
}

// unlimitedCoversAtTx reports whether the account's Unlimited Plan period
// active at t covers the model, and the period's agent count.
func (s *Store) unlimitedCoversAtTx(ctx context.Context, q allowanceDB, accountID, model, normalizedModel string, t time.Time) (bool, int, error) {
	cur, active, _, err := currentUnlimitedPeriodTx(ctx, q, accountID, t.UTC().UnixMilli())
	if err != nil || !active {
		return false, 0, err
	}
	periodModel := strings.TrimSpace(cur.model)
	if periodModel == "" {
		periodModel = unlimitedCoveredModel(s.unlimitedPlanConfig())
	}
	if !IsUnlimitedCoveredModelFor(periodModel, model, normalizedModel) {
		return false, 0, nil
	}
	return true, cur.agents, nil
}

// routedHoldUsageAt is when a closed Unlimited hold's usage is counted: the
// hold's insert time, or for an offline hold the time the gateway served it
// when that lies in the trusted window around the insert (as late admit
// judged it).
func routedHoldUsageAt(hold RoutedHold, fallback time.Time) time.Time {
	createdAt, err := time.Parse(time.RFC3339Nano, hold.CreatedAt)
	if err != nil {
		return fallback
	}
	if !hold.Offline || hold.OfflineAdmittedAt == "" {
		return createdAt
	}
	servedAt, err := time.Parse(time.RFC3339Nano, hold.OfflineAdmittedAt)
	if err != nil || servedAt.Before(createdAt.Add(-routedLateAdmitClockPast)) || servedAt.After(createdAt.Add(routedLateAdmitClockFuture)) {
		return createdAt
	}
	return servedAt
}
