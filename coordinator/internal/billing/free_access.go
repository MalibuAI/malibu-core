package billing

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/config"
)

// Free access (free_access.*): one routed model id served at no charge to
// accounts holding an active paid subscription, i.e. a current Malibu Plans
// tier (any of starter, builder, pro, max) or a current Unlimited Plan period.
//
// A free admit is a zero-bound prepaid hold (like an Unlimited Plan hold): it
// reserves nothing, and CloseRoutedHold settles it at 0 credits with no seller
// attribution. Each admit takes one request from the account's daily count
// and from the global daily count (UTC day); a close that served no tokens
// gives it back, so failed attempts (the free upstream busy or gone) never use
// up the allowance.
var (
	// ErrFreeAccessUnavailable: free access is off, or the model is not the
	// configured free model.
	ErrFreeAccessUnavailable = errors.New("free access: unavailable")
	// ErrFreeAccessNotEntitled: the account has no active paid subscription.
	ErrFreeAccessNotEntitled = errors.New("free access: no active paid subscription")
	// ErrFreeAccessAccountLimit: the account used its daily free requests.
	ErrFreeAccessAccountLimit = errors.New("free access: account daily limit reached")
	// ErrFreeAccessGlobalLimit: the global daily free cap is used up.
	ErrFreeAccessGlobalLimit = errors.New("free access: global daily limit reached")
)

// freeAccessGlobalAccount is the free_access_usage row holding the global
// daily count; it can never be an account id (account ids are never empty
// and never start with '*').
const freeAccessGlobalAccount = "*"

const freeAccessUsageSchema = `
CREATE TABLE IF NOT EXISTS free_access_usage (
    day TEXT NOT NULL,
    account_id TEXT NOT NULL,
    requests INTEGER NOT NULL DEFAULT 0 CHECK(requests >= 0),
    PRIMARY KEY (day, account_id)
)`

// SetFreeAccessConfig installs free_access config at boot and on each config
// reload, so the perk can be turned off without a restart.
func (s *Store) SetFreeAccessConfig(cfg config.FreeAccessConfig) {
	c := cfg
	s.freeAccessCfg.Store(&c)
}

func (s *Store) freeAccessConfig() config.FreeAccessConfig {
	if p := s.freeAccessCfg.Load(); p != nil {
		return *p
	}
	return config.DefaultFreeAccessConfig()
}

// IsFreeAccessModel reports whether model is exactly the configured free
// access model id (one leading "malibu/" allowed, case-insensitive).
func (s *Store) IsFreeAccessModel(model string) bool {
	return isFreeAccessModelFor(s.freeAccessConfig(), model)
}

func isFreeAccessModelFor(cfg config.FreeAccessConfig, model string) bool {
	want := strings.ToLower(strings.TrimSpace(cfg.Model))
	got := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(model)), "malibu/")
	return want != "" && got == want
}

func (s *Store) ensureFreeAccessTables(ctx context.Context) error {
	if _, err := s.db.ExecContext(ctx, freeAccessUsageSchema); err != nil {
		return fmt.Errorf("free access: ensure free_access_usage: %w", err)
	}
	return nil
}

// freeAccessDay is the UTC day a free admit counts against. It is always the
// coordinator's own clock, never the gateway's day field.
func freeAccessDay(now time.Time) string {
	return now.UTC().Format("2006-01-02")
}

// freeAccessEntitledTx reports whether accountID holds an active paid
// subscription at now: a current Malibu Plans tier or Unlimited Plan period.
func freeAccessEntitledTx(ctx context.Context, q allowanceDB, accountID string, now time.Time) (bool, error) {
	if _, active, err := getActivePlan(ctx, q, accountID, now); err != nil {
		return false, err
	} else if active {
		return true, nil
	}
	_, active, _, err := currentUnlimitedPeriodTx(ctx, q, accountID, now.UTC().UnixMilli())
	if err != nil {
		return false, err
	}
	return active, nil
}

func freeAccessCountTx(ctx context.Context, q allowanceDB, day, accountID string) (int64, error) {
	var n int64
	err := q.QueryRowContext(ctx, `SELECT requests FROM free_access_usage WHERE day = ? AND account_id = ?`, day, accountID).Scan(&n)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("free access: usage lookup: %w", err)
	}
	return n, nil
}

func freeAccessAddTx(ctx context.Context, conn *sql.Conn, day, accountID string, delta int64) error {
	if delta >= 0 {
		_, err := conn.ExecContext(ctx, `
INSERT INTO free_access_usage (day, account_id, requests) VALUES (?, ?, ?)
ON CONFLICT(day, account_id) DO UPDATE SET requests = requests + excluded.requests`, day, accountID, delta)
		if err != nil {
			return fmt.Errorf("free access: usage add: %w", err)
		}
		return nil
	}
	if _, err := conn.ExecContext(ctx, `
UPDATE free_access_usage SET requests = MAX(requests + ?, 0) WHERE day = ? AND account_id = ?`, delta, day, accountID); err != nil {
		return fmt.Errorf("free access: usage release: %w", err)
	}
	return nil
}

