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

// Slow-lane token bucket (unlimited_plan.slow_lane_burst_units > 0).

const bucketTestBurst int64 = 100_000

// bucketTestConfig puts every account past its daily allowance after one
// tiny close, at a fixed pace of rate units/hour per seat (no decay).
func bucketTestConfig(store *Store, rate int64) config.UnlimitedPlanConfig {
	cfg := slowLaneTestConfig(store)
	cfg.FairUseUnitsPerDay = 1
	cfg.SlowLaneStartUnitsPerHour = rate
	cfg.SlowLaneFloorUnitsPerHour = rate
	cfg.SlowLaneDecayStepUnits = 1_000_000_000_000
	cfg.SlowLaneBurstUnits = bucketTestBurst
	cfg.SlowLaneInflightPerSeat = 2
	cfg.SlowLaneProvisionalMinUnits = 4_000
	cfg.SlowLaneProvisionalMaxUnits = 150_000
	cfg.SlowLaneMaxReportedWaitS = 3_600
	cfg.FairUseInputWeightPPM = 250_000
	store.SetUnlimitedPlanConfig(cfg)
	return cfg
}

func admitBucketTest(t *testing.T, store *Store, accountID, requestID string, now time.Time) (RoutedHold, error) {
	t.Helper()
	return store.AdmitRoutedHold(context.Background(), RoutedHoldAdmission{
		AccountID:           accountID,
		RequestID:           requestID,
		Model:               slowLaneModel,
		NormalizedModel:     slowLaneModel,
		Funding:             RoutedFundingAuto,
		MaxPromptTokens:     2_000_000,
		MaxOutputTokens:     500_000,
		PromptRatePerMtok:   50_000,
		CompletionRateMtok:  250_000,
		GlobalMultiplierPPM: 1_000_000,
		Now:                 now,
	})
}

func mustAdmitBucket(t *testing.T, store *Store, accountID, requestID string, now time.Time) RoutedHold {
	t.Helper()
	h, err := admitBucketTest(t, store, accountID, requestID, now)
	if err != nil || !h.UnlimitedApplied {
		t.Fatalf("admit %s at %s: %+v %v", requestID, now.Format(time.RFC3339Nano), h, err)
	}
	return h
}

// enterBucketSlowLane subscribes accountID and closes one request that uses
// exactly the daily allowance, so the account is in the slow lane with a
// full bucket and nothing paced yet.
func enterBucketSlowLane(t *testing.T, store *Store, accountID string, agents int, now time.Time) {
	t.Helper()
	subscribeAgentsForTest(t, store, accountID, agents, now)
	h := mustAdmitBucket(t, store, accountID, accountID+"-entry", now)
	closeUnlimitedTest(t, store, h.HoldID, 0, 0, int64(agents), now)
	st, err := store.GetUnlimitedStatus(context.Background(), accountID, now)
	if err != nil || !st.SlowLane {
		t.Fatalf("account must be in the slow lane: %+v %v", st, err)
	}
}

type paceRowForTest struct{ next, balance, updated, ewma int64 }

func readPaceRow(t *testing.T, store *Store, accountID string) paceRowForTest {
	t.Helper()
	var r paceRowForTest
	if err := store.db.QueryRowContext(context.Background(), `SELECT next_admit_ms, balance_units, updated_ms, ewma_units FROM unlimited_pace WHERE account_id = ?`, accountID).
		Scan(&r.next, &r.balance, &r.updated, &r.ewma); err != nil {
		t.Fatalf("read unlimited_pace %s: %v", accountID, err)
	}
	return r
}

func holdProvisional(t *testing.T, store *Store, holdID string) int64 {
	t.Helper()
	var p int64
	if err := store.db.QueryRowContext(context.Background(), `SELECT unlimited_provisional_units FROM routed_holds WHERE hold_id = ?`, holdID).Scan(&p); err != nil {
		t.Fatalf("read provisional of %s: %v", holdID, err)
	}
	return p
}

// Test 1: a warm agent trace (3k units a turn, a turn every 60 s, each
// running 90 s so two are often open) is never paced at either pace.
func TestUnlimitedBucketWarmTraceNeverPaced(t *testing.T) {
	for _, rate := range []int64{400_000, 200_000} {
		t.Run(fmt.Sprintf("rate_%d", rate), func(t *testing.T) {
			store := openTestBillingStore(t)
			bucketTestConfig(store, rate)
			t0 := time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC)
			enterBucketSlowLane(t, store, "acct_warm", 1, t0)
			var open []RoutedHold
			start := t0.Add(time.Minute)
			for k := 0; k < 6*60; k++ {
				at := start.Add(time.Duration(k) * time.Minute)
				h, err := admitBucketTest(t, store, "acct_warm", fmt.Sprintf("warm-%d", k), at)
				if err != nil || !h.UnlimitedApplied || h.UnlimitedLane != UnlimitedLaneSlow {
					t.Fatalf("turn %d at +%s paced or refused: %+v %v", k, at.Sub(start), h, err)
				}
				open = append(open, h)
				if len(open) == 2 {
					// The previous turn closes 30 s after this one starts:
					// 10k uncached prompt (2.5k units) + 500 output = 3k.
					closeUnlimitedTest(t, store, open[0].HoldID, 10_000, 0, 500, at.Add(30*time.Second))
					open = open[1:]
				}
			}
			if r := readPaceRow(t, store, "acct_warm"); r.balance <= 0 {
				t.Fatalf("warm trace drained the bucket: %+v", r)
			}
		})
	}
}

