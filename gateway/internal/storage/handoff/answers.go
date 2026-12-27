package handoff

import (
	"context"
	"time"

	"github.com/augstar/macprovider-gateway/internal/storage"
)

// Answers is every store call that a request for an answer can make after its
// admission, and that the recovery of its settlement journal makes. A call
// that is missing here fails on the former primary once the handoff began,
// because its local database refuses writes.
type Answers interface {
	AcquireConcurrency(ctx context.Context, req storage.ConcurrencyRequest) (storage.ConcurrencyDecision, error)
	AdmitWalletSessionInference(ctx context.Context, req storage.WalletSessionAdmissionRequest) (storage.WalletSessionAdmissionDecision, error)
	AdmitWalletSessionMetadata(ctx context.Context, req storage.WalletSessionMetadataAdmissionRequest) error
	AllowanceDayActive(ctx context.Context, accountID, day string) (bool, error)
	AppAttestOverride(ctx context.Context) (string, error)
	AppGuestDeviceForAccount(ctx context.Context, accountID string) (storage.AppAttestDevice, error)
	AppLinkedDeviceForKey(ctx context.Context, keyID string) (storage.AppAttestDevice, error)
	ArmWalletSessionDispatch(ctx context.Context, arm storage.WalletSessionDispatchArm) error
	BatchInsertDemandEvents(ctx context.Context, events []storage.DemandEvent) error
	ClampReservationExpiry(ctx context.Context, accountID, requestID string, expiresAt time.Time) error
	ClearSettlementFinalityNotFound(ctx context.Context, reservation storage.ActiveReservation) error
	CountOpenVideoJobs(ctx context.Context, accountID string) (int, int, error)
	CountRecentVideoJobs(ctx context.Context, accountID string, since time.Time) (int, int, error)
	DailyUsage(ctx context.Context, accountID, windowDate string) (int64, int64, error)
	DeleteUncommittedSpilloverClaim(ctx context.Context, accountID, requestID string, createdAt time.Time) error
	DowngradeWalletDefaultToPrepaid(ctx context.Context, accountID string, onlyIfDepositUnlocked bool, audit storage.AuditEvent) (bool, error)
	EnsureDemoUsageEvent(ctx context.Context, event storage.DemoUsageEvent) error
	EnsureUsageEvent(ctx context.Context, event storage.UsageEvent) error
	FinalizeWalletSessionReservation(ctx context.Context, settlement storage.WalletSessionReservationSettlement) error
	FinalizeWalletSessionReservationForDrain(ctx context.Context, settlement storage.WalletSessionReservationSettlement, reconcileResult string) error
	GetCapacityTier(ctx context.Context) (storage.CapacityTier, error)
	GetVideoJob(ctx context.Context, jobID string) (storage.VideoJob, error)
	GetVideoJobByRequest(ctx context.Context, requestID string) (storage.VideoJob, error)
	HasQuotaReservation(ctx context.Context, accountID, requestID string) (bool, error)
	HoldStaleWalletSessionDispatchArms(ctx context.Context, before, heldAt time.Time) (int64, error)
	HoldWalletSessionReservation(ctx context.Context, accountID, sessionID, requestID string, heldAt time.Time) error
	InsertAPIKeyAllowedModelsIfAbsent(ctx context.Context, keyID string, allowedModels []string, defaultTrustTier string, now time.Time) error
	InsertAuditEvent(ctx context.Context, event storage.AuditEvent) error
	InsertDemandEvent(ctx context.Context, event storage.DemandEvent) error
	InsertSwarmUsageEvent(ctx context.Context, event storage.SwarmUsageEvent) error
	InsertVideoJob(ctx context.Context, j storage.VideoJob, perAccount, total int) (bool, error)
	ListDueSettlementHeldReservations(ctx context.Context, limit int, now time.Time) ([]storage.ActiveReservation, error)
	ListVideoJobs(ctx context.Context, accountID, afterJobID string, limit int) ([]storage.VideoJob, error)
	LookupAccount(ctx context.Context, accountID string) (storage.Account, error)
	LookupSettlementFallbackCandidate(ctx context.Context, reservation storage.ActiveReservation) (storage.SettlementFallbackCandidate, error)
	LookupWalletSessionByBearerHash(ctx context.Context, bearerHash []byte) (storage.WalletSession, error)
	MarkReservationFundingSource(ctx context.Context, accountID, requestID, source string) error
	MarkReservationSettlementHold(ctx context.Context, accountID, requestID string) error
	MarkSettlementHoldOperatorReview(ctx context.Context, reservation storage.ActiveReservation, reason string, reviewedAt time.Time) error
	MarkSettlementReconcileAttempt(ctx context.Context, reservation storage.ActiveReservation) error
	MarkVideoContentDeleted(ctx context.Context, jobID string, at time.Time) error
	MarkWalletSessionDispatched(ctx context.Context, sessionID, requestID string, dispatchedAt time.Time) error
	NoteAllowanceDay(ctx context.Context, accountID, day string, active bool, now time.Time) error
	QuarantineWalletSessionReservation(ctx context.Context, accountID, sessionID, requestID string, quarantinedAt time.Time) error
	RecordRelayBlindReplay(ctx context.Context, replay storage.RelayBlindReplayMaterial) error
	RecordRelayBlindSettlementDispatch(ctx context.Context, accountID, requestID, mode, internalRequestID string) error
	RecordSettlementFinalityNotFound(ctx context.Context, reservation storage.ActiveReservation, at time.Time) (time.Time, error)
	RecordSettlementReconcileResult(ctx context.Context, reservation storage.ActiveReservation, result string, now time.Time) error
	RefundDemoReservation(ctx context.Context, accountID, requestID string, refundedAt time.Time) error
	RefundDemoReservationForDrain(ctx context.Context, reservation storage.ActiveReservation, refundedAt time.Time, reconcileResult string) error
	RefundReservation(ctx context.Context, accountID, requestID string, refundedAt int64) error
	RefundReservationForDrain(ctx context.Context, reservation storage.ActiveReservation, refundedAt time.Time, reconcileResult string) error
	RefundStaleWalletSessionClaims(ctx context.Context, before, refundedAt time.Time) (int64, error)
	RefundWalletSessionReservation(ctx context.Context, accountID, sessionID, requestID string, refundedAt time.Time) error
	RefundWalletSessionReservationForDrain(ctx context.Context, reservation storage.ActiveReservation, refundedAt time.Time, reconcileResult string) error
	RelayBlindReplaySeen(ctx context.Context, replay storage.RelayBlindReplayMaterial) (bool, error)
	ReleaseConcurrency(ctx context.Context, accountID, requestID string, releasedAt time.Time) error
	ReserveAppFreeMessage(ctx context.Context, r storage.AppFreeReserve) (storage.AppFreeUsage, error)
	ReserveQuota(ctx context.Context, req storage.ReservationRequest) (storage.QuotaDecision, error)
	RoutingGitHubIdentities(ctx context.Context, accountID string) ([]int64, error)
	SaveSettlementFallbackCandidate(ctx context.Context, candidate storage.SettlementFallbackCandidate) error
	SealWalletSessionUsageEvent(ctx context.Context, accountID, sessionID, requestID string, settledTokens int64, sealedAt time.Time) error
	SettleAppFreeMessage(ctx context.Context, st storage.AppFreeSettle) error
	SettleDemoReservation(ctx context.Context, settlement storage.ReservationSettlement, demo storage.DemoUsageEvent) error
	SettleDemoReservationForDrain(ctx context.Context, settlement storage.ReservationSettlement, demo storage.DemoUsageEvent, reconcileResult string) error
	SettleReservation(ctx context.Context, settlement storage.ReservationSettlement) error
	SettleReservationForDrain(ctx context.Context, settlement storage.ReservationSettlement, reconcileResult string) error
	UpdateVideoJob(ctx context.Context, j storage.VideoJob) (bool, error)
	UpgradeWalletPrepaidToDefault(ctx context.Context, accountID string, audit storage.AuditEvent) (bool, error)
	ValidateAPIKeyHash(ctx context.Context, keyHash []byte) (storage.KeyValidation, error)
}

