package router

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptrace"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/augstar/macprovider-ehbp"
	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/gatedkey"
	"github.com/augstar/macprovider-gateway/internal/settlement/journal"
	"github.com/augstar/macprovider-gateway/internal/storage"
)

const (
	ehbpModelHeader          = "X-Malibu-Model"
	ehbpStreamHeader         = "X-Malibu-Stream"
	ehbpMaxTokensHeader      = "X-Malibu-Max-Tokens"
	ehbpKeyIDHeader          = "X-Malibu-EHBP-Key-ID"
	ehbpFamilyHeader         = "X-Malibu-EHBP-Family"
	ehbpBoundaryHeader       = "X-Malibu-EHBP-Boundary"
	ehbpExpectedModelHdr     = "X-Malibu-Expected-Model"
	ehbpUpstreamModelHdr     = "X-Malibu-Upstream-Model"
	ehbpRequireStreamHdr     = "X-Malibu-EHBP-Require-Stream"
	ehbpUsagePromptHdr       = "X-Malibu-Usage-Prompt-Tokens"
	ehbpUsageCachedPromptHdr = "X-Malibu-Usage-Cached-Prompt-Tokens"
	ehbpCacheScopeHeader     = "X-Malibu-Cache-Scope"
	ehbpUsageCompletionHdr   = "X-Malibu-Usage-Completion-Tokens"
)

type ehbpEndpointFamilyKey struct{}

func withEHBPEndpointFamily(ctx context.Context, family string) context.Context {
	return context.WithValue(ctx, ehbpEndpointFamilyKey{}, family)
}

func ehbpEndpointFamily(ctx context.Context, r *http.Request) (string, bool) {
	routeFamily := "chat_completions"
	if v, ok := ctx.Value(ehbpEndpointFamilyKey{}).(string); ok && v != "" {
		routeFamily = v
	}
	if h := strings.TrimSpace(r.Header.Get(ehbpFamilyHeader)); h != "" && h != routeFamily {
		return "", false
	}
	return routeFamily, true
}

const (
	zdrStatefulUnsupported       = "zdr_stateful_unsupported"
	enclaveCacheRouteUnsupported = "enclave_cache_route_unsupported"
	// teeUpstreamResponseTooLarge is tee-router's 413 for an attested
	// response over its size limit (SPEC-054-R010).
	teeUpstreamResponseTooLarge = "upstream_response_too_large"
	// ehbpStreamRequired is tee-router's 400 when X-Malibu-EHBP-Require-Stream: 1
	// is sent for a sealed body without stream: true.
	ehbpStreamRequired = "ehbp_stream_required"
)

func ehbpStreamHint(r *http.Request) bool {
	return ehbpExplicitStream(r) ||
		strings.Contains(strings.ToLower(r.Header.Get("Accept")), "text/event-stream")
}

// ehbpExplicitStream reports whether the caller explicitly declared
// X-Malibu-Stream: true. Only explicit declarations opt into tee-router's
// 400 ehbp_stream_required check and prompt-bound pre-response disconnect
// settlement, so generic clients sending Accept: text/event-stream with
// stream:false are not rejected.
func ehbpExplicitStream(r *http.Request) bool {
	return strings.EqualFold(strings.TrimSpace(r.Header.Get(ehbpStreamHeader)), "true")
}

type ehbpEOFTrackingReader struct {
	r   *bytes.Reader
	eof *atomic.Bool
}

func (e *ehbpEOFTrackingReader) Read(p []byte) (int, error) {
	n, err := e.r.Read(p)
	if (err == io.EOF || e.r.Len() == 0) && e.eof != nil {
		e.eof.Store(true)
	}
	return n, err
}

func (e *ehbpEOFTrackingReader) Close() error { return nil }

// teeRouterErrorCode returns error.code from a tee-router JSON error body.
func teeRouterErrorCode(raw []byte) string {
	var body struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if json.Unmarshal(raw, &body) != nil {
		return ""
	}
	return body.Error.Code
}

// ehbpRouteFamily is the endpoint family of the buyer route, ignoring any
// family header, so early refusals can answer in that route's error shape.
func ehbpRouteFamily(ctx context.Context) string {
	if v, ok := ctx.Value(ehbpEndpointFamilyKey{}).(string); ok && v != "" {
		return v
	}
	return "chat_completions"
}

// ehbpErrorWriter returns writeError, or for the /v1/messages route an
// Anthropic-shaped equivalent with the same status, code and message.
func ehbpErrorWriter(family string) func(w http.ResponseWriter, status int, typ, code, message string) {
	if family != "messages" {
		return writeError
	}
	return func(w http.ResponseWriter, status int, typ, code, message string) {
		writeAnthropicMessagesError(w, status, anthropicErrorTypeFromOpenAI(typ, code), code, message)
	}
}

// ehbpCacheScope is the opaque per-credential scope tee-router uses to
// partition its enclave KV cache (SPEC-054-R009). Like routed prompt caches
// (usageSubject.CacheScope), two API keys of one account never share it, so
// one cannot read the other's cache hits. It is an HMAC under the routed
// cache secret, so tee-router never learns the account or key id.
// It rotates every UTC day (epoch), so it is not a lasting pseudonym.
func (m *routerBackendManager) ehbpCacheScope(accountID, credentialScope string, epoch int64) string {
	if m == nil || len(m.cacheSecret) == 0 || strings.TrimSpace(accountID) == "" || strings.TrimSpace(credentialScope) == "" {
		return ""
	}
	mac := hmac.New(sha256.New, m.cacheSecret)
	writeLenPrefixed(mac, "malibu-enclave-cache-scope-v2")
	writeLenPrefixed(mac, accountID)
	writeLenPrefixed(mac, credentialScope)
	writeLenPrefixed(mac, strconv.FormatInt(epoch, 10))
	return "cs_" + hex.EncodeToString(mac.Sum(nil)[:16])
}

// ehbpCacheScopeFor is the scope sent to tee-router for this request: only
// for a route that opted into the enclave cache, else none.
func ehbpCacheScopeFor(s *Server, modelCfg config.RouterBackendModelConfig, subject usageSubject) string {
	if !modelCfg.EHBPEnclaveCache || s.routerBackend == nil {
		return ""
	}
	return s.routerBackend.ehbpCacheScope(subject.AccountID, subject.CacheScope, s.now().UTC().Unix()/86400)
}

func (s *Server) ehbpNoRedirectClient() *http.Client {
	base := s.client
	if base == nil {
		base = http.DefaultClient
	}
	cloned := *base
	cloned.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	return &cloned
}

type resolvedEHBPKey struct {
	KeyID       string
	ConfigBytes []byte
	ModelID     string
	Boundary    string
}

type ehbpKeyJSONPayload struct {
	KeyID        string `json:"key_id"`
	ConfigBase64 string `json:"config_base64"`
	ConfigHex    string `json:"config_hex"`
	ModelID      string `json:"model_id,omitempty"`
	KEM          string `json:"kem"`
	KDF          string `json:"kdf"`
	AEAD         string `json:"aead"`
	Boundary     string `json:"boundary"`
}

type discardResponseWriter struct {
	hdr http.Header
}

func (d *discardResponseWriter) Header() http.Header         { return d.hdr }
func (d *discardResponseWriter) Write(p []byte) (int, error) { return len(p), nil }
func (d *discardResponseWriter) WriteHeader(int)             {}

// optionalEHBPBuyerAccountID extracts the buyer's account ID when the caller
// presents valid credentials on key discovery, without blocking anonymous
// discovery requests.
func (s *Server) optionalEHBPBuyerAccountID(r *http.Request) string {
	if strings.TrimSpace(r.Header.Get("Authorization")) == "" && strings.TrimSpace(r.Header.Get("X-Api-Key")) == "" {
		return ""
	}
	dw := &discardResponseWriter{hdr: make(http.Header)}
	authn, ok := s.authenticateAny(dw, r)
	if !ok {
		return ""
	}
	if authn.WalletSession != nil {
		return authn.WalletSession.Session.AccountID
	}
	if authn.Bearer != nil {
		return authn.Bearer.AccountID
	}
	return ""
}

func (s *Server) handleEHBPWellKnownKeys(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	if !s.cfg.Features.EHBP.Enabled {
		writeError(w, http.StatusNotFound, "not_found", "ehbp_disabled", "EHBP is disabled")
		return
	}
	resolved, status, code, msg := s.resolveEHBPKey(r, ehbpInboundModel(r), strings.TrimSpace(r.Header.Get(ehbpKeyIDHeader)))
	if status != 0 {
		writeError(w, status, "api_error", code, msg)
		return
	}
	w.Header().Set("Content-Type", ehbp.KeysMediaType)
	w.Header().Set(ehbpKeyIDHeader, resolved.KeyID)
	w.Header().Set(ehbpBoundaryHeader, resolved.Boundary)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(resolved.ConfigBytes)
}

