package billing

import (
	"context"
	"database/sql"
	"fmt"
	"math/rand"
	"strings"
	"sync"
	"testing"
	"time"
)

// referencePrepaidBalance is prepaidBalance's query as it was before the
// prepaid_ledger_totals counters, kept verbatim as the differential oracle.
func referencePrepaidBalance(ctx context.Context, q allowanceDB, accountID string) (PrepaidBalance, error) {
	var b PrepaidBalance
	var disputeFrozen, accountFrozen int
	err := q.QueryRowContext(ctx, `
SELECT COALESCE((SELECT paid_credits FROM prepaid_balances WHERE account_id = ?1), 0),
       COALESCE((SELECT spent_credits FROM prepaid_balances WHERE account_id = ?1), 0)
     + MAX(
           COALESCE((SELECT SUM(gross_credits) FROM routed_billing_charges WHERE account_id = ?1 AND funding = 'prepaid'), 0)
         - COALESCE((SELECT SUM(promo_credits) FROM promo_credit_charges WHERE account_id = ?1 AND source_type = 'routed'), 0),
           0
       )
     + MAX(
           COALESCE((SELECT SUM(gross_credits) FROM media_billing_charges WHERE account_id = ?1 AND funding = 'prepaid'), 0)
         - COALESCE((SELECT SUM(promo_credits) FROM promo_credit_charges WHERE account_id = ?1 AND source_type = 'media'), 0),
           0
       )
     + MAX(
           COALESCE((SELECT SUM(price_credits) FROM plan_fee_charges WHERE account_id = ?1 AND funding = 'balance'), 0)
         - COALESCE((SELECT SUM(r.restore_credits) FROM plan_fee_revocations r
                      JOIN plan_fee_charges c ON c.id = r.charge_id
                     WHERE r.account_id = ?1 AND c.funding = 'balance'), 0),
           0
       ),
       COALESCE((SELECT SUM(bound_credits) FROM prepaid_holds WHERE account_id = ?1 AND status <> 'charged'), 0)
     + COALESCE((
           SELECT SUM(MAX(rh.bound_credits - COALESCE(pch.bound_credits, 0), 0))
             FROM routed_holds rh
             LEFT JOIN promo_credit_holds pch
               ON pch.account_id = rh.account_id
              AND pch.request_id = rh.request_id
              AND pch.source_type = 'routed'
              AND pch.status <> 'charged'
            WHERE rh.account_id = ?1 AND rh.funding = 'prepaid' AND rh.status = 'active'
       ), 0)
     + COALESCE((
           SELECT SUM(MAX(mh.bound_credits - COALESCE(pch.bound_credits, 0), 0))
             FROM media_holds mh
             LEFT JOIN promo_credit_holds pch
               ON pch.account_id = mh.account_id
              AND pch.request_id = mh.request_id
              AND pch.source_type = 'media'
              AND pch.status <> 'charged'
            WHERE mh.account_id = ?1 AND mh.funding = 'prepaid' AND mh.status = 'active'
       ), 0),
       COALESCE((SELECT granted_credits FROM promo_credit_balances WHERE account_id = ?1), 0),
       COALESCE((SELECT spent_credits FROM promo_credit_balances WHERE account_id = ?1), 0),
       COALESCE((SELECT SUM(bound_credits) FROM promo_credit_holds WHERE account_id = ?1 AND status <> 'charged'), 0),
       CASE WHEN COALESCE((SELECT dispute_frozen FROM prepaid_stripe_customers WHERE account_id = ?1), 0) <> 0
              OR EXISTS(SELECT 1 FROM prepaid_stripe_disputes WHERE account_id = ?1 AND status = 'open')
            THEN 1 ELSE 0 END,
       COALESCE((SELECT clawback_owed_credits FROM prepaid_stripe_customers WHERE account_id = ?1), 0),
       EXISTS(SELECT 1 FROM account_freezes WHERE account_id = ?1 AND released_at_utc = '')`,
		accountID).Scan(
		&b.PaidCredits, &b.SpentCredits, &b.HeldCredits,
		&b.PromoGranted, &b.PromoSpent, &b.PromoHeld,
		&disputeFrozen, &b.StripeClawbackOwed, &accountFrozen,
	)
	b.StripeDisputeFrozen = disputeFrozen != 0
	b.AccountFrozen = accountFrozen != 0
	return b, err
}

// referenceCryptoAttribution is cryptoAttributionTx's query before the
// counters.
func referenceCryptoAttribution(ctx context.Context, q allowanceDB, accountID string) (cryptoAttribution, error) {
	var cryptoPaid, commissioned, supplier int64
	err := q.QueryRowContext(ctx, `
SELECT COALESCE((SELECT SUM(amount_credits) FROM prepaid_payments WHERE account_id = ?1 AND status = 'credited' AND payer <> 'stripe'), 0),
       COALESCE((SELECT SUM(paid_spend_credits) FROM affiliate_ledger WHERE referred_account_id = ?1 AND status <> 'void'), 0),
       COALESCE((SELECT SUM(rcs.eligible_usdc_credits) FROM routed_charge_suppliers rcs JOIN routed_billing_charges rc ON rc.charge_id = rcs.charge_id WHERE rc.account_id = ?1), 0)`,
		accountID).Scan(&cryptoPaid, &commissioned, &supplier)
	return cryptoAttribution{cryptoPaid: cryptoPaid, alreadyAttribs: commissioned + supplier}, err
}

// referenceSettledUSDC is SUM(usdc_credits) over promo_credit_charges as it
// would be had every zero-promo routed and media settlement still written its
// row (each such charge's USDC equals its gross). All charges in these tests
// are written after the totals were built.
func referenceSettledUSDC(ctx context.Context, q allowanceDB, accountID string) (int64, error) {
	var v int64
	err := q.QueryRowContext(ctx, `
SELECT COALESCE((SELECT SUM(usdc_credits) FROM promo_credit_charges WHERE account_id = ?1), 0)
     + COALESCE((SELECT SUM(rc.gross_credits) FROM routed_billing_charges rc
                  WHERE rc.account_id = ?1 AND rc.funding = 'prepaid'
                    AND NOT EXISTS (SELECT 1 FROM promo_credit_charges p WHERE p.account_id = rc.account_id AND p.request_id = rc.request_id AND p.source_type = 'routed')), 0)
     + COALESCE((SELECT SUM(mc.gross_credits) FROM media_billing_charges mc
                  WHERE mc.account_id = ?1 AND mc.funding = 'prepaid'
                    AND NOT EXISTS (SELECT 1 FROM promo_credit_charges p WHERE p.account_id = mc.account_id AND p.request_id = mc.request_id AND p.source_type = 'media')), 0)`,
		accountID).Scan(&v)
	return v, err
}

type ledgerTotalsHarness struct {
	t        *testing.T
	store    *Store
	ctx      context.Context
	accounts []string
	step     int
}

