package router

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/augstar/macprovider-gateway/internal/auth"
	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/storage"
	"github.com/augstar/macprovider-gateway/internal/storage/sqlite"
)

// Reseller Provisioning API (Phase 1 PoC).
const (
	errCodeChildKeyForbidden        = "child_key_forbidden"
	errCodeProvisioningKeyForbidden = "provisioning_key_forbidden"
	errCodeProvisioningIPForbidden  = "provisioning_ip_forbidden"
	errCodeAPIKeySuspended          = "api_key_suspended"
	errCodeOperatorSuspended        = "operator_suspended"
	errCodeIdempotencyRequired      = "idempotency_key_required"
	errCodeIdempotencyConflict      = "idempotency_conflict"
	errCodeExternalIDConflict       = "external_id_conflict"

	defaultResellerChildRPM         = 60
	defaultResellerChildConcurrency = 5
	maxResellerExternalIDLen        = 128
	maxResellerIdempotencyKeyLen    = 128
	resellerCreateBodyLimit         = 8 << 10
	resellerTopUpBodyLimit          = 2 << 10
	resellerKeysPageDefault         = 50
	resellerKeysPageMax             = 200
)

type resellerStore interface {
	CreateResellerKeyAtomic(ctx context.Context, p storage.ResellerKeyCreateParams, now time.Time) error
	GetAPIKeyByIDForAccount(ctx context.Context, accountID, keyID string) (storage.APIKeySummary, error)
	ListAPIKeysPaginated(ctx context.Context, accountID, cursor string, limit int, keyKind, externalID, status string) ([]storage.APIKeySummary, string, error)
	SetAPIKeySuspendedForAccount(ctx context.Context, accountID, keyID string, suspended bool, actor, requestID string, now time.Time) (storage.APIKeySummary, error)
	SuspendAllResellerChildren(ctx context.Context, accountID, actor, requestID string, now time.Time) (int64, error)
	GetResellerIdempotency(ctx context.Context, accountID, operation, idempotencyKey string) (storage.IdempotencyRecord, bool, error)
	SaveResellerIdempotency(ctx context.Context, rec storage.IdempotencyRecord) error
}

type resellerChildCtxKey struct{}
type resellerProvisioningCtxKey struct{}

func withResellerChildKey(ctx context.Context) context.Context {
	return context.WithValue(ctx, resellerChildCtxKey{}, true)
}

func isResellerChildRequest(ctx context.Context) bool {
	v, _ := ctx.Value(resellerChildCtxKey{}).(bool)
	return v
}

func withResellerProvisioningKey(ctx context.Context) context.Context {
	return context.WithValue(ctx, resellerProvisioningCtxKey{}, true)
}

func isResellerProvisioningRequest(ctx context.Context) bool {
	v, _ := ctx.Value(resellerProvisioningCtxKey{}).(bool)
	return v
}

func isResellerChildBearer(ctx context.Context, meta *storage.ResellerKeyMeta) bool {
	return isResellerChildRequest(ctx) || (meta != nil && meta.KeyKind == storage.KeyKindResellerChild)
}

func isResellerProvisioningBearer(ctx context.Context, meta *storage.ResellerKeyMeta) bool {
	return isResellerProvisioningRequest(ctx) || (meta != nil && meta.KeyKind == storage.KeyKindResellerProvisioning)
}

// credentialPrefixPresent checks only credential-bearing headers and auth query
// parameters so benign inputs like ?external_id=mp_subkey1-foo never trigger
// false-positive route refusals or context downgrades.
func credentialPrefixPresent(r *http.Request, prefix string) bool {
	for _, hdr := range []string{"Authorization", "X-Api-Key", "Cookie", "Sec-WebSocket-Protocol"} {
		for _, v := range r.Header.Values(hdr) {
			if strings.Contains(v, prefix) {
				return true
			}
		}
	}
	if raw := r.URL.RawQuery; raw != "" {
		q, _ := url.ParseQuery(raw)
		for _, key := range []string{"api_key", "key", "token", "access_token", "authorization"} {
			for _, v := range q[key] {
				if strings.Contains(v, prefix) {
					return true
				}
			}
		}
	}
	return false
}

func resellerChildCredentialPresent(r *http.Request) bool {
	return credentialPrefixPresent(r, auth.ResellerChildKeyPrefix)
}

func resellerProvisioningCredentialPresent(r *http.Request) bool {
	return credentialPrefixPresent(r, auth.ResellerProvisioningKeyPrefix)
}

// resellerChildRouteAllowed is the strict fail-closed allowlist for
// mp_subkey1... (reseller_child) keys. Everything else returns 403.
func resellerChildRouteAllowed(method, path string) bool {
	switch {
	case method == http.MethodPost && (path == "/v1/chat/completions" || path == "/v1/messages" || path == "/v1/messages/count_tokens" || path == "/v1/responses"):
		return true
	case method == http.MethodGet && path == "/v1/models":
		return true
	default:
		return false
	}
}

// resellerProvisioningRouteAllowed is the strict fail-closed allowlist for
// mp_prov1... (reseller_provisioning) keys: /v1/keys* and read-only GET /v1/balance.
func resellerProvisioningRouteAllowed(method, path string) bool {
	if method == http.MethodGet && path == "/v1/balance" {
		return true
	}
	if path == "/v1/keys" {
		return method == http.MethodGet || method == http.MethodPost
	}
	if strings.HasPrefix(path, "/v1/keys/") {
		rest := strings.TrimPrefix(path, "/v1/keys/")
		parts := strings.Split(rest, "/")
		if len(parts) == 1 && parts[0] != "" {
			return method == http.MethodGet || method == http.MethodPatch
		}
		if len(parts) == 2 && parts[0] != "" && (parts[1] == "topup" || parts[1] == "revoke") {
			return method == http.MethodPost
		}
	}
	return false
}

