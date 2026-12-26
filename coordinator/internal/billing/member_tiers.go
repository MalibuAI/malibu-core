package billing

import (
	"context"
	"fmt"
	"math/big"
	"sort"
	"strings"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/config"
)

// Member tiers (SPEC-005 §5.6.3) price pay-as-you-go for depositors. An
// account's tier follows from its paid deposits alone: there is nothing to
// subscribe to, upgrade or cancel.
//
//   - The 30-day total is the sum of paid deposits (card, Base USDC, Tron
//     USDT: credited prepaid_payments rows) credited in the last 30 days. Card
//     refunds come off the deposit they refund; a card deposit under an open
//     or lost dispute does not count. Promo, affiliate and free credits are not
//     deposits. Unlimited purchases are ignored: a deposit counts even when it
//     is later spent on an Unlimited fee.
//   - A tier is reached at a deposit when the 30-day total ending at that
//     deposit is at or above its threshold, and stays active for 30 days from
//     that deposit; each such deposit restarts the 30 days. A higher tier takes
//     over at once. A tier never ends early because older deposits age out of
//     the total; only a refund or dispute that removes the deposit can take it
//     away.
//   - While a tier is active, the configured member models bill at the live
//     pay-as-you-go rate less the tier's discount. Members never pay more than
//     pay-as-you-go.

// MemberTierWindow is both the deposit look-back and how long a reached tier stays active.
const MemberTierWindow = 30 * 24 * time.Hour

// memberTierLookback bounds the deposit query: a tier active now was reached
// within the last window by a total over the window before that. A day of
// slack covers pending payments credited after they were created.
const memberTierLookback = 2*MemberTierWindow + 24*time.Hour

// memberTierMaxDeposits caps the deposits read per lookup. The lookup runs on
// the billing hot path, so an account splitting its money into many tiny
// deposits must not make every request slower. Past the cap the oldest
// deposits in the look-back are left out, which can only lower a tier.
const memberTierMaxDeposits = 1000

// MemberTierThreshold is the 30-day deposit total that reaches a tier.
type MemberTierThreshold struct {
	Tier              string `json:"tier"`
	MinDepositCredits int64  `json:"min_deposit_credits"`
}

// memberTierThresholds are the public deposit thresholds, ascending.
var memberTierThresholds = []MemberTierThreshold{
	{Tier: "starter", MinDepositCredits: 9_000_000},
	{Tier: "builder", MinDepositCredits: 19_000_000},
	{Tier: "pro", MinDepositCredits: 49_000_000},
	{Tier: "max", MinDepositCredits: 149_000_000},
}

// MemberTierThresholds returns a copy of the deposit thresholds, ascending.
func MemberTierThresholds() []MemberTierThreshold {
	out := make([]MemberTierThreshold, len(memberTierThresholds))
	copy(out, memberTierThresholds)
	return out
}

func memberTierRank(tier string) int {
	for i, t := range memberTierThresholds {
		if t.Tier == tier {
			return i + 1
		}
	}
	return 0
}

// memberTierForTotal returns the highest tier a 30-day total reaches ("" for none).
func memberTierForTotal(totalCredits int64) string {
	tier := ""
	for _, t := range memberTierThresholds {
		if totalCredits >= t.MinDepositCredits {
			tier = t.Tier
		}
	}
	return tier
}

// memberTiersPolicy is the validated member_tiers config in force.
type memberTiersPolicy struct {
	discountBps map[string]int64
	// models holds each configured model under its lowercased raw key and
	// its normalized billing key.
	models     map[string]struct{}
	modelsList []string
}

// SetMemberTiersConfig installs the validated SIGHUP-reloadable member_tiers
// config. A disabled config clears the policy: no member discount applies.
func (s *Store) SetMemberTiersConfig(cfg config.MemberTiersConfig) {
	if s == nil {
		return
	}
	if !cfg.Enabled {
		s.memberTiersPolicy.Store(nil)
		return
	}
	p := &memberTiersPolicy{
		discountBps: make(map[string]int64, len(cfg.DiscountBps)),
		models:      make(map[string]struct{}, len(cfg.Models)*2),
	}
	for tier, bps := range cfg.DiscountBps {
		p.discountBps[strings.ToLower(strings.TrimSpace(tier))] = int64(bps)
	}
	for _, m := range cfg.Models {
		raw := strings.ToLower(strings.TrimSpace(m))
		if raw == "" {
			continue
		}
		p.models[raw] = struct{}{}
		if norm := strings.ToLower(strings.TrimSpace(NormalizeModelKey(raw))); norm != "" {
			p.models[norm] = struct{}{}
		}
		p.modelsList = append(p.modelsList, strings.TrimSpace(m))
	}
	s.memberTiersPolicy.Store(p)
}

