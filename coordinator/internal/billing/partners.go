package billing

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"
)

// Resale partners. A partner is an account we pay a share of
// the paid Unlimited invoices of the end users it sends to us. Its link is the
// ordinary first-touch ?ref=<code>, so its code is also its affiliate code
// (reserved in affiliate_profiles). Money and customers flow through us: every
// end user pays us and owns a Malibu account.
//
// partners holds the operator-set terms. partner_attributions ties an end-user
// account to at most one partner, once, with the share in force at that time;
// it is derived from affiliate_attributions (link) and the referral_code on
// the account's Unlimited subscriptions (checkout) by
// ReconcilePartnerAttributions. The statement is computed from invoices and
// revocations on every read, so it is idempotent and never drifts; only payouts
// are stored, append-only.
const partnerSchema = `
CREATE TABLE IF NOT EXISTS partners (
    code TEXT PRIMARY KEY,
    account_id TEXT NOT NULL UNIQUE,
    unlimited_share_bps INTEGER NOT NULL CHECK(unlimited_share_bps BETWEEN 0 AND 5000),
    attribution_term_days INTEGER NOT NULL CHECK(attribution_term_days BETWEEN 1 AND 1095),
    enabled INTEGER NOT NULL DEFAULT 1 CHECK(enabled IN (0,1)),
    notes TEXT NOT NULL DEFAULT '',
    enabled_since_utc TEXT NOT NULL DEFAULT '',
    created_at_utc TEXT NOT NULL,
    updated_at_utc TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS partner_attributions (
    account_id TEXT PRIMARY KEY,
    partner_code TEXT NOT NULL REFERENCES partners(code),
    source TEXT NOT NULL CHECK(source IN ('link','checkout')),
    share_bps INTEGER NOT NULL CHECK(share_bps BETWEEN 0 AND 5000),
    attributed_at_utc TEXT NOT NULL,
    expires_at_utc TEXT NOT NULL,
    blocked_reason TEXT NOT NULL DEFAULT '',
    created_at_utc TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_partner_attributions_code ON partner_attributions(partner_code);
CREATE TRIGGER IF NOT EXISTS partner_attributions_no_update
BEFORE UPDATE ON partner_attributions BEGIN SELECT RAISE(ABORT, 'partner_attributions is append-only'); END;
CREATE TRIGGER IF NOT EXISTS partner_attributions_no_delete
BEFORE DELETE ON partner_attributions BEGIN SELECT RAISE(ABORT, 'partner_attributions is append-only'); END;
CREATE TABLE IF NOT EXISTS partner_payouts (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    partner_code TEXT NOT NULL REFERENCES partners(code),
    month TEXT NOT NULL,
    amount_cents INTEGER NOT NULL CHECK(amount_cents > 0),
    reference TEXT NOT NULL,
    created_at_utc TEXT NOT NULL,
    UNIQUE(partner_code, month)
);
CREATE TRIGGER IF NOT EXISTS partner_payouts_no_update
BEFORE UPDATE ON partner_payouts BEGIN SELECT RAISE(ABORT, 'partner_payouts is append-only'); END;
CREATE TRIGGER IF NOT EXISTS partner_payouts_no_delete
BEFORE DELETE ON partner_payouts BEGIN SELECT RAISE(ABORT, 'partner_payouts is append-only'); END;
`

const (
	// PartnerMaxShareBps caps a partner's share of a paid invoice (50%).
	PartnerMaxShareBps = 5000
	// PartnerMaxTermDays caps how long an attribution earns a share.
	PartnerMaxTermDays = 1095

	partnerBlockedPriorUnlimitedFee = "prior_unlimited_fee"
	partnerBlockedPriorDeposit      = "prior_deposit"
	partnerBlockedOtherReferrer     = "other_referrer"
	partnerMonthFmt                 = "2006-01"
)

var (
	ErrPartnerInvalid       = errors.New("partner: invalid input")
	ErrPartnerNotFound      = errors.New("partner: not found")
	ErrPartnerExists        = errors.New("partner: code or account already has a partner record")
	ErrPartnerCodeTaken     = errors.New("partner: code is held by another account")
	ErrPartnerHasVanityCode = errors.New("partner: account already has a different vanity referral code")
	ErrPartnerDisabled      = errors.New("partner: disabled")
	ErrPartnerPayoutExists  = errors.New("partner: payout for that month is already recorded")
	ErrPartnerNotPayable    = errors.New("partner: month is not payable yet or amount exceeds the balance due")

	// generated default affiliate codes; a partner code must never look like one.
	partnerGeneratedCodePattern = regexp.MustCompile(`^mb[0-9a-f]{8}$`)
	partnerMonthPattern         = regexp.MustCompile(`^[0-9]{4}-(0[1-9]|1[0-2])$`)
	partnerReferencePattern     = regexp.MustCompile(`^[A-Za-z0-9 _.:#/-]{1,128}$`)
)

