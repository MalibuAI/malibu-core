package billing

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/config"
)

func TestFleetAdmit_USDCOnly_C5(t *testing.T) {
	_, store := newRequestAndBillingStores(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)

	// Promo-only account must NOT be admitted on Fleet.
	if err := store.withImmediateTx(ctx, func(conn *sql.Conn) error {
		_, err := grantPromoCreditsTx(ctx, conn, "acct_promo_only", promoCreditSourcePromoCode, 5_000_000, "test:promo_only", "{}", now)
		return err
	}); err != nil {
		t.Fatalf("grantPromoCreditsTx: %v", err)
	}
	dec, err := store.AdmitPrepaidForKey(ctx, "acct_promo_only", "req_fleet_promo", "model-a", "", 1_000_000, true, now)
	if err != nil {
		t.Fatalf("AdmitPrepaidForKey promo-only err: %v", err)
	}
	if dec.Held || !dec.Short {
		t.Fatalf("promo-only Fleet admit = %+v, want Held=false Short=true", dec)
	}

	// Mixed USDC + promo account admits strictly up to USDCAvailable().
	if _, err := store.db.ExecContext(ctx, `INSERT INTO prepaid_balances (account_id, paid_credits) VALUES ('acct_mixed', 2000000)`); err != nil {
		t.Fatalf("seed paid_credits: %v", err)
	}
	if err := store.withImmediateTx(ctx, func(conn *sql.Conn) error {
		_, err := grantPromoCreditsTx(ctx, conn, "acct_mixed", promoCreditSourcePromoCode, 10_000_000, "test:mixed", "{}", now)
		return err
	}); err != nil {
		t.Fatalf("grantPromoCreditsTx mixed: %v", err)
	}
	dec, err = store.AdmitPrepaidForKey(ctx, "acct_mixed", "req_fleet_too_big", "model-a", "", 2_500_000, true, now)
	if err != nil {
		t.Fatalf("AdmitPrepaidForKey mixed over-usdc err: %v", err)
	}
	if dec.Held || !dec.Short {
		t.Fatalf("mixed over-USDC Fleet admit = %+v, want Held=false Short=true", dec)
	}
	dec, err = store.AdmitPrepaidForKey(ctx, "acct_mixed", "req_fleet_ok", "model-a", "", 1_500_000, true, now)
	if err != nil || !dec.Held {
		t.Fatalf("mixed within-USDC Fleet admit = %+v err=%v, want Held=true", dec, err)
	}
	var promoHeld int64
	if err := store.db.QueryRowContext(ctx, `SELECT COALESCE(SUM(bound_credits),0) FROM promo_credit_holds WHERE account_id='acct_mixed' AND source_type='fleet'`).Scan(&promoHeld); err != nil {
		t.Fatalf("query fleet promo holds: %v", err)
	}
	if promoHeld != 0 {
		t.Fatalf("fleet promo hold = %d, want 0", promoHeld)
	}
}

func TestValidateCreatePromoCodeInput_PaygBounds(t *testing.T) {
	// Valid bonus_percent.
	p, err := ValidateCreatePromoCodeInput(CreatePromoCodeInput{
		Code:              "boost20",
		Kind:              PromoKindBonusPercent,
		AppliesTo:         PromoAppliesToPaygTopUp,
		AllowedRails:      "base_usdc, tron_trc20",
		BonusBps:          2000,
		MinDepositCredits: 10_000_000,
		MaxBonusCredits:   25_000_000,
	})
	if err != nil {
		t.Fatalf("valid bonus_percent err=%v", err)
	}
	if p.Code != "BOOST20" || p.AllowedRails != "base_usdc,tron_trc20" {
		t.Fatalf("unexpected normalized promo: %+v", p)
	}

	// Valid bonus_fixed <= min_deposit_credits (defaults max_bonus_credits = bonus_credits).
	pf, err := ValidateCreatePromoCodeInput(CreatePromoCodeInput{
		Code:              "tenfree",
		Kind:              PromoKindBonusFixed,
		AppliesTo:         PromoAppliesToPaygTopUp,
		BonusCredits:      10_000_000,
		MinDepositCredits: 10_000_000,
	})
	if err != nil {
		t.Fatalf("valid bonus_fixed err=%v", err)
	}
	if pf.MaxBonusCredits != 10_000_000 || pf.AllowedRails != "base_usdc,tron_trc20" {
		t.Fatalf("unexpected bonus_fixed: %+v", pf)
	}

	cases := []struct {
		name string
		in   CreatePromoCodeInput
		want error
	}{
		{"fixed exceeds min deposit", CreatePromoCodeInput{Code: "BAD1", Kind: PromoKindBonusFixed, AppliesTo: PromoAppliesToPaygTopUp, BonusCredits: 10_000_001, MinDepositCredits: 10_000_000}, ErrPromoDiscountOutOfBounds},
		{"fixed zero min deposit", CreatePromoCodeInput{Code: "BAD2", Kind: PromoKindBonusFixed, AppliesTo: PromoAppliesToPaygTopUp, BonusCredits: 5_000_000}, ErrPromoDiscountOutOfBounds},
		{"percent missing max bonus", CreatePromoCodeInput{Code: "BAD3", Kind: PromoKindBonusPercent, AppliesTo: PromoAppliesToPaygTopUp, BonusBps: 1000}, ErrPromoDiscountOutOfBounds},
		{"percent over 100pct", CreatePromoCodeInput{Code: "BAD4", Kind: PromoKindBonusPercent, AppliesTo: PromoAppliesToPaygTopUp, BonusBps: 10001, MaxBonusCredits: 5_000_000}, ErrPromoDiscountOutOfBounds},
		{"invalid rail", CreatePromoCodeInput{Code: "BAD5", Kind: PromoKindBonusPercent, AppliesTo: PromoAppliesToPaygTopUp, AllowedRails: "wire_transfer", BonusBps: 1000, MaxBonusCredits: 5_000_000}, ErrPromoIneligible},
		{"trailing comma rail", CreatePromoCodeInput{Code: "BAD6", Kind: PromoKindBonusPercent, AppliesTo: PromoAppliesToPaygTopUp, AllowedRails: "base_usdc,", BonusBps: 1000, MaxBonusCredits: 5_000_000}, ErrPromoIneligible},
		{"stripe coupon on payg", CreatePromoCodeInput{Code: "BAD7", Kind: PromoKindBonusPercent, AppliesTo: PromoAppliesToPaygTopUp, StripeCouponID: "cpn_123", BonusBps: 1000, MaxBonusCredits: 5_000_000}, ErrPlanInvalidInput},
		{"payg field on unlimited", CreatePromoCodeInput{Code: "BAD8", Kind: PromoKindStripePercentOff, AppliesTo: PromoAppliesToUnlimited, StripeCouponID: "cpn_123", DiscountBps: 1000, BonusBps: 500}, ErrPlanInvalidInput},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := ValidateCreatePromoCodeInput(tc.in); !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
		})
	}
}