// compare checks every account's balance, attribution and settled USDC
// against the old sums, and the store-wide drift check.
func (h *ledgerTotalsHarness) compare(what string) {
	h.t.Helper()
	h.step++
	for _, acct := range h.accounts {
		want, err := referencePrepaidBalance(h.ctx, h.store.db, acct)
		if err != nil {
			h.t.Fatalf("step %d %s: reference balance: %v", h.step, what, err)
		}
		got, err := prepaidBalance(h.ctx, h.store.db, acct)
		if err != nil {
			h.t.Fatalf("step %d %s: balance: %v", h.step, what, err)
		}
		if got != want {
			h.t.Fatalf("step %d %s: %s balance %+v, old sum %+v", h.step, what, acct, got, want)
		}
		conn, err := h.store.db.Conn(h.ctx)
		if err != nil {
			h.t.Fatal(err)
		}
		gotAttr, err := cryptoAttributionTx(h.ctx, conn, acct)
		_ = conn.Close()
		if err != nil {
			h.t.Fatalf("step %d %s: attribution: %v", h.step, what, err)
		}
		wantAttr, err := referenceCryptoAttribution(h.ctx, h.store.db, acct)
		if err != nil {
			h.t.Fatal(err)
		}
		if gotAttr != wantAttr {
			h.t.Fatalf("step %d %s: %s attribution %+v, old sum %+v", h.step, what, acct, gotAttr, wantAttr)
		}
		wantUSDC, err := referenceSettledUSDC(h.ctx, h.store.db, acct)
		if err != nil {
			h.t.Fatal(err)
		}
		var gotUSDC int64
		if err := h.store.db.QueryRowContext(h.ctx, `SELECT COALESCE((SELECT promo_usdc_credits + unlogged_usdc_credits FROM prepaid_ledger_totals WHERE account_id = ?), 0)`, acct).Scan(&gotUSDC); err != nil {
			h.t.Fatal(err)
		}
		if gotUSDC != wantUSDC {
			h.t.Fatalf("step %d %s: %s settled usdc %d, old sum %d", h.step, what, acct, gotUSDC, wantUSDC)
		}
	}
	drift, err := h.store.CheckPrepaidLedgerTotals(h.ctx)
	if err != nil {
		h.t.Fatalf("step %d %s: drift check: %v", h.step, what, err)
	}
	if drift.Drifted != 0 {
		h.t.Fatalf("step %d %s: drift %+v", h.step, what, drift)
	}
}

func (h *ledgerTotalsHarness) exec(query string, args ...any) {
	h.t.Helper()
	if _, err := h.store.db.ExecContext(h.ctx, query, args...); err != nil {
		h.t.Fatalf("step %d: %s: %v", h.step, strings.TrimSpace(query), err)
	}
}

