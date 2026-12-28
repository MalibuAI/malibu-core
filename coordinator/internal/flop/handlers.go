package flop

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/affiliateapi"
	"github.com/augstar/macprovider-coordinator/internal/auth"
	"github.com/augstar/macprovider-ss58"
	"github.com/rs/zerolog"
)

const (
	// InternalPrefix mounts internal FLOP campaign endpoints on Coordinator's
	// private internal listener (blocked with 404 on public listeners by
	// withoutGatewayInternalRoutes in coordinator/cmd/coordinator/internal_listener.go).
	InternalPrefix = "/internal/flop/"
	maxBodyBytes   = 16 << 10
	// maxTelemetryBodyBytes bounds bridge-telemetry JSON payloads tightly (4 KiB).
	maxTelemetryBodyBytes = 4 << 10
	// defaultTelemetryRatePerSec and defaultTelemetryBurst bound write amplification
	// on POST /internal/flop/bridge-telemetry.
	defaultTelemetryRatePerSec = 25.0
	defaultTelemetryBurst      = 75.0
)

type tokenBucketLimiter struct {
	mu     sync.Mutex
	rate   float64
	burst  float64
	tokens float64
	last   time.Time
}

func newTokenBucketLimiter(rate, burst float64) *tokenBucketLimiter {
	return &tokenBucketLimiter{
		rate:   rate,
		burst:  burst,
		tokens: burst,
		last:   time.Now(),
	}
}

func (l *tokenBucketLimiter) allow(now time.Time) bool {
	if l == nil || l.rate <= 0 || l.burst <= 0 {
		return true
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if elapsed := now.Sub(l.last).Seconds(); elapsed > 0 {
		l.tokens += elapsed * l.rate
		if l.tokens > l.burst {
			l.tokens = l.burst
		}
		l.last = now
	}
	if l.tokens < 1.0 {
		return false
	}
	l.tokens -= 1.0
	return true
}

// Handler serves /internal/flop/* on Coordinator's internal listener.
// All Gateway routes require GatewayInternalBearerMatches(GatewayServiceToken).
// POST /internal/flop/bridge-telemetry is called directly over loopback by the
// least-privilege flop-bridge daemon (which holds MALIBU_FLOP_BRIDGE_PROOF_SECRET
// rather than Coordinator's master GatewayServiceToken, while Gateway's
// stripFlopHeaders strips all X-Malibu-Flop-* headers from buyer responses), so
// bridge-telemetry authenticates each request via constant-time HMAC-SHA256
// VerifyBridgeProof + 15m replay window + (channel_id, settle_tx) uniqueness +
// 4 KiB strict-schema body cap + token-bucket rate limiting.
type Handler struct {
	service             *Service
	gatewayServiceToken string
	telemetryLimiter    *tokenBucketLimiter
	logger              zerolog.Logger
}

// NewHandler constructs an HTTP handler for /internal/flop/* internal routes.
func NewHandler(service *Service, gatewayServiceToken string, logger zerolog.Logger) *Handler {
	return &Handler{
		service:             service,
		gatewayServiceToken: gatewayServiceToken,
		telemetryLimiter:    newTokenBucketLimiter(defaultTelemetryRatePerSec, defaultTelemetryBurst),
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
	route := strings.TrimPrefix(r.URL.Path, InternalPrefix)
	if route == "bridge-telemetry" {
		if h.service == nil {
			writeError(w, http.StatusServiceUnavailable, "service_unavailable", "flop_unavailable", "FLOP campaign service unavailable")
			return
		}
		if r.Method != http.MethodPost {
			writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
			return
		}
		h.handleBridgeTelemetry(w, r)
		return
	}

	// Preserve strict GatewayServiceToken check before nil-service check on all Gateway routes.
	if h.gatewayServiceToken == "" || auth.GatewayInternalBearerMatches(r.Header, h.gatewayServiceToken) == auth.BearerKindNone {
		writeError(w, http.StatusUnauthorized, "authentication_error", "unauthorized", "Unauthorized")
		return
	}
	if h.service == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "flop_unavailable", "FLOP campaign service unavailable")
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

func isLoopbackRemoteAddr(remoteAddr string) bool {
	trimmed := strings.TrimSpace(remoteAddr)
	if trimmed == "" {
		return false
	}
	host := trimmed
	if h, _, err := net.SplitHostPort(trimmed); err == nil {
		host = h
	}
	ip, err := netip.ParseAddr(host)
	return err == nil && ip.Unmap().IsLoopback()
}

func (h *Handler) handleBridgeTelemetry(w http.ResponseWriter, r *http.Request) {
	hasGatewayBearer := h.gatewayServiceToken != "" &&
		auth.GatewayInternalBearerMatches(r.Header, h.gatewayServiceToken) != auth.BearerKindNone
	if !hasGatewayBearer && !isLoopbackRemoteAddr(r.RemoteAddr) {
		writeError(w, http.StatusForbidden, "permission_error", "loopback_required", "Bridge telemetry without gateway service token requires loopback peer")
		return
	}
	var req BridgeTelemetryRequest
	if !decodeStrictJSONBody(w, r, maxTelemetryBodyBytes, &req) {
		return
	}
	// Verify the HMAC-SHA256 bridge proof BEFORE consuming rate-limit tokens so
	// unauthenticated or invalid-proof floods fail in O(1) memory without starving
	// valid flop-bridge telemetry submissions.
	if _, err := VerifyBridgeProof(h.service.cfg.BridgeProofSecret, req.Proof, h.service.now().UTC()); err != nil {
		if !hasGatewayBearer && errors.Is(err, ErrInvalidProof) {
			writeError(w, http.StatusUnauthorized, "authentication_error", "invalid_proof", err.Error())
			return
		}
		h.writeDomainError(w, err)
		return
	}
	if h.telemetryLimiter != nil && !h.telemetryLimiter.allow(time.Now()) {
		writeError(w, http.StatusTooManyRequests, "rate_limit_error", "rate_limit_exceeded", "Bridge telemetry rate limit exceeded")
		return
	}
	resp, err := h.service.RecordBridgeTelemetry(r.Context(), req)
	if err != nil {
		if !hasGatewayBearer && errors.Is(err, ErrInvalidProof) {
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

func decodeStrictJSONBody(w http.ResponseWriter, r *http.Request, limit int64, dst any) bool {
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_body", "Invalid or oversized JSON body")
		return false
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_json", "Request body is required")
		return false
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_json", "Invalid JSON payload")
		return false
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_json", "Invalid trailing JSON data")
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