func TestPromoPayg_SchemaMigrationAndLazyFloor(t *testing.T) {
	_, store := newRequestAndBillingStores(t)
	ctx := context.Background()

	// Simulate a Phase 1 database schema prior to PAYG widenings & additive columns.
	if _, err := store.db.ExecContext(ctx, `
DROP TABLE IF EXISTS promo_crypto_claims;
DROP TABLE IF EXISTS promo_redemptions;
DROP TABLE IF EXISTS promo_codes;
CREATE TABLE promo_codes (
    code TEXT PRIMARY KEY,
    kind TEXT NOT NULL CHECK(kind IN ('stripe_percent_off','stripe_amount_off')),
    applies_to TEXT NOT NULL DEFAULT 'unlimited' CHECK(applies_to IN ('unlimited')),
    allowed_rails TEXT NOT NULL DEFAULT 'stripe_card',
    discount_bps INTEGER NOT NULL DEFAULT 0,
    discount_cents INTEGER NOT NULL DEFAULT 0,
    max_redemptions_total INTEGER,
    max_redemptions_per_account INTEGER NOT NULL DEFAULT 1,
    starts_at_utc TEXT NOT NULL DEFAULT '',
    expires_at_utc TEXT NOT NULL DEFAULT '',
    first_purchase_only INTEGER NOT NULL DEFAULT 0,
    stripe_coupon_id TEXT NOT NULL,
    partner_code TEXT NOT NULL DEFAULT '',
    block_partner_self_redeem INTEGER NOT NULL DEFAULT 1,
    active INTEGER NOT NULL DEFAULT 1,
    created_at_utc TEXT NOT NULL,
    updated_at_utc TEXT NOT NULL
);
CREATE TABLE promo_redemptions (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    promo_code TEXT NOT NULL REFERENCES promo_codes(code),
    account_id TEXT NOT NULL,
    rail TEXT NOT NULL DEFAULT 'stripe_card',
    applies_to TEXT NOT NULL DEFAULT 'unlimited',
    status TEXT NOT NULL CHECK(status IN ('reserved','redeemed','released','voided','clawed_back')),
    idempotency_key TEXT NOT NULL DEFAULT '',
    plan_mode TEXT NOT NULL DEFAULT '',
    plan_seats INTEGER NOT NULL DEFAULT 0,
    checkout_session_id TEXT NOT NULL DEFAULT '',
    source_ref TEXT NOT NULL DEFAULT '',
    card_fingerprint TEXT NOT NULL DEFAULT '',
    subtotal_cents INTEGER NOT NULL DEFAULT 0,
    discount_cents INTEGER NOT NULL DEFAULT 0,
    net_cents INTEGER NOT NULL DEFAULT 0,
    expires_at_utc TEXT NOT NULL DEFAULT '',
    created_at_utc TEXT NOT NULL,
    updated_at_utc TEXT NOT NULL
);
`); err != nil {
		t.Fatalf("setup phase1 schema: %v", err)
	}
	// Reset compat floor below 16.
	if _, err := store.db.ExecContext(ctx, `UPDATE billing_compat_floor SET contract = 15 WHERE id = 1`); err != nil && !strings.Contains(err.Error(), "no such table") {
		t.Fatalf("reset floor: %v", err)
	}

	if err := store.ensurePaygPromoSchema(ctx); err != nil {
		t.Fatalf("ensurePaygPromoSchema: %v", err)
	}
	var floor int
	_ = store.db.QueryRowContext(ctx, `SELECT COALESCE((SELECT contract FROM billing_compat_floor WHERE id = 1), 0)`).Scan(&floor)
	if floor >= billingCompatContractPaygPromos {
		t.Fatalf("compat floor bumped prematurely during schema migration: got %d, want < %d", floor, billingCompatContractPaygPromos)
	}
	// Must now accept PAYG promo code insert without table copy.
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	if _, err := store.CreatePromoCode(ctx, CreatePromoCodeInput{
		Code:              "MIGR20",
		Kind:              PromoKindBonusPercent,
		AppliesTo:         PromoAppliesToPaygTopUp,
		BonusBps:          2000,
		MinDepositCredits: 5_000_000,
		MaxBonusCredits:   10_000_000,
	}, now); err != nil {
		t.Fatalf("CreatePromoCode after migration: %v", err)
	}
}

