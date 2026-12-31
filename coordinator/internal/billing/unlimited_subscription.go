package billing

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"regexp"
	"strings"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/config"
)

func ledgerSubEventID(prefix, key string) string {
	id := prefix + key
	if len(id) <= 255 {
		return id
	}
	sum := sha256.Sum256([]byte(id))
	return prefix + "sha256:" + hex.EncodeToString(sum[:])
}

const (
	UnlimitedFundingBalance       = "balance"
	UnlimitedFundingStripe        = "stripe_subscription"
	UnlimitedTrialFeeCents  int64 = 100
	// UnlimitedMonthlyCentsPerSeat is UnlimitedPriceCredits in cents; the card
	// price follows the per-seat credit price, so one constant sets both.
	UnlimitedMonthlyCentsPerSeat = UnlimitedPriceCredits / 10_000
	// UnlimitedAnnualCentsPerSeat is the annual card price per seat.
	UnlimitedAnnualCentsPerSeat = UnlimitedAnnualMonthsBilled * UnlimitedMonthlyCentsPerSeat
	// UnlimitedAnnualMonthsBilled is how many monthly prices one annual seat costs.
	UnlimitedAnnualMonthsBilled int64 = 10
	UnlimitedTrialDuration            = 24 * time.Hour
	UnlimitedAnnualSlices             = 12
	unlimitedLiveStatusSQL            = `'incomplete','trialing','active','past_due','unpaid','paused'`
	unlimitedDayMs                    = int64(24 * time.Hour / time.Millisecond)
	unlimTSFmt                        = time.RFC3339Nano
)

var (
	unlimitedAccountIDPattern = regexp.MustCompile(`^[A-Za-z0-9_.:-]{1,128}$`)
	unlimitedSrcPattern       = regexp.MustCompile(`^[A-Za-z0-9_.:-]{1,48}$`)
	unlimitedReferralPattern  = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
	unlimitedStripeIDPattern  = regexp.MustCompile(`^[A-Za-z0-9_]{1,255}$`)
)

type UnlimitedSubscriptionWrite struct {
	AccountID, StripeSubscriptionID, StripeCustomerID, Mode, Status string
	Agents                                                          int
	TrialEndMs, PeriodStartMs, PeriodEndMs                          int64
	CancelAtPeriodEnd                                               bool
	CanceledAtMs, EventTimeMs                                       int64
	Src, ReferralCode                                               string
}

// UnlimitedSubscriptionEvent records a single Stripe or console subscription
// lifecycle event in the append-only unlimited_subscription_events log.
type UnlimitedSubscriptionEvent struct {
	EventID              string
	StripeSubscriptionID string
	AccountID            string
	EventType            string
	Status               string
	CancelAtPeriodEnd    bool
	Agents               int
	CanceledAtMs         int64
	CancelAtMs           int64
	EventCreatedMs       int64
}

type UnlimitedInvoiceInput struct {
	InvoiceID, SubscriptionID, AccountID, CustomerID string
	PaymentIntentID, CardFingerprint                 string
	AmountCents                                      int64
	SubtotalCents, DiscountCents                     int64
	PromoCode, StripeCouponID, InvoiceKind           string
	PromoReservationID                               int64
	ReferralCode                                     string
	ChargeDisputed                                   bool
	Agents                                           int
	SubStatus, CheckoutMode, BillingReason           string
	PeriodStartMs, PeriodEndMs, TrialEndMs           int64
}

type UnlimitedRevokeResult struct {
	AccountID, SubscriptionID string
	Handled                   bool
}

func ValidUnlimitedAttribution(src, referral string) bool {
	return (src == "" || unlimitedSrcPattern.MatchString(src)) && (referral == "" || unlimitedReferralPattern.MatchString(referral))
}

func ClassifyUnlimitedInvoice(amountCents int64, agents int, subStatus, checkoutMode string) (string, bool) {
	return ClassifyUnlimitedInvoiceWithDiscount(amountCents, amountCents, 0, agents, subStatus, checkoutMode, "")
}

// ClassifyUnlimitedInvoiceWithDiscount validates an Unlimited card invoice against
// either full list price (undiscounted) or a D2-bounded discounted subtotal.
func ClassifyUnlimitedInvoiceWithDiscount(subtotalCents, amountCents, discountCents int64, agents int, subStatus, checkoutMode, promoCode string) (string, bool) {
	if agents < 1 || agents > UnlimitedMaxAgents || amountCents <= 0 {
		return "", false
	}
	isDiscounted := discountCents > 0 || unlimTrim(promoCode) != ""
	if !isDiscounted {
		if amountCents == UnlimitedMonthlyCentsPerSeat*int64(agents) {
			return "monthly", true
		}
		if amountCents == UnlimitedAnnualCentsPerSeat*int64(agents) {
			return "annual", true
		}
		if amountCents == UnlimitedTrialFeeCents && agents == 1 && (strings.EqualFold(unlimTrim(subStatus), "trialing") || strings.EqualFold(unlimTrim(checkoutMode), "trial")) {
			return "trial", true
		}
		return "", false
	}
	// Discounted invoices are strictly forbidden on trials and must satisfy D2 bounds.
	if strings.EqualFold(unlimTrim(subStatus), "trialing") || strings.EqualFold(unlimTrim(checkoutMode), "trial") {
		return "", false
	}
	if subtotalCents <= 0 || discountCents <= 0 || amountCents < UnlimitedPromoMinNetCents || amountCents != subtotalCents-discountCents {
		return "", false
	}
	if subtotalCents == UnlimitedMonthlyCentsPerSeat*int64(agents) {
		return "monthly", true
	}
	if subtotalCents == UnlimitedAnnualCentsPerSeat*int64(agents) {
		return "annual", true
	}
	return "", false
}

func unlimitedInvoicePeriodOK(kind string, start, end int64) bool {
	if start <= 0 || end <= start {
		return false
	}
	dur := end - start
	switch kind {
	case "trial":
		return dur >= int64(time.Hour/time.Millisecond) && dur <= int64((UnlimitedTrialDuration+5*time.Minute)/time.Millisecond)
	case "monthly":
		return dur >= 27*unlimitedDayMs && dur <= 32*unlimitedDayMs
	case "annual":
		return dur >= 300*unlimitedDayMs && dur <= 380*unlimitedDayMs
	}
	return false
}

func unlimNoRows(err error) bool    { return errors.Is(err, sql.ErrNoRows) }
func unlimTrim(s string) string     { return strings.TrimSpace(s) }
func uErr(op string, e error) error { return fmt.Errorf("unlim: %s: %w", op, e) }
func utcNow(t time.Time) time.Time {
	if t.IsZero() {
		return time.Now().UTC()
	}
	return t.UTC()
}

func hasRow(ctx context.Context, q allowanceDB, op, stmt string, args ...any) (bool, error) {
	var n int
	if err := q.QueryRowContext(ctx, stmt, args...).Scan(&n); err != nil {
		return false, uErr(op, err)
	}
	return n != 0, nil
}

func (s *Store) ensureUnlimitedPlanFunding(ctx context.Context) error {
	if has, err := hasRow(ctx, s.db, "chk funding", `SELECT EXISTS(SELECT 1 FROM pragma_table_info('plan_fee_charges') WHERE name='funding')`); err != nil || has {
		return err
	}
	return s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		if has, err := hasRow(ctx, conn, "chk funding", `SELECT EXISTS(SELECT 1 FROM pragma_table_info('plan_fee_charges') WHERE name='funding')`); err != nil || has {
			return err
		}
		return txExec(ctx, conn, "add funding", `ALTER TABLE plan_fee_charges ADD COLUMN funding TEXT NOT NULL DEFAULT 'balance' CHECK(funding IN ('balance','stripe_subscription','operator_grant'))`)
	})
}