func (s *Store) AcquireConcurrency(ctx context.Context, req storage.ConcurrencyRequest) (r0 storage.ConcurrencyDecision, err error) {
	err = s.h.do(ctx, "AcquireConcurrency", false, func(ctx context.Context) (err error) {
		r0, err = s.Store.AcquireConcurrency(ctx, req)
		return err
	}, []any{&r0}, req)
	return r0, err
}

func (s *Store) AdmitWalletSessionInference(ctx context.Context, req storage.WalletSessionAdmissionRequest) (r0 storage.WalletSessionAdmissionDecision, err error) {
	err = s.h.do(ctx, "AdmitWalletSessionInference", false, func(ctx context.Context) (err error) {
		r0, err = s.Store.AdmitWalletSessionInference(ctx, req)
		return err
	}, []any{&r0}, req)
	return r0, err
}

func (s *Store) AdmitWalletSessionMetadata(ctx context.Context, req storage.WalletSessionMetadataAdmissionRequest) error {
	return s.h.do(ctx, "AdmitWalletSessionMetadata", false, func(ctx context.Context) error {
		return s.Store.AdmitWalletSessionMetadata(ctx, req)
	}, nil, req)
}

func (s *Store) AllowanceDayActive(ctx context.Context, accountID, day string) (r0 bool, err error) {
	err = s.h.do(ctx, "AllowanceDayActive", true, func(ctx context.Context) (err error) {
		r0, err = s.Store.AllowanceDayActive(ctx, accountID, day)
		return err
	}, []any{&r0}, accountID, day)
	return r0, err
}

