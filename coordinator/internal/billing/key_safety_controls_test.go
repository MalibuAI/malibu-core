package billing

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"
)

func TestKeyAllowedModelsNormalizationAndAdmission(t *testing.T) {
	ctx := context.Background()
	store := openTestBillingStore(t)
	now := time.Date(2026, 4, 17, 12, 0, 0, 0, time.UTC)

	// Alias normalization + deduplication via NormalizeModelKey / PublicModelIDFor.
	norm, err := NormalizeAllowedModels([]string{
		"malibu/deepseek-v4-flash",
		"deepseek/deepseek-v4-flash",
		"deepseek-v4-flash",
		"zai-org/glm-5.3-uncensored",
	})
	if err != nil {
		t.Fatalf("NormalizeAllowedModels: %v", err)
	}
	want := []string{"deepseek-v4-flash", "glm-5.3-uncensored"}
	if !slices.Equal(norm, want) {
		t.Fatalf("normalized = %v, want %v", norm, want)
	}

	// Max 50 cap and invalid entries rejected.
	tooMany := make([]string, MaxKeyAllowedModels+1)
	for i := range tooMany {
		tooMany[i] = fmt.Sprintf("model-%d", i)
	}
	if _, err := NormalizeAllowedModels(tooMany); !errors.Is(err, ErrKeyAllowedModelsInvalid) {
		t.Fatalf("expected ErrKeyAllowedModelsInvalid for >50 models, got %v", err)
	}
	if _, err := NormalizeAllowedModels([]string{"   "}); !errors.Is(err, ErrKeyAllowedModelsInvalid) {
		t.Fatalf("expected ErrKeyAllowedModelsInvalid for blank model, got %v", err)
	}

	// Fund account and set allowed_models on key_scoped.
	creditPrepaidTestAccount(t, store, "acct_scope", 5_000_000, now)
	kb, _, err := store.UpdateKeyBudget(ctx, "acct_scope", "key_scoped", KeyBudgetUpdate{
		SetAllowedModels: true,
		AllowedModels:    []string{"malibu/deepseek/deepseek-v4-flash"},
	}, nil, now)
	if err != nil {
		t.Fatalf("UpdateKeyBudget: %v", err)
	}
	if !slices.Equal(kb.AllowedModels, []string{"deepseek-v4-flash"}) {
		t.Fatalf("stored allowed_models = %v", kb.AllowedModels)
	}

	// Disallowed model fails closed without writing a hold.
	dec, err := store.AdmitPrepaidForKey(ctx, "acct_scope", "req-denied", "qwen3-32b", "key_scoped", 100, true, now)
	if err != nil {
		t.Fatalf("AdmitPrepaidForKey denied: %v", err)
	}
	if !dec.KeyModelDenied || dec.Held {
		t.Fatalf("expected KeyModelDenied=true Held=false, got %+v", dec)
	}
	bal, err := store.PrepaidBalanceFor(ctx, "acct_scope")
	if err != nil || bal.HeldCredits != 0 {
		t.Fatalf("denied request must not write hold: bal=%+v err=%v", bal, err)
	}

	// Allowed model via alias succeeds.
	dec, err = store.AdmitPrepaidForKey(ctx, "acct_scope", "req-ok", "deepseek/deepseek-v4-flash", "key_scoped", 100, true, now)
	if err != nil || !dec.Held {
		t.Fatalf("expected Held=true for aliased allowed model, got %+v err=%v", dec, err)
	}

	// Routed hold admission also enforces allowed_models defense-in-depth.
	_, err = store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
		AccountID:           "acct_scope",
		RequestID:           "req-routed-denied",
		Model:               "qwen3-32b",
		NormalizedModel:     "qwen3-32b",
		Funding:             RoutedFundingPrepaid,
		KeyID:               "key_scoped",
		MaxPromptTokens:     100,
		MaxOutputTokens:     100,
		PromptRatePerMtok:   1000,
		CompletionRateMtok:  1000,
		GlobalMultiplierPPM: 1_000_000,
		Now:                 now,
	})
	if !errors.Is(err, ErrKeyModelNotAllowed) {
		t.Fatalf("expected ErrKeyModelNotAllowed on routed admit, got %v", err)
	}
}

