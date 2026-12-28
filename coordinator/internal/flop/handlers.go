package flop

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"path"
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
	// InternalPrefix mounts gateway-only FLOP campaign endpoints on coordinator.
	InternalPrefix = "/internal/flop/"
	maxBodyBytes   = 16 << 10

	maxTelemetryBodyBytes    = 4 << 10
	defaultTelMinerRate      = 5.0
	defaultTelMinerBurst     = 25.0
	defaultTelGlobalRate     = 25.0
	defaultTelGlobalBurst    = 75.0
	defaultTelPreverifyRate  = 50.0
	defaultTelPreverifyBurst = 100.0
	maxTelemetryMinerBuckets = 8192
)

type tokenBucketState struct {
	tokens float64
	last   time.Time
}

type keyedTelemetryLimiter struct {
	mu                                             sync.Mutex
	minerRate, minerBurst, globalRate, globalBurst float64
	preverifyRate, preverifyBurst                  float64
	global, preverify                              tokenBucketState
	globalInit, preverifyInit, ringFilled          bool
	byMiner                                        map[string]tokenBucketState
	ring                                           [maxTelemetryMinerBuckets]string
	ringCursor                                     int
}

func newKeyedTelemetryLimiter(mRate, mBurst, gRate, gBurst float64) *keyedTelemetryLimiter {
	return &keyedTelemetryLimiter{
		minerRate: mRate, minerBurst: mBurst, globalRate: gRate, globalBurst: gBurst,
		preverifyRate: defaultTelPreverifyRate, preverifyBurst: defaultTelPreverifyBurst,
		byMiner: make(map[string]tokenBucketState),
	}
}

func (l *keyedTelemetryLimiter) allowPreverify(now time.Time) bool {
	if l == nil {
		return true
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	var ok bool
	l.preverify, ok = advanceBucket(l.preverify, l.preverifyInit, l.preverifyRate, l.preverifyBurst, now)
	l.preverifyInit = true
	return ok
}

func advanceBucket(st tokenBucketState, init bool, rate, burst float64, now time.Time) (tokenBucketState, bool) {
	if rate <= 0 || burst <= 0 {
		return st, true
	}
	if !init {
		st = tokenBucketState{tokens: burst, last: now}
	} else if d := now.Sub(st.last).Seconds(); d > 0 {
		st.tokens, st.last = min(burst, st.tokens+d*rate), now
	}
	if st.tokens < 1.0 {
		return st, false
	}
	st.tokens -= 1.0
	return st, true
}

func (l *keyedTelemetryLimiter) allow(key string, now time.Time) bool {
	if l == nil {
		return true
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	cur, exists := l.byMiner[key]
	next, ok := advanceBucket(cur, exists, l.minerRate, l.minerBurst, now)
	if !ok {
		if exists {
			l.byMiner[key] = next
		}
		return false
	}
	slot := l.ringCursor
	if !exists && l.ringFilled {
		idle := -1
		for step := 0; step < 16; step++ {
			idx := (l.ringCursor + step) % maxTelemetryMinerBuckets
			if eb, has := l.byMiner[l.ring[idx]]; !has || eb.tokens+max(0, now.Sub(eb.last).Seconds())*l.minerRate >= l.minerBurst {
				idle = idx
				break
			}
		}
		if idle < 0 {
			return false // fail closed (429): never evict an active miner's rate-limit debt
		}
		slot = idle
	}
	var gOK bool
	l.global, gOK = advanceBucket(l.global, l.globalInit, l.globalRate, l.globalBurst, now)
	l.globalInit = true
	if !gOK {
		return false
	}
	if !exists {
		if l.ringFilled {
			delete(l.byMiner, l.ring[slot])
			l.ring[slot], l.ringCursor = key, (slot+1)%maxTelemetryMinerBuckets
		} else {
			l.ring[l.ringCursor] = key
			if l.ringCursor++; l.ringCursor >= maxTelemetryMinerBuckets {
				l.ringCursor, l.ringFilled = 0, true
			}
		}
	}
	l.byMiner[key] = next
	return true
}

// Handler serves /internal/flop/* on Coordinator's internal listener.
type Handler struct {
	service             *Service
	gatewayServiceToken string
	logger              zerolog.Logger

	telemetryServiceToken string
	telemetryLimiter      *keyedTelemetryLimiter
}

// NewHandler constructs an HTTP handler for /internal/flop/*.
func NewHandler(service *Service, gatewayServiceToken string, logger zerolog.Logger) *Handler {
	return &Handler{
		service:             service,
		gatewayServiceToken: gatewayServiceToken,
		logger:              logger,

		telemetryLimiter: newKeyedTelemetryLimiter(defaultTelMinerRate, defaultTelMinerBurst, defaultTelGlobalRate, defaultTelGlobalBurst),
	}
}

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
	const telPath = InternalPrefix + "bridge-telemetry"
	if path.Clean(r.URL.Path) == telPath {
		if r.URL.Path != telPath {
			writeError(w, http.StatusNotFound, "invalid_request_error", "not_found", "Unknown internal FLOP endpoint")
			return
		}
		if !IsDirectLoopbackRequest(r) {
			writeError(w, http.StatusForbidden, "permission_error", "loopback_required", "Loopback peer required")
			return
		}
		now := time.Now().UTC()
		if h.service != nil && h.service.now != nil {
			now = h.service.now().UTC()
		}
		// Valid bearer requests bypass allowPreverify completely.
		if h.telemetryServiceToken == "" || !auth.BearerTokenMatchesHeader(r.Header, h.telemetryServiceToken) {
			if h.telemetryLimiter != nil && !h.telemetryLimiter.allowPreverify(now) {
				writeError(w, http.StatusTooManyRequests, "rate_limit_error", "rate_limit_exceeded", "Rate limit exceeded")
				return
			}
			writeError(w, http.StatusUnauthorized, "authentication_error", "unauthorized", "Unauthorized")
			return
		}
		if r.Method != http.MethodPost {
			writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
			return
		}
		if h.service == nil || strings.TrimSpace(h.service.cfg.BridgeProofSecret) == "" {
			writeError(w, http.StatusServiceUnavailable, "service_unavailable", "bridge_proof_unconfigured", "Bridge proof unconfigured")
			return
		}
		h.handleBridgeTelemetry(w, r, now)
		return
	}

	if h.gatewayServiceToken == "" || auth.GatewayInternalBearerMatches(r.Header, h.gatewayServiceToken) == auth.BearerKindNone {
		writeError(w, http.StatusUnauthorized, "authentication_error", "unauthorized", "Unauthorized")
		return
	}
	if h.service == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "flop_unavailable", "FLOP campaign service unavailable")
		return
	}

	route := strings.TrimPrefix(r.URL.Path, InternalPrefix)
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