func (s *Store) AppAttestOverride(ctx context.Context) (r0 string, err error) {
	err = s.h.do(ctx, "AppAttestOverride", true, func(ctx context.Context) (err error) {
		r0, err = s.Store.AppAttestOverride(ctx)
		return err
	}, []any{&r0})
	return r0, err
}

func (s *Store) AppGuestDeviceForAccount(ctx context.Context, accountID string) (r0 storage.AppAttestDevice, err error) {
	err = s.h.do(ctx, "AppGuestDeviceForAccount", true, func(ctx context.Context) (err error) {
		r0, err = s.Store.AppGuestDeviceForAccount(ctx, accountID)
		return err
	}, []any{&r0}, accountID)
	return r0, err
}

func (s *Store) AppLinkedDeviceForKey(ctx context.Context, keyID string) (r0 storage.AppAttestDevice, err error) {
	err = s.h.do(ctx, "AppLinkedDeviceForKey", true, func(ctx context.Context) (err error) {
		r0, err = s.Store.AppLinkedDeviceForKey(ctx, keyID)
		return err
	}, []any{&r0}, keyID)
	return r0, err
}

func (s *Store) ArmWalletSessionDispatch(ctx context.Context, arm storage.WalletSessionDispatchArm) error {
	return s.h.do(ctx, "ArmWalletSessionDispatch", false, func(ctx context.Context) error {
		return s.Store.ArmWalletSessionDispatch(ctx, arm)
	}, nil, arm)
}

func (s *Store) BatchInsertDemandEvents(ctx context.Context, events []storage.DemandEvent) error {
	return s.h.do(ctx, "BatchInsertDemandEvents", false, func(ctx context.Context) error {
		return s.Store.BatchInsertDemandEvents(ctx, events)
	}, nil, events)
}

func (s *Store) ClampReservationExpiry(ctx context.Context, accountID, requestID string, expiresAt time.Time) error {
	return s.h.do(ctx, "ClampReservationExpiry", false, func(ctx context.Context) error {
		return s.Store.ClampReservationExpiry(ctx, accountID, requestID, expiresAt)
	}, nil, accountID, requestID, expiresAt)
}

func (s *Store) ClearSettlementFinalityNotFound(ctx context.Context, reservation storage.ActiveReservation) error {
	return s.h.do(ctx, "ClearSettlementFinalityNotFound", false, func(ctx context.Context) error {
		return s.Store.ClearSettlementFinalityNotFound(ctx, reservation)
	}, nil, reservation)
}

func (s *Store) CountOpenVideoJobs(ctx context.Context, accountID string) (r0, r1 int, err error) {
	err = s.h.do(ctx, "CountOpenVideoJobs", true, func(ctx context.Context) (err error) {
		r0, r1, err = s.Store.CountOpenVideoJobs(ctx, accountID)
		return err
	}, []any{&r0, &r1}, accountID)
	return r0, r1, err
}

func (s *Store) CountRecentVideoJobs(ctx context.Context, accountID string, since time.Time) (r0, r1 int, err error) {
	err = s.h.do(ctx, "CountRecentVideoJobs", true, func(ctx context.Context) (err error) {
		r0, r1, err = s.Store.CountRecentVideoJobs(ctx, accountID, since)
		return err
	}, []any{&r0, &r1}, accountID, since)
	return r0, r1, err
}

