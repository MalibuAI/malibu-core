package router

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/gatedkey"
	"github.com/augstar/macprovider-gateway/internal/storage"
	"github.com/augstar/macprovider-gateway/internal/storage/handoff"
)

type fakeSettleStore struct {
	storage.AppAttestStore
	calls atomic.Int32
	fn    func(attempt int32) error
	last  storage.AppFreeSettle
}

func (f *fakeSettleStore) SettleAppFreeMessage(_ context.Context, st storage.AppFreeSettle) error {
	f.last = st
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
		lane.settle(false, false, 0, 0)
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
		lane.settle(true, true, 10, 5)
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
		lane.settle(true, true, 10, 5)
		if got := st.calls.Load(); got != 1 {
			t.Fatalf("calls = %d, want 1", got)
		}
		if s.appAttest.inFlight != 0 || len(s.appAttest.perDevice) != 0 {
			t.Fatalf("in-flight leaked: %d %v", s.appAttest.inFlight, s.appAttest.perDevice)
		}
	})
}

// Issue #675: a written request that got no answer gives its message back
// but still goes into the cost row; an answered one counts.
func TestAppFreeLaneSettleGiveBackFollowsAnswer(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		wrote, counted        bool
		wantBack, wantReached bool
	}{
		{"never written", false, false, true, false},
		{"written, no answer", true, false, true, true},
		{"answered", true, true, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := &fakeSettleStore{fn: func(int32) error { return nil }}
			s := &Server{appAttest: newAppAttestState()}
			s.appAttest.inFlight = 1
			s.appAttest.perDevice["dev1"] = 1
			lane := &appFreeLane{s: s, st: st, cfg: config.AppAttestGuestConfig{MaxGiveBacksPerDevice: 5}, day: "2026-12-27", token: "tok", device: "dev1"}
			lane.settle(tc.wrote, tc.counted, 7, 3)
			lane.settle(true, true, 7, 3) // once only
			if st.calls.Load() != 1 || st.last.GiveBack != tc.wantBack || st.last.Reached != tc.wantReached || st.last.MaxGiveBacks != 5 {
				t.Fatalf("settle = %+v (calls %d)", st.last, st.calls.Load())
			}
		})
	}
}

// sealedFrame is one EHBP response frame with a ciphertext of n bytes.
func sealedFrame(n int) []byte {
	f := make([]byte, 4+n)
	binary.BigEndian.PutUint32(f, uint32(n))
	return f
}

func TestEHBPFrameTallyAndAppFreeAnswered(t *testing.T) {
	data := sealedFrame(ehbpGCMTagBytes + 40)
	final := sealedFrame(ehbpGCMTagBytes)
	keepAlive := sealedFrame(0)
	join := func(parts ...[]byte) []byte { return bytes.Join(parts, nil) }
	for _, tc := range []struct {
		name       string
		stream     []byte
		attested   bool
		usage      bool
		wantData   int
		wantFinal  bool
		wantAnswer bool
	}{
		{"nothing", nil, false, false, 0, false, false},
		{"complete answer", join(data, final), false, false, 1, true, true},
		{"complete empty answer", join(final), false, false, 0, true, true},
		{"cut after one content frame", join(data), false, false, 1, false, true},
		{"cut inside the first frame", join(data)[:20], false, false, 0, false, false},
		{"cut inside a header", join(data, final[:2]), false, false, 1, false, true},
		{"attested: evidence frame only", join(keepAlive, data), true, false, 1, false, false},
		{"attested: evidence and content", join(data, keepAlive, data), true, false, 2, false, true},
		{"attested: complete", join(data, data, final), true, false, 2, true, true},
		{"usage reported", nil, false, true, 0, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Any split of the relayed bytes gives the same tally.
			for _, step := range []int{1, 3, 7, 4096} {
				var tally ehbpFrameTally
				for i := 0; i < len(tc.stream); i += step {
					tally.observe(tc.stream[i:min(i+step, len(tc.stream))])
				}
				if tally.dataFrames != tc.wantData || tally.final != tc.wantFinal {
					t.Fatalf("step %d: tally = %+v", step, tally)
				}
				if got := appFreeAnswered(tally, tc.usage, tc.attested); got != tc.wantAnswer {
					t.Fatalf("step %d: answered = %v, want %v", step, got, tc.wantAnswer)
				}
			}
		})
	}
}

func TestAppFreeCountsRefusal(t *testing.T) {
	for _, tc := range []struct {
		status int
		code   string
		want   bool
	}{
		{http.StatusBadRequest, gatedkey.CodeContentPolicy, true},
		{http.StatusBadRequest, gatedkey.CodeContextTooLong, true},
		{http.StatusBadRequest, "model_not_allowed", false},
		{http.StatusBadRequest, "", false},
		{http.StatusRequestEntityTooLarge, teeUpstreamResponseTooLarge, true},
		{http.StatusRequestEntityTooLarge, "", false},
		{http.StatusNotFound, "", false},
		{http.StatusUnprocessableEntity, "", false},
	} {
		if got := appFreeCountsRefusal(tc.status, tc.code); got != tc.want {
			t.Errorf("appFreeCountsRefusal(%d, %q) = %v, want %v", tc.status, tc.code, got, tc.want)
		}
	}
}
