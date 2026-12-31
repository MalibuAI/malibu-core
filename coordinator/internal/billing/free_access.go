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

// freeAccessGlobalAccount is the free_access_usage row holding the overall
// global daily count; tier and model counts use "*t:<tier>" and "*m:<model>".
// Account ids are never empty and never start with '*'.
const (
	freeAccessGlobalAccount = "*"
	freeAccessTierPrefix    = "*t:"
	freeAccessModelPrefix   = "*m:"
)

func freeAccessTierKey(tier string) string {
	return freeAccessTierPrefix + strings.ToLower(strings.TrimSpace(tier))
}

func canonicalFreeModel(model string) string {
	return strings.TrimPrefix(strings.ToLower(strings.TrimSpace(model)), "malibu/")
}

func freeAccessModelKey(model string) string {
	return freeAccessModelPrefix + canonicalFreeModel(model)
}

const freeAccessUsageSchema = `
CREATE TABLE IF NOT EXISTS free_access_usage (
    day TEXT NOT NULL,
    account_id TEXT NOT NULL,
    requests INTEGER NOT NULL DEFAULT 0 CHECK(requests >= 0),
    PRIMARY KEY (day, account_id)
)`

// SetFreeAccessConfig installs free_access config at boot and on each config
// reload, so models or the whole perk can be changed without a restart.
func (s *Store) SetFreeAccessConfig(cfg config.FreeAccessConfig) {
	c := cfg
	if len(cfg.Models) > 0 {
		c.Models = append([]config.FreeAccessModelConfig(nil), cfg.Models...)
	}
	s.freeAccessCfg.Store(&c)
}

func (s *Store) freeAccessConfig() config.FreeAccessConfig {
	if p := s.freeAccessCfg.Load(); p != nil {
		return *p
	}
	return config.DefaultFreeAccessConfig()
}

// IsFreeAccessModel reports whether model is any configured free access model
// id (one leading "malibu/" allowed, case-insensitive).
func (s *Store) IsFreeAccessModel(model string) bool {
	return isFreeAccessModelFor(s.freeAccessConfig(), model)
}

// LookupFreeAccessModel returns the configured free access entry for model
// (one leading "malibu/" allowed, case-insensitive).
func (s *Store) LookupFreeAccessModel(model string) (config.FreeAccessModelConfig, bool) {
	return s.freeAccessConfig().LookupModel(model)
}

// ValidateFreeAccessRateCard verifies every effective free access model
// resolves via RateKeyForWithOverlay on the effective rate card to a positive,
// non-default row (matching routed admission). When paid_model is set, it must
// itself resolve so typos are caught.
func ValidateFreeAccessRateCard(cfg config.FreeAccessConfig, rewards config.RewardsConfig, routed config.RoutedRateCard, overlay map[string]string) error {
	if !cfg.Enabled {
		return nil
	}
	eff := EffectiveRewardsConfig(rewards, routed)
	valid := func(k string, e config.RateCardEntry) bool {
		return k != "" && k != "default" && e.PromptCreditsPerMtok > 0 && e.CompletionCreditsPerMtok > 0
	}
	for _, m := range cfg.EffectiveModels() {
		if paid := strings.TrimSpace(m.PaidModel); paid != "" {
			if k, e := RateKeyForWithOverlay(eff.RateCard, paid, overlay); valid(k, e) {
				continue
			}
			return fmt.Errorf("free_access model %q paid_model %q has no positive non-default rate-card row", m.Model, m.PaidModel)
		}
		if k, e := RateKeyForWithOverlay(eff.RateCard, m.Model, overlay); valid(k, e) {
			continue
		}
		lower := strings.ToLower(strings.TrimSpace(m.Model))
		if rest, ok := strings.CutPrefix(lower, "malibu/"); ok && !strings.HasPrefix(rest, "pool/") {
			lower = rest
		}
		if base, isFree := strings.CutSuffix(lower, "-free"); isFree && base != "" {
			if k, e := RateKeyForWithOverlay(eff.RateCard, base, overlay); valid(k, e) {
				continue
			}
		}
		return fmt.Errorf("free_access model %q has no positive non-default rate-card row", m.Model)
	}
	return nil
}

func isFreeAccessModelFor(cfg config.FreeAccessConfig, model string) bool {
	_, ok := cfg.LookupModel(model)
	return ok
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
	if _, active, _, err := currentUnlimitedPeriodTx(ctx, q, accountID, now.UTC().UnixMilli()); err != nil {
		return false, err
	} else if active {
		return true, nil
	}
	return HasActivePassPeriodTx(ctx, q, accountID, now.UTC().UnixMilli())
}