func (s *Server) handleEHBPKeysJSON(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	if !s.cfg.Features.EHBP.Enabled {
		writeError(w, http.StatusNotFound, "not_found", "ehbp_disabled", "EHBP is disabled")
		return
	}
	resolved, status, code, msg := s.resolveEHBPKey(r, ehbpInboundModel(r), strings.TrimSpace(r.Header.Get(ehbpKeyIDHeader)))
	if status != 0 {
		writeError(w, status, "api_error", code, msg)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set(ehbpKeyIDHeader, resolved.KeyID)
	w.Header().Set(ehbpBoundaryHeader, resolved.Boundary)
	_ = json.NewEncoder(w).Encode(ehbpKeyJSONPayload{
		KeyID:        resolved.KeyID,
		ConfigBase64: base64.StdEncoding.EncodeToString(resolved.ConfigBytes),
		ConfigHex:    hex.EncodeToString(resolved.ConfigBytes),
		ModelID:      resolved.ModelID,
		KEM:          "DHKEM(X25519, HKDF-SHA256)",
		KDF:          "HKDF-SHA256",
		AEAD:         "AES-256-GCM",
		Boundary:     resolved.Boundary,
	})
}

func ehbpInboundModel(r *http.Request) string {
	if m := strings.TrimSpace(r.Header.Get(ehbpModelHeader)); m != "" {
		return m
	}
	return strings.TrimSpace(r.URL.Query().Get("model"))
}

func (s *Server) matchEHBPTEEModel(ctx context.Context, model string) (config.RouterBackendModelConfig, bool, error) {
	if s.routerBackend == nil || !s.cfg.RouterBackend.Enabled {
		return config.RouterBackendModelConfig{}, false, nil
	}
	targetModel := strings.TrimSpace(model)
	if targetModel == "" {
		targetModel = strings.TrimSpace(s.cfg.Features.EHBP.DefaultModel)
	}
	// A TEE-routed model is served only by its configured TEE route; whether
	// the coordinator also lists the id never moves its traffic to the pool.
	if targetModel != "" {
		m, ok := s.routerBackend.matchModel(targetModel)
		if !ok || !isTEERoutedModel(m) {
			return config.RouterBackendModelConfig{}, false, nil
		}
		return m, true, nil
	}
	for _, m := range s.routerBackend.orderedModels() {
		if isTEERoutedModel(m) {
			return m, true, nil
		}
	}
	return config.RouterBackendModelConfig{}, false, nil
}

// ehbpExpectedModelName is the model name tee-router must find in the sealed
// body. The gateway cannot read or rewrite that body, so when the client
// selected the route by its registered public ID (#117) it expects that ID.
// Only the exact public ID qualifies, not every spelling that normalizes to
// the route, and only on a route with an upstream ID, so tee-router always
// rewrites the body model to the upstream ID before the engine sees it. Any
// other selector falls back to the configured ID, as before.
func (s *Server) ehbpExpectedModelName(inbound *http.Request, modelCfg config.RouterBackendModelConfig) string {
	if inbound == nil || s.routerBackend == nil || strings.TrimSpace(modelCfg.UpstreamID) == "" {
		return modelCfg.ID
	}
	// With no selector the client seals the configured ID, as before.
	requested := ehbpInboundModel(inbound)
	if requested == "" || len(requested) > 256 || strings.EqualFold(requested, modelCfg.ID) {
		return modelCfg.ID
	}
	for i := 0; i < len(requested); i++ {
		if c := requested[i]; c < 0x21 || c > 0x7e {
			return modelCfg.ID
		}
	}
	pub := s.routerBackend.currentPolicy().PublicModelIDFor(modelCfg.ID)
	if pub == "" || !strings.EqualFold(requested, pub) {
		return modelCfg.ID
	}
	return pub
}

func (s *Server) resolveEHBPKey(r *http.Request, model string, requestedKeyID string) (resolvedEHBPKey, int, string, string) {
	ctx := r.Context()
	if m, isTEE, err := s.matchEHBPTEEModel(ctx, model); err != nil {
		logCoordinatorUnavailable(requestID(r), r.URL.Path)
		return resolvedEHBPKey{}, http.StatusServiceUnavailable, serviceUnavailableCode, serviceUnavailableMessage
	} else if isTEE {
		raw, keyID, boundary, fetchErr := s.fetchEHBPUpstreamKeys(ctx, strings.TrimRight(m.EHBPUpstreamURL, "/"))
		if fetchErr != nil {
			return resolvedEHBPKey{}, http.StatusBadGateway, "ehbp_keys_unavailable", "TEE EHBP key discovery unavailable"
		}
		return resolvedEHBPKey{
			KeyID:       keyID,
			ConfigBytes: raw,
			ModelID:     m.ID,
			Boundary:    boundary,
		}, 0, "", ""
	}
	// A -tee model with no TEE route never gets coordinator (provider) keys.
	if s.modelRequiresSealedTEE(ctx, model) {
		return resolvedEHBPKey{}, http.StatusServiceUnavailable, errCodeTEERouteAbsent, "This TEE model has no attested route available"
	}
	buyerAccountID := s.optionalEHBPBuyerAccountID(r)
	excludeKeyID := strings.TrimSpace(r.URL.Query().Get("exclude_key_id"))
	raw, keyID, resolvedModel, status, code, msg := s.fetchCoordinatorEHBPKeys(r, model, requestedKeyID, excludeKeyID, buyerAccountID)
	if status != 0 {
		return resolvedEHBPKey{}, status, code, msg
	}
	return resolvedEHBPKey{
		KeyID:       keyID,
		ConfigBytes: raw,
		ModelID:     resolvedModel,
		Boundary:    "provider",
	}, 0, "", ""
}

func (s *Server) fetchEHBPUpstreamKeys(ctx context.Context, baseURL string) ([]byte, string, string, error) {
	reqCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, baseURL+ehbp.KeysPath, nil)
	if err != nil {
		return nil, "", "", err
	}
	resp, err := s.ehbpNoRedirectClient().Do(req)
	if err != nil {
		return nil, "", "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, "", "", errors.New("tee key endpoint returned non-200")
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, ehbp.MaxDiscoveryBytes+1))
	if err != nil || int64(len(raw)) > ehbp.MaxDiscoveryBytes {
		return nil, "", "", errors.New("tee key discovery oversized")
	}
	parsedID, err := ehbp.UnmarshalPublicConfig(raw)
	if err != nil {
		return nil, "", "", err
	}
	canonical, err := parsedID.MarshalConfig()
	if err != nil || !bytes.Equal(raw, canonical) {
		return nil, "", "", errors.New("tee key config must be canonical single-config RFC 9458 bytes")
	}
	// SPEC-054 §1 / A1: until clients verify DCAP hardware attestation quotes
	// end-to-end (#20), gateway discovery MUST NOT advertise "tee"/"enclave".
	return canonical, ehbp.ConfigFingerprint(canonical), "proxy", nil
}

func (s *Server) fetchCoordinatorEHBPKeys(inbound *http.Request, model, keyID, excludeKeyID, buyerAccountID string) ([]byte, string, string, int, string, string) {
	reqCtx, cancel := context.WithTimeout(inbound.Context(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, strings.TrimRight(s.coordinatorBuyerURL(), "/")+"/v1/ehbp/keys", nil)
	if err != nil {
		return nil, "", "", http.StatusServiceUnavailable, "ehbp_keys_unavailable", "Encryption key discovery unavailable"
	}
	q := req.URL.Query()
	if model != "" {
		q.Set("model", model)
	}
	if keyID != "" {
		q.Set("key_id", keyID)
	}
	if excludeKeyID != "" {
		q.Set("exclude_key_id", excludeKeyID)
	}
	req.URL.RawQuery = q.Encode()
	if buyerAccountID != "" {
		s.setCoordinatorChatContext(req.Header, inbound, buyerAccountID)
		advertiseCapacityShed429(req.Header)
	}
	resp, err := s.ehbpNoRedirectClient().Do(req)
	if err != nil {
		return nil, "", "", http.StatusServiceUnavailable, "ehbp_keys_unavailable", "Encryption key discovery unavailable"
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, ehbp.MaxDiscoveryBytes+1))
	if err != nil || int64(len(body)) > ehbp.MaxDiscoveryBytes {
		return nil, "", "", http.StatusBadGateway, "ehbp_keys_unavailable", "Encryption key discovery invalid"
	}
	if resp.StatusCode == http.StatusNotFound {
		return nil, "", "", http.StatusNotFound, "ehbp_keys_unavailable", "No encrypted-inference service is currently available"
	}
	if resp.StatusCode != http.StatusOK {
		return nil, "", "", http.StatusBadGateway, "ehbp_keys_unavailable", "Encryption key discovery unavailable"
	}
	var payload ehbpKeyJSONPayload
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, "", "", http.StatusBadGateway, "ehbp_keys_unavailable", "Encryption key discovery malformed"
	}
	raw, err := base64.StdEncoding.DecodeString(payload.ConfigBase64)
	if err != nil {
		return nil, "", "", http.StatusBadGateway, "ehbp_keys_unavailable", "Encryption key config invalid base64"
	}
	if _, err := ehbp.UnmarshalPublicConfig(raw); err != nil {
		return nil, "", "", http.StatusBadGateway, "ehbp_keys_unavailable", "Encryption key config invalid"
	}
	return raw, ehbp.ConfigFingerprint(raw), payload.ModelID, 0, "", ""
}

func (s *Server) ehbpMaxEncryptedBodyBytes() int64 {
	return s.ehbpMaxEncryptedBodyBytesWithPolicy(s.policy())
}

func (s *Server) ehbpMaxEncryptedBodyBytesWithPolicy(p *RuntimePolicy) int64 {
	if p == nil {
		p = s.policy()
	}
	const maxDefaultEHBPBodyBytes = int64(32<<20) + 4096
	maxBodyBytes := p.Limits.RequestBodyBytes*2 + 4096
	if maxBodyBytes > maxDefaultEHBPBodyBytes {
		maxBodyBytes = maxDefaultEHBPBodyBytes
	}
	if cfgMax := s.cfg.Features.EHBP.MaxRequestBytes*2 + 4096; cfgMax > maxBodyBytes {
		maxBodyBytes = cfgMax
	}
	if maxBodyBytes < 256*1024 {
		maxBodyBytes = 256 * 1024
	}
	if maxBodyBytes > int64(ehbp.MaxChunkBytes) {
		maxBodyBytes = int64(ehbp.MaxChunkBytes)
	}
	return maxBodyBytes
}

