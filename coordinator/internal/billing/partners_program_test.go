package billing

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/config"
)

func TestPartnerProgramReadViewsAndPrivacy(t *testing.T) {
	s, ctx, now := pSetup(t)
	s.SetAffiliateConfig(config.DefaultAffiliateConfig())
	pCreate(t, s, "botco", "pa", 2000, 365, now)

	// Non-enrolled account returns ErrPartnerNotFound.
	if _, err := s.GetPartnerByAccountID(ctx, "nobody"); !errors.Is(err, ErrPartnerNotFound) {
		t.Fatalf("expected ErrPartnerNotFound, got %v", err)
	}

	// Seed click, attribution, Unlimited invoice, plan event, and crypto PAYG ledger row.
	_, err := s.RecordAffiliateClick(ctx, "botco", now)
	ok(t, err)
	pSubRef(t, s, "u_secret_acct", "s1", "botco", now)
	uMint(t, s, uInv("in_secret_inv", "s1", "u_secret_acct", "p1", now), uMn(now, 1))
	pRec(t, s, uMn(now, 2))
	if _, err := s.db.ExecContext(ctx, `
INSERT INTO plan_events (account_id, event_type, tier, price_credits, committed_credits, created_at_utc)
VALUES ('u_secret_acct', 'subscribe', 'starter', 9000000, 9000000, ?)`, now.Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, `
INSERT INTO affiliate_ledger (referrer_account_id, referred_account_id, source_type, source_ref_id, model, paid_spend_credits, net_margin_credits, rate_bps, commission_credits, settled_credits, tier_at_accrual, status, accrued_at_utc, mature_at_utc)
VALUES ('pa', 'u_secret_acct', 'routed', 'routed:1:req1', 'm', 10000000, 2000000, 500, 500000, 0, 'starter', 'pending', ?, ?)`,
		now.Format(time.RFC3339Nano), now.Add(7*24*time.Hour).Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}

	me, err := s.PartnerProgramMeFor(ctx, "pa", 120)
	ok(t, err)
	if me.Code != "botco" || me.UnlimitedShareBps != 2000 || !strings.Contains(me.Links.Unlimited, "?ref=botco") {
		t.Fatalf("unexpected me: %+v", me)
	}

	// Upgrade starter -> pro: should count once under latest tier "pro", not both.
	if _, err := s.db.ExecContext(ctx, `
INSERT INTO plan_events (account_id, event_type, tier, price_credits, committed_credits, created_at_utc)
VALUES ('u_secret_acct', 'upgrade', 'pro', 49000000, 49000000, ?)`, uMn(now, 5).Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}

	sum, err := s.PartnerProgramSummaryFor(ctx, "pa", 120, now)
	ok(t, err)
	if sum.Funnel.Clicks != 1 || sum.Funnel.Attributed != 1 || sum.Funnel.UnlimitedPaid != 1 ||
		sum.Funnel.PlanBuyersByTier["starter"] != 0 || sum.Funnel.PlanBuyersByTier["pro"] != 1 ||
		sum.PAYGCrypto.Buyers != 1 || sum.PAYGCrypto.CommissionCredits != 500000 {
		t.Fatalf("unexpected summary: %+v", sum)
	}

	stmts, err := s.PartnerProgramStatementsFor(ctx, "pa", 120, "2026-12", now)
	ok(t, err)
	if len(stmts.Months) != 1 || stmts.Months[0].ShareCents != 580 || stmts.OpenCents != 580 {
		t.Fatalf("unexpected statements: %+v", stmts)
	}

	ts, err := s.PartnerProgramTimeseriesFor(ctx, "pa", "week", 30, now)
	ok(t, err)
	if len(ts.Buckets) != 1 || ts.Buckets[0].Clicks != 1 || ts.Buckets[0].UnlimitedShareCents != 580 || ts.Buckets[0].PAYGCryptoCommissionCredits != 500000 {
		t.Fatalf("unexpected timeseries: %+v", ts)
	}

	// Late self-referral is excluded from BOTH summary PAYGCrypto and timeseries.
	ok(t, s.SyncAccountGitHub(ctx, "pa", 9090, uMn(now, 6)))
	ok(t, s.SyncAccountGitHub(ctx, "u_secret_acct", 9090, uMn(now, 6)))
	sumSR, err := s.PartnerProgramSummaryFor(ctx, "pa", 120, uMn(now, 7))
	ok(t, err)
	if sumSR.PAYGCrypto.Buyers != 0 || sumSR.PAYGCrypto.CommissionCredits != 0 || sumSR.Funnel.PAYGBuyers != 0 {
		t.Fatalf("expected late self-referral excluded from PAYGCrypto summary, got %+v", sumSR.PAYGCrypto)
	}

	// Validation errors.
	if _, err := s.PartnerProgramStatementsFor(ctx, "pa", 120, "bad", now); !errors.Is(err, ErrPartnerInvalid) {
		t.Fatalf("expected invalid month, got %v", err)
	}
	if _, err := s.PartnerProgramTimeseriesFor(ctx, "pa", "year", 30, now); !errors.Is(err, ErrPartnerInvalid) {
		t.Fatalf("expected invalid granularity, got %v", err)
	}
	if _, err := s.PartnerProgramTimeseriesFor(ctx, "pa", "day", 400, now); !errors.Is(err, ErrPartnerInvalid) {
		t.Fatalf("expected invalid days, got %v", err)
	}

	// Privacy: zero end-user account IDs or Stripe invoice IDs may appear anywhere in JSON.
	for name, v := range map[string]any{"me": me, "summary": sum, "statements": stmts, "timeseries": ts} {
		b, err := json.Marshal(v)
		ok(t, err)
		body := string(b)
		if strings.Contains(body, "u_secret_acct") || strings.Contains(body, "in_secret_inv") || strings.Contains(body, `"lines"`) {
			t.Fatalf("privacy leak in %s: %s", name, body)
		}
	}
}