// ensureUnlimitedInvoicePromoColumns adds additive promo/invoice-kind columns
// to unlimited_subscription_invoices and backfills invoice_kind on legacy rows.
// Safe to run idempotently without bumping billing_compat_floor until a
// discounted invoice is actually minted.
func (s *Store) ensureUnlimitedInvoicePromoColumns(ctx context.Context) error {
	cols := []struct{ name, ddl string }{
		{"invoice_kind", `ALTER TABLE unlimited_subscription_invoices ADD COLUMN invoice_kind TEXT NOT NULL DEFAULT ''`},
		{"subtotal_cents", `ALTER TABLE unlimited_subscription_invoices ADD COLUMN subtotal_cents INTEGER NOT NULL DEFAULT 0`},
		{"discount_cents", `ALTER TABLE unlimited_subscription_invoices ADD COLUMN discount_cents INTEGER NOT NULL DEFAULT 0`},
		{"promo_code", `ALTER TABLE unlimited_subscription_invoices ADD COLUMN promo_code TEXT NOT NULL DEFAULT ''`},
		{"card_fingerprint", `ALTER TABLE unlimited_subscription_invoices ADD COLUMN card_fingerprint TEXT NOT NULL DEFAULT ''`},
	}
	for _, col := range cols {
		exists, err := s.columnExists(ctx, "unlimited_subscription_invoices", col.name)
		if err != nil {
			return err
		}
		if exists {
			continue
		}
		if err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
			has, err := hasRow(ctx, conn, "chk "+col.name, `SELECT EXISTS(SELECT 1 FROM pragma_table_info('unlimited_subscription_invoices') WHERE name=?)`, col.name)
			if err != nil || has {
				return err
			}
			if err := txExec(ctx, conn, "add "+col.name, col.ddl); err != nil {
				return err
			}
			if col.name == "invoice_kind" {
				return txExec(ctx, conn, "backfill invoice_kind", `UPDATE unlimited_subscription_invoices
SET invoice_kind = CASE
    WHEN EXISTS(SELECT 1 FROM plan_fee_charges c WHERE c.id = unlimited_subscription_invoices.charge_id AND instr(c.idempotency_key, ':seat:') > 0) THEN 'seat'
    WHEN amount_cents = ? THEN 'trial'
    WHEN EXISTS(SELECT 1 FROM plan_fee_charges c WHERE c.id = unlimited_subscription_invoices.charge_id AND substr(c.idempotency_key, -2) = ':0')
         OR amount_cents IN (?, ?) THEN 'annual'
    ELSE 'monthly'
END
WHERE invoice_kind = ''`, UnlimitedTrialFeeCents, UnlimitedAnnualCentsPerSeat, 2*UnlimitedAnnualCentsPerSeat)
			}
			return nil
		}); err != nil {
			return err
		}
	}
	return nil
}

func txExec(ctx context.Context, conn *sql.Conn, op, stmt string, args ...any) error {
	if _, err := conn.ExecContext(ctx, stmt, args...); err != nil {
		return uErr(op, err)
	}
	return nil
}

func unlimitedStatusIsLive(s string) bool {
	switch s {
	case "incomplete", "trialing", "active", "past_due", "unpaid", "paused":
		return true
	}
	return false
}

func refuseOtherLiveUnlimitedSubscriptionTx(ctx context.Context, conn *sql.Conn, a, sub, status string) error {
	if !unlimitedStatusIsLive(status) {
		return nil
	}
	if other, err := hasRow(ctx, conn, "other", `SELECT EXISTS(SELECT 1 FROM unlimited_subscriptions WHERE account_id=? AND stripe_subscription_id<>? AND status IN (`+unlimitedLiveStatusSQL+`))`, a, sub); err != nil {
		return err
	} else if other {
		return ErrUnlimitedStripeSubscriptionActive
	}
	return nil
}

func unlimitedInvScopeSQL(col string) string {
	inv := `'stripe:'||i.stripe_invoice_id`
	return ` AND EXISTS (SELECT 1 FROM unlimited_subscription_invoices i WHERE i.` + col + `=? AND i.charge_id>0 AND i.account_id=plan_fee_charges.account_id AND (plan_fee_charges.id=i.charge_id OR plan_fee_charges.idempotency_key=` + inv + ` OR substr(plan_fee_charges.idempotency_key,1,length(` + inv + `||':'))=` + inv + `||':'))`
}

var (
	unlimitedSubFeeSQL = unlimitedInvScopeSQL("stripe_subscription_id")
	unlimitedPIFeeSQL  = unlimitedInvScopeSQL("payment_intent_id")
)

// stripeSubscriptionFeeRevokedTx reports a subscription whose base period
// was revoked and that has nothing live left. A revoked seat sibling alone
// (a refunded seat invoice) does not count: the base period and its renewals
// stay valid.
func stripeSubscriptionFeeRevokedTx(ctx context.Context, conn *sql.Conn, sub string, now time.Time) (bool, error) {
	var hasRev, liveUnrev int
	if err := conn.QueryRowContext(ctx, `SELECT COALESCE(MAX(instr(idempotency_key,':seat:')=0 AND EXISTS(SELECT 1 FROM plan_fee_revocations r WHERE r.charge_id=plan_fee_charges.id)),0),COALESCE(MAX(period_end_ms>? AND `+unrevokedFeeSQL+`),0) FROM plan_fee_charges WHERE funding=?`+unlimitedSubFeeSQL, now.UnixMilli(), UnlimitedFundingStripe, sub).Scan(&hasRev, &liveUnrev); err != nil {
		return false, uErr("revoked sub", err)
	}
	return hasRev == 1 && liveUnrev == 0, nil
}

func canceledIfStripeRevokedTx(ctx context.Context, conn *sql.Conn, sub, status string, now time.Time) (string, error) {
	if !unlimitedStatusIsLive(status) {
		return status, nil
	}
	if rev, err := stripeSubscriptionFeeRevokedTx(ctx, conn, sub, now); err != nil {
		return status, err
	} else if rev {
		return "canceled", nil
	}
	if rej, err := hasRow(ctx, conn, "nongrant sub", `SELECT EXISTS(SELECT 1 FROM unlimited_subscription_invoices WHERE stripe_subscription_id=?1 AND charge_id=0) AND NOT EXISTS(SELECT 1 FROM unlimited_subscription_invoices WHERE stripe_subscription_id=?1 AND charge_id>0)`, sub); err != nil {
		return status, err
	} else if rej {
		return "canceled", nil
	}
	return status, nil
}

func validUnlimitedStripeID(id string) bool {
	return unlimitedStripeIDPattern.MatchString(unlimTrim(id))
}

func normalizeUnlimitedSubStatus(status, kind string) (string, bool) {
	switch s := strings.ToLower(unlimTrim(status)); s {
	case "incomplete", "trialing", "active", "past_due", "canceled", "unpaid", "paused":
		return s, true
	case "incomplete_expired":
		return "canceled", true
	case "":
		switch kind {
		case "trial":
			return "trialing", true
		case "monthly", "annual":
			return "active", true
		}
	}
	return "", false
}

func checkTrialConflictsTx(ctx context.Context, conn *sql.Conn, a, cus, fp string) (bool, error) {
	for _, p := range [][2]string{{"stripe_customer_id", cus}, {"card_fingerprint", fp}} {
		if p[1] == "" {
			continue
		}
		if c, err := hasRow(ctx, conn, "trial "+p[0], `SELECT EXISTS(SELECT 1 FROM unlimited_trial_fingerprints WHERE `+p[0]+`=? AND account_id<>?)`, p[1], a); err != nil || c {
			return c, err
		}
	}
	return false, nil
}

func execTrialWrite(ctx context.Context, conn *sql.Conn, op, stmt string, args ...any) (bool, error) {
	if _, err := conn.ExecContext(ctx, stmt, args...); err != nil {
		if isSQLiteUniqueConstraint(err) {
			return true, nil
		}
		return false, uErr(op, err)
	}
	return false, nil
}

