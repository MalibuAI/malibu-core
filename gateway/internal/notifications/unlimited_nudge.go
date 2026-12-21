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
	unlimitedNudgeInitialDelay = 30 * time.Second
	unlimitedNudgeFetchLimit   = 100
)

// ZeroUsageTrial is one active, non-canceled Unlimited Plan trial returned by
// the coordinator's zero-usage-trials endpoint.
type ZeroUsageTrial struct {
	AccountID            string `json:"account_id"`
	StripeSubscriptionID string `json:"stripe_subscription_id"`
	CreatedAtUTC         string `json:"created_at_utc"`
	TrialEndMs           int64  `json:"trial_end_ms"`
}

// ZeroUsageTrialFetcher loads eligible zero-usage trials from the coordinator.
type ZeroUsageTrialFetcher func(ctx context.Context, minAgeMinutes, maxAgeMinutes, limit int) ([]ZeroUsageTrial, error)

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
}

// UnlimitedNudgeResult counts outcomes from one RunOnce pass.
type UnlimitedNudgeResult struct {
	Trials, Sent, Failed, AlreadyClaimed, SkippedIneligible, DryRun int
}

// UnlimitedNudgeRunner polls for zero-usage Unlimited Plan trials and sends
// the setup nudge email at most once per trial.
type UnlimitedNudgeRunner struct {
	cfg     config.NotificationsConfig
	store   UnlimitedNudgeStore
	sender  Sender
	signer  *TokenSigner
	fetcher ZeroUsageTrialFetcher
	lookup  TrialRecipientLookup
	paused  PausedFunc
	now     func() time.Time
	sleep   func(ctx context.Context, d time.Duration) error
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

// SetClock replaces the clock and sleeper (tests).
func (r *UnlimitedNudgeRunner) SetClock(now func() time.Time, sleep func(ctx context.Context, d time.Duration) error) {
	if now != nil {
		r.now = now
	}
	if sleep != nil {
		r.sleep = sleep
	}
}

// Run polls on the configured interval until ctx ends.
func (r *UnlimitedNudgeRunner) Run(ctx context.Context) {
	if err := r.sleep(ctx, unlimitedNudgeInitialDelay); err != nil {
		return
	}
	poll := time.Duration(r.cfg.UnlimitedTrialNudgePollOrDefault()) * time.Minute
	for {
		if _, err := r.RunOnce(ctx); err != nil && !errors.Is(err, context.Canceled) {
			slog.Warn("unlimited trial nudge pass incomplete", "error", err)
		}
		if err := r.sleep(ctx, poll); err != nil {
			return
		}
	}
}

// RunOnce executes one polling pass. Each trial is keyed by the UTC date of
// its CreatedAtUTC timestamp so UTC midnight rollovers keep the same
// idempotency key and never send twice.
func (r *UnlimitedNudgeRunner) RunOnce(ctx context.Context) (UnlimitedNudgeResult, error) {
	var res UnlimitedNudgeResult
	if r.paused != nil && r.paused() {
		return res, nil
	}
	trials, err := r.fetcher(ctx, r.cfg.UnlimitedTrialNudgeMinAgeOrDefault(), r.cfg.UnlimitedTrialNudgeMaxAgeOrDefault(), unlimitedNudgeFetchLimit)
	if err != nil {
		slog.Warn("unlimited trial nudge fetch failed", "error", err)
		return res, err
	}
	res.Trials = len(trials)
	if len(trials) == 0 {
		return res, nil
	}

	interval := time.Second / time.Duration(r.cfg.RateLimitPerSec)
	attempted := false
	for _, trial := range trials {
		if err := ctx.Err(); err != nil {
			return res, err
		}
		if r.paused != nil && r.paused() {
			return res, errors.New("service paused mid-run")
		}
		createdAt, err := time.Parse(time.RFC3339Nano, trial.CreatedAtUTC)
		if err != nil || trial.AccountID == "" || trial.StripeSubscriptionID == "" {
			res.SkippedIneligible++
			continue
		}
		dayUTC := createdAt.UTC().Format("2006-01-02")

		rec, err := r.lookup(ctx, trial.AccountID)
		if err != nil {
			slog.Warn("unlimited trial nudge recipient lookup failed", "account_id", trial.AccountID, "error", err)
			continue
		}
		if !rec.Eligible || !auth.DeliverableEmail(rec.Email) {
			res.SkippedIneligible++
			continue
		}

		now := r.now().UTC()
		if r.cfg.DryRun {
			res.DryRun++
			slog.Info("unlimited trial nudge dry run", "account_id", trial.AccountID, "day_utc", dayUTC)
			continue
		}

		claimed, err := r.store.ClaimEmailNotification(ctx, trial.AccountID, storage.EmailTemplateUnlimitedTrialNudge, dayUTC, now)
		if err != nil {
			return res, err
		}
		if !claimed {
			res.AlreadyClaimed++
			continue
		}

		if attempted {
			if err := r.sleep(ctx, interval); err != nil {
				r.finish(ctx, trial.AccountID, dayUTC, storage.EmailStatusFailed, "")
				return res, err
			}
		}
		attempted = true

		tok, err := r.signer.Sign(trial.AccountID, now)
		if err != nil {
			res.Failed++
			slog.Warn("unlimited trial nudge sign unsubscribe token failed", "account_id", trial.AccountID, "error", err)
			r.finish(ctx, trial.AccountID, dayUTC, storage.EmailStatusFailed, "")
			continue
		}
		unsubURL := strings.TrimRight(r.cfg.PublicAPIBaseURL, "/") + UnsubscribePath + "?token=" + url.QueryEscape(tok)
		subject, htmlBody, textBody := RenderUnlimitedTrialNudge(unsubURL)

		msgID, err := r.sender.Send(ctx, Message{
			To:             rec.Email,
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
				return res, err
			}
			continue
		}
		res.Sent++
		r.finish(ctx, trial.AccountID, dayUTC, storage.EmailStatusSent, msgID)
	}
	return res, nil
}

func (r *UnlimitedNudgeRunner) finish(ctx context.Context, accountID, dayUTC, status, msgID string) {
	if err := r.store.FinishEmailNotification(ctx, accountID, storage.EmailTemplateUnlimitedTrialNudge, dayUTC, status, msgID, r.now().UTC()); err != nil {
		slog.Warn("unlimited trial nudge finish log failed", "account_id", accountID, "status", status, "error", err)
	}
}
