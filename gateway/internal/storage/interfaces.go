package storage

import (
	"context"
	"time"
)

type AuthStore interface {
	CreateAccount(ctx context.Context, account Account) error
	AddAccountIdentity(ctx context.Context, identity AccountIdentity) error
	LookupAccountByIdentity(ctx context.Context, provider, providerUserID string) (Account, error)
	LookupAccount(ctx context.Context, accountID string) (Account, error)
	SetAccountPrivacyRequired(ctx context.Context, accountID string, required bool) error
	CreateAPIKey(ctx context.Context, key APIKey) error
	ValidateAPIKeyHash(ctx context.Context, keyHash []byte) (KeyValidation, error)
	ListAPIKeys(ctx context.Context, accountID string) ([]APIKeySummary, error)
	RevokeAPIKey(ctx context.Context, keyID, actor, requestID string) error
	RevokeAPIKeyForAccount(ctx context.Context, accountID, keyID, actor, requestID string) error
	RotateAPIKey(ctx context.Context, oldKeyID, accountID string, newKey APIKey, actor, requestID string) error
	StoreOAuthState(ctx context.Context, state OAuthState) error
	StoreOAuthStateWithCap(ctx context.Context, state OAuthState, maxPerIP int, now time.Time) error
	ConsumeOAuthState(ctx context.Context, stateHash []byte, sessionID string, now time.Time) (redirectURI, action, returnTo string, err error)
	StoreOAuthHandoff(ctx context.Context, handoff OAuthHandoff) error
	ConsumeOAuthHandoff(ctx context.Context, tokenHash []byte, key APIKey, now time.Time) (OAuthHandoff, error)
	PruneExpiredOAuthHandoffs(ctx context.Context, now time.Time) (int64, error)
	PruneExpiredOAuthState(ctx context.Context, now time.Time) (int64, error)
	ReservePublicIssuance(ctx context.Context, reservation PublicIssuanceReservation) error
	// ReserveSignupIssuance reserves one slot in every cap, all or nothing.
	ReserveSignupIssuance(ctx context.Context, windowStart, createdAt time.Time, caps []IssuanceCap) error
	RecordSignupEvent(ctx context.Context, event SignupEvent) error
	CountSignupEventsSince(ctx context.Context, clientIP string, since time.Time) (int, error)
	RecordDemoSessionEvent(ctx context.Context, event DemoSessionEvent) error
	CountDemoSessionEventsSince(ctx context.Context, clientIP string, since time.Time) (int, error)
}

type AccountStore interface {
	CreateAccount(ctx context.Context, account Account) error
	AddAccountIdentity(ctx context.Context, identity AccountIdentity) error
	LookupAccountByIdentity(ctx context.Context, provider, providerUserID string) (Account, error)
	LookupAccount(ctx context.Context, accountID string) (Account, error)
	HasVerifiedIdentity(ctx context.Context, accountID string) (bool, error)
	SetAccountPrivacyRequired(ctx context.Context, accountID string, required bool) error
	RecordSignupEvent(ctx context.Context, event SignupEvent) error
	CountSignupEventsSince(ctx context.Context, clientIP string, since time.Time) (int, error)
	ReservePublicIssuance(ctx context.Context, reservation PublicIssuanceReservation) error
}

// KeyValidator looks up an API key by its hash. The read-only database
// handle implements it, so key validation needs no writer connection.
type KeyValidator interface {
	ValidateAPIKeyHash(ctx context.Context, keyHash []byte) (KeyValidation, error)
}

type KeyStore interface {
	CreateAPIKey(ctx context.Context, key APIKey) error
	ValidateAPIKeyHash(ctx context.Context, keyHash []byte) (KeyValidation, error)
	ListAPIKeys(ctx context.Context, accountID string) ([]APIKeySummary, error)
	RevokeAPIKey(ctx context.Context, keyID, actor, requestID string) error
	RevokeAPIKeyForAccount(ctx context.Context, accountID, keyID, actor, requestID string) error
	RotateAPIKey(ctx context.Context, oldKeyID, accountID string, newKey APIKey, actor, requestID string) error
}