func TestPromoPayg_BaseHDAndTronAnchoredClaims(t *testing.T) {
	_, store := newRequestAndBillingStores(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)

	maxTotal := int64(1)
	if _, err := store.CreatePromoCode(ctx, CreatePromoCodeInput{
		Code:                "BASE20",
		Kind:                PromoKindBonusPercent,
		AppliesTo:           PromoAppliesToPaygTopUp,
		BonusBps:            2000,
		MinDepositCredits:   10_000_000,
		MaxBonusCredits:     5_000_000,
		MaxRedemptionsTotal: &maxTotal,
		FirstPurchaseOnly:   true,
	}, now); err != nil {
		t.Fatalf("CreatePromoCode BASE20: %v", err)
	}
	if _, err := store.CreatePromoCode(ctx, CreatePromoCodeInput{
		Code:              "ALT10",
		Kind:              PromoKindBonusPercent,
		AppliesTo:         PromoAppliesToPaygTopUp,
		BonusBps:          1000,
		MinDepositCredits: 5_000_000,
		MaxBonusCredits:   5_000_000,
		ExpiresAtUTC:      now.Add(2 * time.Hour).Format(time.RFC3339),
	}, now); err != nil {
		t.Fatalf("CreatePromoCode ALT10: %v", err)
	}

	baseAddr, err := store.GetOrCreateBaseDepositAddress(ctx, "acct_base1", func(uint32) (string, string, error) {
		return "0x1111111111111111111111111111111111111111", "0x1111111111111111111111111111111111111111", nil
	}, 100, now)
	if err != nil {
		t.Fatalf("GetOrCreateBaseDepositAddress: %v", err)
	}

	// Claim anchors to block 500; idempotent replay preserves anchor 500.
	c1, err := store.CreateCryptoPromoClaim(ctx, "acct_base1", "base20", PromoRailBaseUSDC, 500, 0, DefaultCryptoPromoClaimTTL, now)
	if err != nil {
		t.Fatalf("CreateCryptoPromoClaim: %v", err)
	}
	c2, err := store.CreateCryptoPromoClaim(ctx, "acct_base1", "BASE20", PromoRailBaseUSDC, 999, 0, DefaultCryptoPromoClaimTTL, now.Add(time.Minute))
	if err != nil {
		t.Fatalf("CreateCryptoPromoClaim replay: %v", err)
	}
	if c1.ClaimID != c2.ClaimID || c2.BaseFromBlock != 500 {
		t.Fatalf("replay did not preserve original anchor: c1=%+v c2=%+v", c1, c2)
	}

	// Retroactive tx (block == 500 <= anchor 500) credits deposit with 0 bonus and leaves claim pending.
	bonus, err := store.CreditBaseHDDeposit(ctx, "acct_base1", "0xaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", baseAddr.DepositAddressLow, "0x"+strings.Repeat("1", 64), 10_000_000, 500, now.Add(2*time.Minute))
	if err != nil || bonus != 0 {
		t.Fatalf("retroactive deposit bonus=%d err=%v, want 0", bonus, err)
	}
	active, err := store.ListActiveCryptoPromoClaims(ctx, "acct_base1", now.Add(2*time.Minute))
	if err != nil || len(active) != 1 {
		t.Fatalf("expected claim still pending after retroactive tx: len=%d err=%v", len(active), err)
	}

	// Claiming ALT10 replaces BASE20 and clamps expiry to code expires_at_utc (+2h, not +24h).
	cAlt, err := store.CreateCryptoPromoClaim(ctx, "acct_base1", "ALT10", PromoRailBaseUSDC, 550, 0, DefaultCryptoPromoClaimTTL, now.Add(3*time.Minute))
	if err != nil {
		t.Fatalf("CreateCryptoPromoClaim replace: %v", err)
	}
	wantExp := now.Add(2 * time.Hour).Format(promoTSFmt)
	if cAlt.ExpiresAtUTC != wantExp {
		t.Fatalf("clamped expires_at_utc=%q, want %q", cAlt.ExpiresAtUTC, wantExp)
	}
	// Cancel works and hides claim from active list.
	if err := store.CancelCryptoPromoClaim(ctx, "acct_base1", cAlt.ClaimID, now.Add(4*time.Minute)); err != nil {
		t.Fatalf("CancelCryptoPromoClaim: %v", err)
	}
	if err := store.CancelCryptoPromoClaim(ctx, "acct_base1", cAlt.ClaimID, now.Add(4*time.Minute)); !errors.Is(err, ErrPromoClaimNotFound) {
		t.Fatalf("second cancel err=%v, want ErrPromoClaimNotFound", err)
	}

	// Fresh account for qualifying Base HD deposit + dust check + compat floor 16 bump.
	baseAddr2, err := store.GetOrCreateBaseDepositAddress(ctx, "acct_base2", func(uint32) (string, string, error) {
		return "0x2222222222222222222222222222222222222222", "0x2222222222222222222222222222222222222222", nil
	}, 100, now)
	if err != nil {
		t.Fatalf("GetOrCreateBaseDepositAddress 2: %v", err)
	}
	if _, err := store.CreateCryptoPromoClaim(ctx, "acct_base2", "BASE20", PromoRailBaseUSDC, 600, 0, DefaultCryptoPromoClaimTTL, now); err != nil {
		t.Fatalf("claim acct_base2: %v", err)
	}
	// Dust below min_deposit_credits (10M) grants 0 and keeps claim pending.
	bonus, err = store.CreditBaseHDDeposit(ctx, "acct_base2", "0xbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", baseAddr2.DepositAddressLow, "0x"+strings.Repeat("2", 64), 2_000_000, 605, now.Add(time.Minute))
	if err != nil || bonus != 0 {
		t.Fatalf("dust deposit bonus=%d err=%v, want 0", bonus, err)
	}
	// Now acct_base2 has a prior purchase (2M), so test qualifying first purchase on acct_base3!
	baseAddr3, err := store.GetOrCreateBaseDepositAddress(ctx, "acct_base3", func(uint32) (string, string, error) {
		return "0x3333333333333333333333333333333333333333", "0x3333333333333333333333333333333333333333", nil
	}, 100, now)
	if err != nil {
		t.Fatalf("GetOrCreateBaseDepositAddress 3: %v", err)
	}
	claim3, err := store.CreateCryptoPromoClaim(ctx, "acct_base3", "BASE20", PromoRailBaseUSDC, 610, 0, DefaultCryptoPromoClaimTTL, now)
	if err != nil {
		t.Fatalf("claim acct_base3: %v", err)
	}
	// Qualifying deposit of $30 (20% = $6 capped at $5 = 5_000_000).
	bonus, err = store.CreditBaseHDDeposit(ctx, "acct_base3", "0xcccccccccccccccccccccccccccccccccccccccc", baseAddr3.DepositAddressLow, "0x"+strings.Repeat("3", 64), 30_000_000, 615, now.Add(2*time.Minute))
	if err != nil || bonus != 5_000_000 {
		t.Fatalf("qualifying base deposit bonus=%d err=%v, want 5000000", bonus, err)
	}
	var status string
	if err := store.db.QueryRowContext(ctx, `SELECT status FROM promo_crypto_claims WHERE claim_id = ?`, claim3.ClaimID).Scan(&status); err != nil || status != "redeemed" {
		t.Fatalf("claim3 status=%q err=%v, want redeemed", status, err)
	}
	var floor int
	if err := store.db.QueryRowContext(ctx, `SELECT contract FROM billing_compat_floor WHERE id = 1`).Scan(&floor); err != nil || floor != billingCompatContractPaygPromos {
		t.Fatalf("compat floor=%d err=%v, want %d", floor, err, billingCompatContractPaygPromos)
	}
	// max_redemptions_total=1 is now exhausted.
	if _, err := store.CreateCryptoPromoClaim(ctx, "acct_base4", "BASE20", PromoRailBaseUSDC, 700, 0, DefaultCryptoPromoClaimTTL, now.Add(3*time.Minute)); !errors.Is(err, ErrPromoUsedUp) {
		t.Fatalf("exhausted claim err=%v, want ErrPromoUsedUp", err)
	}

	// Tron claim respects blockTimestampMs > tron_created_at_ms AND campaign grace window.
	tronAddr, err := store.GetOrCreateTronDepositAddress(ctx, "acct_tron_p", func(uint32) (string, string, error) {
		return "TUEZSdKsoDHQMeZwihtdoBiN46zxhGWYdH", "41c8398e3900b695932631b319c30a0a629880f27c", nil
	}, now)
	if err != nil {
		t.Fatalf("GetOrCreateTronDepositAddress: %v", err)
	}
	tAnchor := now.Add(10 * time.Minute).UnixMilli()
	if _, err := store.CreateCryptoPromoClaim(ctx, "acct_tron_p", "ALT10", PromoRailTronTRC20, 0, tAnchor, DefaultCryptoPromoClaimTTL, now.Add(10*time.Minute)); err != nil {
		t.Fatalf("tron claim: %v", err)
	}
	// Retroactive Tron tx (timestamp == anchor) gets 0 bonus.
	bonus, err = store.CreditTronDeposit(ctx, "acct_tron_p", "TSender1", tronAddr.TronAddress, strings.Repeat("a", 64), 10_000_000, 68_000_001, tAnchor, now.Add(11*time.Minute))
	if err != nil || bonus != 0 {
		t.Fatalf("retroactive tron bonus=%d err=%v, want 0", bonus, err)
	}
	// Post-anchor Tron tx inside grace window (code expires at +2h, grace +15m) gets 10% = 1_000_000.
	bonus, err = store.CreditTronDeposit(ctx, "acct_tron_p", "TSender1", tronAddr.TronAddress, strings.Repeat("b", 64), 10_000_000, 68_000_010, now.Add(2*time.Hour+5*time.Minute).UnixMilli(), now.Add(2*time.Hour+5*time.Minute))
	if err != nil || bonus != 1_000_000 {
		t.Fatalf("qualifying tron bonus=%d err=%v, want 1000000", bonus, err)
	}
}

