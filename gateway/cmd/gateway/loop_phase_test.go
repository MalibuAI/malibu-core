package main

import (
	"context"
	"sync/atomic"
	"testing"
	"time"
)

func TestLoopPhaseKeepsLoopsApart(t *testing.T) {
	const interval = 30 * time.Second
	base := time.Now()
	// The loops start at different moments after the shared base.
	for _, started := range []time.Duration{0, time.Millisecond, 7 * time.Second, 29 * time.Second, 95 * time.Second} {
		for _, offset := range []time.Duration{0, interval / 3, 2 * interval / 3} {
			wait := loopPhase{base: base, offset: offset}.firstWait(base.Add(started), interval)
			if wait < interval/2 || wait >= 3*interval/2 {
				t.Fatalf("started=%s offset=%s wait=%s, want within [1/2, 3/2) of the interval", started, offset, wait)
			}
			if got := (started + wait) % interval; got != offset {
				t.Fatalf("started=%s offset=%s ticks at %s past the interval", started, offset, got)
			}
		}
	}
	if wait := (loopPhase{}).firstWait(base, interval); wait != interval {
		t.Fatalf("zero phase waits %s, want one interval", wait)
	}
}

func TestRunEveryRepeatsAndStops(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var passes atomic.Int64
	done := make(chan struct{})
	go func() {
		defer close(done)
		runEvery(ctx, 5*time.Millisecond, loopPhase{base: time.Now(), offset: time.Millisecond}, func() {
			if passes.Add(1) == 3 {
				cancel()
			}
		})
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatalf("still running after %d passes", passes.Load())
	}
	if passes.Load() < 3 {
		t.Fatalf("passes=%d, want at least 3", passes.Load())
	}
}

func TestPeerSweeperReportsEachPeriodicSweep(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sweeper := newTestSweeper(testJournalConfig(t), "green", &fakePeerRecoverer{}, &fakePeerReleaser{})
	var seen atomic.Int64
	sweeper.observe = func(time.Duration) { seen.Add(1); cancel() }
	done := make(chan struct{})
	go func() { defer close(done); runPeerSweeper(ctx, sweeper, time.Millisecond, loopPhase{}) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("no periodic sweep was reported")
	}
	if seen.Load() < 1 {
		t.Fatal("sweep duration not reported")
	}
}
