package billing

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/config"
)

// Debt taper (SPEC-005 I.13a) on top of deferred-debt spreading (I.13):
// concurrency steps down and the close cap ramps up as deferred debt rises
// toward slow_lane_deferred_max_units, instead of running at full
// concurrency into the ceiling and then waiting out a long lockout.

const (
	taperTestRate     int64 = 200_000
	taperTestDmax     int64 = 1_500_000
	taperTestCapS     int64 = 45
	taperTestCapMaxS  int64 = 165
	taperTestInflight       = 5
)

// taperTestConfig is a heavy slow-lane shape at a 200k/h floor:
// 5 streams per seat, a 45 s close cap ramping to 165 s, a 1.5M ceiling and
// bands at 33% (2 streams) and 66% (1 stream).
func taperTestConfig(store *Store) config.UnlimitedPlanConfig {
	cfg := bucketTestConfig(store, taperTestRate)
	cfg.SlowLaneInflightPerSeat = taperTestInflight
	cfg.SlowLaneCloseDebitCapS = taperTestCapS
	cfg.SlowLaneDeferredMaxUnits = taperTestDmax
	cfg.SlowLaneTaperMidPct = 33
	cfg.SlowLaneTaperHighPct = 66
	cfg.SlowLaneTaperMidInflightPerSeat = 2
	cfg.SlowLaneCloseDebitCapMaxS = taperTestCapMaxS
	cfg.SlowLaneDebtWarningPct = 65
	store.SetUnlimitedPlanConfig(cfg)
	return cfg
}

// legacyDeferConfig is I.13 without the taper: 5 streams, a flat 45 s cap
// and a 4M ceiling.
func legacyDeferConfig(store *Store) config.UnlimitedPlanConfig {
	cfg := bucketTestConfig(store, taperTestRate)
	cfg.SlowLaneInflightPerSeat = taperTestInflight
	cfg.SlowLaneCloseDebitCapS = taperTestCapS
	cfg.SlowLaneDeferredMaxUnits = 4_000_000
	store.SetUnlimitedPlanConfig(cfg)
	return cfg
}

func setDeferredForTest(t *testing.T, store *Store, accountID string, balance, deferred int64, now time.Time) {
	t.Helper()
	if _, err := store.db.ExecContext(context.Background(), `UPDATE unlimited_pace SET balance_units = ?, deferred_units = ?, updated_ms = ?, mirror_next_ms = next_admit_ms WHERE account_id = ?`,
		balance, deferred, now.UnixMilli(), accountID); err != nil {
		t.Fatalf("set deferred: %v", err)
	}
}

type taperSimStats struct {
	total     int64
	admits    int
	maxWait   time.Duration
	waits     []time.Duration // every paced (non-busy) reported wait, in order
	maxDebt   int64
	bandViol  string
	endOwed   int64
	firstHold time.Duration // first reported wait past the 210 s gateway hold (a client-visible 429), from start
	// maxOpenLow is the most holds open at once below the mid band.
	maxOpenLow int
}