// Partner is one operator-set partner record.
type Partner struct {
	Code                string `json:"code"`
	AccountID           string `json:"account_id"`
	UnlimitedShareBps   int    `json:"unlimited_share_bps"`
	AttributionTermDays int    `json:"attribution_term_days"`
	Enabled             bool   `json:"enabled"`
	Notes               string `json:"notes"`
	EnabledSinceUTC     string `json:"enabled_since_utc"`
	CreatedAtUTC        string `json:"created_at_utc"`
	UpdatedAtUTC        string `json:"updated_at_utc"`
}

// PartnerUpdate carries the fields an operator may change; nil keeps a field.
// The code and the partner account never change.
type PartnerUpdate struct {
	UnlimitedShareBps   *int
	AttributionTermDays *int
	Enabled             *bool
	Notes               *string
}

// partnerIndexSchema indexes existing billing tables for the statement. It
// runs only when the partner program is enabled, so a deploy with the flag off
// adds nothing to those tables.
const partnerIndexSchema = `
CREATE INDEX IF NOT EXISTS idx_unlimited_sub_invoices_account ON unlimited_subscription_invoices(account_id);
CREATE INDEX IF NOT EXISTS idx_prepaid_stripe_events_pi ON prepaid_stripe_events(payment_intent_id) WHERE payment_intent_id <> '';
CREATE INDEX IF NOT EXISTS idx_prepaid_stripe_disputes_pi ON prepaid_stripe_disputes(payment_intent_id);
`

// EnsurePartnerIndexes creates the statement's indexes on existing billing
// tables; called once at startup when partners.enabled.
func (s *Store) EnsurePartnerIndexes(ctx context.Context) error {
	if _, err := s.db.ExecContext(ctx, partnerIndexSchema); err != nil {
		return fmt.Errorf("partner indexes: %w", err)
	}
	return nil
}

func (s *Store) ensurePartnerTables(ctx context.Context) error {
	if _, err := s.db.ExecContext(ctx, partnerSchema); err != nil {
		return fmt.Errorf("partner schema: %w", err)
	}
	return nil
}

func validPartnerTerms(bps, termDays int, notes string) bool {
	return bps >= 0 && bps <= PartnerMaxShareBps && termDays >= 1 && termDays <= PartnerMaxTermDays && len(notes) <= 500
}

// NormalizePartnerCode applies the affiliate code rules (3-32 characters,
// [a-z0-9_-], what the Console keeps) and refuses codes shaped like generated
// default affiliate codes.
func NormalizePartnerCode(raw string) (string, error) {
	code, err := NormalizeReferralCode(raw)
	if err != nil || partnerGeneratedCodePattern.MatchString(code) {
		return "", ErrPartnerInvalid
	}
	return code, nil
}

// CreatePartner records a partner and reserves its code as the partner
// account's affiliate code, so ?ref=<code> resolves to the partner and no
// other account can hold or claim it.
func (s *Store) CreatePartner(ctx context.Context, in Partner, now time.Time) (Partner, error) {
	now = utcNow(now)
	code, err := NormalizePartnerCode(in.Code)
	in.AccountID, in.Notes = strings.TrimSpace(in.AccountID), strings.TrimSpace(in.Notes)
	if err != nil || !unlimitedAccountIDPattern.MatchString(in.AccountID) || !validPartnerTerms(in.UnlimitedShareBps, in.AttributionTermDays, in.Notes) {
		return Partner{}, ErrPartnerInvalid
	}
	in.Code = code
	stamp := now.Format(time.RFC3339Nano)
	err = s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		if dup, err := hasRow(ctx, conn, "partner dup", `SELECT EXISTS(SELECT 1 FROM partners WHERE code=?1 OR account_id=?2)`, code, in.AccountID); err != nil {
			return err
		} else if dup {
			return ErrPartnerExists
		}
		var owner string
		err := conn.QueryRowContext(ctx, `SELECT account_id FROM affiliate_profiles WHERE code=?`, code).Scan(&owner)
		switch {
		case err == nil && owner != in.AccountID:
			return ErrPartnerCodeTaken
		case err != nil && !errors.Is(err, sql.ErrNoRows):
			return fmt.Errorf("partner: code owner: %w", err)
		}
		// Never free a vanity code the account already hands out: links in
		// circulation would resolve to whoever claims it next.
		if other, err := hasRow(ctx, conn, "partner vanity", `SELECT EXISTS(SELECT 1 FROM affiliate_profiles WHERE account_id=?1 AND is_vanity=1 AND code<>?2)`, in.AccountID, code); err != nil {
			return err
		} else if other {
			return ErrPartnerHasVanityCode
		}
		if _, err := conn.ExecContext(ctx, `
INSERT INTO affiliate_profiles (account_id, code, is_vanity, created_at_utc, updated_at_utc)
VALUES (?1, ?2, 1, ?3, ?3)
ON CONFLICT(account_id) DO UPDATE SET code=excluded.code, is_vanity=1, updated_at_utc=excluded.updated_at_utc`,
			in.AccountID, code, stamp); err != nil {
			return fmt.Errorf("partner: reserve code: %w", err)
		}
		enabled := 0
		if in.Enabled {
			enabled = 1
		}
		since := ""
		if in.Enabled {
			since = stamp
		}
		_, err = conn.ExecContext(ctx, `INSERT INTO partners (code,account_id,unlimited_share_bps,attribution_term_days,enabled,notes,enabled_since_utc,created_at_utc,updated_at_utc) VALUES (?,?,?,?,?,?,?,?,?)`,
			code, in.AccountID, in.UnlimitedShareBps, in.AttributionTermDays, enabled, in.Notes, since, stamp, stamp)
		if err != nil {
			return fmt.Errorf("partner: insert: %w", err)
		}
		return nil
	})
	if err != nil {
		return Partner{}, err
	}
	return s.GetPartner(ctx, code)
}