func TestKeyBudgetUTCRolloverAtomicity(t *testing.T) {
	ctx := context.Background()
	store := openTestBillingStore(t)
	creditPrepaidTestAccount(t, store, "acct_roll", 10_000_000, time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))

	// 1. Daily rollover.
	day1 := time.Date(2026, 4, 17, 23, 59, 0, 0, time.UTC)
	day2 := time.Date(2026, 4, 18, 0, 0, 0, 0, time.UTC)
	cap100 := int64(100)
	kb, _, err := store.UpdateKeyBudget(ctx, "acct_roll", "key_daily", KeyBudgetUpdate{
		SetBudgetCredits:  true,
		BudgetCredits:     &cap100,
		SetBudgetInterval: true,
		BudgetInterval:    BudgetIntervalDaily,
	}, nil, day1)
	if err != nil {
		t.Fatalf("set daily budget: %v", err)
	}
	if kb.BudgetPeriodStart != "2026-04-17T00:00:00Z" {
		t.Fatalf("day1 period start = %q", kb.BudgetPeriodStart)
	}

	// Spend full $100 cap on day 1 and close+charge it so no open hold remains.
	dec, err := store.AdmitPrepaidForKey(ctx, "acct_roll", "d1-req1", "m", "key_daily", 100, true, day1)
	if err != nil || !dec.Held {
		t.Fatalf("day1 admit1: %+v %v", dec, err)
	}
	if err := store.ClosePrepaidHold(ctx, "acct_roll", "d1-req1", day1); err != nil {
		t.Fatalf("close d1-req1: %v", err)
	}
	if _, err := store.db.ExecContext(ctx, `UPDATE prepaid_holds SET status = 'charged', charged_credits = 100, bound_credits = 0 WHERE account_id = 'acct_roll' AND request_id = 'd1-req1'`); err != nil {
		t.Fatalf("settle d1-req1: %v", err)
	}

	// Second request on day 1 is refused.
	dec, err = store.AdmitPrepaidForKey(ctx, "acct_roll", "d1-req2", "m", "key_daily", 10, true, day1.Add(30*time.Second))
	if err != nil || !dec.KeyBudgetShort {
		t.Fatalf("day1 admit2 should exceed budget: %+v %v", dec, err)
	}

	// At day 2 00:00:00Z, rollover resets spent atomically inside admission!
	dec, err = store.AdmitPrepaidForKey(ctx, "acct_roll", "d2-req1", "m", "key_daily", 80, true, day2)
	if err != nil || !dec.Held {
		t.Fatalf("day2 admit1 after rollover should succeed: %+v %v", dec, err)
	}
	all, err := store.KeyBudgetsAt(ctx, "acct_roll", day2)
	if err != nil || len(all) != 1 || all[0].SpentCredits != 80 || all[0].BudgetPeriodStart != "2026-04-18T00:00:00Z" {
		t.Fatalf("day2 budgets = %+v err=%v", all, err)
	}

	// 2. Weekly rollover (Monday 00:00 UTC).
	sun := time.Date(2026, 4, 19, 23, 59, 59, 0, time.UTC) // Sunday
	mon := time.Date(2026, 4, 20, 0, 0, 0, 0, time.UTC)    // Monday
	if got := BudgetPeriodStart(BudgetIntervalWeekly, sun); got != "2026-04-13T00:00:00Z" {
		t.Fatalf("sunday weekly period = %q, want 2026-04-13T00:00:00Z", got)
	}
	if got := BudgetPeriodStart(BudgetIntervalWeekly, mon); got != "2026-04-20T00:00:00Z" {
		t.Fatalf("monday weekly period = %q, want 2026-04-20T00:00:00Z", got)
	}

	// 3. Monthly rollover (1st of month 00:00 UTC).
	jan31 := time.Date(2026, 1, 31, 23, 59, 59, 0, time.UTC)
	feb01 := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	if got := BudgetPeriodStart(BudgetIntervalMonthly, jan31); got != "2026-01-01T00:00:00Z" {
		t.Fatalf("jan31 monthly period = %q", got)
	}
	if got := BudgetPeriodStart(BudgetIntervalMonthly, feb01); got != "2026-02-01T00:00:00Z" {
		t.Fatalf("feb01 monthly period = %q", got)
	}
}