// runTaperSim drives one account whose agents send the next request as
// soon as the coordinator admits one, every request taking reqDur to
// stream, for span. It closes each hold at its end, follows every reported
// wait, and checks the open-hold count against the taper band the admit
// reported.
func runTaperSim(t *testing.T, store *Store, lim unlimitedLimits, acct string, agents int, sizes []struct{ prompt, units int64 }, reqDur, span time.Duration) taperSimStats {
	t.Helper()
	t0 := time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC)
	enterBucketSlowLane(t, store, acct, agents, t0)
	type openHold struct {
		id      string
		closeAt time.Time
		prompt  int64
		units   int64
	}
	var st taperSimStats
	var open []openHold
	start := t0.Add(time.Second)
	end := start.Add(span)
	now := start
	for seq := 0; now.Before(end); {
		kept := open[:0]
		for _, h := range open {
			if !h.closeAt.After(now) {
				closeUnlimitedTest(t, store, h.id, h.prompt, 0, 0, h.closeAt)
				st.total += h.units
			} else {
				kept = append(kept, h)
			}
		}
		open = kept
		var retry time.Duration
		for {
			seq++
			h, err := admitBucketTest(t, store, acct, fmt.Sprintf("%s-%d", acct, seq), now)
			if err != nil {
				var pe *UnlimitedPaceError
				if !errors.As(err, &pe) {
					t.Fatalf("admit: %v", err)
				}
				retry = pe.RetryAfter
				if pe.Reason == UnlimitedPaceReasonSlowLaneBucket || pe.Reason == UnlimitedPaceReasonSlowLaneClock {
					st.waits = append(st.waits, retry)
					st.maxWait = max(st.maxWait, retry)
					if st.firstHold == 0 && retry > 210*time.Second {
						st.firstHold = now.Sub(start)
					}
				}
				break
			}
			if !h.UnlimitedApplied || h.UnlimitedLane != UnlimitedLaneSlow {
				t.Fatalf("admit not a slow-lane plan admit: %+v", h)
			}
			st.admits++
			sz := sizes[seq%len(sizes)]
			open = append(open, openHold{h.HoldID, now.Add(reqDur), sz.prompt, sz.units})
			// The admit reports the debt percent (rounded down) inflightAt
			// used, so its band limit is at least the one that applied.
			d := int64(h.UnlimitedDebtPct) * (lim.deferredMax / 100)
			if limit := lim.inflightAt(d); len(open) > limit && st.bandViol == "" {
				st.bandViol = fmt.Sprintf("%d open at debt %d%% (limit %d)", len(open), h.UnlimitedDebtPct, limit)
			}
			if lim.debtBp(d) < lim.taperMidBp {
				st.maxOpenLow = max(st.maxOpenLow, len(open))
			}
		}
		if d := readDeferred(t, store, acct); d > st.maxDebt {
			st.maxDebt = d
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
		st.total += h.units
	}
	r := readPaceRow(t, store, acct)
	st.endOwed = readDeferred(t, store, acct) - min(r.balance, 0)
	return st
}

// Heavy mixed request sizes of an agent client in the slow lane: weighted
// units of 12k to 40k per request.
var taperTestSizes = []struct{ prompt, units int64 }{
	{80_000, 20_000}, {160_000, 40_000}, {48_000, 12_000}, {120_000, 30_000},
}

var taperTestHeavySizes = []struct{ prompt, units int64 }{
	{400_000, 100_000}, {600_000, 150_000}, {200_000, 50_000}, {672_000, 168_000},
}

func maxSize(sizes []struct{ prompt, units int64 }) int64 {
	var m int64
	for _, s := range sizes {
		m = max(m, s.units)
	}
	return m
}

