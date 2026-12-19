package billing

import (
	"context"
	"errors"
	"fmt"
	"math"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/config"
)

// Deferred-debt spreading (unlimited_plan.slow_lane_close_debit_cap_s > 0)
// on top of the slow-lane token bucket.

const deferTestCapS int64 = 210

func deferTestConfig(store *Store, rate int64) config.UnlimitedPlanConfig {
	cfg := bucketTestConfig(store, rate)
	cfg.SlowLaneCloseDebitCapS = deferTestCapS
	cfg.SlowLaneDeferredMaxUnits = config.DefaultSlowLaneDeferredMaxUnits
	store.SetUnlimitedPlanConfig(cfg)
	return cfg
}

func readDeferred(t *testing.T, store *Store, accountID string) int64 {
	t.Helper()
	var d int64
	if err := store.db.QueryRowContext(context.Background(), `SELECT deferred_units FROM unlimited_pace WHERE account_id = ?`, accountID).Scan(&d); err != nil {
		t.Fatalf("read deferred_units %s: %v", accountID, err)
	}
	return d
}

// drainBucket closes one slow-lane request of one unit less than the burst
// at now, so the balance is 1 (just admissible) with no deferred debt: a
// steadily paced account.
func drainBucket(t *testing.T, store *Store, accountID string, now time.Time) {
	t.Helper()
	h := mustAdmitBucket(t, store, accountID, accountID+"-drain", now)
	closeUnlimitedTest(t, store, h.HoldID, 0, 0, bucketTestBurst-1, now)
	if r := readPaceRow(t, store, accountID); r.balance != 1 || readDeferred(t, store, accountID) != 0 {
		t.Fatalf("drained bucket: %+v deferred %d", r, readDeferred(t, store, accountID))
	}
}

// A cold 31.6k-unit and a cold 168k-unit request on a drained bucket at the
// 400k/h and 200k/h paces leave a wait of at most the 210 s cap (within the
// gateway's default 210 s hold, so the client sees no 429 at all); the rest
// of the units is deferred debt, not forgiven.
func TestUnlimitedDeferColdRequestWaitWithinCap(t *testing.T) {
	for _, rate := range []int64{400_000, 200_000} {
		for _, tc := range []struct {
			name   string
			prompt int64 // uncached, weighted 0.25
			units  int64
		}{
			{"31.6k", 126_400, 31_600},
			{"168k", 672_000, 168_000},
		} {
			t.Run(fmt.Sprintf("rate_%d_%s", rate, tc.name), func(t *testing.T) {
				store := openTestBillingStore(t)
				deferTestConfig(store, rate)
				t0 := time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC)
				acct := "acct_cold_defer"
				enterBucketSlowLane(t, store, acct, 1, t0)
				t1 := t0.Add(time.Minute)
				drainBucket(t, store, acct, t1)
				h := mustAdmitBucket(t, store, acct, "cold", t1)
				closeUnlimitedTest(t, store, h.HoldID, tc.prompt, 0, 0, t1)
				lim := unlimitedLimitsFor(deferTestConfig(store, rate), 1)
				c := lim.closeCapUnits(rate)
				r := readPaceRow(t, store, acct)
				d := readDeferred(t, store, acct)
				if r.balance != -c || d != tc.units-1-c {
					t.Fatalf("balance %d deferred %d, want %d and %d", r.balance, d, -c, tc.units-1-c)
				}
				_, err := admitBucketTest(t, store, acct, "next", t1)
				wait := paceWait(t, err)
				if wait > time.Duration(deferTestCapS)*time.Second || wait < time.Duration(deferTestCapS-2)*time.Second {
					t.Fatalf("wait %s, want just under the %ds cap", wait, deferTestCapS)
				}
				if _, err := admitBucketTest(t, store, acct, "next", t1.Add(wait-time.Millisecond)); !errors.Is(err, ErrUnlimitedPaced) {
					t.Fatalf("admit 1ms early: %v, want paced", err)
				}
				mustAdmitBucket(t, store, acct, "next", t1.Add(wait))
				// Without deferral the same request waits its whole size at the pace.
				plain := time.Duration(unlimitedRefillWaitMs(tc.units+1, rate)) * time.Millisecond
				if plain <= wait {
					t.Fatalf("plain wait %s not above the deferred wait %s", plain, wait)
				}
				// next_admit_ms is when everything is repaid, so a legacy-clock
				// reader keeps the whole debt.
				if want := t1.UnixMilli() + unlimitedRefillWaitMs(tc.units+1, rate); r.next < want {
					t.Fatalf("next_admit_ms %d earlier than the full repayment %d", r.next, want)
				}
			})
		}
	}
}

