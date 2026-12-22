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

// CandidateStore lists eligible accounts. It may be the read-only handle:
// the aggregate stays off the single-connection writer the money path uses.
type CandidateStore interface {
	QuotaRefillCandidates(ctx context.Context, q storage.QuotaRefillQuery) ([]storage.QuotaRefillCandidate, error)
}

// Store is the primary-handle storage the quota-refill scheduler needs.
type Store interface {
	CandidateStore
	QuotaRefillStillEligible(ctx context.Context, accountID string) (bool, error)
	ClaimEmailNotification(ctx context.Context, accountID, template, dayUTC string, now time.Time) (bool, error)
	FinishEmailNotification(ctx context.Context, accountID, template, dayUTC, status, providerMessageID string, now time.Time) error
	PruneEmailNotificationLog(ctx context.Context, beforeDayUTC string) (int64, error)
	CountEmailNotificationAttempts(ctx context.Context, template, dayUTC string) (int, error)
}

// PaidChecker reports whether an account has paid funding (a balance or a
// Malibu Plan). On an error the account is left unclaimed, and a later run
// inside the send window retries it.
type PaidChecker func(ctx context.Context, accountID string) (bool, error)

// PausedFunc reports whether the service is closed to buyers (kill switch
// or buyer hold); no "your tokens are back" mail goes out then.
type PausedFunc func() bool

const (
	// UnsubscribePath is the public one-click unsubscribe endpoint.
	UnsubscribePath = "/v1/notifications/unsubscribe"

	// sendWindow is how long after the configured send time a day's run may
	// still start or resume (a gateway down at 00:05, a coordinator blip).
	// Later than that the day is skipped: a refill email hours after the
	// reset reads as noise, and at night in the Americas.
	sendWindow = 3 * time.Hour
	// paidLookbackDays excludes accounts with an allowance-funded request
	// still on record in this many days before yesterday (terminal
	// reservations are kept about a week, so in practice that week; the
	// coordinator balance read is the backstop).
	paidLookbackDays = 30
	// logRetentionDays bounds email_notification_log.
	logRetentionDays = 120
	// candidatePageSize is how many candidates one query returns; the run
	// pages through all of them by account id.
	candidatePageSize = 500
	// fundingCheckInterval paces the coordinator balance reads (at most 10
	// a second per gateway).
	fundingCheckInterval = 100 * time.Millisecond
	// maxConsecutiveFundingErrors stops a run when the coordinator looks
	// down rather than failing one account.
	maxConsecutiveFundingErrors = 5
	// retryBackoff spaces runs after one that failed or left accounts
	// unchecked; still bounded by sendWindow.
	retryBackoff = 10 * time.Minute
	tickInterval = time.Minute
)

// WriteGuardFunc atomically admits a DB-writing notification pass when the
// gateway is not fenced for replication handoff.
type WriteGuardFunc func() (leave func(), ok bool)

// Scheduler sends the daily quota-refill email.
type Scheduler struct {
	cfg        config.NotificationsConfig
	store      Store
	candidates CandidateStore
	sender     Sender
	signer     *TokenSigner
	paid       PaidChecker
	paused     PausedFunc
	writeGuard WriteGuardFunc
	now        func() time.Time
	sleep      func(ctx context.Context, d time.Duration) error

	lastRunDay  string
	nextAttempt time.Time
}

// NewScheduler wires a scheduler. paid must not be nil; paused may be.
// Candidates are read through store unless SetCandidateStore names another.
func NewScheduler(cfg config.NotificationsConfig, store Store, sender Sender, signer *TokenSigner, paid PaidChecker, paused PausedFunc) (*Scheduler, error) {
	if store == nil || sender == nil || signer == nil || paid == nil {
		return nil, errors.New("notifications scheduler: missing dependency")
	}
	if cfg.RateLimitPerSec <= 0 {
		return nil, errors.New("notifications scheduler: rate_limit_per_sec must be positive")
	}
	return &Scheduler{
		cfg: cfg, store: store, candidates: store, sender: sender, signer: signer, paid: paid, paused: paused,
		now:   func() time.Time { return time.Now().UTC() },
		sleep: sleepCtx,
	}, nil
}