// Test 2: cold turns spend the burst; once it is spent, the wait is exactly
// the time to refill the shortfall.
func TestUnlimitedBucketColdTurnsSpendBurstThenWaitShortfall(t *testing.T) {
	store := openTestBillingStore(t)
	bucketTestConfig(store, 400_000)
	t0 := time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC)
	enterBucketSlowLane(t, store, "acct_cold", 1, t0)
	t1 := t0.Add(time.Minute)

	h := mustAdmitBucket(t, store, "acct_cold", "cold-1", t1)
	closeUnlimitedTest(t, store, h.HoldID, 0, 0, 48_000, t1)
	if r := readPaceRow(t, store, "acct_cold"); r.balance != bucketTestBurst-48_000 {
		t.Fatalf("balance after one cold turn = %d, want %d", r.balance, bucketTestBurst-48_000)
	}
	h = mustAdmitBucket(t, store, "acct_cold", "cold-2", t1) // immediate
	closeUnlimitedTest(t, store, h.HoldID, 0, 0, 48_000, t1)
	h = mustAdmitBucket(t, store, "acct_cold", "cold-3", t1) // 4k left: still immediate
	closeUnlimitedTest(t, store, h.HoldID, 0, 0, 48_000, t1)
	if r := readPaceRow(t, store, "acct_cold"); r.balance != bucketTestBurst-3*48_000 {
		t.Fatalf("balance after three cold turns = %d, want %d", r.balance, bucketTestBurst-3*48_000)
	}
	// Bucket closes record the same floor as the legacy clock (12), below
	// the current contract, so a binary rollback stays possible.
	if f := compatFloorForTest(t, store); f != billingCompatContractUnlimitedAgents || f >= billingCompatContract {
		t.Fatalf("compat floor after bucket closes = %d, want %d (< contract %d)", f, billingCompatContractUnlimitedAgents, billingCompatContract)
	}
	// Shortfall 44k (+1 unit to be positive) at 400k/h: ceil(44001 * 3600000 / 400000) ms.
	const wantMs = 396_009
	_, err := admitBucketTest(t, store, "acct_cold", "cold-4", t1)
	if got := paceWait(t, err); got != wantMs*time.Millisecond {
		t.Fatalf("wait = %s, want %dms", got, wantMs)
	}
	if _, err := admitBucketTest(t, store, "acct_cold", "cold-4", t1.Add((wantMs-1)*time.Millisecond)); !errors.Is(err, ErrUnlimitedPaced) {
		t.Fatalf("admit 1ms early: %v, want paced", err)
	}
	mustAdmitBucket(t, store, "acct_cold", "cold-4", t1.Add(wantMs*time.Millisecond))
}

// Test 3: back-to-back 133k-unit requests (500k uncached prompt + 8k output,
// 60 s each) at the in-flight limit for a simulated 24 h never exceed
// burst + pace * 24h + in-flight * 133k, at both paces, with 1 and 2 seats
// and with 2 and 5 requests in flight per seat (5 also at the 5-seat maximum).
func TestUnlimitedBucketAbuseBoundedOver24h(t *testing.T) {
	const reqUnits int64 = 133_000
	for _, rate := range []int64{400_000, 200_000} {
		for _, agents := range []int{1, 2, UnlimitedMaxAgents} {
			for _, perSeat := range []int{2, config.MaxSlowLaneInflightPerSeat} {
				if agents == UnlimitedMaxAgents && perSeat != config.MaxSlowLaneInflightPerSeat {
					continue
				}
				t.Run(fmt.Sprintf("rate_%d_seats_%d_inflight_%d", rate, agents, perSeat), func(t *testing.T) {
					store := openTestBillingStore(t)
					cfg := bucketTestConfig(store, rate)
					// Keep rolling mode for this continuous 24h slow-lane bound
					// test (start = t0+1s .. end = t0+24h+1s crosses the fixed
					// daily reset boundary at t0+24h).
					cfg.DailyResetMode = UnlimitedDailyResetRolling
					cfg.SlowLaneInflightPerSeat = perSeat
					store.SetUnlimitedPlanConfig(cfg)
					t0 := time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC)
					acct := fmt.Sprintf("acct_abuse_%d_%d_%d", rate, agents, perSeat)
					enterBucketSlowLane(t, store, acct, agents, t0)
					n := int64(agents)
					inflight := int64(perSeat * agents)
					start := t0.Add(time.Second)
					end := start.Add(24 * time.Hour)

					type openHold struct {
						id      string
						closeAt time.Time
					}
					var open []openHold
					var total int64
					var admits int
					var maxOpen int64
					now := start
					for seq := 0; now.Before(end); {
						// Close everything due.
						kept := open[:0]
						for _, h := range open {
							if !h.closeAt.After(now) {
								closeUnlimitedTest(t, store, h.id, 500_000, 0, 8_000, h.closeAt)
								total += reqUnits
							} else {
								kept = append(kept, h)
							}
						}
						open = kept
						// Admit as many as the coordinator allows.
						var retry time.Duration
						for {
							seq++
							h, err := admitBucketTest(t, store, acct, fmt.Sprintf("abuse-%d", seq), now)
							if err != nil {
								retry = paceWait(t, err)
								break
							}
							if !h.UnlimitedApplied {
								t.Fatalf("abuse admit not under the plan: %+v", h)
							}
							admits++
							open = append(open, openHold{h.HoldID, now.Add(time.Minute)})
							if int64(len(open)) > inflight {
								t.Fatalf("%d open holds, in-flight limit %d", len(open), inflight)
							}
							maxOpen = max(maxOpen, int64(len(open)))
						}
						next := now.Add(retry)
						for _, h := range open {
							if h.closeAt.Before(next) {
								next = h.closeAt
							}
						}
						now = next
					}
					for _, h := range open {
						closeUnlimitedTest(t, store, h.id, 500_000, 0, 8_000, h.closeAt)
						total += reqUnits
					}
					// The in-flight limit is reached (while the moving average
					// is still at the provisional floor), so it is exercised.
					if maxOpen != inflight {
						t.Fatalf("at most %d holds open at once, want the in-flight limit %d", maxOpen, inflight)
					}
					bound := bucketTestBurst*n + rate*n*24 + inflight*reqUnits
					if total > bound {
						t.Fatalf("abuse settled %d units in 24h, bound %d", total, bound)
					}
					// The attacker does get the pace: the test drives real load.
					if floor := rate * n * 24 * 9 / 10; total < floor {
						t.Fatalf("abuse settled only %d units, want at least %d (admits %d)", total, floor, admits)
					}
					if r := readPaceRow(t, store, acct); r.balance > 0 && total > rate*n*24 {
						t.Fatalf("throughput above the pace with a positive balance: %+v total %d", r, total)
					}
				})
			}
		}
	}
}

