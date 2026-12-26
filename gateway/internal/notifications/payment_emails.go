package notifications

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"log/slog"
	"time"

	"github.com/augstar/macprovider-gateway/internal/auth"
	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/storage"
)

const (
	paymentEmailsInitialDelay  = 30 * time.Second
	paymentEmailsFetchLimit    = 100
	paymentEmailsMaxPages      = 50
	paymentEmailsFinishTimeout = 5 * time.Second
	resendMaxIdempotencyKeyLen = 256
)

// PaymentEvent is one confirmed payment returned by the coordinator's
// /internal/billing/recent-payment-events endpoint (no PII).
type PaymentEvent struct {
	EventID       string `json:"event_id"`
	Kind          string `json:"kind"`
	AccountID     string `json:"account_id"`
	Rail          string `json:"rail"`
	AmountCredits int64  `json:"amount_credits"`
	Tier          string `json:"tier,omitempty"`
	EventType     string `json:"event_type,omitempty"`
	Reference     string `json:"reference"`
	OccurredAtUTC string `json:"occurred_at_utc"`
}

// PaymentEventFetcher loads a page of recent confirmed payments strictly past
// (afterTS, afterEventID) when non-empty.
type PaymentEventFetcher func(ctx context.Context, maxAgeMinutes, limit int, afterTS, afterEventID string) ([]PaymentEvent, error)

// PaymentRecipient is the resolved recipient email and eligibility for a
// transactional payment confirmation.
type PaymentRecipient struct {
	Email    string
	Eligible bool
}

// PaymentRecipientLookup checks account status (must be active) and verified
// deliverable email. Marketing opt-out (quota_refill_enabled = 0) does NOT
// block transactional payment confirmations.
type PaymentRecipientLookup func(ctx context.Context, accountID string) (PaymentRecipient, error)

// PaymentEmailStore records per-payment idempotent delivery state.
type PaymentEmailStore interface {
	ClaimPaymentEmail(ctx context.Context, eventID, template, accountID, dayUTC string, now time.Time) (bool, error)
	FinishPaymentEmail(ctx context.Context, eventID, template, status, providerMessageID string, now time.Time) error
	ReleasePaymentEmailClaim(ctx context.Context, eventID, template string) error
}

// PaymentEmailClaimReader performs a read-only check before lookup, sleep, or
// acquiring the writer lock.
type PaymentEmailClaimReader func(ctx context.Context, eventID, template string) (bool, error)

// PaymentEmailResult counts outcomes from one RunOnce pass.
type PaymentEmailResult struct {
	Events, Sent, Failed, AlreadyClaimed, SkippedIneligible, NoLongerEligible, DryRun int
}

// PaymentEmailRunner polls the coordinator for recent confirmed payments and
// sends transactional Malibu-branded receipt emails at most once per
// (event_id, template).
type PaymentEmailRunner struct {
	cfg           config.NotificationsConfig
	store         PaymentEmailStore
	claimReader   PaymentEmailClaimReader
	sender        Sender
	fetcher       PaymentEventFetcher
	lookup        PaymentRecipientLookup
	primaryLookup PaymentRecipientLookup
	paused        PausedFunc
	writeGuard    WriteGuardFunc
	now           func() time.Time
	sleep         func(ctx context.Context, d time.Duration) error

	stoppedUntil time.Time
}

// NewPaymentEmailRunner wires a PaymentEmailRunner. paused may be nil.
func NewPaymentEmailRunner(
	cfg config.NotificationsConfig,
	store PaymentEmailStore,
	sender Sender,
	fetcher PaymentEventFetcher,
	lookup PaymentRecipientLookup,
	paused PausedFunc,
) (*PaymentEmailRunner, error) {
	if store == nil || sender == nil || fetcher == nil || lookup == nil {
		return nil, errors.New("payment email runner: missing dependency")
	}
	if cfg.RateLimitPerSec <= 0 {
		return nil, errors.New("payment email runner: rate_limit_per_sec must be positive")
	}
	if cfg.PaymentEmailsPollMinutes < 0 {
		return nil, errors.New("payment email runner: poll_minutes must be non-negative")
	}
	if cfg.PaymentEmailsMaxAgeMinutes < 0 {
		return nil, errors.New("payment email runner: max_age_minutes must be non-negative")
	}
	return &PaymentEmailRunner{
		cfg:     cfg,
		store:   store,
		sender:  sender,
		fetcher: fetcher,
		lookup:  lookup,
		paused:  paused,
		now:     func() time.Time { return time.Now().UTC() },
		sleep:   sleepCtx,
	}, nil
}

