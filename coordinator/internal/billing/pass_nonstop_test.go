package billing

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/config"
)

const nonstopAcct = "acct_nonstop"

// The limits here are test values, not the deployed ones: an hour is active from
// 2 requests, a day is nonstop from 6 active hours and 60 units (Pass Plus 120).
type nonstopFixture struct {
	t     *testing.T
	store *Store
	cfg   config.PassPlanConfig
	day0  time.Time
}

func newNonstopFixture(t *testing.T, tier, mode string) *nonstopFixture {
	t.Helper()
	store, cfg := openPassTestStore(t)
	cfg.AbusePacing.Enabled = true
	cfg.AbusePacing.SoftPaceUnitsPerHour, cfg.AbusePacing.DeepPaceUnitsPerHour = 5000, 700
	cfg.AbusePacing.SoftPaceUnitsPerHourByTier = config.PassUnitsByTier{Pass: 1000, PassPlus: 2000}
	cfg.AbusePacing.Nonstop = config.PassNonstopConfig{
		Mode: mode, MinRequestsPerHour: 2, MinActiveHours: 6, ConsecutiveDays: 2,
		MinUnitsPerDay: config.PassUnitsByTier{Pass: 60, PassPlus: 120},
		ReleaseDays:    3, RepeatWindowDays: 20, RollingHours: 48, RollingMinActiveHours: 12,
	}
	store.SetPassPlanConfig(cfg)
	f := &nonstopFixture{t: t, store: store, cfg: cfg, day0: time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC)}
	price := cfg.Tiers.Pass.PriceCents
	if tier == PassTierPlus {
		price = cfg.Tiers.PassPlus.PriceCents
	}
	if _, _, err := store.CheckAndMintPassInvoice(context.Background(), PassInvoiceInput{
		InvoiceID: "in_ns", SubscriptionID: "sub_ns", AccountID: nonstopAcct, CustomerID: "cus_ns",
		Tier: tier, PaymentIntentID: "pi_ns", AmountCents: price,
		PeriodStartMs: f.day0.UnixMilli(), PeriodEndMs: f.day0.AddDate(0, 0, 60).UnixMilli(),
		Card: PassCardTelemetry{Fingerprint: "fp_ns"},
	}, f.day0); err != nil {
		t.Fatal(err)
	}
	return f
}

