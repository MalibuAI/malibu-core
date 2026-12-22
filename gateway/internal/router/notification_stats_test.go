package router

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/storage"
)

func TestAdminNotificationStats(t *testing.T) {
	h, store, _, _ := newTestHarnessConfig(t, &countingOAuth{}, func(c *config.Config) {
		c.Notifications.SendHourUTC = 0
		c.Notifications.SendMinuteUTC = 5
		c.Notifications.MaxSendsPerRun = 250
	})
	ctx := context.Background()
	now := fixedNow() // 2026-05-29
	log := func(id, day, status, msgID string) {
		t.Helper()
		if ok, err := store.ClaimEmailNotification(ctx, id, storage.EmailTemplateQuotaRefill, day, now); err != nil || !ok {
			t.Fatalf("claim: ok=%v err=%v", ok, err)
		}
		if err := store.FinishEmailNotification(ctx, id, storage.EmailTemplateQuotaRefill, day, status, msgID, now); err != nil {
			t.Fatalf("finish: %v", err)
		}
	}
	log("acct_stats_a", "2026-05-29", storage.EmailStatusSent, "msg_secret_a")
	log("acct_stats_b", "2026-05-29", storage.EmailStatusSent, "msg_secret_b")
	log("acct_stats_c", "2026-05-29", storage.EmailStatusFailed, "")
	log("acct_stats_a", "2026-05-22", storage.EmailStatusSkipped, "")
	log("acct_stats_a", "2026-05-21", storage.EmailStatusSent, "msg_secret_old") // outside the 8 days

	for _, bearer := range []string{"", "wrong"} {
		req := httptest.NewRequest(http.MethodGet, "/admin/notifications/stats", nil)
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		resp := httptest.NewRecorder()
		h.ServeHTTP(resp, req)
		if resp.Code != http.StatusUnauthorized {
			t.Fatalf("bearer %q status=%d", bearer, resp.Code)
		}
	}
	post := httptest.NewRequest(http.MethodPost, "/admin/notifications/stats", nil)
	post.Header.Set("Authorization", "Bearer operator-key")
	postResp := httptest.NewRecorder()
	h.ServeHTTP(postResp, post)
	if postResp.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST status=%d", postResp.Code)
	}

	req := httptest.NewRequest(http.MethodGet, "/admin/notifications/stats", nil)
	req.Header.Set("Authorization", "Bearer operator-key")
	resp := httptest.NewRecorder()
	h.ServeHTTP(resp, req)
	if resp.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", resp.Code, resp.Body.String())
	}
	body := resp.Body.String()
	for _, leak := range []string{"acct_", "msg_secret", "@"} {
		if strings.Contains(body, leak) {
			t.Fatalf("stats leak %q: %s", leak, body)
		}
	}
	var out struct {
		Object         string `json:"object"`
		TodayUTC       string `json:"today_utc"`
		SendHourUTC    int    `json:"send_hour_utc"`
		SendMinuteUTC  int    `json:"send_minute_utc"`
		MaxSendsPerRun int    `json:"max_sends_per_run"`
		Days           []struct {
			DayUTC    string                    `json:"day_utc"`
			Templates map[string]map[string]int `json:"templates"`
		} `json:"days"`
	}
	if err := json.Unmarshal(resp.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out.Object != "admin.notifications.stats" || out.TodayUTC != "2026-05-29" || out.SendHourUTC != 0 ||
		out.SendMinuteUTC != 5 || out.MaxSendsPerRun != 250 || len(out.Days) != 8 {
		t.Fatalf("stats = %+v", out)
	}
	if out.Days[0].DayUTC != "2026-05-29" || out.Days[7].DayUTC != "2026-05-22" {
		t.Fatalf("day range = %s..%s", out.Days[0].DayUTC, out.Days[7].DayUTC)
	}
	today := out.Days[0].Templates[storage.EmailTemplateQuotaRefill]
	if today["sent"] != 2 || today["failed"] != 1 || today["skipped"] != 0 {
		t.Fatalf("today = %+v", today)
	}
	if got := out.Days[7].Templates[storage.EmailTemplateQuotaRefill]; got["skipped"] != 1 || got["sent"] != 0 {
		t.Fatalf("day -7 = %+v", got)
	}
	if got := out.Days[3].Templates[storage.EmailTemplateQuotaRefill]; got["sent"] != 0 || got["failed"] != 0 || got["skipped"] != 0 {
		t.Fatalf("empty day = %+v", got)
	}
	if got := out.Days[0].Templates[storage.EmailTemplateUnlimitedTrialNudge]; got == nil || got["sent"] != 0 || got["failed"] != 0 || got["skipped"] != 0 {
		t.Fatalf("unlimited nudge stats = %+v", got)
	}
}