func TestKeySpendAlertEnqueueAndOncePerPeriodDeduplication(t *testing.T) {
	ctx := context.Background()
	store := openTestBillingStore(t)
	day1 := time.Date(2026, 4, 17, 10, 0, 0, 0, time.UTC)
	day2 := time.Date(2026, 4, 18, 0, 0, 1, 0, time.UTC)
	creditPrepaidTestAccount(t, store, "acct_alert", 10_000_000, day1)

	cap1000 := int64(1000)
	var notified int
	store.SetKeySpendAlertNotifier(func() { notified++ })

	_, sec, err := store.UpdateKeyBudget(ctx, "acct_alert", "key_a", KeyBudgetUpdate{
		SetBudgetCredits:        true,
		BudgetCredits:           &cap1000,
		SetBudgetInterval:       true,
		BudgetInterval:          BudgetIntervalDaily,
		SetSpendAlertWebhookURL: true,
		SpendAlertWebhookURL:    "https://hooks.example.com/key-spend",
		SetSpendAlertThresholds: true,
		SpendAlertThresholdsPct: []int{80, 100},
	}, func() (string, error) { return "whsec_test_secret_123", nil }, day1)
	if err != nil || sec != "whsec_test_secret_123" {
		t.Fatalf("UpdateKeyBudget: sec=%q err=%v", sec, err)
	}

	// 799/1000 -> below 80%, no alerts.
	if dec, err := store.AdmitPrepaidForKey(ctx, "acct_alert", "r1", "m", "key_a", 799, true, day1); err != nil || !dec.Held {
		t.Fatalf("r1: %+v %v", dec, err)
	}
	pending, err := store.PendingKeySpendAlerts(ctx, 10, day1)
	if err != nil || len(pending) != 0 {
		t.Fatalf("expected 0 alerts at 79.9%%, got %+v err=%v", pending, err)
	}

	// +1 -> 800/1000 (80%) -> 1 alert enqueued.
	if dec, err := store.AdmitPrepaidForKey(ctx, "acct_alert", "r2", "m", "key_a", 1, true, day1); err != nil || !dec.Held {
		t.Fatalf("r2: %+v %v", dec, err)
	}
	pending, err = store.PendingKeySpendAlerts(ctx, 10, day1)
	if err != nil || len(pending) != 1 || pending[0].ThresholdPct != 80 || pending[0].BudgetPeriodStart != "2026-04-17T00:00:00Z" {
		t.Fatalf("expected 1 alert at 80%%, got %+v err=%v", pending, err)
	}
	if notified != 1 {
		t.Fatalf("notified = %d, want 1", notified)
	}

	// +50 -> 850/1000 -> 80% must NOT fire again in the same period!
	if dec, err := store.AdmitPrepaidForKey(ctx, "acct_alert", "r3", "m", "key_a", 50, true, day1); err != nil || !dec.Held {
		t.Fatalf("r3: %+v %v", dec, err)
	}
	pending, err = store.PendingKeySpendAlerts(ctx, 10, day1)
	if err != nil || len(pending) != 1 {
		t.Fatalf("80%% must deduplicate within period, got %+v", pending)
	}

	// +150 -> 1000/1000 (100%) -> 100% alert enqueued.
	if dec, err := store.AdmitPrepaidForKey(ctx, "acct_alert", "r4", "m", "key_a", 150, true, day1); err != nil || !dec.Held {
		t.Fatalf("r4: %+v %v", dec, err)
	}
	pending, err = store.PendingKeySpendAlerts(ctx, 10, day1)
	if err != nil || len(pending) != 2 || pending[1].ThresholdPct != 100 {
		t.Fatalf("expected 2 alerts (80%% and 100%%), got %+v", pending)
	}

	// Settle day1 holds, roll over to day 2, spend 800 -> fires once for new period!
	if _, err := store.db.ExecContext(ctx, `UPDATE prepaid_holds SET status = 'charged', charged_credits = bound_credits, bound_credits = 0 WHERE account_id = 'acct_alert'`); err != nil {
		t.Fatalf("settle day1: %v", err)
	}
	if dec, err := store.AdmitPrepaidForKey(ctx, "acct_alert", "r5", "m", "key_a", 800, true, day2); err != nil || !dec.Held {
		t.Fatalf("r5 day2: %+v %v", dec, err)
	}
	var total, newPeriod int
	if err := store.db.QueryRowContext(ctx, `
SELECT COUNT(*), COALESCE(SUM(CASE WHEN budget_period_start_utc = '2026-04-18T00:00:00Z' AND threshold_pct = 80 THEN 1 ELSE 0 END), 0)
  FROM prepaid_key_spend_alerts WHERE account_id = 'acct_alert' AND status = 'pending'`).Scan(&total, &newPeriod); err != nil {
		t.Fatal(err)
	}
	if total != 3 || newPeriod != 1 {
		t.Fatalf("expected the new period 80%% alert (3 pending in all), got total=%d newPeriod=%d", total, newPeriod)
	}
	// One account gets at most keySpendAlertsPerAccountPerSweep alerts per sweep.
	pending, err = store.PendingKeySpendAlerts(ctx, 10, day2)
	if err != nil || len(pending) != keySpendAlertsPerAccountPerSweep {
		t.Fatalf("sweep must cap one account's alerts, got %d err=%v", len(pending), err)
	}
}

