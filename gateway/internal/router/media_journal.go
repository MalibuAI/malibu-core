package router

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/settlement/journal"
	"github.com/augstar/macprovider-gateway/internal/storage"
)

// Media jobs use the per-instance settlement journal (SPEC-006-R032 item 5,
// SPEC-005 §2.1e). The protocol is:
//
//  1. Before the admit is sent, an EffectMediaAdmit record carrying the whole
//     admit request is written and fsynced. No admit without it.
//  2. When the job's outcome is confirmed by the coordinator (a matching
//     charge, a confirmed refund, a definite admit refusal, or
//     media_hold_settled), the job is sealed.
//  3. A decided close whose answer never arrived is written as an
//     EffectMediaClose record and re-sent identically by recovery.
//  4. An unsealed EffectMediaAdmit with no close record is recovered by
//     re-sending the identical admit: the coordinator answers with the stored
//     active hold (also when the original answer was lost), which recovery
//     closes failed; or with media_hold_settled, or a definite refusal, both
//     of which mean nothing is left to close.
//
// A job is never re-driven while it is still running in this process
// (mediaJobInFlight), so recovery cannot race a live job. Re-driving a job
// that already settled moves no money: the coordinator answers
// media_hold_settled and the record is sealed.

// errMediaJournalTransient marks a recovery attempt that must be retried on
// the next pass (the coordinator could not be reached or answered 5xx).
var errMediaJournalTransient = errors.New("media billing unavailable during journal re-drive")

func (s *Server) trackMediaJob(requestID string) func() {
	s.mediaMu.Lock()
	if s.mediaInFlight == nil {
		s.mediaInFlight = make(map[string]struct{})
	}
	s.mediaInFlight[requestID] = struct{}{}
	s.mediaMu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			s.mediaMu.Lock()
			delete(s.mediaInFlight, requestID)
			s.mediaMu.Unlock()
		})
	}
}

func (s *Server) mediaJobsInFlightSnapshot() map[string]struct{} {
	s.mediaMu.Lock()
	defer s.mediaMu.Unlock()
	return maps.Clone(s.mediaInFlight)
}

func (s *Server) isMediaJobInFlight(requestID string) bool {
	if strings.TrimSpace(requestID) == "" {
		return false
	}
	s.mediaMu.Lock()
	defer s.mediaMu.Unlock()
	_, ok := s.mediaInFlight[requestID]
	return ok
}

func mediaAdmitRecord(req mediaBillingAdmitRequest, nowMS int64) journal.Record {
	return journal.Record{
		Version:         journal.RecordVersion,
		Kind:            journal.KindEffect,
		AccountID:       req.AccountID,
		RequestID:       req.RequestID,
		Effect:          journal.EffectMediaAdmit,
		WrittenAtUnixMS: nowMS,
		MediaModel:      req.Model,
		MediaKind:       req.Kind,
		MediaSize:       req.Size,
		MediaQuality:    req.Quality,
		MediaUnits:      req.Units,
		MediaFunding:    req.Funding,
		MediaKeyID:      req.KeyID,
	}
}

func mediaAdmitRequestFromRecord(rec journal.Record) mediaBillingAdmitRequest {
	return mediaBillingAdmitRequest{
		AccountID: rec.AccountID,
		RequestID: rec.RequestID,
		Model:     rec.MediaModel,
		Kind:      rec.MediaKind,
		Size:      rec.MediaSize,
		Quality:   rec.MediaQuality,
		Units:     rec.MediaUnits,
		Funding:   rec.MediaFunding,
		KeyID:     rec.MediaKeyID,
	}
}

// mediaJournalShare is the part of the journal's byte cap media records may
// grow into. Past it, new media jobs are refused before admission, so media
// (whose accounts are cheap to create) can never be what fills the journal
// for chat and routed settlement records.
const mediaJournalShareNum, mediaJournalShareDen = 3, 4

