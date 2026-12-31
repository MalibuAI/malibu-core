package billing

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math/big"
	"sort"
	"strings"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/config"
)

const (
	// PartnerChannelMaxAffiliates caps the organic/self-serve affiliates leaderboard.
	PartnerChannelMaxAffiliates = 100
	// PartnerChannelMaxWholesaleAccounts caps tracked wholesale and house-pool accounts.
	PartnerChannelMaxWholesaleAccounts = 50
	// PartnerChannelMaxWholesaleInputSpecs caps raw pre-dedupe wholesale specs accepted by callers.
	PartnerChannelMaxWholesaleInputSpecs = 200
	// PartnerChannelMaxRebateBps caps monthly rebate basis points (50%).
	PartnerChannelMaxRebateBps = 5000
	// partnerChannelReadTimeout bounds a single read-only channel rollup query.
	partnerChannelReadTimeout = 15 * time.Second
	// partnerChannelCreditsPerCent converts USD cents ($0.01) to micro-USD credits (10,000).
	partnerChannelCreditsPerCent int64 = 10_000
)

// ErrPartnerChannelInvalidWholesale is returned when tracked wholesale account
// specs fail validation or exceed PartnerChannelMaxWholesaleAccounts.
var ErrPartnerChannelInvalidWholesale = errors.New("partner channel: invalid wholesale account")

// ValidateWholesaleAccountID reports whether raw matches the safe account ID format.
// Delegates to config.IsValidPartnerAccountID so config and runtime share one rule.
func ValidateWholesaleAccountID(raw string) bool {
	return config.IsValidPartnerAccountID(raw)
}

// PartnerWholesaleAccountSpec identifies a tracked wholesale or house-pool
// account and optional monthly rebate parameters for the channel rollup.
type PartnerWholesaleAccountSpec struct {
	AccountID               string
	Label                   string
	Notes                   string
	RebateModel             string
	RebateMinMonthlyCredits int64
	RebateBps               int
}

// PartnerChannelCommissions aggregates affiliate_ledger commission credits.
type PartnerChannelCommissions struct {
	PendingCredits      int64 `json:"pending_credits"`
	AvailableCredits    int64 `json:"available_credits"`
	ConvertedCredits    int64 `json:"converted_credits"`
	VoidCredits         int64 `json:"void_credits"`
	TotalAccruedCredits int64 `json:"total_accrued_credits"`
}

// PartnerChannelAffiliateRow is one privacy-safe row in the organic/self-serve
// affiliates leaderboard. Never emits end-user account_ids or emails.
type PartnerChannelAffiliateRow struct {
	Code                        string                    `json:"code"`
	IsVanity                    bool                      `json:"is_vanity"`
	IsEnrolledPartner           bool                      `json:"is_enrolled_partner"`
	CreatedAtUTC                string                    `json:"created_at_utc"`
	VerifiedClicks              int64                     `json:"verified_clicks"`
	AttributedSignups           int                       `json:"attributed_signups"`
	BlockedSignups              int                       `json:"blocked_signups"`
	UniquePayingBuyers          int                       `json:"unique_paying_buyers"`
	CryptoPAYGCredits           int64                     `json:"crypto_payg_credits"`
	StripePAYGNetCredits        int64                     `json:"stripe_payg_net_credits"`
	UnlimitedTrialAccounts      int                       `json:"unlimited_trial_accounts"`
	UnlimitedActivePaidAccounts int                       `json:"unlimited_active_paid_accounts"`
	UnlimitedTrialCents         int64                     `json:"unlimited_trial_cents"`
	UnlimitedSubscriptionCents  int64                     `json:"unlimited_subscription_cents"`
	RoutedSpendCredits          int64                     `json:"routed_spend_credits"`
	MediaSpendCredits           int64                     `json:"media_spend_credits"`
	StandardPAYGCredits         int64                     `json:"standard_payg_credits"`
	MemberTierCredits           int64                     `json:"member_tier_credits"`
	LegacyWholesaleCredits      int64                     `json:"legacy_wholesale_credits"`
	UnspentDepositCredits       int64                     `json:"unspent_deposit_credits"`
	PromoSpentCredits           int64                     `json:"promo_spent_credits"`
	Commissions                 PartnerChannelCommissions `json:"commissions"`
}

// PartnerChannelKeyBudget is a secret-free summary of a prepaid_key_budgets row.
// Webhook URLs and signing secrets are never queried or serialized.
type PartnerChannelKeyBudget struct {
	KeyID                string `json:"key_id"`
	BudgetCredits        *int64 `json:"budget_credits"`
	SpentCredits         int64  `json:"spent_credits"`
	BudgetInterval       string `json:"budget_interval"`
	BudgetPeriodStartUTC string `json:"budget_period_start_utc,omitempty"`
}

// PartnerChannelRebateStatus summarizes current UTC month rebate qualification.
type PartnerChannelRebateStatus struct {
	Month                  string `json:"month"`
	RebateModel            string `json:"rebate_model,omitempty"`
	EligibleSpendCredits   int64  `json:"eligible_spend_credits"`
	MinMonthlyCredits      int64  `json:"min_monthly_credits"`
	RebateBps              int    `json:"rebate_bps"`
	Qualified              bool   `json:"qualified"`
	EstimatedRebateCredits int64  `json:"estimated_rebate_credits"`
}

// PartnerChannelWholesaleRow summarizes one tracked wholesale or house-pool account.
type PartnerChannelWholesaleRow struct {
	AccountID               string                     `json:"account_id"`
	Label                   string                     `json:"label,omitempty"`
	Notes                   string                     `json:"notes,omitempty"`
	Found                   bool                       `json:"found"`
	PaidCredits             int64                      `json:"paid_credits"`
	SpentCredits            int64                      `json:"spent_credits"`
	RemainingCredits        int64                      `json:"remaining_credits"`
	PromoGrantedCredits     int64                      `json:"promo_granted_credits"`
	PromoSpentCredits       int64                      `json:"promo_spent_credits"`
	MemberTier              MemberStatus               `json:"member_tier"`
	LegacyPlanTier          string                     `json:"legacy_plan_tier,omitempty"`
	LegacyPlanStatus        string                     `json:"legacy_plan_status,omitempty"`
	KeyBudgets              []PartnerChannelKeyBudget  `json:"key_budgets"`
	MonthRoutedSpendCredits int64                      `json:"month_routed_spend_credits"`
	MonthMediaSpendCredits  int64                      `json:"month_media_spend_credits"`
	Rebate                  PartnerChannelRebateStatus `json:"rebate"`
}