func writeChildKeyForbidden(w http.ResponseWriter, msg string) {
	writeError(w, http.StatusForbidden, "permission_error", errCodeChildKeyForbidden, msg)
}

func writeProvisioningKeyForbidden(w http.ResponseWriter, msg string) {
	writeError(w, http.StatusForbidden, "permission_error", errCodeProvisioningKeyForbidden, msg)
}

// refuseResellerChildRoute runs in middleware right beside refuseGatedRoute.
func (s *Server) refuseResellerChildRoute(w http.ResponseWriter, r *http.Request) (*http.Request, bool) {
	if !resellerChildCredentialPresent(r) {
		return r, true
	}
	if !resellerChildRouteAllowed(r.Method, r.URL.Path) {
		writeChildKeyForbidden(w, "This key can only be used for paid inference endpoints and GET /v1/models")
		return r, false
	}
	return r.WithContext(withResellerChildKey(r.Context())), true
}

// refuseResellerProvisioningRoute runs in middleware right beside refuseGatedRoute.
func (s *Server) refuseResellerProvisioningRoute(w http.ResponseWriter, r *http.Request) (*http.Request, bool) {
	if !resellerProvisioningCredentialPresent(r) {
		return r, true
	}
	if !resellerProvisioningRouteAllowed(r.Method, r.URL.Path) {
		writeProvisioningKeyForbidden(w, "This provisioning key can only access /v1/keys* and read-only GET /v1/balance")
		return r, false
	}
	return r.WithContext(withResellerProvisioningKey(r.Context())), true
}

func clientIPAllowed(clientIP string, allowlist []string) bool {
	if len(allowlist) == 0 {
		return true
	}
	addr, err := netip.ParseAddr(strings.TrimSpace(clientIP))
	if err != nil {
		if host, _, splitErr := net.SplitHostPort(clientIP); splitErr == nil {
			addr, err = netip.ParseAddr(host)
		}
		if err != nil {
			return false
		}
	}
	for _, entry := range allowlist {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		if pfx, perr := netip.ParsePrefix(entry); perr == nil {
			if pfx.Contains(addr) {
				return true
			}
			continue
		}
		if ip, ierr := netip.ParseAddr(entry); ierr == nil && ip == addr {
			return true
		}
	}
	return false
}

// keyRateWindow tracks a bounded per-key sliding 1-minute request window in
// memory (per gateway instance, matching gatedConcurrency under SPEC-006's
// single-gateway topology).
const maxKeyRateWindowEntries = 8192

type keyRateWindow struct {
	mu        sync.Mutex
	entries   map[string][]time.Time
	lastSweep time.Time
}

func (l *keyRateWindow) allow(keyID string, rpm int, now time.Time) bool {
	if rpm <= 0 {
		rpm = defaultResellerChildRPM
	}
	cutoff := now.Add(-time.Minute)
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.entries == nil {
		l.entries = make(map[string][]time.Time)
	}
	// Throttled sweep avoids O(N^2) work under high key cardinality.
	if len(l.entries) >= maxKeyRateWindowEntries && (l.lastSweep.IsZero() || now.Sub(l.lastSweep) >= 15*time.Second) {
		l.lastSweep = now
		for k, ts := range l.entries {
			if len(ts) == 0 || ts[len(ts)-1].Before(cutoff) {
				delete(l.entries, k)
			}
		}
	}
	ts := l.entries[keyID]
	if ts == nil && len(l.entries) >= maxKeyRateWindowEntries {
		// Fail closed against unbounded memory growth past the hard cap.
		return false
	}
	keep := 0
	for keep < len(ts) && ts[keep].Before(cutoff) {
		keep++
	}
	if keep > 0 {
		ts = ts[keep:]
	}
	if len(ts) >= rpm {
		l.entries[keyID] = ts
		return false
	}
	l.entries[keyID] = append(ts, now)
	return true
}

// keyConcurrencyLimiter bounds concurrent in-flight inference requests per child key.
type keyConcurrencyLimiter struct {
	mu     sync.Mutex
	active map[string]int
}

