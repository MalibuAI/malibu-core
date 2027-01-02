package billing

import (
	"context"
	"database/sql"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/config"
)

const nonstopAcct = "acct_nonstop"

// The limits here are test values: an hour is active from 2 requests, a day is nonstop from 6 active hours and 60 units (Pass Plus 120).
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
	// No email was reported as sent for the first time, so the repeat warns.
	if n := f.notices(6); len(n) != 1 {
		t.Fatalf("an unwarned repeat must be mailed: %+v", n)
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
			f.store.notePassPacedRefusal(nonstopAcct, f.at(day, h))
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
				_, err := admitPassCheckTx(ctx, conn, f.store.PassPlanConfig(), nonstopAcct, f.cfg.Model, f.cfg.Model, 0, 0, now)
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

// admit sends one request through the real admission.
func (f *nonstopFixture) admit(id string, now time.Time) error {
	_, err := f.store.AdmitRoutedHold(context.Background(), RoutedHoldAdmission{
		AccountID: nonstopAcct, RequestID: id, Model: f.cfg.Model, NormalizedModel: f.cfg.Model, Funding: RoutedFundingAuto,
		MaxPromptTokens: 10, MaxOutputTokens: 10, PromptRatePerMtok: 1000, CompletionRateMtok: 1000, GlobalMultiplierPPM: 1_000_000, Now: now,
	})
	return err
}

func (f *nonstopFixture) setPace(pace string, now time.Time) {
	f.t.Helper()
	if _, _, err := f.store.SetPassAbusePaceTier(context.Background(), nonstopAcct, pace, "", now); err != nil {
		f.t.Fatal(err)
	}
}

// A loop that never stops is not released, whatever keeps its requests from
// being served by the slowed Pass.
func TestPassNonstopLoopIsNotReleased(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name  string
		setup func(*nonstopFixture)
		want  error // of a request that the Pass does not serve
	}{
		{"slow lane", func(*nonstopFixture) {}, ErrPassSlowLanePaced},
		{"slot busy", func(f *nonstopFixture) {
			if err := f.admit("open", f.at(2, 1)); err != nil {
				t.Fatal(err)
			}
		}, ErrPassSlotsBusy},
		{"rolling cap", func(f *nonstopFixture) {
			f.cfg.Tiers.Pass.Rolling7dUnitsCap, f.cfg.AbusePacing.SoftPaceUnitsPerHourByTier.Pass = 1, 5000
		}, ErrPassRollingCapReached},
		{"monthly cap", func(f *nonstopFixture) { f.cfg.Tiers.Pass.UnitsPerPeriod = 1 }, ErrPassPeriodCapReached},
		{"payg without credits", func(f *nonstopFixture) {
			if _, err := f.store.SetPassPaygFallback(ctx, nonstopAcct, true, f.at(2, 1)); err != nil {
				t.Fatal(err)
			}
		}, ErrRoutedInsufficientPrepaid},
		{"payg with credits", func(f *nonstopFixture) {
			if _, err := f.store.SetPassPaygFallback(ctx, nonstopAcct, true, f.at(2, 1)); err != nil {
				t.Fatal(err)
			}
			seedAdditionalPrepaidDeposit(t, f.store, nonstopAcct, "nonce_ns", 1_000_000, f.at(2, 1))
		}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newNonstopFixture(t, PassTierStandard, config.PassNonstopEnforce)
			f.use(0, 6, 50)
			f.use(1, 6, 50)
			f.want(1, "slow", "soft")
			tc.setup(f)
			f.store.SetPassPlanConfig(f.cfg)
			for day := 2; day < 6; day++ {
				for h := 2; h < 8; h++ {
					now := f.at(day, h)
					if err := f.store.withImmediateTx(ctx, func(conn *sql.Conn) error { // one request uses up the hour
						return recordPassUsageTx(ctx, conn, f.cfg, nonstopAcct, PassTierStandard, now, 0, 0, 1000)
					}); err != nil {
						t.Fatal(err)
					}
					if err := f.admit(now.Format(time.RFC3339), now); !errors.Is(err, tc.want) {
						t.Fatalf("day %d hour %d: %v, want %v", day, h, err, tc.want)
					}
				}
				f.want(day, "none", "soft")
			}
			if n := scalar(t, f.store.db, `SELECT SUM(refused_requests) FROM pass_paced_hourly`); n != 24 {
				t.Fatalf("counted %d, want each request once", n)
			}
		})
	}
}

// Requests are counted while the rule is off too: turning it on again must not
// take those hours for calm ones.
func TestPassNonstopOffThenOnKeepsRefusals(t *testing.T) {
	ctx := context.Background()
	f := newNonstopFixture(t, PassTierStandard, config.PassNonstopEnforce)
	f.use(0, 6, 50)
	f.use(1, 6, 50)
	f.want(1, "slow", "soft")
	f.cfg.AbusePacing.Nonstop.Mode = config.PassNonstopOff
	f.store.SetPassPlanConfig(f.cfg)
	for day := 2; day < 5; day++ {
		for h := range 12 {
			f.store.notePassPacedRefusal(nonstopAcct, f.at(day, h/2))
		}
		if _, err := f.store.RunPassNonstop(ctx, f.at(day+1, 1)); err != nil {
			t.Fatal(err)
		}
	}
	f.cfg.AbusePacing.Nonstop.Mode = config.PassNonstopEnforce
	f.store.SetPassPlanConfig(f.cfg)
	f.want(4, "none", "soft")
}

