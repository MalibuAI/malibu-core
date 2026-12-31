package billing

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Unlimited card subscriptions (SPEC-005 I.10): checkout pre-checks, the
// account's live card subscription, seat-change invoices and the lookups the
// Stripe webhook needs to undo a payment that granted nothing.

var (
	// ErrUnlimitedModeUnavailable means the requested card mode (trial or
	// annual) is turned off in unlimited_plan config.
	ErrUnlimitedModeUnavailable = errors.New("plans: unlimited card mode is not available")
	// ErrUnlimitedTrialUsed means the account, its Stripe customer or its card
	// already had the trial.
	ErrUnlimitedTrialUsed = errors.New("plans: unlimited trial already used")
	// ErrUnlimitedBalancePeriodActive means a balance-funded period is live, so
	// a card subscription would grant nothing until it ends.
	ErrUnlimitedBalancePeriodActive = errors.New("plans: balance-funded unlimited period is active")
	// ErrUnlimitedCardRevocationOff refuses card checkout while
	// unlimited_plan.revocation_enabled is false: a refund or dispute could
	// not end the period, so card sales stay closed until it is on.
	ErrUnlimitedCardRevocationOff = errors.New("plans: unlimited card checkout needs revocation enabled")
	// ErrUnlimitedSeatsInTrial refuses a seat change during the trial.
	ErrUnlimitedSeatsInTrial = errors.New("plans: seats cannot change during the unlimited trial")
)

// Card checkout modes.
const (
	UnlimitedModeTrial   = "trial"
	UnlimitedModeMonthly = "monthly"
	UnlimitedModeAnnual  = "annual"
)

// UnlimitedCheckoutCheck is what a checkout needs to know about the account.
type UnlimitedCheckoutCheck struct {
	StripeCustomerID string
}

// UnlimitedCardSubscription is the account's newest live card subscription.
type UnlimitedCardSubscription struct {
	AccountID, StripeSubscriptionID, StripeCustomerID, Mode, Status string
	Agents                                                          int
	CancelAtPeriodEnd                                               bool
	CurrentPeriodEndMs                                              int64
}

// UnlimitedInvoiceGrant is how the ledger recorded a Stripe invoice.
type UnlimitedInvoiceGrant struct {
	Found, Granted                                     bool
	AccountID, SubscriptionID, PaymentIntentID, Status string
}

