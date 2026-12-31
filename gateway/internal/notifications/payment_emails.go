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
	paymentEmailsInitialDelay        = 30 * time.Second
	paymentEmailsFetchLimit          = 100
	paymentEmailsMaxPages            = 50
	paymentEmailsMaxConsecutiveTrans = 3
	paymentEmailsFinishTimeout       = 5 * time.Second
	resendMaxIdempotencyKeyLen       = 256
)

// PaymentEvent is one non-PII payment returned by /internal/billing/recent-payment-events.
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

// paymentEmailRender returns the email for one event, or ok=false to skip it.
type paymentEmailRender func(ev PaymentEvent) (template, subject, htmlBody, textBody string, ok bool)

type PaymentEventFetcher func(ctx context.Context, maxAgeMinutes, limit int, afterTS, afterEventID string) ([]PaymentEvent, error)
type PaymentRecipient struct {
	Email    string
	Eligible bool
	// NoEmail means that the account is active, but no sign-in gave an email.
	NoEmail bool
}
type PaymentRecipientLookup func(ctx context.Context, accountID string) (PaymentRecipient, error)
type PaymentEmailClaimReader func(ctx context.Context, eventID, template string, now time.Time) (bool, error)

type PaymentEmailStore interface {
	ClaimPaymentEmail(ctx context.Context, eventID, template, accountID, dayUTC string, now time.Time) (bool, error)
	FinishPaymentEmail(ctx context.Context, eventID, template, status, providerMessageID string, now time.Time) error
	ReleasePaymentEmailClaim(ctx context.Context, eventID, template string) error
}

type PaymentEmailResult struct {
	Events, Sent, Failed, AlreadyClaimed, SkippedIneligible, NoLongerEligible, DryRun int
}

// PaymentEmailRunner polls the coordinator and sends transactional Malibu
// emails (receipts, non-renewal notices) at most once per (event_id, template).
type PaymentEmailRunner struct {
	name          string // log prefix
	poll          time.Duration
	maxPages      int
	render        paymentEmailRender
	confirm       func(ctx context.Context, ev PaymentEvent) (bool, error) // optional: still true right before the send?
	stoppedAt     func(ev PaymentEvent)                                    // optional: the event at which repeated failures ended a pass
	cfg           config.NotificationsConfig
	store         PaymentEmailStore
	claimReader   PaymentEmailClaimReader
	sender        Sender
	fetcher       PaymentEventFetcher
	lookup        PaymentRecipientLookup
	primaryLookup PaymentRecipientLookup
	givenEmail    func(PaymentEvent) string // nil: only addresses from a sign-in
	paused        PausedFunc
	writeGuard    WriteGuardFunc
	now           func() time.Time
	sleep         func(ctx context.Context, d time.Duration) error
	stoppedUntil  time.Time
}

func NewPaymentEmailRunner(cfg config.NotificationsConfig, store PaymentEmailStore, sender Sender, fetcher PaymentEventFetcher, lookup PaymentRecipientLookup, paused PausedFunc) (*PaymentEmailRunner, error) {
	if store == nil || sender == nil || fetcher == nil || lookup == nil {
		return nil, errors.New("payment email runner: missing dependency")
	}
	if cfg.RateLimitPerSec <= 0 || cfg.PaymentEmailsPollMinutes < 0 || cfg.PaymentEmailsMaxAgeMinutes < 0 {
		return nil, errors.New("payment email runner: invalid timing config")
	}
	return &PaymentEmailRunner{
		name: "payment confirmation", poll: time.Duration(cfg.PaymentEmailsPollOrDefault()) * time.Minute, maxPages: paymentEmailsMaxPages, render: RenderPaymentEmail,
		cfg: cfg, store: store, sender: sender, fetcher: fetcher, lookup: lookup, paused: paused, now: func() time.Time { return time.Now().UTC() }, sleep: sleepCtx,
	}, nil
}

func (r *PaymentEmailRunner) SetClaimReader(fn PaymentEmailClaimReader)  { r.claimReader = fn }
func (r *PaymentEmailRunner) SetPrimaryLookup(fn PaymentRecipientLookup) { r.primaryLookup = fn }
func (r *PaymentEmailRunner) SetWriteGuard(fn WriteGuardFunc)            { r.writeGuard = fn }
func (r *PaymentEmailRunner) SetClock(now func() time.Time, sleep func(ctx context.Context, d time.Duration) error) {
	if now != nil {
		r.now = now
	}
	if sleep != nil {
		r.sleep = sleep
	}
}