// The band helpers at taperTestConfig: 5 streams below
// 33% of the ceiling, 2 from 33%, 1 from 66% (per seat); the close cap
// flat at 45 s to 33% and rising to 165 s at the ceiling, always under the
// gateway's 210 s hold; the warning from 65%. Without deferral, or with
// slow_lane_taper_mid_pct = 0, nothing tapers.
func TestUnlimitedTaperBands(t *testing.T) {
	store := openTestBillingStore(t)
	cfg := taperTestConfig(store)
	for _, agents := range []int{1, 2} {
		lim := unlimitedLimitsFor(cfg, agents)
		n := int64(agents)
		dmax := taperTestDmax * n
		for _, tc := range []struct {
			pctX10   int64 // debt in tenths of a percent of the ceiling
			inflight int
			warn     bool
		}{
			{0, 5, false}, {329, 5, false}, {330, 2, false}, {649, 2, false}, {650, 2, true},
			{659, 2, true}, {660, 1, true}, {1000, 1, true}, {2600, 1, true},
		} {
			d := dmax * tc.pctX10 / 1000
			if got := lim.inflightAt(d); got != tc.inflight*agents {
				t.Fatalf("seats %d debt %d.%d%%: inflight %d, want %d", agents, tc.pctX10/10, tc.pctX10%10, got, tc.inflight*agents)
			}
			if got := lim.debtWarning(d); got != tc.warn {
				t.Fatalf("seats %d debt %d.%d%%: warning %v, want %v", agents, tc.pctX10/10, tc.pctX10%10, got, tc.warn)
			}
			if got := lim.debtPct(d); int64(got) != tc.pctX10/10 {
				t.Fatalf("seats %d debt %d.%d%%: pct %d", agents, tc.pctX10/10, tc.pctX10%10, got)
			}
		}
		prev := int64(0)
		for d := int64(0); d <= dmax*12/10; d += dmax / 200 {
			c := lim.closeCapMsAt(d)
			if c < prev || c < taperTestCapS*1000 || c > taperTestCapMaxS*1000 || c >= 210_000 {
				t.Fatalf("seats %d debt %d: cap %d ms (previous %d)", agents, d, c, prev)
			}
			if lim.debtBp(d) <= lim.taperMidBp && c != taperTestCapS*1000 {
				t.Fatalf("seats %d debt %d below the mid band: cap %d ms, want flat %d", agents, d, c, taperTestCapS*1000)
			}
			prev = c
		}
		if c := lim.closeCapMsAt(dmax); c != taperTestCapMaxS*1000 {
			t.Fatalf("seats %d: cap at the ceiling %d ms, want %d", agents, c, taperTestCapMaxS*1000)
		}
		if lim.closeCapMsAt(dmax*2/3) < 90_000 {
			t.Fatalf("seats %d: cap at 66%% %d ms, want a real ramp", agents, lim.closeCapMsAt(dmax*2/3))
		}
	}
	off := cfg
	off.SlowLaneTaperMidPct = 0
	noDefer := cfg
	noDefer.SlowLaneCloseDebitCapS = 0
	for name, c := range map[string]config.UnlimitedPlanConfig{"taper off": off, "deferral off": noDefer} {
		lim := unlimitedLimitsFor(c, 1)
		if lim.taperOn() || lim.inflightAt(taperTestDmax) != taperTestInflight || lim.closeCapMsAt(taperTestDmax) != c.SlowLaneCloseDebitCapS*1000 {
			t.Fatalf("%s: taper on %v inflight %d cap %d", name, lim.taperOn(), lim.inflightAt(taperTestDmax), lim.closeCapMsAt(taperTestDmax))
		}
	}
	if unlimitedLimitsFor(noDefer, 1).debtWarning(taperTestDmax) {
		t.Fatal("no warning without deferral")
	}
}