// freeAccessReleaseTx gives back the daily slot of a free hold that served no
// tokens. Runs inside CloseRoutedHold's transaction, once per hold (a hold
// closes once).
func freeAccessReleaseTx(ctx context.Context, conn *sql.Conn, hold RoutedHold) error {
	if err := freeAccessAddTx(ctx, conn, hold.Day, hold.AccountID, -1); err != nil {
		return err
	}
	return freeAccessAddTx(ctx, conn, hold.Day, freeAccessGlobalAccount, -1)
}

// FreeAccessUsage reports the free requests counted for day (UTC,
// YYYY-MM-DD) for accountID and in total.
func (s *Store) FreeAccessUsage(ctx context.Context, day, accountID string) (account, global int64, err error) {
	if account, err = freeAccessCountTx(ctx, s.db, day, accountID); err != nil {
		return 0, 0, err
	}
	global, err = freeAccessCountTx(ctx, s.db, day, freeAccessGlobalAccount)
	return account, global, err
}

// admitFreeAccessHold admits a free access request: a zero-bound prepaid
// hold, after the entitlement and daily-limit checks, in one BEGIN IMMEDIATE
// transaction. It never reads or reserves balance; an account whose prepaid
// balance is blocked by an open dispute or clawback is still refused.
func (s *Store) admitFreeAccessHold(ctx context.Context, in RoutedHoldAdmission) (RoutedHold, error) {
	cfg := s.freeAccessConfig()
	if !cfg.Enabled || !isFreeAccessModelFor(cfg, in.Model) {
		return RoutedHold{}, ErrFreeAccessUnavailable
	}
	if in.VideoPricingMode != "" || in.VideoMaxUnits != 0 || in.VideoUnitRate != 0 || in.VideoRateCardSHA256 != "" {
		return RoutedHold{}, fmt.Errorf("%w: video input is not permitted on the free model", ErrRoutedInvalid)
	}
	if in.Funding != RoutedFundingAuto && in.Funding != RoutedFundingPrepaid {
		return RoutedHold{}, fmt.Errorf("%w: free model admits only auto or prepaid funding", ErrRoutedInvalid)
	}
	if in.MaxPromptTokens < 0 || in.MaxOutputTokens <= 0 {
		return RoutedHold{}, fmt.Errorf("%w: token bounds must be positive", ErrRoutedInvalid)
	}
	day := freeAccessDay(in.Now)
	customHoldID := strings.TrimSpace(in.HoldID)
	holdID := customHoldID
	if customHoldID != "" {
		if !isValidRoutedHoldID(customHoldID) {
			return RoutedHold{}, fmt.Errorf("%w: invalid hold_id", ErrRoutedInvalid)
		}
	} else {
		var err error
		if holdID, err = newRoutedHoldID(); err != nil {
			return RoutedHold{}, fmt.Errorf("routed billing: generate hold id: %w", err)
		}
	}
	var out RoutedHold
	var alertEnqueued bool
	err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		if _, found, err := scanRoutedHoldByRequestID(ctx, conn, in.RequestID); err != nil {
			return err
		} else if found {
			return fmt.Errorf("%w: request_id already admitted", ErrRoutedHoldConflict)
		}
		if customHoldID != "" {
			if _, found, err := scanRoutedHoldByID(ctx, conn, customHoldID); err != nil {
				return err
			} else if found {
				return fmt.Errorf("%w: hold_id already admitted", ErrRoutedHoldConflict)
			}
		}
		var mediaTaken int
		if err := conn.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM media_holds WHERE request_id = ?)`, in.RequestID).Scan(&mediaTaken); err != nil {
			return fmt.Errorf("routed billing: request_id lookup: %w", err)
		}
		if mediaTaken == 1 {
			return fmt.Errorf("%w: request_id belongs to a media job", ErrRoutedHoldConflict)
		}
		entitled, err := freeAccessEntitledTx(ctx, conn, in.AccountID, in.Now)
		if err != nil {
			return err
		}
		if !entitled {
			return ErrFreeAccessNotEntitled
		}
		bal, err := prepaidBalance(ctx, conn, in.AccountID)
		if err != nil {
			return err
		}
		if bal.StripeBlocked() {
			return ErrRoutedInsufficientPrepaid
		}
		used, err := freeAccessCountTx(ctx, conn, day, in.AccountID)
		if err != nil {
			return err
		}
		if used >= cfg.PerAccountDailyRequests {
			return ErrFreeAccessAccountLimit
		}
		global, err := freeAccessCountTx(ctx, conn, day, freeAccessGlobalAccount)
		if err != nil {
			return err
		}
		if global >= cfg.GlobalDailyRequests {
			s.logFreeAccessCapOnce(day, global)
			return ErrFreeAccessGlobalLimit
		}
		// Key checks (revoked key, allowed models) as on every admit; a zero
		// bound never draws on a key budget.
		ka, err := s.storePrepareKeyAdmissionTx(ctx, conn, in.AccountID, in.RequestID, in.KeyID, in.Model, in.Now)
		if err != nil {
			return err
		}
		if err := freeAccessAddTx(ctx, conn, day, in.AccountID, 1); err != nil {
			return err
		}
		if err := freeAccessAddTx(ctx, conn, day, freeAccessGlobalAccount, 1); err != nil {
			return err
		}
		if err := recordBillingCompatFloorExec(ctx, conn, billingCompatContractRoutedBilling); err != nil {
			return fmt.Errorf("routed billing: compat floor: %w", err)
		}
		createdAt := in.Now.UTC().Format(time.RFC3339Nano)
		cacheRate := effectiveRoutedCacheRate(in.PromptRatePerMtok, in.PromptCacheHitRatePerMtok)
		if _, err := conn.ExecContext(ctx, `