func claimUnlimitedTrialTx(ctx context.Context, conn *sql.Conn, a, cus, fp string, now time.Time) (bool, error) {
	var ec, ef string
	err := conn.QueryRowContext(ctx, `SELECT stripe_customer_id,card_fingerprint FROM unlimited_trial_fingerprints WHERE account_id=?`, a).Scan(&ec, &ef)
	if err == nil {
		if (cus != "" && ec != "" && cus != ec) || (fp != "" && ef != "" && fp != ef) {
			return true, nil
		}
		nc, nf := ec, ef
		if nc == "" {
			nc = cus
		}
		if nf == "" {
			nf = fp
		}
		if nc == ec && nf == ef {
			return false, nil
		}
		if c, err := checkTrialConflictsTx(ctx, conn, a, nc, nf); err != nil || c {
			return c, err
		}
		return execTrialWrite(ctx, conn, "update trial fp", `UPDATE unlimited_trial_fingerprints SET stripe_customer_id=?,card_fingerprint=? WHERE account_id=?`, nc, nf, a)
	}
	if !unlimNoRows(err) {
		return false, uErr("trial fp lookup", err)
	}
	if c, err := checkTrialConflictsTx(ctx, conn, a, cus, fp); err != nil || c {
		return c, err
	}
	if err := recordBillingCompatFloorExec(ctx, conn, billingCompatContractUnlimitedSubscriptions); err != nil {
		return false, uErr("trial compat", err)
	}
	return execTrialWrite(ctx, conn, "insert trial fp", `INSERT INTO unlimited_trial_fingerprints (account_id,stripe_customer_id,card_fingerprint,created_at_utc) VALUES (?,?,?,?)`, a, cus, fp, now.Format(unlimTSFmt))
}

func (s *Store) UpsertUnlimitedSubscription(ctx context.Context, in UnlimitedSubscriptionWrite, now time.Time) error {
	now = utcNow(now)
	return s.withImmediateTx(ctx, func(conn *sql.Conn) error { return upsertUnlimitedSubscriptionTx(ctx, conn, in, false, now) })
}

const custOwnSQL = `(stripe_customer_id=?2 AND account_id<>?1) OR (account_id=?1 AND stripe_customer_id<>'' AND stripe_customer_id<>?2)`

func checkSubCustomerOwnerTx(ctx context.Context, conn *sql.Conn, a, cus string) error {
	if cus == "" {
		return nil
	}
	if bad, err := hasRow(ctx, conn, "sub cust", `SELECT EXISTS(SELECT 1 FROM unlimited_subscriptions WHERE `+custOwnSQL+`)`, a, cus); err != nil {
		return err
	} else if bad {
		return ErrStripeCustomerMismatch
	}
	return nil
}

func checkStripeCustomerOwnerTx(ctx context.Context, conn *sql.Conn, a, cus string) error {
	if !validUnlimitedStripeID(cus) {
		return ErrPlanInvalidInput
	}
	if bad, err := hasRow(ctx, conn, "stripe cust", `SELECT EXISTS(SELECT 1 FROM prepaid_stripe_customers WHERE `+custOwnSQL+`)`, a, cus); err != nil {
		return err
	} else if bad {
		return ErrStripeCustomerMismatch
	}
	return checkSubCustomerOwnerTx(ctx, conn, a, cus)
}

func upsertUnlimitedSubscriptionTx(ctx context.Context, conn *sql.Conn, in UnlimitedSubscriptionWrite, preserveCancel bool, now time.Time) (retErr error) {
	in.AccountID, in.StripeSubscriptionID, in.StripeCustomerID = unlimTrim(in.AccountID), unlimTrim(in.StripeSubscriptionID), unlimTrim(in.StripeCustomerID)
	in.Mode, in.Src, in.ReferralCode = strings.ToLower(unlimTrim(in.Mode)), unlimTrim(in.Src), unlimTrim(in.ReferralCode)
	st, stOK := normalizeUnlimitedSubStatus(in.Status, in.Mode)
	in.Status = st
	if !stOK || !unlimitedAccountIDPattern.MatchString(in.AccountID) || !validUnlimitedStripeID(in.StripeSubscriptionID) || !validUnlimitedStripeID(in.StripeCustomerID) ||
		(in.Mode != "trial" && in.Mode != "monthly" && in.Mode != "annual") ||
		in.Agents < 1 || in.Agents > UnlimitedMaxAgents || !ValidUnlimitedAttribution(in.Src, in.ReferralCode) {
		return ErrPlanInvalidInput
	}
	defer func() {
		if retErr == nil && in.Agents > unlimitedLegacyMaxAgents && in.Agents <= UnlimitedMaxAgents {
			if err := recordBillingCompatFloorExec(ctx, conn, billingCompatContractUnlimitedMultiSeat); err != nil {
				retErr = uErr("sub multi-seat compat", err)
			}
		}
	}()
	if err := checkStripeCustomerOwnerTx(ctx, conn, in.AccountID, in.StripeCustomerID); err != nil {
		return err
	}
	var ea, es string
	err := conn.QueryRowContext(ctx, `SELECT account_id,status FROM unlimited_subscriptions WHERE stripe_subscription_id=?`, in.StripeSubscriptionID).Scan(&ea, &es)
	if err == nil {
		if ea != in.AccountID {
			return ErrStripeCustomerMismatch
		}
		if es == "canceled" {
			in.Status = "canceled"
		} else if in.Status, err = canceledIfStripeRevokedTx(ctx, conn, in.StripeSubscriptionID, in.Status, now); err != nil {
			return err
		}
	} else if !unlimNoRows(err) {
		return uErr("sub lookup", err)
	} else {
		if in.Status, err = canceledIfStripeRevokedTx(ctx, conn, in.StripeSubscriptionID, in.Status, now); err != nil {
			return err
		}
		if err := recordBillingCompatFloorExec(ctx, conn, billingCompatContractUnlimitedSubscriptions); err != nil {
			return uErr("sub compat", err)
		}
	}
	if err := refuseOtherLiveUnlimitedSubscriptionTx(ctx, conn, in.AccountID, in.StripeSubscriptionID, in.Status); err != nil {
		return err
	}
	cancel, preserve, ts := 0, 0, now.Format(unlimTSFmt)
	if in.CancelAtPeriodEnd {
		cancel = 1
	}
	if preserveCancel {
		preserve = 1
	}
	explicitEv := in.EventTimeMs > 0
	evMs := in.EventTimeMs
	if !explicitEv {
		evMs = now.UnixMilli()
	}
	cancelReqMs := int64(0)
	if cancel == 1 && explicitEv && in.Status != "canceled" {
		cancelReqMs = in.EventTimeMs
	}
	canceledMs := int64(0)
	if in.Status == "canceled" {
		canceledMs = in.CanceledAtMs
		if canceledMs <= 0 {
			canceledMs = evMs
		}
	}
	return txExec(ctx, conn, "upsert sub", `INSERT INTO unlimited_subscriptions AS u (account_id,stripe_subscription_id,stripe_customer_id,mode,agents,status,trial_end_ms,current_period_start_ms,current_period_end_ms,cancel_at_period_end,cancel_requested_at_ms,canceled_at_ms,attribution_src,referral_code,created_at_utc,updated_at_utc) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT(stripe_subscription_id) DO UPDATE SET stripe_customer_id=CASE WHEN excluded.stripe_customer_id<>'' THEN excluded.stripe_customer_id ELSE u.stripe_customer_id END,mode=excluded.mode,agents=excluded.agents,status=excluded.status,trial_end_ms=CASE WHEN excluded.trial_end_ms>0 THEN excluded.trial_end_ms ELSE u.trial_end_ms END,current_period_start_ms=CASE WHEN excluded.current_period_start_ms>0 THEN excluded.current_period_start_ms ELSE u.current_period_start_ms END,current_period_end_ms=CASE WHEN excluded.current_period_end_ms>0 THEN excluded.current_period_end_ms ELSE u.current_period_end_ms END,cancel_at_period_end=CASE WHEN ?=1 THEN u.cancel_at_period_end ELSE excluded.cancel_at_period_end END,cancel_requested_at_ms=CASE WHEN ?=1 THEN u.cancel_requested_at_ms WHEN excluded.status='canceled' THEN u.cancel_requested_at_ms WHEN excluded.cancel_at_period_end=1 THEN CASE WHEN excluded.cancel_requested_at_ms>u.cancel_requested_at_ms THEN excluded.cancel_requested_at_ms ELSE u.cancel_requested_at_ms END ELSE 0 END,canceled_at_ms=CASE WHEN u.canceled_at_ms>0 THEN u.canceled_at_ms WHEN excluded.canceled_at_ms>0 THEN excluded.canceled_at_ms ELSE 0 END,attribution_src=CASE WHEN u.attribution_src='' THEN excluded.attribution_src ELSE u.attribution_src END,referral_code=CASE WHEN u.referral_code='' THEN excluded.referral_code ELSE u.referral_code END,updated_at_utc=excluded.updated_at_utc`,
		in.AccountID, in.StripeSubscriptionID, in.StripeCustomerID, in.Mode, in.Agents, in.Status, in.TrialEndMs, in.PeriodStartMs, in.PeriodEndMs, cancel, cancelReqMs, canceledMs, in.Src, in.ReferralCode, ts, ts, preserve, preserve)
}