// settleDirect writes one charge row and settles its promo hold the way
// CloseRoutedHold / CloseMediaHold do, in one write transaction.
func (h *ledgerTotalsHarness) settleDirect(table, source, acct, req, funding string, gross, promoBound int64, now time.Time) {
	h.t.Helper()
	err := h.store.withImmediateTx(h.ctx, func(conn *sql.Conn) error {
		if promoBound > 0 {
			if err := upsertPromoHoldTx(h.ctx, conn, acct, req, source, promoBound, false, now); err != nil {
				return err
			}
		}
		var err error
		stamp := now.Format(time.RFC3339Nano)
		if table == "routed_billing_charges" {
			_, err = conn.ExecContext(h.ctx, `
INSERT INTO routed_billing_charges (hold_id, request_id, account_id, model, normalized_model, funding, day,
    prompt_tokens, completion_tokens, prompt_rate_per_mtok, completion_rate_per_mtok, global_multiplier_ppm,
    provider_share_bps, gross_credits, provider_credits, operator_credits, settle_reason, charged_at)
VALUES (?, ?, ?, 'm', 'm', ?, '2026-12-18', 0, 0, 1, 1, 1000000, 0, ?, 0, ?, 'completed', ?)`,
				"h-"+req, req, acct, funding, gross, gross, stamp)
		} else {
			_, err = conn.ExecContext(h.ctx, `
INSERT INTO media_billing_charges (hold_id, request_id, account_id, model, kind, size, funding, day,
    held_units, billed_units, unit_credits, bound_credits, gross_credits, refunded_credits, operator_credits, outcome, charged_at)
VALUES (?, ?, ?, 'img', 'image', '1024x1024', ?, '2026-12-18', ?, ?, 1, ?, ?, ?, ?, ?, ?)`,
				"h-"+req, req, acct, funding, max(gross, 1), gross, max(gross, 1), gross, max(gross, 1)-gross, gross, map[bool]string{true: "succeeded", false: "failed"}[gross > 0], stamp)
		}
		if err != nil {
			return err
		}
		if funding == RoutedFundingPrepaid {
			if _, _, err := settlePromoHoldTx(h.ctx, conn, acct, req, source, gross, now); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		h.t.Fatalf("step %d: settle %s %s: %v", h.step, table, req, err)
	}
}

// TestPrepaidLedgerTotalsMatchOldSums runs random sequences of routed
// (online, offline and supplier) and media closes with and without promo,
// crypto and Stripe deposits, affiliate accruals and voids, promo-ledger
// upserts, updates and deletes, and trigger-loss rebuilds, and after every
// step compares the counters with the sums they replaced.
func TestPrepaidLedgerTotalsMatchOldSums(t *testing.T) {
	for _, seed := range []int64{1, 2, 3, 4, 5} {
		t.Run(fmt.Sprint("seed", seed), func(t *testing.T) {
			runLedgerTotalsSequence(t, seed, 250)
		})
	}
}

func runLedgerTotalsSequence(t *testing.T, seed int64, steps int) {
	store := openTestBillingStore(t)
	store.SetRoutedLateAdmitEnabled(true)
	h := &ledgerTotalsHarness{t: t, store: store, ctx: context.Background(), accounts: []string{"acct-a", "acct-b", "acct-c"}}
	rng := rand.New(rand.NewSource(seed))
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	for _, acct := range h.accounts {
		seedPrepaidAccount(t, store, acct, 50_000_000)
	}
	h.compare("seed")
	n := 0
	next := func(prefix string) string { n++; return fmt.Sprintf("%s-%d-%d", prefix, seed, n) }
	for i := 0; i < steps; i++ {
		acct := h.accounts[rng.Intn(len(h.accounts))]
		now = now.Add(time.Second)
		op := rng.Intn(13)
		switch op {
		case 0, 1: // online routed close through the store, sometimes with promo
			if rng.Intn(2) == 0 {
				h.exec(`INSERT INTO promo_credit_balances (account_id, granted_credits, spent_credits) VALUES (?, ?, 0)
ON CONFLICT(account_id) DO UPDATE SET granted_credits = granted_credits + excluded.granted_credits`, acct, rng.Int63n(3000))
			}
			hold, err := store.AdmitRoutedHold(h.ctx, RoutedHoldAdmission{
				AccountID: acct, RequestID: next("rr"), Model: "m", NormalizedModel: "m", Funding: RoutedFundingPrepaid,
				MaxPromptTokens: 100_000, MaxOutputTokens: 50_000, PromptRatePerMtok: 1000, CompletionRateMtok: 2000,
				GlobalMultiplierPPM: 1_000_000, Now: now,
			})
			if err != nil {
				t.Fatalf("AdmitRoutedHold: %v", err)
			}
			in := RoutedCloseInput{HoldID: hold.HoldID, PromptTokens: rng.Int63n(100_001), CompletionTokens: rng.Int63n(50_001), Now: now}
			if rng.Intn(5) == 0 {
				in.UseBound = true
			}
			if rng.Intn(4) == 0 {
				in.SupplierOfferID = "offer-1"
				in.SellerAccountID = "seller-1"
				in.SellerPayoutAddress = "0x1111111111111111111111111111111111111111"
				in.SellerEarnedCredits = rng.Int63n(500)
			}
			if _, err := store.CloseRoutedHold(h.ctx, in); err != nil {
				t.Fatalf("CloseRoutedHold: %v", err)
			}
			h.compare("routed close")
		case 2: // offline late admit + close (may overdraw)
			hold, err := store.LateAdmitRoutedHold(h.ctx, RoutedLateAdmission{
				RoutedHoldAdmission: RoutedHoldAdmission{
					HoldID: fmt.Sprintf("rh_%032x", seed*1_000_000+int64(n)), AccountID: acct, RequestID: next("rl"), Model: "m", NormalizedModel: "m", Funding: RoutedFundingPrepaid,
					MaxPromptTokens: 1_000_000, PromptRatePerMtok: 1000, CompletionRateMtok: 1000, GlobalMultiplierPPM: 1_000_000, Now: now,
				},
				OfflineBoundCredits: 3000, OfflineAdmittedAt: now.Add(-time.Minute), CapCredits: 1000,
			})
			if err != nil {
				t.Fatalf("LateAdmitRoutedHold: %v", err)
			}
			if _, err := store.CloseRoutedHold(h.ctx, RoutedCloseInput{HoldID: hold.HoldID, PromptTokens: rng.Int63n(1_000_001), Now: now}); err != nil {
				t.Fatalf("CloseRoutedHold(offline): %v", err)
			}
			h.compare("offline close")
		case 3: // routed close written directly (prepaid or allowance, any promo)
			funding := []string{RoutedFundingPrepaid, RoutedFundingPrepaid, "allowance"}[rng.Intn(3)]
			h.settleDirect("routed_billing_charges", "routed", acct, next("rd"), funding, rng.Int63n(4)*rng.Int63n(1000), rng.Int63n(3)*rng.Int63n(800), now)
			h.compare("direct routed")
		case 4: // media close written directly
			funding := []string{RoutedFundingPrepaid, RoutedFundingPrepaid, "allowance"}[rng.Intn(3)]
			h.settleDirect("media_billing_charges", "media", acct, next("md"), funding, rng.Int63n(3)*rng.Int63n(900), rng.Int63n(3)*rng.Int63n(700), now)
			h.compare("direct media")
		case 5: // fleet settle (always logged; may accumulate on retry)
			req := next("fl")
			for k := 0; k <= rng.Intn(2); k++ {
				err := store.withImmediateTx(h.ctx, func(conn *sql.Conn) error {
					_, _, err := settlePromoHoldTx(h.ctx, conn, acct, req, "fleet", rng.Int63n(600), now)
					return err
				})
				if err != nil {
					t.Fatal(err)
				}
			}
			h.compare("fleet settle")
		case 6: // crypto deposit credited or expired, or a Stripe deposit row
			payer, nonce := next("0xp"), next("0xn")
			if rng.Intn(3) == 0 {
				payer = "stripe"
			}
			if _, err := store.BeginPrepaidPayment(h.ctx, PrepaidPayment{Payer: payer, Nonce: nonce, AccountID: acct, PayTo: "0xr", AmountCredits: 1 + rng.Int63n(9000), FromBlock: 1, ValidBefore: now.Add(time.Hour).Unix()}, now); err != nil {
				t.Fatalf("BeginPrepaidPayment: %v", err)
			}
			h.compare("deposit pending")
			if rng.Intn(4) == 0 {
				if err := store.ExpirePrepaidPayment(h.ctx, payer, nonce, now); err != nil {
					t.Fatalf("ExpirePrepaidPayment: %v", err)
				}
			} else if err := store.CreditPrepaidPayment(h.ctx, payer, nonce, next("0xtx"), now); err != nil {
				t.Fatalf("CreditPrepaidPayment: %v", err)
			}
			h.compare("deposit closed")
		case 7: // affiliate accrual row
			h.exec(`INSERT INTO affiliate_ledger (referrer_account_id, referred_account_id, source_type, source_ref_id, paid_spend_credits,
    net_margin_credits, rate_bps, commission_credits, tier_at_accrual, status, accrued_at_utc, mature_at_utc)
VALUES ('referrer', ?, 'routed', ?, ?, 0, 0, 0, 'starter', ?, ?, ?)`,
				acct, next("ref"), 1+rng.Int63n(700), []string{"pending", "available", "void"}[rng.Intn(3)], now.Format(time.RFC3339Nano), now.Format(time.RFC3339Nano))
			h.compare("affiliate insert")
		case 8: // affiliate status change, re-key, or delete
			switch rng.Intn(3) {
			case 0:
				h.exec(`UPDATE affiliate_ledger SET status = CASE status WHEN 'void' THEN 'available' ELSE 'void' END WHERE id = (SELECT id FROM affiliate_ledger ORDER BY random() LIMIT 1)`)
			case 1:
				h.exec(`UPDATE affiliate_ledger SET referred_account_id = ?, paid_spend_credits = paid_spend_credits + 1 WHERE id = (SELECT id FROM affiliate_ledger ORDER BY random() LIMIT 1)`, acct)
			default:
				h.exec(`DELETE FROM affiliate_ledger WHERE id = (SELECT id FROM affiliate_ledger ORDER BY random() LIMIT 1)`)
			}
			h.compare("affiliate change")
		case 9: // promo ledger row edited or removed out of band
			if rng.Intn(2) == 0 {
				h.exec(`UPDATE promo_credit_charges SET gross_credits = gross_credits + 5, usdc_credits = usdc_credits + 5 WHERE id = (SELECT id FROM promo_credit_charges ORDER BY random() LIMIT 1)`)
				h.exec(`UPDATE promo_credit_charges SET account_id = ? WHERE id = (SELECT id FROM promo_credit_charges WHERE source_type = 'fleet' ORDER BY random() LIMIT 1)`, acct)
			} else {
				h.exec(`DELETE FROM promo_credit_charges WHERE id = (SELECT id FROM promo_credit_charges WHERE source_type = 'fleet' ORDER BY random() LIMIT 1)`)
			}
			h.compare("promo edit")
		case 10: // supplier attribution for a routed charge without one, as CloseRoutedHold writes it
			eligible := rng.Int63n(400)
			err := store.withImmediateTx(h.ctx, func(conn *sql.Conn) error {
				var chargeID int64
				var buyer, hold, req string
				err := conn.QueryRowContext(h.ctx, `SELECT charge_id, account_id, hold_id, request_id FROM routed_billing_charges
 WHERE charge_id NOT IN (SELECT charge_id FROM routed_charge_suppliers) ORDER BY random() LIMIT 1`).Scan(&chargeID, &buyer, &hold, &req)
				if err == sql.ErrNoRows {
					return nil
				} else if err != nil {
					return err
				}
				if _, err := conn.ExecContext(h.ctx, `INSERT INTO routed_charge_suppliers (charge_id, hold_id, request_id, supplier_offer_id, eligible_usdc_credits, created_at)
VALUES (?, ?, ?, 'offer-x', ?, ?)`, chargeID, hold, req, eligible, now.Format(time.RFC3339Nano)); err != nil {
					return err
				}
				return addSupplierAttributedTx(h.ctx, conn, buyer, chargeID, eligible)
			})
			if err != nil {
				t.Fatal(err)
			}
			h.compare("supplier insert")
		case 11: // a trigger lost (e.g. by a table rebuild): startup rebuilds
			var name string
			if err := store.db.QueryRowContext(h.ctx, `SELECT name FROM sqlite_master WHERE type = 'trigger' AND name GLOB 'plt1_*' ORDER BY random() LIMIT 1`).Scan(&name); err != nil {
				t.Fatal(err)
			}
			h.exec(`DROP TRIGGER ` + name)
			if err := store.ensurePrepaidLedgerTotals(h.ctx); err != nil {
				t.Fatalf("ensurePrepaidLedgerTotals: %v", err)
			}
			h.compare("rebuild")
		case 12: // a promo hold admitted and released without charge
			req := next("ph")
			err := store.withImmediateTx(h.ctx, func(conn *sql.Conn) error {
				if err := upsertPromoHoldTx(h.ctx, conn, acct, req, "routed", rng.Int63n(500), false, now); err != nil {
					return err
				}
				return closePromoHoldTx(h.ctx, conn, acct, req, "routed", now)
			})
			if err != nil {
				t.Fatal(err)
			}
			h.compare("promo hold")
		}
	}
}

// A zero-promo routed or media settlement writes no promo_credit_charges
// row; a settlement with promo still does.
func TestZeroPromoSettlementWritesNoPromoRow(t *testing.T) {
	store := openTestBillingStore(t)
	h := &ledgerTotalsHarness{t: t, store: store, ctx: context.Background(), accounts: []string{"z"}}
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	seedPrepaidAccount(t, store, "z", 1_000_000)
	h.settleDirect("routed_billing_charges", "routed", "z", "no-promo", RoutedFundingPrepaid, 700, 0, now)
	h.settleDirect("media_billing_charges", "media", "z", "no-promo-m", RoutedFundingPrepaid, 300, 0, now)
	h.exec(`INSERT INTO promo_credit_balances (account_id, granted_credits, spent_credits) VALUES ('z', 100, 0)`)
	h.settleDirect("routed_billing_charges", "routed", "z", "with-promo", RoutedFundingPrepaid, 700, 100, now)
	var rows int
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM promo_credit_charges WHERE account_id = 'z'`).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 1 {
		t.Fatalf("promo_credit_charges rows = %d, want 1 (only the settlement with promo)", rows)
	}
	var unlogged int64
	if err := store.db.QueryRow(`SELECT unlogged_usdc_credits FROM prepaid_ledger_totals WHERE account_id = 'z'`).Scan(&unlogged); err != nil {
		t.Fatal(err)
	}
	if unlogged != 1000 {
		t.Fatalf("unlogged usdc = %d, want 1000", unlogged)
	}
	h.compare("zero promo")
}

// The first build backfills totals from rows written before the triggers
// existed, and keeps the watermarks so unlogged USDC survives a rebuild.
func TestPrepaidLedgerTotalsBackfillAndRebuild(t *testing.T) {
	store := openTestBillingStore(t)
	h := &ledgerTotalsHarness{t: t, store: store, ctx: context.Background(), accounts: []string{"b1", "b2"}}
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	// Simulate a pre-counter database: no triggers, no totals.
	var names []string
	rows, err := store.db.Query(`SELECT name FROM sqlite_master WHERE type = 'trigger' AND name GLOB 'plt1_*'`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var n string
		_ = rows.Scan(&n)
		names = append(names, n)
	}
	_ = rows.Close()
	if len(names) != len(prepaidLedgerTotalsTriggers()) {
		t.Fatalf("installed %d triggers, want %d", len(names), len(prepaidLedgerTotalsTriggers()))
	}
	for _, n := range names {
		h.exec(`DROP TRIGGER ` + n)
	}
	h.exec(`DROP TABLE prepaid_ledger_totals`)
	h.exec(`DROP TABLE prepaid_ledger_totals_meta`)
	// Old-binary rows: every prepaid settlement wrote its promo row.
	for i, acct := range h.accounts {
		creditPrepaidTestAccount(t, store, acct, 1_000_000, now)
		h.exec(`INSERT INTO prepaid_payments (payer, nonce, account_id, pay_to, amount_credits, from_block, valid_before, status, created_at_utc)
VALUES (?, 'n', ?, '0xr', 1000000, 1, 0, 'credited', ?)`, "0xold"+acct, acct, now.Format(time.RFC3339Nano))
		h.exec(`INSERT INTO routed_billing_charges (hold_id, request_id, account_id, model, normalized_model, funding, day,
    prompt_tokens, completion_tokens, prompt_rate_per_mtok, completion_rate_per_mtok, global_multiplier_ppm,
    provider_share_bps, gross_credits, provider_credits, operator_credits, settle_reason, charged_at)
VALUES (?, ?, ?, 'm', 'm', 'prepaid', '2026-12-18', 0, 0, 1, 1, 1000000, 0, ?, 0, ?, 'completed', ?)`,
			fmt.Sprint("oh", i), fmt.Sprint("or", i), acct, 900+i, 900+i, now.Format(time.RFC3339Nano))
		h.exec(`INSERT INTO promo_credit_charges (account_id, request_id, source_type, gross_credits, promo_credits, usdc_credits, created_at_utc)
VALUES (?, ?, 'routed', ?, ?, ?, ?)`, acct, fmt.Sprint("or", i), 900+i, 100, 800+i, now.Format(time.RFC3339Nano))
		h.exec(`INSERT INTO affiliate_ledger (referrer_account_id, referred_account_id, source_type, source_ref_id, paid_spend_credits,
    net_margin_credits, rate_bps, commission_credits, tier_at_accrual, status, accrued_at_utc, mature_at_utc)
VALUES ('r', ?, 'routed', ?, 55, 0, 0, 0, 'starter', 'pending', ?, ?)`, acct, fmt.Sprint("ar", i), now.Format(time.RFC3339Nano), now.Format(time.RFC3339Nano))
	}
	if err := store.ensurePrepaidLedgerTotals(h.ctx); err != nil {
		t.Fatal(err)
	}
	h.compare("backfill")
	// New rows after the watermark, one zero-promo (unlogged).
	h.settleDirect("routed_billing_charges", "routed", "b1", "new-1", RoutedFundingPrepaid, 444, 0, now)
	h.compare("after backfill")
	h.exec(`DROP TRIGGER plt1_pcc_ins`)
	if err := store.ensurePrepaidLedgerTotals(h.ctx); err != nil {
		t.Fatal(err)
	}
	h.compare("rebuild keeps unlogged")
	var unlogged int64
	if err := store.db.QueryRow(`SELECT unlogged_usdc_credits FROM prepaid_ledger_totals WHERE account_id = 'b1'`).Scan(&unlogged); err != nil || unlogged != 444 {
		t.Fatalf("unlogged after rebuild = %d (%v), want 444", unlogged, err)
	}
}

// The drift check reports a counter that no longer matches its sum.
func TestPrepaidLedgerTotalsCheckReportsDrift(t *testing.T) {
	store := openTestBillingStore(t)
	ctx := context.Background()
	seedPrepaidAccount(t, store, "d", 1000)
	if _, err := store.db.Exec(`UPDATE prepaid_ledger_totals SET crypto_paid_credits = crypto_paid_credits + 1 WHERE account_id = 'd'`); err != nil {
		t.Fatal(err)
	}
	drift, err := store.CheckPrepaidLedgerTotals(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if drift.Drifted != 1 || drift.Columns["crypto_paid_credits"] != 1 {
		t.Fatalf("drift = %+v, want one account drifted in crypto_paid_credits", drift)
	}
}

// The self-dealing address lookups use the lower(...) expression indexes.
func TestSelfDealingLookupsUseExpressionIndexes(t *testing.T) {
	store := openTestBillingStore(t)
	for _, tc := range []struct{ query, index string }{
		{`SELECT DISTINCT account_id FROM account_wallet_links WHERE lower(wallet_key) = ?1 OR lower(wallet_address) = ?1`, "idx_awl_wallet_key_lower"},
		{`SELECT DISTINCT account_id FROM account_wallet_links WHERE lower(wallet_key) = ?1 OR lower(wallet_address) = ?1`, "idx_awl_wallet_address_lower"},
		{`SELECT DISTINCT account_id FROM prepaid_payments WHERE lower(payer) = ?1`, "idx_prepaid_payments_payer_lower"},
		{`SELECT DISTINCT account_id FROM prepaid_deposit_intents WHERE lower(sender_address) = ?1`, "idx_pdi_sender_lower"},
		{`SELECT DISTINCT account_id FROM account_payout_wallets WHERE lower(wallet_address) = ?1`, "idx_apw_wallet"},
		{`SELECT DISTINCT seller_account_id FROM seller_payout_wallets WHERE lower(payout_address) = ?1`, "idx_seller_payout_wallets_addr_lower"},
	} {
		rows, err := store.db.Query(`EXPLAIN QUERY PLAN `+tc.query, "0xabc")
		if err != nil {
			t.Fatal(err)
		}
		var plan []string
		for rows.Next() {
			var id, parent, unused int
			var detail string
			if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
				t.Fatal(err)
			}
			plan = append(plan, detail)
		}
		_ = rows.Close()
		if !strings.Contains(strings.Join(plan, "\n"), tc.index) {
			t.Fatalf("%s: plan %q does not use %s", tc.query, plan, tc.index)
		}
	}
}

// A supplier attribution written by an older binary (no total, no watermark
// advance) during a rollback is picked up by a rebuild at the next start;
// force_rebuild and a missing trigger are reported and honoured too.
func TestPrepaidLedgerTotalsRollbackAndForceRebuild(t *testing.T) {
	store := openTestBillingStore(t)
	h := &ledgerTotalsHarness{t: t, store: store, ctx: context.Background(), accounts: []string{"r1"}}
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	seedPrepaidAccount(t, store, "r1", 1_000_000)
	h.settleDirect("routed_billing_charges", "routed", "r1", "old-bin", RoutedFundingPrepaid, 600, 0, now)
	// Old binary: supplier row only.
	h.exec(`INSERT INTO routed_charge_suppliers (charge_id, hold_id, request_id, supplier_offer_id, eligible_usdc_credits, created_at)
SELECT charge_id, hold_id, request_id, 'offer', 250, ? FROM routed_billing_charges WHERE request_id = 'old-bin'`, now.Format(time.RFC3339Nano))
	drift, err := store.CheckPrepaidLedgerTotals(h.ctx)
	if err != nil || drift.Drifted != 1 || drift.Columns["supplier_attributed_credits"] != 1 {
		t.Fatalf("drift before restart = %+v %v, want supplier drift", drift, err)
	}
	if err := store.ensurePrepaidLedgerTotals(h.ctx); err != nil {
		t.Fatal(err)
	}
	h.compare("rebuilt after rollback rows")

	// Old binary: zero-promo routed and media settlements still write a
	// promo row. The triggers count its USDC, and the unlogged derivation
	// skips the charge because the row exists, before and after a restart.
	stamp := now.Format(time.RFC3339Nano)
	h.exec(`INSERT INTO routed_billing_charges (hold_id, request_id, account_id, model, normalized_model, funding, day,
    prompt_tokens, completion_tokens, prompt_rate_per_mtok, completion_rate_per_mtok, global_multiplier_ppm,
    provider_share_bps, gross_credits, provider_credits, operator_credits, settle_reason, charged_at)
VALUES ('h-old-zero-r', 'old-zero-r', 'r1', 'm', 'm', 'prepaid', '2026-12-18', 0, 0, 1, 1, 1000000, 0, 400, 0, 400, 'completed', ?)`, stamp)
	h.exec(`INSERT INTO media_billing_charges (hold_id, request_id, account_id, model, kind, size, funding, day,
    held_units, billed_units, unit_credits, bound_credits, gross_credits, refunded_credits, operator_credits, outcome, charged_at)
VALUES ('h-old-zero-m', 'old-zero-m', 'r1', 'img', 'image', '1024x1024', 'prepaid', '2026-12-18', 300, 300, 1, 300, 300, 0, 300, 'succeeded', ?)`, stamp)
	for _, row := range []struct {
		req, source string
		usdc        int64
	}{{"old-zero-r", "routed", 400}, {"old-zero-m", "media", 300}} {
		h.exec(`INSERT INTO promo_credit_charges (account_id, request_id, source_type, gross_credits, promo_credits, usdc_credits, created_at_utc)
VALUES ('r1', ?, ?, ?, 0, ?, ?)`, row.req, row.source, row.usdc, row.usdc, now.Format(time.RFC3339Nano))
	}
	h.compare("old-binary zero-promo rows")
	if err := store.ensurePrepaidLedgerTotals(h.ctx); err != nil {
		t.Fatal(err)
	}
	h.compare("restart after old-binary zero-promo rows")

	// force_rebuild rebuilds once and clears itself.
	h.exec(`UPDATE prepaid_ledger_totals SET crypto_paid_credits = crypto_paid_credits + 7 WHERE account_id = 'r1'`)
	h.exec(`INSERT INTO prepaid_ledger_totals_meta (name, value) VALUES ('force_rebuild', 1)`)
	if err := store.ensurePrepaidLedgerTotals(h.ctx); err != nil {
		t.Fatal(err)
	}
	h.compare("force rebuild")
	var left int
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM prepaid_ledger_totals_meta WHERE name = 'force_rebuild'`).Scan(&left); err != nil || left != 0 {
		t.Fatalf("force_rebuild left=%d err=%v", left, err)
	}

	// A missing trigger is reported by the periodic check.
	h.exec(`DROP TRIGGER plt1_pp_ins`)
	drift, err = store.CheckPrepaidLedgerTotals(h.ctx)
	if err != nil || drift.MissingTriggers != 1 {
		t.Fatalf("missing triggers = %+v %v, want 1", drift, err)
	}
	if err := store.ensurePrepaidLedgerTotals(h.ctx); err != nil {
		t.Fatal(err)
	}
	h.compare("trigger restored")

	// An overflowing total fails the write, as SUM did.
	h.exec(`UPDATE prepaid_ledger_totals SET routed_prepaid_gross_credits = 9223372036854775000 WHERE account_id = 'r1'`)
	err = store.withImmediateTx(h.ctx, func(conn *sql.Conn) error {
		_, err := conn.ExecContext(h.ctx, `
INSERT INTO routed_billing_charges (hold_id, request_id, account_id, model, normalized_model, funding, day,
    prompt_tokens, completion_tokens, prompt_rate_per_mtok, completion_rate_per_mtok, global_multiplier_ppm,
    provider_share_bps, gross_credits, provider_credits, operator_credits, settle_reason, charged_at)
VALUES ('h-ovf', 'ovf', 'r1', 'm', 'm', 'prepaid', '2026-12-18', 0, 0, 1, 1, 1000000, 0, 5000, 0, 5000, 'completed', 'x')`)
		return err
	})
	if err == nil || !strings.Contains(err.Error(), "CHECK") {
		t.Fatalf("overflowing total must fail the write, got %v", err)
	}
}

// referenceCheckPrepaidLedgerTotals runs the original single-snapshot
// full-table drift query as a differential oracle for the chunked checker.
func referenceCheckPrepaidLedgerTotals(t *testing.T, store *Store) PrepaidLedgerDrift {
	t.Helper()
	ctx := context.Background()
	out := PrepaidLedgerDrift{Columns: map[string]int64{}}
	routedWM, mediaWM, err := prepaidLedgerWatermarksTx(ctx, store.db)
	if err != nil {
		t.Fatal(err)
	}
	diffs := make([]string, 0, len(prepaidLedgerTotalsColumns))
	expCols := make([]string, 0, len(prepaidLedgerTotalsColumns))
	for i, c := range prepaidLedgerTotalsColumns {
		diffs = append(diffs, fmt.Sprintf("(COALESCE(t.%s, 0) <> COALESCE(e.c%d, 0))", c, i))
		expCols = append(expCols, fmt.Sprintf("c%d", i))
	}
	query := `
WITH e(account_id, ` + strings.Join(expCols, ", ") + `) AS (` + prepaidLedgerExpectedSQL + `),
ids(account_id) AS (SELECT account_id FROM e UNION SELECT account_id FROM prepaid_ledger_totals)
SELECT ` + strings.Join(diffs, ", ") + `
  FROM ids
  LEFT JOIN e ON e.account_id = ids.account_id
  LEFT JOIN prepaid_ledger_totals t ON t.account_id = ids.account_id`
	rows, err := store.db.QueryContext(ctx, query, routedWM, mediaWM)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	flags := make([]bool, len(prepaidLedgerTotalsColumns))
	dest := make([]any, len(flags))
	for i := range flags {
		dest[i] = &flags[i]
	}
	for rows.Next() {
		if err := rows.Scan(dest...); err != nil {
			t.Fatal(err)
		}
		out.Accounts++
		drifted := false
		for i, f := range flags {
			if f {
				drifted = true
				out.Columns[prepaidLedgerTotalsColumns[i]]++
			}
		}
		if drifted {
			out.Drifted++
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func assertDriftEqual(t *testing.T, got, want PrepaidLedgerDrift) {
	t.Helper()
	if got.Accounts != want.Accounts || got.Drifted != want.Drifted || got.MissingTriggers != want.MissingTriggers {
		t.Fatalf("drift mismatch: got %+v, want %+v", got, want)
	}
	for _, col := range prepaidLedgerTotalsColumns {
		if got.Columns[col] != want.Columns[col] {
			t.Fatalf("drift column %s: got %d, want %d (got=%+v want=%+v)", col, got.Columns[col], want.Columns[col], got, want)
		}
	}
}

func TestPrepaidLedgerTotalsCheckChunkedParity(t *testing.T) {
	prevChunk := prepaidLedgerCheckChunkAccounts
	prevYield := prepaidLedgerCheckYield
	prepaidLedgerCheckChunkAccounts = 2
	prepaidLedgerCheckYield = 0
	t.Cleanup(func() {
		prepaidLedgerCheckChunkAccounts = prevChunk
		prepaidLedgerCheckYield = prevYield
	})

	store := openTestBillingStore(t)
	h := &ledgerTotalsHarness{t: t, store: store, ctx: context.Background()}
	now := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)

	// Empty store.
	got, err := store.CheckPrepaidLedgerTotals(h.ctx)
	if err != nil {
		t.Fatal(err)
	}
	assertDriftEqual(t, got, referenceCheckPrepaidLedgerTotals(t, store))

	// Populate distinct accounts across every source table, including empty
	// string, totals-only row, simultaneous routed+media unlogged charges,
	// routed/media promo rows, supplier attribution, and exact chunk boundaries (chunkSize = 2).
	h.exec(`INSERT INTO prepaid_ledger_totals (account_id) VALUES ('only-totals')`)
	h.settleDirect("routed_billing_charges", "routed", "", "r-empty", RoutedFundingPrepaid, 100, 0, now)
	h.settleDirect("routed_billing_charges", "routed", "a-routed", "r-1", RoutedFundingPrepaid, 200, 0, now)
	h.exec(`INSERT INTO routed_charge_suppliers (charge_id, hold_id, request_id, supplier_offer_id, eligible_usdc_credits, created_at)
SELECT charge_id, hold_id, request_id, 'offer-a', 80, ? FROM routed_billing_charges WHERE request_id = 'r-1'`, now.Format(time.RFC3339Nano))
	if err := store.withImmediateTx(h.ctx, func(conn *sql.Conn) error {
		var chargeID int64
		if err := conn.QueryRowContext(h.ctx, `SELECT charge_id FROM routed_billing_charges WHERE request_id = 'r-1'`).Scan(&chargeID); err != nil {
			return err
		}
		return addSupplierAttributedTx(h.ctx, conn, "a-routed", chargeID, 80)
	}); err != nil {
		t.Fatal(err)
	}
	h.exec(`INSERT INTO promo_credit_balances (account_id, granted_credits, spent_credits) VALUES ('a-routed', 50, 0)`)
	h.settleDirect("routed_billing_charges", "routed", "a-routed", "r-promo", RoutedFundingPrepaid, 120, 50, now)
	h.settleDirect("media_billing_charges", "media", "a-routed", "m-both", RoutedFundingPrepaid, 90, 0, now)
	h.settleDirect("media_billing_charges", "media", "b-media", "m-1", RoutedFundingPrepaid, 300, 0, now)
	h.exec(`INSERT INTO promo_credit_charges (account_id, request_id, source_type, gross_credits, promo_credits, usdc_credits, created_at_utc)
VALUES ('c-promo', 'f-1', 'fleet', 50, 20, 30, ?)`, now.Format(time.RFC3339Nano))
	h.exec(`INSERT INTO prepaid_payments (payer, nonce, account_id, pay_to, amount_credits, from_block, valid_before, status, created_at_utc)
VALUES ('0xp1', 'n1', 'd-crypto', '0xr', 400, 1, 0, 'credited', ?)`, now.Format(time.RFC3339Nano))
	h.exec(`INSERT INTO affiliate_ledger (referrer_account_id, referred_account_id, source_type, source_ref_id, paid_spend_credits,
    net_margin_credits, rate_bps, commission_credits, tier_at_accrual, status, accrued_at_utc, mature_at_utc)
VALUES ('ref', 'e-aff', 'routed', 'ref-1', 75, 0, 0, 0, 'starter', 'pending', ?, ?)`, now.Format(time.RFC3339Nano), now.Format(time.RFC3339Nano))
	h.exec(`INSERT INTO prepaid_ledger_totals (account_id) VALUES ('z-zero-only')`)

	got, err = store.CheckPrepaidLedgerTotals(h.ctx)
	if err != nil {
		t.Fatal(err)
	}
	want := referenceCheckPrepaidLedgerTotals(t, store)
	if got.Accounts != 8 || got.Drifted != 0 {
		t.Fatalf("clean chunked check = %+v, want 8 accounts and 0 drift", got)
	}
	assertDriftEqual(t, got, want)

	// Introduce drift on totals-only account, missing totals row, and regular account.
	h.exec(`UPDATE prepaid_ledger_totals SET crypto_paid_credits = 9 WHERE account_id = 'only-totals'`)
	h.exec(`DELETE FROM prepaid_ledger_totals WHERE account_id = 'b-media'`)
	h.exec(`UPDATE prepaid_ledger_totals SET affiliate_attributed_credits = 1 WHERE account_id = 'e-aff'`)
	h.exec(`UPDATE prepaid_ledger_totals SET unlogged_usdc_credits = 999 WHERE account_id = ''`)
	h.exec(`DROP TRIGGER plt1_pp_ins`)

	got, err = store.CheckPrepaidLedgerTotals(h.ctx)
	if err != nil {
		t.Fatal(err)
	}
	want = referenceCheckPrepaidLedgerTotals(t, store)
	want.MissingTriggers = 1
	if got.Drifted != 4 || got.MissingTriggers != 1 {
		t.Fatalf("drifted = %+v, want 4 drifted and 1 missing trigger", got)
	}
	assertDriftEqual(t, got, want)
}

func TestPrepaidLedgerTotalsCheckConcurrentWritesNoFalsePositive(t *testing.T) {
	prevChunk := prepaidLedgerCheckChunkAccounts
	prevYield := prepaidLedgerCheckYield
	prepaidLedgerCheckChunkAccounts = 1
	prepaidLedgerCheckYield = 2 * time.Millisecond
	t.Cleanup(func() {
		prepaidLedgerCheckChunkAccounts = prevChunk
		prepaidLedgerCheckYield = prevYield
	})

	store := openTestBillingStore(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	now := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	accounts := []string{"cw-1", "cw-2", "cw-3", "cw-4", "cw-5"}
	for _, acct := range accounts {
		seedPrepaidAccount(t, store, acct, 10_000_000)
	}

	var wg sync.WaitGroup
	errCh := make(chan error, 1)
	wg.Add(1)
	go func() {
		defer wg.Done()
		seq := 0
		for ctx.Err() == nil {
			seq++
			acct := accounts[seq%len(accounts)]
			req := fmt.Sprintf("cw-%d", seq)
			hold, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
				AccountID: acct, RequestID: req, Model: "m", NormalizedModel: "m", Funding: RoutedFundingPrepaid,
				MaxPromptTokens: 1000, MaxOutputTokens: 500, PromptRatePerMtok: 1000, CompletionRateMtok: 2000,
				GlobalMultiplierPPM: 1_000_000, Now: now.Add(time.Duration(seq) * time.Millisecond),
			})
			if err != nil {
				if ctx.Err() != nil {
					return
				}
				select {
				case errCh <- fmt.Errorf("admit: %w", err):
				default:
				}
				return
			}
			if _, err := store.CloseRoutedHold(ctx, RoutedCloseInput{
				HoldID: hold.HoldID, PromptTokens: 100, CompletionTokens: 50,
				Now: now.Add(time.Duration(seq) * time.Millisecond),
			}); err != nil {
				if ctx.Err() != nil {
					return
				}
				select {
				case errCh <- fmt.Errorf("close: %w", err):
				default:
				}
				return
			}
		}
	}()

	for i := 0; i < 6; i++ {
		drift, err := store.CheckPrepaidLedgerTotals(ctx)
		if err != nil {
			cancel()
			wg.Wait()
			t.Fatalf("check %d: %v", i, err)
		}
		if drift.Drifted != 0 || drift.MissingTriggers != 0 {
			cancel()
			wg.Wait()
			t.Fatalf("check %d: unexpected false-positive drift %+v", i, drift)
		}
	}
	cancel()
	wg.Wait()
	select {
	case err := <-errCh:
		t.Fatal(err)
	default:
	}
}

func TestPrepaidLedgerTotalsCheckContextCancelDuringYield(t *testing.T) {
	prevChunk := prepaidLedgerCheckChunkAccounts
	prevYield := prepaidLedgerCheckYield
	prepaidLedgerCheckChunkAccounts = 1
	prepaidLedgerCheckYield = 5 * time.Second
	t.Cleanup(func() {
		prepaidLedgerCheckChunkAccounts = prevChunk
		prepaidLedgerCheckYield = prevYield
	})

	store := openTestBillingStore(t)
	for _, acct := range []string{"c1", "c2", "c3"} {
		seedPrepaidAccount(t, store, acct, 1000)
	}
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(40 * time.Millisecond)
		cancel()
	}()
	start := time.Now()
	_, err := store.CheckPrepaidLedgerTotals(ctx)
	elapsed := time.Since(start)
	if err != context.Canceled {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if elapsed > time.Second {
		t.Fatalf("cancel took %s, want < 1s", elapsed)
	}
}

func TestPrepaidLedgerTotalsCheckReleasesSnapshotAndUsesIndexes(t *testing.T) {
	prevChunk := prepaidLedgerCheckChunkAccounts
	prevYield := prepaidLedgerCheckYield
	prevHook := prepaidLedgerCheckBeforeYield
	prepaidLedgerCheckChunkAccounts = 1
	prepaidLedgerCheckYield = 0
	t.Cleanup(func() {
		prepaidLedgerCheckChunkAccounts = prevChunk
		prepaidLedgerCheckYield = prevYield
		prepaidLedgerCheckBeforeYield = prevHook
	})

	store := openTestBillingStore(t)
	for _, acct := range []string{"w1", "w2", "w3"} {
		seedPrepaidAccount(t, store, acct, 1000)
	}

	// Verify loose index scan uses each source table's leading account index
	// for both hasCursor = false and hasCursor = true, with no full-table SCAN.
	for _, src := range prepaidLedgerAccountSources {
		for _, tc := range []struct {
			name string
			q    string
			args []any
		}{
			{
				name: "initial",
				q: `EXPLAIN QUERY PLAN WITH RECURSIVE next_acct(acct) AS (
    SELECT (SELECT MIN(` + src.col + `) FROM ` + src.table + `)
    UNION ALL
    SELECT (SELECT MIN(` + src.col + `) FROM ` + src.table + ` WHERE ` + src.col + ` > acct)
      FROM next_acct
     WHERE acct IS NOT NULL
     LIMIT ?1
)
SELECT acct FROM next_acct WHERE acct IS NOT NULL`,
				args: []any{10},
			},
			{
				name: "cursor",
				q: `EXPLAIN QUERY PLAN WITH RECURSIVE next_acct(acct) AS (
    SELECT (SELECT MIN(` + src.col + `) FROM ` + src.table + ` WHERE ` + src.col + ` > ?1)
    UNION ALL
    SELECT (SELECT MIN(` + src.col + `) FROM ` + src.table + ` WHERE ` + src.col + ` > acct)
      FROM next_acct
     WHERE acct IS NOT NULL
     LIMIT ?2
)
SELECT acct FROM next_acct WHERE acct IS NOT NULL`,
				args: []any{"a", 10},
			},
		} {
			rows, err := store.db.Query(tc.q, tc.args...)
			if err != nil {
				t.Fatal(err)
			}
			var plan []string
			for rows.Next() {
				var id, parent, unused int
				var detail string
				if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
					_ = rows.Close()
					t.Fatal(err)
				}
				plan = append(plan, detail)
			}
			rowErr := rows.Err()
			_ = rows.Close()
			if rowErr != nil {
				t.Fatal(rowErr)
			}
			joined := strings.Join(plan, "\n")
			if strings.Contains(joined, "SCAN "+src.table+" ") || strings.Contains(joined, "SCAN TABLE "+src.table) {
				t.Fatalf("%s (%s) loose scan plan performs full table scan:\n%s", src.table, tc.name, joined)
			}
			if !strings.Contains(joined, "SEARCH "+src.table) {
				t.Fatalf("%s (%s) loose scan plan does not seek %s via index:\n%s", src.table, tc.name, src.table, joined)
			}
		}
	}

	// Synchronize deterministically right after chunk 1 releases its snapshot
	// and verify a WAL TRUNCATE checkpoint succeeds with busy == 0.
	enteredYield := make(chan struct{})
	releaseYield := make(chan struct{})
	var once sync.Once
	prepaidLedgerCheckBeforeYield = func() {
		once.Do(func() {
			close(enteredYield)
			<-releaseYield
		})
	}
	done := make(chan error, 1)
	go func() {
		drift, err := store.CheckPrepaidLedgerTotals(context.Background())
		if err != nil {
			done <- err
			return
		}
		if drift.Accounts != 3 || drift.Drifted != 0 {
			done <- fmt.Errorf("unexpected drift: %+v", drift)
			return
		}
		done <- nil
	}()
	<-enteredYield
	var busy, logFrames, checkpointed int
	err := store.db.QueryRow(`PRAGMA wal_checkpoint(TRUNCATE)`).Scan(&busy, &logFrames, &checkpointed)
	close(releaseYield)
	if err != nil {
		<-done
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if busy != 0 {
		t.Fatalf("wal_checkpoint(TRUNCATE) busy=%d log=%d checkpointed=%d, want busy=0 during yield", busy, logFrames, checkpointed)
	}
}

func TestPrepaidLedgerTotalsCheckOver64AccountsMultiSource(t *testing.T) {
	prevChunk := prepaidLedgerCheckChunkAccounts
	prevYield := prepaidLedgerCheckYield
	prepaidLedgerCheckChunkAccounts = defaultPrepaidLedgerCheckChunks // 64
	prepaidLedgerCheckYield = 0
	t.Cleanup(func() {
		prepaidLedgerCheckChunkAccounts = prevChunk
		prepaidLedgerCheckYield = prevYield
	})

	store := openTestBillingStore(t)
	h := &ledgerTotalsHarness{t: t, store: store, ctx: context.Background()}
	now := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)

	// 75 accounts (> 64 chunkSize) in routed_billing_charges so the primary
	// source spans multiple chunks and hits the per-source LIMIT.
	for i := 0; i < 75; i++ {
		acct := fmt.Sprintf("r-%03d", i)
		h.settleDirect("routed_billing_charges", "routed", acct, fmt.Sprintf("req-%03d", i), RoutedFundingPrepaid, int64(100+i), 0, now)
	}
	// 10 disjoint accounts spread across every other source table, interleaving
	// before, between, and after the routed range.
	for _, acct := range []string{"0-totals", "s-totals"} {
		h.exec(`INSERT INTO prepaid_ledger_totals (account_id) VALUES (?)`, acct)
	}
	for _, acct := range []string{"0-media", "s-media"} {
		h.settleDirect("media_billing_charges", "media", acct, "m-"+acct, RoutedFundingPrepaid, 200, 0, now)
	}
	for _, acct := range []string{"0-promo", "s-promo"} {
		h.exec(`INSERT INTO promo_credit_charges (account_id, request_id, source_type, gross_credits, promo_credits, usdc_credits, created_at_utc)
VALUES (?, ?, 'fleet', 50, 20, 30, ?)`, acct, "f-"+acct, now.Format(time.RFC3339Nano))
	}
	for _, acct := range []string{"0-crypto", "s-crypto"} {
		h.exec(`INSERT INTO prepaid_payments (payer, nonce, account_id, pay_to, amount_credits, from_block, valid_before, status, created_at_utc)
VALUES (?, ?, ?, '0xr', 400, 1, 0, 'credited', ?)`, "0xp-"+acct, "n-"+acct, acct, now.Format(time.RFC3339Nano))
	}
	for _, acct := range []string{"0-aff", "s-aff"} {
		h.exec(`INSERT INTO affiliate_ledger (referrer_account_id, referred_account_id, source_type, source_ref_id, paid_spend_credits,
    net_margin_credits, rate_bps, commission_credits, tier_at_accrual, status, accrued_at_utc, mature_at_utc)
VALUES ('ref', ?, 'routed', ?, 75, 0, 0, 0, 'starter', 'pending', ?, ?)`, acct, "a-"+acct, now.Format(time.RFC3339Nano), now.Format(time.RFC3339Nano))
	}

	got, err := store.CheckPrepaidLedgerTotals(h.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got.Accounts != 85 || got.Drifted != 0 {
		t.Fatalf("clean multi-source check = %+v, want 85 accounts and 0 drift", got)
	}
	assertDriftEqual(t, got, referenceCheckPrepaidLedgerTotals(t, store))

	// Corrupt one account past the 64-account boundary and one disjoint account.
	h.exec(`UPDATE prepaid_ledger_totals SET routed_prepaid_gross_credits = routed_prepaid_gross_credits + 7 WHERE account_id = 'r-070'`)
	h.exec(`UPDATE prepaid_ledger_totals SET crypto_paid_credits = crypto_paid_credits + 3 WHERE account_id = 's-crypto'`)

	got, err = store.CheckPrepaidLedgerTotals(h.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got.Accounts != 85 || got.Drifted != 2 {
		t.Fatalf("drifted multi-source check = %+v, want 85 accounts and 2 drifted", got)
	}
	assertDriftEqual(t, got, referenceCheckPrepaidLedgerTotals(t, store))

	// Exact chunkSize (64) accounts straddling across all 6 source tables
	// (with overlaps) must terminate cleanly without skipping or double-counting.
	exactStore := openTestBillingStore(t)
	eh := &ledgerTotalsHarness{t: t, store: exactStore, ctx: context.Background()}
	for i := 0; i < 64; i++ {
		acct := fmt.Sprintf("ex-%03d", i)
		switch i % 6 {
		case 0:
			eh.settleDirect("routed_billing_charges", "routed", acct, fmt.Sprintf("er-%03d", i), RoutedFundingPrepaid, 100, 0, now)
		case 1:
			eh.settleDirect("media_billing_charges", "media", acct, fmt.Sprintf("em-%03d", i), RoutedFundingPrepaid, 100, 0, now)
		case 2:
			eh.exec(`INSERT INTO promo_credit_charges (account_id, request_id, source_type, gross_credits, promo_credits, usdc_credits, created_at_utc)
VALUES (?, ?, 'fleet', 50, 20, 30, ?)`, acct, fmt.Sprintf("ef-%03d", i), now.Format(time.RFC3339Nano))
		case 3:
			eh.exec(`INSERT INTO prepaid_payments (payer, nonce, account_id, pay_to, amount_credits, from_block, valid_before, status, created_at_utc)
VALUES (?, ?, ?, '0xr', 400, 1, 0, 'credited', ?)`, fmt.Sprintf("0xe-%03d", i), fmt.Sprintf("en-%03d", i), acct, now.Format(time.RFC3339Nano))
		case 4:
			eh.exec(`INSERT INTO affiliate_ledger (referrer_account_id, referred_account_id, source_type, source_ref_id, paid_spend_credits,
    net_margin_credits, rate_bps, commission_credits, tier_at_accrual, status, accrued_at_utc, mature_at_utc)
VALUES ('ref', ?, 'routed', ?, 75, 0, 0, 0, 'starter', 'pending', ?, ?)`, acct, fmt.Sprintf("ea-%03d", i), now.Format(time.RFC3339Nano), now.Format(time.RFC3339Nano))
		case 5:
			eh.exec(`INSERT INTO prepaid_ledger_totals (account_id) VALUES (?)`, acct)
		}
		// Overlap every 3rd account into routed_billing_charges as well.
		if i%3 == 0 && i%6 != 0 {
			eh.settleDirect("routed_billing_charges", "routed", acct, fmt.Sprintf("ero-%03d", i), RoutedFundingPrepaid, 10, 0, now)
		}
	}
	egot, err := exactStore.CheckPrepaidLedgerTotals(eh.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if egot.Accounts != 64 || egot.Drifted != 0 {
		t.Fatalf("exact 64-account multi-source check = %+v, want 64 accounts and 0 drift", egot)
	}
	assertDriftEqual(t, egot, referenceCheckPrepaidLedgerTotals(t, exactStore))
}
