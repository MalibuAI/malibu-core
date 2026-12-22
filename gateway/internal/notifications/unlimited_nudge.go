package notifications

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"strings"
	"time"

	"github.com/augstar/macprovider-gateway/internal/auth"
	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/storage"
)

const (
	unlimitedNudgeInitialDelay  = 30 * time.Second
	unlimitedNudgeFetchLimit    = 100
	unlimitedNudgeMaxPages      = 50
	unlimitedNudgeFinishTimeout = 5 * time.Second
)

// ZeroUsageTrial is one active, non-canceled Unlimited Plan trial returned by
// the coordinator's zero-usage-trials endpoint.
type ZeroUsageTrial struct {
	ID                   int64  `json:"id"`
	AccountID            string `json:"account_id"`
	StripeSubscriptionID string `json:"stripe_subscription_id"`
	CreatedAtUTC         string `json:"created_at_utc"`
	TrialEndMs           int64  `json:"trial_end_ms"`
}

// ZeroUsageTrialFetcher loads a page of eligible zero-usage trials with
// ID > afterID from the coordinator.
type ZeroUsageTrialFetcher func(ctx context.Context, minAgeMinutes, maxAgeMinutes int, afterID int64, limit int) ([]ZeroUsageTrial, error)

// TrialRecipient is the resolved recipient email and eligibility for one account.
type TrialRecipient struct {
	Email    string
	Eligible bool
}

// TrialRecipientLookup checks account status, email preferences, and verified
// deliverable email for one account.
type TrialRecipientLookup func(ctx context.Context, accountID string) (TrialRecipient, error)

// UnlimitedNudgeStore records idempotent delivery state for trial nudge emails.
type UnlimitedNudgeStore interface {
	ClaimEmailNotification(ctx context.Context, accountID, template, dayUTC string, now time.Time) (bool, error)
	FinishEmailNotification(ctx context.Context, accountID, template, dayUTC, status, providerMessageID string, now time.Time) error
	ReleaseEmailNotificationClaim(ctx context.Context, accountID, template, dayUTC string) error
	CountEmailNotificationAttemptsCreatedOnDay(ctx context.Context, template, sendDayUTC string) (int, error)
}

// UnlimitedNudgeResult counts outcomes from one RunOnce pass.
type UnlimitedNudgeResult struct {
	Trials, Sent, Failed, AlreadyClaimed, SkippedIneligible, NoLongerEligible, DryRun int
	CapReached                                                                        bool
}

// UnlimitedNudgeRunner polls for zero-usage Unlimited Plan trials and sends
// the setup nudge email at most once per trial.
type UnlimitedNudgeRunner struct {
	cfg           config.NotificationsConfig
	store         UnlimitedNudgeStore
	sender        Sender
	signer        *TokenSigner
	fetcher       ZeroUsageTrialFetcher
	lookup        TrialRecipientLookup
	primaryLookup TrialRecipientLookup
	paused        PausedFunc
	writeGuard    WriteGuardFunc
	now           func() time.Time
	sleep         func(ctx context.Context, d time.Duration) error

	stoppedUntil time.Time
}

// NewUnlimitedNudgeRunner wires an UnlimitedNudgeRunner. paused may be nil.
func NewUnlimitedNudgeRunner(
	cfg config.NotificationsConfig,
	store UnlimitedNudgeStore,
	sender Sender,
	signer *TokenSigner,
	fetcher ZeroUsageTrialFetcher,
	lookup TrialRecipientLookup,
	paused PausedFunc,
) (*UnlimitedNudgeRunner, error) {
	if store == nil || sender == nil || signer == nil || fetcher == nil || lookup == nil {
		return nil, errors.New("unlimited nudge runner: missing dependency")
	}
	if cfg.RateLimitPerSec <= 0 {
		return nil, errors.New("unlimited nudge runner: rate_limit_per_sec must be positive")
	}
	if cfg.UnlimitedTrialNudgePollMinutes < 0 {
		return nil, errors.New("unlimited nudge runner: poll_minutes must be non-negative")
	}
	return &UnlimitedNudgeRunner{
		cfg:     cfg,
		store:   store,
		sender:  sender,
		signer:  signer,
		fetcher: fetcher,
		lookup:  lookup,
		paused:  paused,
		now:     func() time.Time { return time.Now().UTC() },
		sleep:   sleepCtx,
	}, nil
}

// SetPrimaryLookup sets a primary-handle recipient lookup called right before
// sending (after claiming and rate-limit sleeping) so opt-outs or account
// suspensions that occurred during the batch stop the send.
func (r *UnlimitedNudgeRunner) SetPrimaryLookup(fn TrialRecipientLookup) {
	r.primaryLookup = fn
}