func checkUnlimitedInvoiceReplayTx(ctx context.Context, conn *sql.Conn, cfg config.UnlimitedPlanConfig, in UnlimitedInvoiceInput, now time.Time, out *UnlimitedStatus) (bool, error) {
	var ea string
	err := conn.QueryRowContext(ctx, `SELECT account_id FROM unlimited_subscription_invoices WHERE stripe_invoice_id=?`, in.InvoiceID).Scan(&ea)
	if err == nil {
		if ea != in.AccountID {
			return true, ErrStripeCustomerMismatch
		}
		*out, err = unlimitedStatusTx(ctx, conn, cfg, in.AccountID, now)
		return true, err
	}
	if !unlimNoRows(err) {
		return false, uErr("inv lookup", err)
	}
	if in.PaymentIntentID != "" {
		if used, err := hasRow(ctx, conn, "pi lookup", `SELECT EXISTS(SELECT 1 FROM prepaid_stripe_payments WHERE payment_intent_id=?1) OR EXISTS(SELECT 1 FROM unlimited_subscription_invoices WHERE payment_intent_id=?1)`, in.PaymentIntentID); err != nil {
			return false, err
		} else if used {
			return false, ErrUnlimitedPaymentIntentUsed
		}
	}
	return false, checkStripeCustomerOwnerTx(ctx, conn, in.AccountID, in.CustomerID)
}