func TestPromoPayg_D5NonStackingAndVanityPartnerAndExcludedRails(t *testing.T) {
	_, store := newRequestAndBillingStores(t)
	store.SetAffiliateConfig(config.AffiliateConfig{
		Enabled:              true,
		FirstDepositBonusBps: 1000, // 10%
		FirstDepositBonusCap: 10_000_000,
	})
	ctx := context.Background()
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)

	// Setup partner for vanity attribution & self-redeem check.
	if _, err := store.CreatePartner(ctx, Partner{
		Code:                "partner1",
		AccountID:           "acct_partner1",
		UnlimitedShareBps:   2000,
		AttributionTermDays: 365,
		Enabled:             true,
	}, now); err != nil {
		t.Fatalf("CreatePartner: %v", err)
	}
	if _, err := store.db.ExecContext(ctx, `INSERT INTO account_wallet_links (account_id, chain, wallet_address, wallet_key, updated_at_utc) VALUES ('acct_partner1', 'evm', '0xdddddddddddddddddddddddddddddddddddddddd', '0xdddddddddddddddddddddddddddddddddddddddd', ?)`, now.Format(time.RFC3339)); err != nil {
		t.Fatalf("seed partner wallet: %v", err)
	}
	// Referrer code for D5 comparisons.
	dash, err := store.GetAffiliateDashboard(ctx, "acct_ref", 101, 20, now)
	if err != nil {
		t.Fatalf("GetAffiliateDashboard: %v", err)
	}

	// Big promo (20%) beats referral (10%).
	if _, err := store.CreatePromoCode(ctx, CreatePromoCodeInput{
		Code:              "BIG20",
		Kind:              PromoKindBonusPercent,
		AppliesTo:         PromoAppliesToPaygTopUp,
		BonusBps:          2000,
		MinDepositCredits: 5_000_000,
		MaxBonusCredits:   10_000_000,
		PartnerCode:       "partner1",
	}, now); err != nil {
		t.Fatalf("CreatePromoCode BIG20: %v", err)
	}
	// Small promo (5%) loses to referral (10%).
	if _, err := store.CreatePromoCode(ctx, CreatePromoCodeInput{
		Code:              "SMALL5",
		Kind:              PromoKindBonusPercent,
		AppliesTo:         PromoAppliesToPaygTopUp,
		BonusBps:          500,
		MinDepositCredits: 5_000_000,
		MaxBonusCredits:   10_000_000,
	}, now); err != nil {
		t.Fatalf("CreatePromoCode SMALL5: %v", err)
	}

	// Case A: promo (20%) >= ref (10%) -> awards promo (4M), marks ref bonus consumed, no stacking.
	if _, created, err := store.AttributeReferral(ctx, "acct_d5_a", 201, dash.Code, now.Add(-time.Hour), "link", now); err != nil || !created {
		t.Fatalf("AttributeReferral A: created=%v err=%v", created, err)
	}
	addrA, err := store.GetOrCreateBaseDepositAddress(ctx, "acct_d5_a", func(uint32) (string, string, error) {
		return "0x4444444444444444444444444444444444444444", "0x4444444444444444444444444444444444444444", nil
	}, 100, now)
	if err != nil {
		t.Fatalf("addrA: %v", err)
	}
	if _, err := store.CreateCryptoPromoClaim(ctx, "acct_d5_a", "BIG20", PromoRailBaseUSDC, 100, 0, DefaultCryptoPromoClaimTTL, now); err != nil {
		t.Fatalf("claim A: %v", err)
	}
	bonusA, err := store.CreditBaseHDDeposit(ctx, "acct_d5_a", "0xeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee", addrA.DepositAddressLow, "0x"+strings.Repeat("4", 64), 20_000_000, 110, now.Add(time.Minute))
	if err != nil || bonusA != 4_000_000 {
		t.Fatalf("Case A bonus=%d err=%v, want 4000000", bonusA, err)
	}
	var refGranted int
	if err := store.db.QueryRowContext(ctx, `SELECT first_deposit_bonus_granted FROM affiliate_attributions WHERE referred_account_id = 'acct_d5_a'`).Scan(&refGranted); err != nil || refGranted != 1 {
		t.Fatalf("Case A first_deposit_bonus_granted=%d err=%v, want 1", refGranted, err)
	}
	// Existing affiliate attribution must NOT be overwritten by vanity partner_code.
	var partCount int
	if err := store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM partner_attributions WHERE account_id = 'acct_d5_a'`).Scan(&partCount); err != nil || partCount != 0 {
		t.Fatalf("Case A partner_attributions count=%d, want 0", partCount)
	}

	// Case B: ref (10%) > promo (5%) -> awards ref (2M), marks claim superseded_by_referral, cap untouched.
	if _, created, err := store.AttributeReferral(ctx, "acct_d5_b", 202, dash.Code, now.Add(-time.Hour), "link", now); err != nil || !created {
		t.Fatalf("AttributeReferral B: created=%v err=%v", created, err)
	}
	addrB, err := store.GetOrCreateBaseDepositAddress(ctx, "acct_d5_b", func(uint32) (string, string, error) {
		return "0x5555555555555555555555555555555555555555", "0x5555555555555555555555555555555555555555", nil
	}, 100, now)
	if err != nil {
		t.Fatalf("addrB: %v", err)
	}
	claimB, err := store.CreateCryptoPromoClaim(ctx, "acct_d5_b", "SMALL5", PromoRailBaseUSDC, 100, 0, DefaultCryptoPromoClaimTTL, now)
	if err != nil {
		t.Fatalf("claim B: %v", err)
	}
	bonusB, err := store.CreditBaseHDDeposit(ctx, "acct_d5_b", "0xffffffffffffffffffffffffffffffffffffffff", addrB.DepositAddressLow, "0x"+strings.Repeat("5", 64), 20_000_000, 110, now.Add(time.Minute))
	if err != nil || bonusB != 2_000_000 {
		t.Fatalf("Case B bonus=%d err=%v, want 2000000", bonusB, err)
	}
	var stB string
	if err := store.db.QueryRowContext(ctx, `SELECT status FROM promo_crypto_claims WHERE claim_id = ?`, claimB.ClaimID).Scan(&stB); err != nil || stB != "superseded_by_referral" {
		t.Fatalf("Case B status=%q err=%v, want superseded_by_referral", stB, err)
	}
	var redemCnt int
	if err := store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM promo_redemptions WHERE promo_code = 'SMALL5'`).Scan(&redemCnt); err != nil || redemCnt != 0 {
		t.Fatalf("Case B promo_redemptions count=%d, want 0", redemCnt)
	}

	// Case C: Organic buyer with BIG20 gets vanity partner_attributions (source='checkout');
	// partner's own wallet payer is blocked from earning promo bonus.
	addrC, err := store.GetOrCreateBaseDepositAddress(ctx, "acct_org", func(uint32) (string, string, error) {
		return "0x6666666666666666666666666666666666666666", "0x6666666666666666666666666666666666666666", nil
	}, 100, now)
	if err != nil {
		t.Fatalf("addrC: %v", err)
	}
	if _, err := store.CreateCryptoPromoClaim(ctx, "acct_org", "BIG20", PromoRailBaseUSDC, 100, 0, DefaultCryptoPromoClaimTTL, now); err != nil {
		t.Fatalf("claim C: %v", err)
	}
	// Partner's verified wallet sending deposit -> 0 bonus (self-redeem guard).
	bonusSelf, err := store.CreditBaseHDDeposit(ctx, "acct_org", "0xdddddddddddddddddddddddddddddddddddddddd", addrC.DepositAddressLow, "0x"+strings.Repeat("6", 64), 10_000_000, 110, now.Add(time.Minute))
	if err != nil || bonusSelf != 0 {
		t.Fatalf("partner wallet self-redeem bonus=%d err=%v, want 0", bonusSelf, err)
	}
	// Clean organic account gets bonus + vanity partner attribution.
	addrD, err := store.GetOrCreateBaseDepositAddress(ctx, "acct_org2", func(uint32) (string, string, error) {
		return "0x7777777777777777777777777777777777777777", "0x7777777777777777777777777777777777777777", nil
	}, 100, now)
	if err != nil {
		t.Fatalf("addrD: %v", err)
	}
	if _, err := store.CreateCryptoPromoClaim(ctx, "acct_org2", "BIG20", PromoRailBaseUSDC, 100, 0, DefaultCryptoPromoClaimTTL, now); err != nil {
		t.Fatalf("claim D: %v", err)
	}
	bonusD, err := store.CreditBaseHDDeposit(ctx, "acct_org2", "0x1212121212121212121212121212121212121212", addrD.DepositAddressLow, "0x"+strings.Repeat("7", 64), 10_000_000, 110, now.Add(time.Minute))
	if err != nil || bonusD != 2_000_000 {
		t.Fatalf("organic vanity bonus=%d err=%v, want 2000000", bonusD, err)
	}
	var pCode, pSrc string
	if err := store.db.QueryRowContext(ctx, `SELECT partner_code, source FROM partner_attributions WHERE account_id = 'acct_org2'`).Scan(&pCode, &pSrc); err != nil || pCode != "partner1" || pSrc != "checkout" {
		t.Fatalf("vanity partner_attributions=(%q,%q) err=%v, want (partner1,checkout)", pCode, pSrc, err)
	}

	// Case D: x402 and legacy direct deposits ignore promo_crypto_claims.
	if _, err := store.CreateCryptoPromoClaim(ctx, "acct_excl", "BIG20", PromoRailBaseUSDC, 100, 0, DefaultCryptoPromoClaimTTL, now); err != nil {
		t.Fatalf("claim excl: %v", err)
	}
	if _, err := store.BeginPrepaidPayment(ctx, PrepaidPayment{
		Payer:         "0x9999999999999999999999999999999999999999",
		Nonce:         "0x" + strings.Repeat("9", 64),
		AccountID:     "acct_excl",
		PayTo:         "0x8888888888888888888888888888888888888888",
		AmountCredits: 10_000_000,
		FromBlock:     100,
		ValidBefore:   now.Add(time.Hour).Unix(),
	}, now); err != nil {
		t.Fatalf("BeginPrepaidPayment: %v", err)
	}
	if err := store.CreditPrepaidPayment(ctx, "0x9999999999999999999999999999999999999999", "0x"+strings.Repeat("9", 64), "0x"+strings.Repeat("8", 64), now.Add(time.Minute)); err != nil {
		t.Fatalf("CreditPrepaidPayment: %v", err)
	}
	balExcl, err := store.PrepaidBalanceFor(ctx, "acct_excl")
	if err != nil || balExcl.PromoGranted != 0 {
		t.Fatalf("x402 must ignore crypto promo claim: bal=%+v err=%v", balExcl, err)
	}
	if bonusDir, err := store.CreditDirectDeposit(ctx, "acct_excl", "", "0x9999999999999999999999999999999999999999", "0x8888888888888888888888888888888888888888", "0x"+strings.Repeat("c", 64), 10_000_000, 120, now.Add(2*time.Minute)); err != nil || bonusDir != 0 {
		t.Fatalf("legacy direct deposit must ignore crypto promo claim: bonus=%d err=%v", bonusDir, err)
	}
}