// 5 heavy agent streams in the slow lane at the 200k/h floor for a
// simulated 24 h, I.13 without the taper (flat 45 s cap, 4M ceiling) vs
// the taper. With the taper:
//   - concurrency steps 5 -> 2 -> 1 as the debt rises (no admit ever sees
//     more holds open than its band allows) and still reaches 5 at low debt;
//   - no wait is longer than one largest request at the pace plus one close
//     cap (none reaches the reported-wait cap), heavy requests on one seat
//     wait less than the untapered burst-of-5 lockout, and the first
//     client-visible 429 (a wait past the gateway's 210 s hold) comes later;
//   - the 24 h units stay within the SPEC-005 I.13 bound (burst + pace x
//     24 h + ceiling + one close cap + the in-flight overshoot), the pace is
//     still delivered, and what was settled past burst + pace is still owed.
func TestUnlimitedTaperSustainedFiveStreams(t *testing.T) {
	for _, mix := range []struct {
		name    string
		sizes   []struct{ prompt, units int64 }
		maxWait time.Duration // taper's longest reported wait
	}{
		{"agent", taperTestSizes, 15 * time.Minute},
		{"heavy", taperTestHeavySizes, 45 * time.Minute},
	} {
		for _, agents := range []int{1, 2} {
			t.Run(fmt.Sprintf("%s_seats_%d", mix.name, agents), func(t *testing.T) {
				legacyStore := openTestBillingStore(t)
				legacy := runTaperSim(t, legacyStore, unlimitedLimitsFor(legacyDeferConfig(legacyStore), agents), "acct_legacy", agents, mix.sizes, 40*time.Second, 24*time.Hour)
				store := openTestBillingStore(t)
				cfg := taperTestConfig(store)
				lim := unlimitedLimitsFor(cfg, agents)
				st := runTaperSim(t, store, lim, "acct_taper", agents, mix.sizes, 40*time.Second, 24*time.Hour)
				t.Logf("legacy: total %d maxWait %s first>210s %s maxDebt %d", legacy.total, legacy.maxWait, legacy.firstHold, legacy.maxDebt)
				t.Logf("taper:  total %d maxWait %s first>210s %s maxDebt %d waits>210s %d", st.total, st.maxWait, st.firstHold, st.maxDebt, countAtLeast(st.waits, 211*time.Second))
				if st.bandViol != "" {
					t.Fatalf("taper band violated: %s", st.bandViol)
				}
				if st.maxOpenLow != taperTestInflight*agents {
					t.Fatalf("at low debt at most %d open, want the full %d", st.maxOpenLow, taperTestInflight*agents)
				}
				n := int64(agents)
				maxReq := maxSize(mix.sizes)
				// No cliff: no wait is longer than the largest request takes
				// at the pace, plus one close cap at the top of the ramp.
				onePace := time.Duration(unlimitedRefillWaitMs(maxReq, taperTestRate*n))*time.Millisecond + time.Duration(taperTestCapMaxS)*time.Second
				if st.maxWait > onePace || st.maxWait >= time.Hour {
					t.Fatalf("taper longest wait %s, want at most one largest request at the pace (%s)", st.maxWait, onePace)
				}
				// Heavy requests on one seat I.13 without the taper's
				// burst-of-5 overshoot locks it out longer than any taper
				// wait. (At steady state both pay about one request's size
				// at the pace, so agent-sized requests wait about as long;
				// with 2 seats the untapered 8M ceiling buys more debt-funded
				// throughput, so its waits are not comparable.)
				if agents == 1 && mix.name == "heavy" && st.maxWait >= legacy.maxWait {
					t.Fatalf("taper longest wait %s, legacy %s, want shorter", st.maxWait, legacy.maxWait)
				}
				if st.maxWait > mix.maxWait {
					t.Fatalf("taper longest wait %s, want at most %s", st.maxWait, mix.maxWait)
				}
				if st.maxWait >= time.Duration(lim.maxWaitMs)*time.Millisecond {
					t.Fatalf("taper longest wait %s reached the reported-wait cap", st.maxWait)
				}
				if legacy.firstHold > 0 && st.firstHold != 0 && st.firstHold <= legacy.firstHold {
					t.Fatalf("taper first 429 after %s, legacy after %s: want later", st.firstHold, legacy.firstHold)
				}
				paced := bucketTestBurst*n + taperTestRate*n*24
				capUnits := unlimitedRefillUnits(taperTestCapMaxS*1000, taperTestRate*n/2)
				bound := paced + taperTestDmax*n + capUnits + int64(taperTestInflight)*n*maxReq
				if st.total > bound {
					t.Fatalf("settled %d units in 24h, I.13 bound %d", st.total, bound)
				}
				if floor := taperTestRate * n * 24 * 9 / 10; st.total < floor {
					t.Fatalf("settled only %d units, want at least %d (the pace)", st.total, floor)
				}
				if excess := st.total - paced; excess > 0 && st.endOwed < excess-int64(taperTestInflight)*n*maxReq {
					t.Fatalf("settled %d past burst+pace but only %d owed: debt forgiven", excess, st.endOwed)
				}
				if st.maxDebt > taperTestDmax*n+maxReq {
					t.Fatalf("deferred debt reached %d, ceiling %d + one request %d", st.maxDebt, taperTestDmax*n, maxReq)
				}
			})
		}
	}
}