// A sustained stream of cold 168k- and 31.6k-unit requests at the in-flight
// limit for a simulated 24 h settles no more than the pace allows (burst +
// pace x 24 h + deferred limit + in-flight overshoot), at both paces and
// with 1 and 2 seats, and still gets the pace.
func TestUnlimitedDeferSustainedHeavyStreamBoundedOver24h(t *testing.T) {
	sizes := []struct{ prompt, units int64 }{{672_000, 168_000}, {126_400, 31_600}, {672_000, 168_000}}
	const maxReq int64 = 168_000
	for _, rate := range []int64{400_000, 200_000} {
		for _, agents := range []int{1, 2} {
			t.Run(fmt.Sprintf("rate_%d_seats_%d", rate, agents), func(t *testing.T) {
				store := openTestBillingStore(t)
				deferTestConfig(store, rate)
				t0 := time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC)
				acct := fmt.Sprintf("acct_defer_abuse_%d_%d", rate, agents)
				enterBucketSlowLane(t, store, acct, agents, t0)
				n := int64(agents)
				inflight := int64(2 * agents)
				start := t0.Add(time.Second)
				end := start.Add(24 * time.Hour)
				type openHold struct {
					id      string
					closeAt time.Time
					prompt  int64
					units   int64
				}
				var open []openHold
				var total int64
				var maxWait time.Duration
				now := start
				for seq := 0; now.Before(end); {
					kept := open[:0]
					for _, h := range open {
						if !h.closeAt.After(now) {
							closeUnlimitedTest(t, store, h.id, h.prompt, 0, 0, h.closeAt)
							total += h.units
						} else {
							kept = append(kept, h)
						}
					}
					open = kept
					var retry time.Duration
					for {
						seq++
						h, err := admitBucketTest(t, store, acct, fmt.Sprintf("s-%d", seq), now)
						if err != nil {
							retry = paceWait(t, err)
							maxWait = max(maxWait, retry)
							break
						}
						if !h.UnlimitedApplied {
							t.Fatalf("admit not under the plan: %+v", h)
						}
						sz := sizes[seq%len(sizes)]
						open = append(open, openHold{h.HoldID, now.Add(time.Minute), sz.prompt, sz.units})
						if int64(len(open)) > inflight {
							t.Fatalf("%d open holds, in-flight limit %d", len(open), inflight)
						}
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
					closeUnlimitedTest(t, store, h.id, h.prompt, 0, 0, h.closeAt)
					total += h.units
				}
				dmax := config.DefaultSlowLaneDeferredMaxUnits * n
				bound := bucketTestBurst*n + rate*n*24 + dmax + 2*inflight*maxReq
				if total > bound {
					t.Fatalf("settled %d units in 24h, bound %d", total, bound)
				}
				if floor := rate * n * 24 * 9 / 10; total < floor {
					t.Fatalf("settled only %d units, want at least %d", total, floor)
				}
				// Outstanding debt at the end is still owed (never forgiven):
				// what was settled beyond burst + pace is all still debt.
				r := readPaceRow(t, store, acct)
				owed := readDeferred(t, store, acct) - min(r.balance, 0)
				if excess := total - (bucketTestBurst*n + rate*n*24); excess > 0 && owed < excess-2*inflight*maxReq {
					t.Fatalf("settled %d past burst+pace but only %d owed", excess, owed)
				}
				if maxWait > time.Hour {
					t.Fatalf("reported wait %s past the 1 h cap", maxWait)
				}
			})
		}
	}
}

