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
	ErrPartnerAccountClosed = errors.New("partner: account is closed")
	ErrPartnerNotFound      = errors.New("partner: not found")
	ErrPartnerExists        = errors.New("partner: code or account already has a partner record")
	ErrPartnerCodeTaken     = errors.New("partner: code is held by another account")
	ErrPartnerHasVanityCode = errors.New("partner: account already has a different vanity referral code")
	ErrPartnerDisabled      = errors.New("partner: disabled")
	ErrPartnerPayoutExists  = errors.New("partner: payout for that month is already recorded")
	ErrPartnerNotPayable    = errors.New("partner: month is not payable yet or amount exceeds the balance due")

	partnerMonthPattern     = regexp.MustCompile(`^[0-9]{4}-(0[1-9]|1[0-2])$`)
	partnerReferencePattern = regexp.MustCompile(`^[A-Za-z0-9 _.:#/-]{1,128}$`)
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
	if _, err := s.db.ExecContext(ctx, partnerSchema+partnerApplicationSchema); err != nil {
		return fmt.Errorf("partner schema: %w", err)
	}
	return nil
}

func validPartnerTerms(bps, termDays int, notes string) bool {
	return bps >= 0 && bps <= PartnerMaxShareBps && termDays >= 1 && termDays <= PartnerMaxTermDays && len(notes) <= 500
}

// NormalizePartnerCode applies the affiliate code rules (3-32 characters,
// [a-z0-9_-], what the Console keeps) and refuses codes shaped like generated
// default affiliate codes or the reserved "channel" and "applications" route
// segments. Only new partners and applications go through it, so existing rows
// are never broken during reads or attribution reconciliation.
func NormalizePartnerCode(raw string) (string, error) {
	code, err := NormalizeReferralCode(raw)
	if err != nil || code == "channel" || code == "applications" || generatedReferralCodePattern.MatchString(code) {
		return "", ErrPartnerInvalid
	}
	return code, nil
}

// CreatePartner records a partner and reserves its code as the partner
// account's affiliate code, so ?ref=<code> resolves to the partner and no
// other account can hold or claim it.
func (s *Store) CreatePartner(ctx context.Context, in Partner, now time.Time) (Partner, error) {
	var out Partner
	err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		var err error
		if out, err = createPartnerTx(ctx, conn, in, now); err != nil {
			return err
		}
		return closeApplicationOfEnrolledPartnerTx(ctx, conn, out, now)
	})
	if err != nil {
		return Partner{}, err
	}
	return out, nil
}

