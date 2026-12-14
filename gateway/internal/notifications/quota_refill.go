package notifications

import (
	"context"
	"errors"
	"log/slog"
	"net/url"
	"strings"
	"time"

	"github.com/augstar/macprovider-gateway/internal/auth"
	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/storage"
)

// Store is the storage the quota-refill scheduler needs.
type Store interface {
	QuotaRefillCandidates(ctx context.Context, q storage.QuotaRefillQuery) ([]storage.QuotaRefillCandidate, error)
	ClaimEmailNotification(ctx context.Context, accountID, template, dayUTC string, now time.Time) (bool, error)
	FinishEmailNotification(ctx context.Context, accountID, template, dayUTC, status, providerMessageID string, now time.Time) error
	PruneEmailNotificationLog(ctx context.Context, beforeDayUTC string) (int64, error)
}

// PaidChecker reports whether an account has paid funding (a balance or a
// Malibu Plan). An error is treated as paid: the account is skipped.
type PaidChecker func(ctx context.Context, accountID string) (bool, error)

// PausedFunc reports whether the service is closed to buyers (kill switch
// or buyer hold); no "your tokens are back" mail goes out then.
type PausedFunc func() bool

const (
	// UnsubscribePath is the public one-click unsubscribe endpoint.
	UnsubscribePath = "/v1/notifications/unsubscribe"

	// sendWindow is how long after the configured send time a day's run may
	// still start (for a gateway that was down at 00:05). Later than that
	// the day is skipped: a refill email in the evening reads as noise.
	sendWindow = 6 * time.Hour
	// paidLookbackDays excludes accounts with an allowance-funded request
	// in this many days before yesterday.
	paidLookbackDays = 30
	// logRetentionDays bounds email_notification_log.
	logRetentionDays = 120
	// maxCandidatesPerRun bounds one day's sends.
	maxCandidatesPerRun = 10000
	tickInterval        = time.Minute
)

// Scheduler sends the daily quota-refill email.
type Scheduler struct {
	cfg    config.NotificationsConfig
	store  Store
	sender Sender
	signer *TokenSigner
	paid   PaidChecker
	paused PausedFunc
	now    func() time.Time
	sleep  func(ctx context.Context, d time.Duration) error

	lastRunDay string
}

// NewScheduler wires a scheduler. paid must not be nil; paused may be.
func NewScheduler(cfg config.NotificationsConfig, store Store, sender Sender, signer *TokenSigner, paid PaidChecker, paused PausedFunc) (*Scheduler, error) {
	if store == nil || sender == nil || signer == nil || paid == nil {
		return nil, errors.New("notifications scheduler: missing dependency")
	}
	if cfg.RateLimitPerSec <= 0 {
		return nil, errors.New("notifications scheduler: rate_limit_per_sec must be positive")
	}
	return &Scheduler{
		cfg: cfg, store: store, sender: sender, signer: signer, paid: paid, paused: paused,
		now:   func() time.Time { return time.Now().UTC() },
		sleep: sleepCtx,
	}, nil
}

