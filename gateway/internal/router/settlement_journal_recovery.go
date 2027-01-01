package router

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/augstar/macprovider-gateway/internal/settlement/journal"
	"github.com/augstar/macprovider-gateway/internal/storage"
)

// Settlement-journal recovery (issue #763 / seam finding P1-2).
//
// The journal's effect records are only worth writing if something re-drives
// them. This is that something. It mirrors the SPEC-022 reconciler
// (settlement_reconcile.go) in shape — a bounded, idempotent pass exposed as
// a method so cmd/gateway can run it once at startup and then on a ticker —
// but it is deliberately a SEPARATE loop with its own knobs. The SPEC-022
// reconciler only ever sees reservations that are still active with
// settlement_hold=1; the effects this pass recovers are precisely the ones
// that are invisible to it (already refunded, or with a reservation row that
// is gone).
//
// STARTUP IS NOT ENOUGH. The failure that motivated the journal (H7) is a
// LOGICAL double failure inside a running process, not a crash: nothing would
// ever restart the gateway to trigger a startup-only scan. Hence the periodic
// loop.

const (
	defaultSettlementJournalRecoveryLimit = 100
	maxSettlementJournalRecoveryLimit     = 500
	walletSessionClaimRecoveryMinAge      = 30 * time.Second
	// settlementJournalMaxConflictAttempts bounds how many passes an
	// ErrUsageEventConflict effect is retried before it is quarantined.
	// A conflict means the durable row disagrees with the journaled payload,
	// which no amount of retrying resolves; the counter exists so a
	// transient-looking conflict is not quarantined on its first sighting.
	settlementJournalMaxConflictAttempts = 10
	// settlementJournalPruneMargin keeps a sealed segment this long past
	// settlement.journal_retention_hours. A written ambiguous-admit cancel
	// is what blocks its request id from offline admit after a restart, and
	// must outlive the longest id-less dedupe window (3600 s) by the same
	// margin as the in-memory block (routedOfflineAmbiguousTTL).
	settlementJournalPruneMargin = max(routedOfflineAmbiguousTTL-time.Hour, 0)
)

// SettlementJournalRecoverySummary reports one recovery pass.
type SettlementJournalRecoverySummary struct {
	// Scanned counts effects the pass attempted to re-drive.
	Scanned int `json:"scanned"`
	// Recovered counts effects that reached a durable terminal in this pass
	// (settled + usage_event).
	Recovered   int `json:"recovered"`
	Settled     int `json:"settled"`
	UsageEvents int `json:"usage_events"`
	Quarantined int `json:"quarantined"`
	// Skipped counts effects held back by the grace window.
	Skipped int `json:"skipped"`
	// Retried counts conflicted effects left for a later pass.
	Retried int `json:"retried"`
	Errors  int `json:"errors"`
	Pruned  int `json:"pruned"`
	// DispatchHeld counts wallet-session dispatch arms whose buyer response
	// never reached a durable settlement effect before the grace window.
	DispatchHeld int64 `json:"dispatch_held"`
	// ClaimsRefunded counts wallet-session reservations that never armed
	// dispatch before their stale-claim recovery window elapsed.
	ClaimsRefunded int64 `json:"claims_refunded"`
	// Malformed and Unsealed describe the journal as scanned, before the
	// pass ran.
	Malformed int `json:"malformed"`
	Unsealed  int `json:"unsealed"`
	// OfflinePending is how many routed offline admit records are still
	// unsealed after the pass; OfflineSettled how many it sealed. The
	// recovery loop runs the next pass early while a backlog drains.
	OfflinePending int `json:"offline_pending"`
	OfflineSettled int `json:"offline_settled"`
	// Revalidate is how many sealed settle effects an adoption pass found to
	// re-check (RecoverAdoptedSettlementJournal), before the pass ran.
	Revalidate int `json:"revalidate,omitempty"`
}

// RecoverSettlementJournal re-drives unsealed settlement effects.
//
// It is idempotent by construction: every ladder rung is an idempotent store
// call keyed by (account_id, request_id), so running it twice — or racing it
// against the SPEC-022 reconciler — cannot bill twice. A second pass over an
// already-recovered journal recovers nothing.
// RecoverSettlementJournalStartup re-drives unsealed settlement effects before
// the gateway begins listening; routed dispatch effects bypass the in-flight
// grace window because no routed request can be live yet.
func (s *Server) RecoverSettlementJournalStartup(ctx context.Context, limit int) (SettlementJournalRecoverySummary, error) {
	return s.recoverSettlementJournal(ctx, limit, true)
}