// use books 2 requests of units each in the first hours of a day.
func (f *nonstopFixture) use(day, hours int, units int64) {
	f.t.Helper()
	if err := f.store.withImmediateTx(context.Background(), func(conn *sql.Conn) error {
		for h := range hours * 2 {
			if err := recordPassUsageTx(context.Background(), conn, f.cfg, nonstopAcct, PassTierStandard, f.at(day, h/2), 0, 0, units); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		f.t.Fatal(err)
	}
}

func (f *nonstopFixture) at(day, hour int) time.Time {
	return f.day0.AddDate(0, 0, day).Add(time.Duration(hour) * time.Hour)
}

// close runs the job shortly after the given day closed and returns the action.
func (f *nonstopFixture) close(day int) string {
	f.t.Helper()
	if _, err := f.store.RunPassNonstop(context.Background(), f.at(day+1, 1)); err != nil {
		f.t.Fatal(err)
	}
	var action string
	if err := f.store.db.QueryRow(`SELECT action FROM pass_nonstop_days WHERE account_id = ? AND day_start_ms = ?`, nonstopAcct, f.at(day, 0).UnixMilli()).Scan(&action); err != nil {
		f.t.Fatal(err)
	}
	return action
}

func (f *nonstopFixture) want(day int, action, pace string) {
	f.t.Helper()
	if got := f.close(day); got != action {
		f.t.Fatalf("day %d: action %q, want %q", day, got, action)
	}
	if got := f.pace(); got != pace {
		f.t.Fatalf("day %d: pace %q, want %q", day, got, pace)
	}
}

func (f *nonstopFixture) pace() string {
	f.t.Helper()
	row, ok, err := f.store.GetPassSubscriptionByID(context.Background(), "sub_ns")
	if err != nil || !ok || row.CancelAtPeriodEnd || row.Status != "active" {
		f.t.Fatalf("the rule must leave the subscription alone: %+v %v", row, err)
	}
	return row.AbusePaceTier
}

func (f *nonstopFixture) notices(day int) []PassNonstopNotice {
	f.t.Helper()
	n, err := f.store.ListPassNonstopNotices(context.Background(), 0, 10, f.at(day+1, 2))
	if err != nil {
		f.t.Fatal(err)
	}
	return n
}

func TestPassNonstopDetection(t *testing.T) {
	for _, tc := range []struct {
		name, tier   string
		hours        [2]int
		units        int64
		action, pace string
	}{
		{"one hour short", PassTierStandard, [2]int{6, 5}, 50, "none", "none"},
		{"single day", PassTierStandard, [2]int{0, 24}, 50, "none", "none"},
		{"two days", PassTierStandard, [2]int{6, 6}, 50, "slow", "soft"},
		{"below the minimum usage", PassTierStandard, [2]int{6, 6}, 4, "none", "none"},
		{"at the minimum usage", PassTierStandard, [2]int{6, 6}, 5, "slow", "soft"},
		{"plus has its own minimum", PassTierPlus, [2]int{6, 6}, 9, "none", "none"},
		{"plus at its minimum", PassTierPlus, [2]int{6, 6}, 10, "slow", "soft"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newNonstopFixture(t, tc.tier, config.PassNonstopEnforce)
			f.use(0, tc.hours[0], tc.units)
			f.use(1, tc.hours[1], tc.units)
			f.want(1, tc.action, tc.pace)
		})
	}
}

func TestPassNonstopOffAndDryRunChangeNothing(t *testing.T) {
	ctx := context.Background()
	for _, mode := range []string{config.PassNonstopOff, config.PassNonstopDryRun, "pacing disabled"} {
		t.Run(mode, func(t *testing.T) {
			f := newNonstopFixture(t, PassTierStandard, mode)
			if mode == "pacing disabled" { // the kill switch of the slow lane also stops the rule
				f.cfg.AbusePacing.Enabled, f.cfg.AbusePacing.Nonstop.Mode = false, config.PassNonstopEnforce
				f.store.SetPassPlanConfig(f.cfg)
			}
			f.use(0, 6, 50)
			f.use(1, 6, 50)
			run, err := f.store.RunPassNonstop(ctx, f.at(2, 1))
			if err != nil || f.pace() != PassAbusePaceNone || len(f.notices(1)) != 0 {
				t.Fatalf("changed something: %+v %v", run, err)
			}
			if mode == config.PassNonstopOff {
				if run.Evaluated != 0 {
					t.Fatalf("off must not evaluate: %+v", run)
				}
				return
			}
			if len(run.Decisions) != 1 || !run.Decisions[0].DryRun || run.Decisions[0].Action != PassNonstopActionSlow ||
				!run.Decisions[0].RollingMatch || run.Decisions[0].RollingActiveHours != 12 {
				t.Fatalf("dry run must report who would be slowed: %+v", run)
			}
		})
	}
}

func TestPassNonstopRunsOncePerDay(t *testing.T) {
	f := newNonstopFixture(t, PassTierStandard, config.PassNonstopEnforce)
	ctx := context.Background()
	f.use(0, 6, 50)
	f.use(1, 6, 50)
	// The day is not evaluated until requests from before midnight had time to close.
	if run, err := f.store.RunPassNonstop(ctx, f.at(2, 0).Add(29*time.Minute)); err != nil || f.pace() != PassAbusePaceNone {
		t.Fatalf("too early: %+v %v", run, err)
	}
	f.want(1, "slow", "soft")
	for range 2 {
		f.store.passNonstopDone.Store(0) // as after a restart
		if run, err := f.store.RunPassNonstop(ctx, f.at(2, 3)); err != nil || run.Evaluated != 0 {
			t.Fatalf("second run: %+v %v", run, err)
		}
	}
	if n := f.notices(1); len(n) != 1 || n[0].AccountID != nonstopAcct || n[0].Tier != PassTierStandard || n[0].PaygFallback {
		t.Fatalf("want one notice: %+v", n)
	}
	if n := scalar(t, f.store.db, `SELECT COUNT(*) FROM pass_pace_events`); n != 1 {
		t.Fatalf("want one pace change, got %d", n)
	}
	if n := f.notices(5); len(n) != 0 {
		t.Fatalf("an old slowdown must not be mailed: %+v", n)
	}
}

func TestPassNonstopReleaseAndRepeat(t *testing.T) {
	f := newNonstopFixture(t, PassTierStandard, config.PassNonstopEnforce)
	f.use(0, 6, 50)
	f.use(1, 6, 50)
	f.want(1, "slow", "soft")
	f.use(2, 5, 50)
	f.want(2, "none", "soft")
	f.want(3, "none", "soft")
	f.want(4, "release", "none")
	if len(f.notices(4)) != 0 {
		t.Fatal("a released Pass must not be mailed")
	}
	f.use(5, 6, 50)
	f.want(5, "none", "none")
	f.use(6, 6, 50)
	f.want(6, "slow_repeat", "soft")
	if len(f.notices(6)) != 0 {
		t.Fatal("a repeat waits for a person")
	}
	// Released again; past the repeat window it counts as a first time.
	f.want(7, "none", "soft")
	f.want(8, "none", "soft")
	f.want(9, "release", "none")
	f.use(30, 6, 50)
	f.use(31, 6, 50)
	f.want(31, "slow", "soft")
	if len(f.notices(31)) != 1 {
		t.Fatal("want a notice for a first detection")
	}
}

func TestPassNonstopRefusalsBlockRelease(t *testing.T) {
	f := newNonstopFixture(t, PassTierStandard, config.PassNonstopEnforce)
	f.use(0, 6, 50)
	f.use(1, 6, 50)
	f.want(1, "slow", "soft")
	// A loop whose calls are nearly all refused: 1 served and 1 refused an hour.
	for day := 2; day < 6; day++ {
		for h := range 6 {
			if err := f.store.withImmediateTx(context.Background(), func(conn *sql.Conn) error {
				return recordPassUsageTx(context.Background(), conn, f.cfg, nonstopAcct, PassTierStandard, f.at(day, h), 0, 0, 1)
			}); err != nil {
				t.Fatal(err)
			}
			f.store.notePassPacedRefusal([]error{&PassPaceError{Tier: "soft"}, errPassPacedSlotsBusy}[h%2], nonstopAcct, f.at(day, h))
			f.store.notePassPacedRefusal(ErrPassSlotsBusy, nonstopAcct, f.at(day, h)) // not the slow lane
		}
		f.want(day, "none", "soft")
	}
	if n := scalar(t, f.store.db, `SELECT SUM(refused_requests) FROM pass_paced_hourly`); n != 24 {
		t.Fatalf("refusals %d, want 24", n)
	}
	if n := scalar(t, f.store.db, `SELECT SUM(requests) FROM pass_usage_hourly WHERE hour_bucket_ms >= ?`, f.at(2, 0).UnixMilli()); n != 24 {
		t.Fatalf("refusals must stay out of served usage: %d", n)
	}
	f.want(6, "none", "soft")
	f.want(7, "none", "soft")
	f.want(8, "release", "none")
}

func TestPassNonstopLeavesOtherSlowdownsAlone(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		slow func(*nonstopFixture) error
		pace string
	}{
		{"operator", func(f *nonstopFixture) error {
			_, _, err := f.store.SetPassAbusePaceTier(ctx, nonstopAcct, PassAbusePaceSoft, "shared key", f.at(2, 2))
			return err
		}, "soft"},
		{"scorer", func(f *nonstopFixture) error {
			_, _, err := f.store.EscalatePassAbusePaceTier(ctx, nonstopAcct, PassAbusePaceSoft, f.at(2, 2))
			return err
		}, "soft"},
		{"scorer deep", func(f *nonstopFixture) error {
			_, _, err := f.store.EscalatePassAbusePaceTier(ctx, nonstopAcct, PassAbusePaceDeep, f.at(2, 2))
			return err
		}, "deep"},
	} {
		for _, first := range []bool{false, true} { // on top of the rule's own slowdown, or alone
			f := newNonstopFixture(t, PassTierStandard, config.PassNonstopEnforce)
			if first {
				f.use(0, 6, 50)
				f.use(1, 6, 50)
				f.want(1, "slow", "soft")
			}
			if err := tc.slow(f); err != nil {
				t.Fatal(err)
			}
			if len(f.notices(1)) != 0 {
				t.Fatalf("%s: no longer the rule's slowdown to mail", tc.name)
			}
			for day := 2; day < 8; day++ {
				f.want(day, "none", tc.pace)
			}
		}
	}
}

