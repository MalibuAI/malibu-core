package main

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/ed25519"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/augstar/macprovider-ehbp"

	"github.com/augstar/macprovider-gateway/internal/attestedupstream"
	"github.com/augstar/macprovider-gateway/internal/childgate"
	"github.com/augstar/macprovider-gateway/internal/gatedkey"
	"github.com/augstar/macprovider-gateway/internal/outbound"
)

const (
	headerExpectedModel        = "X-Malibu-Expected-Model"
	headerUpstreamModel        = "X-Malibu-Upstream-Model"
	headerMaxOutputTokens      = "X-MacProvider-Internal-Max-Output-Tokens"
	headerMalibuMaxTokens      = "X-Malibu-Max-Tokens"
	headerUsagePromptTokens    = "X-Malibu-Usage-Prompt-Tokens"
	headerUsageCompletionTok   = "X-Malibu-Usage-Completion-Tokens"
	headerUsageCachedPrompt    = "X-Malibu-Usage-Cached-Prompt-Tokens"
	headerEHBPKeyID            = "X-Malibu-EHBP-Key-ID"
	headerEHBPBoundary         = "X-Malibu-EHBP-Boundary"
	headerRequireStream        = "X-Malibu-EHBP-Require-Stream"
	headerRequestID            = "X-Request-ID"
	defaultMaxRequestBytes     = int64(16 << 20)
	defaultMaxNonStreamResp    = int64(32 << 20)
	defaultMaxErrorRespBytes   = int64(1 << 20)
	maxSSELineBytes            = 2 << 20
	ssePaddingBucketBytes      = 256
	defaultUpstreamHeaderWait  = 180 * time.Second
	defaultUpstreamDialTimeout = 10 * time.Second
)

type config struct {
	ListenAddr                  string
	UpstreamBaseURL             string
	UpstreamAPIKey              string
	InboundAuthToken            string
	AllowUnauthenticatedInbound bool
	Boundary                    string
	AllowInsecureUpstream       bool
	KeyFile                     string
	RequireEHBP                 bool
	StrictZDR                   bool
	TDXQuoteSocket              string
	ConfinementProfileHash      string
	ModelWeightRootHash         string
	BinaryZDRProofSHA256        string
	QuoteProvider               ehbp.TDXQuoteProvider
	MaxRequestBytes             int64
	HeaderTimeout               time.Duration
	RouteSnapshotPath           string
	RouteSnapshotSigPath        string
	RouteSnapshotPublicKeysJSON string
	EnclaveCache                string
	// UpstreamPolicyB64 and UpstreamPolicySHA256 select attested upstream
	// mode (attested_upstream.go). Read from the environment only.
	UpstreamPolicyB64    string
	UpstreamPolicySHA256 string
	// RequireAttestedUpstream refuses plain mode (env only).
	RequireAttestedUpstream bool
	// ClassifierURL and GateProvisional configure the child-safety gate
	// (childgate.go); compose literals, env only.
	ClassifierURL   string
	GateProvisional bool
}

type usageCounts struct {
	Prompt     int64
	Completion int64
	// CachedPrompt is the part of Prompt served from a prompt/KV cache.
	CachedPrompt int64
	SawUsage     bool
}

type teeRouter struct {
	mu                   sync.RWMutex
	identity             *ehbp.Identity
	cachedQuote          *ehbp.TDXQuoteResponse
	cachedQuoteKey       string
	upstreamBase         *url.URL
	upstreamKey          string
	inboundToken         string
	boundary             string
	requireEHBP          bool
	ramOnlyKey           bool
	strictZDR            bool
	confinementHash      [32]byte
	hasConfinement       bool
	modelWeightRootHash  string
	binaryZDRProofSHA256 string
	quoteProvider        ehbp.TDXQuoteProvider
	maxReqBytes          int64
	allowInsecure        bool
	snapshotPath         string
	snapshotSigPath      string
	snapshotKeyring      map[string]ed25519.PublicKey
	snapshotReloadMu     sync.Mutex
	routeState           atomic.Pointer[teeRouteState]
	enclaveCache         string
	enclaveCacheSecret   [32]byte
	attested             attestedupstream.Upstream
	attestedPolicy       *attestedupstream.Policy
	evidence             *attestedupstream.Store
	client               *http.Client
	logger               *slog.Logger
	gate                 *childgate.Gate
}