// Test 4: debt carries past the reported-wait cap: Retry-After is clamped,
// the balance is not.
func TestUnlimitedBucketDebtCarriesPastReportedCap(t *testing.T) {
	store := openTestBillingStore(t)
	cfg := bucketTestConfig(store, 200_000)
	t0 := time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC)
	enterBucketSlowLane(t, store, "acct_debt", 1, t0)
	t1 := t0.Add(time.Minute)
	h := mustAdmitBucket(t, store, "acct_debt", "debt-1", t1)
	closeUnlimitedTest(t, store, h.HoldID, 0, 0, 380_000, t1)
	if r := readPaceRow(t, store, "acct_debt"); r.balance != bucketTestBurst-380_000 {
		t.Fatalf("balance = %d, want %d", r.balance, bucketTestBurst-380_000)
	}
	// 280001 units at 200k/h = 5040.018 s, about 1.4 h; reported as 1 h.
	_, err := admitBucketTest(t, store, "acct_debt", "debt-2", t1)
	if got := paceWait(t, err); got != time.Hour {
		t.Fatalf("reported wait = %s, want the 1h cap", got)
	}
	if r := readPaceRow(t, store, "acct_debt"); r.balance != bucketTestBurst-380_000 {
		t.Fatalf("an admit must not change the balance: %d", r.balance)
	}
	st, err := store.GetUnlimitedStatus(context.Background(), "acct_debt", t1)
	if want := t1.Add(5_040_018 * time.Millisecond).UTC().Format(time.RFC3339); err != nil || st.NextAdmitUTC != want {
		t.Fatalf("status next admit = %q, want %q (%v)", st.NextAdmitUTC, want, err)
	}
	// A lower slow_lane_max_reported_wait_s lowers only the reported wait.
	cfg.SlowLaneMaxReportedWaitS = 600
	store.SetUnlimitedPlanConfig(cfg)
	_, err = admitBucketTest(t, store, "acct_debt", "debt-2", t1)
	if got := paceWait(t, err); got != 600*time.Second {
		t.Fatalf("reported wait with a 600s cap = %s", got)
	}
	cfg.SlowLaneMaxReportedWaitS = 3_600
	store.SetUnlimitedPlanConfig(cfg)
	// After the reported hour the debt is still there: 80001 units left.
	_, err = admitBucketTest(t, store, "acct_debt", "debt-2", t1.Add(time.Hour))
	if got := paceWait(t, err); got != 1_440_018*time.Millisecond {
		t.Fatalf("wait after 1h = %s, want 1440.018s", got)
	}
	mustAdmitBucket(t, store, "acct_debt", "debt-2", t1.Add(5_040_018*time.Millisecond))
}

// Test 5: an admit reserves a provisional charge; a second admit refuses
// while balance - provisional <= 0; closes settle the real units in either
// order and concurrently with no lost debt.
func TestUnlimitedBucketProvisionalAndConcurrentCloses(t *testing.T) {
	store := openTestBillingStore(t)
	bucketTestConfig(store, 400_000)
	ctx := context.Background()
	t0 := time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC)
	t1 := t0.Add(time.Minute)
	setPace := func(acct string, bal, ewma int64) {
		t.Helper()
		if _, err := store.db.ExecContext(ctx, `UPDATE unlimited_pace SET balance_units = ?, updated_ms = ?, ewma_units = ? WHERE account_id = ?`, bal, t1.UnixMilli(), ewma, acct); err != nil {
			t.Fatal(err)
		}
	}

	enterBucketSlowLane(t, store, "acct_prov", 1, t0)
	setPace("acct_prov", 30_000, 40_000)
	a := mustAdmitBucket(t, store, "acct_prov", "prov-a", t1)
	if p := holdProvisional(t, store, a.HoldID); p != 40_000 {
		t.Fatalf("provisional = %d, want the 40k average", p)
	}
	_, err := admitBucketTest(t, store, "acct_prov", "prov-b", t1)
	if got := paceWait(t, err); got != unlimitedSlowLaneBusyRetry {
		t.Fatalf("second admit with balance 30k - provisional 40k: wait %s, want the %s busy wait", got, unlimitedSlowLaneBusyRetry)
	}
	closeUnlimitedTest(t, store, a.HoldID, 0, 0, 10_000, t1)
	if r := readPaceRow(t, store, "acct_prov"); r.balance != 20_000 || r.ewma != (3*40_000+10_000)/4 {
		t.Fatalf("after close: %+v, want balance 20000 ewma %d", r, (3*40_000+10_000)/4)
	}
	mustAdmitBucket(t, store, "acct_prov", "prov-b", t1) // the provisional is released

	// Either order, and concurrently: balance 100k - 10k - 20k = 70k.
	for i, order := range [][2]int{{0, 1}, {1, 0}, {-1, -1}} {
		acct := fmt.Sprintf("acct_order_%d", i)
		enterBucketSlowLane(t, store, acct, 1, t0)
		setPace(acct, 100_000, 4_000)
		holds := []RoutedHold{mustAdmitBucket(t, store, acct, acct+"-x", t1), mustAdmitBucket(t, store, acct, acct+"-y", t1)}
		units := []int64{10_000, 20_000}
		if order[0] < 0 {
			var wg sync.WaitGroup
			errs := make(chan error, 2)
			for j := range holds {
				wg.Add(1)
				go func(j int) {
					defer wg.Done()
					_, err := store.CloseRoutedHold(ctx, RoutedCloseInput{HoldID: holds[j].HoldID, CompletionTokens: units[j], SettleReason: "completed", Now: t1})
					errs <- err
				}(j)
			}
			wg.Wait()
			close(errs)
			for err := range errs {
				if err != nil {
					t.Fatalf("concurrent close: %v", err)
				}
			}
		} else {
			for _, j := range order {
				closeUnlimitedTest(t, store, holds[j].HoldID, 0, 0, units[j], t1)
			}
		}
		if r := readPaceRow(t, store, acct); r.balance != 70_000 {
			t.Fatalf("%s: balance = %d, want 70000", acct, r.balance)
		}
	}
}

