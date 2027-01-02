// Package mediabilling serves the gateway-only media generation billing
// routes (SPEC-005 §2.1e): admit a hold before an image or video job starts,
// close it with the job's outcome, and list an account's media line items.
package mediabilling

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/auth"
	"github.com/augstar/macprovider-coordinator/internal/billing"
	"github.com/rs/zerolog"
)

const (
	// Prefix is the internal coordinator route prefix for media billing.
	Prefix = "/internal/media-billing/"

	maxRequestBodyBytes = 16 << 10
)

type Store interface {
	AdmitMediaHold(ctx context.Context, in billing.MediaHoldAdmission) (billing.MediaHold, error)
	CloseMediaHold(ctx context.Context, in billing.MediaCloseInput) (billing.MediaCharge, error)
	ListMediaCharges(ctx context.Context, accountID string, beforeChargeID int64, limit int) ([]billing.MediaCharge, error)
}

type Config struct {
	GatewayServiceToken string
	Logger              zerolog.Logger
}

type Service struct {
	cfg   Config
	store Store
	now   func() time.Time
}

func New(cfg Config, store Store) *Service {
	return &Service{cfg: cfg, store: store, now: func() time.Time { return time.Now().UTC() }}
}

type admitRequest struct {
	AccountID string `json:"account_id"`
	RequestID string `json:"request_id"`
	Model     string `json:"model"`
	Kind      string `json:"kind"`
	Size      string `json:"size"`
	Quality   string `json:"quality,omitempty"`
	// Units is n for images, requested whole seconds for video, input
	// characters for speech, and audio or session seconds for transcription
	// and realtime.
	Units   int64  `json:"units"`
	Funding string `json:"funding,omitempty"`
	Day     string `json:"day,omitempty"`
	KeyID   string `json:"key_id,omitempty"`
}

type closeRequest struct {
	HoldID         string `json:"hold_id"`
	Outcome        string `json:"outcome"`
	DeliveredUnits int64  `json:"delivered_units"`
}

type chargesResponse struct {
	Object             string                `json:"object"`
	Data               []billing.MediaCharge `json:"data"`
	HasMore            bool                  `json:"has_more"`
	NextBeforeChargeID int64                 `json:"next_before_charge_id,omitempty"`
}

func (s *Service) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if s.cfg.GatewayServiceToken == "" || auth.GatewayInternalBearerMatches(r.Header, s.cfg.GatewayServiceToken) == auth.BearerKindNone {
		writeError(w, http.StatusUnauthorized, "authentication_error", "unauthorized", "Unauthorized")
		return
	}
	if s.store == nil {
		writeError(w, http.StatusServiceUnavailable, "server_error", "media_billing_unavailable", "Media billing store unavailable")
		return
	}
	route := strings.TrimPrefix(r.URL.Path, Prefix)
	switch {
	case route == "admit" && r.Method == http.MethodPost:
		s.handleAdmit(w, r)
	case route == "close" && r.Method == http.MethodPost:
		s.handleClose(w, r)
	case route == "charges" && r.Method == http.MethodGet:
		s.handleCharges(w, r)
	case route == "admit" || route == "close" || route == "charges":
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
	default:
		writeError(w, http.StatusNotFound, "invalid_request_error", "not_found", "Not found")
	}
}

