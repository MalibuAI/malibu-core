package storage

import "time"

// Waitlist confirmation-email statuses. pending waits for the mailer;
// sending is claimed by a mailer run (reclaimed if it goes stale); failed is
// retried a bounded number of times.
const (
	WaitlistEmailPending = "pending"
	WaitlistEmailSending = "sending"
	WaitlistEmailSent    = "sent"
	WaitlistEmailFailed  = "failed"
)

// WaitlistSignup is one address on a launch waitlist. ID is assigned in
// signup order, so ordering by it is the order people joined.
type WaitlistSignup struct {
	ID             int64
	Campaign       string
	Email          string
	Source         string
	CreatedAt      time.Time
	EmailStatus    string
	UnsubscribedAt time.Time
}

// WaitlistSignupRequest is one POST /v1/waitlist signup to store.
type WaitlistSignupRequest struct {
	Campaign  string
	Email     string
	Canonical string
	Source    string
	Now       time.Time
	// GlobalPerDay caps new rows across all campaigns in the 24 hours
	// before Now.
	GlobalPerDay int
}

// WaitlistEmailJob is a confirmation email claimed for sending.
type WaitlistEmailJob struct {
	ID       int64
	Campaign string
	Email    string
	Attempt  int
	// CreatedAt is the signup time. The email is built from it, not from the
	// send time, so a retry sends the same body under the same idempotency
	// key.
	CreatedAt time.Time
}

// WaitlistClaim selects confirmation emails to send.
type WaitlistClaim struct {
	Now time.Time
	// Limit is the most rows to claim.
	Limit int
	// StaleBefore reclaims rows left in sending (a run that died) whose
	// claim is older than this.
	StaleBefore time.Time
	// RetryBefore retries failed rows last tried before this.
	RetryBefore time.Time
	// MaxAttempts stops retrying a row after this many attempts.
	MaxAttempts int
	// MaxPerDay caps send attempts claimed since DayStart; checked in the
	// same transaction as the claim, so two gateway colors share it.
	MaxPerDay int
	DayStart  time.Time
}
