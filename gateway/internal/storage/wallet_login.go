package storage

import (
	"context"
	"errors"
	"time"
)

var (
	// ErrAccountBlocked indicates an existing account is blocked and cannot sign in or receive keys.
	ErrAccountBlocked = errors.New("account blocked")
	// ErrWalletCapacityClosed indicates new wallet account signups are paused because capacity tier >= 1.
	ErrWalletCapacityClosed = errors.New("capacity signup closed")
)

// WalletAuthChallenge represents a short-lived, single-use wallet sign-in challenge.
type WalletAuthChallenge struct {
	NonceHash     []byte
	Chain         string
	WalletAddress string
	Domain        string
	Message       string
	ClientIP      string
	CreatedAt     time.Time
	ExpiresAt     time.Time
	ConsumedAt    *time.Time
}

// WalletAuthLoginRequest carries the inputs needed to atomically consume a verified wallet challenge,
// check new-account signup rate limits / capacity, create or reuse the buyer account, and issue an API key.
type WalletAuthLoginRequest struct {
	NonceHash     []byte
	Chain         string
	WalletAddress string
	AccountID     string
	ClientIP      string
	SignupLimit   int
	// SubnetKey/SubnetLimit and GlobalLimit are the wallet rail's per-subnet
	// and network-wide caps. When any of SignupLimit, SubnetLimit or
	// GlobalLimit is > 0, all three caps are enforced and a limit <= 0
	// refuses every new wallet account (fail closed); set all three.
	SubnetKey    string
	SubnetLimit  int
	GlobalLimit  int
	SignupWindow time.Duration
	APIKey       APIKey
	SignupEvent  SignupEvent
	Now          time.Time
}

// WalletAuthLoginResult describes the completed wallet sign-in account and key issuance outcome.
type WalletAuthLoginResult struct {
	Account Account
	APIKey  APIKey
	Created bool
}

// WalletAuthStore persists, prunes, and atomically consumes wallet sign-in challenges and account identities.
type WalletAuthStore interface {
	StoreWalletAuthChallengeWithCap(ctx context.Context, challenge WalletAuthChallenge, maxPerIP int, now time.Time) error
	LookupWalletAuthChallenge(ctx context.Context, nonceHash []byte) (WalletAuthChallenge, error)
	CompleteWalletAuthLogin(ctx context.Context, req WalletAuthLoginRequest) (WalletAuthLoginResult, error)
	PruneExpiredWalletAuthChallenges(ctx context.Context, now time.Time) (int64, error)
}
