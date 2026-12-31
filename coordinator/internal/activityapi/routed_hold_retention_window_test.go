package activityapi

import (
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/config"
)

// The routed activity reads join routed_holds, which routed hold retention
// deletes after billing.routed_retention.holds_retention_days (SPEC-005
// §2.1d item 7). Every window they serve must stay inside the smallest
// retention the config accepts, or charged requests would drop out of them.
func TestActivityWindowsStayInsideRoutedHoldRetention(t *testing.T) {
	floor := time.Duration(config.MinRoutedHoldsRetentionDays) * 24 * time.Hour
	if cursorMaxAge >= floor {
		t.Fatalf("activity cursor window %v reaches routed hold retention floor %v", cursorMaxAge, floor)
	}
	// explorer.activity_max_window_days is validated to at most 31 days.
	if explorerMax := 31 * 24 * time.Hour; explorerMax >= floor {
		t.Fatalf("explorer activity window %v reaches routed hold retention floor %v", explorerMax, floor)
	}
}