// SetClaimReader installs an optional read-only claim check executed before
// recipient lookups, rate-limit sleeps, and writer-lock claims.
func (r *PaymentEmailRunner) SetClaimReader(fn PaymentEmailClaimReader) {
	r.claimReader = fn
}

// SetPrimaryLookup sets a primary-handle recipient lookup called right before
// sending (after claiming and rate-limit sleeping) so blocked accounts never
// receive a confirmation email.
func (r *PaymentEmailRunner) SetPrimaryLookup(fn PaymentRecipientLookup) {
	r.primaryLookup = fn
}

// SetWriteGuard installs an optional write guard checked around every
// DB-mutating notification operation so replication fencing can drain cleanly.
func (r *PaymentEmailRunner) SetWriteGuard(fn WriteGuardFunc) {
	r.writeGuard = fn
}

func (r *PaymentEmailRunner) enterWrite() (func(), bool) {
	if r.writeGuard == nil {
		return func() {}, true
	}
	return r.writeGuard()
}

// SetClock replaces the clock and sleeper (tests).
func (r *PaymentEmailRunner) SetClock(now func() time.Time, sleep func(ctx context.Context, d time.Duration) error) {
	if now != nil {
		r.now = now
	}
	if sleep != nil {
		r.sleep = sleep
	}
}

// paymentIdempotencyKey builds a bounded (<=256 char) Resend Idempotency-Key.
func paymentIdempotencyKey(eventID, template string) string {
	key := "payment:" + eventID + ":" + template
	if len(key) <= resendMaxIdempotencyKeyLen {
		return key
	}
	sum := sha256.Sum256([]byte(key))
	return "payment:sha256:" + hex.EncodeToString(sum[:])
}

// Run polls on the configured interval until ctx ends. On ErrProviderStop it
// logs at ERROR level and pauses until the next UTC day.
func (r *PaymentEmailRunner) Run(ctx context.Context) {
	if err := r.sleep(ctx, paymentEmailsInitialDelay); err != nil {
		return
	}
	poll := time.Duration(r.cfg.PaymentEmailsPollOrDefault()) * time.Minute
	for {
		r.tick(ctx)
		if err := r.sleep(ctx, poll); err != nil {
			return
		}
	}
}

func (r *PaymentEmailRunner) tick(ctx context.Context) {
	now := r.now().UTC()
	if !r.stoppedUntil.IsZero() && now.Before(r.stoppedUntil) {
		return
	}
	res, err := r.RunOnce(ctx)
	if errors.Is(err, ErrProviderStop) {
		stopNow := r.now().UTC()
		nextDay := time.Date(stopNow.Year(), stopNow.Month(), stopNow.Day()+1, 0, 0, 0, 0, time.UTC)
		r.stoppedUntil = nextDay
		slog.Error("payment confirmation emails stopped by provider until next UTC day",
			"error", err, "stopped_until", nextDay.Format(time.RFC3339),
			"sent", res.Sent, "failed", res.Failed)
		return
	}
	if err != nil && !errors.Is(err, context.Canceled) {
		slog.Warn("payment confirmation email pass incomplete", "error", err)
	}
}