// UpdatePartner changes a partner's terms. A new share or term applies to
// attributions made afterwards; existing attributions keep theirs.
func (s *Store) UpdatePartner(ctx context.Context, code string, in PartnerUpdate, now time.Time) (Partner, error) {
	now = utcNow(now)
	err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		cur, err := getPartnerQ(ctx, conn, code)
		if err != nil {
			return err
		}
		if in.UnlimitedShareBps != nil {
			cur.UnlimitedShareBps = *in.UnlimitedShareBps
		}
		if in.AttributionTermDays != nil {
			cur.AttributionTermDays = *in.AttributionTermDays
		}
		if in.Enabled != nil {
			if *in.Enabled && !cur.Enabled {
				cur.EnabledSinceUTC = now.Format(time.RFC3339Nano)
			}
			cur.Enabled = *in.Enabled
		}
		if in.Notes != nil {
			cur.Notes = strings.TrimSpace(*in.Notes)
		}
		if !validPartnerTerms(cur.UnlimitedShareBps, cur.AttributionTermDays, cur.Notes) {
			return ErrPartnerInvalid
		}
		enabled := 0
		if cur.Enabled {
			enabled = 1
		}
		if _, err := conn.ExecContext(ctx, `UPDATE partners SET unlimited_share_bps=?, attribution_term_days=?, enabled=?, notes=?, enabled_since_utc=?, updated_at_utc=? WHERE code=?`,
			cur.UnlimitedShareBps, cur.AttributionTermDays, enabled, cur.Notes, cur.EnabledSinceUTC, now.Format(time.RFC3339Nano), cur.Code); err != nil {
			return fmt.Errorf("partner: update: %w", err)
		}
		return nil
	})
	if err != nil {
		return Partner{}, err
	}
	return s.GetPartner(ctx, code)
}

const partnerCols = `code,account_id,unlimited_share_bps,attribution_term_days,enabled,notes,enabled_since_utc,created_at_utc,updated_at_utc`

func scanPartner(row interface{ Scan(...any) error }) (Partner, error) {
	var p Partner
	var en int
	err := row.Scan(&p.Code, &p.AccountID, &p.UnlimitedShareBps, &p.AttributionTermDays, &en, &p.Notes, &p.EnabledSinceUTC, &p.CreatedAtUTC, &p.UpdatedAtUTC)
	p.Enabled = en == 1
	return p, err
}

// GetPartner returns one partner by code.
func (s *Store) GetPartner(ctx context.Context, code string) (Partner, error) {
	return getPartnerQ(ctx, s.db, code)
}

func getPartnerQ(ctx context.Context, q allowanceDB, code string) (Partner, error) {
	code = strings.ToLower(strings.TrimSpace(code))
	p, err := scanPartner(q.QueryRowContext(ctx, `SELECT `+partnerCols+` FROM partners WHERE code=?`, code))
	if errors.Is(err, sql.ErrNoRows) {
		return Partner{}, ErrPartnerNotFound
	}
	if err != nil {
		return Partner{}, fmt.Errorf("partner: get: %w", err)
	}
	return p, nil
}