func creditPrepaidTestAccount(t *testing.T, store *Store, accountID string, credits int64, now time.Time) {
	t.Helper()
	if _, err := store.db.ExecContext(context.Background(), `
INSERT INTO prepaid_balances (account_id, paid_credits, spent_credits) VALUES (?, ?, 0)
ON CONFLICT(account_id) DO UPDATE SET paid_credits = excluded.paid_credits`, accountID, credits); err != nil {
		t.Fatalf("credit prepaid account: %v", err)
	}
}

// A caller that waited on the write lock across a period boundary must not
// roll the stored period back.
func TestRolloverKeyRowNeverMovesBackward(t *testing.T) {
	kr := keyRow{budgetInterval: BudgetIntervalDaily, budgetPeriodStart: "2026-04-18T00:00:00Z", epoch: 5, spent: 42}
	got, err := rolloverKeyRowTx(context.Background(), nil, "a", "k", kr, time.Date(2026, 4, 17, 23, 59, 59, 0, time.UTC))
	if err != nil || got.budgetPeriodStart != kr.budgetPeriodStart || got.epoch != 5 || got.spent != 42 {
		t.Fatalf("rollover moved backward: %+v %v", got, err)
	}
}

// An unreadable stored allowlist matches no model.
func TestUnreadableAllowedModelsFailsClosed(t *testing.T) {
	models := parseStringSliceJSON("{not json")
	if len(models) == 0 || KeyModelAllowed(models, "deepseek/deepseek-v4-flash") {
		t.Fatalf("corrupt allowlist must deny: %v", models)
	}
}

// A request refused at the budget still queues the 100% alert, although the
// refused admission rolled back.
func TestKeySpendAlertFiresOnBudgetRefusal(t *testing.T) {
	ctx := context.Background()
	store := openTestBillingStore(t)
	day1 := time.Date(2026, 4, 17, 10, 0, 0, 0, time.UTC)
	creditPrepaidTestAccount(t, store, "acct_refuse", 10_000_000, day1)
	cap1000 := int64(1000)
	var notified int
	store.SetKeySpendAlertNotifier(func() { notified++ })
	if _, _, err := store.UpdateKeyBudget(ctx, "acct_refuse", "key_a", KeyBudgetUpdate{
		SetBudgetCredits: true, BudgetCredits: &cap1000,
		SetSpendAlertWebhookURL: true, SpendAlertWebhookURL: "https://hooks.example.com/key-spend",
		SetSpendAlertThresholds: true, SpendAlertThresholdsPct: []int{100},
	}, func() (string, error) { return "whsec_test_secret_456", nil }, day1); err != nil {
		t.Fatal(err)
	}
	if dec, err := store.AdmitPrepaidForKey(ctx, "acct_refuse", "r1", "m", "key_a", 900, true, day1); err != nil || !dec.Held {
		t.Fatalf("r1: %+v %v", dec, err)
	}
	dec, err := store.AdmitPrepaidForKey(ctx, "acct_refuse", "r2", "m", "key_a", 200, true, day1)
	if err != nil || !dec.KeyBudgetShort {
		t.Fatalf("r2 must be refused at the budget: %+v %v", dec, err)
	}
	pending, err := store.PendingKeySpendAlerts(ctx, 10, day1)
	if err != nil || len(pending) != 1 || pending[0].ThresholdPct != 100 || notified != 1 {
		t.Fatalf("expected the 100%% alert after refusal, got %+v notified=%d err=%v", pending, notified, err)
	}
}

