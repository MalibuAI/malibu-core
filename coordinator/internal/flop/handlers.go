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
	// per miner pubkey (plus a global ceiling) on POST /internal/flop/bridge-telemetry.
	defaultTelemetryMinerRatePerSec  = 5.0
	defaultTelemetryMinerBurst       = 25.0
	defaultTelemetryGlobalRatePerSec = 25.0
	defaultTelemetryGlobalBurst      = 75.0
	maxTelemetryMinerBuckets         = 2048
)

type tokenBucketState struct {
	tokens float64
	last   time.Time
}

type keyedTelemetryLimiter struct {
	mu          sync.Mutex
	minerRate   float64
	minerBurst  float64
	globalRate  float64
	globalBurst float64
	global      tokenBucketState
	globalInit  bool
	byMiner     map[string]tokenBucketState
	ring        [maxTelemetryMinerBuckets]string
	ringCursor  int
	ringFilled  bool
}

func newKeyedTelemetryLimiter(minerRate, minerBurst, globalRate, globalBurst float64) *keyedTelemetryLimiter {
	return &keyedTelemetryLimiter{
		minerRate:   minerRate,
		minerBurst:  minerBurst,
		globalRate:  globalRate,
		globalBurst: globalBurst,
		byMiner:     make(map[string]tokenBucketState),
	}
}

func advanceBucket(st tokenBucketState, init bool, rate, burst float64, now time.Time) (tokenBucketState, bool) {
	if rate <= 0 || burst <= 0 {
		return st, true
	}
	if !init {
		st = tokenBucketState{tokens: burst, last: now}
	} else if elapsed := now.Sub(st.last).Seconds(); elapsed > 0 {
		st.tokens += elapsed * rate
		if st.tokens > burst {
			st.tokens = burst
		}
		st.last = now
	}
	if st.tokens < 1.0 {
		return st, false
	}
	st.tokens -= 1.0
	return st, true
}

func (l *keyedTelemetryLimiter) allow(minerKey string, now time.Time) bool {
	if l == nil {
		return true
	}
	l.mu.Lock()
	defer l.mu.Unlock()

	curMiner, minerExists := l.byMiner[minerKey]
	nextMiner, minerOK := advanceBucket(curMiner, minerExists, l.minerRate, l.minerBurst, now)
	if !minerOK {
		if minerExists {
			l.byMiner[minerKey] = nextMiner
		}
		return false
	}

	nextGlobal, globalOK := advanceBucket(l.global, l.globalInit, l.globalRate, l.globalBurst, now)
	l.global = nextGlobal
	l.globalInit = true
	if !globalOK {
		return false
	}

	if !minerExists {
		// O(1) FIFO ring eviction at capacity (zero map scans under mutex).
		if l.ringFilled {
			delete(l.byMiner, l.ring[l.ringCursor])
		}
		l.ring[l.ringCursor] = minerKey
		l.ringCursor++
		if l.ringCursor >= maxTelemetryMinerBuckets {
			l.ringCursor = 0
			l.ringFilled = true
		}
	}
	l.byMiner[minerKey] = nextMiner
	return true
}

// Handler serves /internal/flop/* on Coordinator's internal listener.
//
// Trust boundary:
//   - All Gateway routes require GatewayInternalBearerMatches(GatewayServiceToken).
//   - POST /internal/flop/bridge-telemetry is called only by Malibu's own co-located
//     flop-bridge host daemon (User=flopbridge on 127.0.0.1; MALIBU_FLOP_BRIDGE_PROOF_SECRET
//     is a Malibu-internal host secret, NEVER distributed to external FLOP miners, and
//     Gateway strips all X-Malibu-Flop-* headers before buyer responses).
//   - Requests without GatewayServiceToken (or optional dedicated TelemetryServiceToken)
//     must arrive from a direct loopback TCP peer with zero reverse-proxy forwarding
//     headers (X-Forwarded-For / X-Real-IP / Forwarded), checked BEFORE method or
//     nil-service checks so external/proxied callers never probe 405/503, and must
//     carry a valid constant-time HMAC-SHA256 settlement proof.
type Handler struct {
	service               *Service
	gatewayServiceToken   string
	telemetryServiceToken string
	telemetryLimiter      *keyedTelemetryLimiter
	logger                zerolog.Logger
}

// NewHandler constructs an HTTP handler for /internal/flop/* internal routes.
func NewHandler(service *Service, gatewayServiceToken string, logger zerolog.Logger) *Handler {
	return &Handler{
		service:             service,
		gatewayServiceToken: gatewayServiceToken,
		telemetryLimiter: newKeyedTelemetryLimiter(
			defaultTelemetryMinerRatePerSec,
			defaultTelemetryMinerBurst,
			defaultTelemetryGlobalRatePerSec,
			defaultTelemetryGlobalBurst,
		),
		logger: logger,
	}
}