func isLoopbackHost(host string) bool {
	h := host
	if parsed, _, err := net.SplitHostPort(host); err == nil {
		h = parsed
	}
	h = strings.Trim(strings.ToLower(strings.TrimSpace(h)), "[]")
	if h == "localhost" {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

func newTEERouter(id *ehbp.Identity, cfg config, logger *slog.Logger) (*teeRouter, error) {
	if id == nil {
		return nil, errors.New("ehbp identity is required")
	}
	// In attested upstream mode there is no plaintext upstream URL: u stays
	// nil and every request goes through the adapter.
	attestedMode := cfg.attestedUpstreamPolicyConfigured()
	if cfg.RequireAttestedUpstream && !attestedMode {
		return nil, fmt.Errorf("%s is set but no upstream policy is configured", envRequireAttestedUpstream)
	}
	var u *url.URL
	if !attestedMode {
		var err error
		u, err = url.Parse(strings.TrimSpace(cfg.UpstreamBaseURL))
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return nil, fmt.Errorf("invalid upstream url %q", cfg.UpstreamBaseURL)
		}
		if u.Scheme == "http" && !cfg.AllowInsecureUpstream && !isLoopbackHost(u.Host) {
			return nil, fmt.Errorf("non-loopback http upstream %q requires --allow-insecure-upstream", cfg.UpstreamBaseURL)
		}
	}
	if strings.TrimSpace(cfg.InboundAuthToken) == "" && !cfg.AllowUnauthenticatedInbound {
		return nil, errors.New("inbound-auth-token is required unless --allow-unauthenticated-inbound is set")
	}
	boundary := strings.ToLower(strings.TrimSpace(cfg.Boundary))
	if boundary == "" {
		boundary = "proxy"
	}
	switch boundary {
	case "proxy", "enclave", "tee":
	default:
		return nil, fmt.Errorf("invalid boundary %q: must be proxy, enclave, or tee", cfg.Boundary)
	}
	keyFile := strings.TrimSpace(cfg.KeyFile)
	isEnclaveBoundary := boundary == "enclave" || boundary == "tee"
	if isEnclaveBoundary && keyFile != "" {
		return nil, errors.New("enclave/tee boundary requires RAM-only HPKE keys; --key-file must be empty")
	}
	var confinementHash [32]byte
	var hasConfinement bool
	if rawHash := strings.TrimSpace(cfg.ConfinementProfileHash); rawHash != "" {
		decoded, decErr := hex.DecodeString(rawHash)
		if decErr != nil || len(decoded) != 32 {
			return nil, fmt.Errorf("confinement-profile-hash must be 64 hex characters (32 bytes)")
		}
		copy(confinementHash[:], decoded)
		hasConfinement = true
	}
	modelWeightRootHash := strings.ToLower(strings.TrimSpace(cfg.ModelWeightRootHash))
	if modelWeightRootHash != "" {
		if decoded, decErr := hex.DecodeString(modelWeightRootHash); decErr != nil || len(decoded) != 32 {
			return nil, fmt.Errorf("model-weight-root-hash must be 64 hex characters (32 bytes)")
		}
	}
	binaryZDRProofSHA256 := strings.ToLower(strings.TrimSpace(cfg.BinaryZDRProofSHA256))
	if binaryZDRProofSHA256 != "" {
		if decoded, decErr := hex.DecodeString(binaryZDRProofSHA256); decErr != nil || len(decoded) != 32 {
			return nil, fmt.Errorf("binary-zdr-proof-sha256 must be 64 hex characters (32 bytes)")
		}
	}
	quoteProvider := cfg.QuoteProvider
	if quoteProvider == nil && strings.TrimSpace(cfg.TDXQuoteSocket) != "" {
		quoteProvider = &ehbp.DstackSocketQuoteProvider{SocketPath: strings.TrimSpace(cfg.TDXQuoteSocket)}
	}
	// SPEC-054 §1: never claim a hardware boundary without a quote source behind it.
	if isEnclaveBoundary && quoteProvider == nil {
		return nil, errors.New("enclave/tee boundary requires a TDX quote source (--tdx-quote-socket)")
	}
	headerTimeout := cfg.HeaderTimeout
	if headerTimeout <= 0 {
		headerTimeout = defaultUpstreamHeaderWait
	}
	maxReq := cfg.MaxRequestBytes
	if maxReq <= 0 {
		maxReq = defaultMaxRequestBytes
	}

	baseTr := outbound.NewTransport()
	baseTr.ResponseHeaderTimeout = headerTimeout

	keyring, err := parseTEEKeyringJSON(cfg.RouteSnapshotPublicKeysJSON)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(cfg.RouteSnapshotPath) != "" && len(keyring) == 0 {
		return nil, errors.New("route-snapshot-public-keys is required when --route-snapshot is set")
	}

	enclaveCache, err := parseEnclaveCacheMode(cfg.EnclaveCache)
	if err != nil {
		return nil, err
	}
	if enclaveCache != enclaveCacheOff && (u == nil || !isLoopbackHost(u.Host)) {
		return nil, errors.New("enclave-cache requires a loopback upstream inside the enclave")
	}
	// Salting lives in the strict-ZDR path; a prefix-caching engine behind a
	// non-strict or plaintext-accepting router would serve unsalted requests.
	if enclaveCache != enclaveCacheOff && (!cfg.StrictZDR || !cfg.RequireEHBP) {
		return nil, errors.New("enclave-cache requires --strict-zdr and --require-ehbp")
	}
	cacheSecret, err := newEnclaveCacheSecret()
	if err != nil {
		return nil, fmt.Errorf("enclave cache secret: %w", err)
	}
	gate, err := newChildGate(cfg.ClassifierURL, cfg.GateProvisional)
	if err != nil {
		return nil, err
	}

	tr := &teeRouter{
		gate:                 gate,
		enclaveCache:         enclaveCache,
		enclaveCacheSecret:   cacheSecret,
		identity:             id,
		upstreamBase:         u,
		upstreamKey:          strings.TrimSpace(cfg.UpstreamAPIKey),
		inboundToken:         strings.TrimSpace(cfg.InboundAuthToken),
		boundary:             boundary,
		requireEHBP:          cfg.RequireEHBP,
		ramOnlyKey:           strings.TrimSpace(cfg.KeyFile) == "",
		strictZDR:            cfg.StrictZDR,
		confinementHash:      confinementHash,
		hasConfinement:       hasConfinement,
		modelWeightRootHash:  modelWeightRootHash,
		binaryZDRProofSHA256: binaryZDRProofSHA256,
		quoteProvider:        quoteProvider,
		maxReqBytes:          maxReq,
		allowInsecure:        cfg.AllowInsecureUpstream,
		snapshotPath:         strings.TrimSpace(cfg.RouteSnapshotPath),
		snapshotSigPath:      strings.TrimSpace(cfg.RouteSnapshotSigPath),
		snapshotKeyring:      keyring,
		client: &http.Client{
			Transport: baseTr,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		logger: logger,
	}
	tr.routeState.Store(&teeRouteState{upstreamBase: u})
	if attestedMode {
		if err := setupAttestedUpstream(cfg, tr, isEnclaveBoundary, quoteProvider != nil); err != nil {
			return nil, err
		}
	}
	if tr.snapshotPath != "" {
		if err := tr.reloadRouteSnapshotFromDisk(time.Now().UTC()); err != nil {
			return nil, fmt.Errorf("initial route snapshot load: %w", err)
		}
	}
	return tr, nil
}

func (tr *teeRouter) currentIdentity() *ehbp.Identity {
	tr.mu.RLock()
	defer tr.mu.RUnlock()
	return tr.identity
}

// setIdentity hot-swaps the active keypair cleanly (used by key rotation / tests).
func (tr *teeRouter) setIdentity(id *ehbp.Identity) {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	tr.identity = id
	tr.cachedQuote = nil
	tr.cachedQuoteKey = ""
}

func (tr *teeRouter) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/hpke-keys", tr.handleWellKnownKeys)
	mux.HandleFunc("GET /v1/.well-known/hpke-keys", tr.handleWellKnownKeys)
	mux.HandleFunc("GET /v1/ehbp/keys", tr.handleJSONKeys)
	mux.HandleFunc("GET /v1/ehbp/attestation", tr.handleAttestation)
	mux.HandleFunc("GET "+evidencePathPrefix+"{digest}", tr.handleUpstreamEvidence)
	mux.HandleFunc("GET /healthz", tr.handleHealthz)
	mux.HandleFunc("GET "+gateCountersPath, tr.handleGateCounters)
	mux.HandleFunc("POST /v1/chat/completions", tr.handleInference)
	mux.HandleFunc("POST /v1/responses", tr.handleInference)
	mux.HandleFunc("POST /v1/messages", tr.handleInference)
	return mux
}

func (tr *teeRouter) effectiveBoundary(reportDataHex string) string {
	if tr.boundary == "proxy" {
		return "proxy"
	}
	tr.mu.RLock()
	attested := tr.cachedQuote != nil && tr.cachedQuoteKey == reportDataHex
	tr.mu.RUnlock()
	if attested {
		return tr.boundary
	}
	return "proxy"
}

func (tr *teeRouter) handleWellKnownKeys(w http.ResponseWriter, r *http.Request) {
	id := tr.currentIdentity()
	cfgBytes, err := id.MarshalConfig()
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "server_error", "ehbp_key_unavailable", "Key configuration unavailable")
		return
	}
	fp := ehbp.ConfigFingerprint(cfgBytes)
	sum := ehbp.ConfigSHA256(cfgBytes)
	rd, err := ehbp.ReportDataWithConfinement(id, tr.confinementHash)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "server_error", "ehbp_key_unavailable", "Key configuration unavailable")
		return
	}
	w.Header().Set(headerEHBPKeyID, fp)
	w.Header().Set(ehbp.HeaderKeysSHA256, hex.EncodeToString(sum[:]))
	w.Header().Set(headerEHBPBoundary, tr.effectiveBoundary(hex.EncodeToString(rd[:])))
	w.Header().Set("Cache-Control", "no-store")
	id.ConfigHandler(w, r)
}

func (tr *teeRouter) handleJSONKeys(w http.ResponseWriter, r *http.Request) {
	id := tr.currentIdentity()
	cfgBytes, err := id.MarshalConfig()
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "server_error", "ehbp_key_unavailable", "Key configuration unavailable")
		return
	}
	fp := ehbp.ConfigFingerprint(cfgBytes)
	sum := ehbp.ConfigSHA256(cfgBytes)
	rd, err := ehbp.ReportDataWithConfinement(id, tr.confinementHash)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "server_error", "ehbp_key_unavailable", "Key configuration unavailable")
		return
	}
	rdHex := hex.EncodeToString(rd[:])
	boundary := tr.effectiveBoundary(rdHex)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set(headerEHBPKeyID, fp)
	w.Header().Set(ehbp.HeaderKeysSHA256, hex.EncodeToString(sum[:]))
	w.Header().Set(headerEHBPBoundary, boundary)
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"key_id":            fp,
		"ohttp_keys_sha256": hex.EncodeToString(sum[:]),
		"report_data_hex":   rdHex,
		"config_hex":        hex.EncodeToString(cfgBytes),
		"config_base64":     base64.StdEncoding.EncodeToString(cfgBytes),
		"kem":               "DHKEM(X25519, HKDF-SHA256)",
		"kdf":               "HKDF-SHA256",
		"aead":              "AES-256-GCM",
		"boundary":          boundary,
		"ram_only_key":      tr.ramOnlyKey,
		"strict_zdr":        tr.strictZDR,
	})
}

func (tr *teeRouter) handleAttestation(w http.ResponseWriter, r *http.Request) {
	id := tr.currentIdentity()
	cfgBytes, err := id.MarshalConfig()
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "server_error", "ehbp_key_unavailable", "Key configuration unavailable")
		return
	}
	fp := ehbp.ConfigFingerprint(cfgBytes)
	sum := ehbp.ConfigSHA256(cfgBytes)
	rd, err := ehbp.ReportDataWithConfinement(id, tr.confinementHash)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "server_error", "ehbp_key_unavailable", "Key configuration unavailable")
		return
	}
	bundle := ehbp.TDXAttestationBundle{
		KeyID:                fp,
		OHTTPKeysSHA256:      hex.EncodeToString(sum[:]),
		ReportDataHex:        hex.EncodeToString(rd[:]),
		ModelWeightRootHash:  tr.modelWeightRootHash,
		BinaryZDRProofSHA256: tr.binaryZDRProofSHA256,
		Boundary:             tr.boundary,
		RAMOnlyKey:           tr.ramOnlyKey,
	}
	if tr.hasConfinement {
		bundle.ConfinementHash = hex.EncodeToString(tr.confinementHash[:])
	}
	if tr.quoteProvider != nil {
		tr.mu.RLock()
		cached := tr.cachedQuote
		cachedKey := tr.cachedQuoteKey
		tr.mu.RUnlock()
		var q *ehbp.TDXQuoteResponse
		if cached != nil && cachedKey == bundle.ReportDataHex {
			q = cached
		} else {
			fetched, qErr := tr.quoteProvider.Quote(r.Context(), rd)
			if qErr != nil {
				tr.logger.Error("tdx quote generation failed", "err", qErr)
				writeJSONError(w, http.StatusServiceUnavailable, "api_error", "tdx_quote_unavailable", "Hardware attestation quote unavailable")
				return
			}
			// The quote must commit to exactly the report_data we asked for
			// (SHA256(ohttp-keys) || confinement hash) before we call it attested.
			quoted, rdErr := ehbp.TDXQuoteReportData(fetched.QuoteHex)
			if rdErr != nil || subtle.ConstantTimeCompare(quoted[:], rd[:]) != 1 {
				tr.logger.Error("tdx quote report_data mismatch")
				writeJSONError(w, http.StatusServiceUnavailable, "api_error", "tdx_quote_unavailable", "Hardware attestation quote unavailable")
				return
			}
			tr.mu.Lock()
			tr.cachedQuote = fetched
			tr.cachedQuoteKey = bundle.ReportDataHex
			tr.mu.Unlock()
			q = fetched
		}
		bundle.Attested = true
		bundle.QuoteHex = q.QuoteHex
		bundle.EventLog = q.EventLog
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set(headerEHBPKeyID, fp)
	w.Header().Set(ehbp.HeaderKeysSHA256, bundle.OHTTPKeysSHA256)
	w.Header().Set(headerEHBPBoundary, tr.boundary)
	_ = json.NewEncoder(w).Encode(bundle)
}