// IsDirectLoopbackRequest reports whether r arrives directly from a loopback peer without proxy headers.
func IsDirectLoopbackRequest(r *http.Request) bool {
	if r == nil {
		return false
	}
	host := strings.TrimSpace(r.RemoteAddr)
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	ip, err := netip.ParseAddr(host)
	return err == nil && ip.Unmap().IsLoopback() &&
		strings.TrimSpace(r.Header.Get("X-Forwarded-For")) == "" &&
		strings.TrimSpace(r.Header.Get("X-Real-IP")) == "" &&
		strings.TrimSpace(r.Header.Get("Forwarded")) == ""
}

func (h *Handler) handleBridgeTelemetry(w http.ResponseWriter, r *http.Request, now time.Time) {
	var req BridgeTelemetryRequest
	if !decodeStrictJSONBody(w, r, maxTelemetryBodyBytes, &req) {
		return
	}
	fail := func(err error) {
		if errors.Is(err, ErrInvalidProof) {
			writeError(w, http.StatusUnauthorized, "authentication_error", "invalid_proof", err.Error())
		} else {
			h.writeDomainError(w, err)
		}
	}
	proof, err := VerifyBridgeProof(h.service.cfg.BridgeProofSecret, req.Proof, now)
	if err != nil {
		fail(err)
		return
	}
	if proof.FlopGN > MaxBridgeTelemetryTurnFlopGN {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", "flop_gn exceeds telemetry cap")
		return
	}
	if h.telemetryLimiter != nil && !h.telemetryLimiter.allow(proof.PubkeyHex, now) {
		writeError(w, http.StatusTooManyRequests, "rate_limit_error", "rate_limit_exceeded", "Rate limit exceeded")
		return
	}
	if resp, err := h.service.RecordBridgeTelemetry(r.Context(), req); err != nil {
		fail(err)
	} else {
		writeJSON(w, http.StatusOK, resp)
	}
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
	b := bytes.TrimSpace(raw)
	if len(b) == 0 {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_json", "Request body is required")
		return false
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	var tail any
	if dec.Decode(dst) != nil || !errors.Is(dec.Decode(&tail), io.EOF) {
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
