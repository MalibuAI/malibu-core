package billing

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Unlimited Plan busy behavior (SPEC-005 Appendix I.17): what
// the gateway does with a covered request when every Unlimited slot of the
// account is busy, or (with SlowLaneOverflow) when the slow lane paces it.
//
//   - wait (default): the bounded slot wait / slow-lane hold, as before.
//   - fail_fast: the account default of X-Wait-For-Slot: false (429 at once).
//   - payg_overflow: admit the request as an ordinary prepaid (PAYG) routed
//     hold on the same key instead of waiting, billed against the credit
//     balance; 429 as before when the balance or the key budget cannot cover
//     it. The hold is never an Unlimited hold, so it never counts toward the
//     daily allowance, the period ceiling, slow-lane debt or the open-hold
//     slot ceiling, and it settles once through the normal prepaid close.
//
// An explicit X-Wait-For-Slot header on a request always wins over the
// account default: the gateway asks for an overflow admit only for requests
// without one.
const (
	UnlimitedBusyWait         = "wait"
	UnlimitedBusyFailFast     = "fail_fast"
	UnlimitedBusyPaygOverflow = "payg_overflow"

	// RoutedBillingModePaygOverflow labels a routed hold (and its activity
	// row) that an Unlimited subscriber's busy slots or slow lane overflowed
	// onto PAYG credits.
	RoutedBillingModePaygOverflow = "payg_overflow"
)

// ErrUnlimitedBusySettingsInvalid refuses a busy behavior outside the closed
// vocabulary, or slow_lane_overflow without payg_overflow.
var ErrUnlimitedBusySettingsInvalid = errors.New("plans: invalid unlimited busy behavior")

const unlimitedBusySettingsSchema = `
CREATE TABLE IF NOT EXISTS unlimited_busy_settings (
    account_id TEXT PRIMARY KEY,
    busy_behavior TEXT NOT NULL DEFAULT 'wait' CHECK(busy_behavior IN ('wait','fail_fast','payg_overflow')),
    slow_lane_overflow INTEGER NOT NULL DEFAULT 0 CHECK(slow_lane_overflow IN (0,1)),
    updated_at TEXT NOT NULL,
    CHECK(slow_lane_overflow = 0 OR busy_behavior = 'payg_overflow')
)`

// UnlimitedBusySettings is an account's busy behavior. An account without a
// row has the defaults: wait, no slow-lane overflow.
type UnlimitedBusySettings struct {
	BusyBehavior     string `json:"busy_behavior"`
	SlowLaneOverflow bool   `json:"slow_lane_overflow"`
	UpdatedAt        string `json:"updated_at,omitempty"`
}

// DefaultUnlimitedBusySettings is the setting of every account that never
// saved one.
func DefaultUnlimitedBusySettings() UnlimitedBusySettings {
	return UnlimitedBusySettings{BusyBehavior: UnlimitedBusyWait}
}

// ValidUnlimitedBusyBehavior reports whether b is in the closed vocabulary.
func ValidUnlimitedBusyBehavior(b string) bool {
	switch b {
	case UnlimitedBusyWait, UnlimitedBusyFailFast, UnlimitedBusyPaygOverflow:
		return true
	}
	return false
}

// overflowFor reports whether this setting lets a covered request refused
// for busy slots (slotsBusy) or slow-lane pacing (!slotsBusy) overflow onto
// PAYG.
func (b UnlimitedBusySettings) overflowFor(slotsBusy bool) bool {
	if b.BusyBehavior != UnlimitedBusyPaygOverflow {
		return false
	}
	return slotsBusy || b.SlowLaneOverflow
}

func (s *Store) ensureUnlimitedBusySettingsTable(ctx context.Context) error {
	if _, err := s.db.ExecContext(ctx, unlimitedBusySettingsSchema); err != nil {
		return fmt.Errorf("unlimited busy settings schema: %w", err)
	}
	return nil
}