func (s *Server) RecoverSettlementJournal(ctx context.Context, limit int) (SettlementJournalRecoverySummary, error) {
	return s.recoverSettlementJournal(ctx, limit, false)
}

// RecoverPeerSettlementJournal re-drives the unsealed effects of a DEAD peer
// gateway instance's journal (blue/green deploys: each instance journals into
// its own directory). It uses startup semantics — no in-flight grace — which
// is only sound because nothing can be live in that journal: the caller MUST
// hold the peer's exclusive instance lock for the whole call. Seals and
// quarantines are written to the peer journal, so a re-drive is never
// repeated. Process-wide wallet-session recovery is left to this process's
// own pass.
func (s *Server) RecoverPeerSettlementJournal(ctx context.Context, peer SettlementJournal, limit int) (SettlementJournalRecoverySummary, error) {
	if peer == nil {
		return SettlementJournalRecoverySummary{}, fmt.Errorf("peer settlement journal must be set")
	}
	return s.recoverSettlementJournalIn(ctx, peer, limit, true, true, false, nil)
}

// RecoverSettlementJournalFenced runs a settlement journal recovery pass while
// the primary replication fence is active and buyer/background writers have
// drained. It skips HTTP-request grace windows (keeping in-flight hold/job
// guards and ambiguous routed-admit grace) so pre-handoff effects settle
// immediately without waiting for RouterBackend.TimeoutSeconds+30s.
func (s *Server) RecoverSettlementJournalFenced(ctx context.Context, limit int) (SettlementJournalRecoverySummary, error) {
	if s.journal == nil {
		return SettlementJournalRecoverySummary{}, nil
	}
	return s.recoverSettlementJournalIn(ctx, s.journal, limit, false, false, true, nil)
}

func (s *Server) recoverSettlementJournal(ctx context.Context, limit int, startup bool) (SettlementJournalRecoverySummary, error) {
	return s.recoverSettlementJournalIn(ctx, s.journal, limit, startup, false, false, nil)
}

