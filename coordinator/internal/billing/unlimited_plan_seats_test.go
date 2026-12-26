package billing

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/config"
)

const seatsCustomModel = "deepseek/deepseek-v4.1-flash-1214"

func subscribeAgentsForTest(t *testing.T, store *Store, account string, agents int, now time.Time) {
	t.Helper()
	seedAdditionalPrepaidDeposit(t, store, account, fmt.Sprintf("dep-%s-%d", account, now.UnixMilli()), UnlimitedPriceFor(agents), now)
	st, err := store.SubscribeUnlimitedAgents(context.Background(), account, agents, "", now)
	if err != nil || !st.Active || st.Agents != agents {
		t.Fatalf("subscribe %d agents: %+v %v", agents, st, err)
	}
}

func compatFloorForTest(t *testing.T, store *Store) int64 {
	t.Helper()
	var f int64
	if err := store.db.QueryRowContext(context.Background(), `SELECT COALESCE((SELECT contract FROM billing_compat_floor WHERE id = 1), 0)`).Scan(&f); err != nil {
		t.Fatal(err)
	}
	return f
}

func TestUnlimitedTwoAgentsDoubleSlotsAndAllowance(t *testing.T) {
	store := openTestBillingStore(t)
	cfg := config.DefaultUnlimitedPlanConfig()
	cfg.SalesEnabled = true
	cfg.Model = seatsCustomModel
	cfg.FairUseUnitsPerPeriod = 0
	cfg.FairUseUnitsPerDay = 500_000
	cfg.FairUseCachedWeightPPM = 5_000
	store.SetUnlimitedPlanConfig(cfg)

	ctx := context.Background()
	t0 := time.Date(2026, 12, 17, 9, 0, 0, 0, time.UTC)
	// Coordinator allows 2x gateway slots (= 10 * agents = 20 open holds) for
	// 2 seats; the 21st is refused. The daily allowance is off for this
	// account so only the open-hold ceiling can refuse.
	cfgSlots := cfg
	cfgSlots.FairUseUnitsPerDay = 0
	store.SetUnlimitedPlanConfig(cfgSlots)
	subscribeAgentsForTest(t, store, "acct_two_slots", 2, t0)
	slotHolds := make([]RoutedHold, 0, 2*2*UnlimitedSlotsPerSeat)
	for i := 0; i < 2*2*UnlimitedSlotsPerSeat; i++ {
		h, err := admitUnlimitedTest(t, store, "acct_two_slots", fmt.Sprintf("req_two_slots_%d", i), seatsCustomModel, t0)
		if err != nil || !h.UnlimitedApplied || h.UnlimitedAgents != 2 {
			t.Fatalf("slot hold %d: %+v %v", i, h, err)
		}
		slotHolds = append(slotHolds, h)
	}
	if len(slotHolds) != 20 {
		t.Fatalf("2 seats admitted %d open holds, want 20", len(slotHolds))
	}
	if _, err := admitUnlimitedTest(t, store, "acct_two_slots", "req_two_slots_over", seatsCustomModel, t0); !errors.Is(err, ErrUnlimitedSlotsBusy) {
		t.Fatalf("21st open hold: %v, want ErrUnlimitedSlotsBusy", err)
	}
	for _, h := range slotHolds {
		closeUnlimitedTest(t, store, h.HoldID, 0, 0, 0, t0)
	}
	store.SetUnlimitedPlanConfig(cfg)

	subscribeAgentsForTest(t, store, "acct_two", 2, t0)
	// admitUnlimitedTest worst-case = 200k*0.25 + 50k = 100k/hold -> 8 holds = 800k <= 1M daily allowance.
	holds := make([]RoutedHold, 0, 8)
	for i := 0; i < 8; i++ {
		h, err := admitUnlimitedTest(t, store, "acct_two", fmt.Sprintf("req_two_%d", i), seatsCustomModel, t0)
		if err != nil || !h.UnlimitedApplied || h.UnlimitedAgents != 2 {
			t.Fatalf("hold %d: %+v %v", i, h, err)
		}
		holds = append(holds, h)
	}
	for _, h := range holds {
		closeUnlimitedTest(t, store, h.HoldID, 200_000, 0, 50_000, t0.Add(time.Second))
	}
	st, err := store.GetUnlimitedStatus(ctx, "acct_two", t0.Add(2*time.Second))
	if err != nil || st.Agents != 2 || st.MaxConcurrentSlots != 2*UnlimitedSlotsPerSeat || st.FairUseUnitsPerDay != 1_000_000 || st.FairUseDailyExceeded || st.FairUseUnits != 800_000 {
		t.Fatalf("2-agent status: %+v %v", st, err)
	}
	// Exceeding the doubled 1_000_000 daily allowance flips to normal paid billing.
	hCap1, err := admitUnlimitedTest(t, store, "acct_two", "req_two_cap1", seatsCustomModel, t0.Add(2*time.Second))
	if err != nil || !hCap1.UnlimitedApplied {
		t.Fatalf("admit within 1M daily allowance (1): %+v %v", hCap1, err)
	}
	closeUnlimitedTest(t, store, hCap1.HoldID, 200_000, 0, 50_000, t0.Add(3*time.Second))
	hCap2, err := admitUnlimitedTest(t, store, "acct_two", "req_two_cap2", seatsCustomModel, t0.Add(3*time.Second))
	if err != nil || !hCap2.UnlimitedApplied {
		t.Fatalf("admit within 1M daily allowance (2): %+v %v", hCap2, err)
	}
	closeUnlimitedTest(t, store, hCap2.HoldID, 200_000, 0, 50_000, t0.Add(4*time.Second))
	seedAdditionalPrepaidDeposit(t, store, "acct_two", "dep-two-paid", 1_000_000, t0.Add(4*time.Second))
	hPaid, err := admitUnlimitedTest(t, store, "acct_two", "req_two_paid", seatsCustomModel, t0.Add(4*time.Second))
	if err != nil || hPaid.UnlimitedApplied || hPaid.BoundCredits <= 0 {
		t.Fatalf("post-daily-cap admit = %+v, err=%v; want paid fallback", hPaid, err)
	}
	// Open holds reserve worst-case headroom against the scaled daily cap: with settled == 0
	// and daily cap = 150_000 (75_000 * 2 seats), 1 open hold (100k) passes while a concurrent
	// 2nd hold (100k + 100k = 200k > 150k) falls back safely to normal paid billing.
	cfgOpen := cfg
	cfgOpen.FairUseUnitsPerDay = 75_000
	store.SetUnlimitedPlanConfig(cfgOpen)
	subscribeAgentsForTest(t, store, "acct_open", 2, t0)
	hOpen1, err := admitUnlimitedTest(t, store, "acct_open", "req_open_1", seatsCustomModel, t0)
	if err != nil || !hOpen1.UnlimitedApplied {
		t.Fatalf("first open hold within 150k cap = %+v %v", hOpen1, err)
	}
	seedAdditionalPrepaidDeposit(t, store, "acct_open", "dep-open-paid", 1_000_000, t0)
	hOpen2, err := admitUnlimitedTest(t, store, "acct_open", "req_open_2", seatsCustomModel, t0)
	if err != nil || hOpen2.UnlimitedApplied || hOpen2.BoundCredits <= 0 {
		t.Fatalf("2nd hold exceeding cap via reserved headroom = %+v, err=%v; want paid fallback", hOpen2, err)
	}
}