func (tr *teeRouter) handleHealthz(w http.ResponseWriter, r *http.Request) {
	id := tr.currentIdentity()
	fp, _ := id.KeyFingerprint()
	st := tr.currentRouteState()
	resp := map[string]any{
		"ok":       true,
		"ehbp":     true,
		"key_id":   fp,
		"boundary": tr.boundary,
	}
	if st != nil && st.version > 0 {
		resp["route_snapshot_version"] = st.version
		resp["route_snapshot_sha256"] = st.sha256
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

func (tr *teeRouter) authorizeInbound(r *http.Request) bool {
	if tr.inboundToken == "" {
		return true
	}
	authz := strings.TrimSpace(r.Header.Get("Authorization"))
	token, ok := strings.CutPrefix(authz, "Bearer ")
	if !ok {
		return false
	}
	token = strings.TrimSpace(token)
	return subtle.ConstantTimeCompare([]byte(token), []byte(tr.inboundToken)) == 1
}

func (tr *teeRouter) handleInference(w http.ResponseWriter, r *http.Request) {
	if !tr.authorizeInbound(r) {
		writeJSONError(w, http.StatusUnauthorized, "authentication_error", "unauthorized", "Missing or invalid inbound bearer token")
		return
	}
	// Every response to a gated request says that this tee-router applied
	// the gated limits; the gateway refuses a gated response without it.
	if gatedHopRequest(r) {
		w.Header().Set(gatedkey.AppliedHeader, gatedkey.AppliedValue)
	}
	id := tr.currentIdentity()
	encVals := r.Header.Values(ehbp.EncapsulatedKeyHeader)
	isEncrypted := len(encVals) > 0

	if !isEncrypted && tr.requireEHBP {
		writeJSONError(w, http.StatusBadRequest, "invalid_request_error", "ehbp_required", "Encrypted EHBP request is required")
		return
	}

	var (
		plainBody  []byte
		respCtx    *ehbp.ResponseContext
		gateCancel context.CancelFunc
	)
	if isEncrypted {
		var err error
		plainBody, respCtx, err = id.DecryptFullRequestBody(r, tr.maxReqBytes)
		if err != nil {
			switch {
			case ehbp.IsKeyConfigError(err):
				ehbp.WriteProblemKeyConfig(w, "stale EHBP key configuration")
			case ehbp.CodeOf(err) == ehbp.ChunkTooLarge:
				writeJSONError(w, http.StatusRequestEntityTooLarge, "invalid_request_error", "request_too_large", "Encrypted request exceeded size limit")
			default:
				writeJSONError(w, http.StatusBadRequest, "invalid_request_error", "ehbp_decrypt_failed", "Invalid encrypted EHBP request")
			}
			return
		}
	} else {
		var err error
		plainBody, err = io.ReadAll(io.LimitReader(r.Body, tr.maxReqBytes+1))
		if err != nil {
			clear(plainBody)
			writeJSONError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request_body", "Failed to read request body")
			return
		}
		if int64(len(plainBody)) > tr.maxReqBytes {
			clear(plainBody)
			writeJSONError(w, http.StatusRequestEntityTooLarge, "invalid_request_error", "request_too_large", "Request exceeded size limit")
			return
		}
	}
	defer clear(plainBody)

	// A gated request (gateway hop header, set for every gated key) is
	// sealed chat only, with reply text only. Its messages are read here;
	// the child-safety gate runs only after the cheap request checks below,
	// so a request those refuse costs no classifier call.
	var gateReply *childgate.Reply
	var gatePromptBytes int64
	var gateMsgs []childgate.Message
	clearGateMsgs := func() {
		for i := range gateMsgs {
			gateMsgs[i] = childgate.Message{}
		}
		gateMsgs = nil
	}
	defer clearGateMsgs()
	gated := gatedHopRequest(r)
	if gated {
		if status, code, msg := gatedRequestRefusal(r.URL.Path, isEncrypted, plainBody); status != 0 {
			clear(plainBody)
			writeJSONError(w, status, "invalid_request_error", code, msg)
			return
		}
		msgs, ok := gateMessages(plainBody)
		if !ok {
			clear(plainBody)
			writeJSONError(w, http.StatusBadRequest, "invalid_request_error", "invalid_json", "Request body must be a JSON object")
			return
		}
		gateMsgs = msgs
		for i := range gateMsgs {
			gatePromptBytes += int64(len(gateMsgs[i].Role) + len(gateMsgs[i].Content))
		}
	}

	expectedModel := strings.TrimSpace(r.Header.Get(headerExpectedModel))
	upstreamModel := strings.TrimSpace(r.Header.Get(headerUpstreamModel))
	var maxOutputCap int64
	for _, hdr := range []string{headerMaxOutputTokens, headerMalibuMaxTokens} {
		rawCap := strings.TrimSpace(r.Header.Get(hdr))
		if rawCap == "" {
			continue
		}
		parsedCap, err := strconv.ParseInt(rawCap, 10, 64)
		if err != nil || parsedCap <= 0 {
			clear(plainBody)
			writeJSONError(w, http.StatusBadRequest, "invalid_request_error", "invalid_max_output_tokens", "Invalid output token cap")
			return
		}
		if maxOutputCap == 0 || parsedCap < maxOutputCap {
			maxOutputCap = parsedCap
		}
	}

	routeState := tr.currentRouteState()
	activeUpstreamBase := routeState.upstreamBase
	attestedMode := tr.attested != nil
	bodyModel := extractPayloadModel(plainBody)
	if len(routeState.allowedModels) > 0 {
		if bodyModel == "" {
			clear(plainBody)
			writeJSONError(w, http.StatusBadRequest, "invalid_request_error", "missing_model", "Missing required model field")
			return
		}
		if _, ok := routeState.allowedModels[strings.ToLower(bodyModel)]; !ok {
			clear(plainBody)
			writeJSONError(w, http.StatusBadRequest, "invalid_request_error", "model_not_allowed", "Model is not permitted by active tee-router route snapshot")
			return
		}
		if expectedModel != "" {
			if _, ok := routeState.allowedModels[strings.ToLower(strings.TrimSpace(expectedModel))]; !ok {
				clear(plainBody)
				writeJSONError(w, http.StatusBadRequest, "invalid_request_error", "model_not_allowed", "Expected model is not permitted by active tee-router route snapshot")
				return
			}
		}
		if upstreamModel != "" {
			if _, ok := routeState.allowedModels[strings.ToLower(strings.TrimSpace(upstreamModel))]; !ok {
				clear(plainBody)
				writeJSONError(w, http.StatusBadRequest, "invalid_request_error", "model_not_allowed", "Upstream model is not permitted by active tee-router route snapshot")
				return
			}
		}
	}
	if len(routeState.modelUpstreams) > 0 {
		for _, cand := range []string{bodyModel, expectedModel, upstreamModel} {
			if target, ok := routeState.modelUpstreams[strings.ToLower(strings.TrimSpace(cand))]; ok && target != nil {
				activeUpstreamBase = target
				break
			}
		}
	}

	loopbackUpstream := !attestedMode && activeUpstreamBase != nil && isLoopbackHost(activeUpstreamBase.Hostname())
	saltModel := upstreamModel
	if saltModel == "" {
		saltModel = bodyModel
	}
	// The engine's honouring of cache_salt is verified only on chat
	// completions; other paths would share one unsalted prefix cache, so
	// they are refused (fail closed) while the enclave cache is on.
	if tr.enclaveCache != enclaveCacheOff && r.URL.Path != "/v1/chat/completions" {
		clear(plainBody)
		writeJSONError(w, http.StatusBadRequest, "invalid_request_error", "enclave_cache_route_unsupported", "This endpoint is not available while the enclave cache is enabled")
		return
	}
	keyFP, _ := id.KeyFingerprint()
	cacheSalt, saltErr := tr.enclaveCacheSalt(r, keyFP, saltModel, loopbackUpstream)
	if saltErr != nil {
		clear(plainBody)
		writeJSONError(w, http.StatusInternalServerError, "server_error", "enclave_cache_unavailable", "Enclave cache salt unavailable")
		return
	}
	preparedBody, isStream, status, errCode, errMsg := prepareUpstreamPayload(
		r.URL.Path, plainBody, expectedModel, upstreamModel, maxOutputCap, tr.strictZDR || isEncrypted,
		loopbackUpstream, cacheSalt,
	)
	clear(plainBody)
	defer clear(preparedBody)
	if status != 0 {
		writeJSONError(w, status, "invalid_request_error", errCode, errMsg)
		return
	}
	if gated {
		withUsage, err := withRunningUsage(preparedBody, wantContinuousUsage(attestedMode, tr.enclaveCache, loopbackUpstream))
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "invalid_request_error", "invalid_json", "Request body must be a JSON object")
			return
		}
		clear(preparedBody)
		preparedBody = withUsage
		defer clear(withUsage)
	}
	if strings.TrimSpace(r.Header.Get(headerRequireStream)) == "1" && !isStream {
		writeJSONError(w, http.StatusBadRequest, "invalid_request_error", "ehbp_stream_required", "Streaming (stream: true) is required when streaming headers are set")
		return
	}
	if gated {
		// The child-safety gate (R038): nothing is sent upstream unless the
		// request passes; the reply is then held back and checked.
		outcome := childgate.Unavailable
		var gateReq *childgate.Request
		if tr.gate != nil {
			outcome, gateReq = tr.gate.CheckRequest(r.Context(), gateMsgs)
		}
		clearGateMsgs()
		if status, code, msg := gateRefusal(outcome); status != 0 {
			errType := "invalid_request_error"
			if status >= 500 {
				errType = "api_error"
			}
			writeJSONError(w, status, errType, code, msg)
			return
		}
		gateReply = gateReq.NewReply()
		defer gateReply.Clear()
		ctx, cancel := context.WithCancel(r.Context())
		defer cancel()
		r = r.WithContext(ctx)
		gateCancel = cancel
	}

	var (
		upResp   *http.Response
		evidence *attestedupstream.Evidence
	)
	if attestedMode {
		var ok bool
		upResp, evidence, ok = tr.doAttested(w, r, preparedBody, isStream)
		if !ok {
			return
		}
	} else {
		var sent bool
		upResp, sent = tr.doPlainUpstream(w, r, activeUpstreamBase, preparedBody, isStream, isEncrypted)
		if !sent {
			return
		}
	}
	defer upResp.Body.Close()
	if gated {
		tr.relayGatedResponse(w, r.Context(), upResp, evidence, id, respCtx, gateReply, gateCancel, cmp.Or(expectedModel, bodyModel), gatePromptBytes)
		return
	}
	tr.relayInferenceResponse(w, upResp, evidence, id, respCtx, isEncrypted, isStream, expectedModel)
}