// advance conserves refill: balance minus deferred debt moves exactly as a
// bucket with no deferral (until the burst caps it), deferred debt never
// goes negative, and refill past the burst repays deferred debt.
func TestUnlimitedBucketAdvanceConservesRefill(t *testing.T) {
	const rate, burst int64 = 400_000, 100_000
	for _, b := range []unlimitedBucket{{-50_000, 0}, {-50_000, 10_000}, {-50_000, 300_000}, {0, 1}, {99_000, 500_000}, {burst, 40_000}} {
		for _, ms := range []int64{0, 1, 999, 60_000, 210_000, 3_600_000, 36_000_000} {
			got := b.advance(ms, rate, burst, 200_000)
			plain := min(b.bal-b.deferred+unlimitedRefillUnits(ms, rate), burst)
			if got.deferred < 0 || got.bal > burst {
				t.Fatalf("%+v +%dms = %+v: out of range", b, ms, got)
			}
			if got.bal-got.deferred != plain && !(got.bal == burst && got.deferred == 0 && plain == burst) {
				t.Fatalf("%+v +%dms = %+v: net %d, plain bucket %d", b, ms, got, got.bal-got.deferred, plain)
			}
			if got.deferred > 200_000 && got.bal != b.bal {
				t.Fatalf("%+v +%dms = %+v: balance refilled while debt was over the limit", b, ms, got)
			}
			if b.deferred > 0 && got.deferred > 0 && got.bal > b.bal+unlimitedRefillUnits(ms, rate)/2+1 {
				t.Fatalf("%+v +%dms = %+v: balance got more than half the refill while debt was owed", b, ms, got)
			}
		}
	}
	// Saturation never panics or overflows.
	_ = unlimitedBucket{math.MinInt64, math.MaxInt64}.advance(math.MaxInt64, math.MaxInt64, burst, 0)
	if w := unlimitedBucketWhenMs(0, unlimitedBucket{math.MinInt64, math.MaxInt64}, rate, burst, 0, func(x unlimitedBucket) bool { return x.bal > 0 }); w != math.MaxInt64 {
		t.Fatalf("saturated wait = %d", w)
	}
}