// SetCandidateStore reads candidates through c (the read-only handle).
func (s *Scheduler) SetCandidateStore(c CandidateStore) {
	if c != nil {
		s.candidates = c
	}
}

// SetWriteGuard installs an optional write guard checked around every
// DB-mutating notification operation so replication fencing can drain cleanly.
func (s *Scheduler) SetWriteGuard(fn WriteGuardFunc) {
	s.writeGuard = fn
}

func (s *Scheduler) enterWrite() (func(), bool) {
	if s.writeGuard == nil {
		return func() {}, true
	}
	return s.writeGuard()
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
	if day == s.lastRunDay || now.Before(s.nextAttempt) {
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
	switch {
	case errors.Is(err, ErrProviderStop):
		// A revoked key or an exhausted quota fails every remaining send:
		// retrying within the window would only hit the provider again.
		// The mark is in memory: a restart or the other color makes one
		// more attempt (one more failed row) before stopping too.
		s.lastRunDay = day
		slog.Error("quota refill email run stopped by provider", "day_utc", day, "error", err,
			"sent", res.Sent, "failed", res.Failed)
		return
	case err == nil && res.CapReached:
		s.lastRunDay = day
		slog.Warn("quota refill email run stopped at max_sends_per_run", "day_utc", day,
			"max_sends_per_run", s.cfg.MaxSendsPerRun, "sent", res.Sent, "failed", res.Failed,
			"dry_run", res.DryRun)
		return
	}
	if err != nil || res.FundingErrors > 0 {
		// Unclaimed accounts are retried after a backoff, within the window.
		s.nextAttempt = now.Add(retryBackoff)
		slog.Warn("quota refill email run incomplete", "day_utc", day, "error", err,
			"funding_errors", res.FundingErrors, "sent", res.Sent)
		return
	}
	s.lastRunDay = day
	slog.Info("quota refill email run finished", "day_utc", day, "candidates", res.Candidates,
		"sent", res.Sent, "failed", res.Failed, "skipped_paid", res.SkippedPaid, "already_claimed", res.AlreadyClaimed,
		"no_longer_eligible", res.NoLongerEligible, "dry_run", res.DryRun)
}

// RunResult counts one day's outcomes.
type RunResult struct {
	Candidates, Sent, Failed, SkippedPaid, AlreadyClaimed, NoLongerEligible, DryRun int
	// FundingErrors counts accounts left unclaimed because the coordinator
	// balance read failed; a later run retries them.
	FundingErrors int
	// CapReached is set when the run stopped at max_sends_per_run; the
	// remaining candidates were left unclaimed.
	CapReached bool
}

// RunDay sends the quota-refill email for now's UTC day to every eligible
// account, paging through candidates by account id. Each send is claimed
// first (UNIQUE account/template/day), so a repeat run, a restart or a
// second gateway sends nothing twice. An account whose coordinator balance
// read fails is left unclaimed and counted in FundingErrors; several
// failures in a row stop the run. With max_sends_per_run set the run stops,
// with CapReached and no error, once the day's send attempts reach it. A
// provider answer wrapping ErrProviderStop ends the run with that error.
func (s *Scheduler) RunDay(ctx context.Context, now time.Time) (RunResult, error) {
	now = now.UTC()
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	day := today.Format("2006-01-02")
	yesterday := today.AddDate(0, 0, -1)
	var res RunResult
	if ok := func() bool {
		leave, admitted := s.enterWrite()
		if !admitted {
			return false
		}
		defer leave()
		if _, err := s.store.PruneEmailNotificationLog(ctx, today.AddDate(0, 0, -logRetentionDays).Format("2006-01-02")); err != nil {
			slog.Warn("quota refill email log prune failed", "error", err)
		}
		return true
	}(); !ok {
		return res, errors.New("service paused")
	}
	query := storage.QuotaRefillQuery{
		DayUTC:                  day,
		YesterdayUTC:            yesterday.Format("2006-01-02"),
		PaidLookbackUTC:         yesterday.AddDate(0, 0, -paidLookbackDays).Format("2006-01-02"),
		MinTokensUsedYesterday:  s.cfg.MinTokensUsedYesterday,
		MaxConsecutiveUnengaged: s.cfg.MaxConsecutiveUnengaged,
		Limit:                   candidatePageSize,
	}
	interval := time.Second / time.Duration(s.cfg.RateLimitPerSec)
	attempted, checked := false, false
	fundingStreak := 0
	for {
		page, err := s.candidates.QuotaRefillCandidates(ctx, query)
		if err != nil {
			return res, err
		}
		if len(page) == 0 {
			return res, nil
		}
		query.AfterAccountID = page[len(page)-1].AccountID
		res.Candidates += len(page)
		for _, c := range page {
			if err := ctx.Err(); err != nil {
				return res, err
			}
			if s.paused != nil && s.paused() {
				return res, errors.New("service paused mid-run")
			}
			if !auth.DeliverableEmail(c.Email) {
				continue
			}
			// Checked before the funding read, so a capped day makes no
			// further coordinator calls either.
			capped, err := s.capReached(ctx, day, res)
			if err != nil {
				return res, err
			}
			if capped {
				res.CapReached = true
				return res, nil
			}
			// Funding first, before the daily lock, paced for the
			// coordinator. A failed read leaves the account unclaimed for
			// a later run; a streak of failures stops this one.
			if checked {
				if err := s.sleep(ctx, fundingCheckInterval); err != nil {
					return res, err
				}
			}
			checked = true
			paid, err := s.paid(ctx, c.AccountID)
			if err != nil {
				res.FundingErrors++
				fundingStreak++
				if fundingStreak >= maxConsecutiveFundingErrors {
					return res, errors.New("coordinator funding checks failing")
				}
				continue
			}
			fundingStreak = 0
			if paid {
				res.SkippedPaid++
				continue
			}
			if s.cfg.DryRun {
				res.DryRun++
				slog.Info("quota refill email dry run", "account_id", c.AccountID, "day_utc", day)
				continue
			}
			if attempted {
				if err := s.sleep(ctx, interval); err != nil {
					return res, err
				}
			}
			attempted = true
			stepErr := func() error {
				leave, admitted := s.enterWrite()
				if !admitted {
					return errors.New("service paused mid-run")
				}
				defer leave()
				claimed, err := s.store.ClaimEmailNotification(ctx, c.AccountID, storage.EmailTemplateQuotaRefill, day, s.now())
				if err != nil {
					return err
				}
				if !claimed {
					res.AlreadyClaimed++
					return nil
				}
				// The candidate page may be minutes old: re-read the rules
				// that can change meanwhile (unsubscribe, block) on the primary.
				still, err := s.store.QuotaRefillStillEligible(ctx, c.AccountID)
				if err != nil || !still {
					res.NoLongerEligible++
					s.finish(ctx, c.AccountID, day, storage.EmailStatusSkipped, "")
					return err
				}
				id, err := s.send(ctx, c, day)
				if err != nil {
					res.Failed++
					slog.Warn("quota refill email send failed", "account_id", c.AccountID, "error", err)
					s.finish(ctx, c.AccountID, day, storage.EmailStatusFailed, "")
					if errors.Is(err, ErrProviderStop) {
						return err
					}
					return nil
				}
				res.Sent++
				s.finish(ctx, c.AccountID, day, storage.EmailStatusSent, id)
				return nil
			}()
			if stepErr != nil {
				return res, stepErr
			}
		}
		if len(page) < candidatePageSize {
			return res, nil
		}
	}
}

// capReached reports whether the day's send attempts reached
// max_sends_per_run. Live runs count the log, so a restart, a retry run or a
// second gateway color shares the cap (colors racing can overshoot it by the
// sends in flight); a dry run, which writes no log rows, counts its own.
func (s *Scheduler) capReached(ctx context.Context, day string, res RunResult) (bool, error) {
	if s.cfg.MaxSendsPerRun <= 0 {
		return false, nil
	}
	if s.cfg.DryRun {
		return res.DryRun >= s.cfg.MaxSendsPerRun, nil
	}
	n, err := s.store.CountEmailNotificationAttempts(ctx, storage.EmailTemplateQuotaRefill, day)
	if err != nil {
		return false, err
	}
	return n >= s.cfg.MaxSendsPerRun, nil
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