func TestUnlimitedAgentsRenewalAndCompatFloor(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 17, 9, 0, 0, 0, time.UTC)

	// (a) Plain open + migration leaves compat floor at 4 (< 12); floor-11 DB starts cleanly
	// and 1-seat legacy or normalized-alias subscribes keep floor == 11; 2-seat raises == 12.
	store1 := openTestBillingStore(t)
	if err := store1.ensureUnlimitedPlanTables(ctx); err != nil {
		t.Fatalf("plain open migration check: %v", err)
	}
	if f := compatFloorForTest(t, store1); f != billingCompatContractEvidenceRetention {
		t.Fatalf("plain open compat floor = %d, want %d", f, billingCompatContractEvidenceRetention)
	}
	if err := store1.recordBillingCompatFloorAt(ctx, billingCompatContractUnlimitedRevocation); err != nil {
		t.Fatal(err)
	}
	if err := store1.requireBillingCompatFloor(ctx); err != nil {
		t.Fatalf("floor 11 startup check: %v", err)
	}
	if err := store1.ensureUnlimitedPlanTables(ctx); err != nil {
		t.Fatalf("floor 11 migration check: %v", err)
	}
	enableUnlimitedSalesForTest(t, store1)
	subscribeAgentsForTest(t, store1, "acct_one", 1, t0)
	if f := compatFloorForTest(t, store1); f != billingCompatContractUnlimitedRevocation {
		t.Fatalf("1-seat legacy subscribe floor = %d, want %d", f, billingCompatContractUnlimitedRevocation)
	}
	aliasCfg := config.DefaultUnlimitedPlanConfig()
	aliasCfg.SalesEnabled = true
	aliasCfg.Model = "deepseek-v4.1-flash"
	store1.SetUnlimitedPlanConfig(aliasCfg)
	subscribeAgentsForTest(t, store1, "acct_alias", 1, t0)
	if f := compatFloorForTest(t, store1); f != billingCompatContractUnlimitedRevocation {
		t.Fatalf("1-seat normalized alias subscribe floor = %d, want %d", f, billingCompatContractUnlimitedRevocation)
	}
	enableUnlimitedSalesForTest(t, store1)
	subscribeAgentsForTest(t, store1, "acct_ren", 2, t0)
	if f := compatFloorForTest(t, store1); f != billingCompatContractUnlimitedAgents {
		t.Fatalf("2-seat subscribe floor = %d, want %d", f, billingCompatContractUnlimitedAgents)
	}
	if _, err := store1.SubscribeUnlimitedAgents(ctx, "acct_bad", UnlimitedMaxAgents+1, "", t0); !errors.Is(err, ErrPlanInvalidInput) {
		t.Fatalf("%d agents: %v, want ErrPlanInvalidInput", UnlimitedMaxAgents+1, err)
	}
	seedAdditionalPrepaidDeposit(t, store1, "acct_idem", "dep-idem", UnlimitedPriceFor(2), t0)
	if _, err := store1.SubscribeUnlimitedAgents(ctx, "acct_idem", 1, "k_seat", t0); err != nil {
		t.Fatal(err)
	}
	if _, err := store1.SubscribeUnlimitedAgents(ctx, "acct_idem", 2, "k_seat", t0); !errors.Is(err, ErrPlanIdempotencyConflict) {
		t.Fatalf("mismatched agents idempotency: %v, want ErrPlanIdempotencyConflict", err)
	}
	// Cross-tier idempotency key from deposit plans must conflict on unlimited subscribe.
	seedAdditionalPrepaidDeposit(t, store1, "acct_cross", "dep-cross", 50_000_000, t0)
	if _, err := store1.SubscribePlanWithIdempotency(ctx, "acct_cross", "starter", false, "k_cross", t0); err != nil {
		t.Fatal(err)
	}
	if _, err := store1.SubscribeUnlimitedAgents(ctx, "acct_cross", 1, "k_cross", t0); !errors.Is(err, ErrPlanIdempotencyConflict) {
		t.Fatalf("cross-tier idempotency conflict: %v, want ErrPlanIdempotencyConflict", err)
	}
	// Fail-closed compat check: a binary refuses a DB whose stored floor exceeds its contract.
	storeFail := openTestBillingStore(t)
	if _, err := storeFail.db.ExecContext(ctx, `UPDATE billing_compat_floor SET contract = ? WHERE id = 1`, billingCompatContract+1); err != nil {
		t.Fatal(err)
	}
	if err := storeFail.requireBillingCompatFloor(ctx); !errors.Is(err, ErrBillingCompatFloor) {
		t.Fatalf("requireBillingCompatFloor above contract = %v, want ErrBillingCompatFloor", err)
	}

	// (b) MaxActiveSubscribers counts distinct accounts (a 2-seat period uses 1 slot; renewal bypasses cap).
	storeCap := openTestBillingStore(t)
	capCfg := config.DefaultUnlimitedPlanConfig()
	capCfg.SalesEnabled = true
	capCfg.MaxActiveSubscribers = 1
	storeCap.SetUnlimitedPlanConfig(capCfg)
	subscribeAgentsForTest(t, storeCap, "acct_cap1", 2, t0)
	seedAdditionalPrepaidDeposit(t, storeCap, "acct_cap2", "dep-cap2", UnlimitedPriceFor(1), t0)
	if _, err := storeCap.SubscribeUnlimitedAgents(ctx, "acct_cap2", 1, "", t0); !errors.Is(err, ErrUnlimitedSoldOut) {
		t.Fatalf("distinct account past cap: %v, want ErrUnlimitedSoldOut", err)
	}
	capRenewAt := t0.Add(PlanDuration - 24*time.Hour)
	seedAdditionalPrepaidDeposit(t, storeCap, "acct_cap1", "dep-cap1-ren", UnlimitedPriceFor(2), capRenewAt)
	if st, err := storeCap.SubscribeUnlimited(ctx, "acct_cap1", "cap-ren-1", capRenewAt); err != nil || st.Agents != 2 {
		t.Fatalf("2-seat renewal past subscriber cap: %+v %v", st, err)
	}

	// (c) Fresh floor-11 store: SubscribeUnlimited (agents==0) renewing a 2-seat period raises floor == 12.
	storeRen2 := openTestBillingStore(t)
	if err := storeRen2.recordBillingCompatFloorAt(ctx, billingCompatContractUnlimitedRevocation); err != nil {
		t.Fatal(err)
	}
	enableUnlimitedSalesForTest(t, storeRen2)
	seedAdditionalPrepaidDeposit(t, storeRen2, "acct_seed2", "dep-seed2", UnlimitedPriceFor(2), t0)
	if _, err := storeRen2.db.ExecContext(ctx, `
INSERT INTO plan_fee_charges (account_id, tier, event_type, model, price_credits, agents, period_start_ms, period_end_ms, idempotency_key, created_at_utc)
VALUES ('acct_seed2', 'unlimited', 'subscribe', ?, ?, 2, ?, ?, 'seed2-k', ?)`,
		UnlimitedModel, UnlimitedPriceFor(2), t0.UnixMilli(), t0.Add(PlanDuration).UnixMilli(), t0.Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	if f := compatFloorForTest(t, storeRen2); f != billingCompatContractUnlimitedRevocation {
		t.Fatalf("pre-renewal floor = %d, want %d", f, billingCompatContractUnlimitedRevocation)
	}
	renew2At := t0.Add(PlanDuration - 24*time.Hour)
	seedAdditionalPrepaidDeposit(t, storeRen2, "acct_seed2", "dep-ren2", UnlimitedPriceFor(2), renew2At)
	stRen2, err := storeRen2.SubscribeUnlimited(ctx, "acct_seed2", "ren2-k", renew2At)
	if err != nil || stRen2.Agents != 2 {
		t.Fatalf("0-arg renewal of 2-seat row: %+v %v", stRen2, err)
	}
	var renAgents int
	var renPrice int64
	if err := storeRen2.db.QueryRowContext(ctx, `SELECT agents, price_credits FROM plan_fee_charges WHERE account_id = 'acct_seed2' ORDER BY id DESC LIMIT 1`).Scan(&renAgents, &renPrice); err != nil || renAgents != 2 || renPrice != UnlimitedPriceFor(2) {
		t.Fatalf("renewal row agents=%d price=%d err=%v", renAgents, renPrice, err)
	}
	if f := compatFloorForTest(t, storeRen2); f != billingCompatContractUnlimitedAgents {
		t.Fatalf("0-arg 2-seat renewal floor = %d, want %d", f, billingCompatContractUnlimitedAgents)
	}

	// (d) Fresh floor-11 store: custom-model renewal on 1 seat records new model and raises floor == 12.
	storeRenModel := openTestBillingStore(t)
	if err := storeRenModel.recordBillingCompatFloorAt(ctx, billingCompatContractUnlimitedRevocation); err != nil {
		t.Fatal(err)
	}
	enableUnlimitedSalesForTest(t, storeRenModel)
	subscribeAgentsForTest(t, storeRenModel, "acct_rmod", 1, t0)
	if f := compatFloorForTest(t, storeRenModel); f != billingCompatContractUnlimitedRevocation {
		t.Fatalf("pre-custom-renewal floor = %d, want %d", f, billingCompatContractUnlimitedRevocation)
	}
	modCfg := config.DefaultUnlimitedPlanConfig()
	modCfg.SalesEnabled = true
	modCfg.Model = seatsCustomModel
	storeRenModel.SetUnlimitedPlanConfig(modCfg)
	seedAdditionalPrepaidDeposit(t, storeRenModel, "acct_rmod", "dep-rmod-ren", UnlimitedPriceFor(1), renew2At)
	if _, err := storeRenModel.SubscribeUnlimited(ctx, "acct_rmod", "rmod-ren-k", renew2At); err != nil {
		t.Fatal(err)
	}
	var latestModel string
	if err := storeRenModel.db.QueryRowContext(ctx, `SELECT model FROM plan_fee_charges WHERE account_id = 'acct_rmod' ORDER BY id DESC LIMIT 1`).Scan(&latestModel); err != nil || latestModel != seatsCustomModel {
		t.Fatalf("custom renewal model=%q, want %q (err=%v)", latestModel, seatsCustomModel, err)
	}
	if f := compatFloorForTest(t, storeRenModel); f != billingCompatContractUnlimitedAgents {
		t.Fatalf("custom-model renewal floor = %d, want %d", f, billingCompatContractUnlimitedAgents)
	}
}

