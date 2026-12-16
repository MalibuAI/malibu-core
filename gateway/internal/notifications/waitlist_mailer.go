package notifications

import (
	"context"
	"errors"
	"log/slog"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/augstar/macprovider-gateway/internal/storage"
)

// WaitlistStore is the storage the waitlist mailer needs.
type WaitlistStore interface {
	ClaimWaitlistEmails(ctx context.Context, c storage.WaitlistClaim) ([]storage.WaitlistEmailJob, error)
	ReleaseWaitlistEmail(ctx context.Context, id int64, now time.Time) error
	SetWaitlistEmailStatus(ctx context.Context, id int64, status, providerID string, now time.Time) error
}

const (
	waitlistMailerInterval = 5 * time.Second
	waitlistMailerBatch    = 10
	waitlistMaxAttempts    = 3
	waitlistStaleClaim     = 10 * time.Minute
	waitlistRetryAfter     = 15 * time.Minute
	waitlistSendTimeout    = 30 * time.Second
	waitlistSendSpacing    = 500 * time.Millisecond
)

// WaitlistMailer sends waitlist confirmation emails from the table, outside
// the signup request: a signup only stores a pending row. Sends survive a
// restart (a stale claim is retried with the same idempotency key), stay
// within MaxPerDay per UTC day, stop for the rest of the UTC day once the
// provider refuses further sends (bad key or exhausted quota, which the
// quota-refill email shares), and pause while Paused reports true.
type WaitlistMailer struct {
	Store            WaitlistStore
	Sender           Sender
	Signer           *TokenSigner
	PublicAPIBaseURL string
	MaxPerDay        int
	Paused           func() bool
	Now              func() time.Time
	// Spacing is the wait between sends; zero uses the default.
	Spacing time.Duration

	stoppedDay string
}

func (m *WaitlistMailer) now() time.Time {
	if m.Now != nil {
		return m.Now()
	}
	return time.Now()
}

// Run sends until ctx ends.
func (m *WaitlistMailer) Run(ctx context.Context) {
	t := time.NewTicker(waitlistMailerInterval)
	defer t.Stop()
	for {
		if _, err := m.RunOnce(ctx); err != nil && ctx.Err() == nil {
			slog.Warn("waitlist mailer run failed", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// RunOnce claims and sends one batch. It returns how many sends succeeded.
func (m *WaitlistMailer) RunOnce(ctx context.Context) (int, error) {
	if m.Paused != nil && m.Paused() {
		return 0, nil
	}
	now := m.now().UTC()
	day := now.Format("2006-01-02")
	if m.stoppedDay == day {
		return 0, nil
	}
	dayStart := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	jobs, err := m.Store.ClaimWaitlistEmails(ctx, storage.WaitlistClaim{
		Now: now, Limit: waitlistMailerBatch,
		StaleBefore: now.Add(-waitlistStaleClaim), RetryBefore: now.Add(-waitlistRetryAfter),
		MaxAttempts: waitlistMaxAttempts, MaxPerDay: m.MaxPerDay, DayStart: dayStart,
	})
	if err != nil {
		return 0, err
	}
	spacing := m.Spacing
	if spacing <= 0 {
		spacing = waitlistSendSpacing
	}
	sent := 0
	for i, job := range jobs {
		if i > 0 {
			select {
			case <-ctx.Done():
				m.release(jobs[i:])
				return sent, ctx.Err()
			case <-time.After(spacing):
			}
		}
		status, providerID, err := m.send(ctx, job)
		switch {
		case err != nil && (errors.Is(err, ErrProviderStop) || ctx.Err() != nil):
			// Not this row's fault: give its attempt back.
			slog.Warn("waitlist confirmation email not sent", "signup_id", job.ID, "error", err)
			if errors.Is(err, ErrProviderStop) {
				m.stoppedDay = day
			}
			m.release(jobs[i:])
			return sent, nil
		case err != nil:
			slog.Warn("waitlist confirmation email failed", "signup_id", job.ID, "attempt", job.Attempt, "error", err)
		default:
			sent++
		}
		if setErr := m.Store.SetWaitlistEmailStatus(context.Background(), job.ID, status, providerID, m.now()); setErr != nil {
			slog.Warn("waitlist email status update failed", "signup_id", job.ID, "error", setErr)
		}
	}
	return sent, nil
}

// release hands claimed but unsent rows back to pending, attempts restored.
func (m *WaitlistMailer) release(jobs []storage.WaitlistEmailJob) {
	for _, j := range jobs {
		if err := m.Store.ReleaseWaitlistEmail(context.Background(), j.ID, m.now()); err != nil {
			slog.Warn("waitlist email release failed", "signup_id", j.ID, "error", err)
		}
	}
}

func (m *WaitlistMailer) send(ctx context.Context, job storage.WaitlistEmailJob) (string, string, error) {
	idText := strconv.FormatInt(job.ID, 10)
	// Signed at the signup time so every attempt sends the same body.
	token, err := m.Signer.Sign(idText, job.CreatedAt)
	if err != nil {
		return storage.WaitlistEmailFailed, "", err
	}
	unsubscribeURL := strings.TrimRight(m.PublicAPIBaseURL, "/") + WaitlistUnsubscribePath + "?token=" + url.QueryEscape(token)
	subject, htmlBody, textBody := RenderWaitlistUnlimited(unsubscribeURL)
	sendCtx, cancel := context.WithTimeout(ctx, waitlistSendTimeout)
	defer cancel()
	providerID, err := m.Sender.Send(sendCtx, Message{
		To: job.Email, Subject: subject, HTML: htmlBody, Text: textBody,
		UnsubscribeURL: unsubscribeURL, IdempotencyKey: "waitlist-" + idText,
	})
	if err != nil {
		return storage.WaitlistEmailFailed, "", err
	}
	return storage.WaitlistEmailSent, providerID, nil
}