func (s *Store) memberTiers() *memberTiersPolicy {
	if s == nil {
		return nil
	}
	return s.memberTiersPolicy.Load()
}

// MemberTiersEnabled reports whether member-tier pricing is switched on.
func (s *Store) MemberTiersEnabled() bool { return s.memberTiers() != nil }

func (p *memberTiersPolicy) covers(model string) bool {
	if p == nil {
		return false
	}
	raw := strings.ToLower(strings.TrimSpace(model))
	if raw == "" {
		return false
	}
	if _, ok := p.models[raw]; ok {
		return true
	}
	norm := strings.ToLower(strings.TrimSpace(NormalizeModelKey(raw)))
	_, ok := p.models[norm]
	return ok
}

// memberDeposit is one paid deposit, net of card refunds, at its credit time.
type memberDeposit struct {
	at      time.Time
	credits int64
}

// memberDepositsQuery reads credited deposits through the partial index
// idx_prepaid_payments_account_credited_closed, so pending and expired rows are
// never visited and rows are ordered by credit time (closed_at_utc). INDEXED BY
// pins it: with sqlite_stat1 present the planner would otherwise pick the full
// account index.
const memberDepositsQuery = `
SELECT p.closed_at_utc,
       p.amount_credits,
       COALESCE(sp.refunded_credits, 0),
       CASE WHEN sp.payment_intent_id IS NOT NULL AND EXISTS(
           SELECT 1 FROM prepaid_stripe_disputes d
            WHERE d.account_id = p.account_id
              AND d.payment_intent_id = sp.payment_intent_id
              AND d.status IN ('open', 'lost'))
       THEN 1 ELSE 0 END
  FROM prepaid_payments p INDEXED BY idx_prepaid_payments_account_credited_closed
  LEFT JOIN prepaid_stripe_payments sp
         ON p.tx_hash LIKE 'stripe:%'
        AND sp.payment_intent_id = substr(p.tx_hash, 8)
 WHERE p.account_id = ?
   AND p.status = 'credited'
   AND p.closed_at_utc IS NOT NULL
   AND p.closed_at_utc >= ?
   AND p.closed_at_utc <= ?
 ORDER BY p.closed_at_utc DESC
 LIMIT ?`