func TestUnlimitedMidPeriodModelChangeAndLegacyMigration(t *testing.T) {
	store := openTestBillingStore(t)
	ctx := context.Background()
	t0 := time.Date(2026, 12, 17, 9, 0, 0, 0, time.UTC)

	// (a) Concurrent legacy pre-agents table migration keeps 1 seat without raising floor.
	seedAdditionalPrepaidDeposit(t, store, "acct_legacy", "dep-legacy-init", UnlimitedPriceCredits, t0)
	if _, err := store.db.ExecContext(ctx, `
DROP TABLE plan_fee_charges;
CREATE TABLE plan_fee_charges (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    account_id TEXT NOT NULL,
    tier TEXT NOT NULL CHECK(tier = 'unlimited'),
    event_type TEXT NOT NULL CHECK(event_type IN ('subscribe','renew')),
    model TEXT NOT NULL,
    price_credits INTEGER NOT NULL CHECK(price_credits > 0),
    period_start_ms INTEGER NOT NULL CHECK(period_start_ms > 0),
    period_end_ms INTEGER NOT NULL CHECK(period_end_ms > period_start_ms),
    idempotency_key TEXT NOT NULL DEFAULT '',
    created_at_utc TEXT NOT NULL
);
INSERT INTO plan_fee_charges (account_id, tier, event_type, model, price_credits, period_start_ms, period_end_ms, idempotency_key, created_at_utc)
VALUES ('acct_legacy', 'unlimited', 'subscribe', ?, ?, ?, ?, 'legacy-1', ?)`,
		UnlimitedModel, UnlimitedPriceCredits, t0.UnixMilli(), t0.Add(PlanDuration).UnixMilli(), t0.Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	errs := make(chan error, 4)
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- store.ensureUnlimitedPlanTables(ctx)
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent legacy migration: %v", err)
		}
	}
	if f := compatFloorForTest(t, store); f != billingCompatContractEvidenceRetention {
		t.Fatalf("legacy migration compat floor = %d, want %d", f, billingCompatContractEvidenceRetention)
	}

	// (b) Mid-period SIGHUP model switch preserves legacy period coverage on UnlimitedModel
	// while billing both the new config model and other non-covered models as PAYG.
	cfg := config.DefaultUnlimitedPlanConfig()
	cfg.SalesEnabled = true
	cfg.Model = seatsCustomModel
	store.SetUnlimitedPlanConfig(cfg)

	st, err := store.GetUnlimitedStatus(ctx, "acct_legacy", t0.Add(time.Hour))
	if err != nil || !st.Active || st.Model != UnlimitedModel || st.Agents != 1 || st.MaxConcurrentSlots != UnlimitedSlotsPerSeat {
		t.Fatalf("legacy status after SIGHUP model change = %+v %v", st, err)
	}
	hOld, err := admitUnlimitedTest(t, store, "acct_legacy", "req_legacy_ok", UnlimitedModel, t0.Add(time.Hour))
	if err != nil || !hOld.UnlimitedApplied || hOld.BoundCredits != 0 {
		t.Fatalf("legacy model admit = %+v %v", hOld, err)
	}
	seedAdditionalPrepaidDeposit(t, store, "acct_legacy", "dep-legacy-payg", 2_000_000, t0.Add(time.Hour))
	hNewCfg, err := admitUnlimitedTest(t, store, "acct_legacy", "req_new_cfg_model", seatsCustomModel, t0.Add(time.Hour))
	if err != nil || hNewCfg.UnlimitedApplied || hNewCfg.BoundCredits <= 0 {
		t.Fatalf("new config model mid-period admit = %+v %v; want paid hold", hNewCfg, err)
	}
	hOther, err := admitUnlimitedTest(t, store, "acct_legacy", "req_other_model", "deepseek/deepseek-v4-pro", t0.Add(time.Hour))
	if err != nil || hOther.UnlimitedApplied || hOther.BoundCredits <= 0 {
		t.Fatalf("non-covered model admit = %+v %v; want paid hold", hOther, err)
	}
	// Renewal inside window adopts the new config model while charging 1 seat.
	renAt := t0.Add(PlanDuration - 24*time.Hour)
	seedAdditionalPrepaidDeposit(t, store, "acct_legacy", "dep-legacy-ren", UnlimitedPriceCredits, renAt)
	if _, err := store.SubscribeUnlimited(ctx, "acct_legacy", "legacy-ren-1", renAt); err != nil {
		t.Fatal(err)
	}
	var nextModel string
	var nextAgents int
	if err := store.db.QueryRowContext(ctx, `SELECT model, agents FROM plan_fee_charges WHERE account_id = 'acct_legacy' ORDER BY id DESC LIMIT 1`).Scan(&nextModel, &nextAgents); err != nil || nextModel != seatsCustomModel || nextAgents != 1 {
		t.Fatalf("renewed legacy model=%q agents=%d err=%v", nextModel, nextAgents, err)
	}
}

