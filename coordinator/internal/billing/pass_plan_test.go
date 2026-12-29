package billing

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/config"
)

func openPassTestStore(t *testing.T) (*Store, config.PassPlanConfig) {
	t.Helper()
	store := openTestBillingStore(t)
	cfg := config.DefaultPassPlanConfig()
	cfg.SalesEnabled = true
	cfg.WaitlistEnabled = true
	cfg.RevocationEnabled = true
	store.SetPassPlanConfig(cfg)
	return store, cfg
}

func TestPassExplainQueryPlans(t *testing.T) {
	store, _ := openPassTestStore(t)
	ctx := context.Background()

	checks := []struct {
		name  string
		query string
		want  string
		forb  string
	}{
		{
			name:  "pass_usage_hourly range sum",
			query: `EXPLAIN QUERY PLAN SELECT COALESCE(SUM(fair_use_units), 0) FROM pass_usage_hourly WHERE account_id = 'acct_1' AND hour_bucket_ms >= 0 AND hour_bucket_ms <= 3600000`,
			want:  "sqlite_autoindex_pass_usage_hourly_1",
			forb:  "SCAN pass_usage_hourly",
		},
		{
			name:  "pass_subscriptions tier count",
			query: `EXPLAIN QUERY PLAN SELECT COUNT(*) FROM pass_subscriptions WHERE tier = 'pass' AND status IN ('active','past_due','unpaid') AND current_period_end_ms > 0`,
			want:  "idx_pass_subscriptions_tier_status",
			forb:  "SCAN pass_subscriptions",
		},
		{
			name:  "pass_card_fingerprints unlisted active radar",
			query: `EXPLAIN QUERY PLAN SELECT card_fingerprint FROM pass_card_fingerprints WHERE state = 'active' AND radar_active_listed = 0 ORDER BY updated_at_utc ASC LIMIT 50`,
			want:  "idx_pass_card_fp_active_radar",
			forb:  "SCAN pass_card_fingerprints",
		},
		{
			name:  "pass_card_fingerprints unlisted banned radar",
			query: `EXPLAIN QUERY PLAN SELECT card_fingerprint FROM pass_card_fingerprints WHERE state = 'banned' AND radar_banned_listed = 0 ORDER BY updated_at_utc ASC LIMIT 50`,
			want:  "idx_pass_card_fp_banned_radar",
			forb:  "SCAN pass_card_fingerprints",
		},
	}
	for _, tc := range checks {
		t.Run(tc.name, func(t *testing.T) {
			rows, err := store.db.QueryContext(ctx, tc.query)
			if err != nil {
				t.Fatalf("explain %s: %v", tc.name, err)
			}
			defer func() { _ = rows.Close() }()
			var details []string
			for rows.Next() {
				var id, parent, notused int
				var detail string
				if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
					t.Fatalf("scan explain: %v", err)
				}
				details = append(details, detail)
			}
			joined := strings.Join(details, " | ")
			if tc.forb != "" && strings.Contains(joined, tc.forb) {
				t.Fatalf("%s unexpectedly scanned table: %s", tc.name, joined)
			}
			if !strings.Contains(joined, tc.want) {
				t.Fatalf("%s plan = %q, want %q", tc.name, joined, tc.want)
			}
		})
	}
}