// SetWriteGuard installs an optional write guard checked around every
// DB-mutating notification operation so replication fencing can drain cleanly.
func (r *UnlimitedNudgeRunner) SetWriteGuard(fn WriteGuardFunc) {
	r.writeGuard = fn
}

func (r *UnlimitedNudgeRunner) enterWrite() (func(), bool) {
	if r.writeGuard == nil {
		return func() {}, true
	}
	return r.writeGuard()
}

// SetClock replaces the clock and sleeper (tests).
func (r *UnlimitedNudgeRunner) SetClock(now func() time.Time, sleep func(ctx context.Context, d time.Duration) error) {
	if now != nil {
		r.now = now
	}
	if sleep != nil {
		r.sleep = sleep
	}
}

// Run polls on the configured interval until ctx ends. On ErrProviderStop it
// logs at ERROR level and pauses until the next UTC day so outages or exhausted
// quotas do not keep consuming trial nudge locks every poll interval.
func (r *UnlimitedNudgeRunner) Run(ctx context.Context) {
	if err := r.sleep(ctx, unlimitedNudgeInitialDelay); err != nil {
		return
	}
	poll := time.Duration(r.cfg.UnlimitedTrialNudgePollOrDefault()) * time.Minute
	for {
		r.tick(ctx)
		if err := r.sleep(ctx, poll); err != nil {
			return
		}
	}
}

func (r *UnlimitedNudgeRunner) tick(ctx context.Context) {
	now := r.now().UTC()
	if !r.stoppedUntil.IsZero() && now.Before(r.stoppedUntil) {
		return
	}
	res, err := r.RunOnce(ctx)
	if errors.Is(err, ErrProviderStop) {
		stopNow := r.now().UTC()
		nextDay := time.Date(stopNow.Year(), stopNow.Month(), stopNow.Day()+1, 0, 0, 0, 0, time.UTC)
		r.stoppedUntil = nextDay
		slog.Error("unlimited trial nudge stopped by provider until next UTC day",
			"error", err, "stopped_until", nextDay.Format(time.RFC3339),
			"sent", res.Sent, "failed", res.Failed)
		return
	}
	if err != nil && !errors.Is(err, context.Canceled) {
		slog.Warn("unlimited trial nudge pass incomplete", "error", err)
	}
}