// ListPartners returns every partner, oldest first.
func (s *Store) ListPartners(ctx context.Context) ([]Partner, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+partnerCols+` FROM partners ORDER BY created_at_utc, code`)
	if err != nil {
		return nil, fmt.Errorf("partner: list: %w", err)
	}
	defer rows.Close()
	out := []Partner{}
	for rows.Next() {
		p, err := scanPartner(rows)
		if err != nil {
			return nil, fmt.Errorf("partner: list scan: %w", err)
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// partnerHoldsAffiliateCodeTx reports whether accountID is a partner account
// or code is a partner code; such affiliate codes never change by self-serve.
func partnerHoldsAffiliateCodeTx(ctx context.Context, q allowanceDB, accountID, code string) (bool, error) {
	return hasRow(ctx, q, "partner code hold", `SELECT EXISTS(SELECT 1 FROM partners WHERE account_id=?1 OR code=?2)`, accountID, code)
}

type partnerCandidate struct {
	account, code, source string
	at                    time.Time
}

func parseStamp(s string) (time.Time, bool) {
	t, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(s))
	if err != nil {
		return time.Time{}, false
	}
	return t.UTC(), true
}

// PartnerReconcileResult counts what one reconcile pass wrote.
type PartnerReconcileResult struct {
	Attributed int `json:"attributed"`
	Blocked    int `json:"blocked"`
}

// ReconcilePartnerAttributions attributes end-user accounts to enabled
// partners. An account is attributed once (first touch across all partners
// wins, by time) from an unblocked affiliate attribution to the partner
// account (link) or the referral_code of one of its Unlimited subscriptions
// (checkout). It is recorded blocked, earning nothing, when it is the partner
// itself or shares its GitHub identity or a wallet, or when it paid an
// Unlimited fee before the attribution time. Rows never change afterwards.
// Paid Unlimited checkouts record no card fingerprint (only trials do), so a
// partner paying for its own alt accounts with one card is not caught here;
// the operator reviews every payout by hand. A code typed at checkout also
// cannot claim an account that already deposited or has another referrer.
// Accounts whose first touch belongs to a disabled partner stay unattributed
// until it is enabled, and an attribution never starts before the partner was
// last enabled.
// Timestamps are compared after parsing, so it does not matter when it runs.
func (s *Store) ReconcilePartnerAttributions(ctx context.Context, now time.Time) (PartnerReconcileResult, error) {
	now = utcNow(now)
	var res PartnerReconcileResult
	err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		res = PartnerReconcileResult{}
		partners := map[string]Partner{}
		byAccount := map[string]string{}
		rows, err := conn.QueryContext(ctx, `SELECT `+partnerCols+` FROM partners`)
		if err != nil {
			return fmt.Errorf("partner: reconcile list: %w", err)
		}
		for rows.Next() {
			p, err := scanPartner(rows)
			if err != nil {
				rows.Close()
				return err
			}
			partners[p.Code], byAccount[p.AccountID] = p, p.Code
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		if len(partners) == 0 {
			return nil
		}
		best := map[string]partnerCandidate{}
		offer := func(c partnerCandidate) {
			if cur, ok := best[c.account]; !ok || c.at.Before(cur.at) || (c.at.Equal(cur.at) && c.code < cur.code) {
				best[c.account] = c
			}
		}
		lr, err := conn.QueryContext(ctx, `
SELECT aa.referred_account_id, aa.referrer_account_id, aa.attributed_at_utc
  FROM affiliate_attributions aa
  JOIN partners p ON p.account_id = aa.referrer_account_id
 WHERE aa.blocked_reason = ''
   AND NOT EXISTS (SELECT 1 FROM partner_attributions pa WHERE pa.account_id = aa.referred_account_id)`)
		if err != nil {
			return fmt.Errorf("partner: link candidates: %w", err)
		}
		for lr.Next() {
			var acct, ref, at string
			if err := lr.Scan(&acct, &ref, &at); err != nil {
				lr.Close()
				return err
			}
			if t, ok := parseStamp(at); ok {
				offer(partnerCandidate{account: acct, code: byAccount[ref], source: "link", at: t})
			}
		}
		lr.Close()
		if err := lr.Err(); err != nil {
			return err
		}
		cr, err := conn.QueryContext(ctx, `
SELECT u.account_id, lower(u.referral_code), u.created_at_utc
  FROM unlimited_subscriptions u
  JOIN partners p ON p.code = lower(u.referral_code)
 WHERE u.referral_code <> ''
   AND NOT EXISTS (SELECT 1 FROM partner_attributions pa WHERE pa.account_id = u.account_id)`)
		if err != nil {
			return fmt.Errorf("partner: checkout candidates: %w", err)
		}
		for cr.Next() {
			var acct, code, at string
			if err := cr.Scan(&acct, &code, &at); err != nil {
				cr.Close()
				return err
			}
			if t, ok := parseStamp(at); ok {
				offer(partnerCandidate{account: acct, code: code, source: "checkout", at: t})
			}
		}
		cr.Close()
		if err := cr.Err(); err != nil {
			return err
		}
		accts := make([]string, 0, len(best))
		for a := range best {
			accts = append(accts, a)
		}
		sort.Strings(accts)
		stamp := now.Format(time.RFC3339Nano)
		for _, a := range accts {
			c := best[a]
			p := partners[c.code]
			if !p.Enabled {
				// First touch belongs to a disabled partner: attribute nobody
				// until it is enabled again.
				continue
			}
			// Earning starts no earlier than the partner was last enabled, so
			// neither old affiliate referrals nor touches while it was disabled
			// earn on invoices from before.
			since, ok := parseStamp(p.EnabledSinceUTC)
			if !ok {
				continue
			}
			if c.at.Before(since) {
				c.at = since
			}
			reason, err := partnerBlockReasonTx(ctx, conn, p.AccountID, a, c.source, c.at)
			if err != nil {
				return err
			}
			exp := c.at.Add(time.Duration(p.AttributionTermDays) * 24 * time.Hour)
			if _, err := conn.ExecContext(ctx, `INSERT INTO partner_attributions (account_id,partner_code,source,share_bps,attributed_at_utc,expires_at_utc,blocked_reason,created_at_utc) VALUES (?,?,?,?,?,?,?,?)`,
				a, p.Code, c.source, p.UnlimitedShareBps, c.at.Format(time.RFC3339Nano), exp.Format(time.RFC3339Nano), reason, stamp); err != nil {
				return fmt.Errorf("partner: insert attribution: %w", err)
			}
			if reason == "" {
				res.Attributed++
			} else {
				res.Blocked++
			}
		}
		return nil
	})
	return res, err
}

