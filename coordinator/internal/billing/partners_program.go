package billing

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
	"strings"
	"time"
)

// PartnerProgramLinks are ready-to-use deep links carrying the account's code.
type PartnerProgramLinks struct {
	Home      string `json:"home"`
	Unlimited string `json:"unlimited"`
	Plans     string `json:"plans"`
	Balance   string `json:"balance"`
}

// PartnerProgramPAYGTerms summarizes live crypto PAYG affiliate terms.
type PartnerProgramPAYGTerms struct {
	Enabled              bool  `json:"enabled"`
	StarterFleetBps      int64 `json:"starter_fleet_bps"`
	StarterRoutedBps     int64 `json:"starter_routed_bps"`
	TierFleetBps         int64 `json:"tier_fleet_bps"`
	TierRoutedBps        int64 `json:"tier_routed_bps"`
	MaxNetMarginShareBps int64 `json:"max_net_margin_share_bps"`
	SettlementHoldDays   int   `json:"settlement_hold_days"`
}

// PartnerProgramMe is the privacy-safe /v1/affiliate/program/me payload.
type PartnerProgramMe struct {
	Code                string                  `json:"code"`
	Enabled             bool                    `json:"enabled"`
	UnlimitedShareBps   int                     `json:"unlimited_share_bps"`
	AttributionTermDays int                     `json:"attribution_term_days"`
	PayableAfterDays    int                     `json:"payable_after_days"`
	Links               PartnerProgramLinks     `json:"links"`
	PAYG                PartnerProgramPAYGTerms `json:"payg"`
	CreatedAtUTC        string                  `json:"created_at_utc"`
}

// PartnerProgramMonth is one privacy-safe monthly rollup (no per-invoice lines).
type PartnerProgramMonth struct {
	Month          string `json:"month"`
	Status         string `json:"status"`
	PaidInvoices   int    `json:"paid_invoices"`
	GrossCents     int64  `json:"gross_cents"`
	ShareCents     int64  `json:"share_cents"`
	Revocations    int    `json:"revocations"`
	ClawbackCents  int64  `json:"clawback_cents"`
	NetShareCents  int64  `json:"net_share_cents"`
	PaidCents      int64  `json:"paid_cents"`
	PayoutRef      string `json:"payout_reference,omitempty"`
	PayableFromUTC string `json:"payable_from_utc"`
}

// PartnerProgramPAYGSummary aggregates crypto PAYG affiliate_ledger rows.
type PartnerProgramPAYGSummary struct {
	Buyers            int   `json:"buyers"`
	GrossCredits      int64 `json:"gross_credits"`
	CommissionCredits int64 `json:"commission_credits"`
	PendingCredits    int64 `json:"pending_credits"`
	AvailableCredits  int64 `json:"available_credits"`
	PaidCredits       int64 `json:"paid_credits"`
}

// PartnerProgramSummaryFunnel combines clicks, attributions, and conversions.
type PartnerProgramSummaryFunnel struct {
	Clicks           int64          `json:"clicks"`
	Attributed       int            `json:"attributed"`
	Blocked          int            `json:"blocked"`
	PAYGBuyers       int            `json:"payg_buyers"`
	PlanBuyersByTier map[string]int `json:"plan_buyers_by_tier"`
	UnlimitedTrials  int            `json:"unlimited_trials"`
	UnlimitedPaid    int            `json:"unlimited_paid"`
	UnlimitedActive  int            `json:"unlimited_active"`
}

// PartnerProgramSummary is the privacy-safe lifetime /v1/affiliate/program/summary payload.
type PartnerProgramSummary struct {
	Code             string                      `json:"code"`
	GeneratedAtUTC   string                      `json:"generated_at_utc"`
	PayableAfterDays int                         `json:"payable_after_days"`
	Funnel           PartnerProgramSummaryFunnel `json:"funnel"`
	PAYGCrypto       PartnerProgramPAYGSummary   `json:"payg_crypto"`
	OpenCents        int64                       `json:"open_cents"`
	PendingCents     int64                       `json:"pending_cents"`
	PayableCents     int64                       `json:"payable_cents"`
	PaidCents        int64                       `json:"paid_cents"`
	BalanceDueCents  int64                       `json:"balance_due_cents"`
	Months           []PartnerProgramMonth       `json:"months"`
}