// An account already above a lowered ceiling (4M -> 1.5M) keeps every unit
// of its debt and drains safely: it is admitted nothing, at most one stream
// once it is, the reported wait never passes the cap, the status reports
// the debt above 100%, the excess drains at the full pace and the account
// is admitted again once the debt has room under the new ceiling.
func TestUnlimitedTaperHighDebtAboveLoweredCeilingDrains(t *testing.T) {
	store := openTestBillingStore(t)
	legacyDeferConfig(store)
	t0 := time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC)
	acct := "acct_high_debt"
	enterBucketSlowLane(t, store, acct, 1, t0)
	t1 := t0.Add(time.Minute)
	drainBucket(t, store, acct, t1)
	const d0 int64 = 3_900_000
	setDeferredForTest(t, store, acct, -1_000, d0, t1)
	cfg := taperTestConfig(store)
	lim := unlimitedLimitsFor(cfg, 1)

	var pe *UnlimitedPaceError
	if _, err := admitBucketTest(t, store, acct, "h-0", t1); !errors.As(err, &pe) || pe.Reason != UnlimitedPaceReasonSlowLaneBucket {
		t.Fatalf("admit above the lowered ceiling: %v, want slow_lane_bucket", err)
	}
	if pe.RetryAfter != time.Duration(lim.maxWaitMs)*time.Millisecond {
		t.Fatalf("reported wait %s, want the %d ms cap", pe.RetryAfter, lim.maxWaitMs)
	}
	st, err := store.GetUnlimitedStatus(context.Background(), acct, t1)
	if err != nil {
		t.Fatal(err)
	}
	if st.SlowLaneDeferredUnits != d0 || st.SlowLaneDeferredMaxUnits != taperTestDmax || st.SlowLaneDebtPct != 260 || !st.SlowLaneDebtWarning || st.SlowLaneInflightLimit != 1 {
		t.Fatalf("status above the ceiling: %+v", st)
	}
	// The excess above the ceiling takes the whole refill: exactly the pace.
	st, err = store.GetUnlimitedStatus(context.Background(), acct, t1.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if st.SlowLaneDeferredUnits != d0-taperTestRate {
		t.Fatalf("after 1h deferred %d, want %d (drained at the pace, never forgiven)", st.SlowLaneDeferredUnits, d0-taperTestRate)
	}
	// Nothing is admitted until the excess is gone (12 h at the pace).
	excessGone := t1.Add(time.Duration(unlimitedRefillWaitMs(d0-taperTestDmax, taperTestRate)) * time.Millisecond)
	if _, err := admitBucketTest(t, store, acct, "h-1", excessGone.Add(-time.Minute)); !errors.Is(err, ErrUnlimitedPaced) {
		t.Fatalf("admit before the excess drained: %v, want paced", err)
	}
	// Then the reported wait is the whole wait (ready and room for this
	// request): admitted exactly then, not refused again for headroom.
	_, err = admitBucketTest(t, store, acct, "h-2", excessGone)
	wait := paceWait(t, err)
	if wait > time.Hour {
		t.Fatalf("wait after the excess drained %s", wait)
	}
	if _, err := admitBucketTest(t, store, acct, "h-2", excessGone.Add(wait-time.Millisecond)); !errors.Is(err, ErrUnlimitedPaced) {
		t.Fatalf("admit 1 ms before the reported wait: %v, want paced", err)
	}
	admitted := excessGone.Add(wait)
	h := mustAdmitBucket(t, store, acct, "h-2", admitted)
	if h.UnlimitedDebtPct < 99 || !h.UnlimitedDebtWarning {
		t.Fatalf("readmit reports debt %d%% warning %v", h.UnlimitedDebtPct, h.UnlimitedDebtWarning)
	}
	if _, err := admitBucketTest(t, store, acct, "h-3", admitted); !errors.As(err, &pe) || pe.Reason != UnlimitedPaceReasonSlowLaneInflight {
		t.Fatalf("second stream near the ceiling: %v, want slow_lane_inflight", err)
	}
}