// PartnerChannelOverview is the strictly read-only operator channel rollup
// returned by GET /admin/partners/channel.
type PartnerChannelOverview struct {
	GeneratedAtUTC                  string                       `json:"generated_at_utc"`
	VerifiedClicks                  int64                        `json:"verified_clicks"`
	AttributedSignups               int                          `json:"attributed_signups"`
	BlockedSignups                  int                          `json:"blocked_signups"`
	EnrolledPartnersCount           int                          `json:"enrolled_partners_count"`
	UniquePayingBuyers              int                          `json:"unique_paying_buyers"`
	CryptoPAYGCredits               int64                        `json:"crypto_payg_credits"`
	StripePAYGGrossCredits          int64                        `json:"stripe_payg_gross_credits"`
	StripePAYGRefundedCredits       int64                        `json:"stripe_payg_refunded_credits"`
	StripePAYGRefundDeferredCredits int64                        `json:"stripe_payg_refund_deferred_credits"`
	StripePAYGDisputedCredits       int64                        `json:"stripe_payg_disputed_credits"`
	StripePAYGNetCredits            int64                        `json:"stripe_payg_net_credits"`
	UnlimitedTrialAccounts          int                          `json:"unlimited_trial_accounts"`
	UnlimitedActivePaidAccounts     int                          `json:"unlimited_active_paid_accounts"`
	UnlimitedTrialCents             int64                        `json:"unlimited_trial_cents"`
	UnlimitedSubscriptionCents      int64                        `json:"unlimited_subscription_cents"`
	RoutedSpendCredits              int64                        `json:"routed_spend_credits"`
	MediaSpendCredits               int64                        `json:"media_spend_credits"`
	StandardPAYGCredits             int64                        `json:"standard_payg_credits"`
	MemberTierCredits               int64                        `json:"member_tier_credits"`
	LegacyWholesaleCredits          int64                        `json:"legacy_wholesale_credits"`
	UnlimitedSpendCredits           int64                        `json:"unlimited_spend_credits"`
	FreeAccessSpendCredits          int64                        `json:"free_access_spend_credits"`
	EligibleUSDCSpendCredits        int64                        `json:"eligible_usdc_spend_credits"`
	UnspentDepositCredits           int64                        `json:"unspent_deposit_credits"`
	PromoGrantedCredits             int64                        `json:"promo_granted_credits"`
	PromoSpentCredits               int64                        `json:"promo_spent_credits"`
	PromoBurnCredits                int64                        `json:"promo_burn_credits"`
	Commissions                     PartnerChannelCommissions    `json:"commissions"`
	MemberDiscountColumnAvailable   bool                         `json:"member_discount_column_available"`
	AffiliatesTotal                 int                          `json:"affiliates_total"`
	AffiliatesTruncated             bool                         `json:"affiliates_truncated"`
	Affiliates                      []PartnerChannelAffiliateRow `json:"affiliates"`
	WholesaleAccounts               []PartnerChannelWholesaleRow `json:"wholesale_accounts"`
}

func columnExistsQ(ctx context.Context, q allowanceDB, table, column string) (bool, error) {
	var pragma string
	switch table {
	case "routed_holds":
		pragma = "PRAGMA table_info(routed_holds)"
	case "routed_billing_charges":
		pragma = "PRAGMA table_info(routed_billing_charges)"
	case "unlimited_subscription_invoices":
		pragma = "PRAGMA table_info(unlimited_subscription_invoices)"
	default:
		return false, fmt.Errorf("partner channel: disallowed table %q", table)
	}
	rows, err := q.QueryContext(ctx, pragma)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var cid int
		var name, typ string
		var notNull, pk int
		var dflt any
		if err := rows.Scan(&cid, &name, &typ, &notNull, &dflt, &pk); err != nil {
			return false, err
		}
		if name == column {
			return true, nil
		}
	}
	return false, rows.Err()
}

func normalizeWholesaleSpecs(specs []PartnerWholesaleAccountSpec) ([]PartnerWholesaleAccountSpec, error) {
	if len(specs) == 0 {
		return nil, nil
	}
	if len(specs) > PartnerChannelMaxWholesaleInputSpecs {
		return nil, ErrPartnerChannelInvalidWholesale
	}
	seen := make(map[string]struct{}, min(len(specs), PartnerChannelMaxWholesaleAccounts))
	out := make([]PartnerWholesaleAccountSpec, 0, min(len(specs), PartnerChannelMaxWholesaleAccounts))
	for _, s := range specs {
		id := strings.TrimSpace(s.AccountID)
		if !ValidateWholesaleAccountID(id) {
			return nil, ErrPartnerChannelInvalidWholesale
		}
		if s.RebateBps < 0 || s.RebateBps > PartnerChannelMaxRebateBps || s.RebateMinMonthlyCredits < 0 {
			return nil, ErrPartnerChannelInvalidWholesale
		}
		if _, dup := seen[id]; dup {
			continue
		}
		if len(out) >= PartnerChannelMaxWholesaleAccounts {
			return nil, ErrPartnerChannelInvalidWholesale
		}
		seen[id] = struct{}{}
		out = append(out, PartnerWholesaleAccountSpec{
			AccountID:               id,
			Label:                   strings.TrimSpace(s.Label),
			Notes:                   strings.TrimSpace(s.Notes),
			RebateModel:             strings.TrimSpace(s.RebateModel),
			RebateMinMonthlyCredits: s.RebateMinMonthlyCredits,
			RebateBps:               s.RebateBps,
		})
	}
	return out, nil
}

type channelAffiliateAcc struct {
	row            PartnerChannelAffiliateRow
	commissionRows int64
}

func affiliateCashValue(r PartnerChannelAffiliateRow) *big.Int {
	total := new(big.Int).Add(big.NewInt(r.CryptoPAYGCredits), big.NewInt(r.StripePAYGNetCredits))
	cents := new(big.Int).Add(big.NewInt(r.UnlimitedTrialCents), big.NewInt(r.UnlimitedSubscriptionCents))
	cents.Mul(cents, big.NewInt(partnerChannelCreditsPerCent))
	return total.Add(total, cents)
}

func rebateCredits(eligible int64, bps int) int64 {
	if eligible <= 0 || bps <= 0 {
		return 0
	}
	v := new(big.Int).Mul(big.NewInt(eligible), big.NewInt(int64(bps)))
	v.Quo(v, big.NewInt(10_000))
	if !v.IsInt64() {
		return 0
	}
	return v.Int64()
}

// buildEffectiveAttrCTE yields at most one attribution row per end-user
// account across link attributions (affiliate_attributions.referred_account_id PK,
// taking precedence) and checkout-only partner attributions
// (partner_attributions.account_id PK, source = 'checkout').
func buildEffectiveAttrCTE(hasPartnerAttributions bool) string {
	if !hasPartnerAttributions {
		return `WITH effective_attributions AS (
    SELECT referred_account_id, referrer_account_id, blocked_reason
      FROM affiliate_attributions
) `
	}
	return `WITH effective_attributions AS (
    SELECT referred_account_id, referrer_account_id, blocked_reason
      FROM affiliate_attributions
    UNION ALL
    SELECT pa.account_id AS referred_account_id,
           p.account_id AS referrer_account_id,
           pa.blocked_reason AS blocked_reason
      FROM partner_attributions pa
      JOIN partners p ON p.code = pa.partner_code
     WHERE pa.source = 'checkout'
       AND NOT EXISTS (
           SELECT 1 FROM affiliate_attributions aa
            WHERE aa.referred_account_id = pa.account_id
       )
) `
}