func (s *Server) handleEHBPChat(
	w http.ResponseWriter,
	r *http.Request,
	upCtx context.Context,
	start time.Time,
	deadlines *requestDeadlines,
	p *RuntimePolicy,
	authn authResult,
	subject usageSubject,
	accountPrivacyRequired bool,
	dailyQuota int64,
	maxAllowed int64,
	encBody []byte,
	timing *gatewayPhaseTiming,
	demand *demandTelemetryState,
	modelOut *string,
	streamOut *bool,
) {
	if p == nil {
		p = s.policy()
	}
	writeError := ehbpErrorWriter(ehbpRouteFamily(r.Context()))
	if !s.cfg.Features.EHBP.Enabled {
		demand.markGatewayFailure(http.StatusNotFound, "ehbp_disabled")
		writeError(w, http.StatusNotFound, "not_found", "ehbp_disabled", "EHBP is disabled")
		return
	}
	if accountPrivacyRequired {
		demand.markGatewayFailure(http.StatusForbidden, "privacy_mode_ehbp_unsupported")
		writeError(w, http.StatusForbidden, "permission_error", "privacy_mode_ehbp_unsupported", "Account privacy-required policy requires relay-blind mode; EHBP is not permitted")
		return
	}
	if reqPrivacy := strings.ToLower(strings.TrimSpace(r.Header.Get("X-MacProvider-Privacy-Mode"))); reqPrivacy != "" && reqPrivacy != "standard" && reqPrivacy != "default" && reqPrivacy != "none" {
		demand.markGatewayFailure(http.StatusForbidden, "privacy_mode_ehbp_unsupported")
		writeError(w, http.StatusForbidden, "permission_error", "privacy_mode_ehbp_unsupported", "Explicit privacy mode requires relay-blind transport; EHBP is not permitted")
		return
	}
	if _, present, err := ehbp.ValidateEncapsulatedKeyHeader(r.Header); err != nil || !present {
		demand.markGatewayFailure(http.StatusBadRequest, "invalid_ehbp_encapsulated_key")
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_ehbp_encapsulated_key", "Ehbp-Encapsulated-Key header is missing or invalid")
		return
	}

	family, familyOK := ehbpEndpointFamily(r.Context(), r)
	if !familyOK {
		demand.markGatewayFailure(http.StatusBadRequest, "invalid_ehbp_family")
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_ehbp_family", "Unsupported or mismatched EHBP endpoint family")
		return
	}
	switch family {
	case "chat_completions", "responses", "messages":
	default:
		demand.markGatewayFailure(http.StatusBadRequest, "invalid_ehbp_family")
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_ehbp_family", "Unsupported EHBP endpoint family")
		return
	}
	gated := gatedRequest(r.Context())
	if gated && family != "chat_completions" {
		demand.markGatewayFailure(http.StatusForbidden, errCodeGatedKeyForbidden)
		writeGatedKeyForbidden(w, "This key can only be used for sealed (EHBP) chat completions")
		return
	}

	if int64(len(encBody)) > s.ehbpMaxEncryptedBodyBytesWithPolicy(p) {
		demand.markGatewayFailure(http.StatusRequestEntityTooLarge, "request_too_large")
		writeError(w, http.StatusRequestEntityTooLarge, "invalid_request_error", "request_too_large", "Encrypted request body too large")
		return
	}
	if len(encBody) == 0 {
		demand.markGatewayFailure(http.StatusBadRequest, "invalid_request")
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", "Encrypted request body is empty")
		return
	}

	requestedModel := ehbpInboundModel(r)
	if requestedModel == "" {
		requestedModel = strings.TrimSpace(s.cfg.Features.EHBP.DefaultModel)
	}
	if hasNonEmptyHeaderValue(r.Header, "X-MacProvider-Pool") ||
		hasNonEmptyHeaderValue(r.Header, "X-MacProvider-Pool-Select") ||
		config.IsPoolModelID(requestedModel) {
		s.enforcePoolRejectionTimingFloor(start)
		demand.markGatewayFailure(http.StatusBadRequest, "ehbp_pool_unsupported")
		writeError(w, http.StatusBadRequest, "invalid_request_error", "ehbp_pool_unsupported", "Trusted pool routing is not supported with EHBP")
		return
	}
	streamHint := ehbpStreamHint(r)
	*streamOut = streamHint
	*modelOut = requestedModel
	demand.setFunnelRequestedModel(requestedModel)
	// A gated key calls only the listed tee-router models: any other model
	// is refused here, before billing, so it never reaches another lane.
	if gated && !gatedkey.ModelListed(requestedModel) {
		demand.markGatewayFailure(http.StatusForbidden, errCodeGatedKeyForbidden)
		writeGatedKeyForbidden(w, "This key can only be used with its listed models")
		return
	}
	if ok, status, code := s.enforceKeyAllowedModelFor(w, r, authn.Bearer, requestedModel); !ok {
		demand.markGatewayFailure(status, code)
		return
	}

	if teeModel, isTEE, matchErr := s.matchEHBPTEEModel(r.Context(), requestedModel); matchErr != nil {
		demand.markGatewayFailure(http.StatusServiceUnavailable, "coordinator_unavailable")
		writeServiceUnavailable(w, r, writeError)
		return
	} else if gated && isTEE && !gatedkey.ModelListed(teeModel.ID) {
		demand.markGatewayFailure(http.StatusForbidden, errCodeGatedKeyForbidden)
		writeGatedKeyForbidden(w, "This key can only be used with its listed models")
		return
	} else if (gated || (isTEE && gatedkey.ModelListed(teeModel.ID)) || s.resolvesToGatedModel(r.Context(), requestedModel)) &&
		(!isTEE || !s.gatedRouteOrigin(teeModel)) {
		// A listed model, for any key, is never sent anywhere but the
		// measured tee-router listener, whatever the models configuration
		// says.
		demand.markGatewayFailure(http.StatusServiceUnavailable, errCodeTEERouteAbsent)
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", errCodeTEERouteAbsent, "This TEE model has no attested route available")
		return
	} else if isTEE {
		*modelOut = teeModel.ID
		demand.setFunnelRequestedModel(teeModel.ID)
		s.handleEHBPTEERequestWithPolicy(w, r, p, authn, subject, maxAllowed, teeModel, family, streamHint, encBody, demand)
		return
	}
	// A -tee model with no TEE route is never sent to the coordinator.
	if s.modelRequiresSealedTEE(r.Context(), requestedModel) {
		demand.markGatewayFailure(http.StatusServiceUnavailable, errCodeTEERouteAbsent)
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", errCodeTEERouteAbsent, "This TEE model has no attested route available")
		return
	}
	// The coordinator path serves provider-boundary keys: neither a TEE nor a
	// zero-data-retention route, so X-Malibu-Trust tee and zdr stop here.
	if tier := trustTierFromContext(r.Context()); trustTierRequiresRoutedTier(tier) {
		demand.markGatewayFailure(http.StatusBadRequest, privacyModeUnsatisfied)
		writeError(w, http.StatusBadRequest, "invalid_request_error", privacyModeUnsatisfied, trustTierUnsatisfiedMessage(tier))
		return
	}

	s.handleEHBPCoordinatorRequest(w, r, upCtx, deadlines, p, authn, subject, dailyQuota, maxAllowed, requestedModel, "", family, streamHint, encBody, timing, demand)
}

func ehbpFamilyPath(family string) string {
	switch family {
	case "responses":
		return "/v1/responses"
	case "messages":
		return "/v1/messages"
	default:
		return "/v1/chat/completions"
	}
}

func (s *Server) handleEHBPTEERequest(
	w http.ResponseWriter,
	r *http.Request,
	authn authResult,
	subject usageSubject,
	maxAllowed int64,
	modelCfg config.RouterBackendModelConfig,
	family string,
	streamHint bool,
	encBody []byte,
	demand *demandTelemetryState,
) {
	s.handleEHBPTEERequestWithPolicy(w, r, s.policy(), authn, subject, maxAllowed, modelCfg, family, streamHint, encBody, demand)
}

func (s *Server) handleEHBPTEERequestWithPolicy(
	w http.ResponseWriter,
	r *http.Request,
	p *RuntimePolicy,
	authn authResult,
	subject usageSubject,
	maxAllowed int64,
	modelCfg config.RouterBackendModelConfig,
	family string,
	streamHint bool,
	encBody []byte,
	demand *demandTelemetryState,
) {
	if p == nil {
		p = s.policy()
	}
	writeError := ehbpErrorWriter(family)
	reqID := requestID(r)
	if authn.Demo {
		demand.markGatewayFailure(http.StatusForbidden, "routed_model_demo_unsupported")
		writeError(w, http.StatusForbidden, "permission_error", "routed_model_demo_unsupported", "Demo sessions are unsupported on TEE EHBP models")
		return
	}
	if authn.WalletSession != nil {
		demand.markGatewayFailure(http.StatusForbidden, "routed_model_wallet_session_forbidden")
		writeError(w, http.StatusForbidden, "permission_error", "routed_model_wallet_session_forbidden", "Wallet sessions are unsupported on this EHBP model")
		return
	}
	if s.isWholesaleAccountWithPolicy(subject.AccountID, p) {
		demand.markGatewayFailure(http.StatusForbidden, "routed_model_billing_unsupported")
		writeError(w, http.StatusForbidden, "permission_error", "routed_model_billing_unsupported", "Wholesale accounts are unsupported on this model")
		return
	}
	// SPEC-006-R046: a guest key is served only by the free lane, checked
	// here before any slot or hold.
	var guestDev storage.AppAttestDevice
	var guestCfg config.AppAttestGuestConfig
	var guestStore storage.AppAttestStore
	isGuest := authn.Bearer != nil && authn.Bearer.ConcurrencyClass == appGuestConcurrencyClass
	if isGuest {
		var ok bool
		guestDev, guestCfg, guestStore, ok = s.appGuestDevice(w, r, writeError, authn.Bearer, modelCfg.ID)
		if !ok {
			demand.markGatewayFailure(http.StatusForbidden, "app_free_refused")
			return
		}
	}
	// A route on tee-router's enclave cache serves only chat completions
	// (SPEC-054-R009 item 4). Refuse other families here, before any hold,
	// as a permanent 4xx so they never count against the shared breaker.
	if modelCfg.EHBPEnclaveCache && family != "chat_completions" {
		writeError(w, http.StatusBadRequest, "invalid_request_error", enclaveCacheRouteUnsupported, "This endpoint is not available on this TEE route; use /v1/chat/completions")
		return
	}
	effectiveMaxTokens := s.effectiveRouterMaxOutputTokensWithPolicy(modelCfg, false, p)
	if maxAllowed > 0 && maxAllowed < effectiveMaxTokens {
		effectiveMaxTokens = maxAllowed
	}
	if rawMax := strings.TrimSpace(r.Header.Get(ehbpMaxTokensHeader)); rawMax != "" {
		parsed, err := strconv.ParseInt(rawMax, 10, 64)
		if err != nil || parsed <= 0 {
			demand.markGatewayFailure(http.StatusBadRequest, "max_tokens_exceeded")
			writeError(w, http.StatusBadRequest, "invalid_request_error", "max_tokens_exceeded", "X-Malibu-Max-Tokens must be a positive integer")
			return
		}
		if parsed < effectiveMaxTokens {
			effectiveMaxTokens = parsed
		}
	}
	// No X-Malibu-Max-Tokens keeps the full ceiling, not the omitted
	// default (routedOmittedMaxOutputTokens): the gateway cannot read the
	// sealed body, so it cannot tell an omitted limit from an explicit
	// max_tokens in the body, and tee-router would clamp the latter to the
	// header value. The hold bound and the cap sent to tee-router stay one
	// value either way.
	now := s.now().UTC()
	endpoint := strings.TrimRight(modelCfg.EHBPUpstreamURL, "/")
	promptBound := max(int64(len(encBody)/4), 256)
	demand.setAttemptedTokens(promptBound, effectiveMaxTokens)

	// free is the reserved free message when the free lane serves this
	// request (SPEC-006-R046); nil on the paid path.
	var free *appFreeLane
	var wroteRequest atomic.Bool
	// A free message that no later step settled got no answer: give it back.
	defer func() { free.settle(wroteRequest.Load(), false, 0, 0) }()
	// useFree reserves a free message and caps the output at the free
	// lane's limit. quiet leaves a refusal unwritten (the caller keeps its
	// paid answer); otherwise the refusal is written.
	useFree := func(cfg config.AppAttestGuestConfig, st storage.AppAttestStore, dev storage.AppAttestDevice, quiet bool) bool {
		lane, refusal := s.appFreeReserve(cfg, st, dev, len(encBody))
		if refusal != nil {
			if !quiet {
				demand.markGatewayFailure(refusal.status, refusal.code)
				refusal.write(w, writeError)
			}
			return false
		}
		free = lane
		if int64(cfg.FreeMaxOutputTokens) < effectiveMaxTokens {
			effectiveMaxTokens = int64(cfg.FreeMaxOutputTokens)
			demand.setAttemptedTokens(promptBound, effectiveMaxTokens)
		}
		return true
	}
	// A guest takes its free message (device, global and in-flight caps)
	// before any routed slot, and never waits in the slot queue, so free
	// traffic that is out of messages never holds or queues for paid slots.
	// A message reserved here is given back if no slot is taken (nothing
	// was written to tee-router).
	// The breaker is checked first, so an open breaker never costs a guest
	// a message or a give-back.
	if s.routerBackend.breakerOpen(endpoint, now) {
		demand.markGatewayFailure(http.StatusServiceUnavailable, "routed_backend_unavailable")
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "routed_backend_unavailable", "Service temporarily unavailable. Please try again shortly.")
		return
	}
	var slotWait routedSlotWait
	if isGuest {
		if !useFree(guestCfg, guestStore, guestDev, false) {
			return
		}
	} else {
		slotWait = s.routedSlotWaitFor(r, subject.AccountID, false, len(encBody))
	}
	release, slotCode, acquired, slotWaited := s.routerBackend.acquireSlots(r.Context(), modelCfg.ID, subject.AccountID, s.concurrencyLimitForModelWithPolicy(subject.AccountID, modelCfg.ID, p), slotWait)
	if !acquired {
		if r.Context().Err() != nil && s.routerBackend.slots.queueEnabled() {
			demand.markTerminalOutcome(0, 0, "client_disconnect", true)
			return
		}
		s.routerBackend.setRoutedSlotRetryAfter(w, slotCode)
		demand.markGatewayFailure(http.StatusTooManyRequests, slotCode)
		writeError(w, http.StatusTooManyRequests, "rate_limit_exceeded", slotCode, "Service is temporarily busy. Please try again shortly.")
		return
	}
	defer release()
	if slotWaited {
		// The wait may have outlived the client, the day or the breaker.
		if r.Context().Err() != nil {
			demand.markTerminalOutcome(0, 0, "client_disconnect", true)
			return
		}
		now = s.now().UTC()
		if s.routerBackend.breakerOpen(endpoint, now) {
			demand.markGatewayFailure(http.StatusServiceUnavailable, "routed_backend_unavailable")
			writeError(w, http.StatusServiceUnavailable, "service_unavailable", "routed_backend_unavailable", "Service temporarily unavailable. Please try again shortly.")
			return
		}
	}

	var admitResp routedBillingAdmitResponse
	if !isGuest && !s.admitEHBPPaidOrFree(w, r, writeError, authn, subject, modelCfg, reqID, now, promptBound, &effectiveMaxTokens, demand, &admitResp, useFree) {
		return
	}
	if free == nil {
		untrack := s.trackRoutedHold(admitResp.HoldID)
		defer untrack()
	}
	s.serveEHBPTEE(w, r, p, subject, modelCfg, family, streamHint, encBody, demand, writeError, reqID, now, endpoint, promptBound, effectiveMaxTokens, admitResp, free, &wroteRequest)
}