func paymentIdempotencyKey(eventID, template string) string {
	k := "payment:" + eventID + ":" + template
	if len(k) <= resendMaxIdempotencyKeyLen {
		return k
	}
	sum := sha256.Sum256([]byte(k))
	return "payment:sha256:" + hex.EncodeToString(sum[:])
}

func (r *PaymentEmailRunner) Run(ctx context.Context) {
	if err := r.sleep(ctx, paymentEmailsInitialDelay); err != nil {
		return
	}
	for {
		r.tick(ctx)
		if err := r.sleep(ctx, r.poll); err != nil {
			return
		}
	}
}

func (r *PaymentEmailRunner) tick(ctx context.Context) {
	if !r.stoppedUntil.IsZero() && r.now().UTC().Before(r.stoppedUntil) {
		return
	}
	res, err := r.RunOnce(ctx)
	if errors.Is(err, ErrProviderStop) {
		n := r.now().UTC()
		r.stoppedUntil = time.Date(n.Year(), n.Month(), n.Day()+1, 0, 0, 0, 0, time.UTC)
		slog.Error(r.name+" emails stopped by provider until next UTC day", "error", err, "stopped_until", r.stoppedUntil.Format(time.RFC3339), "sent", res.Sent, "failed", res.Failed)
		return
	}
	if err != nil && !errors.Is(err, context.Canceled) {
		slog.Warn(r.name+" email pass incomplete", "error", err)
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
	attempted, consecTrans, afterTS, afterID := false, 0, "", ""
	for range r.maxPages {
		events, err := r.fetcher(ctx, maxAge, paymentEmailsFetchLimit, afterTS, afterID)
		if err != nil || len(events) == 0 {
			return res, err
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
			if err != nil || ev.EventID == "" || ev.AccountID == "" {
				res.SkippedIneligible++
				continue
			}
			tmpl, subj, htmlBody, textBody, ok := r.render(ev)
			if !ok {
				res.SkippedIneligible++
				continue
			}
			if r.claimReader != nil {
				if exists, err := r.claimReader(ctx, ev.EventID, tmpl, r.now().UTC()); err == nil && exists {
					res.AlreadyClaimed++
					continue
				} else if err != nil {
					slog.Warn(r.name+" claim pre-check failed", "event_id", ev.EventID, "error", err)
				}
			}
			rec, err := r.lookup(ctx, ev.AccountID)
			if err != nil {
				slog.Warn(r.name+" recipient lookup failed", "event_id", ev.EventID, "account_id", ev.AccountID, "error", err)
				continue
			}
			rec = r.withGivenEmail(ev, rec)
			if !rec.Eligible || !auth.DeliverableEmail(rec.Email) {
				res.SkippedIneligible++
				continue
			}
			if r.cfg.DryRun {
				res.DryRun++
				slog.Info(r.name+" dry run", "event_id", ev.EventID, "template", tmpl, "account_id", ev.AccountID)
				continue
			}
			if attempted {
				if err := r.sleep(ctx, interval); err != nil {
					return res, err
				}
			}
			attempted = true
			if err := r.sendOne(ctx, ev, tmpl, subj, htmlBody, textBody, occurredAt.UTC().Format("2006-01-02"), rec.Email, &res, &consecTrans); err != nil {
				if errors.Is(err, ErrProviderStop) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil || (r.paused != nil && r.paused()) {
					return res, err
				}
				if consecTrans >= paymentEmailsMaxConsecutiveTrans {
					if r.stoppedAt != nil {
						r.stoppedAt(ev)
					}
					slog.Warn(r.name+" pass stopping after repeated transient failures", "count", consecTrans)
					return res, nil
				}
				slog.Warn(r.name+" skipped after per-event error", "event_id", ev.EventID, "template", tmpl, "error", err)
				continue
			}
		}
		if len(events) < paymentEmailsFetchLimit {
			return res, nil
		}
		last := events[len(events)-1]
		if last.OccurredAtUTC == "" || last.EventID == "" || (last.OccurredAtUTC == afterTS && last.EventID == afterID) {
			return res, nil
		}
		afterTS, afterID = last.OccurredAtUTC, last.EventID
	}
	return res, nil
}

// withGivenEmail uses the address that the account gave for these emails when no
// sign-in has one.
func (r *PaymentEmailRunner) withGivenEmail(ev PaymentEvent, rec PaymentRecipient) PaymentRecipient {
	if r.givenEmail == nil || !rec.NoEmail || rec.Eligible {
		return rec
	}
	email := r.givenEmail(ev)
	return PaymentRecipient{Email: email, Eligible: email != "", NoEmail: true}
}

func (r *PaymentEmailRunner) sendOne(ctx context.Context, ev PaymentEvent, tmpl, subj, htmlBody, textBody, dayUTC, toEmail string, res *PaymentEmailResult, consecTrans *int) error {
	if r.writeGuard != nil {
		leave, admitted := r.writeGuard()
		if !admitted {
			return errors.New("service paused mid-run")
		}
		defer leave()
	}
	claimed, err := r.store.ClaimPaymentEmail(ctx, ev.EventID, tmpl, ev.AccountID, dayUTC, r.now().UTC())
	if err != nil {
		return err
	}
	if !claimed {
		res.AlreadyClaimed++
		return nil
	}
	if r.primaryLookup != nil {
		fresh, err := r.primaryLookup(ctx, ev.AccountID)
		if err != nil {
			r.releaseClaim(ctx, ev.EventID, tmpl)
			return err
		}
		fresh = r.withGivenEmail(ev, fresh)
		if !fresh.Eligible || !auth.DeliverableEmail(fresh.Email) {
			r.finish(ctx, ev.EventID, tmpl, storage.EmailStatusSkipped, "")
			res.NoLongerEligible++
			return nil
		}
		toEmail = fresh.Email
	}
	if r.confirm != nil {
		if current, err := r.confirm(ctx, ev); err != nil || !current {
			r.releaseClaim(ctx, ev.EventID, tmpl)
			if err == nil {
				res.NoLongerEligible++
			}
			return err
		}
	}
	// ResendClient always sets the Idempotency-Key header (resend.go:115),
	// so releasing on confirmed non-delivery or ErrTransientSend deduplicates retries.
	msgID, err := r.sender.Send(ctx, Message{
		To: toEmail, Subject: subj, HTML: htmlBody, Text: textBody,
		Transactional: true, IdempotencyKey: paymentIdempotencyKey(ev.EventID, tmpl),
	})
	if err != nil {
		res.Failed++
		slog.Warn(r.name+" send failed", "event_id", ev.EventID, "template", tmpl, "account_id", ev.AccountID, "error", err)
		if errors.Is(err, ErrProviderStop) {
			r.releaseClaim(ctx, ev.EventID, tmpl)
			return err
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			// Resend may have accepted the send; leave status='claimed' rather
			// than releasing immediately so stale-reclaim handles it safely.
			return err
		}
		if errors.Is(err, ErrTransientSend) {
			r.releaseClaim(ctx, ev.EventID, tmpl)
			*consecTrans++
			if *consecTrans >= paymentEmailsMaxConsecutiveTrans {
				return err
			}
			return nil
		}
		r.finish(ctx, ev.EventID, tmpl, storage.EmailStatusFailed, "")
		return nil
	}
	*consecTrans = 0
	res.Sent++
	r.finish(ctx, ev.EventID, tmpl, storage.EmailStatusSent, msgID)
	return nil
}

func (r *PaymentEmailRunner) finish(ctx context.Context, eventID, template, status, msgID string) {
	fctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), paymentEmailsFinishTimeout)
	defer cancel()
	if err := r.store.FinishPaymentEmail(fctx, eventID, template, status, msgID, r.now().UTC()); err != nil {
		slog.Warn(r.name+" finish log failed", "event_id", eventID, "template", template, "status", status, "error", err)
	}
}

func (r *PaymentEmailRunner) releaseClaim(ctx context.Context, eventID, template string) {
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), paymentEmailsFinishTimeout)
	defer cancel()
	if err := r.store.ReleasePaymentEmailClaim(rctx, eventID, template); err != nil {
		slog.Warn(r.name+" release claim failed", "event_id", eventID, "template", template, "error", err)
	}
}

// PollInterval is the time between two polls.
func (r *PaymentEmailRunner) PollInterval() time.Duration { return r.poll }