func insertSubInvoiceTx(ctx context.Context, conn *sql.Conn, op string, in UnlimitedInvoiceInput, chargeID int64, now time.Time) error {
	subtotal := in.SubtotalCents
	if subtotal <= 0 {
		subtotal = in.AmountCents
	}
	fp := unlimTrim(in.CardFingerprint)
	if !cardFingerprintPattern.MatchString(fp) {
		fp = ""
	}
	return txExec(ctx, conn, op, `INSERT INTO unlimited_subscription_invoices (stripe_invoice_id,stripe_subscription_id,account_id,stripe_customer_id,charge_id,payment_intent_id,amount_cents,invoice_kind,subtotal_cents,discount_cents,promo_code,card_fingerprint,created_at_utc) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		in.InvoiceID, in.SubscriptionID, in.AccountID, in.CustomerID, chargeID, in.PaymentIntentID, in.AmountCents, unlimTrim(in.InvoiceKind), subtotal, max(in.DiscountCents, 0), NormalizePromoCode(in.PromoCode), fp, now.Format(unlimTSFmt))
}

func (s *Store) MintUnlimitedSubscriptionInvoice(ctx context.Context, in UnlimitedInvoiceInput, now time.Time) (UnlimitedStatus, error) {
	in.InvoiceID, in.SubscriptionID, in.AccountID = unlimTrim(in.InvoiceID), unlimTrim(in.SubscriptionID), unlimTrim(in.AccountID)
	in.CustomerID, in.PaymentIntentID, in.CardFingerprint = unlimTrim(in.CustomerID), unlimTrim(in.PaymentIntentID), unlimTrim(in.CardFingerprint)
	in.PromoCode, in.StripeCouponID = NormalizePromoCode(in.PromoCode), unlimTrim(in.StripeCouponID)
	if !validUnlimitedStripeID(in.InvoiceID) || !validUnlimitedStripeID(in.SubscriptionID) || !unlimitedAccountIDPattern.MatchString(in.AccountID) || !validUnlimitedStripeID(in.CustomerID) ||
		(in.PaymentIntentID != "" && !validUnlimitedStripeID(in.PaymentIntentID)) || in.AmountCents < 0 || in.DiscountCents < 0 || in.SubtotalCents < 0 {
		return UnlimitedStatus{}, ErrPlanInvalidInput
	}
	now = utcNow(now)
	if in.AmountCents == 0 {
		return s.GetUnlimitedStatus(ctx, in.AccountID, now)
	}
	if strings.EqualFold(unlimTrim(in.BillingReason), "subscription_update") || in.Agents < 1 || in.Agents > UnlimitedMaxAgents {
		return UnlimitedStatus{}, ErrPlanInvalidInput
	}
	isDiscounted := in.DiscountCents > 0 || in.PromoCode != ""
	if isDiscounted && !strings.EqualFold(unlimTrim(in.BillingReason), "subscription_create") {
		// Phase 1 promo coupons are duration=once on initial subscription creation only.
		// Renewals carrying an unexpected discount require operator review (503 retry),
		// never automatic refund/cancel.
		return UnlimitedStatus{}, ErrUnlimitedInvoiceAmount
	}
	kind, ok := ClassifyUnlimitedInvoiceWithDiscount(in.SubtotalCents, in.AmountCents, in.DiscountCents, in.Agents, in.SubStatus, in.CheckoutMode, in.PromoCode)
	if !ok {
		return UnlimitedStatus{}, ErrUnlimitedInvoiceAmount
	}
	in.InvoiceKind = kind
	if !isDiscounted && in.SubtotalCents == 0 {
		in.SubtotalCents = in.AmountCents
	}
	subStatus, stOK := normalizeUnlimitedSubStatus(in.SubStatus, kind)
	if !stOK || (kind == "trial" && in.CardFingerprint == "") {
		return UnlimitedStatus{}, ErrPlanInvalidInput
	}
	if kind == "trial" && (subStatus == "active" || subStatus == "") {
		subStatus = "trialing"
	}
	if kind == "trial" && in.PeriodStartMs > 0 {
		capEnd := in.PeriodStartMs + int64(UnlimitedTrialDuration/time.Millisecond)
		in.PeriodEndMs, in.TrialEndMs = min(in.PeriodEndMs, capEnd), min(in.TrialEndMs, capEnd)
	}
	if !unlimitedInvoicePeriodOK(kind, in.PeriodStartMs, in.PeriodEndMs) {
		return UnlimitedStatus{}, ErrUnlimitedInvoiceAmount
	}
	cfg := s.unlimitedPlanConfig()
	var out UnlimitedStatus
	var pendingEvents []UnlimitedSubscriptionEvent
	if err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		if handled, err := checkUnlimitedInvoiceReplayTx(ctx, conn, cfg, in, now, &out); err != nil || handled {
			return err
		}
		if strings.EqualFold(unlimTrim(in.BillingReason), "subscription_create") {
			// A Checkout page opened before a ban or lock can still be paid.
			if err := planPurchaseAllowedQ(ctx, conn, in.AccountID, RenewalLockPlanUnlimited); err != nil {
				return err
			}
		} else if err := planEndedAtOnceQ(ctx, conn, in.AccountID, RenewalLockPlanUnlimited); err != nil {
			return err // a renewal charged while Stripe had not ended the plan yet
		}
		noGrant := false
		if kind == "trial" {
			var err error
			if noGrant, err = hasRow(ctx, conn, "prior trial", `SELECT EXISTS(SELECT 1 FROM unlimited_subscription_invoices WHERE account_id=? AND charge_id>0 AND (invoice_kind='trial' OR (invoice_kind='' AND amount_cents=?)) AND stripe_invoice_id<>?)`, in.AccountID, UnlimitedTrialFeeCents, in.InvoiceID); err != nil {
				return err
			}
		}
		var es, sa string
		err := conn.QueryRowContext(ctx, `SELECT status,account_id FROM unlimited_subscriptions WHERE stripe_subscription_id=?`, in.SubscriptionID).Scan(&es, &sa)
		if err == nil && sa != in.AccountID {
			return ErrStripeCustomerMismatch
		}
		if err != nil && !unlimNoRows(err) {
			return uErr("sub status lookup", err)
		}
		revoked, err := stripeSubscriptionFeeRevokedTx(ctx, conn, in.SubscriptionID, now)
		if err != nil {
			return err
		}
		if err := refuseOtherLiveUnlimitedSubscriptionTx(ctx, conn, in.AccountID, in.SubscriptionID, "active"); err != nil {
			if !errors.Is(err, ErrUnlimitedStripeSubscriptionActive) {
				return err
			}
			noGrant = true
		}
		// A live balance or granted period: a card payment now would overlap it.
		balLive, err := hasRow(ctx, conn, "balance fee", `SELECT EXISTS(SELECT 1 FROM plan_fee_charges WHERE account_id=? AND tier='unlimited' AND funding<>? AND period_end_ms>? AND `+unrevokedFeeSQL+`)`, in.AccountID, UnlimitedFundingStripe, now.UnixMilli())
		if err != nil {
			return err
		}
		// Stripe may collect before a closure has canceled the subscription.
		closed, err := accountClosedQ(ctx, conn, in.AccountID)
		if err != nil {
			return err
		}
		if revoked || es == "canceled" || subStatus == "canceled" || balLive || closed {
			noGrant = true
		}
		if !noGrant {
			// A subscription's first granting invoice takes a seat under
			// max_active_subscribers and needs sales open; renewals need neither.
			prior, err := hasRow(ctx, conn, "prior grant", `SELECT EXISTS(SELECT 1 FROM unlimited_subscription_invoices WHERE stripe_subscription_id=? AND charge_id>0)`, in.SubscriptionID)
			if err != nil {
				return err
			}
			if !prior && (!cfg.SalesEnabled || !cfg.RevocationEnabled) {
				// Sales were closed (or revocation turned off) after the
				// checkout session was opened.
				noGrant = true
			} else if !prior {
				n, err := countUnlimitedSubscribersTx(ctx, conn, now.UnixMilli())
				if err != nil {
					return err
				}
				if n >= cfg.MaxActiveSubscribers {
					noGrant = true
				}
			}
		}
		if !noGrant && kind == "trial" {
			if noGrant, err = claimUnlimitedTrialTx(ctx, conn, in.AccountID, in.CustomerID, in.CardFingerprint, now); err != nil {
				return err
			}
		}
		partnerCodeToAttribute := ""
		if !noGrant && isDiscounted {
			var promoOK bool
			partnerCodeToAttribute, promoOK, err = redeemUnlimitedPromoTx(ctx, conn, in, kind, now)
			if err != nil {
				return err
			}
			if !promoOK {
				noGrant = true
			}
		}
		compatContract := int64(billingCompatContractUnlimitedSubscriptions)
		if isDiscounted && !noGrant {
			compatContract = billingCompatContractPromoCodes
		}
		if !noGrant && in.Agents > unlimitedLegacyMaxAgents {
			compatContract = billingCompatContractUnlimitedMultiSeat
		}
		if err := recordBillingCompatFloorExec(ctx, conn, compatContract); err != nil {
			return uErr("stripe compat", err)
		}
		if noGrant {
			if isDiscounted && in.PromoCode != "" && in.PromoReservationID > 0 {
				if _, err := conn.ExecContext(ctx, `UPDATE promo_redemptions SET status = 'released', updated_at_utc = ? WHERE id = ? AND promo_code = ? AND account_id = ? AND status = 'reserved'`, now.Format(promoTSFmt), in.PromoReservationID, in.PromoCode, in.AccountID); err != nil {
					return uErr("release refused promo", err)
				}
			}
			if err := insertSubInvoiceTx(ctx, conn, "record canceled inv", in, 0, now); err != nil {
				return err
			}
			nowMs := now.UnixMilli()
			res, err := conn.ExecContext(ctx, `UPDATE unlimited_subscriptions SET status='canceled',canceled_at_ms=CASE WHEN canceled_at_ms>0 THEN canceled_at_ms ELSE ? END,updated_at_utc=? WHERE stripe_subscription_id=? AND status IN (`+unlimitedLiveStatusSQL+`) AND NOT EXISTS(SELECT 1 FROM unlimited_subscription_invoices WHERE stripe_subscription_id=? AND charge_id>0)`, nowMs, now.Format(unlimTSFmt), in.SubscriptionID, in.SubscriptionID)
			if err != nil {
				return uErr("cancel nongrant sub", err)
			}
			if n, _ := res.RowsAffected(); n > 0 {
				pendingEvents = append(pendingEvents, UnlimitedSubscriptionEvent{
					EventID:              ledgerSubEventID("ledger:nongrant:", in.InvoiceID),
					StripeSubscriptionID: in.SubscriptionID,
					AccountID:            in.AccountID,
					EventType:            "ledger.nongrant_canceled",
					Status:               "canceled",
					Agents:               in.Agents,
					CanceledAtMs:         nowMs,
					EventCreatedMs:       nowMs,
				})
			}
			out, err = unlimitedStatusTx(ctx, conn, cfg, in.AccountID, now)
			return err
		}
		refCode := unlimTrim(in.ReferralCode)
		if refCode != "" && !unlimitedReferralPattern.MatchString(refCode) {
			refCode = ""
		}
		if refCode == "" {
			refCode = partnerCodeToAttribute
		}
		if err := upsertUnlimitedSubscriptionTx(ctx, conn, UnlimitedSubscriptionWrite{
			AccountID: in.AccountID, StripeSubscriptionID: in.SubscriptionID, StripeCustomerID: in.CustomerID,
			Mode: kind, Agents: in.Agents, Status: subStatus, TrialEndMs: in.TrialEndMs,
			PeriodStartMs: in.PeriodStartMs, PeriodEndMs: in.PeriodEndMs,
			ReferralCode: refCode,
		}, true, now); err != nil {
			return err
		}
		slices, err := unlimitedInvoiceSlices(kind, in.PeriodStartMs, in.PeriodEndMs, in.AmountCents*10_000)
		if err != nil {
			return err
		}
		prior, err := hasRow(ctx, conn, "prior fee", `SELECT EXISTS(SELECT 1 FROM plan_fee_charges WHERE account_id=? AND tier='unlimited' AND funding<>?)`, in.AccountID, UnlimitedFundingGrant)
		if err != nil {
			return err
		}
		evType, model, ts, firstCharge := "subscribe", unlimitedCoveredModel(cfg), now.Format(unlimTSFmt), int64(0)
		if prior {
			evType = "renew"
		}
		if kind != "trial" {
			if err := resetUnlimitedTrialCarryoverTx(ctx, conn, in.AccountID, in.PeriodStartMs, now.UnixMilli()); err != nil {
				return err
			}
		}
		for i, sl := range slices {
			key := "stripe:" + in.InvoiceID
			if kind == "annual" {
				key = fmt.Sprintf("stripe:%s:%d", in.InvoiceID, i)
			}
			res, err := conn.ExecContext(ctx, `INSERT INTO plan_fee_charges (account_id,tier,event_type,model,price_credits,agents,period_start_ms,period_end_ms,idempotency_key,created_at_utc,funding) VALUES (?,'unlimited',?,?,?,?,?,?,?,?,?)`,
				in.AccountID, evType, model, sl.price, in.Agents, sl.start, sl.end, key, ts, UnlimitedFundingStripe)
			if err != nil {
				return uErr("insert stripe fee", err)
			}
			if i == 0 {
				firstCharge, _ = res.LastInsertId()
			}
			evType = "renew"
		}
		if err := insertSubInvoiceTx(ctx, conn, "insert sub inv", in, firstCharge, now); err != nil {
			return err
		}
		if err := recordAccountCardFingerprintTx(ctx, conn, in.AccountID, in.CardFingerprint, "unlimited_"+kind, now); err != nil {
			return err
		}
		out, err = unlimitedStatusTx(ctx, conn, cfg, in.AccountID, now)
		return err
	}); err != nil {
		return UnlimitedStatus{}, err
	}
	s.recordSubEventsBestEffort(ctx, pendingEvents, now)
	return out, nil
}

type unlimitedSlice struct{ start, end, price int64 }

func unlimitedInvoiceSlices(kind string, start, end, totalCredits int64) ([]unlimitedSlice, error) {
	if kind != "annual" {
		return []unlimitedSlice{{start, end, totalCredits}}, nil
	}
	const n = int64(UnlimitedAnnualSlices)
	if totalCredits < n || end-start < n {
		return nil, ErrUnlimitedInvoiceAmount
	}
	bd, dr, bp, pr := (end-start)/n, (end-start)%n, totalCredits/n, totalCredits%n
	out, cur := make([]unlimitedSlice, 0, n), start
	for i := int64(0); i < n; i++ {
		dur, price := bd, bp
		if i >= n-dr {
			dur++
		}
		if i >= n-pr {
			price++
		}
		out = append(out, unlimitedSlice{cur, cur + dur, price})
		cur += dur
	}
	return out, nil
}

// BackfillUnlimitedSubscriptionAttribution sets src and referral_code from
// the Stripe subscription's checkout metadata on a row created without them
// (invoice.paid processed before the subscription event). Values already set
// never change.
func (s *Store) BackfillUnlimitedSubscriptionAttribution(ctx context.Context, sub, src, referral string, now time.Time) error {
	sub, src, referral = unlimTrim(sub), unlimTrim(src), unlimTrim(referral)
	if (src == "" && referral == "") || !validUnlimitedStripeID(sub) || !ValidUnlimitedAttribution(src, referral) {
		return nil
	}
	_, err := s.db.ExecContext(ctx, `UPDATE unlimited_subscriptions SET attribution_src=CASE WHEN attribution_src='' THEN ? ELSE attribution_src END, referral_code=CASE WHEN referral_code='' THEN ? ELSE referral_code END, updated_at_utc=? WHERE stripe_subscription_id=? AND ((attribution_src='' AND ?<>'') OR (referral_code='' AND ?<>''))`,
		src, referral, utcNow(now).Format(unlimTSFmt), sub, src, referral)
	if err != nil {
		return uErr("backfill attribution", err)
	}
	return nil
}

// RecordUnlimitedSubscriptionEvent appends a subscription lifecycle event to
// unlimited_subscription_events. Duplicate event_ids are ignored.
func (s *Store) RecordUnlimitedSubscriptionEvent(ctx context.Context, ev UnlimitedSubscriptionEvent, now time.Time) error {
	return insertSubEventTx(ctx, s.db, ev, now)
}

// recordSubEventsBestEffort appends telemetry events after the outer money-path
// transaction commits, ignoring any error so validation, trigger, or transient
// SQLite failures can never roll back or violate raw-transaction lint gates.
func (s *Store) recordSubEventsBestEffort(ctx context.Context, events []UnlimitedSubscriptionEvent, now time.Time) {
	for _, ev := range events {
		if err := s.RecordUnlimitedSubscriptionEvent(ctx, ev, now); err != nil {
			log.Printf("unlimited subscription event telemetry skipped: event_id=%s err=%v", ev.EventID, err)
		}
	}
}

func insertSubEventTx(ctx context.Context, db allowanceDB, ev UnlimitedSubscriptionEvent, now time.Time) error {
	ev.EventID = unlimTrim(ev.EventID)
	ev.StripeSubscriptionID = unlimTrim(ev.StripeSubscriptionID)
	ev.AccountID = unlimTrim(ev.AccountID)
	ev.EventType = unlimTrim(ev.EventType)
	status, stOK := normalizeUnlimitedSubStatus(ev.Status, "")
	if ev.EventID == "" || len(ev.EventID) > 255 ||
		!validUnlimitedStripeID(ev.StripeSubscriptionID) ||
		!unlimitedAccountIDPattern.MatchString(ev.AccountID) ||
		ev.EventType == "" || len(ev.EventType) > 64 || !stOK {
		return ErrPlanInvalidInput
	}
	agents := ev.Agents
	if agents <= 0 {
		agents = 1
	} else if agents > UnlimitedMaxAgents {
		agents = UnlimitedMaxAgents
	}
	canceledAtMs := max(ev.CanceledAtMs, 0)
	cancelAtMs := max(ev.CancelAtMs, 0)
	eventCreatedMs := max(ev.EventCreatedMs, 0)
	cancel := 0
	if ev.CancelAtPeriodEnd {
		cancel = 1
	}
	return txExecSingle(ctx, db, "record sub event", `INSERT OR IGNORE INTO unlimited_subscription_events (event_id,stripe_subscription_id,account_id,event_type,status,cancel_at_period_end,agents,canceled_at_ms,cancel_at_ms,event_created_ms,recorded_at_utc) VALUES (?,?,?,?,?,?,?,?,?,?,?)`,
		ev.EventID, ev.StripeSubscriptionID, ev.AccountID, ev.EventType, status, cancel, agents, canceledAtMs, cancelAtMs, eventCreatedMs, utcNow(now).Format(unlimTSFmt))
}

func txExecSingle(ctx context.Context, db allowanceDB, op, stmt string, args ...any) error {
	if _, err := db.ExecContext(ctx, stmt, args...); err != nil {
		return uErr(op, err)
	}
	return nil
}

func (s *Store) SetUnlimitedSubscriptionStatus(ctx context.Context, sub, status string, cancelAtPeriodEnd bool, periodStartMs, periodEndMs, trialEndMs int64, agents int, now time.Time) error {
	return s.SetUnlimitedSubscriptionStatusAt(ctx, sub, status, cancelAtPeriodEnd, periodStartMs, periodEndMs, trialEndMs, agents, 0, 0, now)
}

func (s *Store) SetUnlimitedSubscriptionStatusAt(ctx context.Context, sub, status string, cancelAtPeriodEnd bool, periodStartMs, periodEndMs, trialEndMs int64, agents int, canceledAtMs, eventTimeMs int64, now time.Time) error {
	sub = unlimTrim(sub)
	status, stOK := normalizeUnlimitedSubStatus(status, "")
	if !stOK || !validUnlimitedStripeID(sub) || agents < 0 || agents > UnlimitedMaxAgents {
		return ErrPlanInvalidInput
	}
	now, cancel := utcNow(now), 0
	if cancelAtPeriodEnd {
		cancel = 1
	}
	explicitEv := eventTimeMs > 0
	evMs := eventTimeMs
	if !explicitEv {
		evMs = now.UnixMilli()
	}
	cancelReqMs := int64(0)
	if cancel == 1 && explicitEv {
		cancelReqMs = eventTimeMs
	}
	return s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		var a, es string
		err := conn.QueryRowContext(ctx, `SELECT account_id,status FROM unlimited_subscriptions WHERE stripe_subscription_id=?`, sub).Scan(&a, &es)
		if unlimNoRows(err) {
			return ErrUnlimitedSubscriptionNotFound
		}
		if err != nil {
			return uErr("sub status lookup", err)
		}
		if es == "canceled" {
			status = "canceled"
		} else if status, err = canceledIfStripeRevokedTx(ctx, conn, sub, status, now); err != nil {
			return err
		}
		if err := refuseOtherLiveUnlimitedSubscriptionTx(ctx, conn, a, sub, status); err != nil {
			return err
		}
		canceledMs := int64(0)
		if status == "canceled" {
			canceledMs = canceledAtMs
			if canceledMs <= 0 {
				canceledMs = evMs
			}
		}
		res, err := conn.ExecContext(ctx, `UPDATE unlimited_subscriptions SET status=?,cancel_at_period_end=?,cancel_requested_at_ms=CASE WHEN ?='canceled' THEN cancel_requested_at_ms WHEN ?=1 THEN CASE WHEN ?>cancel_requested_at_ms THEN ? ELSE cancel_requested_at_ms END ELSE 0 END,canceled_at_ms=CASE WHEN canceled_at_ms>0 THEN canceled_at_ms WHEN ?>0 THEN ? ELSE 0 END,trial_end_ms=CASE WHEN ?>0 THEN ? ELSE trial_end_ms END,current_period_start_ms=CASE WHEN ?>0 THEN ? ELSE current_period_start_ms END,current_period_end_ms=CASE WHEN ?>0 THEN ? ELSE current_period_end_ms END,agents=CASE WHEN ? BETWEEN 1 AND ? THEN ? ELSE agents END,updated_at_utc=? WHERE stripe_subscription_id=?`,
			status, cancel, status, cancel, cancelReqMs, cancelReqMs, canceledMs, canceledMs, trialEndMs, trialEndMs, periodStartMs, periodStartMs, periodEndMs, periodEndMs, agents, UnlimitedMaxAgents, agents, now.Format(unlimTSFmt), sub)
		if err != nil {
			return uErr("update sub status", err)
		}
		rows, err := res.RowsAffected()
		if err != nil {
			return uErr("sub status rows", err)
		}
		if rows == 0 {
			return ErrUnlimitedSubscriptionNotFound
		}
		if agents > unlimitedLegacyMaxAgents && agents <= UnlimitedMaxAgents {
			if err := recordBillingCompatFloorExec(ctx, conn, billingCompatContractUnlimitedMultiSeat); err != nil {
				return uErr("sub status multi-seat compat", err)
			}
		}
		return nil
	})
}

func (s *Store) RevokeUnlimitedSubscriptionPayment(ctx context.Context, eventID, eventType, paymentIntentID, reason string, now time.Time) (UnlimitedRevokeResult, error) {
	return s.finishUnlimitedPayment(ctx, eventID, eventType, paymentIntentID, reason, "", 0, false, now)
}

func (s *Store) RecordUnlimitedSubscriptionDispute(ctx context.Context, eventID, disputeID, paymentIntentID string, amountCredits int64, now time.Time) (UnlimitedRevokeResult, error) {
	if unlimTrim(disputeID) == "" || amountCredits <= 0 {
		return UnlimitedRevokeResult{}, ErrPrepaidInvalid
	}
	return s.finishUnlimitedPayment(ctx, eventID, "charge.dispute.created", paymentIntentID, UnlimitedRevokeReasonStripeDispute, disputeID, amountCredits, true, now)
}

func (s *Store) finishUnlimitedPayment(ctx context.Context, eventID, eventType, pi, reason, disputeID string, amountCredits int64, freeze bool, now time.Time) (UnlimitedRevokeResult, error) {
	eventID, pi = unlimTrim(eventID), unlimTrim(pi)
	if eventID == "" || pi == "" || !validUnlimitedStripeID(pi) {
		return UnlimitedRevokeResult{}, nil
	}
	now = utcNow(now)
	var a, sub, cus string
	err := s.db.QueryRowContext(ctx, `SELECT i.account_id,i.stripe_subscription_id,COALESCE(NULLIF(i.stripe_customer_id,''),s.stripe_customer_id,'') FROM unlimited_subscription_invoices i LEFT JOIN unlimited_subscriptions s ON s.stripe_subscription_id=i.stripe_subscription_id WHERE i.payment_intent_id=? LIMIT 1`, pi).Scan(&a, &sub, &cus)
	if unlimNoRows(err) {
		return UnlimitedRevokeResult{}, nil
	}
	if err != nil {
		return UnlimitedRevokeResult{}, uErr("inv payment lookup", err)
	}
	var pendingEvents []UnlimitedSubscriptionEvent
	if err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		return applyUnlimitedPaymentTx(ctx, conn, s.unlimitedPlanConfig(), eventID, eventType, pi, a, sub, cus, reason, disputeID, amountCredits, freeze, now, &pendingEvents)
	}); err != nil {
		return UnlimitedRevokeResult{}, err
	}
	s.recordSubEventsBestEffort(ctx, pendingEvents, now)
	return UnlimitedRevokeResult{AccountID: a, SubscriptionID: sub, Handled: true}, nil
}

func countLiveStripeFeesTx(ctx context.Context, conn *sql.Conn, a, scopeSQL, scopeArg string, now time.Time) (int, error) {
	var n int
	err := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM plan_fee_charges WHERE account_id=? AND funding=? AND period_end_ms>? AND `+unrevokedFeeSQL+scopeSQL, a, UnlimitedFundingStripe, now.UnixMilli(), scopeArg).Scan(&n)
	return n, err
}

