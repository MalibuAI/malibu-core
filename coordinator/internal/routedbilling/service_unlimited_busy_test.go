package routedbilling

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/billing"
)

// Busy-slots and slow-lane refusals carry the account's busy behavior and
// overflow_declined on the internal wire; an overflow hold answers
// billing_mode payg_overflow.
func TestRoutedBillingServiceUnlimitedBusyWire(t *testing.T) {
	svc := &Service{now: func() time.Time { return time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC) }}
	decode := func(rec *httptest.ResponseRecorder) map[string]any {
		var body struct {
			Error map[string]any `json:"error"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("body %q: %v", rec.Body.String(), err)
		}
		return body.Error
	}
	for _, tc := range []struct {
		name     string
		err      error
		code     string
		behavior any
		declined any
	}{
		{"plain busy", billing.ErrUnlimitedSlotsBusy, "plan_slots_busy", nil, nil},
		{"busy wait", &billing.UnlimitedBusyError{Cause: billing.ErrUnlimitedSlotsBusy, BusyBehavior: billing.UnlimitedBusyWait}, "plan_slots_busy", "wait", nil},
		{"busy declined", &billing.UnlimitedBusyError{Cause: billing.ErrUnlimitedSlotsBusy, BusyBehavior: billing.UnlimitedBusyPaygOverflow, OverflowDeclined: true}, "plan_slots_busy", "payg_overflow", true},
		{"paced fail_fast", &billing.UnlimitedBusyError{Cause: &billing.UnlimitedPaceError{RetryAfter: 3 * time.Second}, BusyBehavior: billing.UnlimitedBusyFailFast}, "plan_slow_lane_paced", "fail_fast", nil},
		{"paced declined", &billing.UnlimitedBusyError{Cause: &billing.UnlimitedPaceError{RetryAfter: 3 * time.Second}, BusyBehavior: billing.UnlimitedBusyPaygOverflow, OverflowDeclined: true}, "plan_slow_lane_paced", "payg_overflow", true},
		{"bogus behavior", &billing.UnlimitedBusyError{Cause: billing.ErrUnlimitedSlotsBusy, BusyBehavior: "no_limit"}, "plan_slots_busy", nil, nil},
	} {
		rec := httptest.NewRecorder()
		svc.writeAdmitError(rec, tc.err, "acct", "req")
		e := decode(rec)
		if rec.Code != http.StatusTooManyRequests || e["code"] != tc.code || e["busy_behavior"] != tc.behavior || e["overflow_declined"] != tc.declined {
			t.Fatalf("%s: %d %v", tc.name, rec.Code, e)
		}
		if tc.code == "plan_slots_busy" && rec.Header().Get("Retry-After") != "1" {
			t.Fatalf("%s: Retry-After %q", tc.name, rec.Header().Get("Retry-After"))
		}
	}

	resp := admitResponseFor(billing.RoutedHold{HoldID: "rh_x", Funding: billing.RoutedFundingPrepaid, BoundCredits: 10, BillingMode: billing.RoutedBillingModePaygOverflow, UnlimitedBusyBehavior: billing.UnlimitedBusyPaygOverflow})
	raw, _ := json.Marshal(resp)
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
	if m["billing_mode"] != "payg_overflow" || m["busy_behavior"] != "payg_overflow" || m["unlimited_applied"] != nil {
		t.Fatalf("overflow admit response = %s", raw)
	}
	raw, _ = json.Marshal(admitResponseFor(billing.RoutedHold{HoldID: "rh_y", Funding: billing.RoutedFundingPrepaid, BoundCredits: 10}))
	m = nil
	_ = json.Unmarshal(raw, &m)
	if _, ok := m["billing_mode"]; ok {
		t.Fatalf("plain admit must omit billing_mode: %s", raw)
	}
	if _, ok := m["busy_behavior"]; ok {
		t.Fatalf("plain admit must omit busy_behavior: %s", raw)
	}
}
