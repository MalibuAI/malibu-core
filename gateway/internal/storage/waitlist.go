package storage

import "time"

// Waitlist confirmation-email statuses. pending means the send has not
// finished (or the gateway stopped before it did).
const (
	WaitlistEmailPending = "pending"
	WaitlistEmailSent    = "sent"
	WaitlistEmailFailed  = "failed"
	WaitlistEmailSkipped = "skipped"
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
