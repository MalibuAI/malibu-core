package main

import (
	"context"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/storage/sqlite"
)

type fakeRetentionStore struct {
	calls chan sqlite.RetentionOptions
}

func (f *fakeRetentionStore) RetentionPass(_ context.Context, opts sqlite.RetentionOptions, _ time.Time) []sqlite.RetentionTableResult {
	f.calls <- opts
	return nil
}

func (f *fakeRetentionStore) SetRetentionModes(sqlite.RetentionOptions) {}

func TestRunTableRetentionPassesConfig(t *testing.T) {
	prev := tableRetentionStartDelay
	tableRetentionStartDelay = time.Millisecond
	t.Cleanup(func() { tableRetentionStartDelay = prev })
	store := &fakeRetentionStore{calls: make(chan sqlite.RetentionOptions, 1)}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	cfg := config.Default().Storage.Retention
	cfg.UsageEvents = "dry_run"
	cfg.ConcurrencyReservations = "delete"
	go func() { runTableRetention(ctx, store, cfg); close(done) }()
	select {
	case opts := <-store.calls:
		if opts.UsageEventsMode != "dry_run" || opts.ConcurrencyReservationsMode != "delete" ||
			opts.BatchSize != 250 || opts.BatchPause != 250*time.Millisecond || opts.MaxRowsPerPass != 100_000 {
			t.Fatalf("options = %+v", opts)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no retention pass ran")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("runTableRetention did not stop on cancel")
	}
}

func TestStorageRetentionDefaultsAreOff(t *testing.T) {
	r := config.Default().Storage.Retention
	if r.UsageEvents != "off" || r.ConcurrencyReservations != "off" {
		t.Fatalf("defaults = %+v, want both off", r)
	}
	for _, mode := range []string{r.UsageEvents, r.ConcurrencyReservations, "dry_run", "delete"} {
		if !sqlite.ValidRetentionMode(mode) || !config.RetentionModeValid(mode) {
			t.Fatalf("mode %q not valid in both packages", mode)
		}
	}
	if config.RetentionModeValid("on") || sqlite.ValidRetentionMode("on") {
		t.Fatal("unknown mode accepted")
	}
}