func (s *Store) DailyUsage(ctx context.Context, accountID, windowDate string) (r0, r1 int64, err error) {
	err = s.h.do(ctx, "DailyUsage", true, func(ctx context.Context) (err error) {
		r0, r1, err = s.Store.DailyUsage(ctx, accountID, windowDate)
		return err
	}, []any{&r0, &r1}, accountID, windowDate)
	return r0, r1, err
}

func (s *Store) DeleteUncommittedSpilloverClaim(ctx context.Context, accountID, requestID string, createdAt time.Time) error {
	return s.h.do(ctx, "DeleteUncommittedSpilloverClaim", false, func(ctx context.Context) error {
		return s.Store.DeleteUncommittedSpilloverClaim(ctx, accountID, requestID, createdAt)
	}, nil, accountID, requestID, createdAt)
}

func (s *Store) DowngradeWalletDefaultToPrepaid(ctx context.Context, accountID string, onlyIfDepositUnlocked bool, audit storage.AuditEvent) (r0 bool, err error) {
	err = s.h.do(ctx, "DowngradeWalletDefaultToPrepaid", false, func(ctx context.Context) (err error) {
		r0, err = s.Store.DowngradeWalletDefaultToPrepaid(ctx, accountID, onlyIfDepositUnlocked, audit)
		return err
	}, []any{&r0}, accountID, onlyIfDepositUnlocked, audit)
	return r0, err
}

func (s *Store) EnsureDemoUsageEvent(ctx context.Context, event storage.DemoUsageEvent) error {
	return s.h.do(ctx, "EnsureDemoUsageEvent", false, func(ctx context.Context) error {
		return s.Store.EnsureDemoUsageEvent(ctx, event)
	}, nil, event)
}

func (s *Store) EnsureUsageEvent(ctx context.Context, event storage.UsageEvent) error {
	return s.h.do(ctx, "EnsureUsageEvent", false, func(ctx context.Context) error {
		return s.Store.EnsureUsageEvent(ctx, event)
	}, nil, event)
}

func (s *Store) FinalizeWalletSessionReservation(ctx context.Context, settlement storage.WalletSessionReservationSettlement) error {
	return s.h.do(ctx, "FinalizeWalletSessionReservation", false, func(ctx context.Context) error {
		return s.Store.FinalizeWalletSessionReservation(ctx, settlement)
	}, nil, settlement)
}

func (s *Store) FinalizeWalletSessionReservationForDrain(ctx context.Context, settlement storage.WalletSessionReservationSettlement, reconcileResult string) error {
	return s.h.do(ctx, "FinalizeWalletSessionReservationForDrain", false, func(ctx context.Context) error {
		return s.Store.FinalizeWalletSessionReservationForDrain(ctx, settlement, reconcileResult)
	}, nil, settlement, reconcileResult)
}

func (s *Store) GetCapacityTier(ctx context.Context) (r0 storage.CapacityTier, err error) {
	err = s.h.do(ctx, "GetCapacityTier", true, func(ctx context.Context) (err error) {
		r0, err = s.Store.GetCapacityTier(ctx)
		return err
	}, []any{&r0})
	return r0, err
}

func (s *Store) GetVideoJob(ctx context.Context, jobID string) (r0 storage.VideoJob, err error) {
	err = s.h.do(ctx, "GetVideoJob", true, func(ctx context.Context) (err error) {
		r0, err = s.Store.GetVideoJob(ctx, jobID)
		return err
	}, []any{&r0}, jobID)
	return r0, err
}

func (s *Store) GetVideoJobByRequest(ctx context.Context, requestID string) (r0 storage.VideoJob, err error) {
	err = s.h.do(ctx, "GetVideoJobByRequest", true, func(ctx context.Context) (err error) {
		r0, err = s.Store.GetVideoJobByRequest(ctx, requestID)
		return err
	}, []any{&r0}, requestID)
	return r0, err
}

func (s *Store) HasQuotaReservation(ctx context.Context, accountID, requestID string) (r0 bool, err error) {
	err = s.h.do(ctx, "HasQuotaReservation", true, func(ctx context.Context) (err error) {
		r0, err = s.Store.HasQuotaReservation(ctx, accountID, requestID)
		return err
	}, []any{&r0}, accountID, requestID)
	return r0, err
}

func (s *Store) HoldStaleWalletSessionDispatchArms(ctx context.Context, before, heldAt time.Time) (r0 int64, err error) {
	err = s.h.do(ctx, "HoldStaleWalletSessionDispatchArms", false, func(ctx context.Context) (err error) {
		r0, err = s.Store.HoldStaleWalletSessionDispatchArms(ctx, before, heldAt)
		return err
	}, []any{&r0}, before, heldAt)
	return r0, err
}