// RunOnce executes one paginated polling pass. Each trial is keyed by the UTC
// date of its CreatedAtUTC timestamp so UTC midnight rollovers keep the same
// idempotency key and never send twice.
func (r *UnlimitedNudgeRunner) RunOnce(ctx context.Context) (UnlimitedNudgeResult, error) {
	var res UnlimitedNudgeResult
	if r.paused != nil && r.paused() {
		return res, nil
	}
	minAge := r.cfg.UnlimitedTrialNudgeMinAgeOrDefault()
	maxAge := r.cfg.UnlimitedTrialNudgeMaxAgeOrDefault()
	interval := time.Second / time.Duration(r.cfg.RateLimitPerSec)
	attempted := false
	var afterID int64

	for pageNum := 0; pageNum < unlimitedNudgeMaxPages; pageNum++ {
		trials, err := r.fetcher(ctx, minAge, maxAge, afterID, unlimitedNudgeFetchLimit)
		if err != nil {
			slog.Warn("unlimited trial nudge fetch failed", "error", err)
			return res, err
		}
		if len(trials) == 0 {
			return res, nil
		}
		res.Trials += len(trials)

		for _, trial := range trials {
			if err := ctx.Err(); err != nil {
				return res, err
			}
			if r.paused != nil && r.paused() {
				return res, errors.New("service paused mid-run")
			}
			createdAt, err := time.Parse(time.RFC3339Nano, trial.CreatedAtUTC)
			if err != nil || trial.AccountID == "" || trial.StripeSubscriptionID == "" {
				slog.Warn("unlimited trial nudge skipped invalid trial", "account_id", trial.AccountID, "error", err)
				res.SkippedIneligible++
				continue
			}
			dayUTC := createdAt.UTC().Format("2006-01-02")

			now := r.now().UTC()
			capped, err := r.capReached(ctx, now.Format("2006-01-02"), res)
			if err != nil {
				return res, err
			}
			if capped {
				res.CapReached = true
				return res, nil
			}

			rec, err := r.lookup(ctx, trial.AccountID)
			if err != nil {
				slog.Warn("unlimited trial nudge recipient lookup failed", "account_id", trial.AccountID, "error", err)
				continue
			}
			if !rec.Eligible || !auth.DeliverableEmail(rec.Email) {
				res.SkippedIneligible++
				continue
			}

			if r.cfg.DryRun {
				res.DryRun++
				slog.Info("unlimited trial nudge dry run", "account_id", trial.AccountID, "day_utc", dayUTC)
				continue
			}

			if attempted {
				if err := r.sleep(ctx, interval); err != nil {
					return res, err
				}
			}
			attempted = true

			stepErr := func() error {
				leave, admitted := r.enterWrite()
				if !admitted {
					return errors.New("service paused mid-run")
				}
				defer leave()

				claimed, err := r.store.ClaimEmailNotification(ctx, trial.AccountID, storage.EmailTemplateUnlimitedTrialNudge, dayUTC, now)
				if err != nil {
					return err
				}
				if !claimed {
					res.AlreadyClaimed++
					return nil
				}

				// Re-verify account status, opt-in preference, and email on the primary
				// handle right before sending (guards against unsubscribe or suspension
				// during the batch or rate-limit sleep).
				toEmail := rec.Email
				if r.primaryLookup != nil {
					fresh, err := r.primaryLookup(ctx, trial.AccountID)
					if err != nil {
						slog.Warn("unlimited trial nudge primary eligibility re-check failed", "account_id", trial.AccountID, "error", err)
						r.releaseClaim(ctx, trial.AccountID, dayUTC)
						return err
					}
					if !fresh.Eligible || !auth.DeliverableEmail(fresh.Email) {
						r.finish(ctx, trial.AccountID, dayUTC, storage.EmailStatusSkipped, "")
						res.NoLongerEligible++
						return nil
					}
					toEmail = fresh.Email
				}

				sendNow := r.now().UTC()
				tok, err := r.signer.Sign(trial.AccountID, sendNow)
				if err != nil {
					res.Failed++
					slog.Warn("unlimited trial nudge sign unsubscribe token failed", "account_id", trial.AccountID, "error", err)
					r.finish(ctx, trial.AccountID, dayUTC, storage.EmailStatusFailed, "")
					return nil
				}
				unsubURL := strings.TrimRight(r.cfg.PublicAPIBaseURL, "/") + UnsubscribePath + "?token=" + url.QueryEscape(tok)
				subject, htmlBody, textBody := RenderUnlimitedTrialNudge(unsubURL)

				msgID, err := r.sender.Send(ctx, Message{
					To:             toEmail,
					Subject:        subject,
					HTML:           htmlBody,
					Text:           textBody,
					UnsubscribeURL: unsubURL,
					IdempotencyKey: fmt.Sprintf("unlimited-trial-nudge:%s:%s", trial.AccountID, trial.StripeSubscriptionID),
				})
				if err != nil {
					res.Failed++
					slog.Warn("unlimited trial nudge send failed", "account_id", trial.AccountID, "error", err)
					r.finish(ctx, trial.AccountID, dayUTC, storage.EmailStatusFailed, "")
					if errors.Is(err, ErrProviderStop) {
						return err
					}
					return nil
				}
				res.Sent++
				r.finish(ctx, trial.AccountID, dayUTC, storage.EmailStatusSent, msgID)
				return nil
			}()
			if stepErr != nil {
				return res, stepErr
			}
		}

		if len(trials) < unlimitedNudgeFetchLimit {
			return res, nil
		}
		lastID := trials[len(trials)-1].ID
		if lastID <= afterID {
			return res, nil
		}
		afterID = lastID
	}
	return res, nil
}

func (r *UnlimitedNudgeRunner) capReached(ctx context.Context, todayUTC string, res UnlimitedNudgeResult) (bool, error) {
	if r.cfg.MaxSendsPerRun <= 0 {
		return false, nil
	}
	if r.cfg.DryRun {
		return res.DryRun >= r.cfg.MaxSendsPerRun, nil
	}
	if res.Sent+res.Failed >= r.cfg.MaxSendsPerRun {
		return true, nil
	}
	n, err := r.store.CountEmailNotificationAttemptsCreatedOnDay(ctx, storage.EmailTemplateUnlimitedTrialNudge, todayUTC)
	if err != nil {
		return false, err
	}
	return n >= r.cfg.MaxSendsPerRun, nil
}

func (r *UnlimitedNudgeRunner) finish(ctx context.Context, accountID, dayUTC, status, msgID string) {
	finishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), unlimitedNudgeFinishTimeout)
	defer cancel()
	if err := r.store.FinishEmailNotification(finishCtx, accountID, storage.EmailTemplateUnlimitedTrialNudge, dayUTC, status, msgID, r.now().UTC()); err != nil {
		slog.Warn("unlimited trial nudge finish log failed", "account_id", accountID, "status", status, "error", err)
	}
}

func (r *UnlimitedNudgeRunner) releaseClaim(ctx context.Context, accountID, dayUTC string) {
	releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), unlimitedNudgeFinishTimeout)
	defer cancel()
	if err := r.store.ReleaseEmailNotificationClaim(releaseCtx, accountID, storage.EmailTemplateUnlimitedTrialNudge, dayUTC); err != nil {
		slog.Warn("unlimited trial nudge release claim failed", "account_id", accountID, "error", err)
	}
}