// doPlainUpstream forwards preparedBody to the configured upstream URL. On
// failure it has already written the error.
func (tr *teeRouter) doPlainUpstream(w http.ResponseWriter, r *http.Request, activeUpstreamBase *url.URL, preparedBody []byte, isStream, isEncrypted bool) (*http.Response, bool) {
	if activeUpstreamBase == nil {
		writeJSONError(w, http.StatusBadGateway, "api_error", "upstream_unavailable", "Inference enclave backend unavailable")
		return nil, false
	}
	targetURL := activeUpstreamBase.ResolveReference(&url.URL{
		Path: r.URL.Path,
	})
	upReq, err := http.NewRequestWithContext(r.Context(), http.MethodPost, targetURL.String(), bytes.NewReader(preparedBody))
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "server_error", "upstream_request_error", "Failed to build upstream request")
		return nil, false
	}
	upReq.Header.Set("Content-Type", "application/json")
	if tr.strictZDR || isEncrypted {
		upReq.Header.Set("Cache-Control", "no-store")
	}
	if isStream {
		upReq.Header.Set("Accept", "text/event-stream")
	} else if acc := strings.TrimSpace(r.Header.Get("Accept")); acc != "" {
		upReq.Header.Set("Accept", acc)
	}
	if tr.upstreamKey != "" {
		upReq.Header.Set("Authorization", "Bearer "+tr.upstreamKey)
	}
	if reqID := strings.TrimSpace(r.Header.Get(headerRequestID)); reqID != "" {
		upReq.Header.Set(headerRequestID, reqID)
	}
	if anthropicVer := strings.TrimSpace(r.Header.Get("Anthropic-Version")); anthropicVer != "" {
		upReq.Header.Set("Anthropic-Version", anthropicVer)
	}
	// Anthropic-Beta can enable upstream features that keep data or reach
	// third parties; never pass it under strict ZDR or for encrypted requests.
	if anthropicBeta := strings.TrimSpace(r.Header.Get("Anthropic-Beta")); anthropicBeta != "" && !tr.strictZDR && !isEncrypted {
		upReq.Header.Set("Anthropic-Beta", anthropicBeta)
	}

	upResp, err := tr.client.Do(upReq)
	if err != nil {
		writeJSONError(w, http.StatusBadGateway, "api_error", "upstream_unavailable", "Inference enclave backend unavailable")
		return nil, false
	}
	return upResp, true
}

// relayInferenceResponse writes upResp to the client, encrypting it for EHBP
// requests. evidence is non-nil for an attested upstream success.
func (tr *teeRouter) relayInferenceResponse(w http.ResponseWriter, upResp *http.Response, evidence *attestedupstream.Evidence, id *ehbp.Identity, respCtx *ehbp.ResponseContext, isEncrypted, isStream bool, expectedModel string) {
	if fp, fpErr := id.KeyFingerprint(); fpErr == nil {
		w.Header().Set(headerEHBPKeyID, fp)
	}
	respBoundary := "proxy"
	if rd, rdErr := ehbp.ReportDataWithConfinement(id, tr.confinementHash); rdErr == nil {
		respBoundary = tr.effectiveBoundary(hex.EncodeToString(rd[:]))
	}
	w.Header().Set(headerEHBPBoundary, respBoundary)

	if !isEncrypted {
		if evidence != nil {
			// Unreachable: attested mode requires EHBP. The evidence must
			// travel inside an encrypted response, so never relay plaintext.
			writeJSONError(w, http.StatusBadRequest, "invalid_request_error", "ehbp_required", "Encrypted EHBP request is required")
			return
		}
		relayPlainResponse(w, upResp, tr.strictZDR)
		return
	}

	if ct := upResp.Header.Get("Content-Type"); ct != "" {
		w.Header().Set("Content-Type", ct)
	}

	if upResp.StatusCode >= 400 {
		errBody, _ := io.ReadAll(io.LimitReader(upResp.Body, defaultMaxErrorRespBytes))
		defer clear(errBody)
		ew, err := id.SetupDerivedResponseEncryption(w, respCtx)
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, "server_error", "ehbp_encrypt_failed", "Failed to encrypt error response")
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		ew.WriteHeader(upResp.StatusCode)
		if len(errBody) > 0 {
			_, _ = ew.Write(errBody)
		}
		_ = ew.Finish()
		return
	}

	isSSEResp := strings.Contains(strings.ToLower(upResp.Header.Get("Content-Type")), "text/event-stream") || isStream
	if isSSEResp {
		w.Header().Add("Trailer", headerUsagePromptTokens)
		w.Header().Add("Trailer", headerUsageCompletionTok)
		w.Header().Add("Trailer", headerUsageCachedPrompt)
		w.Header().Set("Cache-Control", "no-store")
		ew, err := id.SetupDerivedResponseEncryption(w, respCtx)
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, "server_error", "ehbp_encrypt_failed", "Failed to setup encrypted response")
			return
		}
		ew.WriteHeader(upResp.StatusCode)
		if err := writeEvidenceSSEPreamble(ew, evidence); err != nil {
			tr.logger.Warn("tee-router: evidence preamble write failed; omitting EOF sentinel", "err", err)
			return
		}
		usage, streamErr := streamEncryptedSSE(upResp.Body, ew, expectedModel)
		if streamErr == nil {
			_ = ew.Finish()
			if usage.SawUsage {
				w.Header().Set(headerUsagePromptTokens, strconv.FormatInt(usage.Prompt, 10))
				w.Header().Set(headerUsageCompletionTok, strconv.FormatInt(usage.Completion, 10))
				w.Header().Set(headerUsageCachedPrompt, strconv.FormatInt(min(usage.CachedPrompt, usage.Prompt), 10))
			}
		} else {
			tr.logger.Warn("tee-router upstream SSE stream failed; omitting EOF sentinel", "err", streamErr)
		}
		return
	}

	respBody, err := io.ReadAll(io.LimitReader(upResp.Body, defaultMaxNonStreamResp+1))
	defer clear(respBody)
	if err != nil {
		writeJSONError(w, http.StatusBadGateway, "api_error", "upstream_read_failed", "Failed to read inference response")
		return
	}
	if int64(len(respBody)) > defaultMaxNonStreamResp {
		if evidence != nil {
			// Attested: the size follows from the request; never a backend
			// failure against the shared breaker.
			writeJSONError(w, http.StatusRequestEntityTooLarge, "invalid_request_error", "upstream_response_too_large", "Inference response exceeded the size limit; lower max_tokens or logprobs")
			return
		}
		writeJSONError(w, http.StatusBadGateway, "api_error", "upstream_response_too_large", "Inference response exceeded limit")
		return
	}
	if usage := extractUsageFromJSON(respBody); usage.SawUsage {
		w.Header().Set(headerUsagePromptTokens, strconv.FormatInt(usage.Prompt, 10))
		w.Header().Set(headerUsageCompletionTok, strconv.FormatInt(usage.Completion, 10))
		w.Header().Set(headerUsageCachedPrompt, strconv.FormatInt(usage.CachedPrompt, 10))
	}
	scrubbedResp := scrubResponseModel(respBody, expectedModel)
	defer clear(scrubbedResp)
	if evidence == nil {
		if stripped, changed := withoutEvidenceField(scrubbedResp); changed {
			defer clear(stripped)
			scrubbedResp = stripped
		}
	} else {
		withEv, evErr := withEvidenceField(scrubbedResp, evidence)
		if evErr != nil {
			for _, h := range []string{headerUsagePromptTokens, headerUsageCompletionTok, headerUsageCachedPrompt, headerUpstreamAttestation, headerUpstreamEvidence} {
				w.Header().Del(h)
			}
			writeJSONError(w, http.StatusBadGateway, "api_error", "upstream_invalid_response", "Inference response is not a JSON object")
			return
		}
		defer clear(withEv)
		scrubbedResp = withEv
	}
	ew, err := id.SetupDerivedResponseEncryption(w, respCtx)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "server_error", "ehbp_encrypt_failed", "Failed to setup encrypted response")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	ew.WriteHeader(upResp.StatusCode)
	if len(scrubbedResp) > 0 {
		_, _ = ew.Write(scrubbedResp)
	}
	_ = ew.Finish()
}