// Rollback compatibility.
//   - Off by default: closes write deferred_units = 0 and nothing changes.
//   - A binary without deferral (it never touches deferred_units) leaves the
//     debt there; the next binary that reads it still owes it.
//   - Turning deferral off folds the deferred debt into the balance.
//   - The compat floor is the bucket's own (12), so binary rollback stays
//     possible.
func TestUnlimitedDeferRollbackCompatibility(t *testing.T) {
	if config.DefaultUnlimitedPlanConfig().SlowLaneCloseDebitCapS != 0 {
		t.Fatal("deferral must be off by default")
	}
	t0 := time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC)
	t1 := t0.Add(time.Minute)
	const rate int64 = 400_000

	t.Run("off_by_default", func(t *testing.T) {
		store := openTestBillingStore(t)
		bucketTestConfig(store, rate)
		enterBucketSlowLane(t, store, "acct_off", 1, t0)
		drainBucket(t, store, "acct_off", t1)
		h := mustAdmitBucket(t, store, "acct_off", "big", t1)
		closeUnlimitedTest(t, store, h.HoldID, 672_000, 0, 0, t1)
		if r, d := readPaceRow(t, store, "acct_off"), readDeferred(t, store, "acct_off"); r.balance != 1-168_000 || d != 0 {
			t.Fatalf("off: balance %d deferred %d, want %d and 0", r.balance, d, 1-168_000)
		}
	})

	setup := func(t *testing.T) (*Store, config.UnlimitedPlanConfig, int64) {
		store := openTestBillingStore(t)
		cfg := deferTestConfig(store, rate)
		enterBucketSlowLane(t, store, "acct_rb", 1, t0)
		drainBucket(t, store, "acct_rb", t1)
		h := mustAdmitBucket(t, store, "acct_rb", "big", t1)
		closeUnlimitedTest(t, store, h.HoldID, 672_000, 0, 0, t1)
		d := readDeferred(t, store, "acct_rb")
		if d <= 0 {
			t.Fatalf("no deferred debt to test with")
		}
		return store, cfg, d
	}

	t.Run("older_binary_leaves_debt", func(t *testing.T) {
		store, _, d := setup(t)
		// An older binary's close rewrites every bucket column except
		// deferred_units (it does not know it): balance back to 0 at t2.
		t2 := t1.Add(10 * time.Minute)
		if _, err := store.db.Exec(`UPDATE unlimited_pace SET balance_units = 0, updated_ms = ?, next_admit_ms = ?, mirror_next_ms = ? WHERE account_id = 'acct_rb'`,
			t2.UnixMilli(), t2.UnixMilli(), t2.UnixMilli()); err != nil {
			t.Fatal(err)
		}
		if got := readDeferred(t, store, "acct_rb"); got != d {
			t.Fatalf("deferred after an older write = %d, want %d", got, d)
		}
		// This binary still owes it: balance 0 is not admissible, and the
		// wait is the half-rate refill to a positive balance.
		_, err := admitBucketTest(t, store, "acct_rb", "after", t2)
		if wait := paceWait(t, err); wait != time.Duration(unlimitedRefillWaitMs(1, rate/2))*time.Millisecond {
			t.Fatalf("wait after an older write = %s", wait)
		}
		st, err := store.GetUnlimitedStatus(context.Background(), "acct_rb", t2)
		if err != nil || st.NextAdmitUTC == "" {
			t.Fatalf("status: %+v %v", st, err)
		}
	})

	t.Run("deferral_off_folds_debt", func(t *testing.T) {
		store, cfg, d := setup(t)
		r := readPaceRow(t, store, "acct_rb")
		cfg.SlowLaneCloseDebitCapS = 0
		store.SetUnlimitedPlanConfig(cfg)
		// Admission now sees the plain bucket: balance - deferred.
		folded := r.balance - d
		_, err := admitBucketTest(t, store, "acct_rb", "after", t1)
		if wait, want := paceWait(t, err), time.Duration(unlimitedRefillWaitMs(1-folded, rate))*time.Millisecond; wait != min(want, time.Hour) {
			t.Fatalf("wait with deferral off = %s, want %s", wait, want)
		}
		// The next close writes it into the balance.
		t2 := t1.Add(2 * time.Hour)
		h := mustAdmitBucket(t, store, "acct_rb", "after", t2)
		closeUnlimitedTest(t, store, h.HoldID, 0, 0, 1_000, t2)
		if got := readDeferred(t, store, "acct_rb"); got != 0 {
			t.Fatalf("deferred after a close with deferral off = %d, want 0", got)
		}
		want := min(folded+unlimitedRefillUnits(2*unlimitedHourMs, rate), bucketTestBurst) - 1_000
		if got := readPaceRow(t, store, "acct_rb").balance; got != want {
			t.Fatalf("balance after fold = %d, want %d", got, want)
		}
	})

	t.Run("legacy_clock_keeps_debt", func(t *testing.T) {
		store, cfg, d := setup(t)
		r := readPaceRow(t, store, "acct_rb")
		cfg.SlowLaneCloseDebitCapS = 0
		cfg.SlowLaneBurstUnits = 0
		cfg.SlowLaneInflightPerSeat = 1
		store.SetUnlimitedPlanConfig(cfg)
		// The legacy clock paces from next_admit_ms, which the bucket wrote
		// as the time every unit (deferred included) is repaid.
		owed := d - r.balance
		if want := t1.UnixMilli() + unlimitedRefillWaitMs(owed+1, rate); r.next < want {
			t.Fatalf("next_admit_ms %d, want at least %d", r.next, want)
		}
		_, err := admitBucketTest(t, store, "acct_rb", "after", t1.Add(30*time.Minute))
		if !errors.Is(err, ErrUnlimitedPaced) {
			t.Fatalf("legacy clock admitted before the debt was repaid: %v", err)
		}
	})

	t.Run("compat_floor", func(t *testing.T) {
		store, _, _ := setup(t)
		if f := compatFloorForTest(t, store); f != billingCompatContractUnlimitedAgents || f >= billingCompatContract {
			t.Fatalf("compat floor after deferred closes = %d, want %d (< contract %d)", f, billingCompatContractUnlimitedAgents, billingCompatContract)
		}
	})
}

// Past the deferred limit nothing is admitted until enough is repaid, and
// the reported wait says when.
func TestUnlimitedDeferLimitBlocksUntilRepaid(t *testing.T) {
	store := openTestBillingStore(t)
	cfg := deferTestConfig(store, 400_000)
	cfg.SlowLaneDeferredMaxUnits = 50_000
	store.SetUnlimitedPlanConfig(cfg)
	t0 := time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC)
	enterBucketSlowLane(t, store, "acct_lim", 1, t0)
	t1 := t0.Add(time.Minute)
	drainBucket(t, store, "acct_lim", t1)
	h := mustAdmitBucket(t, store, "acct_lim", "big", t1)
	closeUnlimitedTest(t, store, h.HoldID, 672_000, 0, 0, t1)
	d := readDeferred(t, store, "acct_lim")
	if d <= 50_000 {
		t.Fatalf("deferred %d not past the limit", d)
	}
	_, err := admitBucketTest(t, store, "acct_lim", "next", t1)
	wait := paceWait(t, err)
	// The debt past the limit takes the whole refill (nothing is admitted
	// meanwhile), then the balance is positive again within the cap.
	over := time.Duration(unlimitedRefillWaitMs(d-50_000, 400_000)) * time.Millisecond
	if wait < over || wait > over+time.Duration(deferTestCapS)*time.Second+time.Second {
		t.Fatalf("wait %s, want between %s and %s + the %ds cap", wait, over, over, deferTestCapS)
	}
	mustAdmitBucket(t, store, "acct_lim", "next", t1.Add(wait))
}