// PartnerProgramStatements is the privacy-safe /v1/affiliate/program/statements payload.
type PartnerProgramStatements struct {
	Code             string                `json:"code"`
	GeneratedAtUTC   string                `json:"generated_at_utc"`
	PayableAfterDays int                   `json:"payable_after_days"`
	OpenCents        int64                 `json:"open_cents"`
	PendingCents     int64                 `json:"pending_cents"`
	PayableCents     int64                 `json:"payable_cents"`
	PaidCents        int64                 `json:"paid_cents"`
	BalanceDueCents  int64                 `json:"balance_due_cents"`
	Months           []PartnerProgramMonth `json:"months"`
}

// PartnerProgramBucket is one UTC day or week bucket in the timeseries view.
type PartnerProgramBucket struct {
	Period                      string `json:"period"`
	Clicks                      int64  `json:"clicks"`
	Attributed                  int    `json:"attributed"`
	UnlimitedPaidInvoices       int    `json:"unlimited_paid_invoices"`
	UnlimitedGrossCents         int64  `json:"unlimited_gross_cents"`
	UnlimitedShareCents         int64  `json:"unlimited_share_cents"`
	PAYGCryptoGrossCredits      int64  `json:"payg_crypto_gross_credits"`
	PAYGCryptoCommissionCredits int64  `json:"payg_crypto_commission_credits"`
}

// PartnerProgramTimeseries is the privacy-safe /v1/affiliate/program/timeseries payload.
type PartnerProgramTimeseries struct {
	Code           string                 `json:"code"`
	GeneratedAtUTC string                 `json:"generated_at_utc"`
	Granularity    string                 `json:"granularity"`
	Days           int                    `json:"days"`
	Buckets        []PartnerProgramBucket `json:"buckets"`
}

func stripPartnerMonths(src []PartnerStatementMonth, monthFilter string) (months []PartnerProgramMonth, openCents, pendingCents int64) {
	months = []PartnerProgramMonth{}
	for _, m := range src {
		if m.Status == "open" {
			openCents += m.NetShareCents
		} else if m.Status == "pending" {
			pendingCents += m.NetShareCents
		}
		if monthFilter != "" && m.Month != monthFilter {
			continue
		}
		months = append(months, PartnerProgramMonth{
			Month:          m.Month,
			Status:         m.Status,
			PaidInvoices:   m.PaidInvoices,
			GrossCents:     m.GrossCents,
			ShareCents:     m.ShareCents,
			Revocations:    m.Revocations,
			ClawbackCents:  m.ClawbackCents,
			NetShareCents:  m.NetShareCents,
			PaidCents:      m.PaidCents,
			PayoutRef:      m.PayoutRef,
			PayableFromUTC: m.PayableFromUTC,
		})
	}
	return months, openCents, pendingCents
}