// RunOnce executes one paginated polling pass against the coordinator.
func (r *PaymentEmailRunner) RunOnce(ctx context.Context) (PaymentEmailResult, error) {
	var res PaymentEmailResult
	if r.paused != nil && r.paused() {
		return res, nil
	}
	maxAge := r.cfg.PaymentEmailsMaxAgeOrDefault()
	interval := time.Second / time.Duration(r.cfg.RateLimitPerSec)
	attempted := false
	afterTS := ""
	afterEventID := ""

	for pageNum := 0; pageNum < paymentEmailsMaxPages; pageNum++ {
		events, err := r.fetcher(ctx, maxAge, paymentEmailsFetchLimit, afterTS, afterEventID)
		if err != nil {
			return res, err
		}
		if len(events) == 0 {
			return res, nil
		}
		res.Events += len(events)

		for _, ev := range events {
			if err := ctx.Err(); err != nil {
				return res, err
			}
			if r.paused != nil && r.paused() {
				return res, errors.New("service paused mid-run")
			}
			occurredAt, err := time.Parse(time.RFC3339Nano, ev.OccurredAtUTC)
			if err != nil || ev.EventID == "" || ev.AccountID == "" || ev.AmountCredits <= 0 {
				slog.Warn("payment confirmation skipped invalid event", "event_id", ev.EventID, "account_id", ev.AccountID, "error", err)
				res.SkippedIneligible++
				continue
			}
			template, subject, htmlBody, textBody, ok := RenderPaymentEmail(ev)
			if !ok {
				res.SkippedIneligible++
				continue
			}
			dayUTC := occurredAt.UTC().Format("2006-01-02")

			if r.claimReader != nil {
				exists, err := r.claimReader(ctx, ev.EventID, template)
				if err != nil {
					slog.Warn("payment confirmation claim pre-check failed", "event_id", ev.EventID, "template", template, "error", err)
				} else if exists {
					res.AlreadyClaimed++
					continue
				}
			}

			rec, err := r.lookup(ctx, ev.AccountID)
			if err != nil {
				slog.Warn("payment confirmation recipient lookup failed", "event_id", ev.EventID, "account_id", ev.AccountID, "error", err)
				continue
			}
			if !rec.Eligible || !auth.DeliverableEmail(rec.Email) {
				res.SkippedIneligible++
				continue
			}

			if r.cfg.DryRun {
				res.DryRun++
				slog.Info("payment confirmation dry run", "event_id", ev.EventID, "template", template, "account_id", ev.AccountID)
				continue
			}

			if attempted {
				if err := r.sleep(ctx, interval); err != nil {
					return res, err
				}
			}
			attempted = true

			now := r.now().UTC()
			stepErr := func() error {
				leave, admitted := r.enterWrite()
				if !admitted {
					return errors.New("service paused mid-run")
				}
				defer leave()

				claimed, err := r.store.ClaimPaymentEmail(ctx, ev.EventID, template, ev.AccountID, dayUTC, now)
				if err != nil {
					return err
				}
				if !claimed {
					res.AlreadyClaimed++
					return nil
				}

				toEmail := rec.Email
				if r.primaryLookup != nil {
					fresh, err := r.primaryLookup(ctx, ev.AccountID)
					if err != nil {
						slog.Warn("payment confirmation primary eligibility re-check failed", "event_id", ev.EventID, "account_id", ev.AccountID, "error", err)
						r.releaseClaim(ctx, ev.EventID, template)
						return err
					}
					if !fresh.Eligible || !auth.DeliverableEmail(fresh.Email) {
						r.finish(ctx, ev.EventID, template, storage.EmailStatusSkipped, "")
						res.NoLongerEligible++
						return nil
					}
					toEmail = fresh.Email
				}

				msgID, err := r.sender.Send(ctx, Message{
					To:             toEmail,
					Subject:        subject,
					HTML:           htmlBody,
					Text:           textBody,
					Transactional:  true,
					IdempotencyKey: paymentIdempotencyKey(ev.EventID, template),
				})
				if err != nil {
					res.Failed++
					slog.Warn("payment confirmation send failed", "event_id", ev.EventID, "template", template, "account_id", ev.AccountID, "error", err)
					if errors.Is(err, ErrProviderStop) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
						// Confirmed non-delivery or shutdown interruption: release so a later
						// poll retries safely with the deterministic Resend Idempotency-Key.
						r.releaseClaim(ctx, ev.EventID, template)
						return err
					}
					if errors.Is(err, ErrTransientSend) {
						// Retryable network/429/5xx failure: release so the next poll retries
						// with the same deterministic Resend Idempotency-Key.
						r.releaseClaim(ctx, ev.EventID, template)
						return nil
					}
					r.finish(ctx, ev.EventID, template, storage.EmailStatusFailed, "")
					return nil
				}
				res.Sent++
				r.finish(ctx, ev.EventID, template, storage.EmailStatusSent, msgID)
				return nil
			}()
			if stepErr != nil {
				return res, stepErr
			}
		}

		if len(events) < paymentEmailsFetchLimit {
			return res, nil
		}
		last := events[len(events)-1]
		if last.OccurredAtUTC == "" || last.EventID == "" || (last.OccurredAtUTC == afterTS && last.EventID == afterEventID) {
			return res, nil
		}
		afterTS = last.OccurredAtUTC
		afterEventID = last.EventID
	}
	return res, nil
}

func (r *PaymentEmailRunner) finish(ctx context.Context, eventID, template, status, msgID string) {
	finishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), paymentEmailsFinishTimeout)
	defer cancel()
	if err := r.store.FinishPaymentEmail(finishCtx, eventID, template, status, msgID, r.now().UTC()); err != nil {
		slog.Warn("payment confirmation finish log failed", "event_id", eventID, "template", template, "status", status, "error", err)
	}
}

func (r *PaymentEmailRunner) releaseClaim(ctx context.Context, eventID, template string) {
	releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), paymentEmailsFinishTimeout)
	defer cancel()
	if err := r.store.ReleasePaymentEmailClaim(releaseCtx, eventID, template); err != nil {
		slog.Warn("payment confirmation release claim failed", "event_id", eventID, "template", template, "error", err)
	}
}