func applyUnlimitedPaymentTx(ctx context.Context, conn *sql.Conn, cfg config.UnlimitedPlanConfig, eventID, eventType, pi, a, sub, cus, reason, disputeID string, amountCredits int64, freeze bool, now time.Time, pendingEvents *[]UnlimitedSubscriptionEvent) error {
	if reason != UnlimitedRevokeReasonStripeRefund && reason != UnlimitedRevokeReasonStripeDispute {
		return ErrPlanInvalidInput
	}
	scopeSQL, scopeArg := unlimitedPIFeeSQL, pi
	if freeze {
		scopeSQL, scopeArg = unlimitedSubFeeSQL, sub
	}
	live, err := countLiveStripeFeesTx(ctx, conn, a, scopeSQL, scopeArg, now)
	if err != nil {
		return uErr("live stripe count", err)
	}
	ts := now.Format(unlimTSFmt)
	ev, err := conn.ExecContext(ctx, `INSERT OR IGNORE INTO prepaid_stripe_events (event_id,event_type,payment_intent_id,account_id,processed_at_utc) VALUES (?,?,?,?,?)`, eventID, eventType, pi, a, ts)
	if err != nil {
		return uErr("record stripe event", err)
	}
	if n, _ := ev.RowsAffected(); n == 0 {
		var pt, ppi, pa string
		if err := conn.QueryRowContext(ctx, `SELECT event_type,payment_intent_id,account_id FROM prepaid_stripe_events WHERE event_id=?`, eventID).Scan(&pt, &ppi, &pa); err != nil {
			return uErr("lookup stripe event", err)
		}
		if pt != eventType || ppi != pi || pa != a {
			return ErrPlanIdempotencyConflict
		}
		return nil
	}
	if disputeID = unlimTrim(disputeID); disputeID != "" {
		if dup, err := hasRow(ctx, conn, "lookup dispute", `SELECT EXISTS(SELECT 1 FROM prepaid_stripe_disputes WHERE dispute_id=?)`, disputeID); err != nil || dup {
			return err
		}
	}
	granted, err := hasRow(ctx, conn, "granted inv", `SELECT EXISTS(SELECT 1 FROM unlimited_subscription_invoices WHERE payment_intent_id=? AND charge_id>0)`, pi)
	if err != nil || (!granted && !freeze) {
		return err
	}
	if granted {
		if live > 0 && !cfg.RevocationEnabled {
			return ErrUnlimitedRevocationDisabled
		}
		if live > 0 {
			if err := revokeStripeFundedUnlimitedTx(ctx, conn, a, sub, scopeSQL, scopeArg, reason, eventID, now); err != nil {
				return err
			}
		}
		promoTarget := "voided"
		promoWhere := "status = 'redeemed'"
		if reason == UnlimitedRevokeReasonStripeDispute {
			promoTarget = "clawed_back"
			promoWhere = "status IN ('redeemed','voided')"
		}
		if err := txExec(ctx, conn, "update promo status",
			`UPDATE promo_redemptions SET status = ?, updated_at_utc = ? WHERE source_ref IN (SELECT stripe_invoice_id FROM unlimited_subscription_invoices WHERE payment_intent_id = ? AND charge_id > 0) AND `+promoWhere,
			promoTarget, now.Format(promoTSFmt), pi); err != nil {
			return err
		}
		cancel := freeze
		if !cancel {
			rem, err := countLiveStripeFeesTx(ctx, conn, a, unlimitedSubFeeSQL, sub, now)
			if err != nil {
				return uErr("rem stripe count", err)
			}
			cancel = rem == 0
		}
		if cancel {
			nowMs := now.UnixMilli()
			if err := txExec(ctx, conn, "cancel sub", `UPDATE unlimited_subscriptions SET status='canceled',canceled_at_ms=CASE WHEN canceled_at_ms>0 THEN canceled_at_ms ELSE ? END,updated_at_utc=? WHERE stripe_subscription_id=?`, nowMs, ts, sub); err != nil {
				return err
			}
			evID := ledgerSubEventID("ledger:cancel:", eventID)
			evType := "ledger." + eventType
			if len(evType) > 64 {
				evType = evType[:64]
			}
			var subAgents, subCancelAtEnd int
			var subCanceledAtMs int64
			if err := conn.QueryRowContext(ctx, `SELECT agents, cancel_at_period_end, canceled_at_ms FROM unlimited_subscriptions WHERE stripe_subscription_id=?`, sub).Scan(&subAgents, &subCancelAtEnd, &subCanceledAtMs); err == nil {
				evCanceledMs := subCanceledAtMs
				if evCanceledMs <= 0 {
					evCanceledMs = nowMs
				}
				*pendingEvents = append(*pendingEvents, UnlimitedSubscriptionEvent{
					EventID:              evID,
					StripeSubscriptionID: sub,
					AccountID:            a,
					EventType:            evType,
					Status:               "canceled",
					CancelAtPeriodEnd:    subCancelAtEnd != 0,
					Agents:               subAgents,
					CanceledAtMs:         evCanceledMs,
					EventCreatedMs:       nowMs,
				})
			}
		}
	}
	if disputeID != "" {
		if err := txExec(ctx, conn, "insert dispute", `INSERT INTO prepaid_stripe_disputes (dispute_id,payment_intent_id,account_id,amount_credits,clawed_back_credits,shortfall_credits,status,created_at_utc,updated_at_utc) VALUES (?,?,?,?,0,0,'open',?,?)`, disputeID, pi, a, amountCredits, ts, ts); err != nil {
			return err
		}
	}
	if freeze {
		res, err := conn.ExecContext(ctx, `UPDATE prepaid_stripe_customers SET dispute_frozen=1,updated_at_utc=? WHERE account_id=?`, ts, a)
		if err != nil {
			return uErr("freeze customer", err)
		}
		if n, _ := res.RowsAffected(); n == 0 && cus != "" {
			if err := txExec(ctx, conn, "insert frozen cust", `INSERT INTO prepaid_stripe_customers (account_id,stripe_customer_id,dispute_frozen,created_at_utc,updated_at_utc) VALUES (?,?,1,?,?)`, a, cus, ts, ts); err != nil {
				return err
			}
		}
		if err := txExec(ctx, conn, "disable auto-recharge", `UPDATE prepaid_stripe_auto_recharge SET enabled=0,circuit_open=1,last_error_code='dispute_frozen',updated_at_utc=? WHERE account_id=?`, ts, a); err != nil {
			return err
		}
	}
	return nil
}