// PartnerProgramMeFor returns program terms and integration deep links for accountID.
func (s *Store) PartnerProgramMeFor(ctx context.Context, accountID string, payableAfterDays int) (PartnerProgramMe, error) {
	p, err := s.GetPartnerByAccountID(ctx, accountID)
	if err != nil {
		return PartnerProgramMe{}, err
	}
	if payableAfterDays < 0 {
		payableAfterDays = 0
	}
	acfg := s.AffiliateConfig()
	baseURL := strings.TrimRight(strings.TrimSpace(acfg.PublicBaseURL), "/")
	if baseURL == "" {
		baseURL = "https://malibu.tech"
	}
	ref := "?ref=" + p.Code
	return PartnerProgramMe{
		Code:                p.Code,
		Enabled:             p.Enabled,
		UnlimitedShareBps:   p.UnlimitedShareBps,
		AttributionTermDays: p.AttributionTermDays,
		PayableAfterDays:    payableAfterDays,
		Links: PartnerProgramLinks{
			Home:      baseURL + "/" + ref,
			Unlimited: baseURL + "/unlimited/" + ref,
			Plans:     baseURL + "/plans/" + ref,
			Balance:   baseURL + "/console/balance/" + ref,
		},
		PAYG: PartnerProgramPAYGTerms{
			Enabled:              acfg.Enabled,
			StarterFleetBps:      acfg.StarterFleetBps,
			StarterRoutedBps:     acfg.StarterRoutedBps,
			TierFleetBps:         acfg.PartnerFleetBps,
			TierRoutedBps:        acfg.PartnerRoutedBps,
			MaxNetMarginShareBps: acfg.MaxNetMarginShareBps,
			SettlementHoldDays:   acfg.SettlementHoldDays,
		},
		CreatedAtUTC: p.CreatedAtUTC,
	}, nil
}