type OAuthStateStore interface {
	StoreOAuthState(ctx context.Context, state OAuthState) error
	StoreOAuthStateWithCap(ctx context.Context, state OAuthState, maxPerIP int, now time.Time) error
	ConsumeOAuthState(ctx context.Context, stateHash []byte, sessionID string, now time.Time) (redirectURI, action, returnTo string, err error)
	StoreOAuthHandoff(ctx context.Context, handoff OAuthHandoff) error
	ConsumeOAuthHandoff(ctx context.Context, tokenHash []byte, key APIKey, now time.Time) (OAuthHandoff, error)
	PruneExpiredOAuthHandoffs(ctx context.Context, now time.Time) (int64, error)
	PruneExpiredOAuthState(ctx context.Context, now time.Time) (int64, error)
}

type DemoSessionStore interface {
	RecordDemoSessionEvent(ctx context.Context, event DemoSessionEvent) error
	CountDemoSessionEventsSince(ctx context.Context, clientIP string, since time.Time) (int, error)
}

type UsageStore interface {
	ReserveQuota(ctx context.Context, req ReservationRequest) (QuotaDecision, error)
	SettleReservation(ctx context.Context, settlement ReservationSettlement) error
	SettleReservationForDrain(ctx context.Context, settlement ReservationSettlement, reconcileResult string) error
	SettleDemoReservation(ctx context.Context, settlement ReservationSettlement, demo DemoUsageEvent) error
	SettleDemoReservationForDrain(ctx context.Context, settlement ReservationSettlement, demo DemoUsageEvent, reconcileResult string) error
	RefundReservation(ctx context.Context, accountID, requestID string, refundedAt int64) error
	RefundReservationForDrain(ctx context.Context, reservation ActiveReservation, refundedAt time.Time, reconcileResult string) error
	RefundDemoReservation(ctx context.Context, accountID, requestID string, refundedAt time.Time) error
	RefundDemoReservationForDrain(ctx context.Context, reservation ActiveReservation, refundedAt time.Time, reconcileResult string) error
	ExpireReservation(ctx context.Context, accountID, requestID string, expiredAt time.Time) error
	MarkReservationStaleHeld(ctx context.Context, accountID, requestID string, staleAt time.Time) error
	MarkReservationSettlementHold(ctx context.Context, accountID, requestID string) error
	// RecordRelayBlindSettlementDispatch records, once, the SPEC-022 R-14
	// enforce coverage hint a relay-blind chat response carried for an
	// active reservation. Recovery treats it as a hint, never authority.
	RecordRelayBlindSettlementDispatch(ctx context.Context, accountID, requestID, mode, internalRequestID string) error
	ClampReservationExpiry(ctx context.Context, accountID, requestID string, expiresAt time.Time) error
	ListSettlementHeldReservations(ctx context.Context, limit int) ([]ActiveReservation, error)
	ListDueSettlementHeldReservations(ctx context.Context, limit int, now time.Time) ([]ActiveReservation, error)
	ListSettlementHeldReservationsForDrain(ctx context.Context, accountID string, createdBefore time.Time, limit int) ([]ActiveReservation, error)
	LookupSettlementHeldReservation(ctx context.Context, accountID, requestID string) (ActiveReservation, error)
	MarkSettlementReconcileAttempt(ctx context.Context, reservation ActiveReservation) error
	RecordSettlementReconcileResult(ctx context.Context, reservation ActiveReservation, result string, now time.Time) error
	RecordSettlementFinalityNotFound(ctx context.Context, reservation ActiveReservation, at time.Time) (time.Time, error)
	ClearSettlementFinalityNotFound(ctx context.Context, reservation ActiveReservation) error
	MarkSettlementHoldOperatorReview(ctx context.Context, reservation ActiveReservation, reason string, reviewedAt time.Time) error
	// ListStaleSettlementHoldCandidates and MarkStaleSettlementHold are the
	// SPEC-022 R-8.7 stale-hold age-out: list eligible operator-review holds,
	// then move one to stale_held by compare-and-swap after the caller has
	// re-checked it with the coordinator. The list resumes strictly after
	// the given cursor (zero value: from the start).
	ListStaleSettlementHoldCandidates(ctx context.Context, now time.Time, grace time.Duration, after StaleSettlementHoldCursor, limit int) ([]ActiveReservation, error)
	MarkStaleSettlementHold(ctx context.Context, reservation ActiveReservation, now time.Time, grace time.Duration) error
	SettlementHoldBacklogStats(ctx context.Context, now time.Time) (SettlementHoldBacklogStats, error)
	SaveSettlementFallbackCandidate(ctx context.Context, candidate SettlementFallbackCandidate) error
	LookupSettlementFallbackCandidate(ctx context.Context, reservation ActiveReservation) (SettlementFallbackCandidate, error)
	InsertUsageEvent(ctx context.Context, event UsageEvent) error
	// EnsureUsageEvent inserts a usage_events row idempotently. The
	// idempotency key is the composite (account_id, request_id), matching
	// the usage_events primary key. That is the SPEC-006 § 17.7 money-path
	// contract for the failure-mode fallback in chat_proxy.settleAfterCommit
	// (issue #187):
	//
	//   - Returns nil on a fresh insert.
	//   - Returns nil when an existing row at the same account_id and
	//     request_id matches the incoming event in EVERY billing-relevant
	//     field (demo_identity, window_date, prompt_tokens,
	//     completion_tokens, total_tokens, token_source, outcome, and the
	//     optional relay-blind privacy metadata/caps).
	//   - Returns ErrUsageEventConflict when an existing row at the same
	//     account_id and request_id DIFFERS from the incoming event in any
	//     of those fields.
	//   - Allows the same request_id under a different account_id to be
	//     stored independently; cross-account ambiguity is handled by
	//     lookup callers that accept request_id without account_id.
	//
	// The caller must treat ErrUsageEventConflict as a failure to
	// settle (i.e., the audit trail is unrecoverable for THIS event)
	// and proceed to refund + log loudly.
	EnsureUsageEvent(ctx context.Context, event UsageEvent) error
	// EnsureDemoUsageEvent is the demo-token sibling of
	// EnsureUsageEvent: idempotently inserts a demo_usage_events row
	// (INSERT OR IGNORE on request_id PK). Used by the SPEC-006
	// fallback path when SettleDemoReservation fails so the demo
	// audit trail required by SPEC-006 §4.5 / §14.3 still exists.
	// Returns nil on insert OR on a benign duplicate; the gateway's
	// fallback path bounds collision exposure via the earlier
	// EnsureUsageEvent call, which already runs the cross-account
	// payload-mismatch check.
	EnsureDemoUsageEvent(ctx context.Context, event DemoUsageEvent) error
	DailyUsage(ctx context.Context, accountID, windowDate string) (usedTokens, activeReservedTokens int64, err error)
	ReapExpiredReservations(ctx context.Context, now time.Time) (int64, error)
	// DeleteTerminalQuotaReservations drops quota_reservations rows in a
	// terminal status (expired / settled / refunded) whose settled_at is
	// strictly before `before`. M2-4 / PERF-1 Part B. Implementations
	// MUST leave concurrency_reservations alone: its retention is the
	// separate, trigger-guarded pruner of decision log Entry 77A.
	DeleteTerminalQuotaReservations(ctx context.Context, before time.Time) (int64, error)
	AcquireConcurrency(ctx context.Context, req ConcurrencyRequest) (ConcurrencyDecision, error)
	ReleaseConcurrency(ctx context.Context, accountID, requestID string, releasedAt time.Time) error
}