func (s *Store) HoldWalletSessionReservation(ctx context.Context, accountID, sessionID, requestID string, heldAt time.Time) error {
	return s.h.do(ctx, "HoldWalletSessionReservation", false, func(ctx context.Context) error {
		return s.Store.HoldWalletSessionReservation(ctx, accountID, sessionID, requestID, heldAt)
	}, nil, accountID, sessionID, requestID, heldAt)
}

func (s *Store) InsertAPIKeyAllowedModelsIfAbsent(ctx context.Context, keyID string, allowedModels []string, defaultTrustTier string, now time.Time) error {
	return s.h.do(ctx, "InsertAPIKeyAllowedModelsIfAbsent", false, func(ctx context.Context) error {
		return s.Store.InsertAPIKeyAllowedModelsIfAbsent(ctx, keyID, allowedModels, defaultTrustTier, now)
	}, nil, keyID, allowedModels, defaultTrustTier, now)
}

func (s *Store) InsertAuditEvent(ctx context.Context, event storage.AuditEvent) error {
	return s.h.do(ctx, "InsertAuditEvent", false, func(ctx context.Context) error {
		return s.Store.InsertAuditEvent(ctx, event)
	}, nil, event)
}

func (s *Store) InsertDemandEvent(ctx context.Context, event storage.DemandEvent) error {
	return s.h.do(ctx, "InsertDemandEvent", false, func(ctx context.Context) error {
		return s.Store.InsertDemandEvent(ctx, event)
	}, nil, event)
}

func (s *Store) InsertSwarmUsageEvent(ctx context.Context, event storage.SwarmUsageEvent) error {
	return s.h.do(ctx, "InsertSwarmUsageEvent", false, func(ctx context.Context) error {
		return s.Store.InsertSwarmUsageEvent(ctx, event)
	}, nil, event)
}

func (s *Store) InsertVideoJob(ctx context.Context, j storage.VideoJob, perAccount, total int) (r0 bool, err error) {
	err = s.h.do(ctx, "InsertVideoJob", false, func(ctx context.Context) (err error) {
		r0, err = s.Store.InsertVideoJob(ctx, j, perAccount, total)
		return err
	}, []any{&r0}, j, perAccount, total)
	return r0, err
}

func (s *Store) ListDueSettlementHeldReservations(ctx context.Context, limit int, now time.Time) (r0 []storage.ActiveReservation, err error) {
	err = s.h.do(ctx, "ListDueSettlementHeldReservations", true, func(ctx context.Context) (err error) {
		r0, err = s.Store.ListDueSettlementHeldReservations(ctx, limit, now)
		return err
	}, []any{&r0}, limit, now)
	return r0, err
}

func (s *Store) ListVideoJobs(ctx context.Context, accountID, afterJobID string, limit int) (r0 []storage.VideoJob, err error) {
	err = s.h.do(ctx, "ListVideoJobs", true, func(ctx context.Context) (err error) {
		r0, err = s.Store.ListVideoJobs(ctx, accountID, afterJobID, limit)
		return err
	}, []any{&r0}, accountID, afterJobID, limit)
	return r0, err
}

func (s *Store) LookupAccount(ctx context.Context, accountID string) (r0 storage.Account, err error) {
	err = s.h.do(ctx, "LookupAccount", true, func(ctx context.Context) (err error) {
		r0, err = s.Store.LookupAccount(ctx, accountID)
		return err
	}, []any{&r0}, accountID)
	return r0, err
}

func (s *Store) LookupSettlementFallbackCandidate(ctx context.Context, reservation storage.ActiveReservation) (r0 storage.SettlementFallbackCandidate, err error) {
	err = s.h.do(ctx, "LookupSettlementFallbackCandidate", true, func(ctx context.Context) (err error) {
		r0, err = s.Store.LookupSettlementFallbackCandidate(ctx, reservation)
		return err
	}, []any{&r0}, reservation)
	return r0, err
}

func (s *Store) LookupWalletSessionByBearerHash(ctx context.Context, bearerHash []byte) (r0 storage.WalletSession, err error) {
	err = s.h.do(ctx, "LookupWalletSessionByBearerHash", true, func(ctx context.Context) (err error) {
		r0, err = s.Store.LookupWalletSessionByBearerHash(ctx, bearerHash)
		return err
	}, []any{&r0}, bearerHash)
	return r0, err
}

