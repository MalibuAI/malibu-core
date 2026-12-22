package main

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
)

type fakeSupportPruner struct {
	mu      sync.Mutex
	cutoffs []time.Time
	left    int64
}

func (f *fakeSupportPruner) PruneVisitorSupportTickets(_ context.Context, idleBefore, _ time.Time, batch int) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cutoffs = append(f.cutoffs, idleBefore)
	n := int64(batch)
	if f.left < n {
		n = f.left
	}
	f.left -= n
	return n, nil
}

func TestRunSupportVisitorPrunerDrainsBatchesWithRetentionCutoff(t *testing.T) {
	prev := supportVisitorPrunePause
	supportVisitorPrunePause = time.Millisecond
	t.Cleanup(func() { supportVisitorPrunePause = prev })
	f := &fakeSupportPruner{left: supportVisitorPruneBatch*2 + 5}
	cfg := config.DefaultSupportConfig()
	cfg.VisitorRetentionDays = 7
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	start := time.Now()
	go func() { runSupportVisitorPruner(ctx, f, cfg, time.Hour); close(done) }()
	deadline := time.Now().Add(5 * time.Second)
	for {
		f.mu.Lock()
		n := len(f.cutoffs)
		f.mu.Unlock()
		if n >= 3 || time.Now().After(deadline) {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	<-done
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.cutoffs) != 3 || f.left != 0 {
		t.Fatalf("calls=%d left=%d, want 3 batches draining everything", len(f.cutoffs), f.left)
	}
	want := start.Add(-7 * 24 * time.Hour)
	if d := f.cutoffs[0].Sub(want); d < -time.Minute || d > time.Minute {
		t.Fatalf("cutoff=%v, want about %v", f.cutoffs[0], want)
	}
}