// admitEHBPPaidOrFree admits a sealed request with the coordinator. When an
// unfunded linked account key would be refused for balance, served a clamped
// short answer, or refused for Unlimited or a coordinator outage, it moves
// the request to the free lane instead (SPEC-006-R046 R058). It answers any
// refusal itself and returns false.
func (s *Server) admitEHBPPaidOrFree(
	w http.ResponseWriter,
	r *http.Request,
	writeError ehbpErrorFunc,
	authn authResult,
	subject usageSubject,
	modelCfg config.RouterBackendModelConfig,
	reqID string,
	now time.Time,
	promptBound int64,
	effectiveMaxTokensP *int64,
	demand *demandTelemetryState,
	admitRespOut *routedBillingAdmitResponse,
	useFree func(config.AppAttestGuestConfig, storage.AppAttestStore, storage.AppAttestDevice, bool) bool,
) bool {
	effectiveMaxTokens := *effectiveMaxTokensP
	defer func() { *effectiveMaxTokensP = max(min(effectiveMaxTokens, *effectiveMaxTokensP), 0) }()
	admitReq := routedBillingAdmitRequest{
		HoldID:               s.routedOfflineAdmitHoldID(),
		AccountID:            subject.AccountID,
		RequestID:            reqID,
		Model:                modelCfg.ID,
		Funding:              "auto",
		Day:                  now.Format("2006-01-02"),
		MaxPromptTokensBound: promptBound,
		MaxOutputTokensBound: effectiveMaxTokens,
		KeyID:                subject.KeyID,
	}
	admitResp, admitErr := s.admitRoutedBillingWithBalanceClamp(context.Background(), admitReq)
	outage := admitErr != nil && routedOfflineTrigger(admitErr)
	if outage {
		// Coordinator admit outage: same offline admit as the plaintext
		// lane (SPEC-006-R030 item 3); the bound sets X-Malibu-Max-Tokens.
		offlineReq := admitReq
		offlineReq.offlineNoUnlimited = true // Unlimited is refused on EHBP
		if offlineResp, ok := s.tryRoutedOfflineAdmit(offlineReq, admitErr, routedOfflineRequestIDRefusal(r)); ok {
			admitResp, admitErr = offlineResp, nil
		} else {
			s.journalAmbiguousAdmitCancel(admitReq, admitErr)
		}
	}
	// A clamp retry that fails is an outage for the free lane only when the
	// first refusal was insufficient_balance; key budgets and allowances
	// never move a request to it.
	freeOutage := outage && admitErr != nil && (!admitErr.ClampRetry || admitErr.clampAfter == "insufficient_balance")
	if admitErr != nil && ((admitErr.Status == http.StatusPaymentRequired && admitErr.Code == "insufficient_balance") || freeOutage) {
		if dev, cfg, st, ok := s.appLinkedCandidate(r, authn.Bearer, modelCfg.ID); ok {
			if admitErr.Status == http.StatusPaymentRequired && subject.AccountID != "" {
				s.noteUnlimitedAdmit(subject.AccountID, modelCfg.ID, false)
				s.notePassAdmit(subject.AccountID, modelCfg.ID, false)
				s.maybeProbeAccountFundingAsync(subject.AccountID)
			}
			*effectiveMaxTokensP = effectiveMaxTokens
			ok := useFree(cfg, st, dev, false)
			effectiveMaxTokens = *effectiveMaxTokensP
			return ok
		}
	}
	if admitErr != nil {
		if admitErr.Status == http.StatusPaymentRequired && subject.AccountID != "" {
			s.noteUnlimitedAdmit(subject.AccountID, modelCfg.ID, false)
			s.notePassAdmit(subject.AccountID, modelCfg.ID, false)
			s.maybeProbeAccountFundingAsync(subject.AccountID)
		}
		if admitErr.Code == "plan_slots_busy" {
			setConcurrencyRateLimitHeaders(w, unlimitedSlotsPerAccount, 0, concurrencyRetryAfterSeconds, s.now())
		}
		msg := admitErr.Message
		if admitErr.Code == "plan_slow_lane_paced" {
			reportedS := setUnlimitedPacedHeaders(w.Header(), admitErr.RetryAfter, s.now())
			s.logUnlimitedPacedRefusal(r, subject.AccountID, reqID, modelCfg.ID, "ehbp", "http_429", admitErr.RetryAfter, reportedS, unlimitedPaceTrace{}, admitErr.PaceReason)
			// EHBP never requests PAYG overflow, so omit overflow guidance.
			msg = unlimitedPacedHTTPMessageBase
		} else if admitErr.Code == "pass_slots_busy" {
			w.Header().Set("Retry-After", "1")
			w.Header().Set(shouldRetryHeader, "true")
		} else if admitErr.Code == "pass_slow_lane_paced" {
			retryS := min(max(int64((admitErr.RetryAfter+time.Second-1)/time.Second), 1), 3600)
			w.Header().Set("Retry-After", strconv.FormatInt(retryS, 10))
			w.Header().Set(shouldRetryHeader, "true")
		}
		demand.markGatewayFailure(admitErr.Status, admitErr.Code)
		writeError(w, admitErr.Status, admitErr.Type, admitErr.Code, msg)
		return false
	}
	if admitResp.clampedAfter == "insufficient_balance" || admitResp.UnlimitedApplied {
		if dev, cfg, st, ok := s.appLinkedCandidate(r, authn.Bearer, modelCfg.ID); ok {
			switch {
			case admitResp.UnlimitedApplied:
				// Unlimited is not offered on EHBP: close the hold at zero and
				// serve free instead of the 503.
				s.notePassAdmit(subject.AccountID, modelCfg.ID, false)
				s.cancelPreDispatchRoutedHold(admitReq, admitResp.HoldID, "unlimited_unsupported_on_ehbp", admitResp.Funding, admitResp.Day, true)
				*effectiveMaxTokensP = effectiveMaxTokens
				ok := useFree(cfg, st, dev, false)
				effectiveMaxTokens = *effectiveMaxTokensP
				return ok
			case admitResp.MaxOutputTokens > 0 && admitResp.MaxOutputTokens < int64(cfg.FreeMaxOutputTokens):
				// A near-empty balance never gets a shorter answer than a
				// guest: the free message is reserved first, and only then
				// is the clamped hold cancelled. If the free lane refuses,
				// the shorter paid answer is served as before.
				*effectiveMaxTokensP = effectiveMaxTokens
				if useFree(cfg, st, dev, true) {
					s.notePassAdmit(subject.AccountID, modelCfg.ID, false)
					effectiveMaxTokens = *effectiveMaxTokensP
					s.cancelPreDispatchRoutedHold(admitReq, admitResp.HoldID, "app_free_fallback", admitResp.Funding, admitResp.Day, true)
					return true
				}
			}
		}
	}
	if admitResp.PassApplied {
		// serveEHBPTEE immediately closes PassApplied holds with 503
		// pass_capacity_unavailable; do not warm positive passEntitled on EHBP.
		s.noteUnlimitedAdmit(subject.AccountID, modelCfg.ID, false)
	} else if !admitResp.UnlimitedApplied && !isPaygOverflowAdmit(admitResp) && admitResp.Funding == "prepaid" && admitResp.BoundCredits > 0 && !admitResp.FreeAccessApplied && !admitResp.Offline {
		s.notePassNegativeIfUnentitled(subject.AccountID, modelCfg.ID)
	} else {
		s.notePassAdmit(subject.AccountID, modelCfg.ID, false)
	}
	if admitResp.MaxOutputTokens > 0 && admitResp.MaxOutputTokens < effectiveMaxTokens {
		effectiveMaxTokens = admitResp.MaxOutputTokens
		demand.setAttemptedTokens(promptBound, effectiveMaxTokens)
	}
	*admitRespOut = admitResp
	return true
}