func TestPassNonstopOperatorClearStartsOver(t *testing.T) {
	f := newNonstopFixture(t, PassTierStandard, config.PassNonstopEnforce)
	for day := range 6 {
		f.use(day, 6, 50)
	}
	f.want(1, "slow", "soft")
	if _, _, err := f.store.SetPassAbusePaceTier(context.Background(), nonstopAcct, PassAbusePaceNone, "", f.at(2, 3)); err != nil {
		t.Fatal(err)
	}
	f.want(2, "none", "none")
	f.want(3, "none", "none")
	f.want(4, "slow_repeat", "soft")
}

func TestPassNonstopExemption(t *testing.T) {
	ctx := context.Background()
	f := newNonstopFixture(t, PassTierStandard, config.PassNonstopEnforce)
	for day := range 8 {
		f.use(day, 6, 50)
	}
	for _, bad := range []struct {
		until time.Time
		note  string
	}{{f.at(4, 0), " "}, {f.at(500, 0), "reviewed"}} {
		if _, err := f.store.SetPassNonstopExemption(ctx, nonstopAcct, bad.until, bad.note, f.at(1, 5)); !errors.Is(err, ErrPlanInvalidInput) {
			t.Fatalf("want invalid input, got %v", err)
		}
	}
	if pace, err := f.store.SetPassNonstopExemption(ctx, nonstopAcct, f.at(4, 0), "reviewed", f.at(1, 5)); err != nil || pace != PassAbusePaceNone {
		t.Fatalf("%q %v", pace, err)
	}
	for day := 1; day < 5; day++ {
		f.want(day, "exempt", "none")
	}
	f.want(5, "slow", "soft") // two full days after the end
}

