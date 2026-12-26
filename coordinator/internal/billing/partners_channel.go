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
)

const (
	// PartnerChannelMaxAffiliates caps the organic/self-serve affiliates leaderboard.
	PartnerChannelMaxAffiliates = 100
	// PartnerChannelMaxWholesaleAccounts caps tracked wholesale and house-pool accounts.
	PartnerChannelMaxWholesaleAccounts = 50
	// PartnerChannelMaxRebateBps caps monthly rebate basis points (50%).
	PartnerChannelMaxRebateBps = 5000
	// partnerChannelCreditsPerCent converts USD cents ($0.01) to micro-USD credits (10,000).
	partnerChannelCreditsPerCent int64 = 10_000
)

// ErrPartnerChannelInvalidWholesale is returned when tracked wholesale account
// specs fail validation or exceed PartnerChannelMaxWholesaleAccounts.
var ErrPartnerChannelInvalidWholesale = errors.New("partner channel: invalid wholesale account")

// ValidateWholesaleAccountID reports whether raw matches the safe account ID format.
func ValidateWholesaleAccountID(raw string) bool {
	return unlimitedAccountIDPattern.MatchString(raw)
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
	GeneratedAtUTC                string                       `json:"generated_at_utc"`
	VerifiedClicks                int64                        `json:"verified_clicks"`
	AttributedSignups             int                          `json:"attributed_signups"`
	BlockedSignups                int                          `json:"blocked_signups"`
	EnrolledPartnersCount         int                          `json:"enrolled_partners_count"`
	UniquePayingBuyers            int                          `json:"unique_paying_buyers"`
	CryptoPAYGCredits             int64                        `json:"crypto_payg_credits"`
	StripePAYGGrossCredits        int64                        `json:"stripe_payg_gross_credits"`
	StripePAYGRefundedCredits     int64                        `json:"stripe_payg_refunded_credits"`
	StripePAYGNetCredits          int64                        `json:"stripe_payg_net_credits"`
	UnlimitedTrialAccounts        int                          `json:"unlimited_trial_accounts"`
	UnlimitedActivePaidAccounts   int                          `json:"unlimited_active_paid_accounts"`
	UnlimitedTrialCents           int64                        `json:"unlimited_trial_cents"`
	UnlimitedSubscriptionCents    int64                        `json:"unlimited_subscription_cents"`
	RoutedSpendCredits            int64                        `json:"routed_spend_credits"`
	MediaSpendCredits             int64                        `json:"media_spend_credits"`
	StandardPAYGCredits           int64                        `json:"standard_payg_credits"`
	MemberTierCredits             int64                        `json:"member_tier_credits"`
	LegacyWholesaleCredits        int64                        `json:"legacy_wholesale_credits"`
	EligibleUSDCSpendCredits      int64                        `json:"eligible_usdc_spend_credits"`
	UnspentDepositCredits         int64                        `json:"unspent_deposit_credits"`
	PromoGrantedCredits           int64                        `json:"promo_granted_credits"`
	PromoSpentCredits             int64                        `json:"promo_spent_credits"`
	PromoBurnCredits              int64                        `json:"promo_burn_credits"`
	Commissions                   PartnerChannelCommissions    `json:"commissions"`
	MemberDiscountColumnAvailable bool                         `json:"member_discount_column_available"`
	Affiliates                    []PartnerChannelAffiliateRow `json:"affiliates"`
	WholesaleAccounts             []PartnerChannelWholesaleRow `json:"wholesale_accounts"`
}