// revokeStripeFundedUnlimitedTx revokes the live stripe-funded fees in scope,
// then every live seat sibling (MintUnlimitedSeatInvoice) of subscription sub
// that shares a window with one of them: refunding a period must also end
// the seats added to it. A seat invoice refund revokes only its siblings.
func revokeStripeFundedUnlimitedTx(ctx context.Context, conn *sql.Conn, a, sub, scopeSQL, scopeArg, reason, eventID string, now time.Time) error {
	if err := recordBillingCompatFloorExec(ctx, conn, billingCompatContractUnlimitedRevocation); err != nil {
		return err
	}
	ts, nowMs := now.UTC().Format(unlimTSFmt), now.UnixMilli()
	if err := txExec(ctx, conn, "revoke stripe fee", `INSERT INTO plan_fee_revocations (charge_id,account_id,reason,restore_credits,actor,idempotency_key,created_at_utc) SELECT id, ?, ?, 0, ?, 'stripe-revoke:'||?||':'||id, ? FROM plan_fee_charges WHERE account_id=? AND tier='unlimited' AND funding=? AND period_end_ms>? AND `+unrevokedFeeSQL+scopeSQL,
		a, reason, UnlimitedRevokeActorStripeWebhook, eventID, ts, a, UnlimitedFundingStripe, nowMs, scopeArg); err != nil {
		return err
	}
	prefix := "stripe-revoke:" + eventID + ":"
	return txExec(ctx, conn, "revoke seat siblings", `INSERT INTO plan_fee_revocations (charge_id,account_id,reason,restore_credits,actor,idempotency_key,created_at_utc) SELECT id, ?, ?, 0, ?, ?||id, ? FROM plan_fee_charges WHERE account_id=? AND tier='unlimited' AND funding=? AND period_end_ms>? AND `+unrevokedFeeSQL+unlimitedSubFeeSQL+` AND substr(idempotency_key,1,7)='stripe:' AND instr(idempotency_key,':seat:')>0 AND EXISTS (SELECT 1 FROM plan_fee_revocations r JOIN plan_fee_charges b ON b.id=r.charge_id WHERE r.account_id=plan_fee_charges.account_id AND substr(r.idempotency_key,1,length(?))=? AND b.period_start_ms=plan_fee_charges.period_start_ms AND b.period_end_ms=plan_fee_charges.period_end_ms)`,
		a, reason, UnlimitedRevokeActorStripeWebhook, prefix, ts, a, UnlimitedFundingStripe, nowMs, sub, prefix, prefix)
}