// WithTelemetryServiceToken configures a dedicated bearer credential scoped
// exclusively to POST /internal/flop/bridge-telemetry (wired from
// MALIBU_FLOP_TELEMETRY_TOKEN in setupFlopService / withFlopCampaign). When
// configured (non-empty), POST /internal/flop/bridge-telemetry MANDATES this
// bearer token (or GatewayServiceToken) on every request — even from 127.0.0.1 —
// defending against co-located local proxies that forward to loopback.
func (h *Handler) WithTelemetryServiceToken(token string) *Handler {
	h.telemetryServiceToken = strings.TrimSpace(token)
	return h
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
		// Enforce bearer/transport trust boundary BEFORE method or nil-service checks
		// so unauthenticated callers cannot probe 405/503:
		//   1. When dedicated TelemetryServiceToken is configured, bearer auth is MANDATORY
		//      (rejecting bearer-less requests with 401 even over 127.0.0.1 behind a local proxy).
		//   2. When TelemetryServiceToken is unset, require either GatewayServiceToken OR
		//      a direct loopback TCP peer with zero reverse-proxy headers.
		hasAuthorizedBearer := h.hasTelemetryBearer(r.Header)
		if h.telemetryServiceToken != "" && !hasAuthorizedBearer {
			writeError(w, http.StatusUnauthorized, "authentication_error", "unauthorized", "Unauthorized")
			return
		}
		if !hasAuthorizedBearer && !isDirectLoopbackRequest(r) {
			writeError(w, http.StatusForbidden, "permission_error", "loopback_required", "Bridge telemetry without service token requires direct loopback peer")
			return
		}
		if r.Method != http.MethodPost {
			writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
			return
		}
		if h.service == nil {
			writeError(w, http.StatusServiceUnavailable, "service_unavailable", "flop_unavailable", "FLOP campaign service unavailable")
			return
		}
		h.handleBridgeTelemetry(w, r, hasAuthorizedBearer)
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

func (h *Handler) hasTelemetryBearer(headers http.Header) bool {
	if h.gatewayServiceToken != "" && auth.GatewayInternalBearerMatches(headers, h.gatewayServiceToken) != auth.BearerKindNone {
		return true
	}
	if h.telemetryServiceToken != "" && auth.BearerTokenMatchesHeader(headers, h.telemetryServiceToken) {
		return true
	}
	return false
}

// isDirectLoopbackRequest verifies both that the TCP peer is loopback (127.0.0.1 / ::1)
// and that no reverse-proxy forwarding headers are present (preventing local reverse
// proxies or port-forwards that stamp X-Forwarded-For / X-Real-IP / Forwarded from
// satisfying the loopback boundary).
func isDirectLoopbackRequest(r *http.Request) bool {
	if r == nil || !isLoopbackRemoteAddr(r.RemoteAddr) {
		return false
	}
	for _, hdr := range []string{"X-Forwarded-For", "X-Real-IP", "Forwarded"} {
		if strings.TrimSpace(r.Header.Get(hdr)) != "" {
			return false
		}
	}
	return true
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

func (h *Handler) handleBridgeTelemetry(w http.ResponseWriter, r *http.Request, hasAuthorizedBearer bool) {
	var req BridgeTelemetryRequest
	if !decodeStrictJSONBody(w, r, maxTelemetryBodyBytes, &req) {
		return
	}
	now := h.service.now().UTC()
	// Verify the HMAC-SHA256 bridge proof BEFORE consuming rate-limit tokens so
	// unauthenticated or invalid-proof floods fail in O(1) memory without starving
	// valid flop-bridge telemetry submissions.
	proof, err := VerifyBridgeProof(h.service.cfg.BridgeProofSecret, req.Proof, now)
	if err != nil {
		if !hasAuthorizedBearer && errors.Is(err, ErrInvalidProof) {
			writeError(w, http.StatusUnauthorized, "authentication_error", "invalid_proof", err.Error())
			return
		}
		h.writeDomainError(w, err)
		return
	}
	if h.telemetryLimiter != nil && !h.telemetryLimiter.allow(proof.PubkeyHex, now) {
		writeError(w, http.StatusTooManyRequests, "rate_limit_error", "rate_limit_exceeded", "Bridge telemetry rate limit exceeded")
		return
	}
	resp, err := h.service.RecordBridgeTelemetry(r.Context(), req)
	if err != nil {
		if !hasAuthorizedBearer && errors.Is(err, ErrInvalidProof) {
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