// UnlimitedCheckoutPrecheck refuses a card checkout that could not grant an
// entitlement. The webhook re-checks everything at payment time; this only
// spares the buyer a payment that would be refunded.
func (s *Store) UnlimitedCheckoutPrecheck(ctx context.Context, accountID, mode string, seats int, now time.Time) (UnlimitedCheckoutCheck, error) {
	accountID, mode = unlimTrim(accountID), strings.ToLower(unlimTrim(mode))
	if !unlimitedAccountIDPattern.MatchString(accountID) || seats < 1 || seats > UnlimitedMaxAgents {
		return UnlimitedCheckoutCheck{}, ErrPlanInvalidInput
	}
	cfg := s.unlimitedPlanConfig()
	switch mode {
	case UnlimitedModeMonthly:
	case UnlimitedModeTrial:
		if seats != 1 {
			return UnlimitedCheckoutCheck{}, ErrPlanInvalidInput
		}
		if !cfg.TrialEnabled {
			return UnlimitedCheckoutCheck{}, ErrUnlimitedModeUnavailable
		}
	case UnlimitedModeAnnual:
		if !cfg.AnnualEnabled {
			return UnlimitedCheckoutCheck{}, ErrUnlimitedModeUnavailable
		}
	default:
		return UnlimitedCheckoutCheck{}, ErrPlanInvalidInput
	}
	if !cfg.SalesEnabled {
		return UnlimitedCheckoutCheck{}, ErrUnlimitedSalesClosed
	}
	if !cfg.RevocationEnabled {
		return UnlimitedCheckoutCheck{}, ErrUnlimitedCardRevocationOff
	}
	now = utcNow(now)
	nowMs := now.UnixMilli()
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return UnlimitedCheckoutCheck{}, uErr("precheck tx", err)
	}
	defer func() { _ = tx.Rollback() }()
	var out UnlimitedCheckoutCheck
	var frozen int
	err = tx.QueryRowContext(ctx, `SELECT stripe_customer_id,dispute_frozen FROM prepaid_stripe_customers WHERE account_id=?`, accountID).Scan(&out.StripeCustomerID, &frozen)
	if err != nil && !unlimNoRows(err) {
		return UnlimitedCheckoutCheck{}, uErr("precheck customer", err)
	}
	if frozen != 0 {
		return UnlimitedCheckoutCheck{}, ErrStripeAccountFrozen
	}
	if err := cardPaymentsAllowedQ(ctx, tx, accountID); err != nil {
		return UnlimitedCheckoutCheck{}, err
	}
	if err := planPurchaseAllowedQ(ctx, tx, accountID, RenewalLockPlanUnlimited); err != nil {
		return UnlimitedCheckoutCheck{}, err
	}
	if live, err := hasRow(ctx, tx, "precheck sub", `SELECT EXISTS(SELECT 1 FROM unlimited_subscriptions WHERE account_id=? AND status IN (`+unlimitedLiveStatusSQL+`))`, accountID); err != nil {
		return UnlimitedCheckoutCheck{}, err
	} else if live {
		return UnlimitedCheckoutCheck{}, ErrUnlimitedStripeSubscriptionActive
	}
	if live, err := hasRow(ctx, tx, "precheck fee", `SELECT EXISTS(SELECT 1 FROM plan_fee_charges WHERE account_id=? AND tier='unlimited' AND period_end_ms>? AND `+unrevokedFeeSQL+`)`, accountID, nowMs); err != nil {
		return UnlimitedCheckoutCheck{}, err
	} else if live {
		return UnlimitedCheckoutCheck{}, ErrUnlimitedBalancePeriodActive
	}
	if mode == UnlimitedModeTrial {
		used, err := unlimitedTrialUsedTx(ctx, tx, accountID, out.StripeCustomerID)
		if err != nil {
			return UnlimitedCheckoutCheck{}, err
		}
		if used {
			return UnlimitedCheckoutCheck{}, ErrUnlimitedTrialUsed
		}
	}
	n, err := countUnlimitedSubscribersTx(ctx, tx, nowMs)
	if err != nil {
		return UnlimitedCheckoutCheck{}, err
	}
	if n >= cfg.MaxActiveSubscribers {
		return UnlimitedCheckoutCheck{}, ErrUnlimitedSoldOut
	}
	return out, nil
}

// unlimitedTrialUsedTx reports whether the account, or the Stripe customer it
// pays with, already had the trial. A trial that was refused at mint (and
// refunded) does not count; a live trial subscription whose invoice has not
// landed yet does. The card is checked when the trial
// invoice is paid (claimUnlimitedTrialTx), since checkout does not know it.
func unlimitedTrialUsedTx(ctx context.Context, q allowanceDB, accountID, customerID string) (bool, error) {
	if used, err := hasRow(ctx, q, "trial used", `SELECT EXISTS(SELECT 1 FROM unlimited_trial_fingerprints WHERE account_id=?1)
 OR EXISTS(SELECT 1 FROM unlimited_subscription_invoices WHERE account_id=?1 AND charge_id>0 AND (invoice_kind='trial' OR (invoice_kind='' AND amount_cents=?2)))
 OR EXISTS(SELECT 1 FROM unlimited_subscriptions WHERE account_id=?1 AND mode='trial' AND status IN (`+unlimitedLiveStatusSQL+`))`, accountID, UnlimitedTrialFeeCents); err != nil || used {
		return used, err
	}
	if customerID == "" {
		return false, nil
	}
	return hasRow(ctx, q, "trial customer", `SELECT EXISTS(SELECT 1 FROM unlimited_trial_fingerprints WHERE stripe_customer_id=?)`, customerID)
}