func (s *Store) MarkReservationFundingSource(ctx context.Context, accountID, requestID, source string) error {
	return s.h.do(ctx, "MarkReservationFundingSource", false, func(ctx context.Context) error {
		return s.Store.MarkReservationFundingSource(ctx, accountID, requestID, source)
	}, nil, accountID, requestID, source)
}

func (s *Store) MarkReservationSettlementHold(ctx context.Context, accountID, requestID string) error {
	return s.h.do(ctx, "MarkReservationSettlementHold", false, func(ctx context.Context) error {
		return s.Store.MarkReservationSettlementHold(ctx, accountID, requestID)
	}, nil, accountID, requestID)
}

func (s *Store) MarkSettlementHoldOperatorReview(ctx context.Context, reservation storage.ActiveReservation, reason string, reviewedAt time.Time) error {
	return s.h.do(ctx, "MarkSettlementHoldOperatorReview", false, func(ctx context.Context) error {
		return s.Store.MarkSettlementHoldOperatorReview(ctx, reservation, reason, reviewedAt)
	}, nil, reservation, reason, reviewedAt)
}

func (s *Store) MarkSettlementReconcileAttempt(ctx context.Context, reservation storage.ActiveReservation) error {
	return s.h.do(ctx, "MarkSettlementReconcileAttempt", false, func(ctx context.Context) error {
		return s.Store.MarkSettlementReconcileAttempt(ctx, reservation)
	}, nil, reservation)
}

func (s *Store) MarkVideoContentDeleted(ctx context.Context, jobID string, at time.Time) error {
	return s.h.do(ctx, "MarkVideoContentDeleted", false, func(ctx context.Context) error {
		return s.Store.MarkVideoContentDeleted(ctx, jobID, at)
	}, nil, jobID, at)
}

func (s *Store) MarkWalletSessionDispatched(ctx context.Context, sessionID, requestID string, dispatchedAt time.Time) error {
	return s.h.do(ctx, "MarkWalletSessionDispatched", false, func(ctx context.Context) error {
		return s.Store.MarkWalletSessionDispatched(ctx, sessionID, requestID, dispatchedAt)
	}, nil, sessionID, requestID, dispatchedAt)
}

func (s *Store) NoteAllowanceDay(ctx context.Context, accountID, day string, active bool, now time.Time) error {
	return s.h.do(ctx, "NoteAllowanceDay", false, func(ctx context.Context) error {
		return s.Store.NoteAllowanceDay(ctx, accountID, day, active, now)
	}, nil, accountID, day, active, now)
}

func (s *Store) QuarantineWalletSessionReservation(ctx context.Context, accountID, sessionID, requestID string, quarantinedAt time.Time) error {
	return s.h.do(ctx, "QuarantineWalletSessionReservation", false, func(ctx context.Context) error {
		return s.Store.QuarantineWalletSessionReservation(ctx, accountID, sessionID, requestID, quarantinedAt)
	}, nil, accountID, sessionID, requestID, quarantinedAt)
}

func (s *Store) RecordRelayBlindReplay(ctx context.Context, replay storage.RelayBlindReplayMaterial) error {
	return s.h.do(ctx, "RecordRelayBlindReplay", false, func(ctx context.Context) error {
		return s.Store.RecordRelayBlindReplay(ctx, replay)
	}, nil, replay)
}

func (s *Store) RecordRelayBlindSettlementDispatch(ctx context.Context, accountID, requestID, mode, internalRequestID string) error {
	return s.h.do(ctx, "RecordRelayBlindSettlementDispatch", false, func(ctx context.Context) error {
		return s.Store.RecordRelayBlindSettlementDispatch(ctx, accountID, requestID, mode, internalRequestID)
	}, nil, accountID, requestID, mode, internalRequestID)
}

func (s *Store) RecordSettlementFinalityNotFound(ctx context.Context, reservation storage.ActiveReservation, at time.Time) (r0 time.Time, err error) {
	err = s.h.do(ctx, "RecordSettlementFinalityNotFound", false, func(ctx context.Context) (err error) {
		r0, err = s.Store.RecordSettlementFinalityNotFound(ctx, reservation, at)
		return err
	}, []any{&r0}, reservation, at)
	return r0, err
}

