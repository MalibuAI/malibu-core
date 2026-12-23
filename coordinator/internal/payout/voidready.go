package payout

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"
	"unicode"

	"github.com/rs/zerolog"

	"github.com/augstar/macprovider-coordinator/internal/billing"
	"github.com/augstar/macprovider-coordinator/internal/sqliteutil"
)

// PayoutVoider is the billing surface of the §4.6a void. billing owns the
// ledger_payout_ready lifecycle; payout owns the attempt check and the audit
// record, all on one transaction.
type PayoutVoider interface {
	PayoutSourceSpan(ctx context.Context, payoutID int64) (*billing.PayoutSourceSpan, error)
	VoidPayoutReadyTx(ctx context.Context, conn *sql.Conn, payoutID int64, span *billing.PayoutSourceSpan) (billing.PayoutVoid, error)
}

// VoidReadyService backs POST /admin/payout/void-ready (SPEC-016 §4.6a): it
// takes a ready payout row out of the pipeline before any transfer attempt and
// releases its source credits for a later settlement run.
//
// There is no runner-active gate. The runner allocates an attempt under BEGIN
// IMMEDIATE and reads the row's status in that transaction, so a void either
// commits first and the runner skips the row, or finds the attempt and is
// refused.
type VoidReadyService struct {
	db     *sql.DB
	voider PayoutVoider
	log    zerolog.Logger
	nowFn  func() time.Time
}

// VoidReadyOptions bundles the service dependencies.
type VoidReadyOptions struct {
	DB     *sql.DB
	Voider PayoutVoider
	Logger zerolog.Logger
	NowFn  func() time.Time
}

// NewVoidReadyService constructs the service.
func NewVoidReadyService(opts VoidReadyOptions) (*VoidReadyService, error) {
	if opts.DB == nil {
		return nil, errors.New("payout.NewVoidReadyService: DB required")
	}
	if opts.Voider == nil {
		return nil, errors.New("payout.NewVoidReadyService: Voider required")
	}
	nowFn := opts.NowFn
	if nowFn == nil {
		nowFn = time.Now
	}
	return &VoidReadyService{db: opts.DB, voider: opts.Voider, log: opts.Logger, nowFn: nowFn}, nil
}

type voidReadyRequest struct {
	PayoutID int64 `json:"payout_id"`
	// ProviderID and ProviderCredits are the row the operator read; a void
	// applies only while both still match.
	ProviderID      string `json:"provider_id"`
	ProviderCredits *int64 `json:"provider_credits"`
	Confirm         bool   `json:"confirm"`
	Reason          string `json:"reason"`
}

type voidReadyResponse struct {
	PayoutID        int64  `json:"payout_id"`
	ProviderID      string `json:"provider_id"`
	ProviderCredits int64  `json:"provider_credits"`
	// Released credits settle again in a later run. Withheld ones failed the
	// source check or are on a payment hold, and stay out for as long as that
	// lasts.
	ReleasedCreditCount     int64 `json:"released_credit_count"`
	ReleasedProviderCredits int64 `json:"released_provider_credits"`
	WithheldCreditCount     int64 `json:"withheld_credit_count"`
	WithheldProviderCredits int64 `json:"withheld_provider_credits"`
	// Integrity-held credits wait for a compute-integrity hold (SPEC-022 R-16).
	IntegrityHeldCreditCount     int64  `json:"integrity_held_credit_count"`
	IntegrityHeldProviderCredits int64  `json:"integrity_held_provider_credits"`
	VoidedAtUTC                  string `json:"voided_at_utc"`
}

const (
	voidReadyMaxText = 500
	// autoReleaseKeyPrefix starts the idempotency key of a void the runner made
	// (§4.3 step 5a); a request may not use it.
	autoReleaseKeyPrefix = "auto_release:"
	autoReleaseActor     = "payout_runner"
)

var (
	errVoidRowNotFound   = errors.New("payout: no such payout row")
	errVoidRowMismatch   = errors.New("payout: row differs from the request")
	errVoidAttemptExists = errors.New("payout: a transfer attempt exists")
	errVoidRowNotReady   = errors.New("payout: row is not ready")
)

// voidReadyInput names the row and who voids it. providerID and
// providerCredits are checked against the row when providerID is set.
type voidReadyInput struct {
	payoutID        int64
	providerID      string
	providerCredits int64
	reason, actor   string
	key             string
	now             time.Time
}

