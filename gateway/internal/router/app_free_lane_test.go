package router

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"

	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/storage"
	"github.com/augstar/macprovider-gateway/internal/storage/handoff"
)

type fakeSettleStore struct {
	storage.AppAttestStore
	calls atomic.Int32
	fn    func(attempt int32) error
}

func (f *fakeSettleStore) SettleAppFreeMessage(_ context.Context, _ storage.AppFreeSettle) error {
	return f.fn(f.calls.Add(1))
}

func TestAppFreeLaneSettleRetriesTransientErrorsOnly(t *testing.T) {
	t.Run("retries deadline exceeded and sqlite busy then succeeds", func(t *testing.T) {
		st := &fakeSettleStore{fn: func(attempt int32) error {
			if attempt == 1 {
				return context.DeadlineExceeded
			}
			if attempt == 2 {
				return errors.New("database is locked (SQLITE_BUSY)")
			}
			return nil
		}}
		s := &Server{appAttest: newAppAttestState()}
		s.appAttest.inFlight = 1
		s.appAttest.perDevice["dev1"] = 1
		lane := &appFreeLane{s: s, st: st, cfg: config.AppAttestGuestConfig{MaxGiveBacksPerDevice: 1}, day: "2026-12-27", token: "tok1", device: "dev1"}
		lane.settle(false, 0, 0)
		if got := st.calls.Load(); got != 3 {
			t.Fatalf("calls = %d, want 3", got)
		}
		if s.appAttest.inFlight != 0 || len(s.appAttest.perDevice) != 0 {
			t.Fatalf("in-flight leaked: %d %v", s.appAttest.inFlight, s.appAttest.perDevice)
		}
	})

	t.Run("does not retry ErrNoPrimary", func(t *testing.T) {
		st := &fakeSettleStore{fn: func(int32) error { return handoff.ErrNoPrimary }}
		s := &Server{appAttest: newAppAttestState()}
		s.appAttest.inFlight = 1
		s.appAttest.perDevice["dev1"] = 1
		lane := &appFreeLane{s: s, st: st, cfg: config.AppAttestGuestConfig{MaxGiveBacksPerDevice: 1}, day: "2026-12-27", token: "tok2", device: "dev1"}
		lane.settle(true, 10, 5)
		if got := st.calls.Load(); got != 1 {
			t.Fatalf("calls = %d, want 1", got)
		}
		if s.appAttest.inFlight != 0 || len(s.appAttest.perDevice) != 0 {
			t.Fatalf("in-flight leaked: %d %v", s.appAttest.inFlight, s.appAttest.perDevice)
		}
	})

	t.Run("does not retry ErrNoPrimary wrapping DeadlineExceeded", func(t *testing.T) {
		wrapped := fmt.Errorf("SettleAppFreeMessage: %w: %w", handoff.ErrNoPrimary, context.DeadlineExceeded)
		st := &fakeSettleStore{fn: func(int32) error { return wrapped }}
		s := &Server{appAttest: newAppAttestState()}
		s.appAttest.inFlight = 1
		s.appAttest.perDevice["dev1"] = 1
		lane := &appFreeLane{s: s, st: st, cfg: config.AppAttestGuestConfig{MaxGiveBacksPerDevice: 1}, day: "2026-12-27", token: "tok3", device: "dev1"}
		lane.settle(true, 10, 5)
		if got := st.calls.Load(); got != 1 {
			t.Fatalf("calls = %d, want 1", got)
		}
		if s.appAttest.inFlight != 0 || len(s.appAttest.perDevice) != 0 {
			t.Fatalf("in-flight leaked: %d %v", s.appAttest.inFlight, s.appAttest.perDevice)
		}
	})
}