// Test 6: idle time refills the bucket up to the burst and no further.
func TestUnlimitedBucketIdleRefillCappedAtBurst(t *testing.T) {
	row := unlimitedPaceRow{found: true, balance: -280_000, updatedMs: 1_000}
	if got := row.balanceAt(1_000+10*unlimitedHourMs, bucketTestBurst, 200_000); got != bucketTestBurst {
		t.Fatalf("balance after 10h idle = %d, want %d", got, bucketTestBurst)
	}
	if got := row.balanceAt(1_000+unlimitedHourMs, bucketTestBurst, 200_000); got != -80_000 {
		t.Fatalf("balance after 1h = %d, want -80000", got)
	}
	if got := (unlimitedPaceRow{}).balanceAt(5, bucketTestBurst, 200_000); got != bucketTestBurst {
		t.Fatalf("a new bucket starts full: %d", got)
	}
	// A legacy clock row (no bucket state) keeps its outstanding debt.
	legacy := unlimitedPaceRow{found: true, nextAdmitMs: 1_000 + unlimitedHourMs}
	if got := legacy.balanceAt(1_000, bucketTestBurst, 200_000); got != bucketTestBurst-200_000 {
		t.Fatalf("legacy debt on switch = %d, want %d", got, bucketTestBurst-200_000)
	}
	// So does clock debt a binary without the bucket added past the
	// bucket's own mirror (here 2h at 200k/h on top of a 50k balance).
	mixed := unlimitedPaceRow{found: true, balance: 50_000, updatedMs: 1_000, mirrorMs: 1_000, nextAdmitMs: 1_000 + 2*unlimitedHourMs}
	if got := mixed.balanceAt(1_000, bucketTestBurst, 200_000); got != 50_000-400_000 {
		t.Fatalf("clock debt over a bucket row = %d, want %d", got, 50_000-400_000)
	}
	// ...and over a drained bucket: the debt adds, it is not hidden by a
	// low balance.
	drained := unlimitedPaceRow{found: true, balance: 1, updatedMs: 1_000, mirrorMs: 1_000, nextAdmitMs: 1_000 + unlimitedHourMs/4}
	if got := drained.balanceAt(1_000, bucketTestBurst, 200_000); got != 1-50_000 {
		t.Fatalf("clock debt over a drained bucket = %d, want %d", got, 1-50_000)
	}
	// The bucket's own mirror never binds, even when the pace rises after
	// the close (written at 200k/h, read at 400k/h).
	own := unlimitedPaceRow{found: true, balance: -400_000, updatedMs: 1_000}
	own.nextAdmitMs = unlimitedBucketNextAdmitMs(1_000, own.balance, 200_000)
	own.mirrorMs = own.nextAdmitMs
	for _, rate := range []int64{200_000, 400_000} {
		for _, dt := range []int64{0, 1, 60_000, unlimitedHourMs / 2, 2 * unlimitedHourMs, 10 * unlimitedHourMs} {
			want := min(-400_000+unlimitedRefillUnits(dt, rate), bucketTestBurst)
			if got := own.balanceAt(1_000+dt, bucketTestBurst, rate); got != want {
				t.Fatalf("own mirror at %d/h +%dms: %d, want %d", rate, dt, got, want)
			}
		}
	}

	store := openTestBillingStore(t)
	bucketTestConfig(store, 200_000)
	t0 := time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC)
	enterBucketSlowLane(t, store, "acct_idle", 1, t0)
	t1 := t0.Add(time.Minute)
	h := mustAdmitBucket(t, store, "acct_idle", "idle-1", t1)
	closeUnlimitedTest(t, store, h.HoldID, 0, 0, 380_000, t1)
	t2 := t1.Add(10 * time.Hour)
	h = mustAdmitBucket(t, store, "acct_idle", "idle-2", t2)
	closeUnlimitedTest(t, store, h.HoldID, 0, 0, 1_000, t2)
	if r := readPaceRow(t, store, "acct_idle"); r.balance != bucketTestBurst-1_000 {
		t.Fatalf("balance after 10h idle and a 1k close = %d, want %d", r.balance, bucketTestBurst-1_000)
	}
}

// Test 7: a 2-seat account gets twice the pace, burst and in-flight limit.
func TestUnlimitedBucketTwoSeatsDouble(t *testing.T) {
	store := openTestBillingStore(t)
	bucketTestConfig(store, 400_000)
	t0 := time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC)
	t1 := t0.Add(time.Minute)

	// Burst: a 199k close leaves 2-seat credit (200k) but drains 1 seat.
	enterBucketSlowLane(t, store, "acct_two", 2, t0)
	h := mustAdmitBucket(t, store, "acct_two", "two-big", t1)
	closeUnlimitedTest(t, store, h.HoldID, 0, 0, 199_000, t1)
	if r := readPaceRow(t, store, "acct_two"); r.balance != 1_000 {
		t.Fatalf("2-seat balance = %d, want 1000", r.balance)
	}
	enterBucketSlowLane(t, store, "acct_one", 1, t0)
	h = mustAdmitBucket(t, store, "acct_one", "one-big", t1)
	closeUnlimitedTest(t, store, h.HoldID, 0, 0, 199_000, t1)
	if r := readPaceRow(t, store, "acct_one"); r.balance != bucketTestBurst-199_000 {
		t.Fatalf("1-seat balance = %d, want %d", r.balance, bucketTestBurst-199_000)
	}
	// Pace: 99001 units at 400k/h vs 800k/h.
	_, err := admitBucketTest(t, store, "acct_one", "one-next", t1)
	if got := paceWait(t, err); got != 891_009*time.Millisecond {
		t.Fatalf("1-seat wait = %s, want 891.009s", got)
	}
	if _, err := store.db.Exec(`UPDATE unlimited_pace SET balance_units = -99000 WHERE account_id = 'acct_two'`); err != nil {
		t.Fatal(err)
	}
	_, err = admitBucketTest(t, store, "acct_two", "two-next", t1)
	if got := paceWait(t, err); got != 445_505*time.Millisecond {
		t.Fatalf("2-seat wait = %s, want 445.505s (twice the pace)", got)
	}

	// In flight: 2 per seat.
	enterBucketSlowLane(t, store, "acct_two_inflight", 2, t0)
	for i := 0; i < 4; i++ {
		mustAdmitBucket(t, store, "acct_two_inflight", fmt.Sprintf("two-if-%d", i), t1)
	}
	_, err = admitBucketTest(t, store, "acct_two_inflight", "two-if-4", t1)
	if got := paceWait(t, err); got != unlimitedSlowLaneBusyRetry {
		t.Fatalf("fifth in-flight request on 2 seats: %s, want the busy wait", got)
	}
	enterBucketSlowLane(t, store, "acct_one_inflight", 1, t0)
	for i := 0; i < 2; i++ {
		mustAdmitBucket(t, store, "acct_one_inflight", fmt.Sprintf("one-if-%d", i), t1)
	}
	_, err = admitBucketTest(t, store, "acct_one_inflight", "one-if-2", t1)
	if got := paceWait(t, err); got != unlimitedSlowLaneBusyRetry {
		t.Fatalf("third in-flight request on 1 seat: %s, want the busy wait", got)
	}
}