// recoverSettlementJournalIn runs one pass over j. adopt is set only for an
// adoption pass (settlement_journal_adopt.go): peer semantics, with the grace
// windows kept and sealed settle effects re-checked.
func (s *Server) recoverSettlementJournalIn(ctx context.Context, j SettlementJournal, limit int, startup, peer, fenced bool, adopt *journal.ScanOptions) (SettlementJournalRecoverySummary, error) {
	if !peer {
		s.journalRecoveryMu.Lock()
		defer s.journalRecoveryMu.Unlock()
	}
	if limit <= 0 {
		limit = defaultSettlementJournalRecoveryLimit
	}
	if limit > maxSettlementJournalRecoveryLimit {
		limit = maxSettlementJournalRecoveryLimit
	}
	scanGen := s.offlineAdmit.generation()
	// Taken before the scan: see redriveRoutedOfflineAdmits.
	inFlight := s.routedHoldsInFlightSnapshot()
	// A job that ends during the scan writes its close record after its
	// part was read; without this its admit record would refund a charge.
	mediaInFlight := s.mediaJobsInFlightSnapshot()
	// Only this process's own periodic passes are timed: a peer's journal is
	// part of the peer sweep, the startup pass runs before serving, and a
	// fenced pass belongs to a handoff.
	timed := func(step backgroundStep, start time.Time) {
		if !peer && !startup && !fenced {
			s.backgroundSteps.since(step, start)
		}
	}
	start := time.Now()
	if adopt != nil {
		// A pass re-drives at most limit of them: decode no more.
		adopt.RevalidateLimit = limit
	}
	scan, err := scanForRecovery(j, adopt)
	timed(stepJournalScan, start)
	if err != nil {
		return SettlementJournalRecoverySummary{}, err
	}
	summary := SettlementJournalRecoverySummary{
		Malformed:  scan.Malformed,
		Unsealed:   len(scan.Unsealed),
		Revalidate: scan.RevalidateTotal,
	}
	j.SetPending(int64(len(scan.Unsealed)), int64(scan.Quarantined))

	now := s.now().UTC()
	grace := time.Duration(s.cfg.Settlement.JournalRecoveryGraceSeconds) * time.Second
	// An adoption pass runs every second while effects remain; one effect
	// is still re-driven at most once per recovery interval, so the
	// attempt-counted quarantine budgets keep their time span and the
	// coordinator is not asked once a second.
	adoptPaceInterval := time.Duration(max(s.cfg.Settlement.JournalRecoveryIntervalSeconds, 1)) * time.Second
	if adopt != nil {
		s.adoptPace.begin(j, now, 2*adoptPaceInterval)
	}
	routedGrace := grace
	if rbTimeout := time.Duration(s.cfg.RouterBackend.TimeoutSeconds+30) * time.Second; rbTimeout > routedGrace {
		routedGrace = rbTimeout
	}
	// Routed offline admit: count the exposure of every unsealed offline
	// hold (also after a restart and for an adopted peer journal), and let
	// the offline record drive its hold's close and dispatch records.
	offlineByHold, offlinePaired := routedOfflinePaired(scan.Unsealed)
	s.offlineAdmit.reconcileSource(routedOfflineJournalSource(j, peer), scanGen, s.now(), offlineByHold, scan.RoutedOfflineAdmitKeys)
	if !peer {
		s.offlineAdmit.markRebuilt()
	}
	hasCloseByHold := make(map[string]bool)
	hasMediaClose := make(map[journal.Key]bool)
	for _, rec := range scan.Unsealed {
		if rec.Effect == journal.EffectRoutedClose && rec.RoutedHoldID != "" {
			hasCloseByHold[rec.RoutedHoldID] = true
		}
		if rec.Effect == journal.EffectMediaClose {
			hasMediaClose[journal.Key{AccountID: rec.AccountID, RequestID: rec.RequestID, Effect: journal.EffectMediaAdmit}] = true
		}
	}
	for _, rec := range scan.Unsealed {
		if summary.Scanned >= limit {
			break
		}
		if ctx.Err() != nil {
			break
		}
		if rec.Effect == journal.EffectRoutedClose || rec.Effect == journal.EffectRoutedDispatch {
			if o, ok := offlineByHold[rec.RoutedHoldID]; ok && o.AccountID == rec.AccountID && o.RequestID == rec.RequestID {
				// Sent only after the hold's late admit was accepted.
				continue
			}
		}
		if rec.Effect == journal.EffectRoutedOfflineAdmit {
			// Replayed after every other effect, on their own budget below,
			// so records waiting for the coordinator's late admit never
			// starve ordinary recovery.
			continue
		}
		// GRACE WINDOW: an effect written moments ago is probably still in
		// flight on its request goroutine — the arm happens BEFORE the
		// settle. Re-driving it there would race the live settle for the
		// same reservation. Waiting costs nothing: the effect is durable.
		if rec.Effect == journal.EffectRoutedDispatch {
			if rec.RoutedHoldID != "" && hasCloseByHold[rec.RoutedHoldID] {
				continue
			}
			if !startup {
				dispatchGrace := routedGrace
				if adopt != nil {
					dispatchGrace = s.adoptedDispatchGrace(routedGrace)
				}
				if s.isRoutedHoldInFlight(rec.RoutedHoldID) || (!fenced && dispatchGrace > 0 && now.Sub(rec.WrittenAt()) < dispatchGrace) {
					summary.Skipped++
					continue
				}
			}
		} else if rec.Effect == journal.EffectRoutedClose {
			if !startup && s.isRoutedHoldInFlight(rec.RoutedHoldID) {
				summary.Skipped++
				continue
			}
			if rec.RoutedSettleReason == journal.RoutedSettleReasonAdmitRetryAmbiguous {
				ambigGrace := max(grace, routedBillingTimeout+10*time.Second)
				if now.Sub(rec.WrittenAt()) < ambigGrace {
					summary.Skipped++
					continue
				}
			}
		} else if rec.Effect == journal.EffectMediaAdmit || rec.Effect == journal.EffectMediaClose {
			// The job's close record drives it and seals both.
			if hasMediaClose[rec.Key()] {
				continue
			}
			// A job still running in this process is never re-driven. A dead
			// peer's journal (its lock held by the caller) and a fresh start
			// have no live job to race.
			_, wasInFlight := mediaInFlight[rec.RequestID]
			if !startup && !peer && (wasInFlight || s.isMediaJobInFlight(rec.RequestID)) {
				summary.Skipped++
				continue
			}
			if adopt != nil && rec.Effect == journal.EffectMediaAdmit && rec.MediaKind == "video" {
				// Its job row in this copy: the poller here owns the job, so
				// the admit alone is resolved at once.
				found, err := s.videoJobRecorded(ctx, rec.RequestID)
				if err != nil {
					// Never refund on a failed read: retry next pass.
					slog.Warn("gateway adopted video admit: job row lookup failed", "request_id", rec.RequestID, "error", err)
					summary.Scanned++
					s.tallyRecovery(j, &summary, rec, "", errMediaJournalTransient)
					continue
				}
				if found {
					s.sealSettlementEffectIn(j, rec.Key(), journal.SealSettled)
					summary.Scanned++
					s.tallyRecovery(j, &summary, rec, journal.RecoveredSettled, nil)
					continue
				}
			}
			if adopt != nil && rec.Effect == journal.EffectMediaAdmit && now.Sub(rec.WrittenAt()) < adoptedMediaGrace(rec) {
				// The job may still run on the gateway that wrote it.
				summary.Skipped++
				continue
			}
		} else if !peer && !fenced && grace > 0 && now.Sub(rec.WrittenAt()) < grace {
			// A dead peer's journal has no live request goroutine to race
			// (its owner's lock is held by the caller), so peer passes
			// re-drive young effects too.
			summary.Skipped++
			continue
		}
		if adopt != nil && !s.adoptPace.due(rec.Key(), now, adoptPaceInterval) {
			summary.Skipped++
			continue
		}
		summary.Scanned++
		result, err := s.redriveSettlementEffect(ctx, j, rec)
		s.tallyRecovery(j, &summary, rec, result, err)
	}
	if adopt != nil {
		s.revalidateAdopted(ctx, j, scan.Revalidate, limit, now, adoptPaceInterval, &summary)
	}
	offlineGrace := routedGrace
	if fenced {
		offlineGrace = 0
	}
	offline := scan.Unsealed
	if adopt != nil {
		// An offline admit without its close may still be running on the
		// former primary: it waits like a dispatch-only hold.
		offline = make([]journal.Record, 0, len(scan.Unsealed))
		for _, rec := range scan.Unsealed {
			if rec.Effect == journal.EffectRoutedOfflineAdmit {
				// Grace first: pacing is recorded only for an admit about
				// to be replayed.
				if p := offlinePaired[rec.RoutedHoldID]; (len(p) == 0 || p[0].Effect != journal.EffectRoutedClose) && now.Sub(rec.WrittenAt()) < s.adoptedDispatchGrace(routedGrace) {
					summary.Skipped++
					continue
				}
				if !s.adoptPace.due(rec.Key(), now, adoptPaceInterval) {
					summary.Skipped++
					continue
				}
			}
			offline = append(offline, rec)
		}
	}
	s.redriveRoutedOfflineAdmits(ctx, j, offline, offlinePaired, inFlight, startup, peer, now, offlineGrace, &summary)
	if peer {
		// Wallet-session recovery is process-wide (database rows, not journal
		// records) and already runs on this process's own pass. An adopted
		// journal is not pruned: it is renamed whole once it is settled, and
		// a prune would carry seals into an adopter segment.
		if retention := time.Duration(s.cfg.Settlement.JournalRetentionHours) * time.Hour; retention > 0 && adopt == nil {
			pruned, err := j.Prune(now.Add(-retention - settlementJournalPruneMargin))
			if err != nil {
				slog.Warn("gateway peer settlement journal prune failed", "error", err)
			}
			summary.Pruned = pruned
		}
		return summary, nil
	}
	start = time.Now()
	held, err := s.store.HoldStaleWalletSessionDispatchArms(ctx, now.Add(-grace), now)
	timed(stepStaleDispatchArms, start)
	if err != nil {
		summary.Errors++
		slog.Error("gateway wallet-session stale dispatch-arm recovery failed", "error", err)
		s.recordWalletSessionAudit(ctx, "", "", "wallet_session_settlement_reconcile_failed", "gateway", map[string]any{
			"phase": "dispatch_arm_recovery",
			"error": safeAuditError(err),
		})
	} else {
		summary.DispatchHeld = held
	}
	claimGrace := grace
	if claimGrace < walletSessionClaimRecoveryMinAge {
		claimGrace = walletSessionClaimRecoveryMinAge
	}
	start = time.Now()
	refunded, err := s.store.RefundStaleWalletSessionClaims(ctx, now.Add(-claimGrace), now)
	timed(stepStaleClaims, start)
	if err != nil {
		summary.Errors++
		slog.Error("gateway wallet-session stale claim recovery failed", "error", err)
		s.recordWalletSessionAudit(ctx, "", "", "wallet_session_settlement_reconcile_failed", "gateway", map[string]any{
			"phase": "claim_recovery",
			"error": safeAuditError(err),
		})
	} else {
		summary.ClaimsRefunded = refunded
	}

	if retention := time.Duration(s.cfg.Settlement.JournalRetentionHours) * time.Hour; retention > 0 {
		start = time.Now()
		pruned, err := j.Prune(now.Add(-retention - settlementJournalPruneMargin))
		timed(stepJournalPrune, start)
		if err != nil {
			slog.Warn("gateway settlement journal prune failed", "error", err)
		}
		summary.Pruned = pruned
	}
	return summary, nil
}