func (g *keyConcurrencyLimiter) acquire(keyID string, limit int) (func(), bool) {
	if limit <= 0 {
		limit = defaultResellerChildConcurrency
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.active == nil {
		g.active = make(map[string]int)
	}
	if g.active[keyID] >= limit {
		return nil, false
	}
	g.active[keyID]++
	var once sync.Once
	return func() {
		once.Do(func() {
			g.mu.Lock()
			defer g.mu.Unlock()
			if g.active[keyID] <= 1 {
				delete(g.active, keyID)
				return
			}
			g.active[keyID]--
		})
	}, true
}

func (s *Server) admitResellerChildLimits(w http.ResponseWriter, keyID string, meta *storage.ResellerKeyMeta) (func(), bool) {
	if keyID == "" {
		return func() {}, true
	}
	rpm := defaultResellerChildRPM
	conc := defaultResellerChildConcurrency
	if meta != nil {
		if meta.RPMLimit > 0 {
			rpm = meta.RPMLimit
		}
		if meta.ConcurrencyLimit > 0 {
			conc = meta.ConcurrencyLimit
		}
	}
	if !s.keyChatStartLimits.allow(keyID, rpm, s.now()) {
		w.Header().Set("Retry-After", "60")
		writeError(w, http.StatusTooManyRequests, "rate_limit_exceeded", "child_key_rate_limited", "API key rate limit exceeded; retry shortly")
		return nil, false
	}
	release, ok := s.keyConcurrency.acquire(keyID, conc)
	if !ok {
		writeError(w, http.StatusTooManyRequests, "rate_limit_exceeded", "child_key_concurrency_limit", "Too many concurrent requests for this API key; retry when one finishes")
		return nil, false
	}
	return release, true
}

// isResellerChildBlockedModel reports whether model is forbidden for a reseller
// child key (free-access models or "-free" SKUs).
func (s *Server) isResellerChildBlockedModel(model string) bool {
	if s.isFreeAccessModelID(model) {
		return true
	}
	return routedOfflineFreeSKU(model, config.NormalizeModelKey(model))
}

// filterModelsPayloadForResellerChild removes free SKUs and intersects with
// allowedModels (if non-empty) so GET /v1/models only shows paid models the
// child key is allowed to call.
func (s *Server) filterModelsPayloadForResellerChild(payload []byte, allowedModels []string, pol *RuntimePolicy) []byte {
	var doc map[string]any
	if err := json.Unmarshal(payload, &doc); err != nil {
		return payload
	}
	rawData, ok := doc["data"].([]any)
	if !ok {
		return payload
	}
	filtered := make([]any, 0, len(rawData))
	for _, item := range rawData {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		id, _ := m["id"].(string)
		if id == "" || s.isResellerChildBlockedModel(id) {
			continue
		}
		if len(allowedModels) > 0 && !keyModelAllowedWithPolicy(allowedModels, id, pol) {
			continue
		}
		filtered = append(filtered, m)
	}
	doc["data"] = filtered
	out, err := json.Marshal(doc)
	if err != nil {
		return payload
	}
	return out
}

func requestPayloadHash(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func requireIdempotencyKeyHeader(w http.ResponseWriter, r *http.Request) (string, bool) {
	key := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	if key == "" || len(key) > maxResellerIdempotencyKeyLen || strings.ContainsAny(key, "\r\n\t ") {
		writeError(w, http.StatusBadRequest, "invalid_request_error", errCodeIdempotencyRequired, "Idempotency-Key header is required (1 to 128 non-whitespace characters)")
		return "", false
	}
	return key, true
}

func replayIdempotencyResponse(w http.ResponseWriter, rec storage.IdempotencyRecord, reqHash string) bool {
	setNoStoreHeaders(w.Header())
	if rec.RequestHash != reqHash {
		writeError(w, http.StatusConflict, "invalid_request_error", errCodeIdempotencyConflict, "Idempotency-Key was already used with a different request payload")
		return true
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Idempotency-Replayed", "true")
	w.WriteHeader(rec.ResponseStatus)
	_, _ = w.Write([]byte(rec.ResponseBodyJSON))
	return true
}

type coordinatorResellerStatus struct {
	Approved           bool   `json:"approved"`
	AccountID          string `json:"account_id"`
	Status             string `json:"status"`
	MaxActiveChildKeys int    `json:"max_active_child_keys"`
	DefaultRPM         int    `json:"default_rpm_limit"`
	DefaultConcurrency int    `json:"default_concurrency_limit"`
	CardsBlocked       bool   `json:"cards_blocked"`
}

func (s *Server) fetchResellerStatus(ctx context.Context, accountID, reqID string) (coordinatorResellerStatus, error) {
	status, payload, err := s.callKeyBudgets(ctx, http.MethodGet, "reseller-status", accountID, reqID, nil)
	if err != nil {
		return coordinatorResellerStatus{}, err
	}
	if status == http.StatusNotFound {
		return coordinatorResellerStatus{Approved: false}, nil
	}
	if status != http.StatusOK {
		return coordinatorResellerStatus{}, errors.New("reseller status unavailable")
	}
	var out coordinatorResellerStatus
	if err := json.Unmarshal(payload, &out); err != nil {
		return coordinatorResellerStatus{}, err
	}
	return out, nil
}

func (s *Server) handleCreateChildKey(w http.ResponseWriter, r *http.Request) {
	validation, meta, ok := s.requireBearerWithMeta(w, r)
	if !ok {
		return
	}
	if meta.KeyKind == storage.KeyKindResellerChild {
		writeChildKeyForbidden(w, "Child keys cannot create keys")
		return
	}
	if s.callerIsBudgetLockedForMutation(w, r, validation, meta) {
		return
	}
	rs, ok := s.store.(resellerStore)
	if !ok {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "reseller_unavailable", "Key provisioning store unavailable")
		return
	}
	idemKey, ok := requireIdempotencyKeyHeader(w, r)
	if !ok {
		return
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, resellerCreateBodyLimit))
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		writeError(w, http.StatusRequestEntityTooLarge, "invalid_request_error", "request_too_large", "Request body too large")
		return
	}
	if err != nil {
		writeRequestBodyReadError(w, err)
		return
	}
	reqHash := requestPayloadHash(raw)
	if existing, found, gerr := rs.GetResellerIdempotency(r.Context(), validation.AccountID, "create_child_key", idemKey); gerr != nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "storage_unavailable", "Could not verify idempotency key")
		return
	} else if found && (existing.ExpiresAt.IsZero() || !s.now().UTC().After(existing.ExpiresAt)) {
		replayIdempotencyResponse(w, existing, reqHash)
		return
	}

	var req struct {
		ExternalID       string   `json:"external_id"`
		BudgetCredits    *int64   `json:"budget_credits"`
		AllowedModels    []string `json:"allowed_models"`
		RPMLimit         int      `json:"rpm_limit"`
		ConcurrencyLimit int      `json:"concurrency_limit"`
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil || dec.More() {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request_body", "Invalid create key request body")
		return
	}
	req.ExternalID = strings.TrimSpace(req.ExternalID)
	if len(req.ExternalID) > maxResellerExternalIDLen || strings.ContainsAny(req.ExternalID, "\r\n\t") {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_external_id", "external_id must be at most 128 characters")
		return
	}
	if req.BudgetCredits != nil && (*req.BudgetCredits < 0 || *req.BudgetCredits > maxKeyBudgetCredits) {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_budget", "budget_credits must be between 0 and 1000000000000000")
		return
	}
	if len(req.AllowedModels) > maxKeyAllowedModels {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_allowed_models", "allowed_models must contain at most 50 model IDs")
		return
	}
	canonModels := []string{}
	if len(req.AllowedModels) > 0 {
		seen := make(map[string]struct{}, len(req.AllowedModels))
		for _, m := range req.AllowedModels {
			trimmed := strings.TrimSpace(m)
			if trimmed == "" || len(trimmed) > maxKeyAllowedModelLen {
				writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_allowed_models", "allowed_models entries must be non-empty up to 256 chars")
				return
			}
			if s.isResellerChildBlockedModel(trimmed) {
				writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_allowed_models", "Free-tier models are not allowed on this child key")
				return
			}
			norm := s.policy().NormalizeModelKey(trimmed)
			if norm == "" {
				writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_allowed_models", "allowed_models contains an invalid model ID")
				return
			}
			if _, dup := seen[norm]; dup {
				continue
			}
			seen[norm] = struct{}{}
			if pub := config.PublicModelIDFor(trimmed); pub != "" {
				canonModels = append(canonModels, pub)
			} else {
				canonModels = append(canonModels, norm)
			}
		}
		sort.Strings(canonModels)
	}

	if req.RPMLimit < 0 || req.ConcurrencyLimit < 0 {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_limits", "rpm_limit and concurrency_limit must be non-negative")
		return
	}
	// Verify account is an approved active reseller in coordinator.
	resellerStatus, err := s.fetchResellerStatus(r.Context(), validation.AccountID, requestID(r))
	if err != nil {
		writeKeyBudgetsUnavailable(w)
		return
	}
	if !resellerStatus.Approved {
		writeError(w, http.StatusForbidden, "permission_error", "reseller_not_approved", "This account is not approved for child-key provisioning")
		return
	}

	rpm := resellerStatus.DefaultRPM
	if rpm <= 0 {
		rpm = defaultResellerChildRPM
	}
	if req.RPMLimit > 0 && req.RPMLimit < rpm {
		rpm = req.RPMLimit
	}
	conc := resellerStatus.DefaultConcurrency
	if conc <= 0 {
		conc = defaultResellerChildConcurrency
	}
	if req.ConcurrencyLimit > 0 && req.ConcurrencyLimit < conc {
		conc = req.ConcurrencyLimit
	}

	unlock, locked := lockKeyManagement(r.Context(), validation.AccountID)
	if !locked {
		writeKeyBudgetsUnavailable(w)
		return
	}
	defer unlock()
	// Re-check idempotency under account lock so concurrent retries with the
	// same Idempotency-Key cannot mint duplicate child keys.
	if existing, found, gerr := rs.GetResellerIdempotency(r.Context(), validation.AccountID, "create_child_key", idemKey); gerr != nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "storage_unavailable", "Could not verify idempotency key")
		return
	} else if found && (existing.ExpiresAt.IsZero() || !s.now().UTC().After(existing.ExpiresAt)) {
		replayIdempotencyResponse(w, existing, reqHash)
		return
	}

	fullKey, keyRec, err := s.keyMgr.GenerateResellerChild(validation.AccountID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "server_error", "api_key_issuance_failed", "Could not issue child API key")
		return
	}
	// Start suspended ('init') so a crash or failed rollback before the
	// coordinator policy commits can never leave an active unbudgeted key.
	keyRec.Status = "suspended"
	keyRec.ExternalID = req.ExternalID
	keyRec.RPMLimit = rpm
	keyRec.ConcurrencyLimit = conc

	// Record local init key under account lock (held until idempotency record
	// is saved so concurrent retries replay deterministically).
	now := s.now().UTC()
	if err := rs.CreateResellerKeyAtomic(r.Context(), storage.ResellerKeyCreateParams{
		Key:                keyRec,
		AllowedModels:      canonModels,
		DefaultTrustTier:   trustTierStandard,
		Actor:              meta.KeyKind,
		RequestID:          requestID(r),
		MaxActiveChildKeys: resellerStatus.MaxActiveChildKeys,
		MintLimitPerMinute: sqlite.DefaultResellerMintPerMinute,
		MintLimitPerDay:    sqlite.DefaultResellerMintPerDay,
	}, now); err != nil {
		switch {
		case errors.Is(err, sqlite.ErrExternalIDConflict):
			writeError(w, http.StatusConflict, "invalid_request_error", errCodeExternalIDConflict, "An active or suspended key with this external_id already exists")
		case errors.Is(err, sqlite.ErrResellerKeyCapReached):
			writeError(w, http.StatusConflict, "invalid_request_error", "reseller_key_cap_reached", "Active child key cap reached")
		case errors.Is(err, sqlite.ErrResellerMintRateLimit):
			w.Header().Set("Retry-After", "60")
			writeError(w, http.StatusTooManyRequests, "rate_limit_exceeded", "reseller_mint_rate_limited", "Child key mint rate limit exceeded; retry shortly")
		default:
			writeError(w, http.StatusInternalServerError, "server_error", "api_key_issuance_failed", "Could not persist child API key")
		}
		return
	}

	// Initialize authoritative coordinator key-budget row with is_reseller_child=true.
	initBody := map[string]any{
		"is_reseller_child": true,
		"allowed_models":    canonModels,
	}
	if req.BudgetCredits != nil {
		initBody["budget_credits"] = *req.BudgetCredits
	}
	encodedInit, _ := json.Marshal(initBody)
	initCtx := context.WithoutCancel(r.Context())
	status, payload, callErr := s.callKeyBudgets(initCtx, http.MethodPut, "key-budgets/"+keyRec.KeyID, validation.AccountID, requestID(r), encodedInit)
	var coordBudget coordinatorKeyBudget
	if callErr != nil || status != http.StatusOK || json.Unmarshal(payload, &coordBudget) != nil || coordBudget.KeyID != keyRec.KeyID || !coordBudget.IsResellerChild {
		// Fail closed: revoke the suspended key and log loudly on rollback error.
		if rerr := s.store.RevokeAPIKeyForAccount(initCtx, validation.AccountID, keyRec.KeyID, "reseller_init_rollback", requestID(r)); rerr != nil {
			slog.Error("reseller child key rollback revoke failed", "reseller_account_id", validation.AccountID, "child_key_id", keyRec.KeyID, "error", rerr)
		}
		writeKeyBudgetsUnavailable(w)
		return
	}
	// Activate only after coordinator confirmed is_reseller_child=true.
	if _, actErr := rs.SetAPIKeySuspendedForAccount(initCtx, validation.AccountID, keyRec.KeyID, false, "init_complete", requestID(r), now); actErr != nil {
		if rerr := s.store.RevokeAPIKeyForAccount(initCtx, validation.AccountID, keyRec.KeyID, "reseller_init_rollback", requestID(r)); rerr != nil {
			slog.Error("reseller child key activation rollback failed", "reseller_account_id", validation.AccountID, "child_key_id", keyRec.KeyID, "error", rerr)
		}
		writeError(w, http.StatusInternalServerError, "server_error", "api_key_issuance_failed", "Could not activate child API key")
		return
	}

	respBody := map[string]any{
		"key_id":            keyRec.KeyID,
		"api_key":           fullKey,
		"key_prefix":        keyRec.KeyHashPrefix,
		"key_kind":          keyRec.KeyKind,
		"status":            "active",
		"external_id":       keyRec.ExternalID,
		"budget_credits":    coordBudget.BudgetCredits,
		"spent_credits":     coordBudget.SpentCredits,
		"budget_interval":   cmpOr(coordBudget.BudgetInterval, "none"),
		"allowed_models":    nonNilStrings(canonModels),
		"rpm_limit":         rpm,
		"concurrency_limit": conc,
		"created_at":        keyRec.CreatedAt.UTC().Format(time.RFC3339Nano),
	}
	// NEVER persist plaintext api_key secrets in reseller_idempotency_keys.
	replayBody := make(map[string]any, len(respBody))
	for k, v := range respBody {
		if k == "api_key" {
			continue
		}
		replayBody[k] = v
	}
	replayBody["api_key_redacted"] = true
	replayJSON, _ := json.Marshal(replayBody)
	if saveErr := rs.SaveResellerIdempotency(initCtx, storage.IdempotencyRecord{
		AccountID:        validation.AccountID,
		Operation:        "create_child_key",
		IdempotencyKey:   idemKey,
		RequestHash:      reqHash,
		ResponseStatus:   http.StatusCreated,
		ResponseBodyJSON: string(replayJSON),
		CreatedAt:        now,
		ExpiresAt:        now.Add(sqlite.DefaultIdempotencyTTL),
	}); errors.Is(saveErr, sqlite.ErrIdempotencyConflict) {
		if rerr := s.store.RevokeAPIKeyForAccount(initCtx, validation.AccountID, keyRec.KeyID, "reseller_idempotency_rollback", requestID(r)); rerr != nil {
			slog.Error("reseller child key idempotency rollback failed", "reseller_account_id", validation.AccountID, "child_key_id", keyRec.KeyID, "error", rerr)
		}
		writeError(w, http.StatusConflict, "invalid_request_error", errCodeIdempotencyConflict, "Idempotency-Key was already used with a different request payload")
		return
	} else if saveErr != nil {
		slog.Error("reseller child key idempotency save failed", "reseller_account_id", validation.AccountID, "child_key_id", keyRec.KeyID, "error", saveErr)
	}
	respJSON, _ := json.Marshal(respBody)
	slog.Info("reseller child key created",
		"reseller_account_id", validation.AccountID,
		"child_key_id", keyRec.KeyID,
		"external_id", keyRec.ExternalID,
		"rpm_limit", rpm,
		"concurrency_limit", conc,
	)
	setNoStoreHeaders(w.Header())
	writeJSONRawBytes(w, http.StatusCreated, respJSON)
}