func TestPromoPayg_Round2Hardening(t *testing.T) {
	_, store := newRequestAndBillingStores(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)

	// 1. Cross-chain EVM <-> Tron partner self-redeem block:
	// TUEZSdKsoDHQMeZwihtdoBiN46zxhGWYdH shares 20-byte body c8398e3900b695932631b319c30a0a629880f27c.
	const tronPartnerAddr = "TUEZSdKsoDHQMeZwihtdoBiN46zxhGWYdH"
	hex20, ok := decodeTronBase58Hex20(tronPartnerAddr)
	if !ok {
		t.Fatalf("decodeTronBase58Hex20(%s) failed", tronPartnerAddr)
	}
	evmPartnerAddr := "0x" + hex20
	if _, err := store.CreatePartner(ctx, Partner{
		Code:                "p_xchain",
		AccountID:           "acct_p_xchain",
		UnlimitedShareBps:   2000,
		AttributionTermDays: 365,
		Enabled:             true,
	}, now); err != nil {
		t.Fatalf("CreatePartner: %v", err)
	}
	if _, err := store.db.ExecContext(ctx, `INSERT INTO account_wallet_links (account_id, chain, wallet_address, wallet_key, updated_at_utc) VALUES ('acct_p_xchain', 'evm', ?, ?, ?)`, evmPartnerAddr, evmPartnerAddr, now.Format(time.RFC3339)); err != nil {
		t.Fatalf("seed evm wallet: %v", err)
	}
	if _, err := store.CreatePromoCode(ctx, CreatePromoCodeInput{
		Code:              "FIXED5",
		Kind:              PromoKindBonusFixed,
		AppliesTo:         PromoAppliesToPaygTopUp,
		BonusCredits:      5_000_000,
		MinDepositCredits: 10_000_000,
		ExpiresAtUTC:      now.Add(1 * time.Hour).Format(time.RFC3339),
		PartnerCode:       "p_xchain",
	}, now); err != nil {
		t.Fatalf("CreatePromoCode FIXED5: %v", err)
	}
	tAddr, err := store.GetOrCreateTronDepositAddress(ctx, "acct_xc_buyer", func(uint32) (string, string, error) {
		return "TLa2f6VPqDgRE67v1736s7bJ8Ray5wYjU7", "4174472e7d35395a6b5add427eecbb7f4b62ad2b0f", nil
	}, now)
	if err != nil {
		t.Fatalf("tron addr: %v", err)
	}
	if _, err := store.CreateCryptoPromoClaim(ctx, "acct_xc_buyer", "FIXED5", PromoRailTronTRC20, 0, now.UnixMilli(), DefaultCryptoPromoClaimTTL, now); err != nil {
		t.Fatalf("claim xc: %v", err)
	}
	// Funding on Tron from the partner's matching EVM key must be blocked (0 bonus).
	bonus, err := store.CreditTronDeposit(ctx, "acct_xc_buyer", tronPartnerAddr, tAddr.TronAddress, strings.Repeat("d", 64), 10_000_000, 68_000_010, now.Add(time.Minute).UnixMilli(), now.Add(time.Minute))
	if err != nil || bonus != 0 {
		t.Fatalf("cross-chain partner self-redeem bonus=%d err=%v, want 0", bonus, err)
	}

	// 2. Tron omnibus hot wallet (`tx:tron_trc20:%`) is excluded from accountVerifiedWalletsTx.
	if _, err := store.db.ExecContext(ctx, `INSERT INTO prepaid_payments (payer, nonce, account_id, pay_to, amount_credits, from_block, valid_before, status, tx_hash, created_at_utc, checked_at_utc, closed_at_utc) VALUES ('tomnibuswallet12345678901234567890', 'tx:tron_trc20:deadbeef', 'acct_p_xchain', 'TDest', 10000000, 1, 9999999999, 'credited', 'tron_trc20:deadbeef', '2026-12-20T12:00:00Z', '2026-12-20T12:00:00Z', '2026-12-20T12:00:00Z')`); err != nil {
		t.Fatalf("seed tron omnibus: %v", err)
	}
	wallets, err := accountVerifiedWalletsTx(ctx, store.db, "acct_p_xchain")
	if err != nil {
		t.Fatalf("accountVerifiedWalletsTx: %v", err)
	}
	if wallets["tomnibuswallet12345678901234567890"] {
		t.Fatalf("expected tx:tron_trc20: omnibus wallet to be excluded from verified wallets")
	}

	// 3. Pending unlimited_subscriptions.referral_code prevents vanity partner hijack.
	if _, err := store.db.ExecContext(ctx, `INSERT INTO unlimited_subscriptions (stripe_subscription_id, account_id, stripe_customer_id, mode, agents, referral_code, status, created_at_utc, updated_at_utc) VALUES ('sub_pending_1', 'acct_sub_ref', 'cus_1', 'monthly', 1, 'partner_a', 'incomplete', '2026-12-20T12:00:00Z', '2026-12-20T12:00:00Z')`); err != nil {
		t.Fatalf("seed pending sub: %v", err)
	}
	bAddr, err := store.GetOrCreateBaseDepositAddress(ctx, "acct_sub_ref", func(uint32) (string, string, error) {
		return "0x8888888888888888888888888888888888888889", "0x8888888888888888888888888888888888888889", nil
	}, 100, now)
	if err != nil {
		t.Fatalf("base addr sub_ref: %v", err)
	}
	if _, err := store.CreateCryptoPromoClaim(ctx, "acct_sub_ref", "FIXED5", PromoRailBaseUSDC, 100, 0, DefaultCryptoPromoClaimTTL, now); err != nil {
		t.Fatalf("claim sub_ref: %v", err)
	}
	bonus, err = store.CreditBaseHDDeposit(ctx, "acct_sub_ref", "0x3333333333333333333333333333333333333339", bAddr.DepositAddressLow, "0x"+strings.Repeat("e", 64), 10_000_000, 110, now.Add(time.Minute))
	if err != nil || bonus != 5_000_000 {
		t.Fatalf("sub_ref FIXED5 bonus=%d err=%v, want 5000000", bonus, err)
	}
	var hijacked int
	if err := store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM partner_attributions WHERE account_id = 'acct_sub_ref'`).Scan(&hijacked); err != nil || hijacked != 0 {
		t.Fatalf("vanity partner hijacked pending unlimited subscription referral: count=%d err=%v", hijacked, err)
	}

	// 4. Corrupt promo_crypto_claims.expires_at_utc fails closed immediately as expired.
	bAddr2, err := store.GetOrCreateBaseDepositAddress(ctx, "acct_bad_exp", func(uint32) (string, string, error) {
		return "0x7777777777777777777777777777777777777779", "0x7777777777777777777777777777777777777779", nil
	}, 100, now)
	if err != nil {
		t.Fatalf("base addr bad_exp: %v", err)
	}
	badClaim, err := store.CreateCryptoPromoClaim(ctx, "acct_bad_exp", "FIXED5", PromoRailBaseUSDC, 100, 0, DefaultCryptoPromoClaimTTL, now)
	if err != nil {
		t.Fatalf("claim bad_exp: %v", err)
	}
	if _, err := store.db.ExecContext(ctx, `UPDATE promo_crypto_claims SET expires_at_utc = 'not-a-timestamp' WHERE claim_id = ?`, badClaim.ClaimID); err != nil {
		t.Fatalf("corrupt expires_at_utc: %v", err)
	}
	bonus, err = store.CreditBaseHDDeposit(ctx, "acct_bad_exp", "0x2222222222222222222222222222222222222229", bAddr2.DepositAddressLow, "0x"+strings.Repeat("f", 64), 10_000_000, 110, now.Add(time.Minute))
	if err != nil || bonus != 0 {
		t.Fatalf("corrupt expires_at_utc bonus=%d err=%v, want 0", bonus, err)
	}
	var stBad string
	if err := store.db.QueryRowContext(ctx, `SELECT status FROM promo_crypto_claims WHERE claim_id = ?`, badClaim.ClaimID).Scan(&stBad); err != nil || stBad != "expired" {
		t.Fatalf("corrupt claim status=%q err=%v, want expired", stBad, err)
	}

	// 5. Tron tx mined inside campaign grace window (+5m past 1h expiry) settles even if reconciled late (+2h).
	tAddr2, err := store.GetOrCreateTronDepositAddress(ctx, "acct_tron_late", func(uint32) (string, string, error) {
		return "TNPeeaaFB7K9cmo4uQpcU32zGK8G1NYqeL", "418840e6c55b9ada326d211d818c34a994aeced808", nil
	}, now)
	if err != nil {
		t.Fatalf("tron addr late: %v", err)
	}
	if _, err := store.CreateCryptoPromoClaim(ctx, "acct_tron_late", "FIXED5", PromoRailTronTRC20, 0, now.UnixMilli(), DefaultCryptoPromoClaimTTL, now); err != nil {
		t.Fatalf("claim tron_late: %v", err)
	}
	bonus, err = store.CreditTronDeposit(ctx, "acct_tron_late", "TOtherSender1111111111111111111111", tAddr2.TronAddress, strings.Repeat("9", 64), 10_000_000, 68_000_099, now.Add(65*time.Minute).UnixMilli(), now.Add(2*time.Hour))
	if err != nil || bonus != 5_000_000 {
		t.Fatalf("tron mined-in-grace late-reconciled bonus=%d err=%v, want 5000000", bonus, err)
	}
}