// SetClock replaces the clock and sleeper (tests).
func (s *Scheduler) SetClock(now func() time.Time, sleep func(ctx context.Context, d time.Duration) error) {
	if now != nil {
		s.now = now
	}
	if sleep != nil {
		s.sleep = sleep
	}
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// Run checks once a minute and runs each UTC day's send once, at or after
// send_hour_utc:send_minute_utc. It returns when ctx ends.
func (s *Scheduler) Run(ctx context.Context) {
	for {
		s.tick(ctx)
		if err := s.sleep(ctx, tickInterval); err != nil {
			return
		}
	}
}

func (s *Scheduler) tick(ctx context.Context) {
	now := s.now().UTC()
	day := now.Format("2006-01-02")
	if day == s.lastRunDay {
		return
	}
	start := time.Date(now.Year(), now.Month(), now.Day(), s.cfg.SendHourUTC, s.cfg.SendMinuteUTC, 0, 0, time.UTC)
	if now.Before(start) {
		return
	}
	if now.After(start.Add(sendWindow)) {
		s.lastRunDay = day
		return
	}
	if s.paused != nil && s.paused() {
		// Retry on the next tick, within the window.
		return
	}
	res, err := s.RunDay(ctx, now)
	if err != nil {
		slog.Warn("quota refill email run failed", "day_utc", day, "error", err)
		return
	}
	s.lastRunDay = day
	slog.Info("quota refill email run finished", "day_utc", day, "candidates", res.Candidates,
		"sent", res.Sent, "failed", res.Failed, "skipped_paid", res.SkippedPaid, "already_claimed", res.AlreadyClaimed)
}

// RunResult counts one day's outcomes.
type RunResult struct {
	Candidates, Sent, Failed, SkippedPaid, AlreadyClaimed int
}

// RunDay sends the quota-refill email for now's UTC day to every eligible
// account. Each send is claimed first (UNIQUE account/template/day), so a
// repeat run, a restart or a second gateway sends nothing twice.
func (s *Scheduler) RunDay(ctx context.Context, now time.Time) (RunResult, error) {
	now = now.UTC()
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	day := today.Format("2006-01-02")
	yesterday := today.AddDate(0, 0, -1)
	var res RunResult
	if _, err := s.store.PruneEmailNotificationLog(ctx, today.AddDate(0, 0, -logRetentionDays).Format("2006-01-02")); err != nil {
		slog.Warn("quota refill email log prune failed", "error", err)
	}
	candidates, err := s.store.QuotaRefillCandidates(ctx, storage.QuotaRefillQuery{
		DayUTC:                  day,
		YesterdayUTC:            yesterday.Format("2006-01-02"),
		PaidLookbackUTC:         yesterday.AddDate(0, 0, -paidLookbackDays).Format("2006-01-02"),
		MinTokensUsedYesterday:  s.cfg.MinTokensUsedYesterday,
		MaxConsecutiveUnengaged: s.cfg.MaxConsecutiveUnengaged,
		Limit:                   maxCandidatesPerRun,
	})
	if err != nil {
		return res, err
	}
	res.Candidates = len(candidates)
	interval := time.Second / time.Duration(s.cfg.RateLimitPerSec)
	attempted := false
	for _, c := range candidates {
		if err := ctx.Err(); err != nil {
			return res, err
		}
		if s.paused != nil && s.paused() {
			return res, errors.New("service paused mid-run")
		}
		if !auth.DeliverableEmail(c.Email) {
			continue
		}
		claimed, err := s.store.ClaimEmailNotification(ctx, c.AccountID, storage.EmailTemplateQuotaRefill, day, s.now())
		if err != nil {
			return res, err
		}
		if !claimed {
			res.AlreadyClaimed++
			continue
		}
		paid, err := s.paid(ctx, c.AccountID)
		if err != nil || paid {
			// Unknown funding is treated as paid: never nag a paying user.
			res.SkippedPaid++
			s.finish(ctx, c.AccountID, day, storage.EmailStatusSkipped, "")
			continue
		}
		if attempted {
			if err := s.sleep(ctx, interval); err != nil {
				s.finish(ctx, c.AccountID, day, storage.EmailStatusFailed, "")
				return res, err
			}
		}
		attempted = true
		id, err := s.send(ctx, c, day)
		if err != nil {
			res.Failed++
			slog.Warn("quota refill email send failed", "account_id", c.AccountID, "error", err)
			s.finish(ctx, c.AccountID, day, storage.EmailStatusFailed, "")
			continue
		}
		res.Sent++
		s.finish(ctx, c.AccountID, day, storage.EmailStatusSent, id)
	}
	return res, nil
}

func (s *Scheduler) finish(ctx context.Context, accountID, day, status, id string) {
	if err := s.store.FinishEmailNotification(context.WithoutCancel(ctx), accountID, storage.EmailTemplateQuotaRefill, day, status, id, s.now()); err != nil {
		slog.Warn("quota refill email log update failed", "account_id", accountID, "status", status, "error", err)
	}
}

func (s *Scheduler) send(ctx context.Context, c storage.QuotaRefillCandidate, day string) (string, error) {
	unsubscribeURL, err := s.UnsubscribeURL(c.AccountID)
	if err != nil {
		return "", err
	}
	subject, htmlBody, textBody := RenderQuotaRefill(unsubscribeURL)
	return s.sender.Send(ctx, Message{
		To: c.Email, Subject: subject, HTML: htmlBody, Text: textBody,
		UnsubscribeURL: unsubscribeURL,
		IdempotencyKey: storage.EmailTemplateQuotaRefill + ":" + c.AccountID + ":" + day,
	})
}

// UnsubscribeURL returns the signed one-click unsubscribe link for accountID.
func (s *Scheduler) UnsubscribeURL(accountID string) (string, error) {
	token, err := s.signer.Sign(accountID, s.now())
	if err != nil {
		return "", err
	}
	return strings.TrimRight(s.cfg.PublicAPIBaseURL, "/") + UnsubscribePath + "?token=" + url.QueryEscape(token), nil
}