func (s *Server) handleGetKey(w http.ResponseWriter, r *http.Request, keyID string) {
	validation, meta, ok := s.requireBearerWithMeta(w, r)
	if !ok {
		return
	}
	if unescaped, err := url.PathUnescape(keyID); err != nil || unescaped != keyID {
		writeError(w, http.StatusNotFound, "invalid_request_error", "api_key_not_found", "API key not found")
		return
	}
	rs, ok := s.store.(resellerStore)
	if !ok {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "reseller_unavailable", "Key lookup unavailable")
		return
	}
	key, err := rs.GetAPIKeyByIDForAccount(r.Context(), validation.AccountID, keyID)
	if errors.Is(err, storage.ErrNotFound) {
		writeError(w, http.StatusNotFound, "invalid_request_error", "api_key_not_found", "API key not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "server_error", "api_key_lookup_failed", "Could not load API key")
		return
	}
	if meta.KeyKind == storage.KeyKindResellerProvisioning && key.KeyKind != storage.KeyKindResellerChild {
		writeProvisioningKeyForbidden(w, "Provisioning keys can only inspect child keys")
		return
	}
	b, berr := s.keyBudgetFor(r.Context(), validation.AccountID, keyID, requestID(r))
	out := map[string]any{
		"key_id":            key.KeyID,
		"key_prefix":        key.KeyHashPrefix,
		"status":            key.Status,
		"key_kind":          cmpOr(key.KeyKind, storage.KeyKindStandard),
		"external_id":       key.ExternalID,
		"rpm_limit":         key.RPMLimit,
		"concurrency_limit": key.ConcurrencyLimit,
		"created_at":        key.CreatedAt.UTC().Format(time.RFC3339Nano),
		"current":           key.KeyID == validation.KeyID,
	}
	if !key.RevokedAt.IsZero() {
		out["revoked_at"] = key.RevokedAt.UTC().Format(time.RFC3339Nano)
	}
	if !key.SuspendedAt.IsZero() {
		out["suspended_at"] = key.SuspendedAt.UTC().Format(time.RFC3339Nano)
	}
	if berr == nil {
		locked := meta.KeyKind == storage.KeyKindResellerChild || meta.KeyKind == storage.KeyKindResellerProvisioning
		for k, v := range keyBudgetPublicFields(b, locked) {
			if k != "key_id" {
				out[k] = v
			}
		}
		out["budgets_available"] = true
	} else {
		out["budgets_available"] = false
	}
	setNoStoreHeaders(w.Header())
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleTopUpChildKey(w http.ResponseWriter, r *http.Request, keyID string) {
	validation, meta, ok := s.requireBearerWithMeta(w, r)
	if !ok {
		return
	}
	if meta.KeyKind == storage.KeyKindResellerChild {
		writeChildKeyForbidden(w, "Child keys cannot top up budgets")
		return
	}
	if s.callerIsBudgetLockedForMutation(w, r, validation, meta) {
		return
	}
	rs, ok := s.store.(resellerStore)
	if !ok {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "reseller_unavailable", "Key provisioning store unavailable")
		return
	}
	idemKey, ok := requireIdempotencyKeyHeader(w, r)
	if !ok {
		return
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, resellerTopUpBodyLimit))
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		writeError(w, http.StatusRequestEntityTooLarge, "invalid_request_error", "request_too_large", "Request body too large")
		return
	}
	if err != nil {
		writeRequestBodyReadError(w, err)
		return
	}
	reqHash := requestPayloadHash(append([]byte(keyID+"\n"), raw...))
	if existing, found, gerr := rs.GetResellerIdempotency(r.Context(), validation.AccountID, "topup_child_key", idemKey); gerr != nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "storage_unavailable", "Could not verify idempotency key")
		return
	} else if found && (existing.ExpiresAt.IsZero() || !s.now().UTC().After(existing.ExpiresAt)) {
		replayIdempotencyResponse(w, existing, reqHash)
		return
	}

	var req struct {
		DeltaCredits int64 `json:"delta_credits"`
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil || dec.More() || req.DeltaCredits <= 0 || req.DeltaCredits > maxKeyBudgetCredits {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_delta", "delta_credits must be a positive integer up to 1000000000000000")
		return
	}

	// Gate top-ups on active reseller allowlist status.
	resellerStatus, err := s.fetchResellerStatus(r.Context(), validation.AccountID, requestID(r))
	if err != nil {
		writeKeyBudgetsUnavailable(w)
		return
	}
	if !resellerStatus.Approved {
		writeError(w, http.StatusForbidden, "permission_error", "reseller_not_approved", "This account is not approved for child-key top-ups")
		return
	}

	unlock, locked := lockKeyManagement(r.Context(), validation.AccountID)
	if !locked {
		writeKeyBudgetsUnavailable(w)
		return
	}
	if existing, found, gerr := rs.GetResellerIdempotency(r.Context(), validation.AccountID, "topup_child_key", idemKey); gerr != nil {
		unlock()
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "storage_unavailable", "Could not verify idempotency key")
		return
	} else if found && (existing.ExpiresAt.IsZero() || !s.now().UTC().After(existing.ExpiresAt)) {
		unlock()
		replayIdempotencyResponse(w, existing, reqHash)
		return
	}
	// Re-read key status under the lock so concurrent revoke wins cleanly.
	key, err := rs.GetAPIKeyByIDForAccount(r.Context(), validation.AccountID, keyID)
	if errors.Is(err, storage.ErrNotFound) {
		unlock()
		writeError(w, http.StatusNotFound, "invalid_request_error", "api_key_not_found", "API key not found")
		return
	}
	if err != nil {
		unlock()
		writeError(w, http.StatusInternalServerError, "server_error", "api_key_lookup_failed", "Could not load API key")
		return
	}
	if key.KeyKind != storage.KeyKindResellerChild {
		unlock()
		writeError(w, http.StatusForbidden, "permission_error", "not_reseller_child_key", "Top-up is only allowed for child keys")
		return
	}
	if key.Status == "revoked" {
		unlock()
		writeError(w, http.StatusConflict, "invalid_request_error", "api_key_revoked", "Cannot top up a revoked key")
		return
	}
	// Release shard lock before external coordinator HTTP call; coordinator enforces
	// atomic idempotency inside BEGIN IMMEDIATE.
	unlock()

	// Pass Idempotency-Key through to coordinator for atomic exactly-once application.
	body, _ := json.Marshal(map[string]any{"delta_credits": req.DeltaCredits, "idempotency_key": idemKey})
	callCtx := context.WithoutCancel(r.Context())
	status, payload, callErr := s.callKeyBudgets(callCtx, http.MethodPost, "key-budgets/"+keyID+"/topup", validation.AccountID, requestID(r), body)
	switch {
	case callErr != nil || status >= 500 || status == http.StatusNotFound:
		writeKeyBudgetsUnavailable(w)
		return
	case status == http.StatusForbidden && coordinatorErrorCode(payload) == "not_reseller_child_key":
		writeError(w, http.StatusForbidden, "permission_error", "not_reseller_child_key", "Top-up is only allowed for child keys")
		return
	case status == http.StatusConflict:
		code := coordinatorErrorCode(payload)
		writeError(w, http.StatusConflict, "invalid_request_error", code, coordinatorErrorMessage(payload, "Top-up conflict"))
		return
	case status == http.StatusBadRequest:
		writeError(w, http.StatusBadRequest, "invalid_request_error", coordinatorErrorCode(payload), coordinatorErrorMessage(payload, "Invalid top-up request"))
		return
	case status != http.StatusOK:
		writeKeyBudgetsUnavailable(w)
		return
	}
	var b coordinatorKeyBudget
	if json.Unmarshal(payload, &b) != nil || b.KeyID != keyID {
		writeKeyBudgetsUnavailable(w)
		return
	}
	// Mask spend_alert_webhook_url for provisioning keys just like GET/PATCH.
	out := keyBudgetPublicFields(b, meta.KeyKind == storage.KeyKindResellerProvisioning)
	out["external_id"] = key.ExternalID
	respJSON, _ := json.Marshal(out)
	if saveErr := rs.SaveResellerIdempotency(callCtx, storage.IdempotencyRecord{
		AccountID:        validation.AccountID,
		Operation:        "topup_child_key",
		IdempotencyKey:   idemKey,
		RequestHash:      reqHash,
		ResponseStatus:   http.StatusOK,
		ResponseBodyJSON: string(respJSON),
		CreatedAt:        s.now().UTC(),
		ExpiresAt:        s.now().UTC().Add(sqlite.DefaultIdempotencyTTL),
	}); saveErr != nil {
		// Coordinator already guaranteed atomic idempotency; log cache write failure.
		slog.Warn("reseller topup gateway idempotency cache save failed", "reseller_account_id", validation.AccountID, "child_key_id", keyID, "error", saveErr)
	}
	slog.Info("reseller child key topped up",
		"reseller_account_id", validation.AccountID,
		"child_key_id", keyID,
		"external_id", key.ExternalID,
		"delta_credits", req.DeltaCredits,
	)
	setNoStoreHeaders(w.Header())
	writeJSONRawBytes(w, http.StatusOK, respJSON)
}