// mediaJournalHasRoom reports whether a new media job may write its record.
func (s *Server) mediaJournalHasRoom() bool {
	limit := s.cfg.Settlement.JournalMaxTotalBytes
	if limit <= 0 {
		return true
	}
	return s.journal.MetricsSnapshot().Bytes < limit/mediaJournalShareDen*mediaJournalShareNum
}

// writeMediaAdmitEffect durably records a media job before its admit.
func (s *Server) writeMediaAdmitEffect(req mediaBillingAdmitRequest) error {
	return s.journal.WriteEffect(mediaAdmitRecord(req, s.now().UTC().UnixMilli()))
}

// writeMediaCloseEffect durably records a decided close whose answer was not
// confirmed, so recovery re-sends it identically.
func (s *Server) writeMediaCloseEffect(accountID, requestID string, c mediaBillingCloseRequest) error {
	return s.journal.WriteEffect(journal.Record{
		Version:             journal.RecordVersion,
		Kind:                journal.KindEffect,
		AccountID:           accountID,
		RequestID:           requestID,
		Effect:              journal.EffectMediaClose,
		WrittenAtUnixMS:     s.now().UTC().UnixMilli(),
		MediaHoldID:         c.HoldID,
		MediaOutcome:        c.Outcome,
		MediaDeliveredUnits: c.DeliveredUnits,
	})
}

// sealMediaJobIn seals both of a job's effects. Sealing an effect that was
// never written is harmless: a seal only resolves a matching effect.
func (s *Server) sealMediaJobIn(j SettlementJournal, accountID, requestID string) {
	for _, effect := range []string{journal.EffectMediaClose, journal.EffectMediaAdmit} {
		s.sealSettlementEffectIn(j, journal.Key{AccountID: accountID, RequestID: requestID, Effect: effect}, journal.SealSettled)
	}
}

// sealMediaAdmit seals a live job's admit record. A live job only ever
// seals its admit: once it writes a close record it stops, and recovery
// seals both.
func (s *Server) sealMediaAdmit(accountID, requestID string) {
	s.sealSettlementEffectIn(s.journal, journal.Key{AccountID: accountID, RequestID: requestID, Effect: journal.EffectMediaAdmit}, journal.SealSettled)
}

// sealMediaAdmitRefused seals a live video job's admit that the coordinator
// refused finally (mediaAdmitRefusalIsFinal): no hold exists for the request
// id, so the seal says so (journal.SealRefused) and an adopting gateway does
// not hold its adoption open over it for the video grace. The coordinator
// answers a retry of a stored request id with its hold before any check
// that can refuse (AdmitMediaHold), so a final refusal, even after a
// retried attempt whose answer was lost, means no hold exists.
func (s *Server) sealMediaAdmitRefused(accountID, requestID string) {
	s.sealSettlementEffectIn(s.journal, journal.Key{AccountID: accountID, RequestID: requestID, Effect: journal.EffectMediaAdmit}, journal.SealRefused)
}

// mediaRefusalTTL is how long a final admit refusal is answered from memory,
// with no journal write and no admit. Each refused job costs journal bytes,
// so without this an unfunded account could fill the journal shared with
// chat settlement by flooding refused image requests.
var mediaRefusalTTL = 30 * time.Second

type mediaRefusal struct {
	accountID string
	code      string
	err       *mediaBillingError
	units     int64
	until     time.Time
}

// mediaRefusalKey scopes a cached refusal to its code and what it depends on:
// the account (balance, allowance, billing mode) or the key (budget), always
// together with the priced model options. A balance refusal is reused only
// for a request of at least as many units (cachedMediaRefusal), so a
// smaller job that would fit is still asked for.
func mediaRefusalKey(code string, req mediaBillingAdmitRequest) string {
	price := "\x00" + req.Model + "\x00" + req.Size + "\x00" + req.Quality
	switch code {
	case "insufficient_balance", "crypto_funding_required", "allowance_exhausted", "media_billing_unsupported":
		return "acct\x00" + code + "\x00" + req.AccountID + price
	case "key_budget_exceeded":
		return "key\x00" + req.AccountID + "\x00" + req.KeyID + price
	case "media_model_unpriced":
		if req.Kind == "video" {
			return "price\x00" + req.AccountID + price + "\x00" + strconv.FormatInt(req.Units, 10)
		}
		return "price\x00" + req.AccountID + price
	}
	return ""
}