// Under the taper an admit needs room under the ceiling for what it would
// defer: near the ceiling it waits (slow_lane_bucket) exactly until the
// refill makes that room, not for a long lockout after overshooting.
func TestUnlimitedTaperHeadroomWaitsForRoom(t *testing.T) {
	store := openTestBillingStore(t)
	cfg := taperTestConfig(store)
	if !unlimitedLimitsFor(cfg, 1).taperOn() {
		t.Fatal("taper must be on")
	}
	t0 := time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC)
	acct := "acct_headroom"
	enterBucketSlowLane(t, store, acct, 1, t0)
	t1 := t0.Add(time.Minute)
	drainBucket(t, store, acct, t1)
	setDeferredForTest(t, store, acct, 1, taperTestDmax-1_000, t1)
	_, err := admitBucketTest(t, store, acct, "room-0", t1)
	var pe *UnlimitedPaceError
	if !errors.As(err, &pe) || pe.Reason != UnlimitedPaceReasonSlowLaneBucket {
		t.Fatalf("admit without room: %v, want slow_lane_bucket", err)
	}
	if pe.RetryAfter <= 0 || pe.RetryAfter > 10*time.Minute {
		t.Fatalf("headroom wait %s, want a short wait for one request's room", pe.RetryAfter)
	}
	if _, err := admitBucketTest(t, store, acct, "room-1", t1.Add(pe.RetryAfter-time.Millisecond)); !errors.Is(err, ErrUnlimitedPaced) {
		t.Fatalf("admit 1 ms early: %v, want paced", err)
	}
	h := mustAdmitBucket(t, store, acct, "room-2", t1.Add(pe.RetryAfter))
	closeUnlimitedTest(t, store, h.HoldID, 0, 0, 4_000, t1.Add(pe.RetryAfter))
	if d := readDeferred(t, store, acct); d > taperTestDmax {
		t.Fatalf("deferred %d past the ceiling %d after a request that fit", d, taperTestDmax)
	}
	// Without the taper the same state admits at once, and its close puts
	// the debt past the ceiling.
	off := cfg
	off.SlowLaneTaperMidPct = 0
	store.SetUnlimitedPlanConfig(off)
	t2 := t1.Add(time.Hour)
	setDeferredForTest(t, store, acct, 1, taperTestDmax-1_000, t2)
	h = mustAdmitBucket(t, store, acct, "room-off", t2)
	closeUnlimitedTest(t, store, h.HoldID, 0, 0, 4_000, t2)
	if d := readDeferred(t, store, acct); d <= taperTestDmax {
		t.Fatalf("taper off: deferred %d, want past the ceiling %d", d, taperTestDmax)
	}
}

