package main

import (
	"context"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/router"
	"github.com/augstar/macprovider-gateway/internal/storage"
)

type fakeStaleHoldAger struct {
	cancel context.CancelFunc
	calls  int
	grace  time.Duration
	limit  int
}

func (f *fakeStaleHoldAger) AgeOutStaleSettlementHolds(_ context.Context, grace time.Duration, _ storage.StaleSettlementHoldCursor, limit int) (router.StaleSettlementHoldAgeOutSummary, error) {
	f.calls++
	f.grace = grace
	f.limit = limit
	f.cancel()
	return router.StaleSettlementHoldAgeOutSummary{Scanned: 1, AgedOut: 1}, nil
}

func TestStaleSettlementHoldAgeOutLoop(t *testing.T) {
	for _, tc := range []struct {
		name      string
		grace     time.Duration
		wantCalls int
	}{
		{"enabled", 24 * time.Hour, 1},
		{"disabled", 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			ager := &fakeStaleHoldAger{cancel: cancel}
			done := make(chan struct{})
			go func() {
				runStaleSettlementHoldAgeOut(ctx, ager, time.Hour, tc.grace)
				close(done)
			}()
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("age-out loop did not stop")
			}
			if ager.calls != tc.wantCalls {
				t.Fatalf("stale age-out calls=%d want %d", ager.calls, tc.wantCalls)
			}
			if tc.wantCalls > 0 && (ager.grace != tc.grace || ager.limit != staleSettlementHoldBatch) {
				t.Fatalf("stale age-out grace=%s limit=%d", ager.grace, ager.limit)
			}
		})
	}
}