func attachUnlimitedBillingStatus(ctx context.Context, q allowanceDB, cfg config.UnlimitedPlanConfig, a string, now time.Time, st *UnlimitedStatus) error {
	st.CancelAtPeriodEnd, st.TrialActive, st.TrialEligible = false, false, false
	st.SubscriptionStatus, st.RenewalDateUTC, st.TrialEndsUTC, st.SubscriptionMode, st.SubscriptionSeats = "", "", "", "", 0
	var err error
	if st.RenewalLocked, st.SubscriptionsUnavailable, err = planLockFlagsQ(ctx, q, a, RenewalLockPlanUnlimited, ""); err != nil {
		return err
	}
	var customerID string
	if err := q.QueryRowContext(ctx, `SELECT stripe_customer_id FROM prepaid_stripe_customers WHERE account_id=?`, a).Scan(&customerID); err != nil && !unlimNoRows(err) {
		return uErr("trial customer", err)
	}
	used, err := unlimitedTrialUsedTx(ctx, q, a, customerID)
	if err != nil {
		return err
	}
	st.TrialEligible, st.TrialCardRefusedUTC = cfg.TrialEnabled && !used && !st.RenewalLocked && !st.SubscriptionsUnavailable, ""
	if st.TrialEligible {
		if st.TrialCardRefusedUTC, err = unlimitedTrialCardRefusedUTC(ctx, q, a, now, 0); err != nil {
			return err
		}
	}
	var mode, status string
	var cancel, seats int
	var trialEnd, periodStart, periodEnd int64
	err = q.QueryRowContext(ctx, `SELECT mode,status,cancel_at_period_end,trial_end_ms,current_period_start_ms,current_period_end_ms,agents FROM unlimited_subscriptions WHERE account_id=? ORDER BY CASE WHEN status IN (`+unlimitedLiveStatusSQL+`) THEN 0 ELSE 1 END,id DESC LIMIT 1`, a).Scan(&mode, &status, &cancel, &trialEnd, &periodStart, &periodEnd, &seats)
	if unlimNoRows(err) {
		return nil
	}
	if err != nil {
		return uErr("sub status", err)
	}
	st.SubscriptionStatus, st.CancelAtPeriodEnd, st.SubscriptionMode, st.SubscriptionSeats = status, cancel != 0, mode, seats
	if cfg.TrialEnabled && mode == UnlimitedModeTrial && status == "incomplete" {
		// The refused payment leaves its subscription incomplete until the
		// Checkout page ends. That uses up the trial for now, but the buyer
		// still has to be told why this payment failed.
		if st.TrialCardRefusedUTC, err = unlimitedTrialCardRefusedUTC(ctx, q, a, now, periodStart); err != nil {
			return err
		}
	}
	if periodEnd > 0 {
		st.RenewalDateUTC = time.UnixMilli(periodEnd).UTC().Format(time.RFC3339)
	}
	if st.Active && unlimitedStatusIsLive(status) && (mode == "trial" || status == "trialing") && trialEnd > now.UnixMilli() {
		st.TrialActive = true
		st.TrialEndsUTC = time.UnixMilli(trialEnd).UTC().Format(time.RFC3339)
	}
	return nil
}