func TestUnlimitedFiveSeatMigrationAndCompatFloor(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)

	// (a) Widening legacy CHECK(agents IN (1,2)) on both tables must not bump compat floor on startup.
	sMig := openTestBillingStore(t)
	if err := sMig.recordBillingCompatFloorAt(ctx, billingCompatContractVoiceMedia); err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		`DROP TABLE plan_fee_charges`,
		`CREATE TABLE plan_fee_charges (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			account_id TEXT NOT NULL,
			tier TEXT NOT NULL CHECK(tier = 'unlimited'),
			event_type TEXT NOT NULL CHECK(event_type IN ('subscribe','renew')),
			model TEXT NOT NULL,
			price_credits INTEGER NOT NULL CHECK(price_credits > 0),
			agents INTEGER NOT NULL DEFAULT 1 CHECK(agents IN (1,2)),
			funding TEXT NOT NULL DEFAULT 'balance' CHECK(funding IN ('balance','stripe_subscription')),
			period_start_ms INTEGER NOT NULL CHECK(period_start_ms > 0),
			period_end_ms INTEGER NOT NULL CHECK(period_end_ms > period_start_ms),
			idempotency_key TEXT NOT NULL DEFAULT '',
			created_at_utc TEXT NOT NULL
		)`,
		`DROP TABLE unlimited_subscriptions`,
		`CREATE TABLE unlimited_subscriptions (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			account_id TEXT NOT NULL,
			stripe_subscription_id TEXT NOT NULL UNIQUE,
			stripe_customer_id TEXT NOT NULL DEFAULT '',
			mode TEXT NOT NULL CHECK(mode IN ('trial','monthly','annual')),
			agents INTEGER NOT NULL CHECK(agents IN (1,2)),
			status TEXT NOT NULL CHECK(status IN ('incomplete','trialing','active','past_due','canceled','unpaid','paused')),
			trial_end_ms INTEGER NOT NULL DEFAULT 0,
			current_period_start_ms INTEGER NOT NULL DEFAULT 0,
			current_period_end_ms INTEGER NOT NULL DEFAULT 0,
			cancel_at_period_end INTEGER NOT NULL DEFAULT 0 CHECK(cancel_at_period_end IN (0,1)),
			cancel_requested_at_ms INTEGER NOT NULL DEFAULT 0,
			canceled_at_ms INTEGER NOT NULL DEFAULT 0,
			attribution_src TEXT NOT NULL DEFAULT '',
			referral_code TEXT NOT NULL DEFAULT '',
			created_at_utc TEXT NOT NULL,
			updated_at_utc TEXT NOT NULL
		)`,
	} {
		if _, err := sMig.db.ExecContext(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	if err := sMig.ensureUnlimitedPlanTables(ctx); err != nil {
		t.Fatalf("widening migration failed: %v", err)
	}
	if f := compatFloorForTest(t, sMig); f != billingCompatContractVoiceMedia {
		t.Fatalf("startup CHECK widening bumped compat floor to %d, want %d", f, billingCompatContractVoiceMedia)
	}
	wantCheck := fmt.Sprintf("CHECK(agents BETWEEN 1 AND %d)", UnlimitedMaxAgents)
	if unlimitedAgentsCheckV2 != wantCheck {
		t.Fatalf("unlimitedAgentsCheckV2 = %q, want %q", unlimitedAgentsCheckV2, wantCheck)
	}
	for _, tbl := range []string{"plan_fee_charges", "unlimited_subscriptions"} {
		var ddl string
		if err := sMig.db.QueryRowContext(ctx, `SELECT sql FROM sqlite_master WHERE type='table' AND name=?`, tbl).Scan(&ddl); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(ddl, wantCheck) || strings.Contains(ddl, "CHECK(agents IN (1,2))") {
			t.Fatalf("%s CHECK not widened: %s", tbl, ddl)
		}
	}
	if _, err := sMig.db.ExecContext(ctx, `INSERT INTO plan_fee_charges(account_id, tier, event_type, model, price_credits, agents, funding, period_start_ms, period_end_ms, idempotency_key, created_at_utc) VALUES ('acct_chk', 'unlimited', 'subscribe', 'm', 1, 6, 'balance', 1, 2, 'k-chk-6', '2026-12-23T00:00:00Z')`); err == nil {
		t.Fatalf("expected plan_fee_charges CHECK to reject agents=6")
	}
	if _, err := sMig.db.ExecContext(ctx, `INSERT INTO unlimited_subscriptions(account_id, stripe_subscription_id, mode, agents, status, created_at_utc, updated_at_utc) VALUES ('acct_chk', 'sub_chk_6', 'monthly', 6, 'active', '2026-12-23T00:00:00Z', '2026-12-23T00:00:00Z')`); err == nil {
		t.Fatalf("expected unlimited_subscriptions CHECK to reject agents=6")
	}

	// (b) Writing 2 seats stays at compat floor 18; writing 5 seats raises floor to 19.
	cfg := config.DefaultUnlimitedPlanConfig()
	cfg.SalesEnabled = true
	cfg.RevocationEnabled = true
	sMig.SetUnlimitedPlanConfig(cfg)
	seedAdditionalPrepaidDeposit(t, sMig, "acct_two_ok", "dep-two-ok", UnlimitedPriceFor(2), t0)
	if _, err := sMig.SubscribeUnlimitedAgents(ctx, "acct_two_ok", 2, "k-two", t0); err != nil {
		t.Fatalf("2-seat subscribe: %v", err)
	}
	if f := compatFloorForTest(t, sMig); f != billingCompatContractVoiceMedia {
		t.Fatalf("2-seat subscribe bumped floor to %d, want %d", f, billingCompatContractVoiceMedia)
	}
	if _, err := sMig.SubscribeUnlimitedAgents(ctx, "acct_five_nofund", 5, "k-five-fail", t0); !errors.Is(err, ErrPlanInsufficientDeposit) {
		t.Fatalf("unfunded 5-seat err = %v", err)
	}
	if f := compatFloorForTest(t, sMig); f != billingCompatContractVoiceMedia {
		t.Fatalf("failed 5-seat subscribe bumped floor to %d", f)
	}
	seedAdditionalPrepaidDeposit(t, sMig, "acct_five_bal", "dep-five-bal", UnlimitedPriceFor(5), t0)
	stFive, err := sMig.SubscribeUnlimitedAgents(ctx, "acct_five_bal", 5, "k-five", t0)
	if err != nil || stFive.Agents != 5 || stFive.MaxConcurrentSlots != UnlimitedMaxConcurrentSlots || UnlimitedMaxConcurrentSlots != 25 {
		t.Fatalf("5-seat subscribe = %+v, %v", stFive, err)
	}
	if f := compatFloorForTest(t, sMig); f != billingCompatContractUnlimitedMultiSeat {
		t.Fatalf("5-seat balance subscribe floor = %d, want %d", f, billingCompatContractUnlimitedMultiSeat)
	}
	sCust := openTestBillingStore(t)
	cCfg := cfg
	cCfg.Model = seatsCustomModel
	sCust.SetUnlimitedPlanConfig(cCfg)
	subscribeAgentsForTest(t, sCust, "acct_c5", 5, t0)
	if f := compatFloorForTest(t, sCust); f != billingCompatContractUnlimitedMultiSeat {
		t.Fatalf("custom+5 floor=%d", f)
	}

	// (c) Stripe upsert insert/conflict, status update (BETWEEN 1 AND ?), initial invoice, and seat upgrade all record floor 19.
	pEnd := t0.Add(PlanDuration).UnixMilli()
	open18 := func() *Store {
		s := openTestBillingStore(t)
		s.SetUnlimitedPlanConfig(cfg)
		if err := s.recordBillingCompatFloorAt(ctx, billingCompatContractVoiceMedia); err != nil {
			t.Fatal(err)
		}
		return s
	}
	subW := func(acct, id string, ag int) UnlimitedSubscriptionWrite {
		return UnlimitedSubscriptionWrite{AccountID: acct, StripeSubscriptionID: id, StripeCustomerID: "c_" + id, Mode: "monthly", Agents: ag, Status: "active", PeriodStartMs: t0.UnixMilli(), PeriodEndMs: pEnd}
	}
	invIn := func(inv, sub, acct string, cents int64, ag int, reason string) UnlimitedInvoiceInput {
		return UnlimitedInvoiceInput{InvoiceID: inv, SubscriptionID: sub, AccountID: acct, CustomerID: "c_" + sub, PaymentIntentID: "pi_" + inv, AmountCents: cents, Agents: ag, SubStatus: "active", CheckoutMode: "monthly", BillingReason: reason, PeriodStartMs: t0.UnixMilli(), PeriodEndMs: pEnd, CardFingerprint: "fp_" + acct}
	}
	sUp := open18()
	if err := sUp.UpsertUnlimitedSubscription(ctx, subW("acct_up_ins", "sub_up_ins", 5), t0); err != nil {
		t.Fatal(err)
	}
	if f := compatFloorForTest(t, sUp); f != billingCompatContractUnlimitedMultiSeat {
		t.Fatalf("upsert ins floor=%d", f)
	}
	sConf := open18()
	if err := sConf.UpsertUnlimitedSubscription(ctx, subW("acct_up_upd", "sub_up_upd", 2), t0); err != nil {
		t.Fatal(err)
	}
	if f := compatFloorForTest(t, sConf); f != billingCompatContractVoiceMedia {
		t.Fatalf("2-seat upsert floor=%d", f)
	}
	if err := sConf.UpsertUnlimitedSubscription(ctx, subW("acct_up_upd", "sub_up_upd", 4), t0.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if f := compatFloorForTest(t, sConf); f != billingCompatContractUnlimitedMultiSeat {
		t.Fatalf("4-seat conflict floor=%d", f)
	}
	sStat := open18()
	if err := sStat.SetUnlimitedSubscriptionStatusAt(ctx, "sub_missing", "active", false, t0.UnixMilli(), pEnd, 0, 5, 0, t0.UnixMilli(), t0); !errors.Is(err, ErrUnlimitedSubscriptionNotFound) || compatFloorForTest(t, sStat) != billingCompatContractVoiceMedia {
		t.Fatalf("missing sub leaked floor=%d", compatFloorForTest(t, sStat))
	}
	if err := sStat.UpsertUnlimitedSubscription(ctx, subW("acct_stat5", "sub_stat5", 2), t0); err != nil {
		t.Fatal(err)
	}
	if err := sStat.SetUnlimitedSubscriptionStatusAt(ctx, "sub_stat5", "active", false, t0.UnixMilli(), pEnd, 0, 5, 0, t0.UnixMilli(), t0.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	var gotAgents int
	if err := sStat.db.QueryRowContext(ctx, `SELECT agents FROM unlimited_subscriptions WHERE stripe_subscription_id='sub_stat5'`).Scan(&gotAgents); err != nil || gotAgents != 5 || compatFloorForTest(t, sStat) != billingCompatContractUnlimitedMultiSeat {
		t.Fatalf("status5 agents=%d err=%v floor=%d", gotAgents, err, compatFloorForTest(t, sStat))
	}
	sInv := open18()
	if st, err := sInv.MintUnlimitedSubscriptionInvoice(ctx, invIn("in_five_1", "sub_five_1", "acct_inv5", UnlimitedMonthlyCentsPerSeat*5, 5, "subscription_create"), t0); err != nil || st.Agents != 5 || st.MaxConcurrentSlots != 25 || compatFloorForTest(t, sInv) != billingCompatContractUnlimitedMultiSeat {
		t.Fatalf("inv5=%+v err=%v floor=%d", st, err, compatFloorForTest(t, sInv))
	}
	sSeat := open18()
	if _, err := sSeat.MintUnlimitedSubscriptionInvoice(ctx, invIn("in_base_2", "sub_seat_5", "acct_seat5", UnlimitedMonthlyCentsPerSeat*2, 2, "subscription_create"), t0); err != nil || compatFloorForTest(t, sSeat) != billingCompatContractVoiceMedia {
		t.Fatalf("inv2 err=%v floor=%d", err, compatFloorForTest(t, sSeat))
	}
	if st, err := sSeat.MintUnlimitedSeatInvoice(ctx, invIn("in_seat_5", "sub_seat_5", "acct_seat5", UnlimitedMonthlyCentsPerSeat*3, 5, "subscription_update"), t0.Add(time.Minute)); err != nil || st.Agents != 5 || st.MaxConcurrentSlots != 25 || compatFloorForTest(t, sSeat) != billingCompatContractUnlimitedMultiSeat {
		t.Fatalf("seat5=%+v err=%v floor=%d", st, err, compatFloorForTest(t, sSeat))
	}
	// (d) Reject agents == 6 everywhere and keep trial restricted to 1 seat.
	if _, err := sMig.SubscribeUnlimitedAgents(ctx, "acct_six", 6, "k-six", t0); !errors.Is(err, ErrPlanInvalidInput) {
		t.Fatalf("sub(6)=%v", err)
	}
	if _, err := sMig.UnlimitedCheckoutPrecheck(ctx, "acct_six", UnlimitedModeMonthly, 6, t0); !errors.Is(err, ErrPlanInvalidInput) {
		t.Fatalf("pre(6)=%v", err)
	}
	if _, err := sMig.UnlimitedCheckoutPrecheck(ctx, "acct_six", UnlimitedModeTrial, 2, t0); !errors.Is(err, ErrPlanInvalidInput) {
		t.Fatalf("pre(trial,2)=%v", err)
	}
	if _, ok := ClassifyUnlimitedInvoice(UnlimitedMonthlyCentsPerSeat*6, 6, "active", "monthly"); ok {
		t.Fatal("classify(6)")
	}
	if _, err := sInv.MintUnlimitedSubscriptionInvoice(ctx, invIn("in_six", "sub_six", "acct_six", UnlimitedMonthlyCentsPerSeat*6, 6, "subscription_create"), t0); !errors.Is(err, ErrPlanInvalidInput) {
		t.Fatalf("inv(6)=%v", err)
	}
	if _, err := sSeat.MintUnlimitedSeatInvoice(ctx, invIn("in_seat_6", "sub_seat_5", "acct_seat5", UnlimitedMonthlyCentsPerSeat, 6, "subscription_update"), t0.Add(2*time.Minute)); !errors.Is(err, ErrPlanInvalidInput) {
		t.Fatalf("seat(6)=%v", err)
	}
	if err := sUp.UpsertUnlimitedSubscription(ctx, subW("acct_six", "sub_six", 6), t0); !errors.Is(err, ErrPlanInvalidInput) {
		t.Fatalf("upsert(6)=%v", err)
	}
	if err := sStat.SetUnlimitedSubscriptionStatusAt(ctx, "sub_stat5", "active", false, t0.UnixMilli(), pEnd, 0, 6, 0, t0.UnixMilli(), t0.Add(2*time.Minute)); !errors.Is(err, ErrPlanInvalidInput) {
		t.Fatalf("status(6)=%v", err)
	}
}