// tallyRecovery records one re-drive result in the pass summary.
func (s *Server) tallyRecovery(j SettlementJournal, summary *SettlementJournalRecoverySummary, rec journal.Record, result string, err error) {
	if err != nil {
		summary.Errors++
		j.RecordRecovered(journal.RecoveredError)
		slog.Error("gateway settlement journal re-drive failed; effect stays unsealed for the next pass",
			"account_id", rec.AccountID,
			"request_id", rec.RequestID,
			"effect", rec.Effect,
			"error", err,
		)
		return
	}
	j.RecordRecovered(result)
	switch result {
	case journal.RecoveredSettled:
		summary.Settled++
		summary.Recovered++
	case journal.RecoveredUsageEvent:
		summary.UsageEvents++
		summary.Recovered++
	case journal.RecoveredQuarantined:
		summary.Quarantined++
	case journal.RecoveredRetry:
		summary.Retried++
	}
}

// redriveSettlementEffect replays one journaled effect through the SAME
// ladder settleAfterCommit uses, in the same order:
//
//	SettleReservation (or SettleDemoReservation)      → seal "settled"
//	  ↳ reservation missing/terminal:
//	     EnsureUsageEvent (+EnsureDemoUsageEvent)
//	     then RefundReservation (no-op when terminal)  → seal "usage_event"
//	       ↳ ErrUsageEventConflict: NO seal, quarantine after N attempts
//
// The payload comes verbatim from the journal, which is why the effect record
// must carry every field EnsureUsageEvent's verify compares (created_at
// excluded): a re-drive of an effect whose settle ALREADY landed must match
// the existing row and return nil, not conflict. That is the no-double-bill
// proof (TestSettlementJournal_SettleLandedButSealLost).
func (s *Server) redriveSettlementEffect(ctx context.Context, j SettlementJournal, rec journal.Record) (string, error) {
	key := rec.Key()
	if rec.Effect == journal.EffectRoutedDispatch {
		return s.redriveRoutedDispatchEffect(ctx, j, rec)
	}
	if rec.Effect == journal.EffectRoutedClose {
		return s.redriveRoutedCloseEffect(ctx, j, rec)
	}
	if rec.Effect == journal.EffectMediaAdmit {
		return s.redriveMediaAdmitEffect(ctx, j, rec)
	}
	if rec.Effect == journal.EffectMediaClose {
		return s.redriveMediaCloseEffect(ctx, j, rec)
	}
	if rec.Effect != journal.EffectSettle {
		// A future effect kind written by a newer build. Leave it alone
		// rather than guessing at its ladder.
		return journal.RecoveredRetry, nil
	}
	if !rec.TokensConsistent() {
		// The store rejects total != prompt+completion, so this effect can
		// never settle. Retrying forever would pin its segment; quarantine
		// makes it operator-visible instead.
		return s.quarantineSettlementEffectIn(j, key, "token_totals_inconsistent", 0), nil
	}

	settlement := storage.ReservationSettlement{
		RelayBlind:       rec.RelayBlind,
		AccountID:        rec.AccountID,
		RequestID:        rec.RequestID,
		PromptTokens:     rec.PromptTokens,
		CompletionTokens: rec.CompletionTokens,
		TotalTokens:      rec.TotalTokens,
		MaxTotalTokens:   rec.MaxTotalTokens,
		TokenSource:      rec.TokenSource,
		Outcome:          rec.Outcome,
		SettledAt:        s.now(),
		FundingSource:    rec.FundingSource,
	}
	var settleErr error
	if rec.DemoIdentity != "" {
		settleErr = s.store.SettleDemoReservation(ctx, settlement, storage.DemoUsageEvent{
			RequestID:     rec.RequestID,
			ClientIP:      rec.DemoIdentity,
			DemoTokenHash: rec.DemoTokenHash,
			CreatedAt:     s.now(),
		})
	} else if rec.WalletSessionID != "" {
		settleErr = s.store.FinalizeWalletSessionReservation(ctx, storage.WalletSessionReservationSettlement{
			RelayBlind:       rec.RelayBlind,
			SessionID:        rec.WalletSessionID,
			AccountID:        rec.AccountID,
			RequestID:        rec.RequestID,
			PromptTokens:     rec.PromptTokens,
			CompletionTokens: rec.CompletionTokens,
			TotalTokens:      rec.TotalTokens,
			MaxTotalTokens:   rec.MaxTotalTokens,
			TokenSource:      rec.TokenSource,
			Outcome:          rec.Outcome,
			SettledAt:        s.now(),
		})
	} else {
		settleErr = s.store.SettleReservation(ctx, settlement)
	}
	if settleErr == nil {
		s.sealSettlementEffectIn(j, key, journal.SealSettled)
		s.journalAttempts.clear(key)
		return journal.RecoveredSettled, nil
	}
	// Audit R1 (code HIGH): do NOT bail out on an unclassified settle error.
	// The §17.7 crash window (EnsureUsageEvent succeeded, crash before the
	// refund) leaves an ACTIVE reservation plus an existing usage row, so
	// SettleReservation fails on the usage_events PK with an error that is
	// neither NotFound nor Terminal — and would wedge here forever while
	// DailyUsage double-counts. Fall through to the idempotent rung instead:
	// EnsureUsageEvent verifies-or-inserts, the refund releases the hold, and
	// the seal lands. If the settle failure was transient DB pathology, the
	// fallback rung either completes the equivalent §17.7 outcome or fails
	// too, leaving the effect unsealed for the next tick.

	// SPEC-050-R008: the idempotent rung keeps the journaled funding on the
	// reservation too. Until that is durable the effect stays unsealed and
	// is retried, so the usage is never billed against the wrong quota.
	if err := s.persistFundingSource(rec.AccountID, rec.RequestID, rec.FundingSource); err != nil {
		return "", err
	}
	ev := storage.UsageEvent{
		RelayBlind:       rec.RelayBlind,
		RequestID:        rec.RequestID,
		AccountID:        rec.AccountID,
		DemoIdentity:     rec.DemoIdentity,
		WindowDate:       rec.WindowDate,
		PromptTokens:     rec.PromptTokens,
		CompletionTokens: rec.CompletionTokens,
		TotalTokens:      rec.TotalTokens,
		TokenSource:      rec.TokenSource,
		Outcome:          rec.Outcome,
		CreatedAt:        s.now(),
	}
	if err := s.store.EnsureUsageEvent(ctx, ev); err != nil {
		if !errors.Is(err, storage.ErrUsageEventConflict) {
			return "", err
		}
		// Audit R2 (architect MEDIUM): a conflicting durable row means SOME
		// bill exists for this request — the money question goes to
		// retry/quarantine below, but the quota HOLD must not keep
		// double-counting against the buyer while it does. Best-effort
		// release; already-terminal is the benign sentinel.
		var refundErr error
		if rec.WalletSessionID != "" {
			refundErr = s.store.RefundWalletSessionReservation(ctx, rec.AccountID, rec.WalletSessionID, rec.RequestID, s.now())
		} else {
			refundErr = s.store.RefundReservation(ctx, rec.AccountID, rec.RequestID, s.now().Unix())
		}
		if refundErr != nil &&
			!errors.Is(refundErr, storage.ErrReservationNotFound) && !errors.Is(refundErr, storage.ErrReservationTerminal) {
			// Audit R3 (architect MEDIUM): a failed hold release must NOT
			// consume a conflict attempt — quarantining on the final attempt
			// with the hold still active would suppress the re-drive that
			// releases it. Retry without counting; the conflict clock only
			// advances once the hold is off the books.
			slog.Warn("gateway settlement journal conflict-path refund failed; retrying before counting the attempt",
				"account_id", rec.AccountID,
				"request_id", rec.RequestID,
				"error", refundErr,
			)
			return journal.RecoveredRetry, nil
		}
		attempts := s.journalAttempts.next(key)
		if attempts < settlementJournalMaxConflictAttempts {
			slog.Warn("gateway settlement journal re-drive conflicts with the durable usage row; retrying",
				"account_id", rec.AccountID,
				"request_id", rec.RequestID,
				"attempts", attempts,
				"max_attempts", settlementJournalMaxConflictAttempts,
			)
			return journal.RecoveredRetry, nil
		}
		return s.quarantineSettlementEffectIn(j, key, "usage_event_conflict", attempts), nil
	}
	if rec.DemoIdentity != "" {
		if demoErr := s.store.EnsureDemoUsageEvent(ctx, storage.DemoUsageEvent{
			RequestID:     rec.RequestID,
			ClientIP:      rec.DemoIdentity,
			DemoTokenHash: rec.DemoTokenHash,
			WindowDate:    rec.WindowDate,
			TotalTokens:   rec.TotalTokens,
			CreatedAt:     s.now(),
		}); demoErr != nil {
			// Non-fatal, exactly as in settleAfterCommit: usage_events is the
			// load-bearing money-path row.
			slog.Warn("gateway settlement journal re-drive demo_usage_events insert failed (usage_events row is OK)",
				"account_id", rec.AccountID,
				"request_id", rec.RequestID,
				"demo_identity", rec.DemoIdentity,
				"error", demoErr,
			)
		}
	}
	// Release any still-active hold so DailyUsage does not double-count the
	// buyer's quota. An already-terminal/missing reservation surfaces as
	// ErrReservationNotFound (the UPDATE matches only status='active' rows)
	// and is the benign common case; anything else is a real DB failure. The seal is GATED on it (audit R2, code
	// MEDIUM — the mirror of the settleAfterCommit gate): sealing past a
	// failed refund would suppress this very re-drive and leave the active
	// hold double-counting until the reaper.
	var refundErr error
	if rec.WalletSessionID != "" {
		refundErr = s.store.SealWalletSessionUsageEvent(ctx, rec.AccountID, rec.WalletSessionID, rec.RequestID, rec.TotalTokens, s.now())
	} else {
		refundErr = s.store.RefundReservation(ctx, rec.AccountID, rec.RequestID, s.now().Unix())
	}
	if refundErr != nil &&
		!errors.Is(refundErr, storage.ErrReservationNotFound) && !errors.Is(refundErr, storage.ErrReservationTerminal) {
		slog.Warn("gateway settlement journal re-drive refund failed; leaving effect unsealed",
			"account_id", rec.AccountID,
			"request_id", rec.RequestID,
			"error", refundErr,
		)
		if rec.WalletSessionID != "" {
			s.recordWalletSessionAudit(ctx, rec.AccountID, rec.WalletSessionID, "wallet_session_settlement_reconcile_failed", "gateway", map[string]any{
				"request_id": rec.RequestID,
				"phase":      "journal_usage_event_release",
				"error":      safeAuditError(refundErr),
			})
		}
		return journal.RecoveredRetry, nil
	}
	s.sealSettlementEffectIn(j, key, journal.SealUsageEvent)
	s.journalAttempts.clear(key)
	slog.Warn("gateway settlement journal recovered a dropped settlement via the SPEC-006 § 17.7 fallback",
		"account_id", rec.AccountID,
		"request_id", rec.RequestID,
		"window_date", rec.WindowDate,
		"total_tokens", rec.TotalTokens,
		"token_source", rec.TokenSource,
		"outcome", rec.Outcome,
	)
	return journal.RecoveredUsageEvent, nil
}