// mediaRefusalNeedsUnits reports a refusal that depends on the size of the
// hold (units x price), not only on the account or model.
func mediaRefusalNeedsUnits(code string) bool {
	return code == "insufficient_balance" || code == "crypto_funding_required" || code == "allowance_exhausted" || code == "key_budget_exceeded"
}

func (s *Server) rememberMediaRefusal(req mediaBillingAdmitRequest, berr *mediaBillingError) {
	key := mediaRefusalKey(berr.coordinatorCode, req)
	if key == "" {
		return
	}
	now := time.Now()
	s.mediaRefusals.Store(key, mediaRefusal{
		accountID: req.AccountID,
		code:      berr.coordinatorCode,
		err:       berr,
		units:     req.Units,
		until:     now.Add(mediaRefusalTTL),
	})
	// Expired entries are swept every so often, so the cache holds only
	// refusals from the last TTL.
	if s.mediaRefusalStores.Add(1)%256 == 0 {
		s.mediaRefusals.Range(func(k, v any) bool {
			if !now.Before(v.(mediaRefusal).until) {
				s.mediaRefusals.CompareAndDelete(k, v)
			}
			return true
		})
	}
}

// clearMediaRefusals drops cached funding-related media refusals for accountID
// when a background funding check observes positive spendable balance.
func (s *Server) clearMediaRefusals(accountID string) {
	if s == nil || accountID == "" {
		return
	}
	s.mediaRefusals.Range(func(k, v any) bool {
		r := v.(mediaRefusal)
		if r.accountID == accountID && (r.code == "insufficient_balance" || r.code == "crypto_funding_required" || r.code == "allowance_exhausted") {
			s.mediaRefusals.CompareAndDelete(k, v)
		}
		return true
	})
}

// cachedMediaRefusal returns a still-valid refusal for this admit.
func (s *Server) cachedMediaRefusal(req mediaBillingAdmitRequest) *mediaBillingError {
	for _, code := range []string{
		"insufficient_balance",
		"crypto_funding_required",
		"allowance_exhausted",
		"media_billing_unsupported",
		"key_budget_exceeded",
		"media_model_unpriced",
	} {
		key := mediaRefusalKey(code, req)
		v, ok := s.mediaRefusals.Load(key)
		if !ok {
			continue
		}
		r := v.(mediaRefusal)
		if !time.Now().Before(r.until) {
			s.mediaRefusals.CompareAndDelete(key, v)
			continue
		}
		if mediaRefusalNeedsUnits(r.err.coordinatorCode) && req.Units < r.units {
			continue
		}
		return r.err
	}
	return nil
}

// mediaAdmitRefusalIsFinal reports a coordinator admit refusal after which
// no hold exists for the request id (an identical admit is answered with
// the stored hold before any of these checks).
func mediaAdmitRefusalIsFinal(code string) bool {
	switch code {
	case "insufficient_balance", "crypto_funding_required", "key_budget_exceeded", "model_not_allowed_for_key", "allowance_exhausted",
		"child_key_forbidden", "reseller_suspended",
		"media_model_unpriced", "media_billing_unsupported", "invalid_request", "invalid_request_body":
		return true
	}
	return false
}

// mediaCloseAnswerIsFinal reports a close answer after which the hold is
// closed (by this close or another) or does not exist: nothing is left to do.
func mediaCloseAnswerIsFinal(code string) bool {
	switch code {
	case "media_hold_settled", "media_hold_conflict", "media_hold_not_found":
		return true
	}
	return false
}