// PartnerProgramSummaryFor returns privacy-safe lifetime funnel, PAYG crypto, and Unlimited rollups.
func (s *Store) PartnerProgramSummaryFor(ctx context.Context, accountID string, payableAfterDays int, now time.Time) (PartnerProgramSummary, error) {
	now = utcNow(now)
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return PartnerProgramSummary{}, fmt.Errorf("partner: begin summary tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	p, err := getPartnerByAccountQ(ctx, tx, accountID)
	if err != nil {
		return PartnerProgramSummary{}, err
	}
	selfRef, err := loadPartnerSelfRefSetTx(ctx, tx, p.AccountID)
	if err != nil {
		return PartnerProgramSummary{}, err
	}
	st, err := partnerStatementQ(ctx, tx, p.Code, payableAfterDays, now, true, selfRef)
	if err != nil {
		return PartnerProgramSummary{}, err
	}
	months, openCents, pendingCents := stripPartnerMonths(st.Months, "")
	var clicks int64
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(SUM(clicks), 0) FROM affiliate_click_counts WHERE `+accountClickCodes, p.Code, p.AccountID).Scan(&clicks); err != nil {
		return PartnerProgramSummary{}, fmt.Errorf("partner: program clicks: %w", err)
	}
	payg, err := partnerPAYGSummaryQ(ctx, tx, p.AccountID, selfRef)
	if err != nil {
		return PartnerProgramSummary{}, err
	}
	planTiers, err := partnerPlanBuyersByTierQ(ctx, tx, p.Code, selfRef)
	if err != nil {
		return PartnerProgramSummary{}, err
	}
	return PartnerProgramSummary{
		Code:             p.Code,
		GeneratedAtUTC:   st.GeneratedAtUTC,
		PayableAfterDays: st.PayableAfterDays,
		Funnel: PartnerProgramSummaryFunnel{
			Clicks:           clicks,
			Attributed:       st.Funnel.Attributed,
			Blocked:          st.Funnel.Blocked,
			PAYGBuyers:       payg.Buyers,
			PlanBuyersByTier: planTiers,
			UnlimitedTrials:  st.Funnel.Trials,
			UnlimitedPaid:    st.Funnel.PaidAccounts,
			UnlimitedActive:  st.Funnel.ActiveAccounts,
		},
		PAYGCrypto:      payg,
		OpenCents:       openCents,
		PendingCents:    pendingCents,
		PayableCents:    st.PayableCents,
		PaidCents:       st.PaidCents,
		BalanceDueCents: st.BalanceDueCents,
		Months:          months,
	}, nil
}

// PartnerProgramStatementsFor returns privacy-safe monthly rollups without invoice lines.
func (s *Store) PartnerProgramStatementsFor(ctx context.Context, accountID string, payableAfterDays int, monthFilter string, now time.Time) (PartnerProgramStatements, error) {
	now = utcNow(now)
	monthFilter = strings.TrimSpace(monthFilter)
	if monthFilter != "" && !partnerMonthPattern.MatchString(monthFilter) {
		return PartnerProgramStatements{}, ErrPartnerInvalid
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return PartnerProgramStatements{}, fmt.Errorf("partner: begin statements tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	p, err := getPartnerByAccountQ(ctx, tx, accountID)
	if err != nil {
		return PartnerProgramStatements{}, err
	}
	st, err := partnerStatementQ(ctx, tx, p.Code, payableAfterDays, now, false, nil)
	if err != nil {
		return PartnerProgramStatements{}, err
	}
	months, openCents, pendingCents := stripPartnerMonths(st.Months, monthFilter)
	return PartnerProgramStatements{
		Code:             p.Code,
		GeneratedAtUTC:   st.GeneratedAtUTC,
		PayableAfterDays: st.PayableAfterDays,
		OpenCents:        openCents,
		PendingCents:     pendingCents,
		PayableCents:     st.PayableCents,
		PaidCents:        st.PaidCents,
		BalanceDueCents:  st.BalanceDueCents,
		Months:           months,
	}, nil
}

func partnerPAYGSummaryQ(ctx context.Context, q allowanceDB, partnerAccount string, selfRef map[string]bool) (PartnerProgramPAYGSummary, error) {
	var out PartnerProgramPAYGSummary
	rows, err := q.QueryContext(ctx, `
SELECT
  l.referred_account_id,
  COALESCE(SUM(l.paid_spend_credits), 0),
  COALESCE(SUM(l.commission_credits), 0),
  COALESCE(SUM(CASE WHEN l.status = 'pending' THEN l.commission_credits ELSE 0 END), 0),
  COALESCE(SUM(CASE WHEN l.status = 'available' THEN l.commission_credits - l.settled_credits ELSE 0 END), 0),
  COALESCE(SUM(l.settled_credits), 0)
  FROM affiliate_ledger l
  LEFT JOIN affiliate_attributions aa ON aa.referred_account_id = l.referred_account_id
 WHERE l.referrer_account_id = ?
   AND l.status <> 'void'
   AND COALESCE(aa.blocked_reason, '') = ''
 GROUP BY l.referred_account_id`, partnerAccount)
	if err != nil {
		return PartnerProgramPAYGSummary{}, fmt.Errorf("partner: payg summary: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var acct string
		var gross, comm, pending, avail, paid int64
		if err := rows.Scan(&acct, &gross, &comm, &pending, &avail, &paid); err != nil {
			return PartnerProgramPAYGSummary{}, err
		}
		if selfRef[acct] {
			continue
		}
		out.Buyers++
		out.GrossCredits += gross
		out.CommissionCredits += comm
		out.PendingCredits += pending
		out.AvailableCredits += avail
		out.PaidCredits += paid
	}
	return out, rows.Err()
}

func partnerPlanBuyersByTierQ(ctx context.Context, q allowanceDB, code string, selfRef map[string]bool) (map[string]int, error) {
	out := map[string]int{"starter": 0, "builder": 0, "pro": 0, "max": 0}
	rows, err := q.QueryContext(ctx, `
SELECT pe.account_id, lower(pe.tier)
  FROM partner_attributions a
  JOIN plan_events pe ON pe.account_id = a.account_id
 WHERE a.partner_code = ?
   AND a.blocked_reason = ''
   AND pe.event_type IN ('subscribe','upgrade','renew')
 ORDER BY pe.id DESC`, code)
	if err != nil {
		return nil, fmt.Errorf("partner: plan buyers by tier: %w", err)
	}
	defer rows.Close()
	seen := map[string]bool{}
	for rows.Next() {
		var acct, tier string
		if err := rows.Scan(&acct, &tier); err != nil {
			return nil, err
		}
		if seen[acct] || selfRef[acct] {
			continue
		}
		seen[acct] = true
		if _, ok := out[tier]; ok {
			out[tier]++
		}
	}
	return out, rows.Err()
}

func partnerBucketKey(t time.Time, granularity string) string {
	t = t.UTC()
	if granularity == "week" {
		wd := int(t.Weekday())
		if wd == 0 {
			wd = 7
		}
		monday := time.Date(t.Year(), t.Month(), t.Day()-(wd-1), 0, 0, 0, 0, time.UTC)
		return monday.Format("2006-01-02")
	}
	return t.Format("2006-01-02")
}

// PartnerProgramTimeseriesFor returns privacy-safe daily or weekly aggregates
// for the last days UTC days (excluding blocked/self-ref/voided entries and
// uncompleted annual slices). Timeseries buckets reflect net-non-voided
// retroactive invoice activity by bucket date (so a later refund/dispute/revoke
// removes that slice from its historical bucket for trend charts), whereas
// /v1/affiliate/program/statements is the authoritative append-only clawback
// and payout ledger.
func (s *Store) PartnerProgramTimeseriesFor(ctx context.Context, accountID string, granularity string, days int, now time.Time) (PartnerProgramTimeseries, error) {
	now = utcNow(now)
	granularity = strings.ToLower(strings.TrimSpace(granularity))
	if granularity == "" {
		granularity = "day"
	}
	if granularity != "day" && granularity != "week" {
		return PartnerProgramTimeseries{}, ErrPartnerInvalid
	}
	if days == 0 {
		days = 30
	}
	if days < 1 || days > 365 {
		return PartnerProgramTimeseries{}, ErrPartnerInvalid
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return PartnerProgramTimeseries{}, fmt.Errorf("partner: begin timeseries tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	p, err := getPartnerByAccountQ(ctx, tx, accountID)
	if err != nil {
		return PartnerProgramTimeseries{}, err
	}
	selfRef, err := loadPartnerSelfRefSetTx(ctx, tx, p.AccountID)
	if err != nil {
		return PartnerProgramTimeseries{}, err
	}
	startDay := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC).AddDate(0, 0, -(days - 1))
	endDay := time.Date(now.Year(), now.Month(), now.Day(), 23, 59, 59, int(time.Second-time.Nanosecond), time.UTC)
	startStr := startDay.Format("2006-01-02")
	endStr := endDay.Format("2006-01-02")

	buckets := map[string]*PartnerProgramBucket{}
	bucket := func(t time.Time) *PartnerProgramBucket {
		k := partnerBucketKey(t, granularity)
		if b, ok := buckets[k]; ok {
			return b
		}
		b := &PartnerProgramBucket{Period: k}
		buckets[k] = b
		return b
	}
	inWindow := func(t time.Time) bool {
		t = t.UTC()
		return !t.Before(startDay) && !t.After(endDay)
	}

	// Clicks (affiliate_click_counts.day is YYYY-MM-DD).
	cr, err := tx.QueryContext(ctx, `SELECT day, clicks FROM affiliate_click_counts WHERE `+accountClickCodes+` AND day >= ?3 AND day <= ?4`,
		p.Code, p.AccountID, startStr, endStr)
	if err != nil {
		return PartnerProgramTimeseries{}, fmt.Errorf("partner: timeseries clicks: %w", err)
	}
	for cr.Next() {
		var day string
		var clicks int64
		if err := cr.Scan(&day, &clicks); err != nil {
			cr.Close()
			return PartnerProgramTimeseries{}, err
		}
		if t, err := time.Parse("2006-01-02", day); err == nil && inWindow(t) {
			bucket(t).Clicks += clicks
		}
	}
	cr.Close()
	if err := cr.Err(); err != nil {
		return PartnerProgramTimeseries{}, err
	}

	// Attributions (windowed in SQL, excluding blocked and self-referred accounts).
	ar, err := tx.QueryContext(ctx, `
SELECT account_id, attributed_at_utc FROM partner_attributions
 WHERE partner_code = ? AND blocked_reason = '' AND substr(attributed_at_utc, 1, 10) >= ? AND substr(attributed_at_utc, 1, 10) <= ?`,
		p.Code, startStr, endStr)
	if err != nil {
		return PartnerProgramTimeseries{}, fmt.Errorf("partner: timeseries attributions: %w", err)
	}
	for ar.Next() {
		var acct, at string
		if err := ar.Scan(&acct, &at); err != nil {
			ar.Close()
			return PartnerProgramTimeseries{}, err
		}
		if selfRef[acct] {
			continue
		}
		if t, ok := parseStamp(at); ok && inWindow(t) {
			bucket(t).Attributed++
		}
	}
	ar.Close()
	if err := ar.Err(); err != nil {
		return PartnerProgramTimeseries{}, err
	}

	// Unlimited net accrued invoice lines (skipping funnel calculation).
	st, err := partnerStatementQ(ctx, tx, p.Code, 0, now, false, selfRef)
	if err != nil {
		return PartnerProgramTimeseries{}, err
	}
	voidedIDs := map[string]bool{}
	for _, m := range st.Months {
		for _, ln := range m.Lines {
			if ln.Kind == "revocation" {
				voidedIDs[ln.InvoiceID] = true
			}
		}
	}
	for _, m := range st.Months {
		for _, ln := range m.Lines {
			if ln.Kind != "invoice" || voidedIDs[ln.InvoiceID] {
				continue
			}
			t, ok := parseStamp(ln.At)
			if !ok || !inWindow(t) {
				continue
			}
			b := bucket(t)
			b.UnlimitedPaidInvoices++
			b.UnlimitedGrossCents += ln.AmountCents
			b.UnlimitedShareCents += ln.ShareCents
		}
	}

	// Crypto PAYG commissions (windowed in SQL, non-void, unblocked, non-self-ref).
	lr, err := tx.QueryContext(ctx, `
SELECT l.referred_account_id, l.paid_spend_credits, l.commission_credits, l.accrued_at_utc
  FROM affiliate_ledger l
  LEFT JOIN affiliate_attributions aa ON aa.referred_account_id = l.referred_account_id
 WHERE l.referrer_account_id = ?
   AND l.status <> 'void'
   AND COALESCE(aa.blocked_reason, '') = ''
   AND substr(l.accrued_at_utc, 1, 10) >= ?
   AND substr(l.accrued_at_utc, 1, 10) <= ?`, p.AccountID, startStr, endStr)
	if err != nil {
		return PartnerProgramTimeseries{}, fmt.Errorf("partner: timeseries payg: %w", err)
	}
	for lr.Next() {
		var acct, at string
		var gross, commission int64
		if err := lr.Scan(&acct, &gross, &commission, &at); err != nil {
			lr.Close()
			return PartnerProgramTimeseries{}, err
		}
		if selfRef[acct] {
			continue
		}
		if t, ok := parseStamp(at); ok && inWindow(t) {
			b := bucket(t)
			b.PAYGCryptoGrossCredits += gross
			b.PAYGCryptoCommissionCredits += commission
		}
	}
	lr.Close()
	if err := lr.Err(); err != nil {
		return PartnerProgramTimeseries{}, err
	}

	keys := make([]string, 0, len(buckets))
	for k := range buckets {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]PartnerProgramBucket, 0, len(keys))
	for _, k := range keys {
		out = append(out, *buckets[k])
	}
	return PartnerProgramTimeseries{
		Code:           p.Code,
		GeneratedAtUTC: now.Format(time.RFC3339Nano),
		Granularity:    granularity,
		Days:           days,
		Buckets:        out,
	}, nil
}