func TestPassNonstopRefusalsSurviveFailedFlush(t *testing.T) {
	f := newNonstopFixture(t, PassTierStandard, config.PassNonstopEnforce)
	for h := range 5 {
		f.store.notePassPacedRefusal(nonstopAcct, f.at(1, h))
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := f.store.RunPassNonstop(ctx, f.at(2, 1)); err == nil {
		t.Fatal("want an error")
	}
	f.close(1)
	if n := scalar(t, f.store.db, `SELECT SUM(refused_requests) FROM pass_paced_hourly`); n != 5 {
		t.Fatalf("stored %d, want 5", n)
	}
}

func TestPassNonstopTwoCoordinators(t *testing.T) {
	f := newNonstopFixture(t, PassTierStandard, config.PassNonstopEnforce)
	f.use(0, 6, 50)
	f.use(1, 6, 50)
	other := &Store{db: f.store.db}
	other.SetPassPlanConfig(f.cfg)
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for i := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s := []*Store{f.store, other}[i%2]
			s.notePassPacedRefusal(nonstopAcct, f.at(2, 0))
			_, err := s.RunPassNonstop(context.Background(), f.at(2, 1))
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	events, days := scalar(t, f.store.db, `SELECT COUNT(*) FROM pass_pace_events`), scalar(t, f.store.db, `SELECT COUNT(*) FROM pass_nonstop_days`)
	if refused := scalar(t, f.store.db, `SELECT SUM(refused_requests) FROM pass_paced_hourly`); events != 1 || days != 1 || refused != 8 || f.pace() != "soft" {
		t.Fatalf("events %d, days %d, refused %d", events, days, refused)
	}
}

// Back in dry_run the rule reports a release, but leaves the pace alone.
func TestPassNonstopDryRunDoesNotRelease(t *testing.T) {
	f := newNonstopFixture(t, PassTierStandard, config.PassNonstopEnforce)
	f.use(0, 6, 50)
	f.use(1, 6, 50)
	f.want(1, "slow", "soft")
	f.cfg.AbusePacing.Nonstop.Mode = config.PassNonstopDryRun
	f.store.SetPassPlanConfig(f.cfg)
	f.want(4, "release", "soft")
	f.cfg.AbusePacing.Nonstop.Mode = config.PassNonstopEnforce
	f.store.SetPassPlanConfig(f.cfg)
	f.want(5, "release", "none")
}

// An operator's fresh start belongs to the account, not to the subscription.
func TestPassNonstopFreshStartSurvivesRebuy(t *testing.T) {
	ctx := context.Background()
	f := newNonstopFixture(t, PassTierStandard, config.PassNonstopEnforce)
	for day := range 5 {
		f.use(day, 6, 50)
	}
	f.want(1, "slow", "soft")
	f.setPace(PassAbusePaceNone, f.at(2, 3))
	if _, err := f.store.SetPassSubscriptionStatus(ctx, "sub_ns", "canceled", false, 0, 0, 0, f.at(2, 4)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.store.CheckAndMintPassInvoice(ctx, PassInvoiceInput{
		InvoiceID: "in_2", SubscriptionID: "sub_2", AccountID: nonstopAcct, CustomerID: "cus_ns",
		Tier: PassTierStandard, PaymentIntentID: "pi_2", AmountCents: f.cfg.Tiers.Pass.PriceCents,
		PeriodStartMs: f.at(2, 5).UnixMilli(), PeriodEndMs: f.at(32, 5).UnixMilli(),
		Card: PassCardTelemetry{Fingerprint: "fp_ns"},
	}, f.at(2, 5)); err != nil {
		t.Fatal(err)
	}
	for i, want := range []string{"none", "none", "slow_repeat"} {
		if got := f.close(i + 2); got != want {
			t.Fatalf("day %d: %q, want %q", i+2, got, want)
		}
	}
}

// An older coordinator changes the pace without a history row. The rule then
// does not know who set it, and does not release it.
func TestPassNonstopUnknownOwnerIsLeftAlone(t *testing.T) {
	f := newNonstopFixture(t, PassTierStandard, config.PassNonstopEnforce)
	f.use(0, 6, 50)
	f.use(1, 6, 50)
	f.want(1, "slow", "soft")
	f.want(2, "none", "soft")
	f.want(3, "none", "soft")
	f.want(4, "release", "none")
	if _, err := f.store.db.Exec(`UPDATE pass_subscriptions SET abuse_pace_tier = 'soft'`); err != nil {
		t.Fatal(err)
	}
	for day := 5; day < 9; day++ {
		f.want(day, "none", "soft")
	}
}

func TestPassNonstopPrune(t *testing.T) {
	f := newNonstopFixture(t, PassTierStandard, config.PassNonstopDryRun)
	old, kept := f.at(1-passNonstopKeepDays, -1).UnixMilli(), f.at(1-passNonstopKeepDays, 0).UnixMilli()
	// Accounts without a Pass, and more rows than one transaction deletes.
	for _, at := range []int64{old, kept} {
		if _, err := f.store.db.Exec(`
WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < 501)
INSERT INTO pass_paced_hourly SELECT 'acct_gone' || i, ?, 1 FROM n`, at); err != nil {
			t.Fatal(err)
		}
		if _, err := f.store.db.Exec(`
WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < 501)
INSERT INTO pass_nonstop_days SELECT 'acct_gone' || i, ?, 'sub', 'pass', 'dry_run', 'none', 0, 0, 0, 0, 0, 0, 0, 1 FROM n`, at); err != nil {
			t.Fatal(err)
		}
	}
	f.close(1)
	for table, want := range map[string]int64{"pass_paced_hourly": 501, "pass_nonstop_days": 502} {
		if n := scalar(t, f.store.db, `SELECT COUNT(*) FROM `+table); int64(n) != want {
			t.Fatalf("%s: %d rows, want %d", table, n, want)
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
		err := f.admit(id, now)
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

// A client that exhausts the tier's soft hourly pace in a couple of requests
// and waits for Retry-After until the next UTC hour is not auto-released.
func TestPassNonstopSoftPaceExhaustionBlocksRelease(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name      string
		tier      string
		hourUnits int64
		wantAct   string
		wantPace  string
	}{
		{"pass at soft pace stays slowed", PassTierStandard, 1000, PassNonstopActionNone, PassAbusePaceSoft},
		{"pass below soft pace releases", PassTierStandard, 999, PassNonstopActionRelease, PassAbusePaceNone},
		{"plus at own soft pace stays slowed", PassTierPlus, 2000, PassNonstopActionNone, PassAbusePaceSoft},
		{"plus below own soft pace releases", PassTierPlus, 1000, PassNonstopActionRelease, PassAbusePaceNone},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newNonstopFixture(t, tc.tier, config.PassNonstopEnforce)
			f.cfg.AbusePacing.Nonstop.MinRequestsPerHour = 6
			f.store.SetPassPlanConfig(f.cfg)
			// Days 0-1: 6 served requests/hour across 6 hours so the Pass is slowed.
			for day := range 2 {
				if err := f.store.withImmediateTx(ctx, func(conn *sql.Conn) error {
					for h := range 6 {
						for range 6 {
							if err := recordPassUsageTx(ctx, conn, f.cfg, nonstopAcct, tc.tier, f.at(day, h), 0, 0, 50); err != nil {
								return err
							}
						}
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			f.want(1, PassNonstopActionSlow, PassAbusePaceSoft)
			// Days 2-4: 1-2 served requests reach hourUnits (+ at most 1 refused
			// request), staying well below MinRequestsPerHour (6).
			for day := 2; day < 5; day++ {
				if err := f.store.withImmediateTx(ctx, func(conn *sql.Conn) error {
					for h := range 6 {
						reqs := int64(1)
						if h%2 == 1 {
							reqs = 2
						}
						first := tc.hourUnits / reqs
						for i := range reqs {
							u := first
							if i == reqs-1 {
								u = tc.hourUnits - first*(reqs-1)
							}
							if err := recordPassUsageTx(ctx, conn, f.cfg, nonstopAcct, tc.tier, f.at(day, h), 0, 0, u); err != nil {
								return err
							}
						}
						if h%3 == 0 {
							f.store.notePassPacedRefusal(nonstopAcct, f.at(day, h))
						}
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				wantAct, wantPace := PassNonstopActionNone, PassAbusePaceSoft
				if day == 4 {
					wantAct, wantPace = tc.wantAct, tc.wantPace
				}
				f.want(day, wantAct, wantPace)
				var activeHours, activityHours int
				if err := f.store.db.QueryRow(
					`SELECT active_hours, activity_hours FROM pass_nonstop_days WHERE account_id = ? AND day_start_ms = ?`,
					nonstopAcct, f.at(day, 0).UnixMilli(),
				).Scan(&activeHours, &activityHours); err != nil {
					t.Fatal(err)
				}
				if activeHours != 0 {
					t.Fatalf("day %d: active_hours %d, want 0", day, activeHours)
				}
				if tc.hourUnits >= f.cfg.AbusePacing.SoftPaceFor(tc.tier) {
					if activityHours < f.cfg.AbusePacing.Nonstop.MinActiveHours {
						t.Fatalf("day %d: activity_hours %d, want >= %d", day, activityHours, f.cfg.AbusePacing.Nonstop.MinActiveHours)
					}
				} else if activityHours != 0 {
					t.Fatalf("day %d: activity_hours %d, want 0", day, activityHours)
				}
			}
		})
	}
}