func partnerBlockReasonTx(ctx context.Context, conn *sql.Conn, partnerAccount, account, source string, at time.Time) (string, error) {
	reason, err := checkSelfReferralTx(ctx, conn, partnerAccount, account)
	if err != nil || reason != "" {
		return reason, err
	}
	if source == "checkout" {
		// A code typed at checkout must not claim an existing customer: the
		// link path refuses funded accounts, and so does this one.
		if other, err := hasRow(ctx, conn, "partner other affiliate", `SELECT EXISTS(SELECT 1 FROM affiliate_attributions WHERE referred_account_id = ?1 AND referrer_account_id <> ?2 AND blocked_reason = '')`, account, partnerAccount); err != nil {
			return "", err
		} else if other {
			return partnerBlockedOtherReferrer, nil
		}
		dr, err := conn.QueryContext(ctx, `
SELECT created_at_utc FROM prepaid_payments WHERE account_id = ?1 AND status = 'credited'
UNION ALL
SELECT created_at_utc FROM prepaid_stripe_payments WHERE account_id = ?1`, account)
		if err != nil {
			return "", fmt.Errorf("partner: prior deposits: %w", err)
		}
		for dr.Next() {
			var s string
			if err := dr.Scan(&s); err != nil {
				dr.Close()
				return "", err
			}
			if t, ok := parseStamp(s); !ok || t.Before(at) {
				dr.Close()
				return partnerBlockedPriorDeposit, nil
			}
		}
		dr.Close()
		if err := dr.Err(); err != nil {
			return "", err
		}
	}
	rows, err := conn.QueryContext(ctx, `SELECT created_at_utc FROM plan_fee_charges WHERE account_id = ?`, account)
	if err != nil {
		return "", fmt.Errorf("partner: prior fees: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return "", err
		}
		if t, ok := parseStamp(s); !ok || t.Before(at) {
			return partnerBlockedPriorUnlimitedFee, nil
		}
	}
	return "", rows.Err()
}

// PartnerStatementLine is one invoice share (positive) or the clawback of a
// share after a refund, dispute or operator revocation (negative).
type PartnerStatementLine struct {
	Kind        string `json:"kind"` // invoice | revocation
	AccountID   string `json:"account_id"`
	InvoiceID   string `json:"invoice_id"`
	AmountCents int64  `json:"amount_cents"`
	ShareBps    int    `json:"share_bps"`
	ShareCents  int64  `json:"share_cents"`
	At          string `json:"at"`
	Reason      string `json:"reason,omitempty"`
}

// PartnerStatementMonth totals one UTC month.
type PartnerStatementMonth struct {
	Month          string                 `json:"month"`
	Status         string                 `json:"status"` // open | pending | payable | paid
	PaidInvoices   int                    `json:"paid_invoices"`
	GrossCents     int64                  `json:"gross_cents"`
	ShareCents     int64                  `json:"share_cents"`
	Revocations    int                    `json:"revocations"`
	ClawbackCents  int64                  `json:"clawback_cents"`
	NetShareCents  int64                  `json:"net_share_cents"`
	PaidCents      int64                  `json:"paid_cents"`
	PayoutRef      string                 `json:"payout_reference,omitempty"`
	PayableFromUTC string                 `json:"payable_from_utc"`
	Lines          []PartnerStatementLine `json:"lines"`
}

// PartnerFunnel counts the partner's attributed accounts.
type PartnerFunnel struct {
	Attributed     int `json:"attributed"`
	Blocked        int `json:"blocked"`
	Trials         int `json:"trials"`
	PaidAccounts   int `json:"paid_accounts"`
	ActiveAccounts int `json:"active_accounts"`
}