// GetUnlimitedCardSubscription returns the account's newest live card
// subscription.
func (s *Store) GetUnlimitedCardSubscription(ctx context.Context, accountID string) (UnlimitedCardSubscription, bool, error) {
	accountID = unlimTrim(accountID)
	if !unlimitedAccountIDPattern.MatchString(accountID) {
		return UnlimitedCardSubscription{}, false, ErrPlanInvalidInput
	}
	var out UnlimitedCardSubscription
	var cancel int
	err := s.db.QueryRowContext(ctx, `SELECT account_id,stripe_subscription_id,stripe_customer_id,mode,status,agents,cancel_at_period_end,current_period_end_ms FROM unlimited_subscriptions WHERE account_id=? AND status IN (`+unlimitedLiveStatusSQL+`) ORDER BY id DESC LIMIT 1`, accountID).
		Scan(&out.AccountID, &out.StripeSubscriptionID, &out.StripeCustomerID, &out.Mode, &out.Status, &out.Agents, &cancel, &out.CurrentPeriodEndMs)
	if unlimNoRows(err) {
		return UnlimitedCardSubscription{}, false, nil
	}
	if err != nil {
		return UnlimitedCardSubscription{}, false, uErr("card sub", err)
	}
	out.CancelAtPeriodEnd = cancel != 0
	return out, true, nil
}

// GetUnlimitedSubscriptionByID returns a card subscription row by its Stripe
// id, whatever its status.
func (s *Store) GetUnlimitedSubscriptionByID(ctx context.Context, sub string) (UnlimitedCardSubscription, bool, error) {
	sub = unlimTrim(sub)
	if !validUnlimitedStripeID(sub) {
		return UnlimitedCardSubscription{}, false, ErrPlanInvalidInput
	}
	var out UnlimitedCardSubscription
	var cancel int
	err := s.db.QueryRowContext(ctx, `SELECT account_id,stripe_subscription_id,stripe_customer_id,mode,status,agents,cancel_at_period_end,current_period_end_ms FROM unlimited_subscriptions WHERE stripe_subscription_id=?`, sub).
		Scan(&out.AccountID, &out.StripeSubscriptionID, &out.StripeCustomerID, &out.Mode, &out.Status, &out.Agents, &cancel, &out.CurrentPeriodEndMs)
	if unlimNoRows(err) {
		return UnlimitedCardSubscription{}, false, nil
	}
	if err != nil {
		return UnlimitedCardSubscription{}, false, uErr("sub by id", err)
	}
	out.CancelAtPeriodEnd = cancel != 0
	return out, true, nil
}

// GetUnlimitedInvoiceGrant reports whether a recorded Stripe invoice granted
// an entitlement (charge_id > 0) and the status of its subscription.
func (s *Store) GetUnlimitedInvoiceGrant(ctx context.Context, invoiceID string) (UnlimitedInvoiceGrant, error) {
	invoiceID = unlimTrim(invoiceID)
	if !validUnlimitedStripeID(invoiceID) {
		return UnlimitedInvoiceGrant{}, ErrPlanInvalidInput
	}
	var out UnlimitedInvoiceGrant
	var charge int64
	err := s.db.QueryRowContext(ctx, `SELECT i.account_id,i.stripe_subscription_id,i.payment_intent_id,i.charge_id,COALESCE(s.status,'') FROM unlimited_subscription_invoices i LEFT JOIN unlimited_subscriptions s ON s.stripe_subscription_id=i.stripe_subscription_id WHERE i.stripe_invoice_id=?`, invoiceID).
		Scan(&out.AccountID, &out.SubscriptionID, &out.PaymentIntentID, &charge, &out.Status)
	if unlimNoRows(err) {
		return UnlimitedInvoiceGrant{}, nil
	}
	if err != nil {
		return UnlimitedInvoiceGrant{}, uErr("invoice grant", err)
	}
	out.Found, out.Granted = true, charge > 0
	return out, nil
}

// UnlimitedCardPriceCents is the card price in cents of one period of mode
// for seats seats (the trial is a flat fee for one seat).
func UnlimitedCardPriceCents(mode string, seats int) int64 {
	switch mode {
	case UnlimitedModeTrial:
		return UnlimitedTrialFeeCents
	case UnlimitedModeMonthly:
		return UnlimitedMonthlyCentsPerSeat * int64(seats)
	case UnlimitedModeAnnual:
		return UnlimitedAnnualCentsPerSeat * int64(seats)
	}
	return 0
}