// Test 10: near the daily allowance, the full-speed concurrency check counts
// provisional charges, not each request's whole prompt bound.
func TestUnlimitedBucketFastLaneBoundaryUsesProvisional(t *testing.T) {
	for _, bucket := range []bool{false, true} {
		t.Run(fmt.Sprintf("bucket_%v", bucket), func(t *testing.T) {
			store := openTestBillingStore(t)
			cfg := bucketTestConfig(store, 400_000)
			cfg.FairUseUnitsPerDay = 1_000_000
			if !bucket {
				cfg.SlowLaneBurstUnits = 0
				cfg.SlowLaneInflightPerSeat = 1
			}
			store.SetUnlimitedPlanConfig(cfg)
			t0 := time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC)
			subscribeAgentsForTest(t, store, "acct_edge", 1, t0)
			h := mustAdmitBucket(t, store, "acct_edge", "edge-0", t0)
			closeUnlimitedTest(t, store, h.HoldID, 0, 0, 400_000, t0)
			h = mustAdmitBucket(t, store, "acct_edge", "edge-1", t0)
			closeUnlimitedTest(t, store, h.HoldID, 0, 0, 450_000, t0)
			// 850k used, 150k left. Each request's bound is 2M prompt +
			// 500k output (1M units), but its provisional charge is small
			// (a recent average of 3k units).
			if bucket {
				if _, err := store.db.Exec(`UPDATE unlimited_pace SET ewma_units = 3000 WHERE account_id = 'acct_edge'`); err != nil {
					t.Fatal(err)
				}
			}
			open := mustAdmitBucket(t, store, "acct_edge", "edge-open", t0)
			if open.UnlimitedLane != UnlimitedLaneFast {
				t.Fatalf("lane %q, want fast", open.UnlimitedLane)
			}
			_, err := admitBucketTest(t, store, "acct_edge", "edge-second", t0)
			if bucket {
				if err != nil {
					t.Fatalf("bucket: second fast-lane request refused: %v", err)
				}
				// Provisional charges still bound the overshoot: the two open
				// holds reserve 4k each, and a third at a 150k average
				// (158k in all) exceeds the 150k left.
				if _, err := store.db.Exec(`UPDATE unlimited_pace SET ewma_units = 150000 WHERE account_id = 'acct_edge'`); err != nil {
					t.Fatal(err)
				}
				_, err = admitBucketTest(t, store, "acct_edge", "edge-third", t0)
				if got := paceWait(t, err); got != unlimitedSlowLaneBusyRetry {
					t.Fatalf("bucket: third request past the provisional bound: %v", err)
				}
				return
			}
			if got := paceWait(t, err); got != unlimitedSlowLaneBusyRetry {
				t.Fatalf("legacy: second request %v, want the busy wait from the prompt bound", err)
			}
		})
	}
}

// The legacy clock (burst 0) writes no bucket state.
func TestUnlimitedBucketOffKeepsLegacyClock(t *testing.T) {
	store := openTestBillingStore(t)
	cfg := bucketTestConfig(store, 400_000)
	cfg.SlowLaneBurstUnits = 0
	cfg.SlowLaneInflightPerSeat = 1
	store.SetUnlimitedPlanConfig(cfg)
	t0 := time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC)
	enterBucketSlowLane(t, store, "acct_legacy", 1, t0)
	h := mustAdmitBucket(t, store, "acct_legacy", "legacy-1", t0)
	if p := holdProvisional(t, store, h.HoldID); p != 0 {
		t.Fatalf("legacy hold provisional = %d, want 0", p)
	}
	closeUnlimitedTest(t, store, h.HoldID, 0, 0, 48_000, t0)
	r := readPaceRow(t, store, "acct_legacy")
	var mirror int64
	if err := store.db.QueryRow(`SELECT mirror_next_ms FROM unlimited_pace WHERE account_id = 'acct_legacy'`).Scan(&mirror); err != nil || mirror != 0 {
		t.Fatalf("legacy close wrote mirror_next_ms = %d (%v)", mirror, err)
	}
	if r.balance != 0 || r.updated != 0 || r.ewma != 0 || r.next != t0.Add(432*time.Second).UnixMilli() {
		t.Fatalf("legacy pace row: %+v", r)
	}
	if f := compatFloorForTest(t, store); f != billingCompatContractUnlimitedAgents {
		t.Fatalf("legacy clock compat floor = %d, want %d", f, billingCompatContractUnlimitedAgents)
	}
}

