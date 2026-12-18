package router

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/storage/sqlite"
)

func TestWalletSessionUsageRetentionMatchesStoreFloor(t *testing.T) {
	if walletSessionUsageRetention != sqlite.UsageEventsRetention() {
		t.Fatalf("router floor %s != store floor %s", walletSessionUsageRetention, sqlite.UsageEventsRetention())
	}
}

func TestParseWalletSessionUsageRangeClampsToRetention(t *testing.T) {
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	floor := now.Add(-walletSessionUsageRetention)
	parse := func(query string) (time.Time, time.Time, bool, *httptest.ResponseRecorder) {
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodGet, "/x?"+query, nil)
		since, until, ok := parseWalletSessionUsageRange(w, r, now)
		return since, until, ok, w
	}
	// Default 30-day range is inside the floor and unchanged.
	if since, until, ok, _ := parse(""); !ok || !since.Equal(now.Add(-30*24*time.Hour)) || !until.Equal(now) {
		t.Fatalf("default range = %s..%s ok=%v", since, until, ok)
	}
	// A 90-day range starts at the floor.
	since90 := strconv.FormatInt(now.Add(-90*24*time.Hour).Unix(), 10)
	if since, _, ok, _ := parse("since_unix=" + since90); !ok || !since.Equal(floor) {
		t.Fatalf("90-day range since = %s ok=%v, want %s", since, ok, floor)
	}
	// A range wholly before the floor is refused with a clear code.
	until40 := strconv.FormatInt(now.Add(-40*24*time.Hour).Unix(), 10)
	_, _, ok, w := parse("since_unix=" + since90 + "&until_unix=" + until40)
	if ok || w.Code != http.StatusBadRequest {
		t.Fatalf("pre-floor range ok=%v code=%d", ok, w.Code)
	}
	var body struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || body.Error.Code != "invalid_request" || !strings.Contains(body.Error.Message, "not retained") {
		t.Fatalf("error body = %s", w.Body.String())
	}
	// Ranges over 90 days are still invalid.
	since100 := strconv.FormatInt(now.Add(-100*24*time.Hour).Unix(), 10)
	if _, _, ok, _ := parse("since_unix=" + since100); ok {
		t.Fatal("100-day range accepted")
	}
}