func relayPlainResponse(w http.ResponseWriter, upResp *http.Response, strictZDR bool) {
	for _, h := range []string{"Content-Type", "Cache-Control"} {
		if v := upResp.Header.Get(h); v != "" {
			w.Header().Set(h, v)
		}
	}
	if strictZDR {
		w.Header().Set("Cache-Control", "no-store")
	}
	w.WriteHeader(upResp.StatusCode)
	flusher, canFlush := w.(http.Flusher)
	buf := make([]byte, 32*1024)
	defer clear(buf)
	for {
		n, err := upResp.Body.Read(buf)
		if n > 0 {
			if _, wErr := w.Write(buf[:n]); wErr != nil {
				return
			}
			if canFlush {
				flusher.Flush()
			}
		}
		if err != nil {
			return
		}
	}
}

const (
	teeStreamReaderInitialBytes = 16 << 10
	teeStreamLineKeepBytes      = 64 << 10
	teeStreamMaxEmptyReads      = 100
)

// teeStreamLineReader reads SSE lines separated by LF, CRLF, or bare CR with
// a hard length cap and a 16 KiB initial buffer (avoiding a 64 KiB up-front
// allocation per stream). Call Clear() when done to zero buffers for ZDR.
type teeStreamLineReader struct {
	src        io.Reader
	buf        []byte
	start      int
	end        int
	acc        []byte
	maxLine    int
	eof        bool
	pendingCR  bool
	overflowed bool
}

func newTEEStreamLineReader(src io.Reader, maxLine int) *teeStreamLineReader {
	size := teeStreamReaderInitialBytes
	if maxLine > 0 && maxLine < size {
		size = maxLine
	}
	return &teeStreamLineReader{
		src:     src,
		buf:     make([]byte, size),
		maxLine: maxLine,
	}
}

func (r *teeStreamLineReader) Clear() {
	clear(r.buf)
	if r.acc != nil {
		clear(r.acc[:cap(r.acc)])
		r.acc = nil
	}
	r.start, r.end = 0, 0
}

// appendAcc appends src to r.acc, clamping growth to maxLine and zeroing any
// replaced backing array so plaintext bytes are never left unzeroed on the heap.
func (r *teeStreamLineReader) appendAcc(src []byte) {
	if need := len(r.acc) + len(src); need > cap(r.acc) {
		newCap := cap(r.acc) * 2
		if newCap < teeStreamReaderInitialBytes {
			newCap = teeStreamReaderInitialBytes
		}
		if newCap < need {
			newCap = need
		}
		if r.maxLine > 0 && newCap > r.maxLine {
			newCap = r.maxLine
		}
		next := make([]byte, len(r.acc), newCap)
		copy(next, r.acc)
		if r.acc != nil {
			clear(r.acc[:cap(r.acc)])
		}
		r.acc = next
	}
	r.acc = append(r.acc, src...)
}

func (r *teeStreamLineReader) fill() error {
	if r.eof {
		return io.EOF
	}
	if r.start > 0 {
		remaining := copy(r.buf, r.buf[r.start:r.end])
		clear(r.buf[remaining:r.end])
		r.start = 0
		r.end = remaining
	}
	for i := 0; i < teeStreamMaxEmptyReads; i++ {
		n, err := r.src.Read(r.buf[r.end:])
		r.end += n
		if err == io.EOF {
			r.eof = true
			return nil
		}
		if err != nil {
			return err
		}
		if n > 0 {
			return nil
		}
	}
	return io.ErrNoProgress
}

func (r *teeStreamLineReader) ReadLine() (string, bool, error) {
	if r.overflowed {
		return "", false, bufio.ErrTooLong
	}
	if cap(r.acc) > teeStreamLineKeepBytes {
		clear(r.acc[:cap(r.acc)])
		r.acc = nil
	}
	r.acc = r.acc[:0]
	accumulating := false

	for {
		if r.pendingCR {
			if r.start < r.end {
				if r.buf[r.start] == '\n' {
					r.start++
				}
				r.pendingCR = false
			} else if r.eof {
				r.pendingCR = false
			} else {
				if err := r.fill(); err != nil {
					return "", false, err
				}
				continue
			}
		}

		avail := r.buf[r.start:r.end]
		if len(avail) == 0 {
			if r.eof {
				if accumulating && len(r.acc) > 0 {
					s := string(r.acc)
					clear(r.acc)
					r.acc = r.acc[:0]
					return s, true, nil
				}
				return "", false, nil
			}
			if err := r.fill(); err != nil {
				return "", false, err
			}
			continue
		}

		for i, b := range avail {
			if b == '\n' || b == '\r' {
				lineBytes := avail[:i]
				r.start += i + 1
				if b == '\r' {
					if r.start < r.end {
						if r.buf[r.start] == '\n' {
							r.start++
						}
					} else {
						r.pendingCR = true
					}
				}
				if !accumulating {
					if len(lineBytes) > r.maxLine {
						r.overflowed = true
						r.Clear()
						return "", false, bufio.ErrTooLong
					}
					return string(lineBytes), true, nil
				}
				if len(r.acc)+len(lineBytes) > r.maxLine {
					r.overflowed = true
					r.Clear()
					return "", false, bufio.ErrTooLong
				}
				r.appendAcc(lineBytes)
				s := string(r.acc)
				clear(r.acc)
				r.acc = r.acc[:0]
				return s, true, nil
			}
		}

		if len(r.acc)+len(avail) > r.maxLine {
			r.overflowed = true
			r.Clear()
			return "", false, bufio.ErrTooLong
		}
		accumulating = true
		r.appendAcc(avail)
		r.start = r.end
		if r.eof {
			s := string(r.acc)
			clear(r.acc)
			r.acc = r.acc[:0]
			return s, true, nil
		}
		if err := r.fill(); err != nil {
			return "", false, err
		}
	}
}

func streamEncryptedSSE(body io.Reader, ew *ehbp.DerivedResponseWriter, expectedModel string) (usageCounts, error) {
	var usage usageCounts
	reader := newTEEStreamLineReader(body, maxSSELineBytes)
	defer reader.Clear()

	var eventBuf bytes.Buffer
	defer func() {
		clear(eventBuf.Bytes())
		eventBuf.Reset()
	}()
	var dataLines []string

	flushEvent := func() error {
		if eventBuf.Len() == 0 {
			return nil
		}
		if len(dataLines) > 0 {
			payload := strings.TrimSpace(strings.Join(dataLines, "\n"))
			if payload != "" && payload != "[DONE]" {
				if u := extractUsageFromJSON([]byte(payload)); u.SawUsage {
					if u.Prompt > usage.Prompt {
						usage.Prompt = u.Prompt
					}
					if u.Completion > usage.Completion {
						usage.Completion = u.Completion
					}
					if u.CachedPrompt > usage.CachedPrompt {
						usage.CachedPrompt = u.CachedPrompt
					}
					usage.SawUsage = true
				}
			}
		}
		padded := padSSEBucket(eventBuf.Bytes())
		_, err := ew.Write(padded)
		clear(padded)
		clear(eventBuf.Bytes())
		eventBuf.Reset()
		dataLines = dataLines[:0]
		if err != nil {
			return err
		}
		ew.Flush()
		return nil
	}

	firstLine := true
	for {
		line, ok, readErr := reader.ReadLine()
		if readErr != nil {
			return usage, readErr
		}
		if !ok {
			break
		}
		if firstLine {
			line = strings.TrimPrefix(line, "\ufeff")
			firstLine = false
		}
		// Only tee-router writes the evidence comment (as the first event);
		// an upstream copy is dropped so it can never be mistaken for it.
		if strings.HasPrefix(line, ":") && strings.Contains(line, evidenceCommentMarker) {
			continue
		}
		if rest, ok := strings.CutPrefix(line, "data:"); ok {
			trimmed := strings.TrimSpace(rest)
			dataLines = append(dataLines, trimmed)
			if expectedModel != "" && trimmed != "" && trimmed != "[DONE]" {
				scrubbed := scrubResponseModel([]byte(trimmed), expectedModel)
				line = "data: " + string(scrubbed)
				clear(scrubbed)
			}
		}
		eventBuf.WriteString(line)
		eventBuf.WriteByte('\n')
		if line == "" {
			if err := flushEvent(); err != nil {
				return usage, err
			}
			continue
		}
	}
	if eventBuf.Len() > 0 {
		if err := flushEvent(); err != nil {
			return usage, err
		}
	}
	return usage, nil
}