func TestPassSoftPacePerTierAndClockHour(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		tier string
		cap  int64
	}{{PassTierStandard, 1000}, {PassTierPlus, 2000}} {
		f := newNonstopFixture(t, tc.tier, config.PassNonstopOff)
		admit := func(now time.Time) error {
			return f.store.withImmediateTx(ctx, func(conn *sql.Conn) error {
				_, err := admitPassCheckTx(ctx, conn, f.store.PassPlanConfig(), nonstopAcct, f.cfg.Model, f.cfg.Model, now)
				return err
			})
		}
		book := func(now time.Time, units int64) {
			if err := f.store.withImmediateTx(ctx, func(conn *sql.Conn) error {
				return recordPassUsageTx(ctx, conn, f.cfg, nonstopAcct, tc.tier, now, 0, 0, units)
			}); err != nil {
				t.Fatal(err)
			}
		}
		if _, _, err := f.store.EscalatePassAbusePaceTier(ctx, nonstopAcct, PassAbusePaceSoft, f.at(3, 0)); err != nil {
			t.Fatal(err)
		}
		at := f.at(3, 9).Add(45 * time.Minute)
		book(at, tc.cap-1)
		if err := admit(at); err != nil {
			t.Fatalf("%s: below the pace: %v", tc.tier, err)
		}
		book(at, 1)
		var pe *PassPaceError
		if err := admit(at); !errors.As(err, &pe) || pe.RetryAfter != 15*time.Minute {
			t.Fatalf("%s: want a refusal until the next clock hour, got %v", tc.tier, err)
		}
		// The next clock hour starts fresh for soft; deep still counts the last one.
		if err := admit(f.at(3, 10)); err != nil {
			t.Fatalf("%s: next hour: %v", tc.tier, err)
		}
		if _, _, err := f.store.EscalatePassAbusePaceTier(ctx, nonstopAcct, PassAbusePaceDeep, at); err != nil {
			t.Fatal(err)
		}
		if err := admit(f.at(3, 10)); !errors.As(err, &pe) || pe.RetryAfter != time.Minute {
			t.Fatalf("%s: deep: %v", tc.tier, err)
		}
	}
}

// A refusal in the real admission is counted although its transaction rolls back.
func TestPassPacedRefusalCountedByAdmission(t *testing.T) {
	ctx := context.Background()
	f := newNonstopFixture(t, PassTierStandard, config.PassNonstopEnforce)
	now := f.at(3, 9)
	if _, _, err := f.store.EscalatePassAbusePaceTier(ctx, nonstopAcct, PassAbusePaceSoft, now); err != nil {
		t.Fatal(err)
	}
	f.use(3, 10, 500)
	for i, id := range []string{"req_a", "req_b"} {
		_, err := f.store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
			AccountID: nonstopAcct, RequestID: id, Model: f.cfg.Model, NormalizedModel: f.cfg.Model, Funding: RoutedFundingAuto,
			MaxPromptTokens: 10, MaxOutputTokens: 10, PromptRatePerMtok: 1000, CompletionRateMtok: 1000, GlobalMultiplierPPM: 1_000_000, Now: now,
		})
		if !errors.Is(err, ErrPassSlowLanePaced) {
			t.Fatalf("admit %d: %v", i, err)
		}
	}
	if err := f.store.flushPassPacedRefusals(ctx); err != nil {
		t.Fatal(err)
	}
	if n := scalar(t, f.store.db, `SELECT refused_requests FROM pass_paced_hourly WHERE account_id = ? AND hour_bucket_ms = ?`, nonstopAcct, now.UnixMilli()); n != 2 {
		t.Fatalf("refused %d, want 2", n)
	}
}