// A close timed before the bucket's last update (a late or reaped close)
// neither moves updated_ms back nor refills the same time twice.
func TestUnlimitedBucketOutOfOrderCloseNoDoubleRefill(t *testing.T) {
	store := openTestBillingStore(t)
	bucketTestConfig(store, 400_000)
	t0 := time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC)
	enterBucketSlowLane(t, store, "acct_ooo", 1, t0)
	t1 := t0.Add(time.Minute)
	a := mustAdmitBucket(t, store, "acct_ooo", "ooo-a", t1)
	b := mustAdmitBucket(t, store, "acct_ooo", "ooo-b", t1)
	closeUnlimitedTest(t, store, a.HoldID, 0, 0, 90_000, t1.Add(10*time.Minute))
	first := readPaceRow(t, store, "acct_ooo")
	closeUnlimitedTest(t, store, b.HoldID, 0, 0, 30_000, t1.Add(5*time.Minute))
	second := readPaceRow(t, store, "acct_ooo")
	if second.updated != first.updated || second.balance != first.balance-30_000 {
		t.Fatalf("out-of-order close: first %+v, second %+v; want same updated_ms and balance %d", first, second, first.balance-30_000)
	}
}

// Tiny incoming requests clamp provisional down to their worst-case
// incomingUnits so a large EWMA does not deadlock them at the daily boundary,
// while incomingUnits == 0 safely retains the EWMA provisional charge.
func TestUnlimitedBucketProvisionalClampedToIncomingUnits(t *testing.T) {
	store := openTestBillingStore(t)
	cfg := bucketTestConfig(store, 400_000)
	cfg.FairUseUnitsPerDay = 100_000
	cfg.SlowLaneProvisionalMinUnits = 4_000
	cfg.SlowLaneProvisionalMaxUnits = 150_000
	store.SetUnlimitedPlanConfig(cfg)
	t0 := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	subscribeAgentsForTest(t, store, "acct_clamp", 1, t0)

	// Push daily usage to 90_000 (10_000 remaining) and EWMA high (50_000).
	hSeed := mustAdmitBucket(t, store, "acct_clamp", "seed", t0)
	closeUnlimitedTest(t, store, hSeed.HoldID, 0, 0, 90_000, t0)

	// Keep one active hold open with provisional 90_000 (exceeds remaining 10_000).
	openHold := mustAdmitBucket(t, store, "acct_clamp", "open-big", t0.Add(time.Second))
	if got := holdProvisional(t, store, openHold.HoldID); got != 90_000 {
		// Sanity: large request still receives unclamped EWMA-based provisional.
		t.Fatalf("large hold provisional = %d, want 90000", got)
	}
	// Manually reduce open hold provisional to 9_000 so remaining headroom is 1_000.
	if _, err := store.db.Exec(`UPDATE routed_holds SET unlimited_provisional_units = 9000 WHERE hold_id = ?`, openHold.HoldID); err != nil {
		t.Fatal(err)
	}

	admitSized := func(reqID string, maxPrompt, maxOutput int64) (RoutedHold, error) {
		return store.AdmitRoutedHold(context.Background(), RoutedHoldAdmission{
			AccountID:           "acct_clamp",
			RequestID:           reqID,
			Model:               slowLaneModel,
			NormalizedModel:     slowLaneModel,
			Funding:             RoutedFundingAuto,
			MaxPromptTokens:     maxPrompt,
			MaxOutputTokens:     maxOutput,
			PromptRatePerMtok:   50_000,
			CompletionRateMtok:  250_000,
			GlobalMultiplierPPM: 1_000_000,
			Now:                 t0.Add(2 * time.Second),
		})
	}

	// A request whose worst-case incomingUnits (500) fits the remaining 1_000
	// is clamped to 500 and admitted despite the 90_000 EWMA.
	tiny, err := admitSized("tiny-fits", 400, 400) // 400*0.25 + 400 = 500 units
	if err != nil || !tiny.UnlimitedApplied {
		t.Fatalf("tiny request should pass boundary with clamped provisional: hold=%+v err=%v", tiny, err)
	}
	if got := holdProvisional(t, store, tiny.HoldID); got != 500 {
		t.Fatalf("tiny hold provisional = %d, want 500", got)
	}

	// A larger request (incomingUnits = 5_000) still blocks at the boundary
	// with daily_boundary_open_hold.
	_, err = admitSized("bigger-blocked", 4_000, 4_000)
	var pe *UnlimitedPaceError
	if !errors.As(err, &pe) || pe.Reason != UnlimitedPaceReasonDailyBoundaryOpenHold {
		t.Fatalf("expected daily_boundary_open_hold pace error, got %v", err)
	}

	// incomingUnits == 0 (maxPrompt=1 * 0.25 rounded down, maxOutput=0)
	// stays safe by retaining the EWMA provisional charge (never 0).
	_, err = admitSized("zero-units", 1, 0)
	if !errors.As(err, &pe) || pe.Reason != UnlimitedPaceReasonDailyBoundaryOpenHold {
		t.Fatalf("zero-units request must not bypass boundary with provisional=0: got %v", err)
	}
	// Zero-units check must run while tiny is still open; then verify close
	// clamps reported tokens above MaxPromptTokens/MaxOutputTokens to the
	// hold bounds so settled units never exceed incomingUnits (500).
	closeUnlimitedTest(t, store, tiny.HoldID, 5_000, 0, 5_000, t0.Add(3*time.Second))
	var settledPrompt, settledComp int64
	if err := store.db.QueryRow(`SELECT prompt_tokens, completion_tokens FROM routed_billing_charges WHERE hold_id = ?`, tiny.HoldID).Scan(&settledPrompt, &settledComp); err != nil {
		t.Fatal(err)
	}
	if settledPrompt != 400 || settledComp != 400 {
		t.Fatalf("close did not clamp oversized tokens to hold bounds: prompt=%d comp=%d, want 400/400", settledPrompt, settledComp)
	}
}