// memberDepositsTx loads the account's paid deposits credited within the
// look-back window, net of card refunds, leaving out disputed card deposits.
func memberDepositsTx(ctx context.Context, q allowanceDB, accountID string, now time.Time) ([]memberDeposit, error) {
	accountID = strings.TrimSpace(accountID)
	// Add 1s slack on the upper bound so RFC3339Nano whole-second vs sub-second
	// string ordering never drops a deposit at the exact boundary; memberStatusAt
	// still enforces !d.at.After(now).
	since := now.UTC().Add(-memberTierLookback).Format(time.RFC3339Nano)
	until := now.UTC().Add(time.Second).Format(time.RFC3339Nano)
	rows, err := q.QueryContext(ctx, memberDepositsQuery, accountID, since, until, memberTierMaxDeposits)
	if err != nil {
		return nil, fmt.Errorf("member tiers: deposit lookup: %w", err)
	}
	defer rows.Close()
	var out []memberDeposit
	for rows.Next() {
		var closedAt *string
		var amount, refunded int64
		var disputed int
		if err := rows.Scan(&closedAt, &amount, &refunded, &disputed); err != nil {
			return nil, fmt.Errorf("member tiers: deposit scan: %w", err)
		}
		if disputed == 1 || closedAt == nil {
			continue
		}
		net := amount - refunded
		if net <= 0 {
			continue
		}
		at, err := parsePlanTimestamp(*closedAt)
		if err != nil {
			continue
		}
		out = append(out, memberDeposit{at: at, credits: net})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// MemberStatus is an account's member tier as of a moment.
type MemberStatus struct {
	Tier string `json:"tier,omitempty"`
	// ActiveUntilUTC is when the active tier ends unless reached again.
	ActiveUntilUTC string `json:"active_until_utc,omitempty"`
	// Deposits30dCredits is the paid-deposit total over the last 30 days.
	Deposits30dCredits int64 `json:"deposits_30d_credits"`
	// NextTier and NextTierShortfallCredits say how much more within the
	// current 30-day window reaches the next tier (empty at max).
	NextTier                 string `json:"next_tier,omitempty"`
	NextTierShortfallCredits int64  `json:"next_tier_shortfall_credits,omitempty"`
}

// memberStatusAt derives the member status from deposits. A tier is reached
// at a deposit when the total over the window ending at that deposit is at
// or above its threshold; it stays active for MemberTierWindow from then. The
// active tier is the highest one reached within the last window, until its
// latest reach plus the window. Runs in O(n log n): deposits are sorted once
// and the window total slides over them.
func memberStatusAt(deposits []memberDeposit, now time.Time) MemberStatus {
	now = now.UTC()
	windowStart := now.Add(-MemberTierWindow)
	var st MemberStatus
	sorted := make([]memberDeposit, 0, len(deposits))
	for _, d := range deposits {
		if !d.at.After(now) {
			sorted = append(sorted, d)
			if d.at.After(windowStart) {
				st.Deposits30dCredits += d.credits
			}
		}
	}
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].at.Before(sorted[j].at) })
	bestRank := 0
	var bestUntil time.Time
	var total int64
	lo := 0
	for i := 0; i < len(sorted); i++ {
		d := sorted[i]
		total += d.credits
		// Deposits at the same instant all count toward each other.
		for i+1 < len(sorted) && sorted[i+1].at.Equal(d.at) {
			i++
			total += sorted[i].credits
		}
		reachStart := d.at.Add(-MemberTierWindow)
		for lo <= i && !sorted[lo].at.After(reachStart) {
			total -= sorted[lo].credits
			lo++
		}
		if !d.at.After(windowStart) {
			continue
		}
		tier := memberTierForTotal(total)
		rank := memberTierRank(tier)
		if rank == 0 {
			continue
		}
		until := d.at.Add(MemberTierWindow)
		if rank > bestRank || (rank == bestRank && until.After(bestUntil)) {
			bestRank, bestUntil, st.Tier = rank, until, tier
		}
	}
	if bestRank > 0 {
		st.ActiveUntilUTC = bestUntil.Format(time.RFC3339Nano)
	}
	if bestRank < len(memberTierThresholds) {
		next := memberTierThresholds[bestRank]
		st.NextTier = next.Tier
		st.NextTierShortfallCredits = max(next.MinDepositCredits-st.Deposits30dCredits, 0)
	}
	return st
}

// MemberStatus returns the account's member tier now.
func (s *Store) MemberStatus(ctx context.Context, accountID string, now time.Time) (MemberStatus, error) {
	deposits, err := memberDepositsTx(ctx, s.db, strings.TrimSpace(accountID), now)
	if err != nil {
		return MemberStatus{}, err
	}
	return memberStatusAt(deposits, now), nil
}

// memberPricing is what an account is owed on one model: a legacy Malibu
// Plans wholesale rate, a member discount, or both.
type memberPricing struct {
	legacy                                      bool
	legacyPrompt, legacyCompletion, legacyCache int64
	discountBps                                 int64
}

// memberPricingTx resolves the account's member pricing for a model. ok is
// false when neither a legacy plan rate nor a member discount applies.
func (s *Store) memberPricingTx(ctx context.Context, q allowanceDB, accountID, normalizedModel string, now time.Time) (memberPricing, bool, error) {
	var mp memberPricing
	lp, lc, lch, legacyOK, err := wholesaleRateOverrideTx(ctx, q, accountID, normalizedModel, now)
	if err != nil {
		return memberPricing{}, false, err
	}
	if legacyOK {
		mp.legacy, mp.legacyPrompt, mp.legacyCompletion, mp.legacyCache = true, lp, lc, lch
	}
	if policy := s.memberTiers(); policy != nil && policy.covers(normalizedModel) {
		deposits, err := memberDepositsTx(ctx, q, accountID, now)
		if err != nil {
			return memberPricing{}, false, err
		}
		if st := memberStatusAt(deposits, now); st.Tier != "" {
			mp.discountBps = policy.discountBps[st.Tier]
		}
	}
	return mp, mp.legacy || mp.discountBps > 0, nil
}