func (s *Store) RecordSettlementReconcileResult(ctx context.Context, reservation storage.ActiveReservation, result string, now time.Time) error {
	return s.h.do(ctx, "RecordSettlementReconcileResult", false, func(ctx context.Context) error {
		return s.Store.RecordSettlementReconcileResult(ctx, reservation, result, now)
	}, nil, reservation, result, now)
}

func (s *Store) RefundDemoReservation(ctx context.Context, accountID, requestID string, refundedAt time.Time) error {
	return s.h.do(ctx, "RefundDemoReservation", false, func(ctx context.Context) error {
		return s.Store.RefundDemoReservation(ctx, accountID, requestID, refundedAt)
	}, nil, accountID, requestID, refundedAt)
}

func (s *Store) RefundDemoReservationForDrain(ctx context.Context, reservation storage.ActiveReservation, refundedAt time.Time, reconcileResult string) error {
	return s.h.do(ctx, "RefundDemoReservationForDrain", false, func(ctx context.Context) error {
		return s.Store.RefundDemoReservationForDrain(ctx, reservation, refundedAt, reconcileResult)
	}, nil, reservation, refundedAt, reconcileResult)
}

func (s *Store) RefundReservation(ctx context.Context, accountID, requestID string, refundedAt int64) error {
	return s.h.do(ctx, "RefundReservation", false, func(ctx context.Context) error {
		return s.Store.RefundReservation(ctx, accountID, requestID, refundedAt)
	}, nil, accountID, requestID, refundedAt)
}

func (s *Store) RefundReservationForDrain(ctx context.Context, reservation storage.ActiveReservation, refundedAt time.Time, reconcileResult string) error {
	return s.h.do(ctx, "RefundReservationForDrain", false, func(ctx context.Context) error {
		return s.Store.RefundReservationForDrain(ctx, reservation, refundedAt, reconcileResult)
	}, nil, reservation, refundedAt, reconcileResult)
}

func (s *Store) RefundStaleWalletSessionClaims(ctx context.Context, before, refundedAt time.Time) (r0 int64, err error) {
	err = s.h.do(ctx, "RefundStaleWalletSessionClaims", false, func(ctx context.Context) (err error) {
		r0, err = s.Store.RefundStaleWalletSessionClaims(ctx, before, refundedAt)
		return err
	}, []any{&r0}, before, refundedAt)
	return r0, err
}

func (s *Store) RefundWalletSessionReservation(ctx context.Context, accountID, sessionID, requestID string, refundedAt time.Time) error {
	return s.h.do(ctx, "RefundWalletSessionReservation", false, func(ctx context.Context) error {
		return s.Store.RefundWalletSessionReservation(ctx, accountID, sessionID, requestID, refundedAt)
	}, nil, accountID, sessionID, requestID, refundedAt)
}

func (s *Store) RefundWalletSessionReservationForDrain(ctx context.Context, reservation storage.ActiveReservation, refundedAt time.Time, reconcileResult string) error {
	return s.h.do(ctx, "RefundWalletSessionReservationForDrain", false, func(ctx context.Context) error {
		return s.Store.RefundWalletSessionReservationForDrain(ctx, reservation, refundedAt, reconcileResult)
	}, nil, reservation, refundedAt, reconcileResult)
}

func (s *Store) RelayBlindReplaySeen(ctx context.Context, replay storage.RelayBlindReplayMaterial) (r0 bool, err error) {
	err = s.h.do(ctx, "RelayBlindReplaySeen", false, func(ctx context.Context) (err error) {
		r0, err = s.Store.RelayBlindReplaySeen(ctx, replay)
		return err
	}, []any{&r0}, replay)
	return r0, err
}

func (s *Store) ReleaseConcurrency(ctx context.Context, accountID, requestID string, releasedAt time.Time) error {
	return s.h.do(ctx, "ReleaseConcurrency", false, func(ctx context.Context) error {
		return s.Store.ReleaseConcurrency(ctx, accountID, requestID, releasedAt)
	}, nil, accountID, requestID, releasedAt)
}

func (s *Store) ReserveAppFreeMessage(ctx context.Context, r storage.AppFreeReserve) (r0 storage.AppFreeUsage, err error) {
	err = s.h.do(ctx, "ReserveAppFreeMessage", false, func(ctx context.Context) (err error) {
		r0, err = s.Store.ReserveAppFreeMessage(ctx, r)
		return err
	}, []any{&r0}, r)
	return r0, err
}