func unlimitedBusySettingsTx(ctx context.Context, q allowanceDB, accountID string) (UnlimitedBusySettings, error) {
	var out UnlimitedBusySettings
	var slow int
	err := q.QueryRowContext(ctx, `SELECT busy_behavior, slow_lane_overflow, updated_at FROM unlimited_busy_settings WHERE account_id = ?`, accountID).
		Scan(&out.BusyBehavior, &slow, &out.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return DefaultUnlimitedBusySettings(), nil
	}
	if err != nil {
		return UnlimitedBusySettings{}, fmt.Errorf("unlimited busy settings lookup: %w", err)
	}
	if !ValidUnlimitedBusyBehavior(out.BusyBehavior) {
		// The CHECK constraint makes this unreachable; fail safe to wait.
		return DefaultUnlimitedBusySettings(), nil
	}
	out.SlowLaneOverflow = slow == 1 && out.BusyBehavior == UnlimitedBusyPaygOverflow
	return out, nil
}

// UnlimitedBusySettingsFor returns the account's busy behavior (the defaults
// when it never saved one).
func (s *Store) UnlimitedBusySettingsFor(ctx context.Context, accountID string) (UnlimitedBusySettings, error) {
	accountID = strings.TrimSpace(accountID)
	if accountID == "" {
		return UnlimitedBusySettings{}, ErrUnlimitedBusySettingsInvalid
	}
	return unlimitedBusySettingsTx(ctx, s.db, accountID)
}

// SetUnlimitedBusySettings saves the account's busy behavior. slowLaneOverflow
// is allowed only with payg_overflow.
func (s *Store) SetUnlimitedBusySettings(ctx context.Context, accountID, behavior string, slowLaneOverflow bool, now time.Time) (UnlimitedBusySettings, error) {
	accountID = strings.TrimSpace(accountID)
	if accountID == "" || !ValidUnlimitedBusyBehavior(behavior) || (slowLaneOverflow && behavior != UnlimitedBusyPaygOverflow) {
		return UnlimitedBusySettings{}, ErrUnlimitedBusySettingsInvalid
	}
	if now.IsZero() {
		now = time.Now()
	}
	slow := 0
	if slowLaneOverflow {
		slow = 1
	}
	updatedAt := now.UTC().Format(time.RFC3339Nano)
	if _, err := s.db.ExecContext(ctx, `
INSERT INTO unlimited_busy_settings (account_id, busy_behavior, slow_lane_overflow, updated_at)
VALUES (?, ?, ?, ?)
ON CONFLICT(account_id) DO UPDATE SET
    busy_behavior = excluded.busy_behavior,
    slow_lane_overflow = excluded.slow_lane_overflow,
    updated_at = excluded.updated_at`, accountID, behavior, slow, updatedAt); err != nil {
		return UnlimitedBusySettings{}, fmt.Errorf("unlimited busy settings save: %w", err)
	}
	return UnlimitedBusySettings{BusyBehavior: behavior, SlowLaneOverflow: slowLaneOverflow, UpdatedAt: updatedAt}, nil
}

// UnlimitedBusyError is a busy-slots or slow-lane refusal of a covered
// request, carrying the account's busy behavior for the gateway (which then
// applies the account default to a request without X-Wait-For-Slot). It
// unwraps to ErrUnlimitedSlotsBusy or the *UnlimitedPaceError.
type UnlimitedBusyError struct {
	Cause        error
	BusyBehavior string
	// OverflowDeclined marks a refusal whose PAYG overflow was tried and
	// could not be funded (balance or key budget): the gateway answers 429
	// at once instead of holding the request.
	OverflowDeclined bool
}

func (e *UnlimitedBusyError) Error() string {
	if e.OverflowDeclined {
		return fmt.Sprintf("%v (payg overflow declined)", e.Cause)
	}
	return e.Cause.Error()
}

func (e *UnlimitedBusyError) Unwrap() error { return e.Cause }

// isUnlimitedOverflowFundingRefusal reports a prepaid admission refusal that
// means the overflow cannot be funded: the request then falls back to the
// covered-request refusal (429), never a billing error.
func isUnlimitedOverflowFundingRefusal(err error) bool {
	// ErrRoutedNoPrepaidAccount wraps ErrRoutedInsufficientPrepaid and
	// errKeyBudgetReached wraps ErrKeyBudgetExceeded.
	return errors.Is(err, ErrRoutedInsufficientPrepaid) || errors.Is(err, ErrKeyBudgetExceeded)
}