// The headroom rule is not only stricter than I.13: it counts what the
// balance absorbs before any debt is deferred, so it can admit where the
// I.13 check (d + open provisional <= ceiling) refuses. The debt still
// stays within the ceiling once everything closes at its provisional size.
func TestUnlimitedTaperHeadroomCanAdmitWhereI13Refuses(t *testing.T) {
	store := openTestBillingStore(t)
	cfg := taperTestConfig(store)
	cfg.SlowLaneDeferredMaxUnits = 400_000
	store.SetUnlimitedPlanConfig(cfg)
	lim := unlimitedLimitsFor(cfg, 1)
	b := unlimitedBucket{bal: 100_000, deferred: 260_000}
	const open, incoming int64 = 150_000, 4_000
	if satAdd(b.deferred, open) <= lim.deferredMax {
		t.Fatal("I.13 check must refuse this state")
	}
	if !lim.admitHeadroomOK(b, taperTestRate, open, incoming) {
		t.Fatal("taper headroom must admit this state")
	}
	// Both close at their provisional size: the balance takes its share
	// first, the rest is deferred, and the debt stays within the ceiling.
	for _, units := range []int64{open, incoming} {
		debit := min(units, max(b.bal+lim.closeCapUnits(taperTestRate, b.deferred), 0))
		b.bal -= debit
		b.deferred += units - debit
		b = lim.clampToCap(b, taperTestRate)
	}
	if b.deferred > lim.deferredMax {
		t.Fatalf("deferred %d past the ceiling %d", b.deferred, lim.deferredMax)
	}
}

// Concurrent closes under the taper conserve balance minus deferred debt
// exactly (nothing forgiven), with the cap ramped by the debt.
func TestUnlimitedTaperConcurrentClosesConserve(t *testing.T) {
	store := openTestBillingStore(t)
	cfg := taperTestConfig(store)
	lim := unlimitedLimitsFor(cfg, 1)
	t0 := time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC)
	acct := "acct_conserve"
	enterBucketSlowLane(t, store, acct, 1, t0)
	t1 := t0.Add(time.Minute)
	drainBucket(t, store, acct, t1)
	setDeferredForTest(t, store, acct, 90_000, 450_000, t1)
	var holds []RoutedHold
	for i := 0; i < taperTestInflight; i++ {
		holds = append(holds, mustAdmitBucket(t, store, acct, fmt.Sprintf("c-%d", i), t1))
	}
	if _, err := admitBucketTest(t, store, acct, "c-x", t1); !errors.Is(err, ErrUnlimitedPaced) {
		t.Fatalf("6th admit: %v, want paced", err)
	}
	tc := t1.Add(3 * time.Second)
	before := 90_000 - 450_000 + unlimitedRefillUnits(3_000, taperTestRate)
	for _, h := range holds {
		closeUnlimitedTest(t, store, h.HoldID, 0, 0, 60_000, tc)
	}
	r := readPaceRow(t, store, acct)
	d := readDeferred(t, store, acct)
	if got := r.balance - d; got != before-int64(taperTestInflight)*60_000 {
		t.Fatalf("balance %d - deferred %d = %d, want %d", r.balance, d, got, before-int64(taperTestInflight)*60_000)
	}
	if c := lim.closeCapUnits(taperTestRate, d); r.balance < -c {
		t.Fatalf("balance %d below the ramped cap -%d", r.balance, c)
	}
	if lim.closeCapUnits(taperTestRate, d) <= lim.closeCapUnits(taperTestRate, 0) {
		t.Fatalf("cap at debt %d not ramped", d)
	}
}