func scrubResponseModel(raw []byte, expectedModel string) []byte {
	expectedModel = strings.TrimSpace(expectedModel)
	if expectedModel == "" || len(raw) == 0 {
		return raw
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil || obj == nil {
		return raw
	}
	changed := false
	if _, hasModel := obj["model"]; hasModel {
		if b, err := json.Marshal(expectedModel); err == nil {
			obj["model"] = b
			changed = true
		}
	}
	if _, hasFP := obj["system_fingerprint"]; hasFP {
		delete(obj, "system_fingerprint")
		changed = true
	}
	if !changed {
		return raw
	}
	out, err := json.Marshal(obj)
	if err != nil {
		return raw
	}
	return out
}

func extractPayloadModel(raw []byte) string {
	var envelope struct {
		Model string `json:"model"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return ""
	}
	return strings.TrimSpace(envelope.Model)
}

func prepareUpstreamPayload(
	path string,
	raw []byte,
	expectedModel, upstreamModel string,
	maxOutputCap int64,
	strictZDR bool,
	localRuntimeUpstream bool,
	cacheSalt string,
) (out []byte, isStream bool, status int, errCode, errMsg string) {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil || obj == nil {
		return nil, false, http.StatusBadRequest, "invalid_json", "Request body must be a JSON object"
	}

	var bodyModel string
	if rawModel, ok := obj["model"]; ok {
		if err := json.Unmarshal(rawModel, &bodyModel); err != nil {
			return nil, false, http.StatusBadRequest, "invalid_model", "Request model must be a string"
		}
	}
	bodyModel = strings.TrimSpace(bodyModel)
	if bodyModel == "" {
		return nil, false, http.StatusBadRequest, "missing_model", "Missing required model field"
	}

	if expectedModel != "" && !strings.EqualFold(bodyModel, expectedModel) {
		return nil, false, http.StatusBadRequest, "ehbp_model_mismatch", "Encrypted payload model does not match routed model"
	}

	if upstreamModel != "" {
		encodedModel, _ := json.Marshal(upstreamModel)
		obj["model"] = encodedModel
	}

	if rawN, ok := obj["n"]; ok && !bytes.Equal(bytes.TrimSpace(rawN), []byte("null")) {
		var nVal int64
		if err := json.Unmarshal(rawN, &nVal); err != nil || nVal != 1 {
			return nil, false, http.StatusBadRequest, "invalid_n", "Only n=1 is supported"
		}
	}
	delete(obj, "best_of")

	if rawStream, ok := obj["stream"]; ok {
		var s bool
		if err := json.Unmarshal(rawStream, &s); err != nil {
			return nil, false, http.StatusBadRequest, "invalid_stream", "Request stream field must be a boolean"
		}
		isStream = s
	}

	if isStream && path == "/v1/chat/completions" {
		streamOpts := map[string]any{"include_usage": true}
		if rawOpts, ok := obj["stream_options"]; ok && !bytes.Equal(bytes.TrimSpace(rawOpts), []byte("null")) {
			var existing map[string]any
			if err := json.Unmarshal(rawOpts, &existing); err == nil && existing != nil {
				existing["include_usage"] = true
				streamOpts = existing
			}
		}
		optsBytes, _ := json.Marshal(streamOpts)
		obj["stream_options"] = optsBytes
	}

	if maxOutputCap > 0 {
		hasMax := clampPositiveIntField(obj, "max_tokens", maxOutputCap)
		hasMaxComp := clampPositiveIntField(obj, "max_completion_tokens", maxOutputCap)
		hasMaxOut := clampPositiveIntField(obj, "max_output_tokens", maxOutputCap)
		if path == "/v1/responses" {
			if !hasMaxOut {
				b, _ := json.Marshal(maxOutputCap)
				obj["max_output_tokens"] = b
			}
		} else if !hasMax && !hasMaxComp {
			b, _ := json.Marshal(maxOutputCap)
			obj["max_tokens"] = b
		}
	}

	if strictZDR {
		// Confined ZDR (#13): no upstream conversation state. A request that
		// asks for stored state is refused rather than silently answered
		// without it (malibu-core#40).
		if rawPrev, ok := obj["previous_response_id"]; ok && !jsonNullOrEmptyString(rawPrev) {
			return nil, false, http.StatusBadRequest, "zdr_stateful_unsupported", "previous_response_id is not supported on zero-data-retention routes"
		}
		if rawStore, ok := obj["store"]; ok && bytes.Equal(bytes.TrimSpace(rawStore), []byte("true")) {
			return nil, false, http.StatusBadRequest, "zdr_stateful_unsupported", "store=true is not supported on zero-data-retention routes"
		}
		// Responses conversations and background jobs, Anthropic containers,
		// and MCP servers keep state upstream or send prompts to third
		// parties, even with store=false.
		for _, field := range []string{"conversation", "container", "mcp_servers"} {
			if raw, ok := obj[field]; ok && !jsonNullOrEmptyString(raw) {
				return nil, false, http.StatusBadRequest, "zdr_stateful_unsupported", field + " is not supported on zero-data-retention routes"
			}
		}
		if rawBG, ok := obj["background"]; ok && bytes.Equal(bytes.TrimSpace(rawBG), []byte("true")) {
			return nil, false, http.StatusBadRequest, "zdr_stateful_unsupported", "background=true is not supported on zero-data-retention routes"
		}
		// Stored prompts and hosted search reach stored objects or third
		// parties upstream.
		for _, field := range []string{"prompt", "web_search_options", "plugins"} {
			if raw, ok := obj[field]; ok && !jsonNullOrEmptyString(raw) {
				return nil, false, http.StatusBadRequest, "zdr_stateful_unsupported", field + " is not supported on zero-data-retention routes"
			}
		}
		// Only client-executed tools: a hosted tool (MCP, code interpreter,
		// file or web search, server tools) keeps state or sends the prompt
		// to a third party upstream.
		if rawTools, ok := obj["tools"]; ok && !jsonNullOrEmptyString(rawTools) {
			if t, bad := firstHostedTool(rawTools); bad {
				return nil, false, http.StatusBadRequest, "zdr_stateful_unsupported", "tool type " + strconv.Quote(t) + " is not supported on zero-data-retention routes"
			}
		}
		// Isolate KV/prefix caches: buyer cache controls never reach the
		// upstream; only an enclave-derived cache_salt may (enclave_cache.go).
		delete(obj, "prompt_cache_key")
		delete(obj, "prompt_cache_retention")
		delete(obj, "cache_control")
		delete(obj, "cache_salt")
		delete(obj, "previous_response_id")
		delete(obj, "store")
		for k, rawNested := range obj {
			if len(rawNested) == 0 {
				continue
			}
			dec := json.NewDecoder(bytes.NewReader(rawNested))
			dec.UseNumber()
			var parsed any
			if dec.Decode(&parsed) == nil && stripNestedCacheFields(parsed) {
				if reencoded, mErr := json.Marshal(parsed); mErr == nil {
					obj[k] = reencoded
				}
			}
		}
		if path != "/v1/messages" {
			obj["store"] = json.RawMessage("false")
		}
		// cache_prompt is a local-runtime (llama.cpp) field: disable it on every
		// path for a loopback runtime, and never send it to a remote https
		// upstream whose strict schema would reject it with HTTP 400. A vLLM
		// runtime's prefix cache must stay disabled in deploy config unless
		// --enclave-cache=vllm-salt scopes it per credential (enclave_cache.go).
		if localRuntimeUpstream {
			obj["cache_prompt"] = json.RawMessage("false")
		} else {
			delete(obj, "cache_prompt")
		}
		if cacheSalt != "" && localRuntimeUpstream {
			encodedSalt, _ := json.Marshal(cacheSalt)
			obj["cache_salt"] = encodedSalt
		}
	}

	encoded, err := json.Marshal(obj)
	if err != nil {
		return nil, false, http.StatusBadRequest, "invalid_json", "Failed to serialize request payload"
	}
	return encoded, isStream, 0, "", ""
}

func stripNestedCacheFields(v any) bool {
	changed := false
	switch node := v.(type) {
	case map[string]any:
		for _, banned := range []string{"cache_control", "prompt_cache_key", "prompt_cache_retention", "cache_salt"} {
			if _, ok := node[banned]; ok {
				delete(node, banned)
				changed = true
			}
		}
		for childKey, child := range node {
			// Preserve user tool JSON-schema definitions (parameters / input_schema).
			if childKey == "parameters" || childKey == "input_schema" {
				continue
			}
			if stripNestedCacheFields(child) {
				changed = true
			}
		}
	case []any:
		for _, elem := range node {
			if stripNestedCacheFields(elem) {
				changed = true
			}
		}
	}
	return changed
}

func padSSEBucket(raw []byte) []byte {
	if len(raw) == 0 {
		return raw
	}
	rem := len(raw) % ssePaddingBucketBytes
	if rem == 0 {
		return raw
	}
	padNeeded := ssePaddingBucketBytes - rem
	if padNeeded < 3 {
		padNeeded += ssePaddingBucketBytes
	}
	out := make([]byte, len(raw)+padNeeded)
	copy(out, raw)
	out[len(raw)] = ':'
	for i := len(raw) + 1; i < len(out)-1; i++ {
		out[i] = ' '
	}
	out[len(out)-1] = '\n'
	return out
}

func clampPositiveIntField(obj map[string]json.RawMessage, field string, capVal int64) bool {
	raw, ok := obj[field]
	if !ok || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return false
	}
	var val int64
	if err := json.Unmarshal(raw, &val); err != nil || val > capVal || val <= 0 {
		b, _ := json.Marshal(capVal)
		obj[field] = b
	}
	return true
}

func extractUsageFromJSON(raw []byte) usageCounts {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(raw, &top); err != nil || top == nil {
		return usageCounts{}
	}
	if usageRaw, ok := top["usage"]; ok && !bytes.Equal(bytes.TrimSpace(usageRaw), []byte("null")) {
		if u := parseUsageObject(usageRaw); u.SawUsage {
			return u
		}
	}
	if msgRaw, ok := top["message"]; ok && !bytes.Equal(bytes.TrimSpace(msgRaw), []byte("null")) {
		var msg map[string]json.RawMessage
		if err := json.Unmarshal(msgRaw, &msg); err == nil && msg != nil {
			if usageRaw, ok := msg["usage"]; ok {
				if u := parseUsageObject(usageRaw); u.SawUsage {
					return u
				}
			}
		}
	}
	if respRaw, ok := top["response"]; ok && !bytes.Equal(bytes.TrimSpace(respRaw), []byte("null")) {
		var resp map[string]json.RawMessage
		if err := json.Unmarshal(respRaw, &resp); err == nil && resp != nil {
			if usageRaw, ok := resp["usage"]; ok {
				if u := parseUsageObject(usageRaw); u.SawUsage {
					return u
				}
			}
		}
	}
	return usageCounts{}
}

func parseUsageObject(raw json.RawMessage) usageCounts {
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil || m == nil {
		return usageCounts{}
	}
	var out usageCounts
	if p, ok := numberField(m, "prompt_tokens"); ok {
		out.Prompt = p
		out.SawUsage = true
		out.CachedPrompt = nestedNumberField(m, "prompt_tokens_details", "cached_tokens")
	} else if p, ok := numberField(m, "input_tokens"); ok {
		out.Prompt = p
		out.SawUsage = true
		if cached := nestedNumberField(m, "input_tokens_details", "cached_tokens"); cached > 0 {
			// OpenAI Responses: input_tokens already includes cached tokens.
			out.CachedPrompt = cached
		} else {
			// Anthropic Messages: input_tokens excludes cache reads and
			// cache writes, which are billed as prompt tokens too.
			read, _ := numberField(m, "cache_read_input_tokens")
			created, _ := numberField(m, "cache_creation_input_tokens")
			out.Prompt += read + created
			out.CachedPrompt = read
		}
	}
	if out.CachedPrompt < 0 || out.CachedPrompt > out.Prompt {
		out.CachedPrompt = 0
	}
	if c, ok := numberField(m, "completion_tokens"); ok {
		out.Completion = c
		out.SawUsage = true
	} else if c, ok := numberField(m, "output_tokens"); ok {
		out.Completion = c
		out.SawUsage = true
	}
	return out
}

func nestedNumberField(m map[string]any, outer, inner string) int64 {
	nested, ok := m[outer].(map[string]any)
	if !ok {
		return 0
	}
	v, _ := numberField(nested, inner)
	return v
}

func jsonNullOrEmptyString(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) || bytes.Equal(trimmed, []byte(`""`))
}

func numberField(m map[string]any, key string) (int64, bool) {
	v, ok := m[key]
	if !ok || v == nil {
		return 0, false
	}
	switch n := v.(type) {
	case float64:
		if n < 0 {
			return 0, false
		}
		return int64(n), true
	case int64:
		if n < 0 {
			return 0, false
		}
		return n, true
	default:
		return 0, false
	}
}

func writeJSONError(w http.ResponseWriter, status int, errType, code, msg string) {
	// An error is never attested content.
	w.Header().Del(headerUpstreamAttestation)
	w.Header().Del(headerUpstreamEvidence)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]any{
			"type":    errType,
			"code":    code,
			"message": msg,
		},
	})
}

func envOrDefault(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

func main() {
	var cfg config
	flag.StringVar(&cfg.ListenAddr, "listen", envOrDefault("TEE_ROUTER_LISTEN", "127.0.0.1:18443"), "Listen host:port")
	cfg.UpstreamPolicyB64 = strings.TrimSpace(os.Getenv(envUpstreamPolicyB64))
	cfg.UpstreamPolicySHA256 = strings.TrimSpace(os.Getenv(envUpstreamPolicySHA256))
	requireAttested, err := parseRequireAttested(os.Getenv(envRequireAttestedUpstream))
	if err != nil {
		fmt.Fprintln(os.Stderr, "tee-router:", err)
		os.Exit(1)
	}
	cfg.RequireAttestedUpstream = requireAttested
	upstreamDefault := "http://127.0.0.1:8000"
	if cfg.attestedUpstreamPolicyConfigured() {
		// Attested mode has no plaintext upstream; an explicit value is refused.
		upstreamDefault = ""
	}
	flag.StringVar(&cfg.UpstreamBaseURL, "upstream", envOrDefault("TEE_ROUTER_UPSTREAM_URL", upstreamDefault), "Upstream inference base URL (https:// or loopback); must be unset in attested upstream mode")
	flag.StringVar(&cfg.UpstreamAPIKey, "upstream-api-key", strings.TrimSpace(os.Getenv("TEE_ROUTER_UPSTREAM_API_KEY")), "Optional upstream bearer API key")
	flag.StringVar(&cfg.InboundAuthToken, "inbound-auth-token", strings.TrimSpace(os.Getenv("TEE_ROUTER_INBOUND_TOKEN")), "Inbound bearer token required from gateway")
	flag.BoolVar(&cfg.AllowUnauthenticatedInbound, "allow-unauthenticated-inbound", strings.EqualFold(os.Getenv("TEE_ROUTER_ALLOW_UNAUTHENTICATED_INBOUND"), "true") || os.Getenv("TEE_ROUTER_ALLOW_UNAUTHENTICATED_INBOUND") == "1", "Allow unauthenticated inbound requests (dev/test only)")
	flag.StringVar(&cfg.Boundary, "boundary", envOrDefault("TEE_ROUTER_BOUNDARY", "proxy"), "Reported EHBP boundary label (default proxy; set tee only inside verified enclave)")
	flag.BoolVar(&cfg.AllowInsecureUpstream, "allow-insecure-upstream", strings.EqualFold(os.Getenv("TEE_ROUTER_ALLOW_INSECURE_UPSTREAM"), "true") || os.Getenv("TEE_ROUTER_ALLOW_INSECURE_UPSTREAM") == "1", "Allow non-loopback plain HTTP upstream URLs (dev/test only)")
	flag.StringVar(&cfg.KeyFile, "key-file", strings.TrimSpace(os.Getenv("TEE_ROUTER_KEY_FILE")), "Optional path to persisted EHBP identity JSON (ephemeral memory key if empty)")
	requireEHBPDefault := true
	if raw := strings.TrimSpace(os.Getenv("TEE_ROUTER_REQUIRE_EHBP")); raw != "" {
		requireEHBPDefault = strings.EqualFold(raw, "true") || raw == "1"
	}
	flag.BoolVar(&cfg.RequireEHBP, "require-ehbp", requireEHBPDefault, "Reject unencrypted inference requests")
	strictZDRDefault := true
	if raw := strings.TrimSpace(os.Getenv("TEE_ROUTER_STRICT_ZDR")); raw != "" {
		strictZDRDefault = strings.EqualFold(raw, "true") || raw == "1"
	}
	flag.BoolVar(&cfg.StrictZDR, "strict-zdr", strictZDRDefault, "Enforce strict ZDR cache isolation (disable prompt/KV caching and upstream store)")
	flag.StringVar(&cfg.TDXQuoteSocket, "tdx-quote-socket", strings.TrimSpace(os.Getenv("TEE_ROUTER_TDX_QUOTE_SOCKET")), "Optional dstack/tappd Unix socket for Intel TDX report_data quote binding")
	flag.StringVar(&cfg.ConfinementProfileHash, "confinement-profile-hash", strings.TrimSpace(os.Getenv("TEE_ROUTER_CONFINEMENT_HASH")), "Optional 64-hex SHA-256 hash of the active seccomp/Landlock confinement profile")
	flag.StringVar(&cfg.ModelWeightRootHash, "model-weight-root-hash", strings.TrimSpace(os.Getenv("TEE_ROUTER_MODEL_WEIGHT_ROOT_HASH")), "Optional 64-hex dm-verity root hash of verified model weights (#18)")
	flag.StringVar(&cfg.BinaryZDRProofSHA256, "binary-zdr-proof-sha256", strings.TrimSpace(os.Getenv("TEE_ROUTER_BINARY_ZDR_PROOF_SHA256")), "Optional 64-hex SHA-256 digest of the Tier 3 binary ZDR proof (#15)")
	flag.StringVar(&cfg.EnclaveCache, "enclave-cache", envOrDefault("TEE_ROUTER_ENCLAVE_CACHE", enclaveCacheOff), "Enclave KV cache mode: off (default) or vllm-salt (loopback vLLM-compatible engine only; per-buyer cache_salt from a RAM-only boot secret)")
	flag.Int64Var(&cfg.MaxRequestBytes, "max-request-bytes", defaultMaxRequestBytes, "Maximum decrypted request size in bytes")
	flag.DurationVar(&cfg.HeaderTimeout, "header-timeout", defaultUpstreamHeaderWait, "Upstream response header timeout")
	flag.StringVar(&cfg.RouteSnapshotPath, "route-snapshot", strings.TrimSpace(os.Getenv("TEE_ROUTER_ROUTE_SNAPSHOT")), "Optional path to signed versioned route snapshot JSON for zero-downtime hot-reload")
	flag.StringVar(&cfg.RouteSnapshotSigPath, "route-snapshot-sig", strings.TrimSpace(os.Getenv("TEE_ROUTER_ROUTE_SNAPSHOT_SIG")), "Optional path to route snapshot Ed25519 signature sidecar (defaults to <route-snapshot>.sig)")
	drainFlag := flag.String("shutdown-drain-seconds", "", "SIGTERM HTTP drain bound, 1-360 seconds (env "+envShutdownDrain+"; default 15)")
	flag.StringVar(&cfg.RouteSnapshotPublicKeysJSON, "route-snapshot-public-keys", strings.TrimSpace(os.Getenv("TEE_ROUTER_ROUTE_SNAPSHOT_PUBLIC_KEYS")), "JSON object mapping key_id -> base64 Ed25519 public key for route snapshot verification")
	flag.Parse()
	cfg.ClassifierURL = strings.TrimSpace(os.Getenv(envClassifierURL))
	cfg.GateProvisional = os.Getenv(envGateProvisional) == "1"

	logger := slog.New(slog.NewJSONHandler(os.Stderr, nil))

	shutdownDrain, err := parseShutdownDrain(*drainFlag, os.Getenv(envShutdownDrain))
	if err != nil {
		logger.Error("invalid shutdown drain", "err", err)
		os.Exit(1)
	}

	cfg.KeyFile = strings.TrimSpace(cfg.KeyFile)
	boundaryLower := strings.ToLower(strings.TrimSpace(cfg.Boundary))
	if (boundaryLower == "enclave" || boundaryLower == "tee") && cfg.KeyFile != "" {
		logger.Error("enclave/tee boundary requires RAM-only HPKE keys; --key-file must be empty")
		os.Exit(1)
	}
	var id *ehbp.Identity
	if cfg.KeyFile != "" {
		id, err = loadPersistedIdentity(cfg.KeyFile)
	} else {
		id, err = ehbp.NewIdentity()
	}
	if err != nil {
		logger.Error("failed to initialize ehbp identity", "err", err)
		os.Exit(1)
	}

	router, err := newTEERouter(id, cfg, logger)
	if err != nil {
		logger.Error("invalid tee-router configuration", "err", err)
		os.Exit(1)
	}

	srv := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           router.handler(),
		ReadHeaderTimeout: defaultUpstreamDialTimeout,
	}

	fp, _ := id.KeyFingerprint()
	logger.Info("tee-router listening", "addr", cfg.ListenAddr, "key_id", fp, "require_ehbp", cfg.RequireEHBP, "attested_upstream", router.attested != nil, "shutdown_drain", shutdownDrain.String())

	errCh := make(chan error, 1)
	go func() {
		if serveErr := srv.ListenAndServe(); serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			errCh <- serveErr
		}
	}()

	if router.snapshotPath != "" {
		hupCh := make(chan os.Signal, 1)
		signal.Notify(hupCh, syscall.SIGHUP)
		defer signal.Stop(hupCh)
		go func() {
			for range hupCh {
				if err := router.reloadRouteSnapshotFromDisk(time.Now().UTC()); err != nil {
					logger.Warn("tee-router SIGHUP route snapshot reload rejected; keeping active snapshot", "err", err)
				} else if st := router.currentRouteState(); st != nil {
					logger.Info("tee-router SIGHUP route snapshot reloaded", "version", st.version, "sha256", st.sha256)
				}
			}
		}()
	}

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	select {
	case sig := <-sigCh:
		logger.Info("tee-router shutting down", "signal", sig.String())
		ctx, cancel := context.WithTimeout(context.Background(), shutdownDrain)
		defer cancel()
		if err := srv.Shutdown(ctx); err != nil {
			logger.Warn("tee-router drain bound reached; exiting with connections still open", "drain", shutdownDrain.String(), "err", err)
		}
	case serveErr := <-errCh:
		logger.Error("tee-router stopped", "err", serveErr)
		os.Exit(1)
	}
}

// firstHostedTool reports the first tool in a tools array that is not
// executed by the client. Client-executed tools are OpenAI function and
// custom tools, Anthropic custom tools (no type, or "custom"), Anthropic
// versioned client-executed tools (bash_*, text_editor_*, computer_*, memory_*,
// where the client executes all file/shell/memory operations locally; bare
// "memory" without a version suffix is refused), and the Responses
// client-executed coding-agent tools computer_use_preview, local_shell, shell,
// and apply_patch. tee-router fronts self-hosted enclave inference engines
// that return tool calls directly to the client without hosted execution; for
// shell and apply_patch, any non-null container field or any environment other
// than {"type":"local"} (e.g. container_auto) is refused as hosted execution.
// A tools value that is not an array of objects is refused.
func firstHostedTool(raw json.RawMessage) (string, bool) {
	var tools []map[string]json.RawMessage
	if err := json.Unmarshal(raw, &tools); err != nil {
		return "invalid", true
	}
	for _, tool := range tools {
		var typ string
		if rawType, ok := tool["type"]; ok {
			if err := json.Unmarshal(rawType, &typ); err != nil {
				return "invalid", true
			}
		}
		switch {
		case typ == "", typ == "function", typ == "custom", typ == "computer_use_preview", typ == "local_shell":
		case typ == "shell":
			if !isClientOnlyShellTool(tool) {
				return typ, true
			}
		case typ == "apply_patch":
			if len(tool) != 1 {
				return typ, true
			}
		case strings.HasPrefix(typ, "bash_"), strings.HasPrefix(typ, "text_editor_"), strings.HasPrefix(typ, "computer_"), strings.HasPrefix(typ, "memory_"):
		default:
			return typ, true
		}
	}
	return "", false
}

// isClientOnlyShellTool permits only {"type":"shell"} or
// {"type":"shell","environment":null|{"type":"local"}} with no extra keys
// (refusing container, container_reference, skills, network_policy, etc.).
func isClientOnlyShellTool(tool map[string]json.RawMessage) bool {
	for k, v := range tool {
		switch k {
		case "type":
		case "environment":
			if !isStrictLocalOrNullEnvironment(v) {
				return false
			}
		default:
			return false
		}
	}
	return true
}

func isStrictLocalOrNullEnvironment(raw json.RawMessage) bool {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return true
	}
	var env map[string]json.RawMessage
	if err := json.Unmarshal(raw, &env); err != nil || len(env) != 1 {
		return false
	}
	var typ string
	if err := json.Unmarshal(env["type"], &typ); err != nil {
		return false
	}
	return typ == "local"
}

// scanSSELines is a bufio.SplitFunc for SSE: a line ends at LF, CRLF or a
// bare CR, and a UTF-8 BOM at the very start of the stream is dropped.
func scanSSELines(data []byte, atEOF bool) (advance int, token []byte, err error) {
	if atEOF && len(data) == 0 {
		return 0, nil, nil
	}
	for i, b := range data {
		switch b {
		case '\n':
			return i + 1, data[:i], nil
		case '\r':
			if i+1 < len(data) {
				if data[i+1] == '\n' {
					return i + 2, data[:i], nil
				}
				return i + 1, data[:i], nil
			}
			if atEOF {
				return i + 1, data[:i], nil
			}
			return 0, nil, nil // need one more byte to tell CR from CRLF
		}
	}
	if atEOF {
		return len(data), data, nil
	}
	return 0, nil, nil
}