// createPartnerTx validates and records a partner in the caller's transaction.
func createPartnerTx(ctx context.Context, conn *sql.Conn, in Partner, now time.Time) (Partner, error) {
	code, err := NormalizePartnerCode(in.Code)
	in.AccountID, in.Notes = strings.TrimSpace(in.AccountID), strings.TrimSpace(in.Notes)
	if err != nil || !unlimitedAccountIDPattern.MatchString(in.AccountID) || !validPartnerTerms(in.UnlimitedShareBps, in.AttributionTermDays, in.Notes) {
		return Partner{}, ErrPartnerInvalid
	}
	if closed, err := hasRow(ctx, conn, "partner closed account", `SELECT EXISTS(SELECT 1 FROM account_closures WHERE account_id = ?)`, in.AccountID); err != nil {
		return Partner{}, err
	} else if closed {
		return Partner{}, ErrPartnerAccountClosed
	}
	stamp := utcNow(now).Format(time.RFC3339Nano)
	if dup, err := hasRow(ctx, conn, "partner dup", `SELECT EXISTS(SELECT 1 FROM partners WHERE code=?1 OR account_id=?2)`, code, in.AccountID); err != nil {
		return Partner{}, err
	} else if dup {
		return Partner{}, ErrPartnerExists
	}
	if owner, err := referralCodeOwnerQ(ctx, conn, code); err != nil {
		return Partner{}, err
	} else if owner != "" && owner != in.AccountID {
		return Partner{}, ErrPartnerCodeTaken
	}
	// Never free a vanity code the account already hands out: links in
	// circulation would resolve to whoever claims it next. A generated code
	// is kept as an alias instead, even when it is marked as vanity.
	if prof, found, err := loadAffiliateProfile(ctx, conn, in.AccountID); err != nil {
		return Partner{}, err
	} else if found && prof.IsVanity && prof.Code != code && !generatedReferralCodePattern.MatchString(prof.Code) {
		return Partner{}, ErrPartnerHasVanityCode
	}
	if err := retireGeneratedCodeTx(ctx, conn, in.AccountID, code, stamp); err != nil {
		return Partner{}, err
	}
	if _, err := conn.ExecContext(ctx, `
INSERT INTO affiliate_profiles (account_id, code, is_vanity, created_at_utc, updated_at_utc)
VALUES (?1, ?2, 1, ?3, ?3)
ON CONFLICT(account_id) DO UPDATE SET code=excluded.code, is_vanity=1, updated_at_utc=excluded.updated_at_utc`,
		in.AccountID, code, stamp); err != nil {
		return Partner{}, fmt.Errorf("partner: reserve code: %w", err)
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
		return Partner{}, fmt.Errorf("partner: insert: %w", err)
	}
	return getPartnerQ(ctx, conn, code)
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
		return closeApplicationOfEnrolledPartnerTx(ctx, conn, cur, now)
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

// GetPartnerByAccountID returns the partner record owned by accountID.
func (s *Store) GetPartnerByAccountID(ctx context.Context, accountID string) (Partner, error) {
	return getPartnerByAccountQ(ctx, s.db, accountID)
}

func getPartnerByAccountQ(ctx context.Context, q allowanceDB, accountID string) (Partner, error) {
	accountID = strings.TrimSpace(accountID)
	if accountID == "" {
		return Partner{}, ErrPartnerNotFound
	}
	p, err := scanPartner(q.QueryRowContext(ctx, `SELECT `+partnerCols+` FROM partners WHERE account_id=?`, accountID))
	if errors.Is(err, sql.ErrNoRows) {
		return Partner{}, ErrPartnerNotFound
	}
	if err != nil {
		return Partner{}, fmt.Errorf("partner: get by account: %w", err)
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
// (checkout), which may be the partner's code or a retired code of its account.
// It is recorded blocked, earning nothing, when it is the partner itself or
// shares its GitHub identity, Google identity, an Unlimited card fingerprint
// (trial or paid invoice), or a wallet, or when it paid an Unlimited fee before
// the attribution time. Rows never change afterwards.
// A code typed at checkout also cannot claim an account that already deposited
// or has another referrer. Accounts whose first touch belongs to a disabled
// partner stay unattributed until it is enabled, and an attribution never
// starts before the partner was last enabled.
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
		// One subscription matches at most one partner: partners.account_id is
		// unique, and an alias always has the generated shape that
		// NormalizePartnerCode refuses, so a code is never both.
		cr, err := conn.QueryContext(ctx, `
SELECT u.account_id, p.code, u.created_at_utc
  FROM unlimited_subscriptions u
  LEFT JOIN affiliate_code_aliases al ON al.code = lower(u.referral_code)
  JOIN partners p ON p.code = lower(u.referral_code) OR p.account_id = al.account_id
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
	rows, err := conn.QueryContext(ctx, `SELECT created_at_utc FROM plan_fee_charges WHERE account_id = ? AND funding <> 'operator_grant'`, account)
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
	expiresAtMs     int64
	voidAt          time.Time
	voidReason      string
}

type partnerVoidInfo struct {
	at     time.Time
	reason string
}

func (inv *partnerInvoice) void(t time.Time, reason string) {
	if inv.voidAt.IsZero() || t.Before(inv.voidAt) {
		if t.Before(inv.at) {
			t = inv.at
		}
		inv.voidAt, inv.voidReason = t, reason
	}
}

type partnerChargeRow struct {
	id             int64
	accountID      string
	idempotencyKey string
	periodStartMs  int64
	periodEndMs    int64
	revokedAt      time.Time
	revokedReason  string
}

type partnerAccrualEntry struct {
	invoiceID  string
	amount     int64
	at         time.Time
	voidAt     time.Time
	voidReason string
}

const partnerInChunkSize = 200

func inPlaceholders(n int) string {
	if n <= 0 {
		return ""
	}
	return strings.TrimSuffix(strings.Repeat("?,", n), ",")
}

func toAnySlice(ss []string) []any {
	out := make([]any, len(ss))
	for i, s := range ss {
		out[i] = s
	}
	return out
}

func collectMapKeys(m map[string]bool) []string {
	if len(m) == 0 {
		return nil
	}
	out := make([]string, 0, len(m))
	for k := range m {
		if k != "" {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

// loadPartnerSelfRefSetTx builds the exact set of account IDs that share an
// account, GitHub identity, Google identity, Unlimited card fingerprint (trial
// or paid invoice), or wallet with partnerAccount in O(1) batched queries
// (independent of attributed account count).
func loadPartnerSelfRefSetTx(ctx context.Context, q allowanceDB, partnerAccount string) (map[string]bool, error) {
	out := map[string]bool{partnerAccount: true}
	scanAccounts := func(query string, args ...any) error {
		rows, err := q.QueryContext(ctx, query, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var acct string
			if err := rows.Scan(&acct); err != nil {
				return err
			}
			out[acct] = true
		}
		return rows.Err()
	}

	// Accounts whose links were erased with their closure.
	if err := scanAccounts(`SELECT closed_account_id FROM account_closure_self_dealing WHERE role = 'partner' AND payee_account_id = ?`, partnerAccount); err != nil {
		return nil, fmt.Errorf("partner: self-ref closed accounts: %w", err)
	}

	var refGH sql.NullInt64
	if err := q.QueryRowContext(ctx, `SELECT github_user_id FROM account_github_links WHERE account_id = ?`, partnerAccount).Scan(&refGH); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	if refGH.Valid && refGH.Int64 > 0 {
		if err := scanAccounts(`SELECT account_id FROM account_github_links WHERE github_user_id = ?`, refGH.Int64); err != nil {
			return nil, fmt.Errorf("partner: self-ref github: %w", err)
		}
	}

	if err := scanAccounts(`
SELECT DISTINCT b.account_id
  FROM account_google_links a
  JOIN account_google_links b ON b.google_user_id = a.google_user_id
 WHERE a.account_id = ? AND a.google_user_id <> ''`, partnerAccount); err != nil {
		return nil, fmt.Errorf("partner: self-ref google: %w", err)
	}

	refCards, err := accountCardFingerprintsTx(ctx, q, partnerAccount)
	if err != nil {
		return nil, err
	}
	if len(refCards) > 0 {
		cards := collectMapKeys(refCards)
		for i := 0; i < len(cards); i += partnerInChunkSize {
			end := min(i+partnerInChunkSize, len(cards))
			chunk := cards[i:end]
			ph := inPlaceholders(len(chunk))
			args := toAnySlice(chunk)
			both := make([]any, 0, len(args)*2)
			both = append(both, args...)
			both = append(both, args...)
			if err := scanAccounts(`
SELECT DISTINCT account_id FROM account_card_fingerprints WHERE card_fingerprint IN (`+ph+`)
UNION
SELECT DISTINCT account_id FROM unlimited_trial_fingerprints WHERE card_fingerprint IN (`+ph+`) AND card_fingerprint <> ''`, both...); err != nil {
				return nil, fmt.Errorf("partner: self-ref card fingerprints: %w", err)
			}
		}
	}

	refVerified, err := accountVerifiedWalletsTx(ctx, q, partnerAccount)
	if err != nil {
		return nil, err
	}
	refBaseHD, err := accountBaseHDPayersTx(ctx, q, partnerAccount)
	if err != nil {
		return nil, err
	}
	if len(refVerified) == 0 && len(refBaseHD) == 0 {
		return out, nil
	}
	allMap := map[string]bool{}
	for w := range refVerified {
		allMap[w] = true
	}
	for w := range refBaseHD {
		allMap[w] = true
	}
	allWallets := collectMapKeys(allMap)
	verifiedWallets := collectMapKeys(refVerified)

	hasOwnership, err := tableExistsTx(ctx, q, "provider_ownership")
	if err != nil {
		return nil, err
	}
	hasPayoutAddrs, err := tableExistsTx(ctx, q, "provider_payout_addresses")
	if err != nil {
		return nil, err
	}

	for i := 0; i < len(allWallets); i += partnerInChunkSize {
		end := min(i+partnerInChunkSize, len(allWallets))
		chunk := allWallets[i:end]
		ph := inPlaceholders(len(chunk))
		args := toAnySlice(chunk)
		if err := scanAccounts(`SELECT DISTINCT account_id FROM account_payout_wallets WHERE lower(wallet_address) IN (`+ph+`)`, args...); err != nil {
			return nil, fmt.Errorf("partner: self-ref payout wallets: %w", err)
		}
		if err := scanAccounts(`SELECT DISTINCT account_id FROM account_wallet_links WHERE wallet_key IN (`+ph+`)`, args...); err != nil {
			return nil, fmt.Errorf("partner: self-ref wallet links: %w", err)
		}
		if err := scanAccounts(`
SELECT DISTINCT account_id FROM prepaid_payments
 WHERE lower(payer) IN (`+ph+`)
   AND COALESCE(payer, '') != ''
   AND lower(payer) <> 'stripe'
   AND COALESCE(nonce, '') NOT LIKE 'tx:base_hd:%'
   AND COALESCE(nonce, '') NOT LIKE 'stripe:%'
   AND COALESCE(nonce, '') NOT LIKE 'tx:stripe:%'`, args...); err != nil {
			return nil, fmt.Errorf("partner: self-ref deposits: %w", err)
		}
		if hasOwnership && hasPayoutAddrs {
			if err := scanAccounts(`
SELECT DISTINCT agl.account_id
  FROM account_github_links agl
  JOIN provider_ownership po ON po.github_user_id = agl.github_user_id
  JOIN provider_payout_addresses ppa ON ppa.provider_id = po.provider_id
 WHERE lower(ppa.address) IN (`+ph+`)`, args...); err != nil {
				return nil, fmt.Errorf("partner: self-ref provider wallets: %w", err)
			}
		}
	}
	for i := 0; i < len(verifiedWallets); i += partnerInChunkSize {
		end := min(i+partnerInChunkSize, len(verifiedWallets))
		chunk := verifiedWallets[i:end]
		ph := inPlaceholders(len(chunk))
		args := toAnySlice(chunk)
		if err := scanAccounts(`
SELECT DISTINCT account_id FROM prepaid_payments
 WHERE lower(payer) IN (`+ph+`)
   AND COALESCE(nonce, '') LIKE 'tx:base_hd:%'
   AND COALESCE(payer, '') != ''`, args...); err != nil {
			return nil, fmt.Errorf("partner: self-ref base hd: %w", err)
		}
	}
	return out, nil
}

// PartnerStatementFor computes the partner's statement from paid Unlimited
// invoices. A share is earned on each paid invoice (charge recorded, not the
// trial fee) of an unblocked attributed account dated inside its attribution
// term. Annual multi-slice invoices amortize across completed monthly slices
// within the attribution term. The share is voided when the invoice's own
// payment is refunded or disputed, or when a matching fee charge row is revoked
// (by an operator or stripe_webhook). A void books a clawback in the invoice or
// slice month while that month is unpaid, and in the void's month once it has
// been paid. Accounts that now fail the self-referral check earn nothing.
func (s *Store) PartnerStatementFor(ctx context.Context, code string, payableAfterDays int, now time.Time) (PartnerStatement, error) {
	now = utcNow(now)
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return PartnerStatement{}, fmt.Errorf("partner: begin statement tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	return partnerStatementQ(ctx, tx, code, payableAfterDays, now, true, nil)
}

func partnerStatementQ(ctx context.Context, q allowanceDB, code string, payableAfterDays int, now time.Time, includeFunnel bool, selfRef map[string]bool) (PartnerStatement, error) {
	if payableAfterDays < 0 {
		payableAfterDays = 0
	}
	p, err := getPartnerQ(ctx, q, code)
	if err != nil {
		return PartnerStatement{}, err
	}
	if selfRef == nil {
		selfRef, err = loadPartnerSelfRefSetTx(ctx, q, p.AccountID)
		if err != nil {
			return PartnerStatement{}, err
		}
	}
	st := PartnerStatement{Partner: p, GeneratedAtUTC: now.Format(time.RFC3339Nano), PayableAfterDays: payableAfterDays, Months: []PartnerStatementMonth{}}
	if includeFunnel {
		if err := partnerFunnelQ(ctx, q, p.Code, selfRef, now, &st.Funnel); err != nil {
			return PartnerStatement{}, err
		}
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
 WHERE a.partner_code = ? AND a.blocked_reason = '' AND i.charge_id > 0 AND i.invoice_kind <> 'trial' AND NOT (i.invoice_kind = '' AND i.amount_cents <= ?)`, p.Code, UnlimitedTrialFeeCents)
	if err != nil {
		return PartnerStatement{}, fmt.Errorf("partner: statement invoices: %w", err)
	}
	invs := []*partnerInvoice{}
	invAcctSet := map[string]bool{}
	piSet := map[string]bool{}
	for rows.Next() {
		inv := &partnerInvoice{}
		var at, from, to string
		if err := rows.Scan(&inv.id, &inv.account, &inv.pi, &inv.charge, &inv.amount, &at, &inv.bps, &from, &to); err != nil {
			rows.Close()
			return PartnerStatement{}, err
		}
		if selfRef[inv.account] {
			continue
		}
		t, ok1 := parseStamp(at)
		f, ok2 := parseStamp(from)
		e, ok3 := parseStamp(to)
		if !ok1 || !ok2 || !ok3 || t.Before(f) || !t.Before(e) {
			continue
		}
		inv.at = t
		inv.expiresAtMs = e.UnixMilli()
		invs = append(invs, inv)
		invAcctSet[inv.account] = true
		if inv.pi != "" {
			piSet[inv.pi] = true
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return PartnerStatement{}, err
	}

	paymentVoids, err := batchPartnerPaymentVoidsQ(ctx, q, collectMapKeys(piSet))
	if err != nil {
		return PartnerStatement{}, err
	}
	chargesByAcct, err := batchPartnerChargesAndRevocationsQ(ctx, q, collectMapKeys(invAcctSet))
	if err != nil {
		return PartnerStatement{}, err
	}

	// moved holds, per month, clawbacks of invoices from months already paid.
	moved := map[string]int64{}
	nowMs := now.UnixMilli()
	for _, inv := range invs {
		if pv, ok := paymentVoids[inv.pi]; ok {
			inv.void(pv.at, pv.reason)
		}
		baseKey := "stripe:" + inv.id
		prefixKey := baseKey + ":"
		var directRows, prefixedRows []partnerChargeRow
		for _, cr := range chargesByAcct[inv.account] {
			if strings.HasPrefix(cr.idempotencyKey, prefixKey) {
				prefixedRows = append(prefixedRows, cr)
			} else if cr.id == inv.charge || cr.idempotencyKey == baseKey {
				directRows = append(directRows, cr)
			}
		}

		entries := []partnerAccrualEntry{}
		if len(prefixedRows) > 1 {
			// Multi-slice annual invoice (or multi-month annual seat upgrade):
			// amortize across completed monthly slices inside the attribution
			// term. Never emit phantom future slices after a void/refund.
			n := len(prefixedRows)
			base := inv.amount / int64(n)
			rem := inv.amount % int64(n)
			for i, sl := range prefixedRows {
				if sl.periodStartMs >= inv.expiresAtMs {
					continue
				}
				if sl.periodEndMs > nowMs {
					continue
				}
				if !inv.voidAt.IsZero() && sl.periodEndMs > inv.voidAt.UnixMilli() {
					continue
				}
				if !sl.revokedAt.IsZero() && sl.periodEndMs > sl.revokedAt.UnixMilli() {
					continue
				}
				amt := base
				if i >= n-int(rem) {
					amt++
				}
				ent := partnerAccrualEntry{
					invoiceID: fmt.Sprintf("%s:%d", inv.id, i),
					amount:    amt,
					at:        time.UnixMilli(sl.periodEndMs).UTC(),
				}
				if !inv.voidAt.IsZero() {
					ent.voidAt, ent.voidReason = inv.voidAt, inv.voidReason
				}
				if !sl.revokedAt.IsZero() && (ent.voidAt.IsZero() || sl.revokedAt.Before(ent.voidAt)) {
					ent.voidAt, ent.voidReason = sl.revokedAt, sl.revokedReason
				}
				entries = append(entries, ent)
			}
		} else {
			// Regular monthly invoice or single-slice monthly seat upgrade
			// (stripe:<inv>:seat:0): accrue at invoice time and honor any
			// operator or stripe_webhook revocation on its charge row(s).
			ent := partnerAccrualEntry{
				invoiceID:  inv.id,
				amount:     inv.amount,
				at:         inv.at,
				voidAt:     inv.voidAt,
				voidReason: inv.voidReason,
			}
			check := func(cr partnerChargeRow) {
				if cr.revokedAt.IsZero() {
					return
				}
				t := cr.revokedAt
				if t.Before(inv.at) {
					t = inv.at
				}
				if ent.voidAt.IsZero() || t.Before(ent.voidAt) {
					ent.voidAt, ent.voidReason = t, cr.revokedReason
				}
			}
			for _, cr := range directRows {
				check(cr)
			}
			for _, cr := range prefixedRows {
				check(cr)
			}
			entries = append(entries, ent)
		}

		for _, ent := range entries {
			share := partnerShare(ent.amount, inv.bps)
			m := month(ent.at)
			m.PaidInvoices++
			m.GrossCents += ent.amount
			m.ShareCents += share
			m.Lines = append(m.Lines, PartnerStatementLine{Kind: "invoice", AccountID: inv.account, InvoiceID: ent.invoiceID, AmountCents: ent.amount, ShareBps: inv.bps, ShareCents: share, At: ent.at.Format(time.RFC3339Nano)})
			if ent.voidAt.IsZero() {
				continue
			}
			cm := m
			if pt, paid := paidAt[m.Month]; paid && !ent.voidAt.Before(pt) {
				cm = month(ent.voidAt)
				if cm != m {
					moved[cm.Month] += share
				}
			}
			cm.Revocations++
			cm.ClawbackCents += share
			cm.Lines = append(cm.Lines, PartnerStatementLine{Kind: "revocation", AccountID: inv.account, InvoiceID: ent.invoiceID, AmountCents: ent.amount, ShareBps: inv.bps, ShareCents: -share, At: ent.voidAt.Format(time.RFC3339Nano), Reason: ent.voidReason})
		}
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

func batchPartnerPaymentVoidsQ(ctx context.Context, q allowanceDB, pis []string) (map[string]partnerVoidInfo, error) {
	out := map[string]partnerVoidInfo{}
	record := func(pi, typ, atStr string) {
		reason := UnlimitedRevokeReasonStripeRefund
		if typ == "charge.dispute.created" {
			reason = "stripe_dispute"
		}
		t, ok := parseStamp(atStr)
		if !ok {
			// Fail closed: inv.void clamps timestamps earlier than inv.at to inv.at.
			t = time.Unix(0, 0).UTC()
		}
		if cur, exists := out[pi]; !exists || t.Before(cur.at) {
			out[pi] = partnerVoidInfo{at: t, reason: reason}
		}
	}
	for i := 0; i < len(pis); i += partnerInChunkSize {
		end := min(i+partnerInChunkSize, len(pis))
		chunk := pis[i:end]
		ph := inPlaceholders(len(chunk))
		args := toAnySlice(chunk)
		rows, err := q.QueryContext(ctx, `
SELECT payment_intent_id, event_type, processed_at_utc FROM prepaid_stripe_events
 WHERE payment_intent_id IN (`+ph+`) AND event_type IN ('charge.refunded','charge.dispute.created')
UNION ALL
SELECT payment_intent_id, 'charge.dispute.created', created_at_utc FROM prepaid_stripe_disputes
 WHERE payment_intent_id IN (`+ph+`)`, append(args, args...)...)
		if err != nil {
			return nil, fmt.Errorf("partner: batch payment voids: %w", err)
		}
		for rows.Next() {
			var pi, typ, at string
			if err := rows.Scan(&pi, &typ, &at); err != nil {
				rows.Close()
				return nil, err
			}
			record(pi, typ, at)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func batchPartnerChargesAndRevocationsQ(ctx context.Context, q allowanceDB, accounts []string) (map[string][]partnerChargeRow, error) {
	out := map[string][]partnerChargeRow{}
	for i := 0; i < len(accounts); i += partnerInChunkSize {
		end := min(i+partnerInChunkSize, len(accounts))
		chunk := accounts[i:end]
		ph := inPlaceholders(len(chunk))
		rows, err := q.QueryContext(ctx, `
SELECT c.id, c.account_id, c.idempotency_key, c.period_start_ms, c.period_end_ms,
       COALESCE(r.created_at_utc, ''), COALESCE(r.reason, '')
  FROM plan_fee_charges c
  LEFT JOIN plan_fee_revocations r
    ON r.charge_id = c.id AND r.actor IN ('operator', 'stripe_webhook')
 WHERE c.account_id IN (`+ph+`)
 ORDER BY c.period_start_ms, c.id`, toAnySlice(chunk)...)
		if err != nil {
			return nil, fmt.Errorf("partner: batch charges/revocations: %w", err)
		}
		idxByID := map[int64]int{}
		for rows.Next() {
			var cr partnerChargeRow
			var revAt, revReason string
			if err := rows.Scan(&cr.id, &cr.accountID, &cr.idempotencyKey, &cr.periodStartMs, &cr.periodEndMs, &revAt, &revReason); err != nil {
				rows.Close()
				return nil, err
			}
			var rt time.Time
			if revAt != "" {
				if parsed, ok := parseStamp(revAt); ok {
					rt = parsed
				} else {
					rt = time.UnixMilli(cr.periodStartMs).UTC()
				}
			}
			if pos, seen := idxByID[cr.id]; seen {
				existing := &out[cr.accountID][pos]
				if !rt.IsZero() && (existing.revokedAt.IsZero() || rt.Before(existing.revokedAt)) {
					existing.revokedAt, existing.revokedReason = rt, revReason
				}
				continue
			}
			if !rt.IsZero() {
				cr.revokedAt, cr.revokedReason = rt, revReason
			}
			idxByID[cr.id] = len(out[cr.accountID])
			out[cr.accountID] = append(out[cr.accountID], cr)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func partnerFunnelQ(ctx context.Context, q allowanceDB, code string, selfRef map[string]bool, now time.Time, f *PartnerFunnel) error {
	rows, err := q.QueryContext(ctx, `
SELECT
  a.account_id,
  a.blocked_reason,
  EXISTS(SELECT 1 FROM unlimited_subscriptions u WHERE u.account_id = a.account_id AND u.mode = 'trial'),
  EXISTS(SELECT 1 FROM unlimited_subscription_invoices i WHERE i.account_id = a.account_id AND i.charge_id > 0 AND i.invoice_kind <> 'trial' AND NOT (i.invoice_kind = '' AND i.amount_cents <= ?2)),
  EXISTS(SELECT 1 FROM plan_fee_charges c WHERE c.account_id = a.account_id AND c.period_start_ms <= ?3 AND c.period_end_ms > ?3
         AND NOT EXISTS(SELECT 1 FROM plan_fee_revocations r WHERE r.charge_id = c.id))
  FROM partner_attributions a
 WHERE a.partner_code = ?1`, code, UnlimitedTrialFeeCents, now.UnixMilli())
	if err != nil {
		return fmt.Errorf("partner: funnel query: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var acct, blocked string
		var isTrial, isPaid, isActive bool
		if err := rows.Scan(&acct, &blocked, &isTrial, &isPaid, &isActive); err != nil {
			return err
		}
		if blocked != "" || selfRef[acct] {
			f.Blocked++
			continue
		}
		f.Attributed++
		if isTrial {
			f.Trials++
		}
		if isPaid {
			f.PaidAccounts++
		}
		if isActive {
			f.ActiveAccounts++
		}
	}
	return rows.Err()
}

// RecordPartnerPayout records a manual payout settling one payable month. The
// amount must equal the month's net share (plus any prior shortfall absorbed by
// earlier reduced payouts), capped at the current balance due; each month is
// paid once.
func (s *Store) RecordPartnerPayout(ctx context.Context, code, month string, amountCents int64, reference string, payableAfterDays int, now time.Time) (PartnerStatement, error) {
	now = utcNow(now)
	month, reference = strings.TrimSpace(month), strings.TrimSpace(reference)
	if !partnerMonthPattern.MatchString(month) || amountCents <= 0 || !partnerReferencePattern.MatchString(reference) {
		return PartnerStatement{}, ErrPartnerInvalid
	}
	err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		st, err := partnerStatementQ(ctx, conn, code, payableAfterDays, now, false, nil)
		if err != nil {
			return err
		}
		if !st.Partner.Enabled {
			return ErrPartnerDisabled
		}
		// A payout settles one payable month in full: its net share plus any
		// net signed carryover from other paid months and negative-net payable
		// months (floored at 0), capped at the current balance due so a moved
		// clawback is never deducted twice and never snowballs after recovery.
		// Overpay proof: BalanceDueCents = PayableCents - owedBack - PaidCents
		// (sum_{paid,payable}(NetShareCents) - owedBack - sum_all(PaidCents),
		// excluding unmatured open/pending positive net shares). Capping due at
		// min(m.NetShareCents + max(carryover, 0), st.BalanceDueCents) guarantees
		// (PaidCents_after = PaidCents_before + due) <= PayableCents - owedBack,
		// so cumulative payouts never exceed matured net accrued share minus all
		// clawbacks/owed-back adjustments.
		var carryover int64
		for _, m := range st.Months {
			if m.Month == month {
				continue
			}
			switch {
			case m.Status == "paid":
				carryover += m.NetShareCents - m.PaidCents
			case m.Status == "payable" && m.NetShareCents < 0:
				carryover += m.NetShareCents
			}
		}
		var due int64 = -1
		for _, m := range st.Months {
			if m.Month == month {
				if m.Status == "paid" {
					return ErrPartnerPayoutExists
				}
				if m.Status == "payable" {
					due = min(m.NetShareCents+max(carryover, 0), st.BalanceDueCents)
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