func TestUnlimitedPaceErrorReasons(t *testing.T) {
	store := openTestBillingStore(t)
	bucketTestConfig(store, 400_000)
	t0 := time.Date(2026, 12, 25, 11, 0, 0, 0, time.UTC)
	enterBucketSlowLane(t, store, "acct_reasons", 1, t0)

	// 1. slow_lane_inflight (2 active holds fills 1 seat * 2 inflight).
	h1 := mustAdmitBucket(t, store, "acct_reasons", "inf-1", t0.Add(time.Second))
	h2 := mustAdmitBucket(t, store, "acct_reasons", "inf-2", t0.Add(time.Second))
	var pe *UnlimitedPaceError
	if _, err := admitBucketTest(t, store, "acct_reasons", "inf-3", t0.Add(time.Second)); !errors.As(err, &pe) || pe.Reason != UnlimitedPaceReasonSlowLaneInflight {
		t.Fatalf("want slow_lane_inflight, got %v", err)
	}

	// 2. slow_lane_provisional (bucket balance > 0, but open provisional exceeds it).
	closeUnlimitedTest(t, store, h1.HoldID, 0, 0, 95_000, t0.Add(2*time.Second))
	if _, err := store.db.Exec(`UPDATE routed_holds SET unlimited_provisional_units = 20000 WHERE hold_id = ?`, h2.HoldID); err != nil {
		t.Fatal(err)
	}
	if _, err := admitBucketTest(t, store, "acct_reasons", "prov-block", t0.Add(2*time.Second)); !errors.As(err, &pe) || pe.Reason != UnlimitedPaceReasonSlowLaneProvisional {
		t.Fatalf("want slow_lane_provisional, got %v", err)
	}

	// 3. slow_lane_bucket (balance <= 0).
	closeUnlimitedTest(t, store, h2.HoldID, 0, 0, 20_000, t0.Add(3*time.Second))
	if _, err := admitBucketTest(t, store, "acct_reasons", "bucket-block", t0.Add(3*time.Second)); !errors.As(err, &pe) || pe.Reason != UnlimitedPaceReasonSlowLaneBucket {
		t.Fatalf("want slow_lane_bucket, got %v", err)
	}

	// 4. NormalizeUnlimitedPaceReason enforces closed vocabulary.
	if got := NormalizeUnlimitedPaceReason("arbitrary_value"); got != "unknown" {
		t.Fatalf("NormalizeUnlimitedPaceReason(arbitrary_value) = %q, want unknown", got)
	}
	if got := NormalizeUnlimitedPaceReason(UnlimitedPaceReasonDailyBoundaryOpenHold); got != UnlimitedPaceReasonDailyBoundaryOpenHold {
		t.Fatalf("valid reason altered: %q", got)
	}
}

// In the slow lane (already past daily allowance), a tiny request with clamped
// provisional still debits the exact clamped units at close and keeps bucket
// accounting consistent.
func TestUnlimitedBucketClampedProvisionalDebtAccounting(t *testing.T) {
	store := openTestBillingStore(t)
	bucketTestConfig(store, 400_000)
	t0 := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	enterBucketSlowLane(t, store, "acct_slow_clamp", 1, t0)
	t1 := t0.Add(time.Minute)

	// Seed high EWMA (90_000) while keeping balance full (100_000 after wait).
	seed := mustAdmitBucket(t, store, "acct_slow_clamp", "seed-ewma", t1)
	closeUnlimitedTest(t, store, seed.HoldID, 0, 0, 90_000, t1)
	before := readPaceRow(t, store, "acct_slow_clamp")

	tiny, err := store.AdmitRoutedHold(context.Background(), RoutedHoldAdmission{
		AccountID:           "acct_slow_clamp",
		RequestID:           "tiny-slow",
		Model:               slowLaneModel,
		NormalizedModel:     slowLaneModel,
		Funding:             RoutedFundingAuto,
		MaxPromptTokens:     400,
		MaxOutputTokens:     400,
		PromptRatePerMtok:   50_000,
		CompletionRateMtok:  250_000,
		GlobalMultiplierPPM: 1_000_000,
		Now:                 t1,
	})
	if err != nil || !tiny.UnlimitedApplied || tiny.UnlimitedLane != UnlimitedLaneSlow {
		t.Fatalf("tiny slow-lane admit failed: hold=%+v err=%v", tiny, err)
	}
	if got := holdProvisional(t, store, tiny.HoldID); got != 500 {
		t.Fatalf("tiny slow-lane provisional = %d, want 500", got)
	}
	// Oversized close tokens clamp to (400, 400) -> 500 units debited.
	closeUnlimitedTest(t, store, tiny.HoldID, 10_000, 0, 10_000, t1)
	after := readPaceRow(t, store, "acct_slow_clamp")
	if after.balance != before.balance-500 {
		t.Fatalf("slow-lane balance = %d, want %d (exact 500-unit debit)", after.balance, before.balance-500)
	}
}

// setBucketForTest puts accountID's bucket at balance bal with moving
// average ewma as of now, with no deferred debt and no clock debt.
func setBucketForTest(t *testing.T, store *Store, accountID string, bal, ewma int64, now time.Time) {
	t.Helper()
	if _, err := store.db.ExecContext(context.Background(), `
UPDATE unlimited_pace
   SET next_admit_ms = 0, balance_units = ?, updated_ms = ?, ewma_units = ?, mirror_next_ms = 0, deferred_units = 0
 WHERE account_id = ?`, bal, now.UnixMilli(), ewma, accountID); err != nil {
		t.Fatalf("seed unlimited_pace %s: %v", accountID, err)
	}
}