func TestPassLifecycleCapsAndAdmittedAtBucketing(t *testing.T) {
	store, cfg := openPassTestStore(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	end := now.Add(30 * 24 * time.Hour)

	granted, replay, err := store.CheckAndMintPassInvoice(ctx, PassInvoiceInput{
		InvoiceID:       "in_pass_1",
		SubscriptionID:  "sub_pass_1",
		AccountID:       "acct_p1",
		CustomerID:      "cus_p1",
		Tier:            PassTierStandard,
		PaymentIntentID: "pi_p1",
		AmountCents:     cfg.Tiers.Pass.PriceCents,
		PeriodStartMs:   now.UnixMilli(),
		PeriodEndMs:     end.UnixMilli(),
		Card:            PassCardTelemetry{Fingerprint: "fp_pass_1", Funding: "credit", Brand: "visa"},
	}, now)
	if err != nil || !granted || replay {
		t.Fatalf("mint pass failed: granted=%v replay=%v err=%v", granted, replay, err)
	}

	// Duplicate fingerprint on another account is blocked synchronously.
	_, _, err = store.CheckAndMintPassInvoice(ctx, PassInvoiceInput{
		InvoiceID:       "in_pass_2",
		SubscriptionID:  "sub_pass_2",
		AccountID:       "acct_p2",
		CustomerID:      "cus_p2",
		Tier:            PassTierStandard,
		PaymentIntentID: "pi_p2",
		AmountCents:     cfg.Tiers.Pass.PriceCents,
		PeriodStartMs:   now.UnixMilli(),
		PeriodEndMs:     end.UnixMilli(),
		Card:            PassCardTelemetry{Fingerprint: "fp_pass_1", Funding: "credit", Brand: "visa"},
	}, now)
	if !errors.Is(err, ErrPassCardInUse) {
		t.Fatalf("expected ErrPassCardInUse, got %v", err)
	}

	// Free-access resolves active Pass to entry_paid.
	tx, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	tier, entitled, err := resolveFreeAccessTierTx(ctx, tx, config.DefaultFreeAccessConfig().EffectiveTiers(), "acct_p1", 0, false, now)
	_ = tx.Rollback()
	if err != nil || !entitled || tier != config.FreeAccessTierEntryPaid {
		t.Fatalf("free access tier = %q entitled=%v err=%v, want %q", tier, entitled, err, config.FreeAccessTierEntryPaid)
	}
	// Routed hold admit/close integration tests (admittedAt bucketing, slot
	// ceiling, hard monthly stop, PAYG fallback) land with routed_billing.go in PR 2a-3.
	if _, err := store.SetPassPaygFallback(ctx, "acct_p1", true, now); err != nil {
		t.Fatalf("enable payg fallback: %v", err)
	}
	if st, err := store.GetPassStatus(ctx, "acct_p1", now); err != nil || !st.PaygFallback {
		t.Fatalf("expected payg_fallback=true, got %+v err=%v", st, err)
	}
}

func TestPassSubscriberCapAndRenewalExemption(t *testing.T) {
	store, cfg := openPassTestStore(t)
	cfg.Tiers.Pass.MaxActiveSubscribers = 1
	store.SetPassPlanConfig(cfg)
	ctx := context.Background()
	now := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	end := now.Add(30 * 24 * time.Hour)

	if _, _, err := store.CheckAndMintPassInvoice(ctx, PassInvoiceInput{
		InvoiceID: "in_cap_1", SubscriptionID: "sub_cap_1", AccountID: "acct_cap_1", CustomerID: "cus_1",
		Tier: PassTierStandard, PaymentIntentID: "pi_cap_1", AmountCents: cfg.Tiers.Pass.PriceCents,
		PeriodStartMs: now.UnixMilli(), PeriodEndMs: end.UnixMilli(),
		Card: PassCardTelemetry{Fingerprint: "fp_cap_1"},
	}, now); err != nil {
		t.Fatalf("first mint: %v", err)
	}
	// New subscriber rejected as sold out.
	if _, _, err := store.CheckAndMintPassInvoice(ctx, PassInvoiceInput{
		InvoiceID: "in_cap_2", SubscriptionID: "sub_cap_2", AccountID: "acct_cap_2", CustomerID: "cus_2",
		Tier: PassTierStandard, PaymentIntentID: "pi_cap_2", AmountCents: cfg.Tiers.Pass.PriceCents,
		PeriodStartMs: now.UnixMilli(), PeriodEndMs: end.UnixMilli(),
		Card: PassCardTelemetry{Fingerprint: "fp_cap_2"},
	}, now); !errors.Is(err, ErrPassSoldOut) {
		t.Fatalf("expected ErrPassSoldOut, got %v", err)
	}
	// Renewal of existing subscriber succeeds even when tier is full.
	renewStart := end
	renewEnd := end.Add(30 * 24 * time.Hour)
	if granted, _, err := store.CheckAndMintPassInvoice(ctx, PassInvoiceInput{
		InvoiceID: "in_cap_1_ren", SubscriptionID: "sub_cap_1", AccountID: "acct_cap_1", CustomerID: "cus_1",
		Tier: PassTierStandard, PaymentIntentID: "pi_cap_1_ren", AmountCents: cfg.Tiers.Pass.PriceCents,
		PeriodStartMs: renewStart.UnixMilli(), PeriodEndMs: renewEnd.UnixMilli(),
		Card: PassCardTelemetry{Fingerprint: "fp_cap_1"},
	}, renewStart); err != nil || !granted {
		t.Fatalf("renewal should bypass sold-out cap: granted=%v err=%v", granted, err)
	}
	// Invite code single-use check.
	hash := HashPassInviteCode("INVITE-ONE")
	if err := store.CreatePassInviteCode(ctx, hash, "op", 1, now.Add(24*time.Hour)); err != nil {
		t.Fatalf("create invite: %v", err)
	}
	cfg.Tiers.Pass.MaxActiveSubscribers = 2
	cfg.ReputationGate.InviteCodesEnabled = true
	store.SetPassPlanConfig(cfg)
	if _, _, err := store.CheckAndMintPassInvoice(ctx, PassInvoiceInput{
		InvoiceID: "in_inv_1", SubscriptionID: "sub_inv_1", AccountID: "acct_inv_1", CustomerID: "cus_i1",
		Tier: PassTierStandard, PaymentIntentID: "pi_inv_1", AmountCents: cfg.Tiers.Pass.PriceCents,
		PeriodStartMs: now.UnixMilli(), PeriodEndMs: end.UnixMilli(),
		Card: PassCardTelemetry{Fingerprint: "fp_inv_1"}, InviteCodeHash: hash,
	}, now); err != nil {
		t.Fatalf("invite mint: %v", err)
	}
	if valid, err := store.PassInviteCodeValid(ctx, hash, now); err != nil || valid {
		t.Fatalf("single-use invite should be spent: valid=%v err=%v", valid, err)
	}
	// Clean cancel releases active card, while banned card stays banned.
	fp, err := store.SetPassSubscriptionStatus(ctx, "sub_inv_1", "canceled", false, now.UnixMilli(), end.UnixMilli(), now.UnixMilli(), now)
	if err != nil || fp != "fp_inv_1" {
		t.Fatalf("expected released fingerprint fp_inv_1, got %q err=%v", fp, err)
	}
	rev, err := store.RevokePassSubscription(ctx, PassRevokeInput{
		AccountID: "acct_cap_1", SubscriptionID: "sub_cap_1", Reason: "fraud", BanCard: true,
	}, now)
	if err != nil || !rev.BannedCard {
		t.Fatalf("revoke with ban failed: %+v err=%v", rev, err)
	}
	fp2, err := store.SetPassSubscriptionStatus(ctx, "sub_cap_1", "canceled", false, now.UnixMilli(), end.UnixMilli(), now.UnixMilli(), now)
	if err != nil || fp2 != "" {
		t.Fatalf("banned card must NEVER be released: got %q err=%v", fp2, err)
	}
	// Verify banned status persists in DB.
	var st string
	if err := store.db.QueryRowContext(ctx, `SELECT state FROM pass_card_fingerprints WHERE card_fingerprint = 'fp_cap_1'`).Scan(&st); err != nil || st != PassCardStateBanned {
		t.Fatalf("expected state=banned, got %q err=%v", st, err)
	}
	_ = fmt.Sprintf("%s", st)
}

func TestPassConcurrentCheckoutResurrectionAndReusedCardBan(t *testing.T) {
	store, cfg := openPassTestStore(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	end := now.Add(30 * 24 * time.Hour)

	if _, _, err := store.CheckAndMintPassInvoice(ctx, PassInvoiceInput{
		InvoiceID: "in_a1", SubscriptionID: "sub_a1", AccountID: "acct_a", CustomerID: "cus_a",
		Tier: PassTierStandard, PaymentIntentID: "pi_a1", AmountCents: cfg.Tiers.Pass.PriceCents,
		PeriodStartMs: now.UnixMilli(), PeriodEndMs: end.UnixMilli(),
		Card: PassCardTelemetry{Fingerprint: "fp_shared"},
	}, now); err != nil {
		t.Fatalf("mint a1: %v", err)
	}
	// Second concurrent checkout on the same account must be rejected.
	if _, _, err := store.CheckAndMintPassInvoice(ctx, PassInvoiceInput{
		InvoiceID: "in_a2", SubscriptionID: "sub_a2", AccountID: "acct_a", CustomerID: "cus_a",
		Tier: PassTierStandard, PaymentIntentID: "pi_a2", AmountCents: cfg.Tiers.Pass.PriceCents,
		PeriodStartMs: now.UnixMilli(), PeriodEndMs: end.UnixMilli(),
		Card: PassCardTelemetry{Fingerprint: "fp_other"},
	}, now); !errors.Is(err, ErrPassAlreadyActive) {
		t.Fatalf("expected ErrPassAlreadyActive on second live sub, got %v", err)
	}
	// Cleanly cancel a1 (releases fp_shared), verify delayed webhook cannot resurrect it.
	if fp, err := store.SetPassSubscriptionStatus(ctx, "sub_a1", "canceled", false, now.UnixMilli(), end.UnixMilli(), now.UnixMilli(), now); err != nil || fp != "fp_shared" {
		t.Fatalf("cancel a1: fp=%q err=%v", fp, err)
	}
	if _, err := store.SetPassSubscriptionStatus(ctx, "sub_a1", "active", false, now.UnixMilli(), end.UnixMilli(), 0, now.Add(time.Minute)); err != nil {
		t.Fatalf("replay status: %v", err)
	}
	if row, ok, err := store.GetPassSubscriptionByID(ctx, "sub_a1"); err != nil || !ok || row.Status != "canceled" {
		t.Fatalf("canceled sub must not resurrect: row=%+v ok=%v err=%v", row, ok, err)
	}
	if _, _, err := store.CheckAndMintPassInvoice(ctx, PassInvoiceInput{
		InvoiceID: "in_a1_late", SubscriptionID: "sub_a1", AccountID: "acct_a", CustomerID: "cus_a",
		Tier: PassTierStandard, PaymentIntentID: "pi_a1_late", AmountCents: cfg.Tiers.Pass.PriceCents,
		PeriodStartMs: end.UnixMilli(), PeriodEndMs: end.Add(30 * 24 * time.Hour).UnixMilli(),
		Card: PassCardTelemetry{Fingerprint: "fp_shared"},
	}, now); !errors.Is(err, ErrPassSubscriptionExpired) {
		t.Fatalf("delayed invoice must not resurrect canceled sub: got %v", err)
	}
	// Account B reuses released fp_shared; later dispute on A's sub_a1 must still ban fp_shared.
	if _, _, err := store.CheckAndMintPassInvoice(ctx, PassInvoiceInput{
		InvoiceID: "in_b1", SubscriptionID: "sub_b1", AccountID: "acct_b", CustomerID: "cus_b",
		Tier: PassTierStandard, PaymentIntentID: "pi_b1", AmountCents: cfg.Tiers.Pass.PriceCents,
		PeriodStartMs: now.UnixMilli(), PeriodEndMs: end.UnixMilli(),
		Card: PassCardTelemetry{Fingerprint: "fp_shared"},
	}, now); err != nil {
		t.Fatalf("mint b1: %v", err)
	}
	rev, err := store.RevokePassSubscription(ctx, PassRevokeInput{
		AccountID: "acct_a", SubscriptionID: "sub_a1", Reason: "stripe_dispute", Actor: UnlimitedRevokeActorStripeWebhook, BanCard: true, IdempotencyKey: "disp_a1",
	}, now)
	if err != nil || !rev.BannedCard || rev.CardFingerprint != "fp_shared" {
		t.Fatalf("expected fallback ban of fp_shared: rev=%+v err=%v", rev, err)
	}
	if err := store.FreezeAccountOnPassDispute(ctx, "acct_a", "cus_a"); err != nil {
		t.Fatalf("freeze on pass dispute: %v", err)
	}
	bal, err := store.PrepaidBalanceFor(ctx, "acct_a")
	if err != nil || !bal.StripeBlocked() {
		t.Fatalf("expected StripeBlocked() after Pass dispute freeze, got %+v err=%v", bal, err)
	}
	// GetPlanAccountSummary must not deadlock under single connection.
	if _, err := store.GetPlanAccountSummary(ctx, "acct_b", now); err != nil {
		t.Fatalf("GetPlanAccountSummary failed: %v", err)
	}
}

func TestFreezeAccountOnPassDisputeCustomerIDCollision(t *testing.T) {
	store, _ := openPassTestStore(t)
	ctx := context.Background()

	// Pre-populate cus_shared under acct_owner (not frozen).
	if _, err := store.db.ExecContext(ctx, `
INSERT INTO prepaid_stripe_customers (account_id, stripe_customer_id, dispute_frozen, clawback_owed_credits, created_at_utc, updated_at_utc)
VALUES ('acct_owner', 'cus_shared', 0, 0, datetime('now'), datetime('now'))`); err != nil {
		t.Fatalf("seed owner customer: %v", err)
	}

	// Disputing acct_other with colliding cus_shared must fall back to account_freezes
	// without failing or mutating acct_owner.
	if err := store.FreezeAccountOnPassDispute(ctx, "acct_other", "cus_shared"); err != nil {
		t.Fatalf("FreezeAccountOnPassDispute collision failed: %v", err)
	}
	otherBal, err := store.PrepaidBalanceFor(ctx, "acct_other")
	if err != nil || !otherBal.StripeBlocked() {
		t.Fatalf("expected acct_other StripeBlocked()=true, got %+v err=%v", otherBal, err)
	}
	var ownerFrozen int
	if err := store.db.QueryRowContext(ctx, `SELECT dispute_frozen FROM prepaid_stripe_customers WHERE account_id = 'acct_owner'`).Scan(&ownerFrozen); err != nil {
		t.Fatalf("query owner: %v", err)
	}
	if ownerFrozen != 0 {
		t.Fatalf("acct_owner must not be frozen by acct_other dispute collision")
	}
}

func TestAdmitPassCheckTxBoundsOpenHoldScan(t *testing.T) {
	store, cfg := openPassTestStore(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	end := now.Add(30 * 24 * time.Hour)

	if _, _, err := store.CheckAndMintPassInvoice(ctx, PassInvoiceInput{
		InvoiceID: "in_lim_1", SubscriptionID: "sub_lim_1", AccountID: "acct_lim", CustomerID: "cus_lim",
		Tier: PassTierStandard, PaymentIntentID: "pi_lim_1", AmountCents: cfg.Tiers.Pass.PriceCents,
		PeriodStartMs: now.UnixMilli(), PeriodEndMs: end.UnixMilli(),
		Card: PassCardTelemetry{Fingerprint: "fp_lim_1"},
	}, now); err != nil {
		t.Fatalf("mint: %v", err)
	}

	// Simulate routed_holds.pass_applied column (added by routed_billing.go in PR 2a-3)
	// in this isolated test DB so admitPassCheckTx LIMIT enforcement is verified directly.
	if _, err := store.db.ExecContext(ctx, `ALTER TABLE routed_holds ADD COLUMN pass_applied INTEGER NOT NULL DEFAULT 0`); err != nil {
		t.Fatalf("add pass_applied column: %v", err)
	}
	if _, err := store.db.ExecContext(ctx, `CREATE INDEX idx_routed_holds_pass_active ON routed_holds(account_id) WHERE status = 'active' AND pass_applied = 1`); err != nil {
		t.Fatalf("add index: %v", err)
	}
	for i := 0; i < 4; i++ {
		if _, err := store.db.ExecContext(ctx, `
INSERT INTO routed_holds (hold_id, account_id, request_id, model, normalized_model, funding, day, max_prompt_tokens, max_output_tokens, bound_credits, prompt_rate_per_mtok, completion_rate_per_mtok, global_multiplier_ppm, status, created_at, pass_applied)
VALUES (?, 'acct_lim', ?, ?, ?, 'prepaid', ?, 1000, 1000, 0, 1000, 2000, 1000000, 'active', ?, 1)`,
			fmt.Sprintf("hold_lim_%d", i), fmt.Sprintf("req_lim_%d", i), cfg.Model, cfg.Model, now.Format("2006-01-02"), now.Format(time.RFC3339Nano)); err != nil {
			t.Fatalf("seed hold %d: %v", i, err)
		}
	}
	err := store.withImmediateTx(ctx, func(conn *sql.Conn) error {
		_, err := admitPassCheckTx(ctx, conn, cfg, "acct_lim", cfg.Model, cfg.Model, now)
		return err
	})
	if !errors.Is(err, ErrPassSlotsBusy) {
		t.Fatalf("expected ErrPassSlotsBusy, got %v", err)
	}
}
