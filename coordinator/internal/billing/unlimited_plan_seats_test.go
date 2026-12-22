package billing

import (
	"context"
	"errors"
	"fmt"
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
	subscribeAgentsForTest(t, store, "acct_two", 2, t0)

	// Coordinator allows 2x gateway slots (= 4 * agents = 8 holds) for 2 seats.
	// admitUnlimitedTest worst-case = 200k*0.25 + 50k = 100k/hold -> 800k <= 1M daily allowance.
	holds := make([]RoutedHold, 0, UnlimitedSlotsPerSeat*2*2)
	for i := 0; i < UnlimitedSlotsPerSeat*2*2; i++ {
		h, err := admitUnlimitedTest(t, store, "acct_two", fmt.Sprintf("req_two_%d", i), seatsCustomModel, t0)
		if err != nil || !h.UnlimitedApplied || h.UnlimitedAgents != 2 {
			t.Fatalf("hold %d: %+v %v", i, h, err)
		}
		holds = append(holds, h)
	}
	if _, err := admitUnlimitedTest(t, store, "acct_two", "req_two_over", seatsCustomModel, t0); !errors.Is(err, ErrUnlimitedSlotsBusy) {
		t.Fatalf("9th open hold: %v, want ErrUnlimitedSlotsBusy", err)
	}
	for _, h := range holds {
		closeUnlimitedTest(t, store, h.HoldID, 200_000, 0, 50_000, t0.Add(time.Second))
	}
	st, err := store.GetUnlimitedStatus(ctx, "acct_two", t0.Add(2*time.Second))
	if err != nil || st.Agents != 2 || st.MaxConcurrentSlots != 4 || st.FairUseUnitsPerDay != 1_000_000 || st.FairUseDailyExceeded || st.FairUseUnits != 800_000 {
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
	if _, err := store1.SubscribeUnlimitedAgents(ctx, "acct_bad", 3, "", t0); !errors.Is(err, ErrPlanInvalidInput) {
		t.Fatalf("3 agents: %v, want ErrPlanInvalidInput", err)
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
	if err != nil || !st.Active || st.Model != UnlimitedModel || st.Agents != 1 || st.MaxConcurrentSlots != 2 {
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
