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
	Note string
	// WaivedEarnings is the unpaid referral amount the owner gave up, or "".
	WaivedEarnings string
	// WalletSeller marks an account that exists only as a wallet-derived
	// seller (SPEC-056), without an accounts row.
	WalletSeller bool
	RequestID    string
	AuditEventID string
	Now          time.Time
}

// AccountDeletionState is the progress of a deletion. ErasedAt is zero while
// personal data is left here, DoneAt while any step is left anywhere. LastStep
// names the step that did not finish.
type AccountDeletionState struct {
	RequestedAt          time.Time
	ErasedAt             time.Time
	DoneAt               time.Time
	LastStep             string
	Attempts             int
	WaivedReferrals      bool
	WaivedReferralAmount string
}

// DeletionCandidate is an account an operator looked up for deletion.
type DeletionCandidate struct {
	Account  Account
	SignIns  []AccountIdentity
	Deletion *AccountDeletionState
}
