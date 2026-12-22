package storage

import (
	"errors"
	"time"
)

// ErrAccountDeletionStarted reports an account whose deletion has begun.
var ErrAccountDeletionStarted = errors.New("account_deletion_started")

// AccountDeletionRequest starts a permanent account deletion.
type AccountDeletionRequest struct {
	AccountID string
	// Note is the operator's reference for the request, without personal data.
	Note         string
	RequestID    string
	AuditEventID string
	Now          time.Time
}

// AccountDeletionState is the progress of a deletion. ErasedAt is zero while
// personal data is left, and LastStep then names the step that did not finish.
type AccountDeletionState struct {
	RequestedAt time.Time
	ErasedAt    time.Time
	LastStep    string
}

// DeletionCandidate is an account an operator looked up for deletion.
type DeletionCandidate struct {
	Account  Account
	SignIns  []AccountIdentity
	Deletion *AccountDeletionState
}
