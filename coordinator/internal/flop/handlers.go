package flop

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/augstar/macprovider-coordinator/internal/affiliateapi"
	"github.com/augstar/macprovider-coordinator/internal/auth"
	"github.com/augstar/macprovider-ss58"
	"github.com/rs/zerolog"
)

const (
	// InternalPrefix mounts gateway-only FLOP campaign endpoints on coordinator.
	InternalPrefix = "/internal/flop/"
	maxBodyBytes   = 16 << 10
)

// Handler serves /internal/flop/* protected by GatewayInternalBearerMatches.
type Handler struct {
	service             *Service
	gatewayServiceToken string
	logger              zerolog.Logger
}

// NewHandler constructs an HTTP handler for /internal/flop/* internal routes.
func NewHandler(service *Service, gatewayServiceToken string, logger zerolog.Logger) *Handler {
	return &Handler{
		service:             service,
		gatewayServiceToken: gatewayServiceToken,
		logger:              logger,
	}
}

func decodeSS58Cached(addr string) (uint16, string, error) {
	p, pub, err := ss58.DecodeSS58(addr)
	if err != nil {
		return 0, "", err
	}
	return p, ss58.CanonicalPubkeyHex(pub), nil
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if h.service == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "flop_unavailable", "FLOP campaign service unavailable")
		return
	}

	route := strings.TrimPrefix(r.URL.Path, InternalPrefix)
	if route == "bridge-telemetry" {
		if r.Method != http.MethodPost {
			writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
			return
		}
		h.handleBridgeTelemetry(w, r)
		return
	}

	if h.gatewayServiceToken == "" || auth.GatewayInternalBearerMatches(r.Header, h.gatewayServiceToken) == auth.BearerKindNone {
		writeError(w, http.StatusUnauthorized, "authentication_error", "unauthorized", "Unauthorized")
		return
	}

	switch {
	case route == "claim/challenge" && r.Method == http.MethodPost:
		h.handleChallenge(w, r)
	case route == "claim" && r.Method == http.MethodPost:
		h.handleClaim(w, r)
	case route == "opt-out" && r.Method == http.MethodPost:
		h.handleOptOut(w, r)
	case route == "profile" && r.Method == http.MethodPost:
		h.handleProfile(w, r)
	case route == "my-miners" && r.Method == http.MethodGet:
		h.handleMyMiners(w, r)
	case route == "routing-weights" && r.Method == http.MethodGet:
		h.handleRoutingWeights(w, r)
	case route == "routed-execution" && r.Method == http.MethodPost:
		h.handleRoutedExecution(w, r)
	case route == "claim/challenge", route == "claim", route == "opt-out", route == "profile", route == "my-miners", route == "routing-weights", route == "routed-execution":
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
	default:
		writeError(w, http.StatusNotFound, "invalid_request_error", "not_found", "Not found")
	}
}