// serveEHBPTEE forwards an admitted sealed request to tee-router and relays
// the answer. free is the reserved free message when the free lane serves
// the request; the paid hold is closed otherwise.
func (s *Server) serveEHBPTEE(
	w http.ResponseWriter,
	r *http.Request,
	p *RuntimePolicy,
	subject usageSubject,
	modelCfg config.RouterBackendModelConfig,
	family string,
	streamHint bool,
	encBody []byte,
	demand *demandTelemetryState,
	writeError ehbpErrorFunc,
	reqID string,
	now time.Time,
	endpoint string,
	promptBound int64,
	effectiveMaxTokens int64,
	admitResp routedBillingAdmitResponse,
	free *appFreeLane,
	wroteRequestP *atomic.Bool,
) {
	wroteRequest := wroteRequestP

	// closeCachedTok is the tee-router reported cached share of the prompt
	// for a completed request (0 otherwise), clamped to the billed prompt.
	var closeCachedTok int64
	// freeCounted is set just before closeHold for the outcomes that use up a
	// written free message (issue #675): an answer that delivered content,
	// tee-router's refusal of the request itself, and every outcome the
	// caller can bring about (a disconnect, the free lane's own time limit).
	// A Malibu-side outage with no answer gives the message back.
	var freeCounted bool
	closeHold := func(promptTok, compTok int64, useBound, useBoundObserved bool, reason string) {
		if free != nil {
			free.settle(wroteRequest.Load(), freeCounted, promptTok, compTok)
			return
		}
		useBoundObserved = useBound && useBoundObserved &&
			admitResp.Funding == "prepaid" && !admitResp.FreeAccessApplied &&
			!admitResp.UnlimitedApplied && !admitResp.PassApplied &&
			isPrepaidObservedDisconnectReason(reason)
		// Send the cached share only when the admit priced a cache hit, as the
		// plaintext close does: an older coordinator rejects the field.
		cachedTok := routedCloseCachedTokens(min(max(closeCachedTok, 0), promptTok), admitResp.PromptCacheHitRatePerMtok)
		if useBoundObserved {
			cachedTok = 0
		}
		cReq := routedBillingCloseRequest{
			HoldID:             admitResp.HoldID,
			PromptTokens:       promptTok,
			CachedPromptTokens: cachedTok,
			CompletionTokens:   compTok,
			UseBound:           useBound,
			UseBoundObserved:   useBoundObserved,
			SettleReason:       reason,
		}
		closeRec := journal.Record{
			Version:                         journal.RecordVersion,
			Kind:                            journal.KindEffect,
			AccountID:                       subject.AccountID,
			RequestID:                       reqID,
			Effect:                          journal.EffectRoutedClose,
			WrittenAtUnixMS:                 s.now().UTC().UnixMilli(),
			RoutedHoldID:                    admitResp.HoldID,
			RoutedPromptCacheHitRatePerMtok: ptrInt64(admitResp.PromptCacheHitRatePerMtok),
			RoutedCachedPromptTokens:        cachedTok,
			PromptTokens:                    promptTok,
			CompletionTokens:                compTok,
			RoutedUseBound:                  useBound,
			RoutedUseBoundObserved:          useBoundObserved,
			RoutedSettleReason:              reason,
			RoutedModel:                     modelCfg.ID,
			RoutedFunding:                   admitResp.Funding,
			RoutedDay:                       admitResp.Day,
		}
		if admitResp.Offline {
			// Sent by recovery after the late admit.
			s.journalOfflineRoutedClose(closeRec)
			return
		}
		var cErr *routedBillingHTTPError
		for attempt, delay := range []time.Duration{0, 150 * time.Millisecond, 400 * time.Millisecond} {
			if attempt > 0 {
				time.Sleep(delay)
			}
			cErr = s.closeRoutedBilling(context.Background(), cReq)
			if cErr == nil || cErr.Status == http.StatusNotFound || cErr.Status == http.StatusConflict {
				s.sealSettlementEffect(journal.Key{AccountID: subject.AccountID, RequestID: reqID, Effect: journal.EffectRoutedDispatch}, journal.SealSettled)
				return
			}
			if cErr.Status >= 400 && cErr.Status < 500 {
				break
			}
		}
		closeRec.WrittenAtUnixMS = s.now().UTC().UnixMilli()
		_ = s.journal.WriteEffect(closeRec)
		s.sealSettlementEffect(journal.Key{AccountID: subject.AccountID, RequestID: reqID, Effect: journal.EffectRoutedDispatch}, journal.SealSettled)
		_ = cErr
	}

	if free == nil && (admitResp.UnlimitedApplied || admitResp.PassApplied) {
		reason := "unlimited_unsupported_on_ehbp"
		code := "unlimited_capacity_unavailable"
		msg := "Unlimited plan is not available on this route"
		if admitResp.PassApplied {
			reason = "pass_unsupported_on_ehbp"
			code = "pass_capacity_unavailable"
			msg = "Malibu Pass is not available on this route"
		}
		closeHold(0, 0, false, false, reason)
		demand.markGatewayFailure(http.StatusServiceUnavailable, code)
		writeError(w, http.StatusServiceUnavailable, "server_error", code, msg)
		return
	}

	if free != nil {
		// The free lane has no hold and no journal dispatch: its daily
		// counts are the record.
	} else if err := s.journal.WriteEffect(journal.Record{
		Version:            journal.RecordVersion,
		Kind:               journal.KindEffect,
		AccountID:          subject.AccountID,
		RequestID:          reqID,
		Effect:             journal.EffectRoutedDispatch,
		WrittenAtUnixMS:    now.UnixMilli(),
		RoutedHoldID:       admitResp.HoldID,
		RoutedBoundCredits: admitResp.BoundCredits,
		RoutedModel:        modelCfg.ID,
		RoutedFunding:      admitResp.Funding,
		RoutedDay:          admitResp.Day,
	}); err != nil {
		closeHold(0, 0, false, false, "journal_write_failed")
		demand.markGatewayFailure(http.StatusServiceUnavailable, "routed_billing_unavailable")
		writeError(w, http.StatusServiceUnavailable, "server_error", "routed_billing_unavailable", "Settlement journal unavailable")
		return
	}

	timeout := time.Duration(max(s.routerBackend.cfg.TimeoutSeconds, 1)) * time.Second
	upBudget := p.NonStreamRequestTimeout()
	if timeout > upBudget {
		upBudget = timeout
	}
	var httpClient *http.Client
	if streamHint {
		if s.routerBackend != nil {
			httpClient = s.routerBackend.client
		}
		upBudget = s.effectiveRoutedStreamBudgetWithPolicy(subject.AccountID, modelCfg.ID, upBudget, effectiveMaxTokens, promptBound, false, p)
	} else if s.routerBackend != nil {
		httpClient = s.routerBackend.clientForNonStreamHeader(upBudget + 30*time.Second)
	}
	if free != nil {
		upBudget = min(upBudget, time.Duration(max(free.cfg.FreeMaxSeconds, 1))*time.Second)
	}
	upCtx, upCancel := context.WithTimeout(r.Context(), upBudget)
	defer upCancel()

	writeTEEError := func(status int, errType, errCode, msg string) {
		demand.markGatewayFailure(status, errCode)
		if family == "messages" {
			rawPayload, _ := json.Marshal(map[string]any{"error": map[string]any{"type": errType, "code": errCode, "message": msg}})
			errStatus, aType, aCode, aMsg, aRetry := anthropicErrorFromUpstream(status, rawPayload)
			writeAnthropicMessagesError(w, errStatus, aType, aCode, aMsg, aRetry)
			return
		}
		writeError(w, status, errType, errCode, msg)
	}
	var bodyReadEOF atomic.Bool
	wroteDone := make(chan struct{})
	resp, err := s.forwardEHBPToTEEWithTrace(upCtx, httpClient, r, modelCfg, family, effectiveMaxTokens, encBody, wroteRequest, &bodyReadEOF, wroteDone, ehbpCacheScopeFor(s, modelCfg, subject))
	if err != nil {
		if r.Context().Err() != nil {
			// Go's net/http roundTrip can observe ctx.Done() after writeLoop
			// finishes flushing the request body and before WroteRequest runs.
			// r.Context() is already cancelled here, so bound the wait with a
			// short 50 ms timer when EOF was read to avoid misclassifying a
			// delivered request as pre-dispatch under load.
			if !wroteRequest.Load() && bodyReadEOF.Load() {
				select {
				case <-wroteDone:
				case <-time.After(50 * time.Millisecond):
				}
			}
			dispatched := wroteRequest.Load()
			freeCounted = dispatched
			if dispatched {
				if free != nil {
					closeHold(0, 0, true, false, "client_disconnect")
				} else if ehbpExplicitStream(r) {
					// Settle prepaid holds at the prompt bound only when the
					// caller explicitly set X-Malibu-Stream: true. Deploy
					// tee-router before the gateway so
					// X-Malibu-EHBP-Require-Stream: 1 is enforced and sealed
					// stream:false bodies are rejected before calling upstream.
					closeHold(promptBound, 0, true, true, "client_disconnect_after_dispatch")
				} else {
					closeHold(0, 0, true, false, "client_disconnect")
				}
			} else {
				closeHold(0, 0, false, false, "client_disconnect_pre_dispatch")
			}
			demand.markTerminalOutcome(0, 0, "client_disconnect", true)
			return
		}
		if free != nil && errors.Is(upCtx.Err(), context.DeadlineExceeded) {
			// The free lane's own time limit is not a tee-router failure:
			// it never counts against the shared breaker, so free traffic
			// cannot shut out paid sealed chat. The message stays counted
			// once the request was written: a non-streamed request can run
			// the model for the whole limit before any answer (issue #675).
			freeCounted = wroteRequest.Load()
			closeHold(0, 0, wroteRequest.Load(), false, "app_free_deadline")
			writeTEEError(http.StatusBadGateway, "api_error", "routed_backend_unavailable", "TEE EHBP request failed")
			return
		}
		s.routerBackend.recordFailure(endpoint, s.now().UTC())
		closeHold(0, 0, false, false, "upstream_transport_error")
		writeTEEError(http.StatusBadGateway, "api_error", "routed_backend_unavailable", "TEE EHBP request failed")
		return
	}
	defer resp.Body.Close()

	gated := gatedRequest(r.Context())
	if gated && resp.Header.Get(gatedkey.AppliedHeader) != gatedkey.AppliedValue {
		// A gated response must come from a tee-router that applied the
		// gated limits; anything else fails closed and is never relayed.
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		s.routerBackend.recordFailure(endpoint, s.now().UTC())
		closeHold(0, 0, false, false, "upstream_error")
		writeTEEError(http.StatusServiceUnavailable, "service_unavailable", gatedkey.CodeSafetyUnavailable, gatedRefusalMessages[gatedkey.CodeSafetyUnavailable])
		return
	}
	if resp.StatusCode == http.StatusUnprocessableEntity {
		rawProblem, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		if isEHBPKeyConfigProblem(resp.Header.Get("Content-Type"), rawProblem) {
			closeHold(0, 0, false, false, "ehbp_key_mismatch")
			demand.markGatewayFailure(http.StatusUnprocessableEntity, "ehbp_key_mismatch")
			relayEHBPProblemJSONBytes(w, rawProblem)
			return
		}
		closeHold(0, 0, false, false, "upstream_rejected")
		status, errType, errCode, msg := scrubRoutedUpstreamError(resp.StatusCode)
		writeTEEError(status, errType, errCode, msg)
		return
	}
	if gated && resp.StatusCode == http.StatusServiceUnavailable {
		// tee-router's fail-closed safety-check refusal reaches the gated
		// caller unchanged and never counts against the shared breaker.
		// Its own refusals are plaintext JSON; an upstream error body is
		// sealed, so its code cannot be read (or forged) here.
		rawErr, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		if teeRouterErrorCode(rawErr) == gatedkey.CodeSafetyUnavailable {
			closeHold(0, 0, false, false, "upstream_error")
			writeTEEError(http.StatusServiceUnavailable, "service_unavailable", gatedkey.CodeSafetyUnavailable, gatedRefusalMessages[gatedkey.CodeSafetyUnavailable])
			return
		}
		s.routerBackend.recordFailure(endpoint, s.now().UTC())
		closeHold(0, 0, false, false, "upstream_error")
		writeTEEError(http.StatusBadGateway, "api_error", "routed_backend_unavailable", "Service temporarily unavailable. Please try again shortly.")
		return
	}
	if resp.StatusCode >= 500 || resp.StatusCode == http.StatusTooManyRequests ||
		resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusPaymentRequired || resp.StatusCode == http.StatusForbidden {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		s.routerBackend.recordFailure(endpoint, s.now().UTC())
		closeHold(0, 0, false, false, "upstream_error")
		writeTEEError(http.StatusBadGateway, "api_error", "routed_backend_unavailable", "Service temporarily unavailable. Please try again shortly.")
		return
	}
	if resp.StatusCode != http.StatusOK {
		rawErr, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		// tee-router refused the request itself (a gated safety refusal) or
		// the model's answer was over the size limit: that uses the free
		// message. Other refusals can be Malibu-side and give it back.
		freeCounted = appFreeCountsRefusal(resp.StatusCode, teeRouterErrorCode(rawErr))
		closeHold(0, 0, false, false, "upstream_rejected")
		if resp.StatusCode == http.StatusBadRequest {
			// A gated request's safety refusals pass through unchanged. The
			// hold above closes at zero with the reason any upstream 400
			// uses, so the records do not mark a block.
			if code := teeRouterErrorCode(rawErr); gated && gatedkey.PassThrough400(code) {
				writeTEEError(http.StatusBadRequest, "invalid_request_error", code, gatedRefusalMessages[code])
				return
			}
			// tee-router's own refusals are relayed rather than scrubbed.
			switch teeRouterErrorCode(rawErr) {
			case zdrStatefulUnsupported:
				writeTEEError(http.StatusBadRequest, "invalid_request_error", zdrStatefulUnsupported, "This request uses stored state or a hosted tool, which zero-data-retention routes do not support")
				return
			case enclaveCacheRouteUnsupported:
				writeTEEError(http.StatusBadRequest, "invalid_request_error", enclaveCacheRouteUnsupported, "This endpoint is not available on this TEE route; use /v1/chat/completions")
				return
			case ehbpStreamRequired:
				writeTEEError(http.StatusBadRequest, "invalid_request_error", "invalid_request", "Streaming (stream: true) is required when X-Malibu-Stream: true is sent")
				return
			}
		}
		if resp.StatusCode == http.StatusRequestEntityTooLarge && teeRouterErrorCode(rawErr) == teeUpstreamResponseTooLarge {
			writeTEEError(http.StatusRequestEntityTooLarge, "invalid_request_error", teeUpstreamResponseTooLarge, "Inference response exceeded the size limit; lower max_tokens or logprobs")
			return
		}
		status, errType, errCode, msg := scrubRoutedUpstreamErrorWithBody(resp.StatusCode, rawErr)
		writeTEEError(status, errType, errCode, msg)
		return
	}

	s.routerBackend.recordSuccess(endpoint)
	copyEHBPBuyerResponseHeaders(w.Header(), resp.Header, "proxy", streamHint)
	// The TEE route is always the proxy boundary: an upstream "provider"
	// value would contradict X-Malibu-TEE.
	w.Header().Set(ehbpBoundaryHeader, "proxy")
	upstreamDigest, upstreamAttested := upstreamAttestedFromTEERouter(resp.Header)
	w.Header().Set(malibuTEEHeader, malibuTEEHeaderValueFor(true, upstreamAttested))
	if upstreamAttested {
		w.Header().Set(teeRouterUpstreamEvidenceHeader, upstreamDigest)
	}
	if tier := trustTierFromContext(r.Context()); trustTierRequiresRoutedTier(tier) {
		w.Header().Set(malibuTrustHeader, tier)
	}
	w.WriteHeader(http.StatusOK)
	var frames ehbpFrameTally
	bytesRelayed, streamErr := streamEHBPBinaryBodyTally(w, resp.Body, &frames)
	clientGone := frames.writeFailed || r.Context().Err() != nil

	pTok, cTok, cachedTok, hasUsage := extractEHBPUsage(resp)
	// tee-router opens an attested stream with one evidence frame. Only
	// its response Content-Type decides, never the caller's stream hint.
	attestedStream := upstreamAttested && strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "text/event-stream")
	// tee-router reports how a gated stream ended (absent on an older
	// tee-router, which keeps the usual handling).
	gatedOutcome, gatedReleased := "", true
	if gated {
		gatedOutcome, gatedReleased = gatedStreamOutcome(resp)
	}
	// A caller that leaves mid-answer keeps the message used.
	freeCounted = clientGone || appFreeAnswered(frames, hasUsage, attestedStream)
	if !clientGone && appFreeGatedGivesBack(gatedOutcome, gatedReleased) {
		freeCounted = false
	}
	if hasUsage {
		if pTok < 0 {
			pTok = 0
		}
		closeCachedTok = cachedTok
		if promptBound > 0 && pTok > promptBound {
			pTok = promptBound
		}
		if cTok < 0 {
			cTok = 0
		}
		if cTok > effectiveMaxTokens {
			cTok = effectiveMaxTokens
		}
		reason, outcome := "completed", "ok"
		switch gatedOutcome {
		case gatedkey.OutcomeStreamError:
			reason, outcome = "stream_error_with_usage", "upstream_error"
		case gatedkey.OutcomeUnavailable:
			reason, outcome = "gated_unavailable", "upstream_error"
		}
		closeHold(pTok, cTok, false, false, reason)
		demand.markTerminalOutcome(pTok, cTok, outcome, true)
	} else {
		estComp := ehbpEstimateCompletionTokensFromCiphertext(bytesRelayed, effectiveMaxTokens)
		reason := "completed_without_usage"
		outcome := "ok"
		if r.Context().Err() != nil {
			reason = "client_disconnect"
			outcome = "client_disconnect"
		} else if streamErr != nil || gatedOutcome == gatedkey.OutcomeStreamError {
			reason = "upstream_stream_error"
			outcome = "upstream_error"
			estComp = 0
		} else if gatedOutcome == gatedkey.OutcomeUnavailable {
			reason = "gated_unavailable"
			outcome = "upstream_error"
		}
		closeHold(promptBound, estComp, false, false, reason)
		demand.markTerminalOutcome(promptBound, estComp, outcome, true)
	}
}