func columnExistsQ(ctx context.Context, q allowanceDB, table, column string) (bool, error) {
	rows, err := q.QueryContext(ctx, "PRAGMA table_info("+table+")")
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
	seen := make(map[string]struct{}, len(specs))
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
	if len(out) > PartnerChannelMaxWholesaleAccounts {
		return nil, ErrPartnerChannelInvalidWholesale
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

// PartnerChannelSummary computes the full strictly read-only Partners &
// Affiliates channel rollup using batched aggregate SQL queries.
func (s *Store) PartnerChannelSummary(ctx context.Context, trackedWholesale []PartnerWholesaleAccountSpec, now time.Time) (PartnerChannelOverview, error) {
	now = utcNow(now)
	wholesaleSpecs, err := normalizeWholesaleSpecs(trackedWholesale)
	if err != nil {
		return PartnerChannelOverview{}, err
	}

	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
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
	out.MemberDiscountColumnAvailable = hasMemberDiscountCol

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

	// Affiliate profiles indexed by account_id and code.
	byAccount := map[string]*channelAffiliateAcc{}
	byCode := map[string]*channelAffiliateAcc{}
	{
		rows, err := tx.QueryContext(ctx, `SELECT account_id, code, is_vanity, created_at_utc FROM affiliate_profiles`)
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

	// Attributed vs blocked signups grouped by referrer.
	{
		rows, err := tx.QueryContext(ctx, `
SELECT referrer_account_id,
       COALESCE(SUM(CASE WHEN blocked_reason = '' THEN 1 ELSE 0 END), 0),
       COALESCE(SUM(CASE WHEN blocked_reason <> '' THEN 1 ELSE 0 END), 0)
  FROM affiliate_attributions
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

	// Crypto PAYG deposits: strictly status = 'credited' and excluding Stripe rows.
	{
		rows, err := tx.QueryContext(ctx, `
SELECT aa.referrer_account_id,
       COALESCE(SUM(p.amount_credits), 0)
  FROM prepaid_payments p
  JOIN affiliate_attributions aa
    ON aa.referred_account_id = p.account_id
   AND aa.blocked_reason = ''
 WHERE p.status = 'credited'
   AND lower(COALESCE(p.payer, '')) <> 'stripe'
   AND COALESCE(p.tx_hash, '') NOT LIKE 'stripe:%'
   AND COALESCE(p.nonce, '') NOT LIKE 'stripe:%'
   AND COALESCE(p.nonce, '') NOT LIKE 'tx:stripe:%'
 GROUP BY aa.referrer_account_id`)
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

	// Stripe PAYG deposits: read ONLY from prepaid_stripe_payments (never joined with prepaid_payments).
	{
		rows, err := tx.QueryContext(ctx, `
SELECT aa.referrer_account_id,
       COALESCE(SUM(sp.credited_credits), 0),
       COALESCE(SUM(sp.refunded_credits), 0),
       COALESCE(SUM(CASE WHEN sp.credited_credits > sp.refunded_credits THEN sp.credited_credits - sp.refunded_credits ELSE 0 END), 0)
  FROM prepaid_stripe_payments sp
  JOIN affiliate_attributions aa
    ON aa.referred_account_id = sp.account_id
   AND aa.blocked_reason = ''
 GROUP BY aa.referrer_account_id`)
		if err != nil {
			return PartnerChannelOverview{}, fmt.Errorf("partner channel: stripe deposits: %w", err)
		}
		for rows.Next() {
			var ref string
			var gross, refunded, net int64
			if err := rows.Scan(&ref, &gross, &refunded, &net); err != nil {
				rows.Close()
				return PartnerChannelOverview{}, err
			}
			out.StripePAYGGrossCredits += gross
			out.StripePAYGRefundedCredits += refunded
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

	// Unlimited invoice classification expressions.
	trialInvExpr := `i.amount_cents <= 100`
	paidInvExpr := `i.amount_cents > 100`
	if hasInvoiceKindCol {
		trialInvExpr = `(i.invoice_kind = 'trial' OR i.amount_cents <= 100)`
		paidInvExpr = `(i.invoice_kind <> 'trial' AND i.amount_cents > 100)`
	}

	// Unlimited trial vs paid invoice revenue (only charge_id > 0 settled invoices).
	{
		rows, err := tx.QueryContext(ctx, `
SELECT aa.referrer_account_id,
       COALESCE(SUM(CASE WHEN `+trialInvExpr+` THEN i.amount_cents ELSE 0 END), 0),
       COALESCE(SUM(CASE WHEN `+paidInvExpr+` THEN i.amount_cents ELSE 0 END), 0)
  FROM unlimited_subscription_invoices i
  JOIN affiliate_attributions aa
    ON aa.referred_account_id = i.account_id
   AND aa.blocked_reason = ''
 WHERE i.charge_id > 0
 GROUP BY aa.referrer_account_id`)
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

	// Unlimited accounts: active paid takes precedence over trial per account.
	{
		rows, err := tx.QueryContext(ctx, `
SELECT x.referrer_account_id,
       COALESCE(SUM(CASE WHEN x.is_active_paid = 1 THEN 1 ELSE 0 END), 0),
       COALESCE(SUM(CASE WHEN x.is_active_paid = 0 AND x.has_trial = 1 THEN 1 ELSE 0 END), 0)
  FROM (
    SELECT aa.referrer_account_id,
           acct.account_id,
           CASE WHEN EXISTS(
               SELECT 1 FROM unlimited_subscriptions u
                WHERE u.account_id = acct.account_id
                  AND u.status = 'active'
                  AND u.mode IN ('monthly','annual')
           ) THEN 1 ELSE 0 END AS is_active_paid,
           CASE WHEN EXISTS(
               SELECT 1 FROM unlimited_subscriptions u
                WHERE u.account_id = acct.account_id
                  AND u.mode = 'trial'
           ) OR EXISTS(
               SELECT 1 FROM unlimited_subscription_invoices i
                WHERE i.account_id = acct.account_id
                  AND i.charge_id > 0
                  AND `+trialInvExpr+`
           ) THEN 1 ELSE 0 END AS has_trial
      FROM (
        SELECT account_id FROM unlimited_subscriptions
        UNION
        SELECT account_id FROM unlimited_subscription_invoices WHERE charge_id > 0
      ) acct
      JOIN affiliate_attributions aa
        ON aa.referred_account_id = acct.account_id
       AND aa.blocked_reason = ''
  ) x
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

	// Unique paying buyers across crypto PAYG, net-positive Stripe PAYG, and paid Unlimited invoices.
	{
		rows, err := tx.QueryContext(ctx, `
SELECT referrer_account_id, COUNT(DISTINCT account_id)
  FROM (
    SELECT aa.referrer_account_id, p.account_id
      FROM prepaid_payments p
      JOIN affiliate_attributions aa
        ON aa.referred_account_id = p.account_id
       AND aa.blocked_reason = ''
     WHERE p.status = 'credited'
       AND lower(COALESCE(p.payer, '')) <> 'stripe'
       AND COALESCE(p.tx_hash, '') NOT LIKE 'stripe:%'
       AND COALESCE(p.nonce, '') NOT LIKE 'stripe:%'
       AND COALESCE(p.nonce, '') NOT LIKE 'tx:stripe:%'
    UNION
    SELECT aa.referrer_account_id, sp.account_id
      FROM prepaid_stripe_payments sp
      JOIN affiliate_attributions aa
        ON aa.referred_account_id = sp.account_id
       AND aa.blocked_reason = ''
     WHERE sp.credited_credits > sp.refunded_credits
    UNION
    SELECT aa.referrer_account_id, i.account_id
      FROM unlimited_subscription_invoices i
      JOIN affiliate_attributions aa
        ON aa.referred_account_id = i.account_id
       AND aa.blocked_reason = ''
     WHERE i.charge_id > 0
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
		rows, err := tx.QueryContext(ctx, `
SELECT aa.referrer_account_id,
       COALESCE(SUM(CASE WHEN pb.paid_credits > pb.spent_credits THEN pb.paid_credits - pb.spent_credits ELSE 0 END), 0)
  FROM prepaid_balances pb
  JOIN affiliate_attributions aa
    ON aa.referred_account_id = pb.account_id
   AND aa.blocked_reason = ''
 GROUP BY aa.referrer_account_id`)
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
		rows, err := tx.QueryContext(ctx, `
SELECT aa.referrer_account_id,
       COALESCE(SUM(pcb.granted_credits), 0),
       COALESCE(SUM(pcb.spent_credits), 0)
  FROM promo_credit_balances pcb
  JOIN affiliate_attributions aa
    ON aa.referred_account_id = pcb.account_id
   AND aa.blocked_reason = ''
 GROUP BY aa.referrer_account_id`)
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
		rows, err := tx.QueryContext(ctx, `
SELECT COALESCE(SUM(pcc.promo_credits), 0)
  FROM promo_credit_charges pcc
  JOIN affiliate_attributions aa
    ON aa.referred_account_id = pcc.account_id
   AND aa.blocked_reason = ''`)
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

	// Routed prepaid spend + #592 member_discount_bps vs legacy wholesale_applied split.
	{
		mdExpr := "0"
		if hasMemberDiscountCol {
			mdExpr = "COALESCE(rh.member_discount_bps, 0)"
		}
		unlimExpr := "0"
		if hasUnlimitedAppliedCol {
			unlimExpr = "rbc.unlimited_applied"
		}
		freeExpr := "0"
		if hasFreeAccessAppliedCol {
			freeExpr = "rbc.free_access_applied"
		}
		rows, err := tx.QueryContext(ctx, `
SELECT aa.referrer_account_id,
       COALESCE(SUM(rbc.gross_credits), 0),
       COALESCE(SUM(CASE WHEN rbc.wholesale_applied = 0 AND `+mdExpr+` = 0 AND `+unlimExpr+` = 0 AND `+freeExpr+` = 0 THEN rbc.gross_credits ELSE 0 END), 0),
       COALESCE(SUM(CASE WHEN `+mdExpr+` > 0 THEN rbc.gross_credits ELSE 0 END), 0),
       COALESCE(SUM(CASE WHEN rbc.wholesale_applied = 1 AND `+mdExpr+` = 0 THEN rbc.gross_credits ELSE 0 END), 0)
  FROM routed_billing_charges rbc
  LEFT JOIN routed_holds rh ON rh.hold_id = rbc.hold_id
  JOIN affiliate_attributions aa
    ON aa.referred_account_id = rbc.account_id
   AND aa.blocked_reason = ''
 WHERE rbc.funding = 'prepaid'
 GROUP BY aa.referrer_account_id`)
		if err != nil {
			return PartnerChannelOverview{}, fmt.Errorf("partner channel: routed spend: %w", err)
		}
		for rows.Next() {
			var ref string
			var total, stdPAYG, memberTier, legacyWS int64
			if err := rows.Scan(&ref, &total, &stdPAYG, &memberTier, &legacyWS); err != nil {
				rows.Close()
				return PartnerChannelOverview{}, err
			}
			out.RoutedSpendCredits += total
			out.StandardPAYGCredits += stdPAYG
			out.MemberTierCredits += memberTier
			out.LegacyWholesaleCredits += legacyWS
			if acc, ok := byAccount[ref]; ok {
				acc.row.RoutedSpendCredits += total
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
		rows, err := tx.QueryContext(ctx, `
SELECT aa.referrer_account_id,
       COALESCE(SUM(mbc.gross_credits), 0)
  FROM media_billing_charges mbc
  JOIN affiliate_attributions aa
    ON aa.referred_account_id = mbc.account_id
   AND aa.blocked_reason = ''
 WHERE mbc.funding = 'prepaid'
 GROUP BY aa.referrer_account_id`)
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
	if len(affiliates) > PartnerChannelMaxAffiliates {
		affiliates = affiliates[:PartnerChannelMaxAffiliates]
	}
	out.Affiliates = affiliates

	// Wholesale & house-pool accounts (batched queries + memberDepositsTx/memberStatusAt).
	if len(wholesaleSpecs) > 0 {
		wsRows, err := loadPartnerChannelWholesaleTx(ctx, tx, wholesaleSpecs, hasKeyBudgets, hasPlanSubs, now)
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
			var budgetPtr *int64
			if budget.Valid {
				v := budget.Int64
				budgetPtr = &v
			}
			r := rowsByID[id]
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

	// Current UTC month routed spend per account & normalized model.
	monthRoutedByModel := make(map[string]map[string]int64, len(specs))
	monthArgs := append(append([]any{}, args...), monthFrom, monthTo)
	{
		rows, err := tx.QueryContext(ctx, `
SELECT account_id, lower(model), lower(normalized_model), COALESCE(SUM(gross_credits), 0)
  FROM routed_billing_charges
 WHERE account_id IN (`+ph+`)
   AND funding = 'prepaid'
   AND day >= ?
   AND day < ?
 GROUP BY account_id, lower(model), lower(normalized_model)`, monthArgs...)
		if err != nil {
			return nil, fmt.Errorf("partner channel: wholesale routed spend: %w", err)
		}
		for rows.Next() {
			var id, rawModel, normModel string
			var credits int64
			if err := rows.Scan(&id, &rawModel, &normModel, &credits); err != nil {
				rows.Close()
				return nil, err
			}
			r := rowsByID[id]
			r.MonthRoutedSpendCredits += credits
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
			monthRoutedByModel[id][key] += credits
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}

	// Current UTC month media spend per account & model.
	monthMediaByModel := make(map[string]map[string]int64, len(specs))
	{
		rows, err := tx.QueryContext(ctx, `
SELECT account_id, lower(model), COALESCE(SUM(gross_credits), 0)
  FROM media_billing_charges
 WHERE account_id IN (`+ph+`)
   AND funding = 'prepaid'
   AND day >= ?
   AND day < ?
 GROUP BY account_id, lower(model)`, monthArgs...)
		if err != nil {
			return nil, fmt.Errorf("partner channel: wholesale media spend: %w", err)
		}
		for rows.Next() {
			var id, rawModel string
			var credits int64
			if err := rows.Scan(&id, &rawModel, &credits); err != nil {
				rows.Close()
				return nil, err
			}
			r := rowsByID[id]
			r.MonthMediaSpendCredits += credits
			if monthMediaByModel[id] == nil {
				monthMediaByModel[id] = map[string]int64{}
			}
			key := strings.ToLower(strings.TrimSpace(NormalizeModelKey(rawModel)))
			if key == "" {
				key = rawModel
			}
			monthMediaByModel[id][key] += credits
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
			eligible = out[i].MonthRoutedSpendCredits + out[i].MonthMediaSpendCredits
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
