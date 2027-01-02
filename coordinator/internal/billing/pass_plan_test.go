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
			name:  "routed_holds active pass concurrency",
			query: `EXPLAIN QUERY PLAN SELECT COUNT(*) FROM routed_holds WHERE account_id = 'acct_1' AND status = 'active' AND pass_applied = 1`,
			want:  "idx_routed_holds_pass_active",
			forb:  "SCAN routed_holds",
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
			if err := rows.Err(); err != nil {
				t.Fatalf("iter explain: %v", err)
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

	// Admit two concurrent holds (Pass max_concurrent_slots = 2).
	admit := func(reqID string, at time.Time) (RoutedHold, error) {
		return store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
			AccountID:           "acct_p1",
			RequestID:           reqID,
			Model:               cfg.Model,
			NormalizedModel:     cfg.Model,
			Funding:             RoutedFundingAuto,
			Day:                 at.Format("2006-01-02"),
			MaxPromptTokens:     1000,
			MaxOutputTokens:     1000,
			PromptRatePerMtok:   1000,
			CompletionRateMtok:  2000,
			GlobalMultiplierPPM: 1_000_000,
			Now:                 at,
		})
	}
	h1, err := admit("req_p1_1", now)
	if err != nil || !h1.PassApplied || h1.BoundCredits != 0 {
		t.Fatalf("admit h1 failed: %+v err=%v", h1, err)
	}
	h2, err := admit("req_p1_2", now)
	if err != nil || !h2.PassApplied {
		t.Fatalf("admit h2 failed: %+v err=%v", h2, err)
	}
	if _, err := admit("req_p1_3", now); !errors.Is(err, ErrPassSlotsBusy) {
		t.Fatalf("expected ErrPassSlotsBusy on 3rd concurrent hold, got %v", err)
	}

	// Close h1 TWO HOURS LATER; usage MUST be bucketed at admittedAt (now), NOT closedAt!
	closedAt := now.Add(2 * time.Hour)
	if _, err := store.CloseRoutedHold(ctx, RoutedCloseInput{
		HoldID:           h1.HoldID,
		PromptTokens:     100,
		CompletionTokens: 500,
		SettleReason:     "completed",
		Now:              closedAt,
	}); err != nil {
		t.Fatalf("close h1: %v", err)
	}
	var bucketMs int64
	if err := store.db.QueryRowContext(ctx, `SELECT hour_bucket_ms FROM pass_usage_hourly WHERE account_id = 'acct_p1' LIMIT 1`).Scan(&bucketMs); err != nil {
		t.Fatalf("query pass_usage_hourly: %v", err)
	}
	wantBucket := unlimitedHourBucketMs(now.UnixMilli())
	if bucketMs != wantBucket {
		t.Fatalf("usage bucketed at %d, want admittedAt bucket %d (not closedAt %d)", bucketMs, wantBucket, unlimitedHourBucketMs(closedAt.UnixMilli()))
	}

	// Close h2 and verify hard monthly stop + opt-in PAYG fallback.
	if _, err := store.CloseRoutedHold(ctx, RoutedCloseInput{
		HoldID:       h2.HoldID,
		SettleReason: "completed",
		Now:          now,
	}); err != nil {
		t.Fatalf("close h2: %v", err)
	}
	tight := cfg
	tight.Tiers.Pass.UnitsPerPeriod = 100
	store.SetPassPlanConfig(tight)
	if _, err := admit("req_p1_cap", now); !errors.Is(err, ErrPassPeriodCapReached) {
		t.Fatalf("expected ErrPassPeriodCapReached, got %v", err)
	}
	if _, err := store.SetPassPaygFallback(ctx, "acct_p1", true, now); err != nil {
		t.Fatalf("enable payg fallback: %v", err)
	}
	if _, aErr := admit("req_p1_fb", now); errors.Is(aErr, ErrPassPeriodCapReached) {
		t.Fatalf("payg_fallback=true should bypass ErrPassPeriodCapReached, got %v", aErr)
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
	fps, err := store.SetPassSubscriptionStatus(ctx, "sub_inv_1", "canceled", false, now.UnixMilli(), end.UnixMilli(), now.UnixMilli(), now)
	if err != nil || len(fps) != 1 || fps[0] != "fp_inv_1" {
		t.Fatalf("expected released fingerprint [fp_inv_1], got %v err=%v", fps, err)
	}
	rev, err := store.RevokePassSubscription(ctx, PassRevokeInput{
		AccountID: "acct_cap_1", SubscriptionID: "sub_cap_1", Reason: "fraud", BanCard: true,
	}, now)
	if err != nil || !rev.BannedCard {
		t.Fatalf("revoke with ban failed: %+v err=%v", rev, err)
	}
	fps2, err := store.SetPassSubscriptionStatus(ctx, "sub_cap_1", "canceled", false, now.UnixMilli(), end.UnixMilli(), now.UnixMilli(), now)
	if err != nil || len(fps2) != 0 {
		t.Fatalf("banned card must NEVER be released: got %v err=%v", fps2, err)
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
	if fps, err := store.SetPassSubscriptionStatus(ctx, "sub_a1", "canceled", false, now.UnixMilli(), end.UnixMilli(), now.UnixMilli(), now); err != nil || len(fps) != 1 || fps[0] != "fp_shared" {
		t.Fatalf("cancel a1: fps=%v err=%v", fps, err)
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

	// routed_holds.pass_applied and idx_routed_holds_pass_active are now created by routed_billing.go.
	for i := 0; i < 4; i++ {
		if _, err := store.db.ExecContext(ctx, `
INSERT INTO routed_holds (hold_id, account_id, request_id, model, normalized_model, funding, day, max_prompt_tokens, max_output_tokens, bound_credits, prompt_rate_per_mtok, completion_rate_per_mtok, global_multiplier_ppm, status, created_at, pass_applied)
VALUES (?, 'acct_lim', ?, ?, ?, 'prepaid', ?, 1000, 1000, 0, 1000, 2000, 1000000, 'active', ?, 1)`,
			fmt.Sprintf("hold_lim_%d", i), fmt.Sprintf("req_lim_%d", i), cfg.Model, cfg.Model, now.Format("2006-01-02"), now.Format(time.RFC3339Nano)); err != nil {
			t.Fatalf("seed hold %d: %v", i, err)
		}
	}
	err := store.withImmediateTx(ctx, func(conn *sql.Conn) error {
		_, err := admitPassCheckTx(ctx, conn, cfg, "acct_lim", cfg.Model, cfg.Model, 0, 0, now)
		return err
	})
	if !errors.Is(err, ErrPassSlotsBusy) {
		t.Fatalf("expected ErrPassSlotsBusy, got %v", err)
	}
}

func TestPassCancelReleasesAllCardsAfterRenewalCardChange(t *testing.T) {
	store, cfg := openPassTestStore(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	end := now.Add(30 * 24 * time.Hour)

	if _, _, err := store.CheckAndMintPassInvoice(ctx, PassInvoiceInput{
		InvoiceID: "in_rc_1", SubscriptionID: "sub_rc_1", AccountID: "acct_rc", CustomerID: "cus_rc",
		Tier: PassTierStandard, PaymentIntentID: "pi_rc_1", AmountCents: cfg.Tiers.Pass.PriceCents,
		PeriodStartMs: now.UnixMilli(), PeriodEndMs: end.UnixMilli(),
		Card: PassCardTelemetry{Fingerprint: "fp_rc_old"},
	}, now); err != nil {
		t.Fatalf("initial mint: %v", err)
	}
	// Renewal paid with a different card leaves both fingerprints active for sub_rc_1.
	if _, _, err := store.CheckAndMintPassInvoice(ctx, PassInvoiceInput{
		InvoiceID: "in_rc_2", SubscriptionID: "sub_rc_1", AccountID: "acct_rc", CustomerID: "cus_rc",
		Tier: PassTierStandard, PaymentIntentID: "pi_rc_2", AmountCents: cfg.Tiers.Pass.PriceCents,
		PeriodStartMs: end.UnixMilli(), PeriodEndMs: end.Add(30 * 24 * time.Hour).UnixMilli(),
		Card: PassCardTelemetry{Fingerprint: "fp_rc_new"},
	}, now.Add(time.Hour)); err != nil {
		t.Fatalf("renewal mint: %v", err)
	}
	fps, err := store.SetPassSubscriptionStatus(ctx, "sub_rc_1", "canceled", false, now.UnixMilli(), end.UnixMilli(), now.UnixMilli(), now.Add(2*time.Hour))
	if err != nil {
		t.Fatalf("cancel: %v", err)
	}
	if len(fps) != 2 {
		t.Fatalf("expected both fingerprints released, got %v", fps)
	}
	seen := map[string]bool{}
	for _, fp := range fps {
		seen[fp] = true
	}
	if !seen["fp_rc_old"] || !seen["fp_rc_new"] {
		t.Fatalf("missing released fingerprint in %v", fps)
	}
}

func TestPassSubscriptionStatusIncompleteExpired(t *testing.T) {
	store, cfg := openPassTestStore(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	end := now.Add(30 * 24 * time.Hour)
	if _, _, err := store.CheckAndMintPassInvoice(ctx, PassInvoiceInput{
		InvoiceID: "in_ie_1", SubscriptionID: "sub_ie_1", AccountID: "acct_ie", CustomerID: "cus_ie",
		Tier: PassTierStandard, PaymentIntentID: "pi_ie_1", AmountCents: cfg.Tiers.Pass.PriceCents,
		PeriodStartMs: now.UnixMilli(), PeriodEndMs: end.UnixMilli(),
		Card: PassCardTelemetry{Fingerprint: "fp_ie_1"},
	}, now); err != nil {
		t.Fatalf("mint: %v", err)
	}
	fps, err := store.SetPassSubscriptionStatus(ctx, "sub_ie_1", "incomplete_expired", false, now.UnixMilli(), end.UnixMilli(), now.UnixMilli(), now.Add(time.Minute))
	if err != nil || len(fps) != 1 || fps[0] != "fp_ie_1" {
		t.Fatalf("incomplete_expired must map cleanly to canceled and release fp: fps=%v err=%v", fps, err)
	}
	if row, ok, err := store.GetPassSubscriptionByID(ctx, "sub_ie_1"); err != nil || !ok || row.Status != "canceled" {
		t.Fatalf("expected status=canceled, got row=%+v ok=%v err=%v", row, ok, err)
	}
}

func TestPassAbusePacingConcurrencyAndRollingCap(t *testing.T) {
	store, cfg := openPassTestStore(t)
	ctx, now := context.Background(), time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	if _, _, err := store.CheckAndMintPassInvoice(ctx, PassInvoiceInput{
		InvoiceID: "in_pace_1", SubscriptionID: "sub_pace_1", AccountID: "acct_pace", CustomerID: "cus_pace",
		Tier: PassTierStandard, PaymentIntentID: "pi_pace_1", AmountCents: cfg.Tiers.Pass.PriceCents,
		PeriodStartMs: now.UnixMilli(), PeriodEndMs: now.Add(30 * 24 * time.Hour).UnixMilli(),
		Card: PassCardTelemetry{Fingerprint: "fp_pace_1"},
	}, now); err != nil {
		t.Fatal(err)
	}
	if subID, toDeep, err := store.EscalatePassAbusePaceTier(ctx, "acct_pace", PassAbusePaceSoft, now); err != nil || subID != "sub_pace_1" || toDeep {
		t.Fatalf("escalate soft: %q %v %v", subID, toDeep, err)
	}
	// Disabled by default: normal slots stay open.
	_ = store.withImmediateTx(ctx, func(conn *sql.Conn) error {
		if adm, err := admitPassCheckTx(ctx, conn, store.PassPlanConfig(), "acct_pace", cfg.Model, cfg.Model, 0, 0, now); err != nil || adm.MaxConcurrentSlots != 2 {
			t.Fatalf("disabled pacing altered slots: %+v %v", adm, err)
		}
		return nil
	})
	cfg.AbusePacing.Enabled, cfg.AbusePacing.SoftPaceUnitsPerHour, cfg.AbusePacing.DeepPaceUnitsPerHour = true, 1000, 400
	store.SetPassPlanConfig(cfg)
	// Enabled + soft clamps concurrency to 1.
	if _, err := store.db.ExecContext(ctx, `INSERT INTO routed_holds (hold_id, account_id, request_id, model, normalized_model, funding, day, max_prompt_tokens, max_output_tokens, bound_credits, prompt_rate_per_mtok, completion_rate_per_mtok, global_multiplier_ppm, status, created_at, pass_applied) VALUES ('h1', 'acct_pace', 'r1', ?, ?, 'prepaid', '2026-12-30', 100, 100, 0, 1, 1, 1000000, 'active', ?, 1)`, cfg.Model, cfg.Model, now.Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	_ = store.withImmediateTx(ctx, func(conn *sql.Conn) error {
		if _, err := admitPassCheckTx(ctx, conn, store.PassPlanConfig(), "acct_pace", cfg.Model, cfg.Model, 0, 0, now); !errors.Is(err, ErrPassSlotsBusy) {
			t.Fatalf("expected ErrPassSlotsBusy, got %v", err)
		}
		return nil
	})
	_, _ = store.db.ExecContext(ctx, `DELETE FROM routed_holds WHERE hold_id = 'h1'`)
	// Rolling 1h pace cap returns ErrPassSlowLanePaced.
	if err := store.withImmediateTx(ctx, func(conn *sql.Conn) error {
		return recordPassUsageTx(ctx, conn, cfg, "acct_pace", PassTierStandard, now, 0, 0, 1000)
	}); err != nil {
		t.Fatal(err)
	}
	_ = store.withImmediateTx(ctx, func(conn *sql.Conn) error {
		var pe *PassPaceError
		if _, err := admitPassCheckTx(ctx, conn, store.PassPlanConfig(), "acct_pace", cfg.Model, cfg.Model, 0, 0, now); !errors.Is(err, ErrPassSlowLanePaced) || !errors.As(err, &pe) {
			t.Fatalf("expected PassPaceError, got %v", err)
		}
		return nil
	})
	// Hard monthly stop takes precedence over slow-lane pace cap.
	tight := cfg
	tight.Tiers.Pass.UnitsPerPeriod = 500
	store.SetPassPlanConfig(tight)
	_ = store.withImmediateTx(ctx, func(conn *sql.Conn) error {
		if _, err := admitPassCheckTx(ctx, conn, store.PassPlanConfig(), "acct_pace", cfg.Model, cfg.Model, 0, 0, now); !errors.Is(err, ErrPassPeriodCapReached) {
			t.Fatalf("expected ErrPassPeriodCapReached before slow-lane cap, got %v", err)
		}
		return nil
	})
	store.SetPassPlanConfig(cfg)
	// Transition to deep is monotone, idempotent, never revokes, and operator can clear.
	if _, toDeep, err := store.EscalatePassAbusePaceTier(ctx, "acct_pace", PassAbusePaceDeep, now); err != nil || !toDeep {
		t.Fatalf("deep transition: %v %v", toDeep, err)
	}
	if _, toDeep, err := store.EscalatePassAbusePaceTier(ctx, "acct_pace", PassAbusePaceDeep, now); err != nil || toDeep {
		t.Fatalf("repeat deep should be idempotent: %v %v", toDeep, err)
	}
	_, _, _ = store.EscalatePassAbusePaceTier(ctx, "acct_pace", PassAbusePaceSoft, now)
	if row, ok, _ := store.GetPassSubscriptionByID(ctx, "sub_pace_1"); !ok || row.AbusePaceTier != PassAbusePaceDeep || row.Status != "active" {
		t.Fatalf("expected active deep sub: %+v", row)
	}
	if _, toDeep, err := store.SetPassAbusePaceTier(ctx, "acct_pace", PassAbusePaceNone, "", now); err != nil || toDeep {
		t.Fatalf("operator clear: %v %v", toDeep, err)
	}
}

func TestPassPaygFallbackCapsPacingAndSlots(t *testing.T) {
	store, baseCfg := openPassTestStore(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	end := now.Add(30 * 24 * time.Hour)
	const acct = "acct_pfb"

	if _, _, err := store.CheckAndMintPassInvoice(ctx, PassInvoiceInput{
		InvoiceID: "in_pfb_1", SubscriptionID: "sub_pfb_1", AccountID: acct, CustomerID: "cus_pfb",
		Tier: PassTierStandard, PaymentIntentID: "pi_pfb_1", AmountCents: baseCfg.Tiers.Pass.PriceCents,
		PeriodStartMs: now.UnixMilli(), PeriodEndMs: end.UnixMilli(),
		Card: PassCardTelemetry{Fingerprint: "fp_pfb_1"},
	}, now); err != nil {
		t.Fatalf("mint: %v", err)
	}
	if err := store.withImmediateTx(ctx, func(conn *sql.Conn) error {
		return recordPassUsageTx(ctx, conn, baseCfg, acct, PassTierStandard, now, 0, 0, 1000)
	}); err != nil {
		t.Fatalf("seed usage: %v", err)
	}

	admit := func(reqID string, at time.Time) (RoutedHold, error) {
		return store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
			AccountID:           acct,
			RequestID:           reqID,
			Model:               baseCfg.Model,
			NormalizedModel:     baseCfg.Model,
			Funding:             RoutedFundingAuto,
			Day:                 at.Format("2006-01-02"),
			MaxPromptTokens:     1000,
			MaxOutputTokens:     1000,
			PromptRatePerMtok:   1_000_000,
			CompletionRateMtok:  2_000_000,
			GlobalMultiplierPPM: 1_000_000,
			Now:                 at,
		})
	}
	zeroedCaps := func() config.PassPlanConfig {
		c := baseCfg
		c.Tiers.Pass.UnitsPerPeriod = 0
		c.Tiers.Pass.Day1UnitsCap = 0
		c.Tiers.Pass.Rolling1hUnitsCap = 0
		c.Tiers.Pass.Rolling24hUnitsCap = 0
		c.Tiers.Pass.Rolling7dUnitsCap = 0
		c.AbusePacing.Enabled = false
		return c
	}
	passUsageUnits := func() int64 {
		var u int64
		if err := store.db.QueryRowContext(ctx, `SELECT COALESCE(SUM(fair_use_units), 0) FROM pass_usage_hourly WHERE account_id = ?`, acct).Scan(&u); err != nil {
			t.Fatalf("sum pass usage: %v", err)
		}
		return u
	}

	cases := []struct {
		name     string
		setup    func()
		wantErr  func(error) bool
		wantDesc string
	}{
		{
			name: "day1",
			setup: func() {
				c := zeroedCaps()
				c.Tiers.Pass.Day1UnitsCap = 500
				store.SetPassPlanConfig(c)
				if _, _, err := store.SetPassAbusePaceTier(ctx, acct, PassAbusePaceNone, "", now); err != nil {
					t.Fatalf("clear pace: %v", err)
				}
			},
			wantErr: func(err error) bool {
				var ce *PassCapError
				return errors.As(err, &ce) && ce.Window == "day1"
			},
			wantDesc: "PassCapError(day1)",
		},
		{
			name: "rolling_24h",
			setup: func() {
				c := zeroedCaps()
				c.Tiers.Pass.Rolling1hUnitsCap = 0
				c.Tiers.Pass.Rolling24hUnitsCap = 500
				c.Tiers.Pass.Rolling7dUnitsCap = 0
				store.SetPassPlanConfig(c)
				if _, _, err := store.SetPassAbusePaceTier(ctx, acct, PassAbusePaceNone, "", now); err != nil {
					t.Fatalf("clear pace: %v", err)
				}
			},
			wantErr: func(err error) bool {
				var ce *PassCapError
				return errors.As(err, &ce) && ce.Window == "24h"
			},
			wantDesc: "PassCapError(24h)",
		},
		{
			name: "abuse_pacing_soft",
			setup: func() {
				c := zeroedCaps()
				c.AbusePacing.Enabled = true
				c.AbusePacing.SoftPaceUnitsPerHour = 500
				c.AbusePacing.DeepPaceUnitsPerHour = 200
				store.SetPassPlanConfig(c)
				if _, _, err := store.SetPassAbusePaceTier(ctx, acct, PassAbusePaceSoft, "", now); err != nil {
					t.Fatalf("set soft pace: %v", err)
				}
			},
			wantErr: func(err error) bool {
				var pe *PassPaceError
				return errors.As(err, &pe) && pe.Tier == PassAbusePaceSoft
			},
			wantDesc: "PassPaceError(soft)",
		},
		{
			name: "abuse_pacing_deep",
			setup: func() {
				c := zeroedCaps()
				c.AbusePacing.Enabled = true
				c.AbusePacing.SoftPaceUnitsPerHour = 500
				c.AbusePacing.DeepPaceUnitsPerHour = 200
				store.SetPassPlanConfig(c)
				if _, _, err := store.SetPassAbusePaceTier(ctx, acct, PassAbusePaceDeep, "", now); err != nil {
					t.Fatalf("set deep pace: %v", err)
				}
			},
			wantErr: func(err error) bool {
				var pe *PassPaceError
				return errors.As(err, &pe) && pe.Tier == PassAbusePaceDeep
			},
			wantDesc: "PassPaceError(deep)",
		},
	}

	// payg_fallback=false blocks on every cap/pacing window.
	for _, tc := range cases {
		t.Run("disabled_"+tc.name, func(t *testing.T) {
			tc.setup()
			if _, err := store.SetPassPaygFallback(ctx, acct, false, now); err != nil {
				t.Fatalf("disable fallback: %v", err)
			}
			_, err := admit("req_off_"+tc.name, now)
			if !tc.wantErr(err) {
				t.Fatalf("expected %s, got %v", tc.wantDesc, err)
			}
		})
	}

	// payg_fallback=true at $0 balance fails with ErrRoutedInsufficientPrepaid.
	if _, err := store.SetPassPaygFallback(ctx, acct, true, now); err != nil {
		t.Fatalf("enable fallback: %v", err)
	}
	for _, tc := range cases {
		t.Run("enabled_zero_balance_"+tc.name, func(t *testing.T) {
			tc.setup()
			_, err := admit("req_zero_"+tc.name, now)
			if !errors.Is(err, ErrRoutedInsufficientPrepaid) {
				t.Fatalf("expected ErrRoutedInsufficientPrepaid at $0 balance, got %v", err)
			}
		})
	}

	// Seed prepaid credits and enable late-admit; payg_fallback=true falls
	// through to normal prepaid PAYG billing (never offline-eligible, never
	// stake allowance) and does NOT increment pass_usage_hourly.
	store.SetRoutedLateAdmitEnabled(true)
	seedAdditionalPrepaidDeposit(t, store, acct, "nonce_pfb_1", 100_000, now)
	day := now.Format("2006-01-02")
	stamp := now.Format(time.RFC3339Nano)
	if _, err := store.db.ExecContext(ctx, `INSERT INTO allowance_refresh_runs VALUES (?, 0, 0, 0, 'test', 0, 0, 0, 0, 1, ?)`, day, stamp); err != nil {
		t.Fatalf("seed allowance run: %v", err)
	}
	if _, err := store.db.ExecContext(ctx, `
INSERT INTO allowance_grants (account_id, day, github_user_id, stake_units, raw_credits, granted_credits, created_at_utc)
VALUES (?, ?, 1, 1, 100000, 100000, ?)`, acct, day, stamp); err != nil {
		t.Fatalf("seed allowance grant: %v", err)
	}
	beforeUsage := passUsageUnits()
	for _, tc := range cases {
		t.Run("enabled_charged_payg_"+tc.name, func(t *testing.T) {
			tc.setup()
			beforeBal, err := store.PrepaidBalanceFor(ctx, acct)
			if err != nil {
				t.Fatalf("balance before: %v", err)
			}
			hold, err := admit("req_payg_"+tc.name, now)
			if err != nil {
				t.Fatalf("admit payg fallback: %v", err)
			}
			if hold.PassApplied || hold.Funding != RoutedFundingPrepaid || hold.BoundCredits <= 0 || hold.OfflineEligible {
				t.Fatalf("expected non-offline-eligible prepaid PAYG hold, got %+v", hold)
			}
			charge, err := store.CloseRoutedHold(ctx, RoutedCloseInput{
				HoldID:           hold.HoldID,
				PromptTokens:     500,
				CompletionTokens: 500,
				SettleReason:     "completed",
				Now:              now,
			})
			if err != nil {
				t.Fatalf("close payg fallback: %v", err)
			}
			if charge.PassApplied || charge.GrossCredits <= 0 {
				t.Fatalf("expected non-zero PAYG charge, got %+v", charge)
			}
			afterBal, err := store.PrepaidBalanceFor(ctx, acct)
			if err != nil {
				t.Fatalf("balance after: %v", err)
			}
			if afterBal.SpentCredits != beforeBal.SpentCredits+charge.GrossCredits {
				t.Fatalf("spent = %d, want %d", afterBal.SpentCredits, beforeBal.SpentCredits+charge.GrossCredits)
			}
			if got := passUsageUnits(); got != beforeUsage {
				t.Fatalf("pass usage changed during PAYG fallback: got %d want %d", got, beforeUsage)
			}
		})
	}

	// LateAdmitRoutedHold refuses active Pass covered models even when payg_fallback=true.
	t.Run("late_admit_refused_during_pass_fallback", func(t *testing.T) {
		c := zeroedCaps()
		c.Tiers.Pass.Rolling24hUnitsCap = 500
		store.SetPassPlanConfig(c)
		if _, _, err := store.SetPassAbusePaceTier(ctx, acct, PassAbusePaceNone, "", now); err != nil {
			t.Fatalf("clear pace: %v", err)
		}
		_, err := store.LateAdmitRoutedHold(ctx, RoutedLateAdmission{
			RoutedHoldAdmission: RoutedHoldAdmission{
				HoldID:              "rh_00000000000000000000000000000001",
				AccountID:           acct,
				RequestID:           "req_late_passfb_1",
				Model:               baseCfg.Model,
				NormalizedModel:     baseCfg.Model,
				Day:                 now.Format("2006-01-02"),
				MaxPromptTokens:     1000,
				MaxOutputTokens:     1000,
				PromptRatePerMtok:   1_000_000,
				CompletionRateMtok:  2_000_000,
				GlobalMultiplierPPM: 1_000_000,
				Now:                 now,
			},
			OfflineBoundCredits: 10_000,
			CapCredits:          10_000,
			OfflineAdmittedAt:   now,
		})
		if !errors.Is(err, ErrRoutedLateAdmitNotEligible) {
			t.Fatalf("expected ErrRoutedLateAdmitNotEligible, got %v", err)
		}
	})

	// Concurrent slot limit (ErrPassSlotsBusy) remains enforced even when payg_fallback=true.
	t.Run("slots_busy_still_blocks_with_fallback", func(t *testing.T) {
		c := zeroedCaps()
		store.SetPassPlanConfig(c)
		if _, _, err := store.SetPassAbusePaceTier(ctx, acct, PassAbusePaceNone, "", now); err != nil {
			t.Fatalf("clear pace: %v", err)
		}
		h1, err := admit("req_slot_1", now)
		if err != nil || !h1.PassApplied {
			t.Fatalf("admit slot 1: %+v err=%v", h1, err)
		}
		h2, err := admit("req_slot_2", now)
		if err != nil || !h2.PassApplied {
			t.Fatalf("admit slot 2: %+v err=%v", h2, err)
		}
		if _, err := admit("req_slot_3", now); !errors.Is(err, ErrPassSlotsBusy) {
			t.Fatalf("expected ErrPassSlotsBusy even with payg_fallback=true, got %v", err)
		}
	})
}

func TestPassPlanCatalogSeats(t *testing.T) {
	store, cfg := openPassTestStore(t)
	cfg.Tiers.Pass.MaxActiveSubscribers = 10
	cfg.Tiers.PassPlus.MaxActiveSubscribers = 5
	store.SetPassPlanConfig(cfg)
	ctx := context.Background()
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	end := now.Add(30 * 24 * time.Hour)

	seedSubs := func(from, to int) {
		for i := from; i < to; i++ {
			id := fmt.Sprintf("seat_%d", i)
			if _, err := store.db.ExecContext(ctx, `
INSERT INTO pass_subscriptions (
    account_id, tier, stripe_subscription_id, stripe_customer_id, status,
    current_period_start_ms, current_period_end_ms, first_period_start_ms,
    cancel_at_period_end, canceled_at_ms, payg_fallback, abuse_pace_tier,
    created_at_utc, updated_at_utc
) VALUES (?, 'pass', ?, ?, 'active', ?, ?, ?, 0, 0, 0, 'none', ?, ?)`,
				"acct_"+id, "sub_"+id, "cus_"+id, now.UnixMilli(), end.UnixMilli(), now.UnixMilli(),
				now.Format(unlimTSFmt), now.Format(unlimTSFmt)); err != nil {
				t.Fatalf("seed sub %d: %v", i, err)
			}
		}
	}

	check := func(label string, wantTotal, wantLeft int, wantSoldOut bool) {
		t.Helper()
		entry, err := store.PassPlanCatalogEntry(ctx, now)
		if err != nil {
			t.Fatalf("%s: PassPlanCatalogEntry: %v", label, err)
		}
		if len(entry.Tiers) != 2 {
			t.Fatalf("%s: expected 2 tiers, got %d", label, len(entry.Tiers))
		}
		pass := entry.Tiers[0]
		if pass.Tier != PassTierStandard || pass.SeatsTotal != wantTotal || pass.SeatsLeft != wantLeft || pass.SoldOut != wantSoldOut {
			t.Fatalf("%s: got %+v, want total=%d left=%d sold_out=%v", label, pass, wantTotal, wantLeft, wantSoldOut)
		}
		plus := entry.Tiers[1]
		if plus.Tier != PassTierPlus || plus.SeatsTotal != 5 || plus.SeatsLeft != 5 || plus.SoldOut {
			t.Fatalf("%s: unexpected pass_plus tier: %+v", label, plus)
		}
	}

	check("0_of_10", 10, 10, false)
	seedSubs(0, 6)
	check("6_of_10", 10, 4, false)
	seedSubs(6, 10)
	check("10_of_10", 10, 0, true)
	seedSubs(10, 12)
	check("12_of_10_over_cap", 10, 0, true)

	static := store.PassPlanCatalogStaticEntry()
	if len(static.Tiers) != 2 {
		t.Fatalf("static: expected 2 tiers, got %d", len(static.Tiers))
	}
	if static.Tiers[0].SeatsTotal != 10 || static.Tiers[0].SeatsLeft != 0 || !static.Tiers[0].SoldOut {
		t.Fatalf("static pass tier mismatch: %+v", static.Tiers[0])
	}
	if static.Tiers[1].SeatsTotal != 5 || static.Tiers[1].SeatsLeft != 0 || !static.Tiers[1].SoldOut {
		t.Fatalf("static pass_plus tier mismatch: %+v", static.Tiers[1])
	}
}