func (s *Server) forwardEHBPToTEE(
	ctx context.Context,
	inbound *http.Request,
	modelCfg config.RouterBackendModelConfig,
	family string,
	effectiveMaxTokens int64,
	encBody []byte,
	wroteRequest *atomic.Bool,
	cacheScope string,
) (*http.Response, error) {
	var httpClient *http.Client
	if s.routerBackend != nil {
		httpClient = s.routerBackend.client
	}
	return s.forwardEHBPToTEEWithClient(ctx, httpClient, inbound, modelCfg, family, effectiveMaxTokens, encBody, wroteRequest, cacheScope)
}

func (s *Server) forwardEHBPToTEEWithClient(
	ctx context.Context,
	httpClient *http.Client,
	inbound *http.Request,
	modelCfg config.RouterBackendModelConfig,
	family string,
	effectiveMaxTokens int64,
	encBody []byte,
	wroteRequest *atomic.Bool,
	cacheScope string,
) (*http.Response, error) {
	return s.forwardEHBPToTEEWithTrace(ctx, httpClient, inbound, modelCfg, family, effectiveMaxTokens, encBody, wroteRequest, nil, nil, cacheScope)
}

func (s *Server) forwardEHBPToTEEWithTrace(
	ctx context.Context,
	httpClient *http.Client,
	inbound *http.Request,
	modelCfg config.RouterBackendModelConfig,
	family string,
	effectiveMaxTokens int64,
	encBody []byte,
	wroteRequest *atomic.Bool,
	bodyReadEOF *atomic.Bool,
	wroteDone chan struct{},
	cacheScope string,
) (*http.Response, error) {
	if httpClient == nil {
		httpClient = s.ehbpNoRedirectClient()
	}
	var wroteOnce sync.Once
	traceCtx := httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		WroteRequest: func(info httptrace.WroteRequestInfo) {
			if info.Err == nil {
				wroteRequest.Store(true)
				if wroteDone != nil {
					wroteOnce.Do(func() { close(wroteDone) })
				}
			}
		},
	})
	upURL := strings.TrimRight(modelCfg.EHBPUpstreamURL, "/") + ehbpFamilyPath(family)
	var body io.Reader = bytes.NewReader(encBody)
	if bodyReadEOF != nil {
		body = &ehbpEOFTrackingReader{r: bytes.NewReader(encBody), eof: bodyReadEOF}
	}
	upReq, err := http.NewRequestWithContext(traceCtx, http.MethodPost, upURL, body)
	if err != nil {
		return nil, err
	}
	if bodyReadEOF != nil {
		upReq.ContentLength = int64(len(encBody))
		upReq.GetBody = func() (io.ReadCloser, error) {
			bodyReadEOF.Store(false)
			return &ehbpEOFTrackingReader{r: bytes.NewReader(encBody), eof: bodyReadEOF}, nil
		}
	}
	// Never forward the router backend's upstream provider API key to tee-router;
	// authenticate hop-to-hop only with the dedicated EHBP inbound token.
	if token := strings.TrimSpace(modelCfg.EHBPInboundToken); token != "" {
		upReq.Header.Set("Authorization", "Bearer "+token)
	}
	upReq.Header.Set("Content-Type", "application/octet-stream")
	upReq.Header.Set(ehbp.EncapsulatedKeyHeader, strings.TrimSpace(inbound.Header.Get(ehbp.EncapsulatedKeyHeader)))
	upReq.Header.Set(ehbpExpectedModelHdr, s.ehbpExpectedModelName(inbound, modelCfg))
	if modelCfg.UpstreamID != "" {
		upReq.Header.Set(ehbpUpstreamModelHdr, modelCfg.UpstreamID)
	}
	maxTokensStr := strconv.FormatInt(effectiveMaxTokens, 10)
	upReq.Header.Set(effectiveMaxOutputTokensHeader, maxTokensStr)
	upReq.Header.Set(ehbpMaxTokensHeader, maxTokensStr)
	if keyID := strings.TrimSpace(inbound.Header.Get(ehbpKeyIDHeader)); keyID != "" {
		upReq.Header.Set(ehbpKeyIDHeader, keyID)
	}
	if ehbpExplicitStream(inbound) {
		upReq.Header.Set(ehbpRequireStreamHdr, "1")
	}
	upReq.Header.Set("X-Request-ID", requestID(inbound))
	if gatedRequest(inbound.Context()) {
		upReq.Header.Set(gatedkey.HopHeader, "1")
	}
	if cacheScope != "" {
		upReq.Header.Set(ehbpCacheScopeHeader, cacheScope)
	}
	if family == "messages" {
		// The Anthropic surface needs its version upstream. Anthropic-Beta is
		// not forwarded: a beta flag can enable upstream features that keep
		// data or reach third parties on a zero-data-retention route.
		for _, h := range []string{"Anthropic-Version"} {
			if v := strings.TrimSpace(inbound.Header.Get(h)); v != "" {
				upReq.Header.Set(h, v)
			}
		}
	}
	return httpClient.Do(upReq)
}