func (s *Store) ReserveQuota(ctx context.Context, req storage.ReservationRequest) (r0 storage.QuotaDecision, err error) {
	err = s.h.do(ctx, "ReserveQuota", false, func(ctx context.Context) (err error) {
		r0, err = s.Store.ReserveQuota(ctx, req)
		return err
	}, []any{&r0}, req)
	return r0, err
}

func (s *Store) RoutingGitHubIdentities(ctx context.Context, accountID string) (r0 []int64, err error) {
	err = s.h.do(ctx, "RoutingGitHubIdentities", true, func(ctx context.Context) (err error) {
		r0, err = s.Store.RoutingGitHubIdentities(ctx, accountID)
		return err
	}, []any{&r0}, accountID)
	return r0, err
}

func (s *Store) SaveSettlementFallbackCandidate(ctx context.Context, candidate storage.SettlementFallbackCandidate) error {
	return s.h.do(ctx, "SaveSettlementFallbackCandidate", false, func(ctx context.Context) error {
		return s.Store.SaveSettlementFallbackCandidate(ctx, candidate)
	}, nil, candidate)
}

func (s *Store) SealWalletSessionUsageEvent(ctx context.Context, accountID, sessionID, requestID string, settledTokens int64, sealedAt time.Time) error {
	return s.h.do(ctx, "SealWalletSessionUsageEvent", false, func(ctx context.Context) error {
		return s.Store.SealWalletSessionUsageEvent(ctx, accountID, sessionID, requestID, settledTokens, sealedAt)
	}, nil, accountID, sessionID, requestID, settledTokens, sealedAt)
}

func (s *Store) SettleAppFreeMessage(ctx context.Context, st storage.AppFreeSettle) error {
	return s.h.do(ctx, "SettleAppFreeMessage", false, func(ctx context.Context) error {
		return s.Store.SettleAppFreeMessage(ctx, st)
	}, nil, st)
}

func (s *Store) SettleDemoReservation(ctx context.Context, settlement storage.ReservationSettlement, demo storage.DemoUsageEvent) error {
	return s.h.do(ctx, "SettleDemoReservation", false, func(ctx context.Context) error {
		return s.Store.SettleDemoReservation(ctx, settlement, demo)
	}, nil, settlement, demo)
}

func (s *Store) SettleDemoReservationForDrain(ctx context.Context, settlement storage.ReservationSettlement, demo storage.DemoUsageEvent, reconcileResult string) error {
	return s.h.do(ctx, "SettleDemoReservationForDrain", false, func(ctx context.Context) error {
		return s.Store.SettleDemoReservationForDrain(ctx, settlement, demo, reconcileResult)
	}, nil, settlement, demo, reconcileResult)
}

func (s *Store) SettleReservation(ctx context.Context, settlement storage.ReservationSettlement) error {
	return s.h.do(ctx, "SettleReservation", false, func(ctx context.Context) error {
		return s.Store.SettleReservation(ctx, settlement)
	}, nil, settlement)
}

func (s *Store) SettleReservationForDrain(ctx context.Context, settlement storage.ReservationSettlement, reconcileResult string) error {
	return s.h.do(ctx, "SettleReservationForDrain", false, func(ctx context.Context) error {
		return s.Store.SettleReservationForDrain(ctx, settlement, reconcileResult)
	}, nil, settlement, reconcileResult)
}

func (s *Store) UpdateVideoJob(ctx context.Context, j storage.VideoJob) (r0 bool, err error) {
	err = s.h.do(ctx, "UpdateVideoJob", false, func(ctx context.Context) (err error) {
		r0, err = s.Store.UpdateVideoJob(ctx, j)
		return err
	}, []any{&r0}, j)
	return r0, err
}

func (s *Store) UpgradeWalletPrepaidToDefault(ctx context.Context, accountID string, audit storage.AuditEvent) (r0 bool, err error) {
	err = s.h.do(ctx, "UpgradeWalletPrepaidToDefault", false, func(ctx context.Context) (err error) {
		r0, err = s.Store.UpgradeWalletPrepaidToDefault(ctx, accountID, audit)
		return err
	}, []any{&r0}, accountID, audit)
	return r0, err
}

func (s *Store) ValidateAPIKeyHash(ctx context.Context, keyHash []byte) (r0 storage.KeyValidation, err error) {
	err = s.h.do(ctx, "ValidateAPIKeyHash", true, func(ctx context.Context) (err error) {
		r0, err = s.Store.ValidateAPIKeyHash(ctx, keyHash)
		return err
	}, []any{&r0}, keyHash)
	return r0, err
}
