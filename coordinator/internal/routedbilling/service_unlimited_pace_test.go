package routedbilling

import (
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