// PartnerStatement is the whole statement of one partner.
type PartnerStatement struct {
	Partner           Partner                 `json:"partner"`
	GeneratedAtUTC    string                  `json:"generated_at_utc"`
	PayableAfterDays  int                     `json:"payable_after_days"`
	Funnel            PartnerFunnel           `json:"funnel"`
	Months            []PartnerStatementMonth `json:"months"`
	PayableCents      int64                   `json:"payable_cents"`
	PaidCents         int64                   `json:"paid_cents"`
	BalanceDueCents   int64                   `json:"balance_due_cents"`
	PendingShareCents int64                   `json:"pending_share_cents"`
}

func partnerShare(amount int64, bps int) int64 { return amount * int64(bps) / 10_000 }

type partnerInvoice struct {
	id, account, pi string
	charge          int64
	amount          int64
	bps             int
	at              time.Time
	voidAt          time.Time
	voidReason      string
}

func (inv *partnerInvoice) void(t time.Time, reason string) {
	if inv.voidAt.IsZero() || t.Before(inv.voidAt) {
		if t.Before(inv.at) {
			t = inv.at
		}
		inv.voidAt, inv.voidReason = t, reason
	}
}

// PartnerStatementFor computes the partner's statement from paid Unlimited
// invoices. A share is earned on each paid invoice (charge recorded, not the
// trial fee) of an unblocked attributed account dated inside its attribution
// term. The share is voided when the invoice's own payment is refunded or
// disputed (prepaid_stripe_events / prepaid_stripe_disputes by
// payment_intent_id, whenever it arrives) or an operator revokes the invoice's
// charge. A void books a clawback in the invoice's month while that month is
// unpaid, so a refunded share never becomes payable, and in the void's month
// once it has been paid. Accounts that now fail the self-referral check earn
// nothing. A month is payable payableAfterDays after it ends; months still
// open or pending with a negative net reduce the balance due at once.
func (s *Store) PartnerStatementFor(ctx context.Context, code string, payableAfterDays int, now time.Time) (PartnerStatement, error) {
	return partnerStatementQ(ctx, s.db, code, payableAfterDays, utcNow(now))
}