// resolveFreeAccessTierTx returns the account's highest entitled tier in
// multi-model mode:
//  1. pro_plus: active Pro or Max Plan, or active Unlimited Plan
//  2. entry_paid: active Starter or Builder Plan, or paid_credits >= threshold
//  3. test_drive: accountVerified == true
func resolveFreeAccessTierTx(ctx context.Context, q allowanceDB, tiers config.FreeAccessTiersConfig, accountID string, paidCredits int64, accountVerified bool, now time.Time) (string, bool, error) {
	hasEntryPaid := false
	if plan, active, err := getActivePlan(ctx, q, accountID, now); err != nil {
		return "", false, err
	} else if active {
		switch strings.ToLower(strings.TrimSpace(plan.Tier)) {
		case "pro", "max":
			return config.FreeAccessTierProPlus, true, nil
		default:
			// starter, builder, and any other active paid plan tier grant at
			// least entry_paid (never silently downgrade a paying subscriber).
			hasEntryPaid = true
		}
	}
	if _, active, _, err := currentUnlimitedPeriodTx(ctx, q, accountID, now.UTC().UnixMilli()); err != nil {
		return "", false, err
	} else if active {
		return config.FreeAccessTierProPlus, true, nil
	}
	if hasEntryPaid {
		return config.FreeAccessTierEntryPaid, true, nil
	}
	if activePass, err := HasActivePassPeriodTx(ctx, q, accountID, now.UTC().UnixMilli()); err != nil {
		return "", false, err
	} else if activePass {
		return config.FreeAccessTierEntryPaid, true, nil
	}
	if paidCredits >= tiers.EntryPaidMinDepositCredits {
		return config.FreeAccessTierEntryPaid, true, nil
	}
	if accountVerified {
		return config.FreeAccessTierTestDrive, true, nil
	}
	return "", false, nil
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
// closes once). Release always reads the hold's persisted FreeAccessTier and
// freeAccessModelCounted flags (set by the only two free_access_applied=1
// insert paths: admitFreeAccessHold and lateAdmitZeroBoundTx), never the live
// config, so SIGHUP mode switches (legacy <-> multi-model) and pre-deploy
// legacy holds (free_access_model_counted=0) stay exact and never drift.
func freeAccessReleaseTx(ctx context.Context, conn *sql.Conn, hold RoutedHold) error {
	if err := freeAccessAddTx(ctx, conn, hold.Day, hold.AccountID, -1); err != nil {
		return err
	}
	if err := freeAccessAddTx(ctx, conn, hold.Day, freeAccessGlobalAccount, -1); err != nil {
		return err
	}
	if hold.freeAccessModelCounted {
		if err := freeAccessAddTx(ctx, conn, hold.Day, freeAccessModelKey(hold.Model), -1); err != nil {
			return err
		}
	}
	if hold.FreeAccessTier != "" {
		if err := freeAccessAddTx(ctx, conn, hold.Day, freeAccessTierKey(hold.FreeAccessTier), -1); err != nil {
			return err
		}
	}
	return nil
}

// FreeAccessAccountSummary reports an account's current free-access tier and
// daily UTC request usage. It mirrors admitFreeAccessHold's entitlement,
// dispute/clawback block, and legacy vs multi-model rules.
type FreeAccessAccountSummary struct {
	Enabled        bool   `json:"enabled"`
	Tier           string `json:"tier"`
	Entitled       bool   `json:"entitled"`
	DailyLimit     int64  `json:"daily_limit"`
	UsedToday      int64  `json:"used_today"`
	RemainingToday int64  `json:"remaining_today"`
	ResetsAtUTC    string `json:"resets_at_utc"`
}

// GetFreeAccessAccountSummary returns the account's free-access entitlement
// and UTC-day usage without mutating state.
func (s *Store) GetFreeAccessAccountSummary(ctx context.Context, accountID string, accountVerified bool, now time.Time) (FreeAccessAccountSummary, error) {
	accountID = strings.TrimSpace(accountID)
	if accountID == "" {
		return FreeAccessAccountSummary{}, ErrPlanInvalidInput
	}
	if strings.HasPrefix(accountID, "*") {
		return FreeAccessAccountSummary{}, fmt.Errorf("%w: invalid account_id", ErrRoutedInvalid)
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	utcNow := now.UTC()
	nextUTCMidnight := time.Date(utcNow.Year(), utcNow.Month(), utcNow.Day()+1, 0, 0, 0, 0, time.UTC).Format("2006-01-02T00:00:00Z")

	cfg := s.freeAccessConfig()
	if !cfg.Enabled {
		return FreeAccessAccountSummary{
			Enabled:     false,
			Tier:        "none",
			Entitled:    false,
			ResetsAtUTC: nextUTCMidnight,
		}, nil
	}

	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return FreeAccessAccountSummary{}, fmt.Errorf("free access: begin summary tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	day := freeAccessDay(utcNow)
	used, err := freeAccessCountTx(ctx, tx, day, accountID)
	if err != nil {
		return FreeAccessAccountSummary{}, err
	}
	bal, err := prepaidBalance(ctx, tx, accountID)
	if err != nil {
		return FreeAccessAccountSummary{}, err
	}
	summary := FreeAccessAccountSummary{
		Enabled:     true,
		Tier:        "none",
		Entitled:    false,
		UsedToday:   used,
		ResetsAtUTC: nextUTCMidnight,
	}

	var (
		tier       string
		dailyLimit int64
	)
	if len(cfg.Models) == 0 {
		entitled, err := freeAccessEntitledTx(ctx, tx, accountID, utcNow)
		if err != nil {
			return FreeAccessAccountSummary{}, err
		}
		if !entitled || bal.StripeBlocked() {
			return summary, nil
		}
		tier = config.FreeAccessTierEntryPaid
		dailyLimit = cfg.PerAccountDailyRequests
	} else {
		tiers := cfg.EffectiveTiers()
		resolvedTier, entitled, err := resolveFreeAccessTierTx(ctx, tx, tiers, accountID, bal.PaidCredits, accountVerified, utcNow)
		if err != nil {
			return FreeAccessAccountSummary{}, err
		}
		if !entitled || bal.StripeBlocked() {
			return summary, nil
		}
		tierCfg, ok := tiers.TierConfig(resolvedTier)
		if !ok {
			return summary, nil
		}
		tier = resolvedTier
		dailyLimit = tierCfg.PerAccountDailyRequests
	}

	remaining := dailyLimit - used
	if remaining < 0 {
		remaining = 0
	}
	summary.Tier = tier
	summary.Entitled = true
	summary.DailyLimit = dailyLimit
	summary.RemainingToday = remaining
	return summary, nil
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
// transaction. It never reads or reserves balance for charging; an account
// whose prepaid balance is blocked by an open dispute or clawback is still
// refused.
func (s *Store) admitFreeAccessHold(ctx context.Context, in RoutedHoldAdmission) (RoutedHold, error) {
	cfg := s.freeAccessConfig()
	modelCfg, modelOK := cfg.LookupModel(in.Model)
	if !cfg.Enabled || !modelOK {
		return RoutedHold{}, ErrFreeAccessUnavailable
	}
	multiMode := len(cfg.Models) > 0
	if strings.HasPrefix(in.AccountID, "*") {
		return RoutedHold{}, fmt.Errorf("%w: invalid account_id", ErrRoutedInvalid)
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
		if blocked, bErr := resellerUnattributedBlockedTx(ctx, conn, in.AccountID); bErr != nil {
			return bErr
		} else if blocked {
			return ErrChildKeyForbidden
		}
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
		bal, err := prepaidBalance(ctx, conn, in.AccountID)
		if err != nil {
			return err
		}

		var (
			acctTier       string
			used           int64
			tierUsed       int64
			modelUsed      int64
			global         int64
			acctCap        int64
			tierGlobalCap  int64
			modelGlobalCap int64
		)
		if !multiMode {
			entitled, err := freeAccessEntitledTx(ctx, conn, in.AccountID, in.Now)
			if err != nil {
				return err
			}
			if !entitled {
				return ErrFreeAccessNotEntitled
			}
			if bal.StripeBlocked() {
				return ErrRoutedInsufficientPrepaid
			}
			used, err = freeAccessCountTx(ctx, conn, day, in.AccountID)
			if err != nil {
				return err
			}
			if used >= cfg.PerAccountDailyRequests {
				return ErrFreeAccessAccountLimit
			}
			global, err = freeAccessCountTx(ctx, conn, day, freeAccessGlobalAccount)
			if err != nil {
				return err
			}
			if global >= cfg.GlobalDailyRequests {
				s.logFreeAccessCapOnce(day, freeAccessGlobalAccount, global)
				return ErrFreeAccessGlobalLimit
			}
			acctCap = cfg.PerAccountDailyRequests
		} else {
			tiers := cfg.EffectiveTiers()
			tier, entitled, err := resolveFreeAccessTierTx(ctx, conn, tiers, in.AccountID, bal.PaidCredits, in.AccountVerified, in.Now)
			if err != nil {
				return err
			}
			if !entitled {
				return ErrFreeAccessNotEntitled
			}
			if bal.StripeBlocked() {
				return ErrRoutedInsufficientPrepaid
			}
			if minRank := config.FreeAccessTierRank(modelCfg.MinTier); minRank == 0 || config.FreeAccessTierRank(tier) < minRank {
				return ErrFreeAccessNotEntitled
			}
			tierCfg, ok := tiers.TierConfig(tier)
			if !ok {
				return ErrFreeAccessNotEntitled
			}
			acctTier = tier
			acctCap = tierCfg.PerAccountDailyRequests
			tierGlobalCap = tierCfg.GlobalDailyRequests
			modelGlobalCap = modelCfg.GlobalDailyRequests

			used, err = freeAccessCountTx(ctx, conn, day, in.AccountID)
			if err != nil {
				return err
			}
			if used >= acctCap {
				return ErrFreeAccessAccountLimit
			}
			tierUsed, err = freeAccessCountTx(ctx, conn, day, freeAccessTierKey(acctTier))
			if err != nil {
				return err
			}
			if tierUsed >= tierGlobalCap {
				s.logFreeAccessCapOnce(day, freeAccessTierKey(acctTier), tierUsed)
				return ErrFreeAccessGlobalLimit
			}
			modelUsed, err = freeAccessCountTx(ctx, conn, day, freeAccessModelKey(modelCfg.Model))
			if err != nil {
				return err
			}
			if modelUsed >= modelGlobalCap {
				s.logFreeAccessCapOnce(day, freeAccessModelKey(modelCfg.Model), modelUsed)
				return ErrFreeAccessGlobalLimit
			}
			global, err = freeAccessCountTx(ctx, conn, day, freeAccessGlobalAccount)
			if err != nil {
				return err
			}
			if global >= cfg.EffectiveGlobalDailyRequests() {
				s.logFreeAccessCapOnce(day, freeAccessGlobalAccount, global)
				return ErrFreeAccessGlobalLimit
			}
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
		if err := freeAccessAddTx(ctx, conn, day, freeAccessModelKey(modelCfg.Model), 1); err != nil {
			return err
		}
		if multiMode {
			if err := freeAccessAddTx(ctx, conn, day, freeAccessTierKey(acctTier), 1); err != nil {
				return err
			}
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
    wholesale_applied, unlimited_applied, unlimited_provisional_units, free_access_applied, free_access_tier, free_access_model_counted,
    status, created_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, 0, 0, 0, ?, ?, ?, ?, 0, 0, 0, 1, ?, 1, 'active', ?)`,
			holdID, in.AccountID, in.RequestID, in.Model, in.NormalizedModel, RoutedFundingPrepaid, day,
			in.MaxPromptTokens, in.MaxOutputTokens,
			in.PromptRatePerMtok, cacheRate, in.CompletionRateMtok, in.GlobalMultiplierPPM,
			acctTier, createdAt); err != nil {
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
			FreeAccessTier:            acctTier,
			KeyRemainingCredits:       ka.remainingAfter(),
			Status:                    "active",
			CreatedAt:                 createdAt,
		}
		// Offline snapshot (SPEC-005 §2.1d item 6): legacy single-model mode
		// only. Multi-model mode keeps OfflineEligible false until gateway
		// offline admit tracks per-model and per-tier budgets separately, and
		// test_drive is never offline-eligible.
		if !multiMode && s.routedLateAdmitEnabled.Load() {
			acctLeft := acctCap - (used + 1)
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

// logFreeAccessCapOnce logs, once per UTC day and scope ("*", "*t:<tier>",
// "*m:<model>"), that a free cap is used up, so operators see which limit
// tripped without querying free_access_usage.
func (s *Store) logFreeAccessCapOnce(day, scope string, used int64) {
	token := "|" + scope + "|"
	for {
		prev := s.freeAccessCapLoggedDay.Load()
		cur := ""
		if prev != nil {
			cur = *prev
		}
		if strings.HasPrefix(cur, day+"|") {
			if strings.Contains(cur, token) || len(cur) > 2048 {
				return
			}
			next := cur + scope + "|"
			if s.freeAccessCapLoggedDay.CompareAndSwap(prev, &next) {
				slog.Warn("free access daily cap reached", "day", day, "scope", scope, "requests", used)
				return
			}
			continue
		}
		next := day + token
		if s.freeAccessCapLoggedDay.CompareAndSwap(prev, &next) {
			slog.Warn("free access daily cap reached", "day", day, "scope", scope, "requests", used)
			return
		}
	}
}