// applyMemberPricing prices a rate-card entry for a member: the member
// discount off the scaled pay-as-you-go rate, the legacy plan rate, or, when
// both apply, the lower of the two per token class. Members never pay more
// than pay-as-you-go. The returned entry carries already-scaled rates with
// multiplier globalMultiplierDenom. The 4th return value
// (memberDiscountOnlyBps) is non-zero strictly when a member-tier percentage
// discount applied and no legacy flat wholesale rate lowered any token class
// below it, letting routed close accrue margin-safe affiliate commission.
func applyMemberPricing(base RateCardEntry, multiplierPPM int64, mp memberPricing) (RateCardEntry, int64, bool, int64) {
	normalPrompt := scaleRateByMultiplierPPM(base.PromptCreditsPerMtok, multiplierPPM)
	normalCache := scaleRateByMultiplierPPM(base.EffectivePromptCacheHitCreditsPerMtok(), multiplierPPM)
	normalCompletion := scaleRateByMultiplierPPM(base.CompletionCreditsPerMtok, multiplierPPM)
	if normalPrompt <= 0 || normalCompletion <= 0 {
		return base, multiplierPPM, false, 0
	}
	prompt, cache, completion := normalPrompt, min(normalCache, normalPrompt), normalCompletion
	applied := false
	var memberDiscountOnlyBps int64
	if mp.discountBps > 0 && mp.discountBps < 10_000 {
		keep := 10_000 - mp.discountBps
		prompt = discountRate(normalPrompt, keep)
		cache = discountRate(min(normalCache, normalPrompt), keep)
		completion = discountRate(normalCompletion, keep)
		applied = true
		memberDiscountOnlyBps = mp.discountBps
	}
	if mp.legacy {
		if legacyRate, _, ok := applyWholesaleRateOverride(base, multiplierPPM, mp.legacyPrompt, mp.legacyCompletion, mp.legacyCache); ok {
			legacyCache := legacyRate.EffectivePromptCacheHitCreditsPerMtok()
			if legacyRate.PromptCreditsPerMtok < prompt ||
				legacyCache < cache ||
				legacyRate.CompletionCreditsPerMtok < completion {
				memberDiscountOnlyBps = 0
			}
			prompt = min(prompt, legacyRate.PromptCreditsPerMtok)
			cache = min(cache, legacyCache)
			completion = min(completion, legacyRate.CompletionCreditsPerMtok)
			applied = true
		}
	}
	if !applied || prompt <= 0 || completion <= 0 {
		return base, multiplierPPM, false, 0
	}
	// Margin config is defined at list price (global_multiplier_ppm = 1_000_000).
	// When a below-list multiplier stacks with a member discount, fail closed so
	// affiliate accrual cannot overestimate post-discount margin.
	if multiplierPPM < globalMultiplierDenom {
		memberDiscountOnlyBps = 0
	}
	out := RateCardEntry{PromptCreditsPerMtok: prompt, CompletionCreditsPerMtok: completion}
	// Preserve an explicit zero cache-hit rate: EffectivePromptCacheHitCreditsPerMtok
	// already expands unset cache-hit rates to PromptCreditsPerMtok above, whereas
	// effectiveRoutedCacheRate would clamp an explicit 0 back up to prompt.
	out.SetPromptCacheHitCreditsPerMtok(min(max(cache, 0), prompt))
	return out, globalMultiplierDenom, true, memberDiscountOnlyBps
}

// discountRate keeps keepBps/10000 of rate, rounding down (the member's way),
// and never below 1 credit for a non-zero rate. Uses math/big so large rates
// never overflow int64.
func discountRate(rate, keepBps int64) int64 {
	if rate <= 0 {
		return rate
	}
	v := new(big.Int).Mul(big.NewInt(rate), big.NewInt(keepBps))
	v.Quo(v, big.NewInt(10_000))
	if !v.IsInt64() {
		return rate
	}
	return max(v.Int64(), 1)
}