// PartnerChannelSummary computes the full strictly read-only Partners &
// Affiliates channel rollup on the store's reader pool using batched SQL.
func (s *Store) PartnerChannelSummary(ctx context.Context, trackedWholesale []PartnerWholesaleAccountSpec, now time.Time) (PartnerChannelOverview, error) {
	now = utcNow(now)
	wholesaleSpecs, err := normalizeWholesaleSpecs(trackedWholesale)
	if err != nil {
		return PartnerChannelOverview{}, err
	}

	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, partnerChannelReadTimeout)
		defer cancel()
	}
	tx, err := s.reader().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return PartnerChannelOverview{}, fmt.Errorf("partner channel: begin read tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	out := PartnerChannelOverview{
		GeneratedAtUTC:    now.Format(time.RFC3339Nano),
		Affiliates:        []PartnerChannelAffiliateRow{},
		WholesaleAccounts: []PartnerChannelWholesaleRow{},
	}

	hasMemberDiscountCol, err := columnExistsQ(ctx, tx, "routed_holds", "member_discount_bps")
	if err != nil {
		return PartnerChannelOverview{}, fmt.Errorf("partner channel: check member_discount_bps: %w", err)
	}
	hasChargeMemberDiscountCol, err := columnExistsQ(ctx, tx, "routed_billing_charges", "member_discount_bps")
	if err != nil {
		return PartnerChannelOverview{}, fmt.Errorf("partner channel: check charge member_discount_bps: %w", err)
	}
	out.MemberDiscountColumnAvailable = hasMemberDiscountCol
	hasKeptDiscounts, err := tableExistsTx(ctx, tx, "routed_charge_member_discounts")
	if err != nil {
		return PartnerChannelOverview{}, fmt.Errorf("partner channel: check routed_charge_member_discounts: %w", err)
	}

	hasUnlimitedAppliedCol, err := columnExistsQ(ctx, tx, "routed_billing_charges", "unlimited_applied")
	if err != nil {
		return PartnerChannelOverview{}, fmt.Errorf("partner channel: check unlimited_applied: %w", err)
	}
	hasFreeAccessAppliedCol, err := columnExistsQ(ctx, tx, "routed_billing_charges", "free_access_applied")
	if err != nil {
		return PartnerChannelOverview{}, fmt.Errorf("partner channel: check free_access_applied: %w", err)
	}
	hasInvoiceKindCol, err := columnExistsQ(ctx, tx, "unlimited_subscription_invoices", "invoice_kind")
	if err != nil {
		return PartnerChannelOverview{}, fmt.Errorf("partner channel: check invoice_kind: %w", err)
	}
	hasPromoCharges, err := tableExistsTx(ctx, tx, "promo_credit_charges")
	if err != nil {
		return PartnerChannelOverview{}, fmt.Errorf("partner channel: check promo_credit_charges: %w", err)
	}
	hasKeyBudgets, err := tableExistsTx(ctx, tx, "prepaid_key_budgets")
	if err != nil {
		return PartnerChannelOverview{}, fmt.Errorf("partner channel: check prepaid_key_budgets: %w", err)
	}
	hasPlanSubs, err := tableExistsTx(ctx, tx, "plan_subscriptions")
	if err != nil {
		return PartnerChannelOverview{}, fmt.Errorf("partner channel: check plan_subscriptions: %w", err)
	}
	hasPartnerAttributions, err := tableExistsTx(ctx, tx, "partner_attributions")
	if err != nil {
		return PartnerChannelOverview{}, fmt.Errorf("partner channel: check partner_attributions: %w", err)
	}
	hasStripeDisputes, err := tableExistsTx(ctx, tx, "prepaid_stripe_disputes")
	if err != nil {
		return PartnerChannelOverview{}, fmt.Errorf("partner channel: check prepaid_stripe_disputes: %w", err)
	}
	hasStripeEvents, err := tableExistsTx(ctx, tx, "prepaid_stripe_events")
	if err != nil {
		return PartnerChannelOverview{}, fmt.Errorf("partner channel: check prepaid_stripe_events: %w", err)
	}
	hasPlanFeeRevocations, err := tableExistsTx(ctx, tx, "plan_fee_revocations")
	if err != nil {
		return PartnerChannelOverview{}, fmt.Errorf("partner channel: check plan_fee_revocations: %w", err)
	}
	hasPlanFeeCharges, err := tableExistsTx(ctx, tx, "plan_fee_charges")
	if err != nil {
		return PartnerChannelOverview{}, fmt.Errorf("partner channel: check plan_fee_charges: %w", err)
	}

	effectiveAttrCTE := buildEffectiveAttrCTE(hasPartnerAttributions)

	// Enrolled partners (code lookup + total count).
	enrolledByCode := map[string]bool{}
	{
		rows, err := tx.QueryContext(ctx, `SELECT code FROM partners`)
		if err != nil {
			return PartnerChannelOverview{}, fmt.Errorf("partner channel: partners: %w", err)
		}
		for rows.Next() {
			var code string
			if err := rows.Scan(&code); err != nil {
				rows.Close()
				return PartnerChannelOverview{}, err
			}
			enrolledByCode[strings.ToLower(strings.TrimSpace(code))] = true
			out.EnrolledPartnersCount++
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return PartnerChannelOverview{}, err
		}
	}

	// Load only active affiliate_profiles (clicks, attributions, or ledger rows)
	// so memory scales with active referrers rather than total registered accounts.
	byAccount := map[string]*channelAffiliateAcc{}
	byCode := map[string]*channelAffiliateAcc{}
	{
		profileQuery := effectiveAttrCTE + `
SELECT ap.account_id, ap.code, ap.is_vanity, ap.created_at_utc
  FROM affiliate_profiles ap
 WHERE EXISTS (
     SELECT 1 FROM affiliate_click_counts cc
      WHERE lower(cc.code) = lower(ap.code) AND cc.clicks > 0
 ) OR EXISTS (
     SELECT 1 FROM effective_attributions ea
      WHERE ea.referrer_account_id = ap.account_id
 ) OR EXISTS (
     SELECT 1 FROM affiliate_ledger al
      WHERE al.referrer_account_id = ap.account_id
 )`
		rows, err := tx.QueryContext(ctx, profileQuery)
		if err != nil {
			return PartnerChannelOverview{}, fmt.Errorf("partner channel: affiliate_profiles: %w", err)
		}
		for rows.Next() {
			var acct, code, createdAt string
			var isVanity int
			if err := rows.Scan(&acct, &code, &isVanity, &createdAt); err != nil {
				rows.Close()
				return PartnerChannelOverview{}, err
			}
			normCode := strings.ToLower(strings.TrimSpace(code))
			acc := &channelAffiliateAcc{
				row: PartnerChannelAffiliateRow{
					Code:              normCode,
					IsVanity:          isVanity == 1,
					IsEnrolledPartner: enrolledByCode[normCode],
					CreatedAtUTC:      createdAt,
				},
			}
			byAccount[acct] = acc
			byCode[normCode] = acc
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return PartnerChannelOverview{}, err
		}
	}

	// Verified clicks grouped by code.
	{
		rows, err := tx.QueryContext(ctx, `SELECT code, COALESCE(SUM(clicks), 0) FROM affiliate_click_counts GROUP BY code`)
		if err != nil {
			return PartnerChannelOverview{}, fmt.Errorf("partner channel: clicks: %w", err)
		}
		for rows.Next() {
			var code string
			var clicks int64
			if err := rows.Scan(&code, &clicks); err != nil {
				rows.Close()
				return PartnerChannelOverview{}, err
			}
			out.VerifiedClicks += clicks
			if acc, ok := byCode[strings.ToLower(strings.TrimSpace(code))]; ok {
				acc.row.VerifiedClicks += clicks
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return PartnerChannelOverview{}, err
		}
	}

	// Attributed vs blocked signups across link + checkout-only partner attributions.
	{
		rows, err := tx.QueryContext(ctx, effectiveAttrCTE+`
SELECT referrer_account_id,
       COALESCE(SUM(CASE WHEN blocked_reason = '' THEN 1 ELSE 0 END), 0),
       COALESCE(SUM(CASE WHEN blocked_reason <> '' THEN 1 ELSE 0 END), 0)
  FROM effective_attributions
 GROUP BY referrer_account_id`)
		if err != nil {
			return PartnerChannelOverview{}, fmt.Errorf("partner channel: attributions: %w", err)
		}
		for rows.Next() {
			var ref string
			var attributed, blocked int
			if err := rows.Scan(&ref, &attributed, &blocked); err != nil {
				rows.Close()
				return PartnerChannelOverview{}, err
			}
			out.AttributedSignups += attributed
			out.BlockedSignups += blocked
			if acc, ok := byAccount[ref]; ok {
				acc.row.AttributedSignups += attributed
				acc.row.BlockedSignups += blocked
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return PartnerChannelOverview{}, err
		}
	}

	// Commissions & eligible USDC spend from affiliate_ledger.
	{
		rows, err := tx.QueryContext(ctx, `
SELECT referrer_account_id,
       COUNT(*),
       COALESCE(SUM(CASE WHEN status = 'pending' THEN commission_credits ELSE 0 END), 0),
       COALESCE(SUM(CASE WHEN status = 'available' THEN commission_credits ELSE 0 END), 0),
       COALESCE(SUM(CASE WHEN status = 'converted' THEN commission_credits ELSE 0 END), 0),
       COALESCE(SUM(CASE WHEN status = 'void' THEN commission_credits ELSE 0 END), 0),
       COALESCE(SUM(CASE WHEN status <> 'void' THEN paid_spend_credits ELSE 0 END), 0)
  FROM affiliate_ledger
 GROUP BY referrer_account_id`)
		if err != nil {
			return PartnerChannelOverview{}, fmt.Errorf("partner channel: affiliate_ledger: %w", err)
		}
		for rows.Next() {
			var ref string
			var commRows, pending, available, converted, voided, eligSpend int64
			if err := rows.Scan(&ref, &commRows, &pending, &available, &converted, &voided, &eligSpend); err != nil {
				rows.Close()
				return PartnerChannelOverview{}, err
			}
			totalAccrued := pending + available + converted
			out.Commissions.PendingCredits += pending
			out.Commissions.AvailableCredits += available
			out.Commissions.ConvertedCredits += converted
			out.Commissions.VoidCredits += voided
			out.Commissions.TotalAccruedCredits += totalAccrued
			out.EligibleUSDCSpendCredits += eligSpend
			if acc, ok := byAccount[ref]; ok {
				acc.commissionRows += commRows
				acc.row.Commissions.PendingCredits += pending
				acc.row.Commissions.AvailableCredits += available
				acc.row.Commissions.ConvertedCredits += converted
				acc.row.Commissions.VoidCredits += voided
				acc.row.Commissions.TotalAccruedCredits += totalAccrued
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return PartnerChannelOverview{}, err
		}
	}

	// Crypto PAYG deposits: strictly status = 'credited' and excluding Stripe rows (case-insensitive).
	{
		rows, err := tx.QueryContext(ctx, effectiveAttrCTE+`
SELECT ea.referrer_account_id,
       COALESCE(SUM(p.amount_credits), 0)
  FROM prepaid_payments p
  JOIN effective_attributions ea
    ON ea.referred_account_id = p.account_id
   AND ea.blocked_reason = ''
 WHERE p.status = 'credited'
   AND lower(COALESCE(p.payer, '')) <> 'stripe'
   AND lower(COALESCE(p.tx_hash, '')) NOT LIKE 'stripe:%'
   AND lower(COALESCE(p.nonce, '')) NOT LIKE 'stripe:%'
   AND lower(COALESCE(p.nonce, '')) NOT LIKE 'tx:stripe:%'
 GROUP BY ea.referrer_account_id`)
		if err != nil {
			return PartnerChannelOverview{}, fmt.Errorf("partner channel: crypto deposits: %w", err)
		}
		for rows.Next() {
			var ref string
			var credits int64
			if err := rows.Scan(&ref, &credits); err != nil {
				rows.Close()
				return PartnerChannelOverview{}, err
			}
			out.CryptoPAYGCredits += credits
			if acc, ok := byAccount[ref]; ok {
				acc.row.CryptoPAYGCredits += credits
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return PartnerChannelOverview{}, err
		}
	}

	// Stripe PAYG deposits: read ONLY from prepaid_stripe_payments (never joined with prepaid_payments),
	// subtracting non-overlapping open/lost disputes from prepaid_stripe_disputes.
	stripeDisputeExpr := "0"
	if hasStripeDisputes {
		stripeDisputeExpr = `COALESCE((SELECT SUM(d.clawed_back_credits + d.shortfall_credits)
                                        FROM prepaid_stripe_disputes d
                                       WHERE d.payment_intent_id = sp.payment_intent_id
                                         AND d.status IN ('open', 'lost')), 0)`
	}
	stripeNetExpr := `CASE WHEN sp.credited_credits > (CASE WHEN sp.refunded_credits > sp.refund_deferred_credits THEN sp.refunded_credits - sp.refund_deferred_credits ELSE 0 END + ` + stripeDisputeExpr + `)
                           THEN sp.credited_credits - (CASE WHEN sp.refunded_credits > sp.refund_deferred_credits THEN sp.refunded_credits - sp.refund_deferred_credits ELSE 0 END + ` + stripeDisputeExpr + `)
                           ELSE 0 END`
	{
		rows, err := tx.QueryContext(ctx, effectiveAttrCTE+`
SELECT ea.referrer_account_id,
       COALESCE(SUM(sp.credited_credits), 0),
       COALESCE(SUM(sp.refunded_credits), 0),
       COALESCE(SUM(sp.refund_deferred_credits), 0),
       COALESCE(SUM(`+stripeDisputeExpr+`), 0),
       COALESCE(SUM(`+stripeNetExpr+`), 0)
  FROM prepaid_stripe_payments sp
  JOIN effective_attributions ea
    ON ea.referred_account_id = sp.account_id
   AND ea.blocked_reason = ''
 GROUP BY ea.referrer_account_id`)
		if err != nil {
			return PartnerChannelOverview{}, fmt.Errorf("partner channel: stripe deposits: %w", err)
		}
		for rows.Next() {
			var ref string
			var gross, refunded, refundDeferred, disputed, net int64
			if err := rows.Scan(&ref, &gross, &refunded, &refundDeferred, &disputed, &net); err != nil {
				rows.Close()
				return PartnerChannelOverview{}, err
			}
			out.StripePAYGGrossCredits += gross
			out.StripePAYGRefundedCredits += refunded
			out.StripePAYGRefundDeferredCredits += refundDeferred
			out.StripePAYGDisputedCredits += disputed
			out.StripePAYGNetCredits += net
			if acc, ok := byAccount[ref]; ok {
				acc.row.StripePAYGNetCredits += net
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return PartnerChannelOverview{}, err
		}
	}

	// Unlimited invoice classification matching partners.go & unlimited_plan.go:
	// explicit invoice_kind takes precedence; legacy invoice_kind = '' falls back
	// to amount_cents <= UnlimitedTrialFeeCents excluding ':seat:' charges.
	seatChargeCheck := "0"
	if hasPlanFeeCharges {
		seatChargeCheck = `EXISTS(SELECT 1 FROM plan_fee_charges pfc WHERE pfc.id = i.charge_id AND instr(pfc.idempotency_key, ':seat:') > 0)`
	}
	trialInvExpr := fmt.Sprintf(`(i.amount_cents <= %d AND NOT (%s))`, UnlimitedTrialFeeCents, seatChargeCheck)
	if hasInvoiceKindCol {
		trialInvExpr = fmt.Sprintf(`(i.invoice_kind = 'trial' OR (i.invoice_kind = '' AND i.amount_cents <= %d AND NOT (%s)))`, UnlimitedTrialFeeCents, seatChargeCheck)
	}
	paidInvExpr := `(NOT (` + trialInvExpr + `))`

	// Exclude refunded, disputed, or operator/webhook-revoked Unlimited invoices.
	var voidClauses []string
	if hasPlanFeeRevocations {
		voidClauses = append(voidClauses, `EXISTS(SELECT 1 FROM plan_fee_revocations r WHERE r.charge_id = i.charge_id AND r.actor IN ('operator', 'stripe_webhook'))`)
	}
	var piVoidClauses []string
	if hasStripeEvents {
		piVoidClauses = append(piVoidClauses, `EXISTS(SELECT 1 FROM prepaid_stripe_events e WHERE e.payment_intent_id = i.payment_intent_id AND e.event_type IN ('charge.refunded', 'charge.dispute.created'))`)
	}
	if hasStripeDisputes {
		piVoidClauses = append(piVoidClauses, `EXISTS(SELECT 1 FROM prepaid_stripe_disputes d WHERE d.payment_intent_id = i.payment_intent_id AND d.status IN ('open', 'lost'))`)
	}
	if len(piVoidClauses) > 0 {
		voidClauses = append(voidClauses, `(COALESCE(i.payment_intent_id, '') <> '' AND (`+strings.Join(piVoidClauses, " OR ")+`))`)
	}
	invNotVoidExpr := "1"
	if len(voidClauses) > 0 {
		invNotVoidExpr = `(NOT (` + strings.Join(voidClauses, " OR ") + `))`
	}

	// Unlimited trial vs paid invoice revenue (settled charge_id > 0, non-voided).
	{
		rows, err := tx.QueryContext(ctx, effectiveAttrCTE+`
SELECT ea.referrer_account_id,
       COALESCE(SUM(CASE WHEN `+trialInvExpr+` THEN i.amount_cents ELSE 0 END), 0),
       COALESCE(SUM(CASE WHEN `+paidInvExpr+` THEN i.amount_cents ELSE 0 END), 0)
  FROM unlimited_subscription_invoices i
  JOIN effective_attributions ea
    ON ea.referred_account_id = i.account_id
   AND ea.blocked_reason = ''
 WHERE i.charge_id > 0
   AND `+invNotVoidExpr+`
 GROUP BY ea.referrer_account_id`)
		if err != nil {
			return PartnerChannelOverview{}, fmt.Errorf("partner channel: unlimited invoices: %w", err)
		}
		for rows.Next() {
			var ref string
			var trialCents, subCents int64
			if err := rows.Scan(&ref, &trialCents, &subCents); err != nil {
				rows.Close()
				return PartnerChannelOverview{}, err
			}
			out.UnlimitedTrialCents += trialCents
			out.UnlimitedSubscriptionCents += subCents
			if acc, ok := byAccount[ref]; ok {
				acc.row.UnlimitedTrialCents += trialCents
				acc.row.UnlimitedSubscriptionCents += subCents
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return PartnerChannelOverview{}, err
		}
	}

	// Unlimited accounts driven from effective_attributions (no full-table UNION).
	// Active paid takes precedence over trial per account; incomplete trials are excluded.
	{
		rows, err := tx.QueryContext(ctx, effectiveAttrCTE+`
SELECT x.referrer_account_id,
       COALESCE(SUM(CASE WHEN x.is_active_paid = 1 THEN 1 ELSE 0 END), 0),
       COALESCE(SUM(CASE WHEN x.is_active_paid = 0 AND x.has_trial = 1 THEN 1 ELSE 0 END), 0)
  FROM (
    SELECT ea.referrer_account_id,
           CASE WHEN EXISTS(
               SELECT 1 FROM unlimited_subscriptions u
                WHERE u.account_id = ea.referred_account_id
                  AND u.status = 'active'
                  AND u.mode IN ('monthly','annual')
           ) THEN 1 ELSE 0 END AS is_active_paid,
           CASE WHEN EXISTS(
               SELECT 1 FROM unlimited_subscriptions u
                WHERE u.account_id = ea.referred_account_id
                  AND u.mode = 'trial'
                  AND u.status <> 'incomplete'
           ) OR EXISTS(
               SELECT 1 FROM unlimited_subscription_invoices i
                WHERE i.account_id = ea.referred_account_id
                  AND i.charge_id > 0
                  AND `+invNotVoidExpr+`
                  AND `+trialInvExpr+`
           ) THEN 1 ELSE 0 END AS has_trial
      FROM effective_attributions ea
     WHERE ea.blocked_reason = ''
  ) x
 WHERE x.is_active_paid = 1 OR x.has_trial = 1
 GROUP BY x.referrer_account_id`)
		if err != nil {
			return PartnerChannelOverview{}, fmt.Errorf("partner channel: unlimited accounts: %w", err)
		}
		for rows.Next() {
			var ref string
			var activePaid, trialOnly int
			if err := rows.Scan(&ref, &activePaid, &trialOnly); err != nil {
				rows.Close()
				return PartnerChannelOverview{}, err
			}
			out.UnlimitedActivePaidAccounts += activePaid
			out.UnlimitedTrialAccounts += trialOnly
			if acc, ok := byAccount[ref]; ok {
				acc.row.UnlimitedActivePaidAccounts += activePaid
				acc.row.UnlimitedTrialAccounts += trialOnly
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return PartnerChannelOverview{}, err
		}
	}

	// Unique paying buyers across crypto PAYG, net-positive Stripe PAYG (after disputes),
	// and non-voided positive-amount paid Unlimited invoices.
	{
		rows, err := tx.QueryContext(ctx, effectiveAttrCTE+`
SELECT referrer_account_id, COUNT(DISTINCT account_id)
  FROM (
    SELECT ea.referrer_account_id, p.account_id
      FROM prepaid_payments p
      JOIN effective_attributions ea
        ON ea.referred_account_id = p.account_id
       AND ea.blocked_reason = ''
     WHERE p.status = 'credited'
       AND lower(COALESCE(p.payer, '')) <> 'stripe'
       AND lower(COALESCE(p.tx_hash, '')) NOT LIKE 'stripe:%'
       AND lower(COALESCE(p.nonce, '')) NOT LIKE 'stripe:%'
       AND lower(COALESCE(p.nonce, '')) NOT LIKE 'tx:stripe:%'
    UNION
    SELECT ea.referrer_account_id, sp.account_id
      FROM prepaid_stripe_payments sp
      JOIN effective_attributions ea
        ON ea.referred_account_id = sp.account_id
       AND ea.blocked_reason = ''
     WHERE (`+stripeNetExpr+`) > 0
    UNION
    SELECT ea.referrer_account_id, i.account_id
      FROM unlimited_subscription_invoices i
      JOIN effective_attributions ea
        ON ea.referred_account_id = i.account_id
       AND ea.blocked_reason = ''
     WHERE i.charge_id > 0
       AND i.amount_cents > 0
       AND `+invNotVoidExpr+`
       AND `+paidInvExpr+`
  ) buyers
 GROUP BY referrer_account_id`)
		if err != nil {
			return PartnerChannelOverview{}, fmt.Errorf("partner channel: unique paying buyers: %w", err)
		}
		for rows.Next() {
			var ref string
			var buyers int
			if err := rows.Scan(&ref, &buyers); err != nil {
				rows.Close()
				return PartnerChannelOverview{}, err
			}
			out.UniquePayingBuyers += buyers
			if acc, ok := byAccount[ref]; ok {
				acc.row.UniquePayingBuyers += buyers
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return PartnerChannelOverview{}, err
		}
	}

	// Unspent deposit balances for attributed accounts.
	{
		rows, err := tx.QueryContext(ctx, effectiveAttrCTE+`
SELECT ea.referrer_account_id,
       COALESCE(SUM(CASE WHEN pb.paid_credits > pb.spent_credits THEN pb.paid_credits - pb.spent_credits ELSE 0 END), 0)
  FROM prepaid_balances pb
  JOIN effective_attributions ea
    ON ea.referred_account_id = pb.account_id
   AND ea.blocked_reason = ''
 GROUP BY ea.referrer_account_id`)
		if err != nil {
			return PartnerChannelOverview{}, fmt.Errorf("partner channel: prepaid balances: %w", err)
		}
		for rows.Next() {
			var ref string
			var unspent int64
			if err := rows.Scan(&ref, &unspent); err != nil {
				rows.Close()
				return PartnerChannelOverview{}, err
			}
			out.UnspentDepositCredits += unspent
			if acc, ok := byAccount[ref]; ok {
				acc.row.UnspentDepositCredits += unspent
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return PartnerChannelOverview{}, err
		}
	}

	// Promo balances for attributed accounts.
	{
		rows, err := tx.QueryContext(ctx, effectiveAttrCTE+`
SELECT ea.referrer_account_id,
       COALESCE(SUM(pcb.granted_credits), 0),
       COALESCE(SUM(pcb.spent_credits), 0)
  FROM promo_credit_balances pcb
  JOIN effective_attributions ea
    ON ea.referred_account_id = pcb.account_id
   AND ea.blocked_reason = ''
 GROUP BY ea.referrer_account_id`)
		if err != nil {
			return PartnerChannelOverview{}, fmt.Errorf("partner channel: promo balances: %w", err)
		}
		for rows.Next() {
			var ref string
			var granted, spent int64
			if err := rows.Scan(&ref, &granted, &spent); err != nil {
				rows.Close()
				return PartnerChannelOverview{}, err
			}
			out.PromoGrantedCredits += granted
			out.PromoSpentCredits += spent
			if acc, ok := byAccount[ref]; ok {
				acc.row.PromoSpentCredits += spent
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return PartnerChannelOverview{}, err
		}
	}

	// Promo burn from promo_credit_charges (if table exists).
	if hasPromoCharges {
		rows, err := tx.QueryContext(ctx, effectiveAttrCTE+`
SELECT COALESCE(SUM(pcc.promo_credits), 0)
  FROM promo_credit_charges pcc
  JOIN effective_attributions ea
    ON ea.referred_account_id = pcc.account_id
   AND ea.blocked_reason = ''`)
		if err != nil {
			return PartnerChannelOverview{}, fmt.Errorf("partner channel: promo burn: %w", err)
		}
		if rows.Next() {
			if err := rows.Scan(&out.PromoBurnCredits); err != nil {
				rows.Close()
				return PartnerChannelOverview{}, err
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return PartnerChannelOverview{}, err
		}
	}

	// Routed prepaid spend + mutually-exclusive #592 split:
	// standard_payg + member_tier + legacy_wholesale + unlimited_spend + free_access_spend == routed_spend.
	{
		// The member discount is read from the charge; a charge written
		// before routed_billing_charges.member_discount_bps existed (NULL)
		// falls back to routed_charge_member_discounts, where routed hold
		// retention copies the discount when it deletes the hold, then to
		// the hold, so a deleted hold never moves member spend to another
		// bucket.
		mdExpr := "0"
		holdsJoin := ""
		switch {
		case hasChargeMemberDiscountCol && hasMemberDiscountCol && hasKeptDiscounts:
			mdExpr = "COALESCE(rbc.member_discount_bps, rcmd.member_discount_bps, rh.member_discount_bps, 0)"
			holdsJoin = "LEFT JOIN routed_charge_member_discounts rcmd ON rcmd.hold_id = rbc.hold_id\n  LEFT JOIN routed_holds rh ON rh.hold_id = rbc.hold_id"
		case hasChargeMemberDiscountCol && hasMemberDiscountCol:
			mdExpr = "COALESCE(rbc.member_discount_bps, rh.member_discount_bps, 0)"
			holdsJoin = "LEFT JOIN routed_holds rh ON rh.hold_id = rbc.hold_id"
		case hasMemberDiscountCol:
			mdExpr = "COALESCE(rh.member_discount_bps, 0)"
			holdsJoin = "LEFT JOIN routed_holds rh ON rh.hold_id = rbc.hold_id"
		case hasChargeMemberDiscountCol:
			mdExpr = "COALESCE(rbc.member_discount_bps, 0)"
		}
		unlimExpr := "0"
		if hasUnlimitedAppliedCol {
			unlimExpr = "rbc.unlimited_applied"
		}
		freeExpr := "0"
		if hasFreeAccessAppliedCol {
			freeExpr = "rbc.free_access_applied"
		}
		rows, err := tx.QueryContext(ctx, effectiveAttrCTE+`
SELECT ea.referrer_account_id,
       COALESCE(SUM(rbc.gross_credits), 0),
       COALESCE(SUM(CASE WHEN `+unlimExpr+` = 0 AND `+freeExpr+` = 0 AND rbc.wholesale_applied = 0 AND `+mdExpr+` = 0 THEN rbc.gross_credits ELSE 0 END), 0),
       COALESCE(SUM(CASE WHEN `+unlimExpr+` = 0 AND `+freeExpr+` = 0 AND `+mdExpr+` > 0 THEN rbc.gross_credits ELSE 0 END), 0),
       COALESCE(SUM(CASE WHEN `+unlimExpr+` = 0 AND `+freeExpr+` = 0 AND rbc.wholesale_applied = 1 AND `+mdExpr+` = 0 THEN rbc.gross_credits ELSE 0 END), 0),
       COALESCE(SUM(CASE WHEN `+unlimExpr+` = 1 THEN rbc.gross_credits ELSE 0 END), 0),
       COALESCE(SUM(CASE WHEN `+unlimExpr+` = 0 AND `+freeExpr+` = 1 THEN rbc.gross_credits ELSE 0 END), 0)
  FROM routed_billing_charges rbc
  `+holdsJoin+`
  JOIN effective_attributions ea
    ON ea.referred_account_id = rbc.account_id
   AND ea.blocked_reason = ''
 WHERE rbc.funding = 'prepaid'
 GROUP BY ea.referrer_account_id`)
		if err != nil {
			return PartnerChannelOverview{}, fmt.Errorf("partner channel: routed spend: %w", err)
		}
		for rows.Next() {
			var ref string
			var total, stdPAYG, memberTier, legacyWS, unlimSpend, freeSpend int64
			if err := rows.Scan(&ref, &total, &stdPAYG, &memberTier, &legacyWS, &unlimSpend, &freeSpend); err != nil {
				rows.Close()
				return PartnerChannelOverview{}, err
			}
			out.RoutedSpendCredits += total
			out.StandardPAYGCredits += stdPAYG
			out.MemberTierCredits += memberTier
			out.LegacyWholesaleCredits += legacyWS
			out.UnlimitedSpendCredits += unlimSpend
			out.FreeAccessSpendCredits += freeSpend
			if acc, ok := byAccount[ref]; ok {
				acc.row.RoutedSpendCredits += total
				acc.row.StandardPAYGCredits += stdPAYG
				acc.row.MemberTierCredits += memberTier
				acc.row.LegacyWholesaleCredits += legacyWS
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return PartnerChannelOverview{}, err
		}
	}

	// Media prepaid spend.
	{
		rows, err := tx.QueryContext(ctx, effectiveAttrCTE+`
SELECT ea.referrer_account_id,
       COALESCE(SUM(mbc.gross_credits), 0)
  FROM media_billing_charges mbc
  JOIN effective_attributions ea
    ON ea.referred_account_id = mbc.account_id
   AND ea.blocked_reason = ''
 WHERE mbc.funding = 'prepaid'
 GROUP BY ea.referrer_account_id`)
		if err != nil {
			return PartnerChannelOverview{}, fmt.Errorf("partner channel: media spend: %w", err)
		}
		for rows.Next() {
			var ref string
			var media int64
			if err := rows.Scan(&ref, &media); err != nil {
				rows.Close()
				return PartnerChannelOverview{}, err
			}
			out.MediaSpendCredits += media
			if acc, ok := byAccount[ref]; ok {
				acc.row.MediaSpendCredits += media
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return PartnerChannelOverview{}, err
		}
	}

	// Assemble organic/self-serve affiliates leaderboard.
	affiliates := make([]PartnerChannelAffiliateRow, 0, len(byAccount))
	for _, acc := range byAccount {
		if acc.row.VerifiedClicks > 0 || acc.row.AttributedSignups > 0 || acc.row.BlockedSignups > 0 || acc.commissionRows > 0 {
			affiliates = append(affiliates, acc.row)
		}
	}
	sort.SliceStable(affiliates, func(i, j int) bool {
		ci, cj := affiliateCashValue(affiliates[i]), affiliateCashValue(affiliates[j])
		if cmp := ci.Cmp(cj); cmp != 0 {
			return cmp > 0
		}
		if affiliates[i].VerifiedClicks != affiliates[j].VerifiedClicks {
			return affiliates[i].VerifiedClicks > affiliates[j].VerifiedClicks
		}
		if affiliates[i].AttributedSignups != affiliates[j].AttributedSignups {
			return affiliates[i].AttributedSignups > affiliates[j].AttributedSignups
		}
		return affiliates[i].Code < affiliates[j].Code
	})
	out.AffiliatesTotal = len(affiliates)
	if len(affiliates) > PartnerChannelMaxAffiliates {
		out.AffiliatesTruncated = true
		affiliates = affiliates[:PartnerChannelMaxAffiliates]
	}
	out.Affiliates = affiliates

	// Wholesale & house-pool accounts (batched queries + memberDepositsTx/memberStatusAt).
	if len(wholesaleSpecs) > 0 {
		wsRows, err := loadPartnerChannelWholesaleTx(ctx, tx, wholesaleSpecs, hasKeyBudgets, hasPlanSubs, hasPromoCharges, hasUnlimitedAppliedCol, hasFreeAccessAppliedCol, now)
		if err != nil {
			return PartnerChannelOverview{}, err
		}
		out.WholesaleAccounts = wsRows
	}

	return out, nil
}

func loadPartnerChannelWholesaleTx(
	ctx context.Context,
	tx *sql.Tx,
	specs []PartnerWholesaleAccountSpec,
	hasKeyBudgets bool,
	hasPlanSubs bool,
	hasPromoCharges bool,
	hasUnlimitedAppliedCol bool,
	hasFreeAccessAppliedCol bool,
	now time.Time,
) ([]PartnerChannelWholesaleRow, error) {
	acctIDs := make([]string, len(specs))
	rowsByID := make(map[string]*PartnerChannelWholesaleRow, len(specs))
	out := make([]PartnerChannelWholesaleRow, len(specs))
	monthStart := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
	monthKey := monthStart.Format("2006-01")
	monthFrom := monthStart.Format("2006-01-02")
	monthTo := monthStart.AddDate(0, 1, 0).Format("2006-01-02")

	for i, sp := range specs {
		acctIDs[i] = sp.AccountID
		out[i] = PartnerChannelWholesaleRow{
			AccountID:  sp.AccountID,
			Label:      sp.Label,
			Notes:      sp.Notes,
			KeyBudgets: []PartnerChannelKeyBudget{},
			Rebate: PartnerChannelRebateStatus{
				Month:             monthKey,
				RebateModel:       sp.RebateModel,
				MinMonthlyCredits: sp.RebateMinMonthlyCredits,
				RebateBps:         sp.RebateBps,
			},
		}
		rowsByID[sp.AccountID] = &out[i]
	}

	ph := inPlaceholders(len(acctIDs))
	args := toAnySlice(acctIDs)

	// prepaid_balances
	{
		rows, err := tx.QueryContext(ctx, `SELECT account_id, paid_credits, spent_credits FROM prepaid_balances WHERE account_id IN (`+ph+`)`, args...)
		if err != nil {
			return nil, fmt.Errorf("partner channel: wholesale balances: %w", err)
		}
		for rows.Next() {
			var id string
			var paid, spent int64
			if err := rows.Scan(&id, &paid, &spent); err != nil {
				rows.Close()
				return nil, err
			}
			r := rowsByID[id]
			if r == nil {
				continue
			}
			r.Found = true
			r.PaidCredits = paid
			r.SpentCredits = spent
			r.RemainingCredits = max(paid-spent, 0)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}

	// promo_credit_balances
	{
		rows, err := tx.QueryContext(ctx, `SELECT account_id, granted_credits, spent_credits FROM promo_credit_balances WHERE account_id IN (`+ph+`)`, args...)
		if err != nil {
			return nil, fmt.Errorf("partner channel: wholesale promo balances: %w", err)
		}
		for rows.Next() {
			var id string
			var granted, spent int64
			if err := rows.Scan(&id, &granted, &spent); err != nil {
				rows.Close()
				return nil, err
			}
			r := rowsByID[id]
			if r == nil {
				continue
			}
			r.Found = true
			r.PromoGrantedCredits = granted
			r.PromoSpentCredits = spent
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}

	// legacy plan_subscriptions
	if hasPlanSubs {
		rows, err := tx.QueryContext(ctx, `SELECT account_id, tier, status FROM plan_subscriptions WHERE account_id IN (`+ph+`)`, args...)
		if err != nil {
			return nil, fmt.Errorf("partner channel: wholesale plan_subscriptions: %w", err)
		}
		for rows.Next() {
			var id, tier, status string
			if err := rows.Scan(&id, &tier, &status); err != nil {
				rows.Close()
				return nil, err
			}
			r := rowsByID[id]
			if r == nil {
				continue
			}
			r.Found = true
			r.LegacyPlanTier = tier
			r.LegacyPlanStatus = status
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}

	// prepaid_key_budgets (explicitly omits spend_alert_webhook_url and spend_alert_signing_secret)
	if hasKeyBudgets {
		rows, err := tx.QueryContext(ctx, `
SELECT account_id, key_id, budget_credits, spent_credits, budget_interval, budget_period_start_utc
  FROM prepaid_key_budgets
 WHERE account_id IN (`+ph+`)
 ORDER BY account_id, key_id`, args...)
		if err != nil {
			return nil, fmt.Errorf("partner channel: wholesale key budgets: %w", err)
		}
		for rows.Next() {
			var id, keyID, interval, periodStart string
			var budget sql.NullInt64
			var spent int64
			if err := rows.Scan(&id, &keyID, &budget, &spent, &interval, &periodStart); err != nil {
				rows.Close()
				return nil, err
			}
			r := rowsByID[id]
			if r == nil {
				continue
			}
			var budgetPtr *int64
			if budget.Valid {
				v := budget.Int64
				budgetPtr = &v
			}
			r.Found = true
			r.KeyBudgets = append(r.KeyBudgets, PartnerChannelKeyBudget{
				KeyID:                keyID,
				BudgetCredits:        budgetPtr,
				SpentCredits:         spent,
				BudgetInterval:       interval,
				BudgetPeriodStartUTC: periodStart,
			})
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}

	// Current UTC month routed spend per account & canonical model, excluding
	// unlimited_applied and free_access_applied. Cash spend (for rebates) also
	// subtracts promo_credit_charges.promo_credits.
	monthRoutedByModel := make(map[string]map[string]int64, len(specs))
	monthRoutedCashTotal := make(map[string]int64, len(specs))
	monthArgs := append(append([]any{}, args...), monthFrom, monthTo)
	{
		var filterParts []string
		if hasUnlimitedAppliedCol {
			filterParts = append(filterParts, "rbc.unlimited_applied = 0")
		}
		if hasFreeAccessAppliedCol {
			filterParts = append(filterParts, "rbc.free_access_applied = 0")
		}
		extraWhere := ""
		if len(filterParts) > 0 {
			extraWhere = " AND " + strings.Join(filterParts, " AND ")
		}
		promoJoin := ""
		cashExpr := "rbc.gross_credits"
		if hasPromoCharges {
			promoJoin = `LEFT JOIN promo_credit_charges pcc ON pcc.account_id = rbc.account_id AND pcc.request_id = rbc.request_id AND pcc.source_type = 'routed'`
			cashExpr = `CASE WHEN rbc.gross_credits > COALESCE(pcc.promo_credits, 0) THEN rbc.gross_credits - COALESCE(pcc.promo_credits, 0) ELSE 0 END`
		}
		rows, err := tx.QueryContext(ctx, `
SELECT rbc.account_id, lower(rbc.model), lower(rbc.normalized_model),
       COALESCE(SUM(rbc.gross_credits), 0),
       COALESCE(SUM(`+cashExpr+`), 0)
  FROM routed_billing_charges rbc
  `+promoJoin+`
 WHERE rbc.account_id IN (`+ph+`)
   AND rbc.funding = 'prepaid'
   AND rbc.day >= ?
   AND rbc.day < ?`+extraWhere+`
 GROUP BY rbc.account_id, lower(rbc.model), lower(rbc.normalized_model)`, monthArgs...)
		if err != nil {
			return nil, fmt.Errorf("partner channel: wholesale routed spend: %w", err)
		}
		for rows.Next() {
			var id, rawModel, normModel string
			var grossCredits, cashCredits int64
			if err := rows.Scan(&id, &rawModel, &normModel, &grossCredits, &cashCredits); err != nil {
				rows.Close()
				return nil, err
			}
			r := rowsByID[id]
			if r == nil {
				continue
			}
			r.MonthRoutedSpendCredits += grossCredits
			monthRoutedCashTotal[id] += cashCredits
			if monthRoutedByModel[id] == nil {
				monthRoutedByModel[id] = map[string]int64{}
			}
			key := strings.ToLower(strings.TrimSpace(normModel))
			if key == "" {
				key = strings.ToLower(strings.TrimSpace(rawModel))
			}
			if norm := strings.ToLower(strings.TrimSpace(NormalizeModelKey(key))); norm != "" {
				key = norm
			}
			monthRoutedByModel[id][key] += cashCredits
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}

	// Current UTC month media spend per account & model; cash spend subtracts promo_credits.
	monthMediaByModel := make(map[string]map[string]int64, len(specs))
	monthMediaCashTotal := make(map[string]int64, len(specs))
	{
		promoJoin := ""
		cashExpr := "mbc.gross_credits"
		if hasPromoCharges {
			promoJoin = `LEFT JOIN promo_credit_charges pcc ON pcc.account_id = mbc.account_id AND pcc.request_id = mbc.request_id AND pcc.source_type = 'media'`
			cashExpr = `CASE WHEN mbc.gross_credits > COALESCE(pcc.promo_credits, 0) THEN mbc.gross_credits - COALESCE(pcc.promo_credits, 0) ELSE 0 END`
		}
		rows, err := tx.QueryContext(ctx, `
SELECT mbc.account_id, lower(mbc.model),
       COALESCE(SUM(mbc.gross_credits), 0),
       COALESCE(SUM(`+cashExpr+`), 0)
  FROM media_billing_charges mbc
  `+promoJoin+`
 WHERE mbc.account_id IN (`+ph+`)
   AND mbc.funding = 'prepaid'
   AND mbc.day >= ?
   AND mbc.day < ?
 GROUP BY mbc.account_id, lower(mbc.model)`, monthArgs...)
		if err != nil {
			return nil, fmt.Errorf("partner channel: wholesale media spend: %w", err)
		}
		for rows.Next() {
			var id, rawModel string
			var grossCredits, cashCredits int64
			if err := rows.Scan(&id, &rawModel, &grossCredits, &cashCredits); err != nil {
				rows.Close()
				return nil, err
			}
			r := rowsByID[id]
			if r == nil {
				continue
			}
			r.MonthMediaSpendCredits += grossCredits
			monthMediaCashTotal[id] += cashCredits
			if monthMediaByModel[id] == nil {
				monthMediaByModel[id] = map[string]int64{}
			}
			key := strings.ToLower(strings.TrimSpace(NormalizeModelKey(rawModel)))
			if key == "" {
				key = rawModel
			}
			monthMediaByModel[id][key] += cashCredits
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}

	// Rolling 30-day member tier + monthly rebate evaluation per tracked account (max 50).
	for i, sp := range specs {
		deposits, err := memberDepositsTx(ctx, tx, sp.AccountID, now)
		if err != nil {
			return nil, err
		}
		out[i].MemberTier = memberStatusAt(deposits, now)

		var eligible int64
		if sp.RebateModel == "" {
			eligible = monthRoutedCashTotal[sp.AccountID] + monthMediaCashTotal[sp.AccountID]
		} else {
			normKey := strings.ToLower(strings.TrimSpace(NormalizeModelKey(sp.RebateModel)))
			if normKey == "" {
				normKey = strings.ToLower(strings.TrimSpace(sp.RebateModel))
			}
			if m := monthRoutedByModel[sp.AccountID]; m != nil {
				eligible += m[normKey]
			}
			if m := monthMediaByModel[sp.AccountID]; m != nil {
				eligible += m[normKey]
			}
		}
		qualified := eligible > 0 && eligible >= sp.RebateMinMonthlyCredits && sp.RebateBps > 0
		out[i].Rebate.EligibleSpendCredits = eligible
		out[i].Rebate.Qualified = qualified
		if qualified {
			out[i].Rebate.EstimatedRebateCredits = rebateCredits(eligible, sp.RebateBps)
		}
	}

	return out, nil
}