// voidReadyRowTx is the one path that takes a ready payout row out of the
// pipeline: on the caller's write transaction it checks that no transfer
// attempt was ever recorded, voids the row, releases its source credits and
// writes the audit record. The record's primary key and unique key allow it
// once per row.
func voidReadyRowTx(ctx context.Context, conn *sql.Conn, voider PayoutVoider, span *billing.PayoutSourceSpan, in voidReadyInput) (voidReadyResponse, error) {
	resp := voidReadyResponse{PayoutID: in.payoutID, VoidedAtUTC: in.now.UTC().Format(time.RFC3339Nano)}
	var windowStart, windowEnd string
	var grossCredits, sourceCount int64
	err := conn.QueryRowContext(ctx, `
SELECT provider_id, provider_credits, gross_credits, source_credit_count, window_start_utc, window_end_utc
  FROM ledger_payout_ready WHERE id = ?`, in.payoutID).
		Scan(&resp.ProviderID, &resp.ProviderCredits, &grossCredits, &sourceCount, &windowStart, &windowEnd)
	if errors.Is(err, sql.ErrNoRows) {
		return resp, errVoidRowNotFound
	}
	if err != nil {
		return resp, err
	}
	if in.providerID != "" && (resp.ProviderID != in.providerID || resp.ProviderCredits != in.providerCredits) {
		return resp, errVoidRowMismatch
	}
	// Any attempt counts, abandoned ones and cancels too: once a transfer was
	// signed, whether it reached the chain is not decided here.
	var attempts int64
	if err := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM payout_attempts WHERE payout_id = ?`, in.payoutID).Scan(&attempts); err != nil {
		return resp, err
	}
	if attempts > 0 {
		return resp, errVoidAttemptExists
	}
	void, err := voider.VoidPayoutReadyTx(ctx, conn, in.payoutID, span)
	if err != nil {
		return resp, err
	}
	if !void.Voided {
		return resp, errVoidRowNotReady
	}
	resp.ReleasedCreditCount, resp.ReleasedProviderCredits = void.ReleasedCount, void.ReleasedProviderCredits
	resp.WithheldCreditCount, resp.WithheldProviderCredits = void.WithheldCount, void.WithheldProviderCredits
	resp.IntegrityHeldCreditCount, resp.IntegrityHeldProviderCredits = void.IntegrityHeldCount, void.IntegrityHeldProviderCredits
	_, err = conn.ExecContext(ctx, `
INSERT INTO payout_ready_voids
    (payout_id, provider_id, provider_credits, gross_credits, source_credit_count,
     released_credit_count, released_provider_credits, withheld_credit_count, withheld_provider_credits,
     integrity_held_credit_count, integrity_held_provider_credits, window_start_utc, window_end_utc, reason, actor, idempotency_key, voided_at_utc)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		in.payoutID, resp.ProviderID, resp.ProviderCredits, grossCredits, sourceCount,
		resp.ReleasedCreditCount, resp.ReleasedProviderCredits, resp.WithheldCreditCount, resp.WithheldProviderCredits,
		resp.IntegrityHeldCreditCount, resp.IntegrityHeldProviderCredits,
		windowStart, windowEnd, in.reason, in.actor, in.key, resp.VoidedAtUTC)
	return resp, err
}

