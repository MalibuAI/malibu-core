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

// unlimitedMail is one kind of Unlimited Plan email: whom it goes to and what
// it says. The runner handles claiming, eligibility, pacing and sending.
type unlimitedMail struct {
	name     string // log prefix and provider idempotency prefix
	template string
	poll     time.Duration
	// resend tries again at a later poll after a provider outage or a shutdown.
	resend bool
	fetch  func(ctx context.Context, afterID int64) ([]unlimitedMailTarget, error)
}

// unlimitedMailTarget is one email to send. DayUTC keys the once-only claim
// and Ref the provider idempotency key; an empty one skips the row.
type unlimitedMailTarget struct {
	ID                     int64
	AccountID, DayUTC, Ref string
	render                 func(unsubscribeURL string) (subject, htmlBody, textBody string)
}

// UnlimitedNudgeRunner polls for the recipients of one Unlimited Plan email
// and sends it at most once per account and claim day.
type UnlimitedNudgeRunner struct {
	mail          unlimitedMail
	cfg           config.NotificationsConfig
	store         UnlimitedNudgeStore
	sender        Sender
	signer        *TokenSigner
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
	if fetcher == nil {
		return nil, errors.New("unlimited nudge runner: missing dependency")
	}
	if cfg.UnlimitedTrialNudgePollMinutes < 0 {
		return nil, errors.New("unlimited nudge runner: poll_minutes must be non-negative")
	}
	return newUnlimitedMailRunner(unlimitedMail{
		name:     "unlimited-trial-nudge",
		template: storage.EmailTemplateUnlimitedTrialNudge,
		poll:     time.Duration(cfg.UnlimitedTrialNudgePollOrDefault()) * time.Minute,
		fetch: func(ctx context.Context, afterID int64) ([]unlimitedMailTarget, error) {
			trials, err := fetcher(ctx, cfg.UnlimitedTrialNudgeMinAgeOrDefault(), cfg.UnlimitedTrialNudgeMaxAgeOrDefault(), afterID, unlimitedNudgeFetchLimit)
			out := make([]unlimitedMailTarget, len(trials))
			for i, t := range trials {
				out[i] = unlimitedMailTarget{ID: t.ID, AccountID: t.AccountID, Ref: t.StripeSubscriptionID, render: RenderUnlimitedTrialNudge}
				// The day the trial started, so that a UTC midnight rollover
				// keeps the claim and never sends twice.
				if at, pErr := time.Parse(time.RFC3339Nano, t.CreatedAtUTC); pErr == nil {
					out[i].DayUTC = at.UTC().Format("2006-01-02")
				}
			}
			return out, err
		},
	}, cfg, store, sender, signer, lookup, paused)
}

func newUnlimitedMailRunner(
	mail unlimitedMail,
	cfg config.NotificationsConfig,
	store UnlimitedNudgeStore,
	sender Sender,
	signer *TokenSigner,
	lookup TrialRecipientLookup,
	paused PausedFunc,
) (*UnlimitedNudgeRunner, error) {
	if store == nil || sender == nil || signer == nil || lookup == nil {
		return nil, errors.New("unlimited nudge runner: missing dependency")
	}
	if cfg.RateLimitPerSec <= 0 {
		return nil, errors.New("unlimited nudge runner: rate_limit_per_sec must be positive")
	}
	return &UnlimitedNudgeRunner{
		mail:   mail,
		cfg:    cfg,
		store:  store,
		sender: sender,
		signer: signer,
		lookup: lookup,
		paused: paused,
		now:    func() time.Time { return time.Now().UTC() },
		sleep:  sleepCtx,
	}, nil
}

// SetPrimaryLookup sets a primary-handle recipient lookup called right before
// sending (after claiming and rate-limit sleeping) so opt-outs or account
// suspensions that occurred during the batch stop the send.
func (r *UnlimitedNudgeRunner) SetPrimaryLookup(fn TrialRecipientLookup) {
	r.primaryLookup = fn
}

// PollInterval is the time between two polls.
func (r *UnlimitedNudgeRunner) PollInterval() time.Duration { return r.mail.poll }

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
	for {
		r.tick(ctx)
		if err := r.sleep(ctx, r.mail.poll); err != nil {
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
		slog.Error(r.mail.name+" stopped by provider until next UTC day",
			"error", err, "stopped_until", nextDay.Format(time.RFC3339),
			"sent", res.Sent, "failed", res.Failed)
		return
	}
	if err != nil && !errors.Is(err, context.Canceled) {
		slog.Warn(r.mail.name+" pass incomplete", "error", err)
	}
}