// MintUnlimitedSeatInvoice records a paid seat-increase (proration) invoice
// of a card subscription. Every live period of the subscription gets a
// sibling fee row with the same window and the new seat count, so the newer
// row (same start, higher id) sets the seats and fair-use counters carry on.
// The invoice amount is split over the siblings. A seat invoice that cannot
// grant (no live granted period, seats not raised, amount above the full
// price of the added seats, the subscription canceled, or the account closed)
// is recorded with charge_id 0, and the caller refunds it.
func (s *Store) MintUnlimitedSeatInvoice(ctx context.Context, in UnlimitedInvoiceInput, now time.Time) (UnlimitedStatus, error) {
	in.InvoiceID, in.SubscriptionID, in.AccountID = unlimTrim(in.InvoiceID), unlimTrim(in.SubscriptionID), unlimTrim(in.AccountID)
	in.CustomerID, in.PaymentIntentID = unlimTrim(in.CustomerID), unlimTrim(in.PaymentIntentID)
	if !validUnlimitedStripeID(in.InvoiceID) || !validUnlimitedStripeID(in.SubscriptionID) || !unlimitedAccountIDPattern.MatchString(in.AccountID) || !validUnlimitedStripeID(in.CustomerID) ||
		(in.PaymentIntentID != "" && !validUnlimitedStripeID(in.PaymentIntentID)) || in.AmountCents < 0 || in.Agents < 1 || in.Agents > UnlimitedMaxAgents {
		return UnlimitedStatus{}, ErrPlanInvalidInput
	}
	now = utcNow(now)
	if in.DiscountCents > 0 {
		// Phase 1 promo coupons are duration=once on initial subscription_create only.
		// Discounted seat invoices are rejected and refunded without granting seats.
		return UnlimitedStatus{}, ErrUnlimitedInvoiceAmount
	}
	if in.AmountCents == 0 {
		return s.GetUnlimitedStatus(ctx, in.AccountID, now)
	}
	in.InvoiceKind = "seat"
	if in.SubtotalCents <= 0 {
		in.SubtotalCents = in.AmountCents
	}
	cfg := s.unlimitedPlanConfig()
	nowMs := now.UnixMilli()
	var out UnlimitedStatus
	err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		if handled, err := checkUnlimitedInvoiceReplayTx(ctx, conn, cfg, in, now, &out); err != nil || handled {
			return err
		}
		if err := planEndedAtOnceQ(ctx, conn, in.AccountID, RenewalLockPlanUnlimited); err != nil {
			return err
		}
		var sa, mode, status string
		err := conn.QueryRowContext(ctx, `SELECT account_id,mode,status FROM unlimited_subscriptions WHERE stripe_subscription_id=?`, in.SubscriptionID).Scan(&sa, &mode, &status)
		if unlimNoRows(err) {
			return ErrUnlimitedSubscriptionNotFound
		}
		if err != nil {
			return uErr("seat sub", err)
		}
		if sa != in.AccountID {
			return ErrStripeCustomerMismatch
		}
		type period struct{ start, end, agents int64 }
		rows, err := conn.QueryContext(ctx, `SELECT period_start_ms,period_end_ms,MAX(agents) FROM plan_fee_charges WHERE account_id=? AND tier='unlimited' AND funding=? AND period_end_ms>? AND `+unrevokedFeeSQL+unlimitedSubFeeSQL+` GROUP BY period_start_ms,period_end_ms ORDER BY period_start_ms`, in.AccountID, UnlimitedFundingStripe, nowMs, in.SubscriptionID)
		if err != nil {
			return uErr("seat periods", err)
		}
		var periods []period
		for rows.Next() {
			var p period
			if err := rows.Scan(&p.start, &p.end, &p.agents); err != nil {
				_ = rows.Close()
				return uErr("seat period scan", err)
			}
			periods = append(periods, p)
		}
		if err := rows.Close(); err != nil {
			return uErr("seat periods close", err)
		}
		// Every live window of one subscription carries the same seat count
		// (a seat invoice adds a sibling to each), so the added seats are the
		// same in each window. The cap is the full price of the added seats
		// for one window; Stripe's proration is never more than that.
		grant := len(periods) > 0 && unlimitedStatusIsLive(status) && mode != UnlimitedModeTrial
		var maxCents int64
		for _, p := range periods {
			if p.agents >= int64(in.Agents) {
				grant = false
			}
			added := int64(in.Agents) - p.agents
			switch mode {
			case UnlimitedModeAnnual:
				maxCents = max(maxCents, added*UnlimitedAnnualCentsPerSeat)
			default:
				maxCents = max(maxCents, added*UnlimitedMonthlyCentsPerSeat)
			}
		}
		if in.AmountCents > maxCents {
			grant = false
		}
		if closed, err := accountClosedQ(ctx, conn, in.AccountID); err != nil {
			return err
		} else if closed {
			grant = false
		}
		// Each sibling row must carry at least one credit (amount in credits
		// = cents x 10_000, so this only refuses a sub-cent split).
		if grant && int64(len(periods)) > in.AmountCents*10_000 {
			grant = false
		}
		compatContract := int64(billingCompatContractUnlimitedSubscriptions)
		if grant && in.Agents > unlimitedLegacyMaxAgents {
			compatContract = billingCompatContractUnlimitedMultiSeat
		}
		if err := recordBillingCompatFloorExec(ctx, conn, compatContract); err != nil {
			return uErr("seat compat", err)
		}
		if !grant {
			if err := insertSubInvoiceTx(ctx, conn, "record seat inv", in, 0, now); err != nil {
				return err
			}
			out, err = unlimitedStatusTx(ctx, conn, cfg, in.AccountID, now)
			return err
		}
		// The paid amount is split evenly across the windows it covers. The
		// split is bookkeeping only: a card refund or dispute revokes with
		// restore_credits 0, so it never moves money.
		total, n := in.AmountCents*10_000, int64(len(periods))
		model, ts, first := unlimitedCoveredModel(cfg), now.Format(unlimTSFmt), int64(0)
		var curModel string
		if err := conn.QueryRowContext(ctx, `SELECT model FROM plan_fee_charges WHERE account_id=? AND tier='unlimited' AND funding=? AND period_end_ms>? AND `+unrevokedFeeSQL+unlimitedSubFeeSQL+` ORDER BY period_start_ms,id DESC LIMIT 1`, in.AccountID, UnlimitedFundingStripe, nowMs, in.SubscriptionID).Scan(&curModel); err == nil && unlimTrim(curModel) != "" {
			model = curModel
		}
		for i, p := range periods {
			price := total / n
			if int64(i) < total%n {
				price++
			}
			res, err := conn.ExecContext(ctx, `INSERT INTO plan_fee_charges (account_id,tier,event_type,model,price_credits,agents,period_start_ms,period_end_ms,idempotency_key,created_at_utc,funding) VALUES (?,'unlimited','renew',?,?,?,?,?,?,?,?)`,
				in.AccountID, model, price, in.Agents, p.start, p.end, fmt.Sprintf("stripe:%s:seat:%d", in.InvoiceID, i), ts, UnlimitedFundingStripe)
			if err != nil {
				return uErr("insert seat fee", err)
			}
			if i == 0 {
				first, _ = res.LastInsertId()
			}
		}
		if err := insertSubInvoiceTx(ctx, conn, "insert seat inv", in, first, now); err != nil {
			return err
		}
		if err := recordAccountCardFingerprintTx(ctx, conn, in.AccountID, in.CardFingerprint, "unlimited_seat", now); err != nil {
			return err
		}
		if err := txExec(ctx, conn, "seat sub agents", `UPDATE unlimited_subscriptions SET agents=?,updated_at_utc=? WHERE stripe_subscription_id=?`, in.Agents, ts, in.SubscriptionID); err != nil {
			return err
		}
		out, err = unlimitedStatusTx(ctx, conn, cfg, in.AccountID, now)
		return err
	})
	if err != nil {
		return UnlimitedStatus{}, err
	}
	return out, nil
}