// ServeVoidReady handles POST /admin/payout/void-ready.
//
//   - 200 OK — voided, or the same request repeated under its Idempotency-Key.
//   - 400 missing_field / bad_format.
//   - 404 not_found — no such payout row.
//   - 409 row_mismatch — provider_id or provider_credits is not the row's.
//   - 409 attempt_exists — a transfer attempt was ever recorded for it.
//   - 409 not_ready — the row is already voided or consumed.
//   - 409 sources_rolled_up — the source credits are kept only as aggregates.
//   - 409 compensation_row — the row has no source credits to release.
//   - 409 idempotency_key_reused — the key belongs to a different request.
//   - 500 internal_error.
func (s *VoidReadyService) ServeVoidReady(w http.ResponseWriter, r *http.Request, actor string) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 4096))
	if err != nil {
		writeError(w, http.StatusBadRequest, "bad_format")
		return
	}
	var req voidReadyRequest
	if err := json.Unmarshal(body, &req); err != nil {
		writeError(w, http.StatusBadRequest, "bad_format")
		return
	}
	reason := strings.TrimSpace(req.Reason)
	key := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	if req.PayoutID <= 0 || req.ProviderID == "" || req.ProviderCredits == nil || !req.Confirm || reason == "" || key == "" {
		writeError(w, http.StatusBadRequest, "missing_field")
		return
	}
	if len(reason) > voidReadyMaxText || len(key) > voidReadyMaxText || strings.ContainsFunc(reason, unicode.IsControl) ||
		strings.HasPrefix(key, autoReleaseKeyPrefix) {
		writeError(w, http.StatusBadRequest, "bad_format")
		return
	}

	ctx := r.Context()
	// Before the write connection is taken: it reads all settled credits of the
	// provider.
	span, err := s.voider.PayoutSourceSpan(ctx, req.PayoutID)
	if err != nil {
		s.internalError(w, err)
		return
	}
	conn, err := s.db.Conn(ctx)
	if err != nil {
		s.internalError(w, err)
		return
	}
	defer conn.Close()
	if err := sqliteutil.BeginImmediate(ctx, conn); err != nil {
		s.internalError(w, err)
		return
	}
	committed := false
	defer func() {
		if !committed {
			sqliteutil.Rollback(conn)
		}
	}()

	var prior voidReadyResponse
	var priorReason string
	err = conn.QueryRowContext(ctx, `
SELECT payout_id, provider_id, provider_credits, released_credit_count, released_provider_credits,
       withheld_credit_count, withheld_provider_credits, integrity_held_credit_count, integrity_held_provider_credits, reason, voided_at_utc
  FROM payout_ready_voids WHERE idempotency_key = ?`, key).
		Scan(&prior.PayoutID, &prior.ProviderID, &prior.ProviderCredits, &prior.ReleasedCreditCount, &prior.ReleasedProviderCredits,
			&prior.WithheldCreditCount, &prior.WithheldProviderCredits, &prior.IntegrityHeldCreditCount, &prior.IntegrityHeldProviderCredits, &priorReason, &prior.VoidedAtUTC)
	switch {
	case err == nil && prior.PayoutID == req.PayoutID && prior.ProviderID == req.ProviderID &&
		prior.ProviderCredits == *req.ProviderCredits && priorReason == reason:
		writeJSON(w, http.StatusOK, prior)
		return
	case err == nil:
		writeError(w, http.StatusConflict, "idempotency_key_reused")
		return
	case !errors.Is(err, sql.ErrNoRows):
		s.internalError(w, err)
		return
	}

	resp, err := voidReadyRowTx(ctx, conn, s.voider, span, voidReadyInput{
		payoutID: req.PayoutID, providerID: req.ProviderID, providerCredits: *req.ProviderCredits,
		reason: reason, actor: actor, key: key, now: s.nowFn(),
	})
	for _, refusal := range []struct {
		err    error
		status int
		code   string
	}{
		{errVoidRowNotFound, http.StatusNotFound, "not_found"},
		{errVoidRowMismatch, http.StatusConflict, "row_mismatch"},
		{errVoidAttemptExists, http.StatusConflict, "attempt_exists"},
		{errVoidRowNotReady, http.StatusConflict, "not_ready"},
		{billing.ErrPayoutSourcesRolledUp, http.StatusConflict, "sources_rolled_up"},
		{billing.ErrPayoutIsCompensation, http.StatusConflict, "compensation_row"},
	} {
		if errors.Is(err, refusal.err) {
			writeError(w, refusal.status, refusal.code)
			return
		}
	}
	if err != nil {
		s.internalError(w, err)
		return
	}
	if err := sqliteutil.Commit(ctx, conn); err != nil {
		s.internalError(w, err)
		return
	}
	committed = true

	s.log.Warn().
		Str("event", "payout_ready_voided").
		Str("severity", "PAGE").
		Int64("payout_id", req.PayoutID).
		Str("provider_id", resp.ProviderID).
		Int64("provider_credits", resp.ProviderCredits).
		Int64("released_credit_count", resp.ReleasedCreditCount).
		Int64("released_provider_credits", resp.ReleasedProviderCredits).
		Int64("withheld_credit_count", resp.WithheldCreditCount).
		Int64("withheld_provider_credits", resp.WithheldProviderCredits).
		Int64("integrity_held_credit_count", resp.IntegrityHeldCreditCount).
		Int64("integrity_held_provider_credits", resp.IntegrityHeldProviderCredits).
		Str("ts_utc", resp.VoidedAtUTC).
		Send()
	writeJSON(w, http.StatusOK, resp)
}

func (s *VoidReadyService) internalError(w http.ResponseWriter, err error) {
	s.log.Error().Err(err).Msg("payout void-ready failed")
	writeError(w, http.StatusInternalServerError, "internal_error")
}