// Issue #678: with slow_lane_inflight_per_seat = 5, up to 5 x agents small
// or cached turns run at once in the slow lane; the next one gets the 2 s
// busy wait (slow_lane_inflight), and the open provisional charges, not the
// in-flight limit, are what bound concurrency when the balance is low.
func TestUnlimitedBucketFiveInflightPerSeat(t *testing.T) {
	newStore := func(t *testing.T) (*Store, config.UnlimitedPlanConfig) {
		store := openTestBillingStore(t)
		cfg := bucketTestConfig(store, 400_000)
		cfg.SlowLaneInflightPerSeat = 5
		store.SetUnlimitedPlanConfig(cfg)
		return store, cfg
	}
	t0 := time.Date(2026, 12, 28, 9, 0, 0, 0, time.UTC)
	t1 := t0.Add(time.Minute)

	for _, agents := range []int{1, 2} {
		t.Run(fmt.Sprintf("seats_%d_full_bucket", agents), func(t *testing.T) {
			store, cfg := newStore(t)
			acct := fmt.Sprintf("acct_five_%d", agents)
			enterBucketSlowLane(t, store, acct, agents, t0)
			burst := cfg.SlowLaneBurstUnits * int64(agents)
			// Small or cached turns: a moving average under the provisional
			// floor, so each hold reserves slow_lane_provisional_min_units.
			setBucketForTest(t, store, acct, burst, 1_000, t1)
			limit := 5 * agents
			var holds []RoutedHold
			for i := 0; i < limit; i++ {
				h := mustAdmitBucket(t, store, acct, fmt.Sprintf("five-%d", i), t1)
				if h.UnlimitedLane != UnlimitedLaneSlow {
					t.Fatalf("hold %d lane %q, want slow", i, h.UnlimitedLane)
				}
				if p := holdProvisional(t, store, h.HoldID); p != cfg.SlowLaneProvisionalMinUnits {
					t.Fatalf("hold %d provisional %d, want the %d floor", i, p, cfg.SlowLaneProvisionalMinUnits)
				}
				holds = append(holds, h)
			}
			var pe *UnlimitedPaceError
			_, err := admitBucketTest(t, store, acct, "five-over", t1)
			if !errors.As(err, &pe) || pe.Reason != UnlimitedPaceReasonSlowLaneInflight || pe.RetryAfter != unlimitedSlowLaneBusyRetry {
				t.Fatalf("admit %d with %d open: %v, want slow_lane_inflight busy wait", limit+1, limit, err)
			}
			// Each close settles its real units; the provisional charges
			// are released, never taken from the balance.
			for _, h := range holds {
				closeUnlimitedTest(t, store, h.HoldID, 0, 0, 3_000, t1)
			}
			if r := readPaceRow(t, store, acct); r.balance != burst-int64(limit)*3_000 {
				t.Fatalf("balance after %d closes of 3000 = %d, want %d", limit, r.balance, burst-int64(limit)*3_000)
			}
			for i := 0; i < limit; i++ {
				mustAdmitBucket(t, store, acct, fmt.Sprintf("five-again-%d", i), t1)
			}
		})
	}

	// avail = balance - sum(open provisional) excludes the incoming request's
	// own charge, so the n-th concurrent turn is admitted while the n-1 open
	// charges are below the balance: 5 floor-sized turns need balance > 16k.
	t.Run("provisional_floor_boundary", func(t *testing.T) {
		for _, tc := range []struct {
			bal   int64
			admit int
		}{{16_001, 5}, {16_000, 4}, {12_001, 4}, {4_001, 2}, {1, 1}} {
			store, cfg := newStore(t)
			acct := fmt.Sprintf("acct_five_floor_%d", tc.bal)
			enterBucketSlowLane(t, store, acct, 1, t0)
			setBucketForTest(t, store, acct, tc.bal, 0, t1)
			for i := 0; i < tc.admit; i++ {
				mustAdmitBucket(t, store, acct, fmt.Sprintf("floor-%d", i), t1)
			}
			var pe *UnlimitedPaceError
			if tc.admit == 5 {
				if _, err := admitBucketTest(t, store, acct, "floor-over", t1); !errors.As(err, &pe) || pe.Reason != UnlimitedPaceReasonSlowLaneInflight || pe.RetryAfter != unlimitedSlowLaneBusyRetry {
					t.Fatalf("balance %d: sixth admit %v, want slow_lane_inflight busy wait", tc.bal, err)
				}
				continue
			}
			if _, err := admitBucketTest(t, store, acct, "floor-over", t1); !errors.As(err, &pe) || pe.Reason != UnlimitedPaceReasonSlowLaneProvisional || pe.RetryAfter != unlimitedSlowLaneBusyRetry {
				t.Fatalf("balance %d (min %d): admit %d = %v, want slow_lane_provisional busy wait", tc.bal, cfg.SlowLaneProvisionalMinUnits, tc.admit+1, err)
			}
		}
	})

	// Larger average turns reserve more, so fewer run at once on the same
	// balance: a 30k average fits 4 on a full 100k bucket (open 90k < 100k
	// before the 4th), and the 5th waits on provisional charges, not on the
	// in-flight limit. A close releases its charge and admits the next.
	t.Run("larger_average_limits_concurrency", func(t *testing.T) {
		store, _ := newStore(t)
		acct := "acct_five_ewma"
		enterBucketSlowLane(t, store, acct, 1, t0)
		setBucketForTest(t, store, acct, bucketTestBurst, 30_000, t1)
		var holds []RoutedHold
		for i := 0; i < 4; i++ {
			holds = append(holds, mustAdmitBucket(t, store, acct, fmt.Sprintf("ewma-%d", i), t1))
		}
		var pe *UnlimitedPaceError
		if _, err := admitBucketTest(t, store, acct, "ewma-4", t1); !errors.As(err, &pe) || pe.Reason != UnlimitedPaceReasonSlowLaneProvisional {
			t.Fatalf("5th admit with 120k provisional open on 100k: %v, want slow_lane_provisional", err)
		}
		// A small cached close: 40k cached prompt (200 units) + 1k output.
		closeUnlimitedTest(t, store, holds[0].HoldID, 40_000, 40_000, 1_000, t1)
		mustAdmitBucket(t, store, acct, "ewma-4", t1)
	})
}

// The largest slow_lane_inflight_per_seat equals the Unlimited streams per
// seat (config cannot import billing), so a change to one must change the
// other.
func TestSlowLaneInflightMaxMatchesSlotsPerSeat(t *testing.T) {
	if config.MaxSlowLaneInflightPerSeat != UnlimitedSlotsPerSeat {
		t.Fatalf("config.MaxSlowLaneInflightPerSeat = %d, UnlimitedSlotsPerSeat = %d", config.MaxSlowLaneInflightPerSeat, UnlimitedSlotsPerSeat)
	}
}