// mediaKindAbandonsOnRecovery reports a media kind whose job lives inside
// one HTTP request, so an unsealed admit record with no live job means the
// job is over and its hold can only be refunded. Synchronous images are, and
// so are speech and transcription jobs and realtime session segments.
// Video (media_videos.go) has its own recovery: its admit record is only
// refunded when no job row exists (redriveVideoAdmitEffect). Any other
// async kind must define its own recovery before its records are
// re-driven.
func mediaKindAbandonsOnRecovery(kind string) bool {
	switch kind {
	case "image", config.AudioKindSpeech, config.AudioKindTranscription, config.AudioKindRealtime:
		return true
	}
	return false
}

// videoJobRecorded reports whether a video admit reached its job row. The
// row is written before the upstream create, so a request without one never
// started an upstream job.
func (s *Server) videoJobRecorded(ctx context.Context, requestID string) (bool, error) {
	vs, ok := s.videoStore()
	if !ok {
		return false, errors.New("video job store unavailable")
	}
	_, err := vs.GetVideoJobByRequest(ctx, requestID)
	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, storage.ErrNotFound):
		return false, nil
	}
	return false, err
}

// mediaAnswerIsTransient reports a coordinator answer that says nothing
// about the hold: no answer, a 5xx, or an auth or route error from a
// misconfigured or mid-rollout coordinator. Those are re-driven on the next
// pass and never counted toward quarantine.
func mediaAnswerIsTransient(berr *mediaBillingError) bool {
	switch berr.coordinatorCode {
	case "", "unauthorized", "not_found", "method_not_allowed":
		return true
	}
	return false
}

func (s *Server) redriveMediaAdmitEffect(ctx context.Context, j SettlementJournal, rec journal.Record) (string, error) {
	key := rec.Key()
	switch {
	case rec.MediaKind == "video":
		// A video job with a row belongs to the video poller (the row,
		// written fully synced, is its durable record): this admit record
		// is done.
		found, err := s.videoJobRecorded(ctx, rec.RequestID)
		if err != nil {
			return "", errMediaJournalTransient
		}
		if found {
			s.sealMediaJobIn(j, rec.AccountID, rec.RequestID)
			s.journalAttempts.clear(key)
			return journal.RecoveredSettled, nil
		}
		// No row: no upstream job was ever started, so any hold is
		// refunded like an abandoned image job's.
	case !mediaKindAbandonsOnRecovery(rec.MediaKind):
		// Left for the kind's own recovery; never refunded by guesswork.
		return journal.RecoveredRetry, nil
	}
	if rec.MediaModel == "" || rec.MediaUnits < 1 {
		return s.quarantineSettlementEffectIn(j, key, "media_admit_incomplete", 0), nil
	}
	var hold mediaBillingHold
	berr := s.callMediaBilling(ctx, mediaBillingAdmitPath, mediaAdmitRequestFromRecord(rec), &hold)
	switch {
	case berr == nil && hold.Status == "active" && strings.TrimSpace(hold.HoldID) != "":
		return s.redriveMediaClose(ctx, j, rec, mediaBillingCloseRequest{HoldID: hold.HoldID, Outcome: "failed"})
	case berr == nil:
		// An admit answer that is not an open hold is not ours to guess at.
		return s.mediaRedriveRejected(j, key, "media_admit_unexpected_answer")
	case mediaAnswerIsTransient(berr):
		return "", errMediaJournalTransient
	case berr.coordinatorCode == "media_hold_settled" || mediaAdmitRefusalIsFinal(berr.coordinatorCode):
		s.sealMediaJobIn(j, rec.AccountID, rec.RequestID)
		s.journalAttempts.clear(key)
		return journal.RecoveredSettled, nil
	default:
		return s.mediaRedriveRejected(j, key, "media_admit_rejected")
	}
}