func (s *Server) handleEHBPCoordinatorRequest(
	w http.ResponseWriter,
	r *http.Request,
	upCtx context.Context,
	deadlines *requestDeadlines,
	p *RuntimePolicy,
	authn authResult,
	subject usageSubject,
	dailyQuota int64,
	maxAllowed int64,
	model string,
	poolID string,
	family string,
	streamHint bool,
	encBody []byte,
	timing *gatewayPhaseTiming,
	demand *demandTelemetryState,
) {
	if p == nil {
		p = s.policy()
	}
	maxTokens := p.Limits.MaxOutputTokensForModel(model)
	if maxAllowed > 0 && maxAllowed < maxTokens {
		maxTokens = maxAllowed
	}
	if rawMax := strings.TrimSpace(r.Header.Get(ehbpMaxTokensHeader)); rawMax != "" {
		parsed, err := strconv.ParseInt(rawMax, 10, 64)
		if err != nil || parsed <= 0 {
			demand.markGatewayFailure(http.StatusBadRequest, "max_tokens_exceeded")
			writeError(w, http.StatusBadRequest, "invalid_request_error", "max_tokens_exceeded", "X-Malibu-Max-Tokens must be a positive integer")
			return
		}
		if parsed < maxTokens {
			maxTokens = parsed
		}
	}
	promptEstimate := max(int64(len(encBody)/4), 256)
	demand.setAttemptedTokens(promptEstimate, maxTokens)

	requestBound := s.effectiveStreamCeilingForAccountWithPolicy(subject.AccountID, model, maxTokens, promptEstimate, false, p)
	deadlines.armCeiling(requestBound)

	// Reserve against the same prompt-token upper bound the coordinator enforces
	// (coordinator/internal/buyer/ehbp.go inputBound) so a provider-reported usage
	// can never settle past the wallet/allowance reservation.
	promptUpperBound := max(int64(len(encBody)/2), 512)
	reservationTokens := promptUpperBound + maxTokens
	concurrencyLimit := s.concurrencyLimitForModelWithPolicy(subject.AccountID, model, p)
	if authn.Demo {
		concurrencyLimit = p.Quotas.DemoConcurrency
	}
	releaseModelSlot, slotErr := s.acquireModelSlotForWithPolicy(upCtx, model, subject.AccountID, concurrencyLimit, promptEstimate, subject.PrepaidAccount && dailyQuota == 0, authn.WalletSession != nil, p)
	if slotErr != nil {
		if r.Context().Err() != nil {
			return
		}
		if errors.Is(slotErr, errAccountConcurrency) {
			demand.markGatewayFailure(http.StatusTooManyRequests, "account_concurrency_exceeded")
			writeError(w, http.StatusTooManyRequests, "rate_limit_exceeded", "account_concurrency_exceeded", "Account concurrency limit exceeded")
			return
		}
		demand.markGatewayFailure(http.StatusTooManyRequests, "no_provider_available")
		writeModelAtCapacity(w, model)
		return
	}
	defer releaseModelSlot()

	subject.ReservationCreatedAt = s.now().UTC()
	window := subject.ReservationCreatedAt.Format("2006-01-02")
	reservationMaxAge := time.Duration(p.Quotas.ReservationMaxAgeHours) * time.Hour

	var decision storage.QuotaDecision
	var sessionDecision storage.WalletSessionAdmissionDecision
	var err error
	if authn.WalletSession != nil {
		sessDecision, sessErr := s.admitWalletSessionInference(r, authn.WalletSession, encBody, model, reservationTokens, dailyQuota, window, subject.ReservationCreatedAt, s.now().Add(reservationMaxAge))
		sessionDecision = sessDecision
		decision, err = sessDecision.AccountQuota, sessErr
	} else {
		quotaReq := storage.ReservationRequest{
			AccountID: subject.AccountID, RequestID: requestID(r), WindowDate: window,
			RequestedTokens: reservationTokens, DailyQuota: dailyQuota,
			CreatedAt: subject.ReservationCreatedAt, ExpiresAt: s.now().Add(reservationMaxAge),
		}
		decision, err = s.store.ReserveQuota(r.Context(), quotaReq)
		if errors.Is(err, storage.ErrQuotaExceeded) && !authn.Demo {
			if allowanceDecision, allowanceErr, tried := s.reserveAllowanceOnly(r.Context(), &subject, quotaReq); tried {
				decision, err = allowanceDecision, allowanceErr
			}
		}
	}
	if errors.Is(err, storage.ErrQuotaExceeded) {
		demand.markGatewayFailure(http.StatusTooManyRequests, "quota_exhausted")
		writeQuotaExhausted(w, decision)
		return
	}
	if errors.Is(err, storage.ErrReservationExists) {
		// The id already has a quota reservation (in flight or finished): the
		// same 409 the plaintext chat path answers. The row is not this
		// request's, so nothing is refunded.
		demand.markGatewayFailure(http.StatusConflict, "duplicate_request_id")
		writeError(w, http.StatusConflict, "invalid_request_error", "duplicate_request_id", "Request ID already has an active quota reservation")
		return
	}
	if err != nil {
		if decision.Admitted {
			_ = s.refundWalletAwareReservation(subject, requestID(r))
		}
		writeError(w, http.StatusInternalServerError, "server_error", "quota_reservation_failed", "Could not reserve quota")
		return
	}
	setRateLimitHeaders(w, decision.LimitTokens, decision.RemainingTokens, decision.ResetUnix)
	if s.routedRequestInFlight(subject.AccountID, requestID(r)) {
		// A routed dispatch holds this id (#215): refund this request's
		// own hold.
		_ = s.refundWalletAwareReservation(subject, requestID(r))
		demand.markGatewayFailure(http.StatusConflict, "duplicate_request_id")
		writeError(w, http.StatusConflict, "invalid_request_error", "duplicate_request_id", "Request ID already has an active quota reservation")
		return
	}

	concurrencyDecision, concurrencyErr := s.store.AcquireConcurrency(r.Context(), storage.ConcurrencyRequest{
		AccountID: subject.AccountID, RequestID: requestID(r), Limit: concurrencyLimit,
		CreatedAt: s.now(), ExpiresAt: s.now().Add(requestBound + time.Minute),
	})
	if concurrencyErr != nil {
		_ = s.refundWalletAwareReservation(subject, requestID(r))
		if errors.Is(concurrencyErr, storage.ErrQuotaExceeded) {
			demand.setFunnelFailureCode("account_concurrency_exceeded")
			setConcurrencyRateLimitHeaders(w, concurrencyLimit, 0, concurrencyRetryAfterSeconds, s.now())
			writeError(w, http.StatusTooManyRequests, "rate_limit_exceeded", "account_concurrency_exceeded", "Account concurrency limit exceeded")
			return
		}
		if errors.Is(concurrencyErr, storage.ErrRequestIDAlreadySettled) {
			demand.markGatewayFailure(http.StatusConflict, "duplicate_request_id")
			writeDuplicateSettledRequestID(w)
			return
		}
		writeError(w, http.StatusInternalServerError, "server_error", "concurrency_reservation_failed", "Could not reserve concurrency")
		return
	}
	setConcurrencyRateLimitHeaders(w, concurrencyLimit, concurrencyLimit-concurrencyDecision.Active, 0, s.now())
	defer func() {
		_ = s.store.ReleaseConcurrency(context.Background(), subject.AccountID, requestID(r), s.now())
	}()

	buildUpReq := func() (*http.Request, error) {
		upReq, err := http.NewRequestWithContext(upCtx, http.MethodPost, strings.TrimRight(s.coordinatorBuyerURL(), "/")+"/v1/chat/completions", bytes.NewReader(encBody))
		if err != nil {
			return nil, err
		}
		upReq.Header.Set("Content-Type", "application/octet-stream")
		upReq.Header.Set("X-Request-ID", requestID(r))
		upReq.Header.Set(ehbp.EncapsulatedKeyHeader, strings.TrimSpace(r.Header.Get(ehbp.EncapsulatedKeyHeader)))
		upReq.Header.Set(ehbpFamilyHeader, family)
		if model != "" {
			upReq.Header.Set(ehbpModelHeader, model)
		}
		if poolID != "" {
			upReq.Header.Set("X-MacProvider-Pool", poolID)
		}
		if keyID := strings.TrimSpace(r.Header.Get(ehbpKeyIDHeader)); keyID != "" {
			upReq.Header.Set(ehbpKeyIDHeader, keyID)
		}
		if streamHint {
			upReq.Header.Set(ehbpStreamHeader, "true")
		}
		if subject.AccountID != "" {
			s.setCoordinatorChatContext(upReq.Header, r, subject.AccountID)
			advertiseCapacityShed429(upReq.Header)
			if !authn.Demo && authn.WalletSession == nil {
				setAllowanceRequestHeaders(upReq.Header, model, window, promptUpperBound, maxTokens, subject.AllowanceRequired, subject.KeyID)
			}
			upReq.Header.Set(effectiveMaxOutputTokensHeader, strconv.FormatInt(maxTokens, 10))
		}
		return upReq, nil
	}

	if authn.WalletSession != nil {
		if armErr := s.store.ArmWalletSessionDispatch(r.Context(), storage.WalletSessionDispatchArm{
			SessionID: authn.WalletSession.Session.SessionID, AccountID: subject.AccountID,
			RequestID: requestID(r), CanonicalRoute: walletCanonicalRouteForRequest(r), ArmedAt: s.now().UTC(),
		}); armErr != nil {
			_ = s.refundWalletAwareReservation(subject, requestID(r))
			s.recordWalletSessionAudit(r.Context(), subject.AccountID, subject.WalletSessionID, "wallet_session_rejected", "gateway", map[string]any{
				"request_id":      requestID(r),
				"canonical_route": walletCanonicalRouteForRequest(r),
				"reason":          "dispatch_fence",
			})
			s.writeWalletInferenceAdmissionError(w, r, armErr, sessionDecision)
			return
		}
	}

	timing.markCoordinatorStart(s.now())
	resp, _, priorProviderDispatch, err := s.doCoordinatorChatWithRetryWithPolicy(upCtx, r, subject.AccountID, buildUpReq, p)
	demand.markCoordinatorResponse(resp)
	if authn.WalletSession != nil && err == nil && resp != nil {
		if markErr := s.store.MarkWalletSessionDispatched(context.Background(), authn.WalletSession.Session.SessionID, requestID(r), s.now().UTC()); markErr != nil {
			_ = resp.Body.Close()
			holdCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = s.boundStreamingSettlementHoldWithCandidate(holdCtx, r, subject, coordinatorSettlementFinality{
				Action:  settlementFinalityHold,
				Outcome: "wallet_dispatch_persist_failed",
				Reason:  "gateway_wallet_dispatch_persist_failed",
			}, resp.Header, promptEstimate, 0, reservationTokens, "gateway_estimated", "wallet_dispatch_persist_failed", window)
			writeError(w, http.StatusInternalServerError, "server_error", "settlement_failed", "Settlement failed")
			return
		}
	}
	if err != nil {
		_ = s.refundWalletAwareReservation(subject, requestID(r))
		demand.markGatewayFailure(http.StatusServiceUnavailable, "coordinator_unavailable")
		writeServiceUnavailable(w, r, writeError)
		return
	}
	defer resp.Body.Close()
	s.noteAllowanceResponse(r, &subject, resp)

	if resp.StatusCode == http.StatusUnprocessableEntity {
		rawProblem, _ := readLimitedBody(resp.Body, maxUpstreamResponseBodyBytes)
		if isEHBPKeyConfigProblem(resp.Header.Get("Content-Type"), rawProblem) {
			_ = s.refundWalletAwareReservation(subject, requestID(r))
			demand.markGatewayFailure(http.StatusUnprocessableEntity, "ehbp_key_mismatch")
			relayEHBPProblemJSONBytes(w, rawProblem)
			return
		}
		noPrior := strings.TrimSpace(resp.Header.Get(settlementNoPriorDispatchHeader)) != ""
		if noPrior && !priorProviderDispatch {
			_ = s.refundWalletAwareReservation(subject, requestID(r))
		} else {
			_ = s.settleBeforeResponseWithFinality(w, r, subject, promptEstimate, 0, reservationTokens, "gateway_estimated", "upstream_error", coordinatorNonStreamingSettlementFinality(resp, s.settlementFinalityBinding(r, subject)), resp.Header, false)
		}
		s.writeSanitizedEHBPCoordinatorError(w, r, resp, rawProblem, demand)
		return
	}
	if resp.StatusCode != http.StatusOK {
		errBody, _ := readLimitedBody(resp.Body, maxUpstreamResponseBodyBytes)
		noPrior := strings.TrimSpace(resp.Header.Get(settlementNoPriorDispatchHeader)) != ""
		if noPrior && !priorProviderDispatch {
			_ = s.refundWalletAwareReservation(subject, requestID(r))
		} else {
			_ = s.settleBeforeResponseWithFinality(w, r, subject, promptEstimate, 0, reservationTokens, "gateway_estimated", "upstream_error", coordinatorNonStreamingSettlementFinality(resp, s.settlementFinalityBinding(r, subject)), resp.Header, false)
		}
		s.writeSanitizedEHBPCoordinatorError(w, r, resp, errBody, demand)
		return
	}

	copyEHBPBuyerResponseHeaders(w.Header(), resp.Header, "provider", streamHint)
	w.WriteHeader(http.StatusOK)
	bytesRelayed, streamErr := streamEHBPBinaryBody(w, resp.Body)

	pTok, cTok, _, hasUsage := extractEHBPUsage(resp)
	source := "gateway_estimated"
	outcome := "ok"
	if hasUsage {
		source = "provider_reported"
		if pTok < 0 {
			pTok = 0
		}
		if pTok > promptUpperBound {
			pTok = promptUpperBound
		}
		if cTok < 0 {
			cTok = 0
		}
		if cTok > maxTokens {
			cTok = maxTokens
		}
	} else {
		pTok = promptEstimate
		if r.Context().Err() != nil {
			outcome = "client_disconnect"
			cTok = ehbpEstimateCompletionTokensFromCiphertext(bytesRelayed, maxTokens)
		} else if streamErr != nil {
			outcome = "upstream_error"
			cTok = 0
		} else {
			cTok = ehbpEstimateCompletionTokensFromCiphertext(bytesRelayed, maxTokens)
		}
	}
	s.settleStreamingAfterCommitWithCoordinatorFinality(r, subject, pTok, cTok, reservationTokens, source, outcome, window, resp)
	demand.markTerminalOutcome(pTok, cTok, outcome, true)
}

