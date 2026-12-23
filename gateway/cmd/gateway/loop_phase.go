package main

import (
	"context"
	"time"
)

// loopPhase places a periodic loop's ticks at base + offset + k*interval, so
// loops that share a base and an interval but not an offset do not tick
// together. The zero value ticks one interval after the loop starts.
type loopPhase struct {
	base   time.Time
	offset time.Duration
}

// firstWait is the time from now to the loop's first tick: the first slot at
// least half an interval away, so a loop never repeats its startup pass at
// once nor waits longer than one and a half intervals.
func (p loopPhase) firstWait(now time.Time, interval time.Duration) time.Duration {
	if p.base.IsZero() || interval <= 0 {
		return interval
	}
	past := now.Sub(p.base.Add(p.offset)) % interval
	if past < 0 {
		past += interval
	}
	wait := interval - past
	if wait < interval/2 {
		wait += interval
	}
	return wait
}

// runEvery calls pass on every tick until ctx ends. Like a time.Ticker, it
// keeps at most one tick that falls due while a pass is still running.
func runEvery(ctx context.Context, interval time.Duration, phase loopPhase, pass func()) {
	first := time.NewTimer(phase.firstWait(time.Now(), interval))
	defer first.Stop()
	select {
	case <-ctx.Done():
		return
	case <-first.C:
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	pass()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			pass()
		}
	}
}

// runEveryWithDrain is runEvery, except that after a pass for which drain
// reports a positive delay the next pass runs after that delay instead of
// waiting for the next tick (the regular ticks resume once drain reports 0).
func runEveryWithDrain(ctx context.Context, interval time.Duration, phase loopPhase, pass func(), drain func() time.Duration) {
	first := time.NewTimer(phase.firstWait(time.Now(), interval))
	defer first.Stop()
	if d := drain(); d > 0 {
		first.Reset(d)
	}
	select {
	case <-ctx.Done():
		return
	case <-first.C:
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	pass()
	for {
		if d := drain(); d > 0 {
			t := time.NewTimer(d)
			select {
			case <-ctx.Done():
				t.Stop()
				return
			case <-t.C:
			}
			pass()
			continue
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			pass()
		}
	}
}
