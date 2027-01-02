package billing

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/config"
)

func passLateAdmission(acct, req, holdID, model string, now, servedAt time.Time) RoutedLateAdmission {
	return RoutedLateAdmission{
		RoutedHoldAdmission: RoutedHoldAdmission{
			HoldID: holdID, AccountID: acct, RequestID: req,
			Model: model, NormalizedModel: model, Funding: RoutedFundingAuto,
			MaxPromptTokens: 2_000, MaxOutputTokens: 500,
			PromptRatePerMtok: 50_000, CompletionRateMtok: 250_000, GlobalMultiplierPPM: 1_000_000,
			Now: now,
		},
		OfflineBoundCredits: 0,
		OfflineAdmittedAt:   servedAt,
		CapCredits:          1_000_000,
		OfflineClass:        RoutedOfflineClassPass,
	}
}

func mintPassForOfflineTest(t *testing.T, store *Store, cfg config.PassPlanConfig, acct, subID, tier string, now time.Time) {
	t.Helper()
	price := cfg.Tiers.Pass.PriceCents
	if tier == PassTierPlus {
		price = cfg.Tiers.PassPlus.PriceCents
	}
	if _, _, err := store.CheckAndMintPassInvoice(context.Background(), PassInvoiceInput{
		InvoiceID: "in_" + subID, SubscriptionID: subID, AccountID: acct, CustomerID: "cus_" + acct,
		Tier: tier, PaymentIntentID: "pi_" + subID, AmountCents: price,
		PeriodStartMs: now.Add(-2 * 24 * time.Hour).UnixMilli(), PeriodEndMs: now.Add(28 * 24 * time.Hour).UnixMilli(),
		Card: PassCardTelemetry{Fingerprint: "fp_" + subID},
	}, now); err != nil {
		t.Fatalf("mint pass %s: %v", subID, err)
	}
}

func admitPassTest(t *testing.T, store *Store, cfg config.PassPlanConfig, acct, req string, maxPrompt, maxOutput int64, now time.Time) (RoutedHold, error) {
	t.Helper()
	return store.AdmitRoutedHold(context.Background(), RoutedHoldAdmission{
		AccountID: acct, RequestID: req, Model: cfg.Model, NormalizedModel: cfg.Model,
		Funding: RoutedFundingAuto, MaxPromptTokens: maxPrompt, MaxOutputTokens: maxOutput,
		PromptRatePerMtok: 50_000, CompletionRateMtok: 250_000, GlobalMultiplierPPM: 1_000_000,
		Now: now,
	})
}