// A refusal at low spend (one large bound) queues only the 100% alert, with
// the key's real spend, and leaves lower thresholds for real crossings.
func TestKeySpendAlertRefusalQueuesOnlyBudgetThreshold(t *testing.T) {
	ctx := context.Background()
	store := openTestBillingStore(t)
	day1 := time.Date(2026, 4, 17, 10, 0, 0, 0, time.UTC)
	creditPrepaidTestAccount(t, store, "acct_refuse_low", 10_000_000, day1)
	cap1000 := int64(1000)
	if _, _, err := store.UpdateKeyBudget(ctx, "acct_refuse_low", "key_a", KeyBudgetUpdate{
		SetBudgetCredits: true, BudgetCredits: &cap1000,
		SetSpendAlertWebhookURL: true, SpendAlertWebhookURL: "https://hooks.example.com/key-spend",
		SetSpendAlertThresholds: true, SpendAlertThresholdsPct: []int{50, 80, 100},
	}, func() (string, error) { return "whsec_test_secret_789", nil }, day1); err != nil {
		t.Fatal(err)
	}
	if dec, err := store.AdmitPrepaidForKey(ctx, "acct_refuse_low", "r1", "m", "key_a", 10, true, day1); err != nil || !dec.Held {
		t.Fatalf("r1: %+v %v", dec, err)
	}
	if dec, err := store.AdmitPrepaidForKey(ctx, "acct_refuse_low", "r2", "m", "key_a", 5000, true, day1); err != nil || !dec.KeyBudgetShort {
		t.Fatalf("r2 must be refused: %+v %v", dec, err)
	}
	pending, err := store.PendingKeySpendAlerts(ctx, 10, day1)
	if err != nil || len(pending) != 1 || pending[0].ThresholdPct != 100 || pending[0].SpentCredits != 10 {
		t.Fatalf("refusal must queue only 100%% with real spend, got %+v err=%v", pending, err)
	}
}