func partnerStatementQ(ctx context.Context, q allowanceDB, code string, payableAfterDays int, now time.Time) (PartnerStatement, error) {
	if payableAfterDays < 0 {
		payableAfterDays = 0
	}
	p, err := getPartnerQ(ctx, q, code)
	if err != nil {
		return PartnerStatement{}, err
	}
	st := PartnerStatement{Partner: p, GeneratedAtUTC: now.Format(time.RFC3339Nano), PayableAfterDays: payableAfterDays, Months: []PartnerStatementMonth{}}
	if err := partnerFunnelQ(ctx, q, p.Code, now, &st.Funnel); err != nil {
		return PartnerStatement{}, err
	}
	months := map[string]*PartnerStatementMonth{}
	month := func(t time.Time) *PartnerStatementMonth {
		k := t.Format(partnerMonthFmt)
		if m, ok := months[k]; ok {
			return m
		}
		start := time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, time.UTC)
		m := &PartnerStatementMonth{Month: k, Lines: []PartnerStatementLine{}, PayableFromUTC: start.AddDate(0, 1, payableAfterDays).Format(time.RFC3339)}
		months[k] = m
		return m
	}
	// Payouts first: they decide where a clawback is booked.
	paidAt := map[string]time.Time{}
	pr, err := q.QueryContext(ctx, `SELECT month, amount_cents, reference, created_at_utc FROM partner_payouts WHERE partner_code = ?`, p.Code)
	if err != nil {
		return PartnerStatement{}, fmt.Errorf("partner: statement payouts: %w", err)
	}
	for pr.Next() {
		var mk, ref, at string
		var amt int64
		if err := pr.Scan(&mk, &amt, &ref, &at); err != nil {
			pr.Close()
			return PartnerStatement{}, err
		}
		t, err := time.Parse(partnerMonthFmt, mk)
		if err != nil {
			continue
		}
		m := month(t)
		m.PaidCents += amt
		m.PayoutRef = ref
		st.PaidCents += amt
		if pt, ok := parseStamp(at); ok {
			paidAt[mk] = pt
		}
	}
	pr.Close()
	if err := pr.Err(); err != nil {
		return PartnerStatement{}, err
	}

	rows, err := q.QueryContext(ctx, `
SELECT i.stripe_invoice_id, i.account_id, i.payment_intent_id, i.charge_id, i.amount_cents, i.created_at_utc, a.share_bps, a.attributed_at_utc, a.expires_at_utc
  FROM partner_attributions a
  JOIN unlimited_subscription_invoices i ON i.account_id = a.account_id
 WHERE a.partner_code = ? AND a.blocked_reason = '' AND i.charge_id > 0 AND i.amount_cents > ?`, p.Code, UnlimitedTrialFeeCents)
	if err != nil {
		return PartnerStatement{}, fmt.Errorf("partner: statement invoices: %w", err)
	}
	invs := []*partnerInvoice{}
	// moved holds, per month, clawbacks of invoices from months already paid.
	moved := map[string]int64{}
	for rows.Next() {
		inv := &partnerInvoice{}
		var at, from, to string
		if err := rows.Scan(&inv.id, &inv.account, &inv.pi, &inv.charge, &inv.amount, &at, &inv.bps, &from, &to); err != nil {
			rows.Close()
			return PartnerStatement{}, err
		}
		t, ok1 := parseStamp(at)
		f, ok2 := parseStamp(from)
		e, ok3 := parseStamp(to)
		if !ok1 || !ok2 || !ok3 || t.Before(f) || !t.Before(e) {
			continue
		}
		inv.at = t
		invs = append(invs, inv)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return PartnerStatement{}, err
	}
	// Accounts that now share a GitHub identity or wallet with the partner
	// (a link or deposit added after attribution) earn nothing.
	selfRef := map[string]bool{}
	for _, inv := range invs {
		if _, seen := selfRef[inv.account]; seen {
			continue
		}
		reason, err := checkSelfReferralTx(ctx, q, p.AccountID, inv.account)
		if err != nil {
			return PartnerStatement{}, err
		}
		selfRef[inv.account] = reason != ""
	}
	for _, inv := range invs {
		if selfRef[inv.account] {
			continue
		}
		if inv.pi != "" {
			if err := partnerVoidsByPaymentQ(ctx, q, inv); err != nil {
				return PartnerStatement{}, err
			}
		}
		if err := partnerVoidsByOperatorQ(ctx, q, inv); err != nil {
			return PartnerStatement{}, err
		}
		share := partnerShare(inv.amount, inv.bps)
		m := month(inv.at)
		m.PaidInvoices++
		m.GrossCents += inv.amount
		m.ShareCents += share
		m.Lines = append(m.Lines, PartnerStatementLine{Kind: "invoice", AccountID: inv.account, InvoiceID: inv.id, AmountCents: inv.amount, ShareBps: inv.bps, ShareCents: share, At: inv.at.Format(time.RFC3339Nano)})
		if inv.voidAt.IsZero() {
			continue
		}
		cm := m
		if pt, paid := paidAt[m.Month]; paid && !inv.voidAt.Before(pt) {
			cm = month(inv.voidAt)
			if cm != m {
				moved[cm.Month] += share
			}
		}
		cm.Revocations++
		cm.ClawbackCents += share
		cm.Lines = append(cm.Lines, PartnerStatementLine{Kind: "revocation", AccountID: inv.account, InvoiceID: inv.id, AmountCents: inv.amount, ShareBps: inv.bps, ShareCents: -share, At: inv.voidAt.Format(time.RFC3339Nano), Reason: inv.voidReason})
	}
	keys := make([]string, 0, len(months))
	for k := range months {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	curMonth := now.Format(partnerMonthFmt)
	var owedBack int64
	for _, k := range keys {
		m := months[k]
		m.NetShareCents = m.ShareCents - m.ClawbackCents
		sort.SliceStable(m.Lines, func(i, j int) bool { return m.Lines[i].At < m.Lines[j].At })
		from, _ := time.Parse(time.RFC3339, m.PayableFromUTC)
		switch {
		case m.PaidCents > 0:
			m.Status = "paid"
			st.PayableCents += m.NetShareCents
		case k >= curMonth || now.Before(from):
			m.Status = "pending"
			if k >= curMonth {
				m.Status = "open"
			}
			st.PendingShareCents += m.NetShareCents
			// A clawback of an already-paid invoice is owed back at once; it
			// must not be offset by this month's not-yet-payable shares.
			owedBack += moved[k]
		default:
			m.Status = "payable"
			st.PayableCents += m.NetShareCents
		}
		st.Months = append(st.Months, *m)
	}
	st.BalanceDueCents = st.PayableCents - owedBack - st.PaidCents
	return st, nil
}