func (s *Server) handleRevokeChildKey(w http.ResponseWriter, r *http.Request, keyID string) {
	validation, meta, ok := s.requireBearerWithMeta(w, r)
	if !ok {
		return
	}
	if meta.KeyKind == storage.KeyKindResellerChild {
		writeChildKeyForbidden(w, "Child keys cannot revoke keys")
		return
	}
	unlock, locked := lockKeyManagement(r.Context(), validation.AccountID)
	if !locked {
		writeKeyBudgetsUnavailable(w)
		return
	}
	defer unlock()
	if meta.KeyKind == storage.KeyKindResellerProvisioning {
		if keyID == validation.KeyID {
			writeProvisioningKeyForbidden(w, "Provisioning keys cannot revoke themselves")
			return
		}
		rs, ok := s.store.(resellerStore)
		if !ok {
			writeError(w, http.StatusServiceUnavailable, "service_unavailable", "reseller_unavailable", "Key provisioning store unavailable")
			return
		}
		target, err := rs.GetAPIKeyByIDForAccount(r.Context(), validation.AccountID, keyID)
		if errors.Is(err, storage.ErrNotFound) {
			writeError(w, http.StatusNotFound, "invalid_request_error", "api_key_not_found", "API key not found")
			return
		}
		if err != nil {
			writeError(w, http.StatusInternalServerError, "server_error", "api_key_lookup_failed", "Could not load API key")
			return
		}
		if target.KeyKind != storage.KeyKindResellerChild {
			writeProvisioningKeyForbidden(w, "Provisioning keys can only revoke child keys")
			return
		}
	} else if s.callerIsBudgetLockedForMutation(w, r, validation, meta) {
		return
	}
	if err := s.store.RevokeAPIKeyForAccount(r.Context(), validation.AccountID, keyID, meta.KeyKind, requestID(r)); err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			writeError(w, http.StatusNotFound, "invalid_request_error", "api_key_not_found", "API key not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "server_error", "api_key_revoke_failed", "Could not revoke API key")
		return
	}
	slog.Info("reseller child key revoked",
		"reseller_account_id", validation.AccountID,
		"child_key_id", keyID,
	)
	setNoStoreHeaders(w.Header())
	writeJSON(w, http.StatusOK, map[string]any{"status": "revoked", "key_id": keyID})
}