func TestKeyDefaultTrustTierNormalizationAndPersistence(t *testing.T) {
	ctx := context.Background()
	store := openTestBillingStore(t)
	now := time.Date(2026, 4, 17, 10, 0, 0, 0, time.UTC)

	for _, tc := range []struct {
		raw  string
		want string
		ok   bool
	}{
		{"", DefaultTrustTierStandard, true},
		{"standard", DefaultTrustTierStandard, true},
		{"zdr", DefaultTrustTierZDR, true},
		{"relay-blind", DefaultTrustTierRelayBlind, true},
		{"tee", DefaultTrustTierTEE, true},
		{"TEE", "", false},
		{" zdr ", "", false},
		{"enclave", "", false},
	} {
		got, err := NormalizeDefaultTrustTier(tc.raw)
		if tc.ok {
			if err != nil || got != tc.want {
				t.Fatalf("NormalizeDefaultTrustTier(%q) = (%q, %v), want (%q, nil)", tc.raw, got, err, tc.want)
			}
		} else if !errors.Is(err, ErrKeyDefaultTrustTierInvalid) {
			t.Fatalf("NormalizeDefaultTrustTier(%q) err = %v, want ErrKeyDefaultTrustTierInvalid", tc.raw, err)
		}
	}

	if _, _, err := store.UpdateKeyBudget(ctx, "acct_trust", "key_t", KeyBudgetUpdate{
		SetDefaultTrustTier: true,
		DefaultTrustTier:    "bogus",
	}, nil, now); !errors.Is(err, ErrKeyDefaultTrustTierInvalid) {
		t.Fatalf("invalid tier err = %v, want ErrKeyDefaultTrustTierInvalid", err)
	}

	kb, _, err := store.UpdateKeyBudget(ctx, "acct_trust", "key_t", KeyBudgetUpdate{
		SetDefaultTrustTier: true,
		DefaultTrustTier:    DefaultTrustTierTEE,
	}, nil, now)
	if err != nil || kb.DefaultTrustTier != DefaultTrustTierTEE {
		t.Fatalf("UpdateKeyBudget(tee) = (%+v, %v)", kb, err)
	}
	listed, err := store.KeyBudgetsAt(ctx, "acct_trust", now)
	if err != nil || len(listed) != 1 || listed[0].DefaultTrustTier != DefaultTrustTierTEE {
		t.Fatalf("KeyBudgetsAt = (%+v, %v)", listed, err)
	}

	// Clearing via empty string resets to standard.
	kb, _, err = store.UpdateKeyBudget(ctx, "acct_trust", "key_t", KeyBudgetUpdate{
		SetDefaultTrustTier: true,
		DefaultTrustTier:    "",
	}, nil, now)
	if err != nil || kb.DefaultTrustTier != DefaultTrustTierStandard {
		t.Fatalf("UpdateKeyBudget(clear) = (%+v, %v)", kb, err)
	}
}

func TestKeyDefaultTrustTierMigrationOnExistingTable(t *testing.T) {
	ctx := context.Background()
	store := openTestBillingStore(t)
	now := time.Date(2026, 4, 17, 10, 0, 0, 0, time.UTC)

	// Recreate prepaid_key_budgets without default_trust_tier and seed an existing row.
	if _, err := store.db.ExecContext(ctx, `DROP TABLE prepaid_key_budgets`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.ExecContext(ctx, `
CREATE TABLE prepaid_key_budgets (
    account_id TEXT NOT NULL,
    key_id TEXT NOT NULL,
    budget_credits INTEGER CHECK(budget_credits IS NULL OR budget_credits >= 0),
    spent_credits INTEGER NOT NULL DEFAULT 0,
    epoch_unix_ns INTEGER NOT NULL DEFAULT 0 CHECK(epoch_unix_ns >= 0),
    allowed_models_json TEXT NOT NULL DEFAULT '[]',
    budget_interval TEXT NOT NULL DEFAULT 'none' CHECK(budget_interval IN ('none', 'daily', 'weekly', 'monthly')),
    budget_period_start_utc TEXT NOT NULL DEFAULT '',
    spend_alert_webhook_url TEXT NOT NULL DEFAULT '',
    spend_alert_signing_secret TEXT NOT NULL DEFAULT '',
    spend_alert_thresholds_json TEXT NOT NULL DEFAULT '[]',
    updated_at_utc TEXT NOT NULL,
    PRIMARY KEY(account_id, key_id)
)`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.ExecContext(ctx, `
INSERT INTO prepaid_key_budgets (account_id, key_id, budget_credits, spent_credits, epoch_unix_ns, updated_at_utc)
VALUES ('acct_pre', 'key_pre', 500, 0, 0, ?)`, now.Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	if err := store.ensureKeyBudgetTables(ctx); err != nil {
		t.Fatalf("ensureKeyBudgetTables on pre-existing table: %v", err)
	}
	listed, err := store.KeyBudgetsAt(ctx, "acct_pre", now)
	if err != nil || len(listed) != 1 || listed[0].DefaultTrustTier != DefaultTrustTierStandard {
		t.Fatalf("migrated row = (%+v, %v)", listed, err)
	}
	kb, _, err := store.UpdateKeyBudget(ctx, "acct_pre", "key_pre", KeyBudgetUpdate{
		SetDefaultTrustTier: true,
		DefaultTrustTier:    DefaultTrustTierZDR,
	}, nil, now)
	if err != nil || kb.DefaultTrustTier != DefaultTrustTierZDR {
		t.Fatalf("update after migration = (%+v, %v)", kb, err)
	}
}