func (s *Server) redriveRoutedDispatchEffect(ctx context.Context, j SettlementJournal, rec journal.Record) (string, error) {
	return s.redriveRoutedCloseWithRequest(ctx, j, rec, routedBillingCloseRequest{
		HoldID:       rec.RoutedHoldID,
		UseBound:     true,
		SettleReason: "crash_recovery",
	}, false)
}

func (s *Server) redriveRoutedCloseEffect(ctx context.Context, j SettlementJournal, rec journal.Record) (string, error) {
	sealDispatchToo := rec.RoutedSettleReason != journal.RoutedSettleReasonAdmitRetryAmbiguous && rec.RoutedSettleReason != "invalid_clamped_admit"
	return s.redriveRoutedCloseWithRequest(ctx, j, rec, routedCloseRequestFromRecord(rec), sealDispatchToo)
}

// routedCloseRequestFromRecord rebuilds the close a routed_close record
// journaled.
func routedCloseRequestFromRecord(rec journal.Record) routedBillingCloseRequest {
	reason := rec.RoutedSettleReason
	if reason == "" {
		reason = "journal_close_recovery"
	}
	var videoInput *routedVideoInputPayload
	if rec.RoutedVideoDurationSeconds > 0 || rec.RoutedVideoFrames > 0 || rec.RoutedVideoVisualTokens > 0 || rec.RoutedVideoVisualIncluded != nil {
		videoInput = &routedVideoInputPayload{
			DurationSeconds:              rec.RoutedVideoDurationSeconds,
			Frames:                       rec.RoutedVideoFrames,
			VisualTokens:                 rec.RoutedVideoVisualTokens,
			VisualTokensIncludedInPrompt: rec.RoutedVideoVisualIncluded,
		}
	}
	return routedBillingCloseRequest{
		HoldID:             rec.RoutedHoldID,
		PromptTokens:       rec.PromptTokens,
		CachedPromptTokens: routedRedriveCachedTokens(rec.RoutedCachedPromptTokens, rec.RoutedPromptCacheHitRatePerMtok),
		// Journaled only for a cache_write hold, so a redrive sends it as
		// the inline close did.
		CacheWritePromptTokens: max(rec.RoutedCacheWritePromptTokens, 0),
		CompletionTokens:       rec.CompletionTokens,
		VideoInput:             videoInput,
		UseBound:               rec.RoutedUseBound,
		UseBoundObserved:       rec.RoutedUseBoundObserved,
		SettleReason:           reason,

		SupplierOfferID:     rec.RoutedSupplierOfferID,
		SellerAccountID:     rec.RoutedSellerAccountID,
		SellerPayoutAddress: rec.RoutedSellerPayoutAddress,
		SellerEarnedCredits: rec.RoutedSellerEarnedCredits,
	}
}

