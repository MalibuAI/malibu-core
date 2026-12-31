package router

import (
	"context"
	"log/slog"
	"net/http"

	"github.com/augstar/macprovider-gateway/internal/storage"
)

// notificationStatsDays is how many UTC days GET /admin/notifications/stats
// covers: today and the 7 days before it.
const notificationStatsDays = 8

// notificationStatsStore is the aggregate read behind
// GET /admin/notifications/stats.
type notificationStatsStore interface {
	EmailNotificationCounts(ctx context.Context, fromDayUTC string) ([]storage.EmailNotificationCount, error)
}

type paymentEmailStatsStore interface {
	PaymentEmailCounts(ctx context.Context, fromDayUTC string) ([]storage.EmailNotificationCount, error)
}

var (
	notificationStatsTemplates = []string{
		storage.EmailTemplateQuotaRefill,
		storage.EmailTemplateUnlimitedTrialNudge,
		storage.EmailTemplateUnlimitedRenewalReminder,
		storage.EmailTemplateUnlimitedLongWait,
		storage.EmailTemplatePaymentTopUpConfirmed,
		storage.EmailTemplatePaymentAutoRechargeConfirmed,
		storage.EmailTemplatePaymentPlanConfirmed,
		storage.EmailTemplatePaymentUnlimitedConfirmed,
		storage.EmailTemplatePlanNonRenewal,
		storage.EmailTemplatePassNonstop,
		storage.EmailTemplatePassWaitlistJoined,
		storage.EmailTemplatePassWaitlistFriend,
		storage.EmailTemplatePassWaitlistOffer,
		storage.EmailTemplatePassWaitlistConnect,
		storage.EmailTemplatePassWaitlistConnectReminder,
		storage.EmailTemplatePassWaitlistLine,
		storage.EmailTemplatePassWaitlistOpen,
	}
	notificationStatsStatuses = []string{storage.EmailStatusSent, storage.EmailStatusFailed, storage.EmailStatusSkipped}
)

type notificationStatsDay struct {
	DayUTC    string                    `json:"day_utc"`
	Templates map[string]map[string]int `json:"templates"`
}

// handleNotificationStats serves GET /admin/notifications/stats (operator
// key): email_notification_log row counts per UTC day, template and status
// for today and the last 7 days, plus the sender's schedule settings. It
// returns integers only; no account id, address, provider message id or
// provider error. A row claimed for a send still in flight counts as failed.
func (s *Server) handleNotificationStats(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	if !s.adminReadAuthorized(w, r) {
		return
	}
	store, ok := s.readStore().(notificationStatsStore)
	if !ok {
		store, ok = s.store.(notificationStatsStore)
	}
	if !ok {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "notification_stats_unavailable", "Notification stats are not available on this store")
		return
	}
	now := s.now().UTC()
	from := now.AddDate(0, 0, -(notificationStatsDays - 1)).Format("2006-01-02")
	rows, err := store.EmailNotificationCounts(r.Context(), from)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "server_error", "notification_stats_failed", "Could not load notification stats")
		return
	}
	pStore, ok := s.readStore().(paymentEmailStatsStore)
	if !ok {
		pStore, ok = s.store.(paymentEmailStatsStore)
	}
	if ok {
		pRows, err := pStore.PaymentEmailCounts(r.Context(), from)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "server_error", "notification_stats_failed", "Could not load notification stats")
			return
		}
		rows = append(rows, pRows...)
	} else {
		slog.Warn("notification stats: store does not implement PaymentEmailCounts")
	}
	days := make([]notificationStatsDay, notificationStatsDays)
	index := make(map[string]int, notificationStatsDays)
	for i := range days {
		day := now.AddDate(0, 0, -i).Format("2006-01-02")
		templates := make(map[string]map[string]int, len(notificationStatsTemplates))
		for _, t := range notificationStatsTemplates {
			statuses := make(map[string]int, len(notificationStatsStatuses))
			for _, st := range notificationStatsStatuses {
				statuses[st] = 0
			}
			templates[t] = statuses
		}
		days[i] = notificationStatsDay{DayUTC: day, Templates: templates}
		index[day] = i
	}
	for _, row := range rows {
		i, ok := index[row.DayUTC]
		if !ok {
			continue
		}
		statuses, ok := days[i].Templates[row.Template]
		if !ok {
			continue
		}
		if _, ok := statuses[row.Status]; ok {
			statuses[row.Status] += row.Count
		}
	}
	cfg := s.cfg.Notifications
	writeJSON(w, http.StatusOK, map[string]any{
		"object":            "admin.notifications.stats",
		"today_utc":         days[0].DayUTC,
		"enabled":           cfg.Enabled,
		"dry_run":           cfg.DryRun,
		"send_hour_utc":     cfg.SendHourUTC,
		"send_minute_utc":   cfg.SendMinuteUTC,
		"max_sends_per_run": cfg.MaxSendsPerRun,
		"days":              days,
	})
}