type DemandTelemetryStore interface {
	InsertDemandEvent(ctx context.Context, event DemandEvent) error
	PruneDemandEvents(ctx context.Context, before time.Time) (int64, error)
	DemandSummary(ctx context.Context, query DemandSummaryQuery) ([]DemandSummaryRow, error)
	DemandRouteSummary(ctx context.Context, query DemandSummaryQuery) ([]DemandRouteSummaryRow, error)
	DemandLatencyPercentiles(ctx context.Context, since, until time.Time) ([]DemandLatencyCell, error)
	DemandServedPathLatencyPercentiles(ctx context.Context, since, until time.Time) ([]DemandServedPathLatencyCell, error)
	BuyerDemandUsage(ctx context.Context, buyerHash string, since, recentSince time.Time, recentLimit int) ([]BuyerModelUsage, []BuyerRecentRequest, error)
	BuyerDemandTimeseries(ctx context.Context, buyerHash string, since, until time.Time, hourly bool) ([]BuyerUsageBucket, error)
}

type SwarmUsageStore interface {
	InsertSwarmUsageEvent(ctx context.Context, event SwarmUsageEvent) error
	GetSwarmUsageSummary(ctx context.Context, accountID, swarmID string) (SwarmUsageSummary, error)
	PruneSwarmUsageEvents(ctx context.Context, before time.Time) (int64, error)
}