func (s *Service) handleAdmit(w http.ResponseWriter, r *http.Request) {
	var req admitRequest
	if err := decodeStrictJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request_body", "Invalid JSON request body")
		return
	}
	if strings.TrimSpace(req.AccountID) == "" || strings.TrimSpace(req.RequestID) == "" || strings.TrimSpace(req.Model) == "" {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", "account_id, request_id, and model are required")
		return
	}
	hold, err := s.store.AdmitMediaHold(r.Context(), billing.MediaHoldAdmission{
		AccountID: req.AccountID,
		RequestID: req.RequestID,
		Model:     req.Model,
		Kind:      req.Kind,
		Size:      req.Size,
		Quality:   req.Quality,
		Units:     req.Units,
		Funding:   req.Funding,
		Day:       req.Day,
		KeyID:     req.KeyID,
		Now:       s.now(),
	})
	if err != nil {
		switch {
		case errors.Is(err, billing.ErrMediaUnpriced):
			writeError(w, http.StatusBadRequest, "invalid_request_error", "media_model_unpriced", "No media rate-card row prices this model, size, quality, and duration")
		case errors.Is(err, billing.ErrMediaInsufficientPrepaid):
			writeError(w, http.StatusPaymentRequired, "insufficient_balance", "insufficient_balance", "Insufficient prepaid balance")
		case errors.Is(err, billing.ErrMediaCryptoFundingRequired):
			writeError(w, http.StatusPaymentRequired, "insufficient_balance", "crypto_funding_required", "This model requires a crypto-funded prepaid balance; card-funded and promo credits cannot be used")
		case errors.Is(err, billing.ErrChildKeyForbidden):
			writeError(w, http.StatusForbidden, "permission_error", "child_key_forbidden", "This operation is not allowed for reseller child keys")
		case errors.Is(err, billing.ErrResellerNotApproved):
			writeError(w, http.StatusForbidden, "permission_error", "reseller_suspended", "This reseller account is not active")
		case errors.Is(err, billing.ErrKeyModelNotAllowed):
			writeError(w, http.StatusForbidden, "permission_error", "model_not_allowed_for_key", billing.KeyModelNotAllowedMessage)
		case errors.Is(err, billing.ErrKeyBudgetExceeded):
			writeError(w, http.StatusPaymentRequired, "insufficient_quota", "key_budget_exceeded", billing.KeyBudgetExceededMessage)
		case errors.Is(err, billing.ErrMediaAllowanceExhausted):
			writeError(w, http.StatusTooManyRequests, "insufficient_quota", "allowance_exhausted", "Daily stake allowance exhausted")
		case errors.Is(err, billing.ErrMediaBillingUnsupported):
			writeError(w, http.StatusForbidden, "permission_error", "media_billing_unsupported", "Account billing mode is unsupported for media generation")
		case errors.Is(err, billing.ErrMediaHoldSettled):
			// The job already closed: never let a re-run look like a fresh hold.
			writeError(w, http.StatusConflict, "invalid_request_error", "media_hold_settled", "request_id belongs to a media job that is already closed")
		case errors.Is(err, billing.ErrMediaHoldConflict):
			writeError(w, http.StatusConflict, "invalid_request_error", "media_hold_conflict", "request_id already admitted with different parameters")
		case errors.Is(err, billing.ErrMediaInvalid):
			writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", err.Error())
		default:
			s.cfg.Logger.Warn().Err(err).Str("request_id", req.RequestID).Msg("media billing admit failed")
			writeError(w, http.StatusServiceUnavailable, "server_error", "media_billing_unavailable", "Media billing unavailable")
		}
		return
	}
	writeJSON(w, http.StatusOK, hold)
}

func (s *Service) handleClose(w http.ResponseWriter, r *http.Request) {
	var req closeRequest
	if err := decodeStrictJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request_body", "Invalid JSON request body")
		return
	}
	charge, err := s.store.CloseMediaHold(r.Context(), billing.MediaCloseInput{
		HoldID:         req.HoldID,
		Outcome:        req.Outcome,
		DeliveredUnits: req.DeliveredUnits,
		Now:            s.now(),
	})
	if err != nil {
		switch {
		case errors.Is(err, billing.ErrMediaHoldNotFound):
			writeError(w, http.StatusNotFound, "invalid_request_error", "media_hold_not_found", "Media hold not found")
		case errors.Is(err, billing.ErrMediaHoldSettled):
			// The stored line item wins; the caller must not deliver output
			// it was not charged for.
			writeError(w, http.StatusConflict, "invalid_request_error", "media_hold_settled", err.Error())
		case errors.Is(err, billing.ErrMediaHoldConflict):
			writeError(w, http.StatusConflict, "invalid_request_error", "media_hold_conflict", "Media hold is closed without a charge")
		case errors.Is(err, billing.ErrMediaInvalid):
			writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", err.Error())
		default:
			s.cfg.Logger.Warn().Err(err).Str("hold_id", req.HoldID).Msg("media billing close failed")
			writeError(w, http.StatusServiceUnavailable, "server_error", "media_billing_unavailable", "Media billing unavailable")
		}
		return
	}
	writeJSON(w, http.StatusOK, charge)
}

func (s *Service) handleCharges(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	accountID := strings.TrimSpace(q.Get("account_id"))
	if accountID == "" {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", "account_id is required")
		return
	}
	limit := 50
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 || n > billing.MaxMediaChargePage {
			writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", "limit must be an integer in [1, 200]")
			return
		}
		limit = n
	}
	var before int64
	if v := q.Get("before_charge_id"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n <= 0 {
			writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", "before_charge_id must be a positive integer")
			return
		}
		before = n
	}
	// One extra row tells whether another page exists.
	rows, err := s.store.ListMediaCharges(r.Context(), accountID, before, limit+1)
	if err != nil {
		s.cfg.Logger.Warn().Err(err).Msg("media billing list charges failed")
		writeError(w, http.StatusServiceUnavailable, "server_error", "media_billing_unavailable", "Media billing unavailable")
		return
	}
	resp := chargesResponse{Object: "list", Data: rows}
	if len(rows) > limit {
		resp.Data = rows[:limit]
		resp.HasMore = true
		resp.NextBeforeChargeID = resp.Data[limit-1].ChargeID
	}
	writeJSON(w, http.StatusOK, resp)
}

func decodeStrictJSON(r *http.Request, dst any) error {
	dec := json.NewDecoder(io.LimitReader(r.Body, maxRequestBodyBytes))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return errors.New("trailing JSON content")
	}
	return nil
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func writeError(w http.ResponseWriter, status int, typ, code, message string) {
	writeJSON(w, status, map[string]any{"error": map[string]string{"type": typ, "code": code, "message": message}})
}