func TestPassAdmitOfflineEligibilityAndNearestCap(t *testing.T) {
	store, cfg := openPassTestStore(t)
	cfg.AbusePacing.Enabled = true
	cfg.Tiers.Pass.UnitsPerPeriod = 50_000
	cfg.Tiers.Pass.Day1UnitsCap = 40_000
	cfg.Tiers.Pass.Rolling7dUnitsCap = 30_000
	cfg.Tiers.Pass.Rolling24hUnitsCap = 10_000
	cfg.Tiers.Pass.Rolling1hUnitsCap = 6_000
	cfg.Tiers.Pass.MaxConcurrentSlots = 2
	cfg.Tiers.Pass.FairUseInputWeightPPM = 250_000
	cfg.Tiers.Pass.FairUseCachedWeightPPM = 5_000
	store.SetPassPlanConfig(cfg)
	ctx := context.Background()
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)

	mintPassForOfflineTest(t, store, cfg, "acct_po", "sub_po", PassTierStandard, now)

	// Late admit off: Pass admit must not advertise offline eligibility or Pass snapshot fields.
	h, err := admitPassTest(t, store, cfg, "acct_po", "po-off", 2_000, 500, now)
	if err != nil || !h.PassApplied || h.OfflineEligible || h.PassOfflineUnits != 0 || h.PassMaxConcurrentSlots != 0 {
		t.Fatalf("late admit off: got %+v err=%v", h, err)
	}
	if _, err := store.CloseRoutedHold(ctx, RoutedCloseInput{HoldID: h.HoldID, PromptTokens: 0, CompletionTokens: 0, SettleReason: "completed", Now: now}); err != nil {
		t.Fatal(err)
	}

	// Late admit on: active, un-paced, non-revoked Pass admit reports nearest active cap remainder (1h = 6000) net of this hold's worst-case units (4000*0.25 + 1000 = 2000).
	store.SetRoutedLateAdmitEnabled(true)
	h, err = admitPassTest(t, store, cfg, "acct_po", "po-on", 4_000, 1_000, now)
	if err != nil || !h.PassApplied || !h.OfflineEligible {
		t.Fatalf("active Pass must be offline eligible: %+v err=%v", h, err)
	}
	if h.PassOfflineUnits != 4_000 || h.PassInputWeightPPM != 250_000 || h.PassCachedWeightPPM != 5_000 || h.PassMaxConcurrentSlots != 2 {
		t.Fatalf("unexpected Pass offline snapshot: %+v", h)
	}
	if _, err := store.CloseRoutedHold(ctx, RoutedCloseInput{HoldID: h.HoldID, PromptTokens: 4_000, CompletionTokens: 1_000, SettleReason: "completed", Now: now}); err != nil {
		t.Fatal(err)
	}
	// Used 2000 units (4000*0.25 + 1000). Make 24h cap smaller than 1h remaining to verify min() across windows.
	tight := cfg
	tight.Tiers.Pass.Rolling1hUnitsCap = 20_000
	tight.Tiers.Pass.Rolling24hUnitsCap = 4_500
	store.SetPassPlanConfig(tight)
	h, err = admitPassTest(t, store, tight, "acct_po", "po-24h", 2_000, 500, now)
	if err != nil || !h.OfflineEligible || h.PassOfflineUnits != 1_500 {
		t.Fatalf("expected 24h nearest-cap remainder 4500-2000-1000=1500, got %+v err=%v", h, err)
	}
	if _, err := store.CloseRoutedHold(ctx, RoutedCloseInput{HoldID: h.HoldID, SettleReason: "completed", Now: now}); err != nil {
		t.Fatal(err)
	}

	// Verify day-1 ramp cap becomes nearest when active and tightest.
	day1 := tight
	day1.Tiers.Pass.Rolling24hUnitsCap = 20_000
	day1.Tiers.Pass.Day1UnitsCap = 3_500
	store.SetPassPlanConfig(day1)
	if _, err := store.db.ExecContext(ctx, `UPDATE pass_subscriptions SET first_period_start_ms = ? WHERE account_id = 'acct_po'`, now.Add(-time.Hour).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	h, err = admitPassTest(t, store, day1, "acct_po", "po-day1", 2_000, 500, now)
	if err != nil || !h.OfflineEligible || h.PassOfflineUnits != 500 {
		t.Fatalf("expected day1 nearest-cap remainder 3500-2000-1000=500, got %+v err=%v", h, err)
	}
	if _, err := store.CloseRoutedHold(ctx, RoutedCloseInput{HoldID: h.HoldID, SettleReason: "completed", Now: now}); err != nil {
		t.Fatal(err)
	}

	// Soft-paced Pass admit must return offline_eligible=false.
	store.SetPassPlanConfig(cfg)
	if _, _, err := store.EscalatePassAbusePaceTier(ctx, "acct_po", PassAbusePaceSoft, now); err != nil {
		t.Fatal(err)
	}
	h, err = admitPassTest(t, store, cfg, "acct_po", "po-soft", 400, 100, now)
	if err != nil || !h.PassApplied || h.OfflineEligible || h.PassOfflineUnits != 0 {
		t.Fatalf("soft-paced Pass must not be offline eligible: %+v err=%v", h, err)
	}
	if _, err := store.CloseRoutedHold(ctx, RoutedCloseInput{HoldID: h.HoldID, SettleReason: "completed", Now: now}); err != nil {
		t.Fatal(err)
	}

	// Deep-paced Pass admit must return offline_eligible=false.
	if _, _, err := store.EscalatePassAbusePaceTier(ctx, "acct_po", PassAbusePaceDeep, now); err != nil {
		t.Fatal(err)
	}
	h, err = admitPassTest(t, store, cfg, "acct_po", "po-deep", 400, 100, now)
	if err != nil || !h.PassApplied || h.OfflineEligible || h.PassOfflineUnits != 0 {
		t.Fatalf("deep-paced Pass must not be offline eligible: %+v err=%v", h, err)
	}
	if _, err := store.CloseRoutedHold(ctx, RoutedCloseInput{HoldID: h.HoldID, SettleReason: "completed", Now: now}); err != nil {
		t.Fatal(err)
	}

	// Clear pacing, enable PAYG fallback, and exhaust 1h cap -> payg_fallback admit must be offline_eligible=false.
	if _, _, err := store.SetPassAbusePaceTier(ctx, "acct_po", PassAbusePaceNone, "clear for test", now); err != nil {
		t.Fatal(err)
	}
	if _, err := store.SetPassPaygFallback(ctx, "acct_po", true, now); err != nil {
		t.Fatal(err)
	}
	seedPrepaidAccount(t, store, "acct_po", 10_000_000)
	if err := store.withImmediateTx(ctx, func(conn *sql.Conn) error {
		return recordPassUsageTx(ctx, conn, cfg, "acct_po", PassTierStandard, now, 0, 0, 5_000)
	}); err != nil {
		t.Fatal(err)
	}
	h, err = admitPassTest(t, store, cfg, "acct_po", "po-payg-fb", 400, 100, now)
	if err != nil || h.PassApplied || h.OfflineEligible || h.BoundCredits <= 0 {
		t.Fatalf("PAYG-fallback admit must bill prepaid with offline_eligible=false: %+v err=%v", h, err)
	}

	// Revoked subscription: non-active status never returns offline_eligible=true.
	mintPassForOfflineTest(t, store, cfg, "acct_po_rev", "sub_po_rev", PassTierStandard, now)
	if _, err := store.db.ExecContext(ctx, `UPDATE pass_subscriptions SET status = 'revoked' WHERE account_id = 'acct_po_rev'`); err != nil {
		t.Fatal(err)
	}
	seedPrepaidAccount(t, store, "acct_po_rev", 10_000_000)
	h, err = admitPassTest(t, store, cfg, "acct_po_rev", "po-rev", 400, 100, now)
	if err != nil || h.PassApplied {
		t.Fatalf("revoked Pass must not apply Pass: %+v err=%v", h, err)
	}

	// past_due subscription still applies Pass online, but must not advertise offline_eligible=true.
	mintPassForOfflineTest(t, store, cfg, "acct_po_pd", "sub_po_pd", PassTierStandard, now)
	if _, err := store.db.ExecContext(ctx, `UPDATE pass_subscriptions SET status = 'past_due' WHERE account_id = 'acct_po_pd'`); err != nil {
		t.Fatal(err)
	}
	h, err = admitPassTest(t, store, cfg, "acct_po_pd", "po-pd", 400, 100, now)
	if err != nil || !h.PassApplied || h.OfflineEligible {
		t.Fatalf("past_due Pass must not be offline eligible: %+v err=%v", h, err)
	}
}