type WalletSessionStore interface {
	StoreWalletSessionChallenge(ctx context.Context, challenge WalletSessionChallenge) error
	RegisterWalletSession(ctx context.Context, req WalletSessionRegistrationRequest) (WalletSession, error)
	LookupWalletSessionByBearerHash(ctx context.Context, bearerHash []byte) (WalletSession, error)
	ListWalletSessions(ctx context.Context, accountID string) ([]WalletSession, error)
	GetWalletSession(ctx context.Context, accountID, sessionID string) (WalletSession, error)
	WalletSessionUsage(ctx context.Context, accountID, sessionID string) (WalletSessionUsage, error)
	ListWalletSessionUsageDetails(ctx context.Context, accountID, sessionID string, limit int, cursor string, since, until time.Time) ([]WalletSessionUsageDetail, string, error)
	RevokeWalletSession(ctx context.Context, accountID, sessionID, actor, reason string, revokedAt time.Time) error
	AdmitWalletSessionInference(ctx context.Context, req WalletSessionAdmissionRequest) (WalletSessionAdmissionDecision, error)
	AdmitWalletSessionMetadata(ctx context.Context, req WalletSessionMetadataAdmissionRequest) error
	ArmWalletSessionDispatch(ctx context.Context, arm WalletSessionDispatchArm) error
	MarkWalletSessionDispatched(ctx context.Context, sessionID, requestID string, dispatchedAt time.Time) error
	HoldStaleWalletSessionDispatchArms(ctx context.Context, before, heldAt time.Time) (int64, error)
	RefundStaleWalletSessionClaims(ctx context.Context, before, refundedAt time.Time) (int64, error)
	FinalizeWalletSessionReservation(ctx context.Context, settlement WalletSessionReservationSettlement) error
	FinalizeWalletSessionReservationForDrain(ctx context.Context, settlement WalletSessionReservationSettlement, reconcileResult string) error
	SealWalletSessionUsageEvent(ctx context.Context, accountID, sessionID, requestID string, settledTokens int64, sealedAt time.Time) error
	RefundWalletSessionReservation(ctx context.Context, accountID, sessionID, requestID string, refundedAt time.Time) error
	RefundWalletSessionReservationForDrain(ctx context.Context, reservation ActiveReservation, refundedAt time.Time, reconcileResult string) error
	HoldWalletSessionReservation(ctx context.Context, accountID, sessionID, requestID string, heldAt time.Time) error
	QuarantineWalletSessionReservation(ctx context.Context, accountID, sessionID, requestID string, quarantinedAt time.Time) error
	MarkWalletSessionReservationStaleHeld(ctx context.Context, accountID, sessionID, requestID string, staleAt time.Time) error
}

type RelayBlindStore interface {
	RelayBlindReplaySeen(ctx context.Context, replay RelayBlindReplayMaterial) (bool, error)
	RecordRelayBlindReplay(ctx context.Context, replay RelayBlindReplayMaterial) error
}

type HealthStore interface {
	Ping(ctx context.Context) error
}

type FeedbackStore interface {
	InsertFeedbackEvent(ctx context.Context, event FeedbackEvent) error
	ListFeedbackEventsSince(ctx context.Context, since time.Time) ([]FeedbackSummaryEvent, error)
	ListFeedbackEventsSinceLimit(ctx context.Context, since time.Time, limit int) ([]FeedbackSummaryEvent, error)
}

type AuditStore interface {
	InsertAuditEvent(ctx context.Context, event AuditEvent) error
}