func (s *Server) redriveRoutedCloseWithRequest(ctx context.Context, j SettlementJournal, rec journal.Record, req routedBillingCloseRequest, sealDispatchToo bool) (string, error) {
	key := rec.Key()
	if rec.RoutedHoldID == "" {
		return s.quarantineSettlementEffectIn(j, key, "routed_hold_id_missing", 0), nil
	}
	sealBoth := func() {
		s.sealSettlementEffectIn(j, key, journal.SealSettled)
		if sealDispatchToo {
			s.sealSettlementEffectIn(j, journal.Key{
				AccountID: rec.AccountID,
				RequestID: rec.RequestID,
				Effect:    journal.EffectRoutedDispatch,
			}, journal.SealSettled)
		}
	}
	cErr := s.closeRoutedBilling(ctx, req)
	if cErr != nil {
		if cErr.Status == 404 || cErr.Status == 409 {
			sealBoth()
			s.journalAttempts.clear(key)
			return journal.RecoveredSettled, nil
		}
		if cErr.Status >= 400 && cErr.Status < 500 {
			attempts := s.journalAttempts.next(key)
			if attempts >= settlementJournalMaxConflictAttempts {
				return s.quarantineSettlementEffectIn(j, key, "routed_close_rejected", attempts), nil
			}
			slog.Warn("gateway settlement journal routed close returned permanent client error; retrying before quarantine",
				"account_id", rec.AccountID,
				"request_id", rec.RequestID,
				"hold_id", rec.RoutedHoldID,
				"status", cErr.Status,
				"attempts", attempts,
				"max_attempts", settlementJournalMaxConflictAttempts,
			)
			return journal.RecoveredRetry, nil
		}
		return "", cErr
	}
	sealBoth()
	s.journalAttempts.clear(key)
	return journal.RecoveredSettled, nil
}