func (s *Server) callerIsBudgetLockedForMutation(w http.ResponseWriter, r *http.Request, validation storage.KeyValidation, meta storage.ResellerKeyMeta) bool {
	if meta.KeyKind == storage.KeyKindResellerProvisioning {
		return false
	}
	if meta.KeyKind == storage.KeyKindResellerChild {
		writeChildKeyForbidden(w, "Child keys cannot manage keys")
		return true
	}
	b, err := s.keyBudgetFor(r.Context(), validation.AccountID, validation.KeyID, requestID(r))
	if errors.Is(err, errKeyBudgetNotFound) || errors.Is(err, errKeyBudgetsUnconfigured) || errors.Is(err, errKeyBudgetsAbsent) {
		return false
	}
	if err != nil {
		writeKeyBudgetsUnavailable(w)
		return true
	}
	if b.IsResellerChild || b.hasSafetyControl() {
		writeKeyBudgetLocked(w)
		return true
	}
	return false
}

// handleAdminReseller handles operator-only gateway reseller routes:
//   - POST /admin/reseller/provisioning-keys
//   - POST /admin/reseller/{account_id}/suspend-children
func (s *Server) handleAdminReseller(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	if !s.operatorAuthorized(w, r) {
		return
	}
	rs, ok := s.store.(resellerStore)
	if !ok {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "reseller_unavailable", "Key provisioning store unavailable")
		return
	}
	rest := strings.TrimPrefix(r.URL.Path, "/admin/reseller/")
	if rest == "provisioning-keys" {
		var req struct {
			AccountID   string   `json:"account_id"`
			IPAllowlist []string `json:"ip_allowlist"`
		}
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&req); err != nil || dec.More() || strings.TrimSpace(req.AccountID) == "" {
			var maxErr *http.MaxBytesError
			if errors.As(err, &maxErr) {
				writeError(w, http.StatusRequestEntityTooLarge, "invalid_request_error", "request_too_large", "Request body too large")
				return
			}
			writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request_body", "account_id is required")
			return
		}
		cleanIPs := make([]string, 0, len(req.IPAllowlist))
		for _, rawIP := range req.IPAllowlist {
			trimmed := strings.TrimSpace(rawIP)
			if trimmed == "" {
				writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_ip_allowlist", "ip_allowlist entries must be valid IP addresses or CIDR prefixes")
				return
			}
			if _, perr := netip.ParsePrefix(trimmed); perr == nil {
				cleanIPs = append(cleanIPs, trimmed)
				continue
			}
			if _, ierr := netip.ParseAddr(trimmed); ierr == nil {
				cleanIPs = append(cleanIPs, trimmed)
				continue
			}
			writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_ip_allowlist", "ip_allowlist entries must be valid IP addresses or CIDR prefixes")
			return
		}
		req.IPAllowlist = cleanIPs
		req.AccountID = strings.TrimSpace(req.AccountID)
		resellerStatus, err := s.fetchResellerStatus(r.Context(), req.AccountID, requestID(r))
		if err != nil {
			writeKeyBudgetsUnavailable(w)
			return
		}
		if !resellerStatus.Approved {
			writeError(w, http.StatusForbidden, "permission_error", "reseller_not_approved", "Account must be approved before issuing a provisioning key")
			return
		}
		fullKey, keyRec, err := s.keyMgr.GenerateResellerProvisioning(req.AccountID)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "server_error", "api_key_issuance_failed", "Could not issue provisioning key")
			return
		}
		keyRec.IPAllowlist = req.IPAllowlist
		if err := rs.CreateResellerKeyAtomic(r.Context(), storage.ResellerKeyCreateParams{
			Key:              keyRec,
			AllowedModels:    []string{},
			DefaultTrustTier: trustTierStandard,
			Actor:            "operator",
			RequestID:        requestID(r),
		}, s.now().UTC()); err != nil {
			writeError(w, http.StatusInternalServerError, "server_error", "api_key_issuance_failed", "Could not persist provisioning key")
			return
		}
		slog.Info("reseller provisioning key issued", "reseller_account_id", req.AccountID, "key_id", keyRec.KeyID, "ip_allowlist_count", len(req.IPAllowlist))
		setNoStoreHeaders(w.Header())
		writeJSON(w, http.StatusCreated, map[string]any{
			"api_key":      fullKey,
			"key_id":       keyRec.KeyID,
			"key_prefix":   keyRec.KeyHashPrefix,
			"key_kind":     keyRec.KeyKind,
			"account_id":   req.AccountID,
			"ip_allowlist": nonNilStrings(req.IPAllowlist),
		})
		return
	}
	parts := strings.Split(rest, "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] != "suspend-children" {
		writeError(w, http.StatusNotFound, "invalid_request_error", "not_found", "Not found")
		return
	}
	accountID := parts[0]
	count, err := rs.SuspendAllResellerChildren(r.Context(), accountID, "operator", requestID(r), s.now().UTC())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "server_error", "suspend_failed", "Could not suspend child keys")
		return
	}
	slog.Warn("operator kill-switch suspended reseller child keys", "reseller_account_id", accountID, "suspended_count", count)
	setNoStoreHeaders(w.Header())
	writeJSON(w, http.StatusOK, map[string]any{
		"account_id":      accountID,
		"suspended_count": count,
	})
}