// When the pace halves between two in-flight closes, the second close moves
// the balance below its (smaller) -C into the deferred debt, so the wait
// stays within the cap and nothing is lost.
func TestUnlimitedDeferRateDropBetweenClosesKeepsWaitWithinCap(t *testing.T) {
	store := openTestBillingStore(t)
	cfg := deferTestConfig(store, 400_000)
	cfg.SlowLaneFloorUnitsPerHour = 200_000
	cfg.SlowLaneDecayStepUnits = 300_000
	store.SetUnlimitedPlanConfig(cfg)
	t0 := time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC)
	enterBucketSlowLane(t, store, "acct_drop", 1, t0)
	t1 := t0.Add(time.Minute)
	a := mustAdmitBucket(t, store, "acct_drop", "a", t1) // full bucket
	b := mustAdmitBucket(t, store, "acct_drop", "b", t1)
	closeUnlimitedTest(t, store, a.HoldID, 0, 0, 268_000, t1) // 268k over: 400k/h
	before := readPaceRow(t, store, "acct_drop").balance - readDeferred(t, store, "acct_drop")
	closeUnlimitedTest(t, store, b.HoldID, 0, 0, 50_000, t1) // 318k over: 200k/h
	lim := unlimitedLimitsFor(cfg, 1)
	r, d := readPaceRow(t, store, "acct_drop"), readDeferred(t, store, "acct_drop")
	if c := lim.closeCapUnits(200_000); r.balance != -c {
		t.Fatalf("balance %d, want -C %d at the lower pace", r.balance, -c)
	}
	if r.balance-d != before-50_000 {
		t.Fatalf("sum owed changed: %d, want %d", r.balance-d, before-50_000)
	}
	_, err := admitBucketTest(t, store, "acct_drop", "next", t1)
	if wait := paceWait(t, err); wait > time.Duration(deferTestCapS)*time.Second {
		t.Fatalf("wait %s past the %ds cap", wait, deferTestCapS)
	}
}

// Turning deferral on for an account already deep in I.12 debt moves the
// excess past -C into deferred debt at read, so its next wait is within the
// cap, and the sum owed is unchanged.
func TestUnlimitedDeferTurnedOnWithExistingDebt(t *testing.T) {
	store := openTestBillingStore(t)
	cfg := bucketTestConfig(store, 400_000)
	t0 := time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC)
	enterBucketSlowLane(t, store, "acct_on", 1, t0)
	t1 := t0.Add(time.Minute)
	drainBucket(t, store, "acct_on", t1)
	h := mustAdmitBucket(t, store, "acct_on", "big", t1)
	closeUnlimitedTest(t, store, h.HoldID, 672_000, 0, 0, t1)
	if r := readPaceRow(t, store, "acct_on"); r.balance != 1-168_000 {
		t.Fatalf("I.12 balance %d", r.balance)
	}
	cfg.SlowLaneCloseDebitCapS = deferTestCapS
	store.SetUnlimitedPlanConfig(cfg)
	_, err := admitBucketTest(t, store, "acct_on", "next", t1)
	wait := paceWait(t, err)
	if wait > time.Duration(deferTestCapS)*time.Second {
		t.Fatalf("wait %s past the %ds cap after turning deferral on", wait, deferTestCapS)
	}
	// The reported wait is true: with nothing written in between, an admit
	// 1 ms early is refused and one at the reported time succeeds.
	if _, err := admitBucketTest(t, store, "acct_on", "next", t1.Add(wait-time.Millisecond)); !errors.Is(err, ErrUnlimitedPaced) {
		t.Fatalf("admit 1ms early: %v, want paced", err)
	}
	mustAdmitBucket(t, store, "acct_on", "next", t1.Add(wait))
	lim := unlimitedLimitsFor(cfg, 1)
	row, err := unlimitedPaceTx(context.Background(), store.db, "acct_on")
	if err != nil {
		t.Fatal(err)
	}
	b := row.bucketAt(t1.UnixMilli(), lim, 400_000)
	if b.bal-b.deferred != 1-168_000 {
		t.Fatalf("sum owed %d, want %d", b.bal-b.deferred, 1-168_000)
	}
}