func copyEHBPBuyerResponseHeaders(dst, src http.Header, defaultBoundary string, streamHint bool) {
	if nonce := strings.TrimSpace(src.Get(ehbp.ResponseNonceHeader)); nonce != "" {
		dst.Set(ehbp.ResponseNonceHeader, nonce)
	}
	if keyID := strings.TrimSpace(src.Get(ehbpKeyIDHeader)); keyID != "" {
		dst.Set(ehbpKeyIDHeader, keyID)
	}
	boundary := strings.TrimSpace(src.Get(ehbpBoundaryHeader))
	if boundary == "" {
		boundary = defaultBoundary
	}
	// SPEC-054 §1 / A1: never advertise "tee"/"enclave" to unverified clients.
	if boundary != "" && boundary != "provider" {
		boundary = "proxy"
	}
	if boundary != "" {
		dst.Set(ehbpBoundaryHeader, boundary)
	}
	dst.Set("Cache-Control", "no-store")
	ct := strings.ToLower(strings.TrimSpace(src.Get("Content-Type")))
	switch {
	case strings.HasPrefix(ct, "text/event-stream"):
		dst.Set("Content-Type", "text/event-stream; charset=utf-8")
		dst.Set("X-Accel-Buffering", "no")
	case strings.HasPrefix(ct, "application/json"):
		dst.Set("Content-Type", "application/json")
	case streamHint:
		dst.Set("Content-Type", "text/event-stream; charset=utf-8")
		dst.Set("X-Accel-Buffering", "no")
	default:
		dst.Set("Content-Type", "application/json")
	}
}

func isEHBPKeyConfigProblem(contentType string, raw []byte) bool {
	ct := strings.ToLower(strings.TrimSpace(contentType))
	if !strings.HasPrefix(ct, ehbp.ProblemJSONMediaType) {
		return false
	}
	var problem struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(raw, &problem); err != nil {
		return false
	}
	return strings.TrimSpace(problem.Type) == ehbp.KeyConfigProblemType
}

func (s *Server) writeSanitizedEHBPCoordinatorError(w http.ResponseWriter, r *http.Request, resp *http.Response, rawBody []byte, demand *demandTelemetryState) {
	copySanitizedErrorHeaders(w.Header(), resp.Header, false)
	w.Header().Set("X-Request-ID", requestID(r))
	outStatus, outBody := sanitizeUpstreamErrorResponse(resp.StatusCode, rawBody, true, false)
	code := openAIErrorCode(outBody)
	retryable := coordinatorErrorRetryable(outStatus, outBody)
	demand.markGatewayFailure(outStatus, code)
	if family, ok := ehbpEndpointFamily(r.Context(), r); ok && family == "messages" {
		errStatus, errType, errCode, errMsg, errRetryable := anthropicErrorFromUpstream(outStatus, outBody)
		writeAnthropicMessagesError(w, errStatus, errType, errCode, errMsg, errRetryable)
		return
	}
	setGatewayRetryAfter(w, outStatus, code, retryable)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(outStatus)
	_, _ = w.Write(outBody)
}

func relayEHBPProblemJSONBytes(w http.ResponseWriter, raw []byte) {
	title := "ehbp key configuration mismatch"
	var problem struct {
		Title string `json:"title"`
	}
	if json.Unmarshal(raw, &problem) == nil && isSafeUpstreamErrorMessage(problem.Title) {
		title = strings.TrimSpace(problem.Title)
	}
	w.Header().Set("Content-Type", ehbp.ProblemJSONMediaType)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusUnprocessableEntity)
	_ = json.NewEncoder(w).Encode(map[string]string{
		"type":  ehbp.KeyConfigProblemType,
		"title": title,
	})
}

func ehbpEstimateCompletionTokensFromCiphertext(bytesRelayed, maxTokens int64) int64 {
	if bytesRelayed <= 0 || maxTokens <= 0 {
		return 0
	}
	est := bytesRelayed / 4
	if est > maxTokens {
		est = maxTokens
	}
	return est
}

func streamEHBPBinaryBody(w http.ResponseWriter, body io.Reader) (int64, error) {
	return streamEHBPBinaryBodyTally(w, body, nil)
}

// streamEHBPBinaryBodyTally relays like streamEHBPBinaryBody and, when tally
// is set, follows the frames that reached the client.
func streamEHBPBinaryBodyTally(w http.ResponseWriter, body io.Reader, tally *ehbpFrameTally) (int64, error) {
	flusher, _ := w.(http.Flusher)
	if flusher != nil {
		flusher.Flush()
	}
	buf := make([]byte, 32*1024)
	defer clear(buf)
	var total int64
	for {
		n, readErr := body.Read(buf)
		if n > 0 {
			if _, wErr := w.Write(buf[:n]); wErr != nil {
				if tally != nil {
					tally.writeFailed = true
				}
				return total, wErr
			}
			total += int64(n)
			if tally != nil {
				tally.observe(buf[:n])
			}
			if flusher != nil {
				flusher.Flush()
			}
		}
		if readErr == io.EOF {
			return total, nil
		}
		if readErr != nil {
			slog.Warn("ehbp upstream stream read error", "error", readErr)
			return total, readErr
		}
	}
}

// gatedStreamOutcome reads tee-router's gated stream trailers: the outcome
// ("" when absent or unknown) and whether any checked text was released
// (true unless tee-router said "0").
func gatedStreamOutcome(resp *http.Response) (string, bool) {
	outcome := strings.TrimSpace(resp.Trailer.Get(gatedkey.OutcomeTrailer))
	switch outcome {
	case gatedkey.OutcomeOK, gatedkey.OutcomeCut, gatedkey.OutcomeUnavailable, gatedkey.OutcomeStreamError:
	default:
		return "", true
	}
	return outcome, strings.TrimSpace(resp.Trailer.Get(gatedkey.ReleasedTrailer)) != "0"
}

func extractEHBPUsage(resp *http.Response) (int64, int64, int64, bool) {
	p, c, ok := extractEHBPPromptCompletion(resp)
	if !ok {
		return 0, 0, 0, false
	}
	var cached int64
	raw := strings.TrimSpace(resp.Trailer.Get(ehbpUsageCachedPromptHdr))
	if raw == "" {
		raw = strings.TrimSpace(resp.Header.Get(ehbpUsageCachedPromptHdr))
	}
	if n, err := strconv.ParseInt(raw, 10, 64); err == nil && n > 0 {
		cached = min(n, p)
	}
	return p, c, cached, true
}

func extractEHBPPromptCompletion(resp *http.Response) (int64, int64, bool) {
	pRaw := strings.TrimSpace(resp.Trailer.Get(ehbpUsagePromptHdr))
	if pRaw == "" {
		pRaw = strings.TrimSpace(resp.Header.Get(ehbpUsagePromptHdr))
	}
	cRaw := strings.TrimSpace(resp.Trailer.Get(ehbpUsageCompletionHdr))
	if cRaw == "" {
		cRaw = strings.TrimSpace(resp.Header.Get(ehbpUsageCompletionHdr))
	}
	if pRaw == "" && cRaw == "" {
		return 0, 0, false
	}
	pTok, pErr := strconv.ParseInt(pRaw, 10, 64)
	cTok, cErr := strconv.ParseInt(cRaw, 10, 64)
	if pErr != nil || cErr != nil || pTok < 0 || cTok < 0 {
		return 0, 0, false
	}
	return pTok, cTok, true
}
