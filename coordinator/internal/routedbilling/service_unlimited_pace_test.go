package routedbilling

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/billing"
)

// A slow-lane refusal reports the same wait in Retry-After (whole seconds,
// rounded up) and retry_after_ms, both capped at one hour. The billing store
// already caps the wait at unlimited_plan.slow_lane_max_reported_wait_s.
func TestRoutedBillingServicePacedRetryAfterConsistent(t *testing.T) {
	svc := &Service{}
	for _, tc := range []struct {
		wait      time.Duration
		header    string
		wantMs    int64
		wrapError bool
	}{
		{1500 * time.Millisecond, "2", 1500, false},
		{396_009 * time.Millisecond, "397", 396_009, true},
		{600 * time.Second, "600", 600_000, false},
		{2 * time.Hour, "3600", 3_600_000, false},
	} {
		var err error = &billing.UnlimitedPaceError{RetryAfter: tc.wait}
		if tc.wrapError {
			err = fmt.Errorf("admit: %w", err)
		}
		rec := httptest.NewRecorder()
		svc.writeAdmitError(rec, err, "acct", "req")
		var body struct {
			Error struct {
				Code         string `json:"code"`
				RetryAfterMs int64  `json:"retry_after_ms"`
			} `json:"error"`
		}
		if jerr := json.Unmarshal(rec.Body.Bytes(), &body); jerr != nil {
			t.Fatalf("wait %s: body %q: %v", tc.wait, rec.Body.String(), jerr)
		}
		if rec.Code != http.StatusTooManyRequests || body.Error.Code != "plan_slow_lane_paced" ||
			rec.Header().Get("Retry-After") != tc.header || body.Error.RetryAfterMs != tc.wantMs {
			t.Fatalf("wait %s: %d Retry-After %q retry_after_ms %d code %q; want 429 %q %d",
				tc.wait, rec.Code, rec.Header().Get("Retry-After"), body.Error.RetryAfterMs, body.Error.Code, tc.header, tc.wantMs)
		}
	}
}

type stubPacedStore struct {
	Store
	failNext bool
	batches  [][]billing.UnlimitedPacedBatchEntry
}

func (s *stubPacedStore) FlushUnlimitedPacedRefusals(_ context.Context, entries []billing.UnlimitedPacedBatchEntry, _ time.Time) error {
	if s.failNext {
		s.failNext = false
		return fmt.Errorf("transient busy")
	}
	s.batches = append(s.batches, entries)
	return nil
}

func TestRoutedBillingServiceCoalescesAndFlushesPacedRefusals(t *testing.T) {
	fixed := time.Date(2026, 12, 20, 10, 5, 0, 0, time.UTC)
	st := &stubPacedStore{}
	svc := &Service{store: st, now: func() time.Time { return fixed }}

	for _, wait := range []time.Duration{45 * time.Second, 210 * time.Second, 250 * time.Second} {
		rec := httptest.NewRecorder()
		svc.writeAdmitError(rec, &billing.UnlimitedPaceError{RetryAfter: wait}, "acct_paced", "req")
		if rec.Code != http.StatusTooManyRequests {
			t.Fatalf("wait %s: unexpected status %d %s", wait, rec.Code, rec.Body.String())
		}
	}
	// Hot path performs zero synchronous DB flushes.
	if len(st.batches) != 0 {
		t.Fatalf("expected 0 synchronous flushes on 429 hot path, got %d", len(st.batches))
	}
	// Transient DB error re-merges the batch for the next flush.
	st.failNext = true
	if err := svc.FlushPacedRefusals(context.Background()); err == nil {
		t.Fatal("expected transient flush error")
	}
	svc.writeAdmitError(httptest.NewRecorder(), &billing.UnlimitedPaceError{RetryAfter: 300 * time.Second}, "acct_paced", "req_retry")
	if err := svc.FlushPacedRefusals(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(st.batches) != 1 || len(st.batches[0]) != 1 {
		t.Fatalf("flushed batches = %+v, want 1 batch with 1 coalesced entry", st.batches)
	}
	got := st.batches[0][0]
	if got.AccountID != "acct_paced" || got.PacedCount != 4 || got.LongWaitCount != 2 || got.MaxRetryAfterMs != 300_000 || got.LastPacedAtMs != fixed.UnixMilli() {
		t.Fatalf("coalesced entry = %+v, want (acct_paced, count=4, long=2, max=300000, last=%d)", got, fixed.UnixMilli())
	}
}