func (h *Handler) handleChallenge(w http.ResponseWriter, r *http.Request) {
	var req ChallengeRequest
	if !decodeJSONBody(w, r, &req) {
		return
	}
	acctID, ghID := readIdentityHeaders(r)
	resp, err := h.service.IssueChallenge(r.Context(), req, acctID, ghID)
	if err != nil {
		h.writeDomainError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (h *Handler) handleClaim(w http.ResponseWriter, r *http.Request) {
	acctID, ghID, ok := requireIdentityHeaders(w, r)
	if !ok {
		return
	}
	var req ClaimRequest
	if !decodeJSONBody(w, r, &req) {
		return
	}
	rec, err := h.service.ClaimMiner(r.Context(), req, acctID, ghID)
	if err != nil {
		h.writeDomainError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, rec)
}

func (h *Handler) handleOptOut(w http.ResponseWriter, r *http.Request) {
	var req OptOutRequest
	if !decodeJSONBody(w, r, &req) {
		return
	}
	status, err := h.service.OptOutOrReenroll(r.Context(), req)
	if err != nil {
		h.writeDomainError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ss58_address": strings.TrimSpace(req.SS58Address),
		"status":       status,
	})
}

func (h *Handler) handleProfile(w http.ResponseWriter, r *http.Request) {
	acctID, ghID, ok := requireIdentityHeaders(w, r)
	if !ok {
		return
	}
	var req ProfileUpdateRequest
	if !decodeJSONBody(w, r, &req) {
		return
	}
	rec, err := h.service.UpdateProfile(r.Context(), req, acctID, ghID)
	if err != nil {
		h.writeDomainError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, rec)
}

func (h *Handler) handleMyMiners(w http.ResponseWriter, r *http.Request) {
	acctID, ghID, ok := requireIdentityHeaders(w, r)
	if !ok {
		return
	}
	resp, err := h.service.MyMiners(r.Context(), acctID, ghID)
	if err != nil {
		h.writeDomainError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (h *Handler) handleRoutingWeights(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, h.service.RoutingWeights())
}

func (h *Handler) handleRoutedExecution(w http.ResponseWriter, r *http.Request) {
	var req RoutedExecutionRequest
	if !decodeJSONBody(w, r, &req) {
		return
	}
	resp, err := h.service.RecordRoutedExecution(r.Context(), req)
	if err != nil {
		h.writeDomainError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (h *Handler) handleBridgeTelemetry(w http.ResponseWriter, r *http.Request) {
	var req BridgeTelemetryRequest
	if !decodeJSONBody(w, r, &req) {
		return
	}
	resp, err := h.service.RecordBridgeTelemetry(r.Context(), req)
	if err != nil {
		if auth.GatewayInternalBearerMatches(r.Header, h.gatewayServiceToken) == auth.BearerKindNone && errors.Is(err, ErrInvalidProof) {
			writeError(w, http.StatusUnauthorized, "authentication_error", "invalid_proof", err.Error())
			return
		}
		h.writeDomainError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func readIdentityHeaders(r *http.Request) (string, int64) {
	acctID := strings.TrimSpace(r.Header.Get(affiliateapi.AccountIDHeader))
	ghRaw := strings.TrimSpace(r.Header.Get(affiliateapi.GitHubUserIDHeader))
	ghID, _ := strconv.ParseInt(ghRaw, 10, 64)
	return acctID, ghID
}

func requireIdentityHeaders(w http.ResponseWriter, r *http.Request) (string, int64, bool) {
	acctID, ghID := readIdentityHeaders(r)
	if acctID == "" || ghID <= 0 {
		writeError(w, http.StatusForbidden, "permission_error", "github_identity_required", "GitHub-linked Malibu account is required to claim or manage FLOP miners")
		return "", 0, false
	}
	return acctID, ghID, true
}

func decodeJSONBody(w http.ResponseWriter, r *http.Request, dst any) bool {
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_body", "Invalid or oversized JSON body")
		return false
	}
	if len(strings.TrimSpace(string(raw))) == 0 {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_json", "Request body is required")
		return false
	}
	if err := json.Unmarshal(raw, dst); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_json", "Invalid JSON payload")
		return false
	}
	return true
}

func (h *Handler) writeDomainError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, ErrInvalidInput):
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", err.Error())
	case errors.Is(err, ErrInvalidSignature):
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_signature", "sr25519 signature verification failed")
	case errors.Is(err, ErrChallengeNotFound):
		writeError(w, http.StatusBadRequest, "invalid_request_error", "challenge_not_found", "Challenge nonce not found")
	case errors.Is(err, ErrChallengeExpired):
		writeError(w, http.StatusBadRequest, "invalid_request_error", "challenge_expired", "Challenge nonce expired")
	case errors.Is(err, ErrChallengeConsumed):
		writeError(w, http.StatusConflict, "conflict_error", "challenge_consumed", "Challenge nonce already used")
	case errors.Is(err, ErrAlreadyClaimed):
		writeError(w, http.StatusConflict, "conflict_error", "already_claimed", "Miner is already claimed by another account")
	case errors.Is(err, ErrHandleTaken):
		writeError(w, http.StatusConflict, "conflict_error", "handle_taken", "Display handle is already in use")
	case errors.Is(err, ErrClaimLimitExceeded):
		writeError(w, http.StatusConflict, "conflict_error", "claim_limit_exceeded", "Maximum 10 active miner claims per GitHub account")
	case errors.Is(err, ErrOptedOut):
		writeError(w, http.StatusConflict, "conflict_error", "miner_opted_out", "Miner has opted out; re-enroll before claiming")
	case errors.Is(err, ErrNotClaimed):
		writeError(w, http.StatusNotFound, "invalid_request_error", "not_claimed", "Miner is not claimed")
	case errors.Is(err, ErrForbidden):
		writeError(w, http.StatusForbidden, "permission_error", "forbidden", err.Error())
	case errors.Is(err, ErrBridgeProofUnconfigured):
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "bridge_proof_unconfigured", err.Error())
	case errors.Is(err, ErrInvalidProof):
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_proof", err.Error())
	case errors.Is(err, ErrProofExpired):
		writeError(w, http.StatusBadRequest, "invalid_request_error", "proof_expired", err.Error())
	case errors.Is(err, ErrProofReplayed):
		writeError(w, http.StatusConflict, "conflict_error", "proof_replayed", err.Error())
	case errors.Is(err, ErrBillingNotFound):
		writeError(w, http.StatusNotFound, "invalid_request_error", "billing_charge_not_found", err.Error())
	case errors.Is(err, ErrBillingMismatch):
		writeError(w, http.StatusBadRequest, "invalid_request_error", "billing_charge_mismatch", err.Error())
	default:
		h.logger.Warn().Err(err).Msg("flop internal request failed")
		writeError(w, http.StatusInternalServerError, "server_error", "internal_error", "Internal server error")
	}
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func writeError(w http.ResponseWriter, status int, errType, code, msg string) {
	writeJSON(w, status, map[string]any{
		"error": map[string]any{
			"type":    errType,
			"code":    code,
			"message": msg,
		},
	})
}
