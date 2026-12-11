package storage

import (
	"errors"
	"time"
)

// Video job statuses (SPEC-006-R033). queued and in_progress are open; the
// rest are terminal and never change again.
const (
	VideoStatusQueued     = "queued"
	VideoStatusInProgress = "in_progress"
	VideoStatusCompleted  = "completed"
	VideoStatusFailed     = "failed"
	VideoStatusCancelled  = "cancelled"
)

// VideoJob is one asynchronous video generation job: its metadata only.
// Video bytes are never stored by the gateway; they are streamed from the
// upstream on download.
type VideoJob struct {
	JobID     string
	AccountID string
	KeyID     string
	// RequestID is the gateway-minted media request id the hold was
	// admitted under; HoldID is the coordinator media hold.
	RequestID string
	HoldID    string
	Model     string
	Size      string
	Seconds   int64
	// UpstreamBase is the upstream base URL the job was created at; the job
	// is always polled and downloaded there, whatever the config says later.
	UpstreamBase string
	// UpstreamID is the provider's job id, empty until the create answered.
	UpstreamID string
	// UpstreamMisses counts consecutive polls that found no upstream job.
	UpstreamMisses int
	Status         string
	// CloseOutcome, once set, is the decided media close (succeeded, failed,
	// cancelled or timed_out) that has not been confirmed yet. It never
	// changes once set; the status turns terminal when the close confirms.
	CloseOutcome string
	Progress     int
	ErrorCode    string
	CreatedAt    time.Time
	DeadlineAt   time.Time
	CompletedAt  time.Time
	ExpiresAt    time.Time
	NextPollAt   time.Time
	LeaseOwner   string
	LeaseUntil   time.Time
	UpdatedAt    time.Time
	// Version is the optimistic concurrency token for UpdateVideoJob.
	Version int64
}

// ErrVideoUpstreamTaken reports an upstream job id already held by another
// video job.
var ErrVideoUpstreamTaken = errors.New("upstream video job already recorded")

// VideoJobStats summarizes jobs for metrics.
type VideoJobStats struct {
	Open         int
	PendingClose int
	// OldestPendingClose is the age of the oldest decided, unconfirmed
	// close; Overdue is how far the most overdue open job is past its
	// deadline. Both are zero when there is none.
	OldestPendingClose time.Duration
	Overdue            time.Duration
}

// VideoJobOpen reports a status that is not terminal.
func VideoJobOpen(status string) bool {
	return status == VideoStatusQueued || status == VideoStatusInProgress
}