// RunOnce executes one paginated polling pass. Each email is claimed by
// account, template and the target's fixed day, so repeated passes send once.
func (r *UnlimitedNudgeRunner) RunOnce(ctx context.Context) (UnlimitedNudgeResult, error) {
	var res UnlimitedNudgeResult
	if r.paused != nil && r.paused() {
		return res, nil
	}
	interval := time.Second / time.Duration(r.cfg.RateLimitPerSec)
	attempted := false
	var afterID int64

	for pageNum := 0; pageNum < unlimitedNudgeMaxPages; pageNum++ {
		trials, err := r.mail.fetch(ctx, afterID)
		if err != nil {
			slog.Warn(r.mail.name+" fetch failed", "error", err)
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
			if trial.AccountID == "" || trial.DayUTC == "" || trial.Ref == "" {
				slog.Warn(r.mail.name+" skipped invalid row", "account_id", trial.AccountID, "id", trial.ID)
				res.SkippedIneligible++
				continue
			}
			dayUTC := trial.DayUTC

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
				slog.Warn(r.mail.name+" recipient lookup failed", "account_id", trial.AccountID, "error", err)
				continue
			}
			if !rec.Eligible || !auth.DeliverableEmail(rec.Email) {
				res.SkippedIneligible++
				continue
			}

			if r.cfg.DryRun {
				res.DryRun++
				slog.Info(r.mail.name+" dry run", "account_id", trial.AccountID, "day_utc", dayUTC)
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

				claimed, err := r.store.ClaimEmailNotification(ctx, trial.AccountID, r.mail.template, dayUTC, now)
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
						slog.Warn(r.mail.name+" primary eligibility re-check failed", "account_id", trial.AccountID, "error", err)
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
					slog.Warn(r.mail.name+" sign unsubscribe token failed", "account_id", trial.AccountID, "error", err)
					r.finish(ctx, trial.AccountID, dayUTC, storage.EmailStatusFailed, "")
					return nil
				}
				unsubURL := strings.TrimRight(r.cfg.PublicAPIBaseURL, "/") + UnsubscribePath + "?token=" + url.QueryEscape(tok)
				subject, htmlBody, textBody := trial.render(unsubURL)

				msgID, err := r.sender.Send(ctx, Message{
					To:             toEmail,
					Subject:        subject,
					HTML:           htmlBody,
					Text:           textBody,
					UnsubscribeURL: unsubURL,
					IdempotencyKey: fmt.Sprintf("%s:%s:%s", r.mail.name, trial.AccountID, trial.Ref),
				})
				if err != nil {
					res.Failed++
					slog.Warn(r.mail.name+" send failed", "account_id", trial.AccountID, "error", err)
					if r.mail.resend && (errors.Is(err, ErrTransientSend) || errors.Is(err, ErrProviderStop) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
						r.releaseClaim(ctx, trial.AccountID, dayUTC)
					} else {
						r.finish(ctx, trial.AccountID, dayUTC, storage.EmailStatusFailed, "")
					}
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
	n, err := r.store.CountEmailNotificationAttemptsCreatedOnDay(ctx, r.mail.template, todayUTC)
	if err != nil {
		return false, err
	}
	return n >= r.cfg.MaxSendsPerRun, nil
}

func (r *UnlimitedNudgeRunner) finish(ctx context.Context, accountID, dayUTC, status, msgID string) {
	finishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), unlimitedNudgeFinishTimeout)
	defer cancel()
	if err := r.store.FinishEmailNotification(finishCtx, accountID, r.mail.template, dayUTC, status, msgID, r.now().UTC()); err != nil {
		slog.Warn(r.mail.name+" finish log failed", "account_id", accountID, "status", status, "error", err)
	}
}

func (r *UnlimitedNudgeRunner) releaseClaim(ctx context.Context, accountID, dayUTC string) {
	releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), unlimitedNudgeFinishTimeout)
	defer cancel()
	if err := r.store.ReleaseEmailNotificationClaim(releaseCtx, accountID, r.mail.template, dayUTC); err != nil {
		slog.Warn(r.mail.name+" release claim failed", "account_id", accountID, "error", err)
	}
}