type CapacityStore interface {
	InsertCapacitySignalEvent(ctx context.Context, event CapacitySignalEvent) error
	LatestCapacitySignals(ctx context.Context) ([]CapacitySignalEvent, error)
	GetCapacityTier(ctx context.Context) (CapacityTier, error)
	SetCapacityTier(ctx context.Context, tier CapacityTier) error
	GetKillSwitch(ctx context.Context) (KillSwitchState, error)
	SetKillSwitch(ctx context.Context, state KillSwitchState) error
	CompareAndSwapKillSwitch(ctx context.Context, expectedVersion int64, state KillSwitchState) (bool, error)
}

type ExplorerStore interface {
	ExplorerListBuyers(ctx context.Context, q ExplorerBuyerQuery) (ExplorerBuyerList, error)
	ExplorerBuyerDetail(ctx context.Context, accountID string, q ExplorerDetailQuery) (ExplorerBuyerDetail, error)
	ExplorerListSessions(ctx context.Context, q ExplorerSessionQuery) (ExplorerSessionList, error)
	// ExplorerSessionDetail looks up the row trail for a request_id.
	// accountID may be empty for backward-compat callers; when empty
	// AND the request_id resolves to multiple accounts (allowed since
	// issue #196 made usage_events PK composite), the call returns
	// ErrExplorerAmbiguousRequestID and populates
	// ExplorerSessionDetail.MatchedAccountIDs so the caller can
	// disambiguate.
	ExplorerSessionDetail(ctx context.Context, accountID, requestID string) (ExplorerSessionDetail, error)
	ExplorerActivity(ctx context.Context, q ExplorerActivityQuery) (ExplorerActivityList, error)
	ExplorerHealth(ctx context.Context, since time.Time) (ExplorerHealth, error)
}

// DeviceAuthStore holds RFC 8628 device authorizations (SPEC-006-R040).
type DeviceAuthStore interface {
	// CreateDeviceAuthorization stores a pending authorization. It first
	// deletes expired rows, then refuses with ErrDeviceAuthSubnetCapacity
	// when d.StartSubnet already holds caps.MaxLivePerSubnet live rows, with
	// ErrDeviceAuthCapacity when caps.MaxLive are live in total, and with
	// ErrDeviceUserCodeTaken when the user code is in use.
	CreateDeviceAuthorization(ctx context.Context, d DeviceAuthorization, caps DeviceStartCaps, now time.Time) error
	// LookupDeviceAuthorization returns the live pending authorization for a
	// user code, or ErrNotFound.
	LookupDeviceAuthorization(ctx context.Context, userCode string, now time.Time) (DeviceAuthorization, error)
	// DecideDeviceAuthorization approves (binding accountID) or denies the
	// live pending authorization for a user code, once. ErrNotFound when
	// there is none, the account is not active or the approving key is not
	// an active key of that account. An approval is refused with
	// ErrDeviceKeyLimit when the account already holds limit.MaxActiveKeys
	// active keys.
	DecideDeviceAuthorization(ctx context.Context, userCode, accountID, approverKeyID string, approve bool, limit DeviceKeyLimit, now time.Time) (DeviceAuthorization, error)
	// PeekDeviceAuthorization reads the authorization for a device code hash
	// without changing it (status, account, approving key, expiry), or
	// ErrNotFound.
	PeekDeviceAuthorization(ctx context.Context, deviceCodeHash []byte) (DeviceAuthorization, error)
	// PollDeviceAuthorization applies one poll for a device code hash. When
	// the authorization is approved, its account is active, the approving
	// key is still active with no model allowlist or non-standard trust
	// tier, the account is under policy.MaxActiveKeys and policy.Withdraw is
	// false, key is inserted for that account, labelled with the client name,
	// and the authorization deleted, atomically. An approved authorization
	// polled with an empty key.KeyID (it was approved after the caller
	// peeked) answers authorization_pending and changes nothing. ErrNotFound
	// for an unknown or already-collected code (answered without taking the
	// write lock).
	PollDeviceAuthorization(ctx context.Context, deviceCodeHash []byte, key APIKey, policy DevicePollPolicy, now time.Time) (DevicePollResult, error)
	PruneExpiredDeviceAuthorizations(ctx context.Context, now time.Time) (int64, error)
}