// Early warning: the status API reports the deferred debt (present only in
// the slow lane with deferral on), the warning from 65% and the in-flight
// limit at that debt; the admit carries the same percent and warning for
// the gateway header.
func TestUnlimitedTaperEarlyWarningStatusAndAdmit(t *testing.T) {
	store := openTestBillingStore(t)
	cfg := taperTestConfig(store)
	t0 := time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC)
	acct := "acct_warn"
	enterBucketSlowLane(t, store, acct, 1, t0)
	t1 := t0.Add(time.Minute)
	drainBucket(t, store, acct, t1)
	for i, tc := range []struct {
		d        int64
		pct      int
		warn     bool
		inflight int
	}{
		{0, 0, false, 5},
		{taperTestDmax * 64 / 100, 64, false, 2},
		{taperTestDmax * 65 / 100, 65, true, 2},
		{taperTestDmax * 70 / 100, 70, true, 1},
	} {
		now := t1.Add(time.Duration(i) * time.Hour)
		setDeferredForTest(t, store, acct, 50_000, tc.d, now)
		st, err := store.GetUnlimitedStatus(context.Background(), acct, now)
		if err != nil {
			t.Fatal(err)
		}
		if !st.SlowLane || st.SlowLaneDeferredUnits != tc.d || st.SlowLaneDeferredMaxUnits != taperTestDmax ||
			st.SlowLaneDebtPct != tc.pct || st.SlowLaneDebtWarning != tc.warn || st.SlowLaneInflightLimit != tc.inflight {
			t.Fatalf("debt %d: status %+v", tc.d, st)
		}
		h := mustAdmitBucket(t, store, acct, fmt.Sprintf("warn-%d", i), now)
		if h.UnlimitedDebtPct != tc.pct || h.UnlimitedDebtWarning != tc.warn {
			t.Fatalf("debt %d: admit pct %d warning %v", tc.d, h.UnlimitedDebtPct, h.UnlimitedDebtWarning)
		}
		closeUnlimitedTest(t, store, h.HoldID, 0, 0, 0, now)
	}
	// Deferral off: no debt fields, nothing on the admit.
	cfg.SlowLaneCloseDebitCapS = 0
	store.SetUnlimitedPlanConfig(cfg)
	now := t1.Add(10 * time.Hour)
	setDeferredForTest(t, store, acct, 200_000, 0, now)
	st, err := store.GetUnlimitedStatus(context.Background(), acct, now)
	if err != nil {
		t.Fatal(err)
	}
	if st.SlowLaneDeferredMaxUnits != 0 || st.SlowLaneDebtPct != 0 || st.SlowLaneDebtWarning || st.SlowLaneInflightLimit != 0 {
		t.Fatalf("deferral off: status %+v", st)
	}
	if h := mustAdmitBucket(t, store, acct, "warn-off", now); h.UnlimitedDebtPct != 0 || h.UnlimitedDebtWarning {
		t.Fatalf("deferral off: admit %+v", h)
	}
}

func countAtLeast(ws []time.Duration, d time.Duration) int {
	n := 0
	for _, w := range ws {
		if w >= d {
			n++
		}
	}
	return n
}

// A ramp too steep for the ceiling is capped, not refused: while debt is
// repaid the cap may shrink by less than half of what the balance refills,
// so a read never moves balance back into debt. The usual shape is not
// capped.
func TestUnlimitedTaperRampCappedWhenSteep(t *testing.T) {
	store := openTestBillingStore(t)
	cfg := taperTestConfig(store)
	if lim := unlimitedLimitsFor(cfg, 1); lim.closeCapMaxMs != taperTestCapMaxS*1000 {
		t.Fatalf("usual shape capped: %d ms", lim.closeCapMaxMs)
	}
	steep := cfg
	steep.SlowLaneStartUnitsPerHour, steep.SlowLaneFloorUnitsPerHour = 10_000_000, 10_000_000
	steep.SlowLaneDeferredMaxUnits = 1_000
	for _, agents := range []int{1, 3} {
		lim := unlimitedLimitsFor(steep, agents)
		if lim.closeCapMaxMs >= taperTestCapMaxS*1000 || lim.closeCapMaxMs < lim.closeCapMs {
			t.Fatalf("seats %d: steep ramp max %d ms (cap %d)", agents, lim.closeCapMaxMs, lim.closeCapMs)
		}
		rate := lim.slowStart
		// Repaying the whole span shrinks the cap by less than half of the
		// balance's refill over the same time.
		span := lim.deferredMax - lim.deferredMax*lim.taperMidBp/10_000
		shrink := lim.closeCapUnits(rate, lim.deferredMax) - lim.closeCapUnits(rate, lim.deferredMax-span)
		if 2*shrink >= span {
			t.Fatalf("seats %d: cap shrinks %d units over a %d-unit repayment", agents, shrink, span)
		}
	}
}