func TestPassLateAdmitIdempotentBookingAndEdgeCases(t *testing.T) {
	store, cfg := openPassTestStore(t)
	cfg.Tiers.PassPlus.FairUseInputWeightPPM = 250_000
	cfg.Tiers.PassPlus.FairUseCachedWeightPPM = 5_000
	cfg.Tiers.PassPlus.UnitsPerPeriod = 5_000
	store.SetPassPlanConfig(cfg)
	store.SetRoutedLateAdmitEnabled(true)
	ctx := context.Background()
	obs := &recordingRoutedObserver{}
	store.SetRoutedBillingObserver(obs)
	now := time.Date(2026, 12, 30, 14, 15, 0, 0, time.UTC)

	mintPassForOfflineTest(t, store, cfg, "acct_pl", "sub_pl", PassTierPlus, now)
	seedPrepaidAccount(t, store, "acct_pl", 1_000_000)
	balBefore, err := store.PrepaidBalanceFor(ctx, "acct_pl")
	if err != nil {
		t.Fatal(err)
	}

	// Reject non-zero bound for offline_class pass.
	badBound := passLateAdmission("acct_pl", "pl-bad", lateHoldID(91), cfg.Model, now.Add(time.Minute), now)
	badBound.OfflineBoundCredits = 50
	if _, err := store.LateAdmitRoutedHold(ctx, badBound); !errors.Is(err, ErrRoutedInvalid) {
		t.Fatalf("pass late admit with non-zero bound: want ErrRoutedInvalid, got %v", err)
	}

	// Book a served offline Pass request whose servedAt is in the prior hour bucket.
	servedAt := time.Date(2026, 12, 30, 13, 55, 0, 0, time.UTC)
	lateNow := time.Date(2026, 12, 30, 14, 15, 0, 0, time.UTC)
	in := passLateAdmission("acct_pl", "pl-req-1", lateHoldID(101), cfg.Model, lateNow, servedAt)
	in.MaxPromptTokens, in.MaxOutputTokens = 4_000, 1_000
	h, err := store.LateAdmitRoutedHold(ctx, in)
	if err != nil {
		t.Fatalf("late admit pass: %v", err)
	}
	if !h.PassApplied || h.PassTier != PassTierPlus || h.BoundCredits != 0 || !h.Offline || h.OfflineClass != RoutedOfflineClassPass || obs.last() != RoutedLateAdmitOutcomeAdmitted {
		t.Fatalf("offline Pass hold: %+v outcome=%s", h, obs.last())
	}

	// Idempotent duplicate late-admit replay.
	again, err := store.LateAdmitRoutedHold(ctx, in)
	if err != nil || again.HoldID != h.HoldID || obs.last() != RoutedLateAdmitOutcomeReplayed {
		t.Fatalf("duplicate late admit: %+v err=%v outcome=%s", again, err, obs.last())
	}

	// Close books usage into servedAt's hour bucket (13:00 UTC) and settles at 0 credits.
	charge, err := store.CloseRoutedHold(ctx, RoutedCloseInput{
		HoldID: h.HoldID, PromptTokens: 4_000, CachedPromptTokens: 2_000, CompletionTokens: 1_000,
		SettleReason: "completed", Now: lateNow,
	})
	if err != nil {
		t.Fatalf("close offline Pass hold: %v", err)
	}
	if !charge.PassApplied || charge.GrossCredits != 0 {
		t.Fatalf("offline Pass charge must be pass_applied=true gross=0: %+v", charge)
	}
	// Duplicate close replay must return existing charge without double-booking pass_usage_hourly.
	charge2, err := store.CloseRoutedHold(ctx, RoutedCloseInput{
		HoldID: h.HoldID, PromptTokens: 4_000, CachedPromptTokens: 2_000, CompletionTokens: 1_000,
		SettleReason: "completed", Now: lateNow,
	})
	if err != nil || charge2.ChargeID != charge.ChargeID {
		t.Fatalf("duplicate close: %+v err=%v", charge2, err)
	}

	// Assert exact persisted row in pass_usage_hourly (bucketed at 13:00 UTC, not 14:00 UTC).
	wantBucket := unlimitedHourBucketMs(servedAt.UnixMilli())
	wantUnits := passFairUseUnits(cfg.Tiers.PassPlus, 4_000, 2_000, 1_000)
	var reqs, promptTok, cachedTok, compTok, units int64
	if err := store.db.QueryRowContext(ctx, `
SELECT requests, prompt_tokens, cached_prompt_tokens, completion_tokens, fair_use_units
  FROM pass_usage_hourly WHERE account_id = 'acct_pl' AND hour_bucket_ms = ?`, wantBucket).
		Scan(&reqs, &promptTok, &cachedTok, &compTok, &units); err != nil {
		t.Fatalf("read pass_usage_hourly: %v", err)
	}
	if reqs != 1 || promptTok != 4_000 || cachedTok != 2_000 || compTok != 1_000 || units != wantUnits {
		t.Fatalf("pass_usage_hourly = (reqs=%d p=%d c=%d o=%d u=%d), want (1 4000 2000 1000 %d)", reqs, promptTok, cachedTok, compTok, units, wantUnits)
	}
	var otherBucketRows int
	if err := store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM pass_usage_hourly WHERE account_id = 'acct_pl' AND hour_bucket_ms <> ?`, wantBucket).Scan(&otherBucketRows); err != nil || otherBucketRows != 0 {
		t.Fatalf("usage leaked into wrong hour bucket: %d err=%v", otherBucketRows, err)
	}

	// Verify prepaid balance never moved.
	balAfter, err := store.PrepaidBalanceFor(ctx, "acct_pl")
	if err != nil {
		t.Fatal(err)
	}
	if balAfter.Available() != balBefore.Available() {
		t.Fatalf("offline Pass request moved prepaid balance: %d -> %d", balBefore.Available(), balAfter.Available())
	}

	// Cap slightly exceeded during outage: late-admit still books the already-served request.
	if err := store.withImmediateTx(ctx, func(conn *sql.Conn) error {
		return recordPassUsageTx(ctx, conn, cfg, "acct_pl", PassTierPlus, servedAt, 0, 0, 5_000)
	}); err != nil {
		t.Fatal(err)
	}
	overCap := passLateAdmission("acct_pl", "pl-over-cap", lateHoldID(102), cfg.Model, lateNow, servedAt)
	hOver, err := store.LateAdmitRoutedHold(ctx, overCap)
	if err != nil || !hOver.PassApplied {
		t.Fatalf("already-served Pass request slightly over cap must still book: %+v err=%v", hOver, err)
	}
	if _, err := store.CloseRoutedHold(ctx, RoutedCloseInput{HoldID: hOver.HoldID, PromptTokens: 0, CompletionTokens: 300, SettleReason: "completed", Now: lateNow}); err != nil {
		t.Fatal(err)
	}
	var totalUnits int64
	if err := store.db.QueryRowContext(ctx, `SELECT fair_use_units FROM pass_usage_hourly WHERE account_id = 'acct_pl' AND hour_bucket_ms = ?`, wantBucket).Scan(&totalUnits); err != nil {
		t.Fatal(err)
	}
	if totalUnits != wantUnits+5_000+300 {
		t.Fatalf("totalUnits after over-cap booking = %d, want %d", totalUnits, wantUnits+5_000+300)
	}

	// Revoked during outage: late admit refuses with ErrRoutedLateAdmitNotEligible (no hold, no usage).
	if _, err := store.db.ExecContext(ctx, `UPDATE pass_subscriptions SET status = 'revoked' WHERE account_id = 'acct_pl'`); err != nil {
		t.Fatal(err)
	}
	revokedReq := passLateAdmission("acct_pl", "pl-revoked", lateHoldID(103), cfg.Model, lateNow, servedAt)
	if _, err := store.LateAdmitRoutedHold(ctx, revokedReq); !errors.Is(err, ErrRoutedLateAdmitNotEligible) {
		t.Fatalf("revoked during outage: want ErrRoutedLateAdmitNotEligible, got %v", err)
	}
	if _, found, err := store.LookupRoutedHold(ctx, lateHoldID(103)); err != nil || found {
		t.Fatalf("revoked late admit must not persist a hold: found=%v err=%v", found, err)
	}

	// No subscription: not eligible.
	seedPrepaidAccount(t, store, "acct_nopass", 1_000_000)
	if _, err := store.LateAdmitRoutedHold(ctx, passLateAdmission("acct_nopass", "pl-none", lateHoldID(104), cfg.Model, lateNow, servedAt)); !errors.Is(err, ErrRoutedLateAdmitNotEligible) {
		t.Fatalf("no pass subscription: want ErrRoutedLateAdmitNotEligible, got %v", err)
	}
}

func TestOfflinePassHoldsTakeNoLiveSlots(t *testing.T) {
	store, cfg := openPassTestStore(t)
	cfg.Tiers.Pass.MaxConcurrentSlots = 2
	store.SetPassPlanConfig(cfg)
	store.SetRoutedLateAdmitEnabled(true)
	ctx := context.Background()
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	mintPassForOfflineTest(t, store, cfg, "acct_pslots", "sub_pslots", PassTierStandard, now)

	// Open 3 offline Pass holds (exceeding max_concurrent_slots=2).
	for i := 1; i <= 3; i++ {
		in := passLateAdmission("acct_pslots", "pslots-off-"+lateHoldID(i), lateHoldID(i), cfg.Model, now.Add(time.Minute), now)
		if _, err := store.LateAdmitRoutedHold(ctx, in); err != nil {
			t.Fatalf("late admit %d: %v", i, err)
		}
	}
	// Live Pass request must still be admitted because offline holds are excluded from live slots.
	h, err := admitPassTest(t, store, cfg, "acct_pslots", "pslots-live", 100, 100, now.Add(time.Minute))
	if err != nil || !h.PassApplied {
		t.Fatalf("live Pass admit behind offline holds: %+v err=%v", h, err)
	}
}