func (s *Server) sealSettlementEffect(key journal.Key, result string) {
	s.sealSettlementEffectIn(s.journal, key, result)
}

func (s *Server) sealSettlementEffectIn(j SettlementJournal, key journal.Key, result string) {
	_ = s.sealSettlementEffectInErr(j, key, result)
}

// sealSettlementEffectInErr is sealSettlementEffectIn reporting whether the
// seal write failed.
func (s *Server) sealSettlementEffectInErr(j SettlementJournal, key journal.Key, result string) error {
	err := j.WriteSeal(key, result)
	if err != nil {
		// A lost seal costs one idempotent re-drive on the next pass, never
		// a bill — the whole reason seals are not fsynced.
		slog.Warn("gateway settlement journal seal write failed; the effect will be re-driven idempotently",
			"account_id", key.AccountID,
			"request_id", key.RequestID,
			"result", result,
			"error", err,
		)
	}
	return err
}

func (s *Server) quarantineSettlementEffect(key journal.Key, reason string, attempts int) string {
	return s.quarantineSettlementEffectIn(s.journal, key, reason, attempts)
}

func (s *Server) quarantineSettlementEffectIn(j SettlementJournal, key journal.Key, reason string, attempts int) string {
	out, _ := s.quarantineSettlementEffectInErr(j, key, reason, attempts)
	return out
}

// quarantineSettlementEffectInErr is quarantineSettlementEffectIn reporting
// whether the quarantine write failed.
func (s *Server) quarantineSettlementEffectInErr(j SettlementJournal, key journal.Key, reason string, attempts int) (string, error) {
	err := j.WriteQuarantine(key, reason, attempts)
	if err != nil {
		slog.Error("gateway settlement journal quarantine write failed",
			"account_id", key.AccountID,
			"request_id", key.RequestID,
			"reason", reason,
			"error", err,
		)
	}
	s.journalAttempts.clear(key)
	slog.Error("CRITICAL gateway settlement journal quarantined an unrecoverable effect; reconcile from the coordinator request_log",
		"account_id", key.AccountID,
		"request_id", key.RequestID,
		"effect", key.Effect,
		"reason", reason,
		"attempts", attempts,
	)
	return journal.RecoveredQuarantined, err
}