// AppAttestStore holds SPEC-006-R046 App Attest guest chat state: attested
// devices, guest keys, links to signed-in account keys, and the free
// lane's daily counts.
type AppAttestStore interface {
	// ConsumeAppAttestChallenge marks a (stateless, caller-checked)
	// challenge used until its expiry; false when it was already used or
	// has expired.
	ConsumeAppAttestChallenge(ctx context.Context, hash []byte, expiresAt, now time.Time) (bool, error)
	LookupAppAttestDevice(ctx context.Context, keyID string) (AppAttestDevice, error)
	AppGuestDeviceForAccount(ctx context.Context, accountID string) (AppAttestDevice, error)
	AppLinkedDeviceForKey(ctx context.Context, keyID string) (AppAttestDevice, error)
	MintAppAttestGuest(ctx context.Context, m AppAttestMint) (AppAttestMintResult, error)
	LinkAppAttestDevice(ctx context.Context, l AppAttestLink) (string, error)
	ReserveAppFreeMessage(ctx context.Context, r AppFreeReserve) (AppFreeUsage, error)
	SettleAppFreeMessage(ctx context.Context, st AppFreeSettle) error
	AppFreeUsageFor(ctx context.Context, day, deviceKeyID string) (AppFreeUsage, error)
	BlockAppAttestDevice(ctx context.Context, keyID string, now time.Time) error
	AppFreeSummary(ctx context.Context, days int, now time.Time) ([]AppFreeDay, error)
	PruneAppAttest(ctx context.Context, now time.Time) error
}

// SupportDiagnosticsAccount holds the minimal account metadata included in
// single-account support diagnostics snapshots.
type SupportDiagnosticsAccount struct {
	Status     string
	QuotaClass string
	CreatedAt  time.Time
}

// SupportAccountDiagnosticsData holds an indexed single-account diagnostics
// snapshot for support tickets without scanning fleet-wide explorer lists.
type SupportAccountDiagnosticsData struct {
	Account              SupportDiagnosticsAccount
	TokensToday          int64
	Tokens24h            int64
	ActiveReservedTokens int64
	ActiveKeyCount       int
	APIKeys              []ExplorerAPIKey
	RecentRequests       []ExplorerUsageEvent
}

// SupportTicketStore persists unified support chat and ticket threads.
type SupportTicketStore interface {
	CreateSupportTicket(ctx context.Context, ticket SupportTicket, firstMsg SupportTicketMessage, maxOpenPerAccount int, visitor SupportVisitorLimits) error
	ListSupportTicketsByAccount(ctx context.Context, accountID, statusFilter string, limit int) ([]SupportTicketSummary, error)
	GetSupportTicketByAccount(ctx context.Context, ticketID, accountID string) (SupportTicket, []SupportTicketMessage, error)
	GetSupportTicketByVisitorHash(ctx context.Context, ticketID, visitorTokenHash string) (SupportTicket, []SupportTicketMessage, error)
	AppendSupportUserMessage(ctx context.Context, params SupportUserMessageParams) (SupportTicket, SupportTicketMessage, error)
	CloseSupportTicket(ctx context.Context, ticketID, accountID, visitorTokenHash string, now time.Time) (SupportTicket, bool, error)
	ClaimVisitorSupportTicket(ctx context.Context, ticketID, visitorTokenHash, accountID string, maxOpenPerAccount int, now time.Time) (SupportTicket, bool, error)
	AdminListSupportTickets(ctx context.Context, filter SupportTicketAdminFilter) ([]SupportTicketSummary, error)
	AdminGetSupportTicket(ctx context.Context, ticketID string) (SupportTicket, []SupportTicketMessage, error)
	AdminListSupportDrafts(ctx context.Context, ticketID string) ([]SupportTicketDraft, error)
	CountActiveVisitorSupportTickets(ctx context.Context, since time.Time) (int, error)
	AdminReplySupportTicket(ctx context.Context, params SupportAdminReplyParams) (SupportAdminReplyResult, error)
	AdminDecideSupportDraft(ctx context.Context, params SupportDraftDecisionParams) (SupportTicket, SupportTicketDraft, *SupportTicketMessage, error)
	PruneVisitorSupportTickets(ctx context.Context, idleBefore, humanIdleBefore time.Time, batch int) (int64, error)
	AdminPatchSupportTicket(ctx context.Context, params SupportAdminPatchParams) (SupportTicket, *SupportTicketMessage, error)
}