// RecordUnlimitedInvoiceRejected stores a paid subscription invoice that can
// never mint (an amount no plan price matches, a missing card fingerprint, a
// non-USD or multi-page invoice) with charge_id 0, so the webhook can refund
// it and a later refund or dispute of it is a no-op. A replay is a no-op.
func (s *Store) RecordUnlimitedInvoiceRejected(ctx context.Context, in UnlimitedInvoiceInput, now time.Time) error {
	in.InvoiceID, in.SubscriptionID, in.AccountID = unlimTrim(in.InvoiceID), unlimTrim(in.SubscriptionID), unlimTrim(in.AccountID)
	in.CustomerID, in.PaymentIntentID = unlimTrim(in.CustomerID), unlimTrim(in.PaymentIntentID)
	if !validUnlimitedStripeID(in.InvoiceID) || !validUnlimitedStripeID(in.SubscriptionID) || !unlimitedAccountIDPattern.MatchString(in.AccountID) || in.AmountCents < 0 {
		return ErrPlanInvalidInput
	}
	now = utcNow(now)
	cfg := s.unlimitedPlanConfig()
	return s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		var st UnlimitedStatus
		if replay, err := checkUnlimitedInvoiceReplayTx(ctx, conn, cfg, in, now, &st); err != nil || replay {
			return err
		}
		if err := insertSubInvoiceTx(ctx, conn, "rejected inv", in, 0, now); err != nil {
			return err
		}
		promoNorm := NormalizePromoCode(in.PromoCode)
		disputed := in.ChargeDisputed
		if !disputed && in.PaymentIntentID != "" && (in.PromoReservationID > 0 || promoNorm != "") {
			var err error
			disputed, err = hasRow(ctx, conn, "chk disputed pi", `SELECT EXISTS(SELECT 1 FROM prepaid_stripe_disputes WHERE payment_intent_id = ?)`, in.PaymentIntentID)
			if err != nil {
				return err
			}
		}
		fp := unlimTrim(in.CardFingerprint)
		nowStr := now.Format(promoTSFmt)
		if disputed {
			var updated int64
			if in.PromoReservationID > 0 {
				res, err := conn.ExecContext(ctx, `UPDATE promo_redemptions SET status = 'clawed_back', source_ref = CASE WHEN source_ref = '' THEN ? ELSE source_ref END, card_fingerprint = CASE WHEN card_fingerprint = '' THEN ? ELSE card_fingerprint END, updated_at_utc = ? WHERE id = ? AND account_id = ? AND (? = '' OR promo_code = ?) AND status IN ('reserved','released')`,
					in.InvoiceID, fp, nowStr, in.PromoReservationID, in.AccountID, promoNorm, promoNorm)
				if err != nil {
					return uErr("claw back rejected promo", err)
				}
				updated, _ = res.RowsAffected()
			}
			// If the reservation was swept/missing or untagged (PromoReservationID == 0),
			// still record a clawed_back entry so the disputed card fingerprint stays blocked.
			if updated == 0 && promoNorm != "" && fp != "" {
				if p, found, err := getPromoCodeTx(ctx, conn, promoNorm); err != nil {
					if !errors.Is(err, ErrPromoInvalid) {
						return err
					}
				} else if found {
					if _, err := conn.ExecContext(ctx, `INSERT OR IGNORE INTO promo_redemptions (promo_code, account_id, rail, applies_to, status, source_ref, card_fingerprint, subtotal_cents, discount_cents, net_cents, created_at_utc, updated_at_utc) VALUES (?,?,?,?, 'clawed_back', ?,?,?,?,?,?,?)`,
						p.Code, in.AccountID, PromoRailStripeCard, PromoAppliesToUnlimited, in.InvoiceID, fp, max(in.SubtotalCents, 0), max(in.DiscountCents, 0), in.AmountCents, nowStr, nowStr); err != nil {
						return uErr("insert clawed back promo", err)
					}
				}
			}
		} else if in.PromoReservationID > 0 {
			if _, err := conn.ExecContext(ctx, `UPDATE promo_redemptions SET status = 'released', updated_at_utc = ? WHERE id = ? AND account_id = ? AND (? = '' OR promo_code = ?) AND status = 'reserved'`,
				nowStr, in.PromoReservationID, in.AccountID, promoNorm, promoNorm); err != nil {
				return uErr("release rejected promo", err)
			}
		}
		return nil
	})
}