// partnerVoidsByOperatorQ voids inv when an operator revoked any fee row of
// the invoice (an annual invoice has twelve; its charge_id is the first).
func partnerVoidsByOperatorQ(ctx context.Context, q allowanceDB, inv *partnerInvoice) error {
	rows, err := q.QueryContext(ctx, `
SELECT r.created_at_utc, r.reason
  FROM plan_fee_revocations r
  JOIN plan_fee_charges c ON c.id = r.charge_id
 WHERE r.actor = 'operator' AND c.account_id = ?1
   AND (c.id = ?2 OR c.idempotency_key = 'stripe:' || ?3 OR substr(c.idempotency_key, 1, length('stripe:' || ?3 || ':')) = 'stripe:' || ?3 || ':')`,
		inv.account, inv.charge, inv.id)
	if err != nil {
		return fmt.Errorf("partner: statement revocations: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var at, reason string
		if err := rows.Scan(&at, &reason); err != nil {
			return err
		}
		if t, ok := parseStamp(at); ok {
			inv.void(t, reason)
		} else {
			inv.void(inv.at, reason)
		}
	}
	return rows.Err()
}

// partnerVoidsByPaymentQ voids inv when its own Stripe payment was refunded
// or disputed, however long after the paid period.
func partnerVoidsByPaymentQ(ctx context.Context, q allowanceDB, inv *partnerInvoice) error {
	rows, err := q.QueryContext(ctx, `
SELECT event_type, processed_at_utc FROM prepaid_stripe_events
 WHERE payment_intent_id = ?1 AND payment_intent_id <> '' AND event_type IN ('charge.refunded','charge.dispute.created')
UNION ALL
SELECT 'charge.dispute.created', created_at_utc FROM prepaid_stripe_disputes WHERE payment_intent_id = ?1`, inv.pi)
	if err != nil {
		return fmt.Errorf("partner: statement payment voids: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var typ, at string
		if err := rows.Scan(&typ, &at); err != nil {
			return err
		}
		reason := UnlimitedRevokeReasonStripeRefund
		if typ == "charge.dispute.created" {
			reason = "stripe_dispute"
		}
		if t, ok := parseStamp(at); ok {
			inv.void(t, reason)
		} else {
			inv.void(inv.at, reason)
		}
	}
	return rows.Err()
}

func partnerFunnelQ(ctx context.Context, q allowanceDB, code string, now time.Time, f *PartnerFunnel) error {
	return q.QueryRowContext(ctx, `
SELECT
  COALESCE(SUM(a.blocked_reason = ''), 0),
  COALESCE(SUM(a.blocked_reason <> ''), 0),
  COALESCE(SUM(a.blocked_reason = '' AND EXISTS(SELECT 1 FROM unlimited_subscriptions u WHERE u.account_id = a.account_id AND u.mode = 'trial')), 0),
  COALESCE(SUM(a.blocked_reason = '' AND EXISTS(SELECT 1 FROM unlimited_subscription_invoices i WHERE i.account_id = a.account_id AND i.charge_id > 0 AND i.amount_cents > ?2)), 0),
  COALESCE(SUM(a.blocked_reason = '' AND EXISTS(SELECT 1 FROM plan_fee_charges c WHERE c.account_id = a.account_id AND c.period_start_ms <= ?3 AND c.period_end_ms > ?3
       AND NOT EXISTS(SELECT 1 FROM plan_fee_revocations r WHERE r.charge_id = c.id))), 0)
  FROM partner_attributions a WHERE a.partner_code = ?1`, code, UnlimitedTrialFeeCents, now.UnixMilli()).
		Scan(&f.Attributed, &f.Blocked, &f.Trials, &f.PaidAccounts, &f.ActiveAccounts)
}

// RecordPartnerPayout records a manual payout settling one payable month. The
// amount must equal the month's net share, or the balance due if lower; each
// month is paid once.
func (s *Store) RecordPartnerPayout(ctx context.Context, code, month string, amountCents int64, reference string, payableAfterDays int, now time.Time) (PartnerStatement, error) {
	now = utcNow(now)
	month, reference = strings.TrimSpace(month), strings.TrimSpace(reference)
	if !partnerMonthPattern.MatchString(month) || amountCents <= 0 || !partnerReferencePattern.MatchString(reference) {
		return PartnerStatement{}, ErrPartnerInvalid
	}
	err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		st, err := partnerStatementQ(ctx, conn, code, payableAfterDays, now)
		if err != nil {
			return err
		}
		if !st.Partner.Enabled {
			return ErrPartnerDisabled
		}
		// A payout settles one payable month in full: its net share, or the
		// balance due if that is lower (clawbacks owed back). No partial or
		// combined payouts, so per-month status stays exact.
		var due int64 = -1
		for _, m := range st.Months {
			if m.Month == month {
				if m.Status == "paid" {
					return ErrPartnerPayoutExists
				}
				if m.Status == "payable" {
					due = min(m.NetShareCents, st.BalanceDueCents)
				}
			}
		}
		if due <= 0 || amountCents != due {
			return ErrPartnerNotPayable
		}
		if _, err := conn.ExecContext(ctx, `INSERT INTO partner_payouts (partner_code, month, amount_cents, reference, created_at_utc) VALUES (?,?,?,?,?)`,
			st.Partner.Code, month, amountCents, reference, now.Format(time.RFC3339Nano)); err != nil {
			return fmt.Errorf("partner: record payout: %w", err)
		}
		return nil
	})
	if err != nil {
		return PartnerStatement{}, err
	}
	return s.PartnerStatementFor(ctx, code, payableAfterDays, now)
}
