package storage

import "errors"

var (
	ErrNotFound            = errors.New("not found")
	ErrBadCursor           = errors.New("bad cursor")
	ErrQuotaExceeded       = errors.New("quota exceeded")
	ErrReservationExists   = errors.New("quota reservation exists")
	ErrReservationNotFound = errors.New("quota reservation not found")
	ErrReservationTerminal = errors.New("quota reservation is terminal")
	ErrRateLimit           = errors.New("rate limit exceeded")
	ErrOAuthStateCap       = errors.New("oauth state cap exceeded")
	// ErrRequestIDAlreadySettled: AcquireConcurrency refuses a request id
	// that already has a usage_events row for the account. Handlers answer
	// 409 duplicate_request_id.
	ErrRequestIDAlreadySettled = errors.New("request id already settled for this account")
	// ErrDeviceAuthCapacity: too many live device authorizations
	// (SPEC-006-R040); the start request is refused, nothing is stored.
	ErrDeviceAuthCapacity = errors.New("device authorization capacity exceeded")
	// ErrDeviceAuthSubnetCapacity: the start subnet already holds its share
	// of live device authorizations.
	ErrDeviceAuthSubnetCapacity = errors.New("device authorization subnet capacity exceeded")
	// ErrDeviceUserCodeTaken: the generated user code collides with a live
	// one; the caller retries with a fresh code.
	ErrDeviceUserCodeTaken = errors.New("device user code taken")
	// ErrDeviceKeyLimit: the approving account already holds the most active
	// API keys a device approval may add to.
	ErrDeviceKeyLimit = errors.New("device authorization key limit reached")
	// ErrUsageEventConflict is returned by EnsureUsageEvent when the
	// request_id PK already has a row whose identity fields
	// (account_id, demo_identity, token_source, outcome) DISAGREE
	// with the incoming event. Pre-existing #196 PK-collision attack
	// surface: this sentinel forces the caller to refund + log
	// instead of silently absorbing the duplicate.
	ErrUsageEventConflict = errors.New("usage event conflicts with existing row for request_id")
	// ErrExplorerAmbiguousRequestID is returned by ExplorerSessionDetail
	// when the request_id resolves to rows from multiple accounts and
	// the caller did not supply an account scope. Issue #196 made
	// (account_id, request_id) the usage_events PK, which allows
	// legitimate cross-account collisions; explorer callers must
	// disambiguate.
	ErrExplorerAmbiguousRequestID   = errors.New("explorer session request_id matches multiple accounts; supply account_id")
	ErrWalletChallengeConsumed      = errors.New("wallet session challenge consumed")
	ErrWalletChallengeExpired       = errors.New("wallet session challenge expired")
	ErrWalletChallengeMismatch      = errors.New("wallet session challenge proof mismatch")
	ErrWalletIdentityConflict       = errors.New("wallet identity is bound to another account")
	ErrWalletSessionCapExceeded     = errors.New("wallet session cap exceeded")
	ErrWalletSessionActiveCap       = errors.New("wallet session active cap exceeded")
	ErrWalletSessionInactive        = errors.New("wallet session inactive")
	ErrWalletSessionModelDenied     = errors.New("wallet session model not allowed")
	ErrWalletSessionPerRequestCap   = errors.New("wallet session per-request cap exceeded")
	ErrWalletSessionReplayDuplicate = errors.New("wallet session replay duplicate")
	ErrWalletSessionReplayMismatch  = errors.New("wallet session replay material mismatch")
	ErrWalletSessionReplayCapacity  = errors.New("wallet session replay capacity exhausted")
	ErrWalletSessionDispatchFence   = errors.New("wallet session dispatch fence rejected")
	ErrRelayBlindReplay             = errors.New("relay-blind replay")
	// ErrEmailAccountExists: SPEC-006-R031 instant signup never mints a key
	// for an email any account already carries.
	ErrEmailAccountExists = errors.New("an account already carries this email")
	// Support ticket & chat errors.
	ErrSupportOpenLimitReached    = errors.New("open support ticket limit reached")
	ErrSupportMessageLimitReached = errors.New("support ticket message limit reached")
	ErrSupportTicketClosed        = errors.New("support ticket is closed")
	ErrSupportHumanTakeover       = errors.New("support ticket is under human takeover")
	ErrSupportVisitorCapacity     = errors.New("anonymous support chat is at capacity")
	ErrSupportDraftNotPending     = errors.New("support draft is not pending")
	ErrSupportDraftLimitReached   = errors.New("support ticket pending draft limit reached")
	// Verified-email account linking, Apple Sign-In, and Email OTP errors.
	ErrAccountInactive      = errors.New("account is not active")
	ErrAccountLinkAmbiguous = errors.New("multiple accounts match this verified email")
	ErrAppleTokenReused     = errors.New("apple identity token already used")
	ErrEmailCodeInvalid     = errors.New("email verification code is invalid")
	ErrEmailCodeExpired     = errors.New("email verification code has expired")
	ErrEmailCodeLocked      = errors.New("email verification code locked after too many attempts")
)