INSERT INTO routed_holds (
    hold_id, account_id, request_id, model, normalized_model, funding, day,
    max_prompt_tokens, max_output_tokens, bound_credits, promo_bound_credits, stripe_funded,
    prompt_rate_per_mtok, prompt_cache_hit_rate_per_mtok, completion_rate_per_mtok, global_multiplier_ppm,
    wholesale_applied, unlimited_applied, unlimited_provisional_units, free_access_applied,
    status, created_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, 0, 0, 0, ?, ?, ?, ?, 0, 0, 0, 1, 'active', ?)`,
			holdID, in.AccountID, in.RequestID, in.Model, in.NormalizedModel, RoutedFundingPrepaid, day,
			in.MaxPromptTokens, in.MaxOutputTokens,
			in.PromptRatePerMtok, cacheRate, in.CompletionRateMtok, in.GlobalMultiplierPPM,
			createdAt); err != nil {
			return fmt.Errorf("routed billing: insert free hold: %w", err)
		}
		if err := finishKeyAdmissionTx(ctx, conn, &ka, in.Now); err != nil {
			return err
		}
		alertEnqueued = ka.alertEnqueued
		out = RoutedHold{
			HoldID:                    holdID,
			AccountID:                 in.AccountID,
			RequestID:                 in.RequestID,
			Model:                     in.Model,
			NormalizedModel:           in.NormalizedModel,
			Funding:                   RoutedFundingPrepaid,
			Day:                       day,
			MaxPromptTokens:           in.MaxPromptTokens,
			MaxOutputTokens:           in.MaxOutputTokens,
			BoundCredits:              0,
			PromptRatePerMtok:         in.PromptRatePerMtok,
			PromptCacheHitRatePerMtok: cacheRate,
			CompletionRateMtok:        in.CompletionRateMtok,
			GlobalMultiplierPPM:       in.GlobalMultiplierPPM,
			FreeAccessApplied:         true,
			KeyRemainingCredits:       ka.remainingAfter(),
			Status:                    "active",
			CreatedAt:                 createdAt,
		}
		// Offline snapshot (SPEC-005 §2.1d item 6): the daily free requests
		// left after this one, for the account and globally.
		if s.routedLateAdmitEnabled.Load() {
			acctLeft := cfg.PerAccountDailyRequests - (used + 1)
			globalLeft := cfg.GlobalDailyRequests - (global + 1)
			if acctLeft > 0 && globalLeft > 0 {
				out.OfflineEligible = true
				out.FreeAccessRemainingRequests = acctLeft
				out.FreeAccessGlobalRemaining = globalLeft
			}
		}
		return nil
	})
	if err == nil && alertEnqueued {
		s.notifyKeySpendAlert()
	}
	return out, err
}

// logFreeAccessCapOnce logs, once per UTC day, that the global free cap is
// used up, so operators see exhaustion without querying free_access_usage.
func (s *Store) logFreeAccessCapOnce(day string, used int64) {
	prev := s.freeAccessCapLoggedDay.Load()
	if prev != nil && *prev == day {
		return
	}
	d := day
	if s.freeAccessCapLoggedDay.CompareAndSwap(prev, &d) {
		slog.Warn("free access global daily cap reached", "day", day, "requests", used)
	}
}
