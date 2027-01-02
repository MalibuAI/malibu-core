package billing

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/config"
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
	bal, err := prepaidBalance(ctx, conn, in.AccountID)
	if err != nil {
		return RoutedHold{}, RoutedLateAdmitOutcomeError, false, err
	}
	if bal.StripeBlocked() {
		return notEligible()
	}
	unlimitedApplied, freeApplied, passApplied := 0, 0, 0
	var freeAccessTier, passTier string
	var agents int
	switch in.OfflineClass {
	case RoutedOfflineClassUnlimited:
		if s.IsFreeAccessModel(in.Model) {
			return notEligible()
		}
		covered, a, err := s.unlimitedCoversAtTx(ctx, conn, in.AccountID, in.Model, in.NormalizedModel, servedAt)
		if err != nil {
			return RoutedHold{}, RoutedLateAdmitOutcomeError, false, err
		}
		if !covered {
			return notEligible()
		}
		unlimitedApplied, agents = 1, a
	case RoutedOfflineClassPass:
		if s.IsFreeAccessModel(in.Model) {
			return notEligible()
		}
		tier, covered, err := s.passCoversAtTx(ctx, conn, in.AccountID, in.Model, in.NormalizedModel, servedAt)
		if err != nil {
			return RoutedHold{}, RoutedLateAdmitOutcomeError, false, err
		}
		if !covered {
			return notEligible()
		}
		passApplied, passTier = 1, tier
	case RoutedOfflineClassFreeAccess:
		cfg := s.freeAccessConfig()
		modelCfg, modelOK := cfg.LookupModel(in.Model)
		if !cfg.Enabled || !modelOK {
			return notEligible()
		}
		multiMode := len(cfg.Models) > 0
		// The daily counts follow the day the request was served; the
		// hold's day is that day too, so a no-token close gives back the
		// same day's request. The counts never pass the daily limits: once
		// any limit is reached the request (already served, free) is not
		// recorded and the gateway seals it uncharged, so gateways admitting
		// offline from their own snapshots can never push the day's usage
		// past a limit.
		day = freeAccessDay(servedAt)
		if !multiMode {
			entitled, err := freeAccessEntitledTx(ctx, conn, in.AccountID, servedAt)
			if err != nil {
				return RoutedHold{}, RoutedLateAdmitOutcomeError, false, err
			}
			if !entitled {
				return notEligible()
			}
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
		} else {
			tiers := cfg.EffectiveTiers()
			// test_drive is never offline-eligible: pass accountVerified=false
			// and reject explicitly as defense in depth.
			tier, entitled, err := resolveFreeAccessTierTx(ctx, conn, tiers, in.AccountID, bal.PaidCredits, false, servedAt)
			if err != nil {
				return RoutedHold{}, RoutedLateAdmitOutcomeError, false, err
			}
			if !entitled || tier == config.FreeAccessTierTestDrive {
				return notEligible()
			}
			if minRank := config.FreeAccessTierRank(modelCfg.MinTier); minRank == 0 || config.FreeAccessTierRank(tier) < minRank {
				return notEligible()
			}
			tierCfg, ok := tiers.TierConfig(tier)
			if !ok {
				return notEligible()
			}
			used, err := freeAccessCountTx(ctx, conn, day, in.AccountID)
			if err != nil {
				return RoutedHold{}, RoutedLateAdmitOutcomeError, false, err
			}
			tierUsed, err := freeAccessCountTx(ctx, conn, day, freeAccessTierKey(tier))
			if err != nil {
				return RoutedHold{}, RoutedLateAdmitOutcomeError, false, err
			}
			modelUsed, err := freeAccessCountTx(ctx, conn, day, freeAccessModelKey(modelCfg.Model))
			if err != nil {
				return RoutedHold{}, RoutedLateAdmitOutcomeError, false, err
			}
			global, err := freeAccessCountTx(ctx, conn, day, freeAccessGlobalAccount)
			if err != nil {
				return RoutedHold{}, RoutedLateAdmitOutcomeError, false, err
			}
			if used >= tierCfg.PerAccountDailyRequests ||
				tierUsed >= tierCfg.GlobalDailyRequests ||
				modelUsed >= modelCfg.GlobalDailyRequests ||
				global >= cfg.EffectiveGlobalDailyRequests() {
				return notEligible()
			}
			freeAccessTier = tier
		}
		if err := freeAccessAddTx(ctx, conn, day, in.AccountID, 1); err != nil {
			return RoutedHold{}, RoutedLateAdmitOutcomeError, false, err
		}
		if err := freeAccessAddTx(ctx, conn, day, freeAccessGlobalAccount, 1); err != nil {
			return RoutedHold{}, RoutedLateAdmitOutcomeError, false, err
		}
		if err := freeAccessAddTx(ctx, conn, day, freeAccessModelKey(modelCfg.Model), 1); err != nil {
			return RoutedHold{}, RoutedLateAdmitOutcomeError, false, err
		}
		if multiMode {
			if err := freeAccessAddTx(ctx, conn, day, freeAccessTierKey(freeAccessTier), 1); err != nil {
				return RoutedHold{}, RoutedLateAdmitOutcomeError, false, err
			}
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
	if passApplied == 1 {
		if err := recordBillingCompatFloorExec(ctx, conn, billingCompatContractPassPlan); err != nil {
			return RoutedHold{}, RoutedLateAdmitOutcomeError, false, fmt.Errorf("routed billing: pass compat floor: %w", err)
		}
	}
	cacheRate := effectiveRoutedCacheRate(in.PromptRatePerMtok, in.PromptCacheHitRatePerMtok)
	createdAt := in.Now.UTC().Format(time.RFC3339Nano)
	if _, err := conn.ExecContext(ctx, `
INSERT INTO routed_holds (
    hold_id, account_id, request_id, model, normalized_model, funding, day,
    max_prompt_tokens, max_output_tokens, bound_credits, promo_bound_credits, stripe_funded,
    prompt_rate_per_mtok, prompt_cache_hit_rate_per_mtok, completion_rate_per_mtok, global_multiplier_ppm,
    wholesale_applied, unlimited_applied, unlimited_provisional_units, pass_applied, pass_tier, free_access_applied, free_access_tier, free_access_model_counted,
    offline, offline_admitted_at, status, created_at
) VALUES (?, ?, ?, ?, ?, 'prepaid', ?, ?, ?, 0, 0, 0, ?, ?, ?, ?, 0, ?, 0, ?, ?, ?, ?, ?, 1, ?, 'active', ?)`,
		in.HoldID, in.AccountID, in.RequestID, in.Model, in.NormalizedModel, day,
		in.MaxPromptTokens, in.MaxOutputTokens,
		in.PromptRatePerMtok, cacheRate, in.CompletionRateMtok, in.GlobalMultiplierPPM,
		unlimitedApplied, passApplied, passTier, freeApplied, freeAccessTier, freeApplied,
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
		PassApplied:               passApplied == 1,
		PassTier:                  passTier,
		FreeAccessApplied:         freeApplied == 1,
		FreeAccessTier:            freeAccessTier,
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