func TestLoadPartnerSelfRefSetMatchesCheckSelfReferral(t *testing.T) {
	s, ctx, now := pSetup(t)
	ts := now.Format(time.RFC3339Nano)
	pCreate(t, s, "botco", "pa", 2000, 365, now)

	// Partner owns GitHub 4242, verified wallet 0xaaaa, provider payout wallet 0xbbbb,
	// and a Base HD deposit from shared exchange omnibus hot wallet 0xeeee.
	ok(t, s.SyncAccountGitHub(ctx, "pa", 4242, now))
	if _, err := s.db.ExecContext(ctx, `
INSERT INTO account_wallet_links (account_id, chain, wallet_address, wallet_key, updated_at_utc)
VALUES ('pa', 'evm', '0xaaaa', '0xaaaa', ?)`, ts); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, `
CREATE TABLE IF NOT EXISTS provider_ownership (provider_id TEXT PRIMARY KEY, github_user_id INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS provider_payout_addresses (provider_id TEXT NOT NULL, chain TEXT NOT NULL, address TEXT NOT NULL, UNIQUE(provider_id, chain));
INSERT INTO provider_ownership (provider_id, github_user_id) VALUES ('prov_pa', 4242);
INSERT INTO provider_payout_addresses (provider_id, chain, address) VALUES ('prov_pa', 'base', '0xbbbb');`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, `
INSERT INTO prepaid_payments (payer, nonce, account_id, pay_to, amount_credits, from_block, valid_before, status, tx_hash, created_at_utc, checked_at_utc, closed_at_utc)
VALUES ('0xeeee', 'tx:base_hd:0x1', 'pa', '0xpay1', 1000000, 1, ?, 'credited', '0xhd1', ?, ?, ?)`,
		now.Unix()+3600, ts, ts, ts); err != nil {
		t.Fatal(err)
	}

	// Buyer 1: clean buyer.
	// Buyer 2: shared GitHub ID.
	ok(t, s.SyncAccountGitHub(ctx, "b_gh", 4242, now))
	// Buyer 3: shared verified wallet.
	if _, err := s.db.ExecContext(ctx, `
INSERT INTO account_wallet_links (account_id, chain, wallet_address, wallet_key, updated_at_utc)
VALUES ('b_wallet', 'evm', '0xaaaa', '0xaaaa', ?)`, ts); err != nil {
		t.Fatal(err)
	}
	// Buyer 4: Base HD deposit ONLY from shared exchange omnibus hot wallet 0xeeee (must NOT flag).
	if _, err := s.db.ExecContext(ctx, `
INSERT INTO prepaid_payments (payer, nonce, account_id, pay_to, amount_credits, from_block, valid_before, status, tx_hash, created_at_utc, checked_at_utc, closed_at_utc)
VALUES ('0xeeee', 'tx:base_hd:0x2', 'b_hd_only', '0xpay2', 1000000, 1, ?, 'credited', '0xhd2', ?, ?, ?)`,
		now.Unix()+3600, ts, ts, ts); err != nil {
		t.Fatal(err)
	}
	// Buyer 5: Base HD deposit from partner's verified wallet 0xaaaa (MUST flag).
	if _, err := s.db.ExecContext(ctx, `
INSERT INTO prepaid_payments (payer, nonce, account_id, pay_to, amount_credits, from_block, valid_before, status, tx_hash, created_at_utc, checked_at_utc, closed_at_utc)
VALUES ('0xaaaa', 'tx:base_hd:0x3', 'b_hd_verified', '0xpay3', 1000000, 1, ?, 'credited', '0xhd3', ?, ?, ?)`,
		now.Unix()+3600, ts, ts, ts); err != nil {
		t.Fatal(err)
	}
	// Buyer 6: shared provider payout wallet 0xbbbb (MUST flag).
	if _, err := s.db.ExecContext(ctx, `
INSERT INTO account_wallet_links (account_id, chain, wallet_address, wallet_key, updated_at_utc)
VALUES ('b_prov', 'evm', '0xbbbb', '0xbbbb', ?)`, ts); err != nil {
		t.Fatal(err)
	}
	// Buyer 7: shared Google OAuth ID (MUST flag).
	ok(t, s.SyncAccountGoogle(ctx, "pa", "google-par-1", now))
	ok(t, s.SyncAccountGoogle(ctx, "b_google", "google-par-1", now))
	// Buyer 8: shared paid Unlimited card fingerprint (MUST flag).
	paPaid := uInv("in_pa_fp", "sub_pa_fp", "pa", "pi_pa_fp", now)
	paPaid.CardFingerprint = "fp_par_paid"
	uMint(t, s, paPaid, now)
	bPaid := uInv("in_b_fp", "sub_b_fp", "b_card_paid", "pi_b_fp", now)
	bPaid.CardFingerprint = "fp_par_paid"
	uMint(t, s, bPaid, now)
	// Buyer 9: partner used card on $1 trial; buyer skipped trial and paid full price with same card (MUST flag).
	if _, err := s.db.ExecContext(ctx, `
INSERT INTO unlimited_trial_fingerprints (account_id, stripe_customer_id, card_fingerprint, created_at_utc)
VALUES ('pa', 'cus_pa_t', 'fp_par_trial', ?)`, ts); err != nil {
		t.Fatal(err)
	}
	bTrialCard := uInv("in_bt_fp", "sub_bt_fp", "b_card_trial", "pi_bt_fp", now)
	bTrialCard.CardFingerprint = "fp_par_trial"
	uMint(t, s, bTrialCard, now)

	buyers := []string{"b_clean", "b_gh", "b_wallet", "b_hd_only", "b_hd_verified", "b_prov", "b_google", "b_card_paid", "b_card_trial"}
	for _, b := range buyers {
		if b == "b_card_paid" || b == "b_card_trial" {
			continue
		}
		pSubRef(t, s, b, "sub_"+b, "botco", now)
	}
	pRec(t, s, uMn(now, 1))
	// Also attribute via affiliate_attributions so loadPartnerSelfRefSetTx scans every buyer.
	for _, b := range buyers {
		if _, err := s.db.ExecContext(ctx, `
INSERT OR IGNORE INTO affiliate_attributions (referred_account_id, referrer_account_id, referral_code, source, attributed_at_utc, expires_at_utc, blocked_reason)
VALUES (?, 'pa', 'botco', 'link', ?, ?, '')`, b, ts, now.Add(30*24*time.Hour).Format(time.RFC3339Nano)); err != nil {
			t.Fatal(err)
		}
	}

	batchSet, err := loadPartnerSelfRefSetTx(ctx, s.db, "pa")
	ok(t, err)
	for _, b := range buyers {
		reason, err := checkSelfReferralTx(ctx, s.db, "pa", b)
		ok(t, err)
		wantFlagged := reason != ""
		if batchSet[b] != wantFlagged {
			t.Fatalf("parity mismatch for %s: batch=%v single=%v (reason=%q)", b, batchSet[b], wantFlagged, reason)
		}
	}
	if batchSet["b_clean"] || batchSet["b_hd_only"] {
		t.Fatalf("clean and Base-HD-omnibus buyers must not be flagged: %+v", batchSet)
	}
	for _, flagged := range []string{"b_gh", "b_wallet", "b_hd_verified", "b_prov", "b_google", "b_card_paid", "b_card_trial"} {
		if !batchSet[flagged] {
			t.Fatalf("expected %s flagged in batchSet: %+v", flagged, batchSet)
		}
	}

	// Sub-case: Stripe-only partner with ZERO crypto wallets must still catch
	// shared Google OAuth ID and shared paid Unlimited card fingerprint (no
	// wallet short-circuit).
	pCreate(t, s, "cardco", "pa_card_only", 2000, 365, now)
	ok(t, s.SyncAccountGoogle(ctx, "pa_card_only", "gg-card-only", now))
	ok(t, s.SyncAccountGoogle(ctx, "b_co_gg", "gg-card-only", now))
	pInv := uInv("in_co_pa", "sub_co_pa", "pa_card_only", "pi_co_pa", now)
	pInv.CardFingerprint = "fp_co_shared"
	uMint(t, s, pInv, now)
	bInv := uInv("in_co_b", "sub_co_b", "b_co_fp", "pi_co_b", now)
	bInv.CardFingerprint = "fp_co_shared"
	uMint(t, s, bInv, now)
	coBatch, err := loadPartnerSelfRefSetTx(ctx, s.db, "pa_card_only")
	ok(t, err)
	for _, b := range []string{"b_co_gg", "b_co_fp", "b_clean"} {
		reason, err := checkSelfReferralTx(ctx, s.db, "pa_card_only", b)
		ok(t, err)
		if coBatch[b] != (reason != "") {
			t.Fatalf("card-only parity mismatch for %s: batch=%v single=%v (%q)", b, coBatch[b], reason != "", reason)
		}
	}
	if !coBatch["b_co_gg"] || !coBatch["b_co_fp"] || coBatch["b_clean"] {
		t.Fatalf("card-only partner self-ref set unexpected: %+v", coBatch)
	}
}