func (s *Server) redriveMediaCloseEffect(ctx context.Context, j SettlementJournal, rec journal.Record) (string, error) {
	if rec.MediaHoldID == "" || rec.MediaOutcome == "" {
		return s.quarantineSettlementEffectIn(j, rec.Key(), "media_close_incomplete", 0), nil
	}
	return s.redriveMediaClose(ctx, j, rec, mediaBillingCloseRequest{HoldID: rec.MediaHoldID, Outcome: rec.MediaOutcome, DeliveredUnits: rec.MediaDeliveredUnits})
}

func (s *Server) redriveMediaClose(ctx context.Context, j SettlementJournal, rec journal.Record, req mediaBillingCloseRequest) (string, error) {
	var charge mediaBillingCharge
	berr := s.callMediaBilling(ctx, mediaBillingClosePath, req, &charge)
	switch {
	case berr == nil, mediaCloseAnswerIsFinal(berrCode(berr)):
		s.sealMediaJobIn(j, rec.AccountID, rec.RequestID)
		s.journalAttempts.clear(rec.Key())
		slog.Info("gateway settlement journal closed a media job",
			"account_id", rec.AccountID, "request_id", rec.RequestID, "hold_id", req.HoldID, "outcome", req.Outcome)
		return journal.RecoveredSettled, nil
	case mediaAnswerIsTransient(berr):
		return "", errMediaJournalTransient
	default:
		return s.mediaRedriveRejected(j, rec.Key(), "media_close_rejected")
	}
}

func berrCode(berr *mediaBillingError) string {
	if berr == nil {
		return ""
	}
	return berr.coordinatorCode
}

// mediaRedriveRejected retries a definite but unexpected refusal a bounded
// number of times before quarantining it, as the routed lane does.
func (s *Server) mediaRedriveRejected(j SettlementJournal, key journal.Key, reason string) (string, error) {
	attempts := s.journalAttempts.next(key)
	if attempts >= settlementJournalMaxConflictAttempts {
		return s.quarantineSettlementEffectIn(j, key, reason, attempts), nil
	}
	slog.Warn("gateway settlement journal media re-drive was refused; retrying before quarantine",
		"account_id", key.AccountID, "request_id", key.RequestID, "effect", key.Effect, "reason", reason,
		"attempts", attempts, "max_attempts", settlementJournalMaxConflictAttempts)
	return journal.RecoveredRetry, nil
}

// mediaRefusedAdmitsPerMinute caps refused admits that reach the coordinator
// (and so cost journal bytes) per account. Together with the refusal cache
// it bounds what a refused account can write, however it varies its
// requests; an honest buyer retrying a smaller job stays well under it.
const mediaRefusedAdmitsPerMinute = 4

type mediaRefusalWindow struct {
	start time.Time
	count int
}

// mediaRefusalBudgetSpent reports whether the account has used up its
// journal-writing refusals for the current minute.
func (s *Server) mediaRefusalBudgetSpent(accountID string) bool {
	v, ok := s.mediaRefusalWindows.Load(accountID)
	if !ok {
		return false
	}
	w := v.(mediaRefusalWindow)
	return time.Since(w.start) < time.Minute && w.count >= mediaRefusedAdmitsPerMinute
}

func (s *Server) countMediaRefusal(accountID string) {
	now := time.Now()
	for {
		v, loaded := s.mediaRefusalWindows.LoadOrStore(accountID, mediaRefusalWindow{start: now, count: 1})
		if !loaded {
			break
		}
		w := v.(mediaRefusalWindow)
		next := mediaRefusalWindow{start: w.start, count: w.count + 1}
		if now.Sub(w.start) >= time.Minute {
			next = mediaRefusalWindow{start: now, count: 1}
		}
		if s.mediaRefusalWindows.CompareAndSwap(accountID, v, next) {
			break
		}
	}
	if s.mediaRefusalWindowStores.Add(1)%256 == 0 {
		s.mediaRefusalWindows.Range(func(k, v any) bool {
			if now.Sub(v.(mediaRefusalWindow).start) >= time.Minute {
				s.mediaRefusalWindows.CompareAndDelete(k, v)
			}
			return true
		})
	}
}
