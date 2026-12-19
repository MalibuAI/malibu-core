package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/augstar/macprovider-ehbp"
	"github.com/augstar/macprovider-gateway/internal/attestedupstream"
)

// Attested upstream mode (malibu-core#18).
//
// When TEE_ROUTER_UPSTREAM_POLICY_SHA256 is set, tee-router sends inference
// only to a backend adapter that verifies each backend instance (CPU TEE quote
// against the policy's allowlist, GPU evidence, a fresh nonce) and encrypts the
// request to that instance's attested key. There is no plaintext upstream URL
// in this mode and no fallback: if no instance verifies, the request fails.
//
// Every successful response names the evidence it was served under, as
// "sha256:<hex>" of the evidence bundle, in three places:
//   - X-Malibu-Upstream-Evidence response header (convenience; not protected);
//   - inside the EHBP-encrypted body, so the client knows tee-router itself
//     wrote it: as the first SSE event, a comment line
//     ": malibu-upstream-evidence sha256:<hex>", or, for a JSON response, as
//     the top-level string field "malibu_upstream_evidence";
//   - GET /v1/ehbp/upstream-evidence/sha256:<hex> returns the bundle bytes,
//     which the client hashes and compares.
const (
	envUpstreamPolicyB64    = "TEE_ROUTER_UPSTREAM_POLICY_B64"
	envUpstreamPolicySHA256 = "TEE_ROUTER_UPSTREAM_POLICY_SHA256"
	// envRequireAttestedUpstream, set literally in a measured compose, makes
	// tee-router refuse to start in plain (unattested upstream) mode.
	envRequireAttestedUpstream = "TEE_ROUTER_REQUIRE_ATTESTED_UPSTREAM"

	headerUpstreamAttestation = "X-Malibu-Upstream-Attestation"
	headerUpstreamEvidence    = "X-Malibu-Upstream-Evidence"
	headerUpstreamPolicy      = "X-Malibu-Upstream-Policy-SHA256"
	upstreamAttestedValue     = "gpu-tee-attested"

	evidenceCommentMarker = "malibu-upstream-evidence"
	evidenceSSEComment    = ": " + evidenceCommentMarker + " "
	evidenceJSONField     = "malibu_upstream_evidence"
	evidencePathPrefix    = "/v1/ehbp/upstream-evidence/"

	// Bundles stay fetchable for an hour after their last use.
	evidenceStoreItems = 512
	evidenceStoreBytes = 64 << 20
	evidenceStoreTTL   = time.Hour
)

// attestedUpstreamPolicyConfigured reports whether either policy value is set.
func (c config) attestedUpstreamPolicyConfigured() bool {
	return strings.TrimSpace(c.UpstreamPolicyB64) != "" || strings.TrimSpace(c.UpstreamPolicySHA256) != ""
}

// setupAttestedUpstream validates the attested-mode configuration and builds
// the adapter. It is called from newTEERouter before anything else is built.
func setupAttestedUpstream(cfg config, tr *teeRouter, isEnclaveBoundary bool, hasQuote bool) error {
	if strings.TrimSpace(cfg.UpstreamPolicyB64) == "" || strings.TrimSpace(cfg.UpstreamPolicySHA256) == "" {
		return fmt.Errorf("attested upstream needs both %s and %s", envUpstreamPolicyB64, envUpstreamPolicySHA256)
	}
	if strings.TrimSpace(cfg.UpstreamBaseURL) != "" {
		return errors.New("attested upstream mode has no plaintext upstream: TEE_ROUTER_UPSTREAM_URL / --upstream must be unset")
	}
	if cfg.AllowUnauthenticatedInbound || strings.TrimSpace(cfg.InboundAuthToken) == "" {
		return errors.New("attested upstream mode requires an inbound token (no --allow-unauthenticated-inbound)")
	}
	if !isEnclaveBoundary || !hasQuote {
		return errors.New("attested upstream mode requires the tee or enclave boundary with a TDX quote source")
	}
	if !cfg.RequireEHBP || !cfg.StrictZDR {
		return errors.New("attested upstream mode requires --require-ehbp and --strict-zdr")
	}
	if strings.TrimSpace(cfg.RouteSnapshotPath) != "" {
		return errors.New("attested upstream mode does not take a route snapshot: the policy fixes the upstream")
	}
	if mode, err := parseEnclaveCacheMode(cfg.EnclaveCache); err != nil || mode != enclaveCacheOff {
		return errors.New("attested upstream mode requires --enclave-cache=off")
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(cfg.UpstreamPolicyB64))
	if err != nil {
		return fmt.Errorf("%s is not standard base64", envUpstreamPolicyB64)
	}
	defer clear(raw)
	policy, err := attestedupstream.LoadPolicy(raw, strings.TrimSpace(cfg.UpstreamPolicySHA256))
	if err != nil {
		return err
	}
	// The adapter talks to an untrusted relay: bound response headers.
	adapterClient := tr.client
	if t, ok := tr.client.Transport.(*http.Transport); ok {
		bounded := t.Clone()
		bounded.MaxResponseHeaderBytes = maxAdapterResponseHeaderBytes
		c := *tr.client
		c.Transport = bounded
		adapterClient = &c
	}
	up, err := attestedupstream.New(policy, attestedupstream.Deps{
		HTTP:   adapterClient,
		APIKey: strings.TrimSpace(cfg.UpstreamAPIKey),
		Logger: tr.logger,
	})
	if err != nil {
		return err
	}
	tr.attested = up
	tr.attestedPolicy = policy
	tr.evidence = attestedupstream.NewStore(evidenceStoreItems, evidenceStoreBytes, evidenceStoreTTL, nil)
	return nil
}

// doAttested sends preparedBody through the adapter. It returns the response
// in *http.Response form for the shared relay code, and the evidence, which is
// non-nil whenever the status is below 400. On failure it has already written
// the error.
func (tr *teeRouter) doAttested(w http.ResponseWriter, r *http.Request, preparedBody []byte, isStream bool) (*http.Response, *attestedupstream.Evidence, bool) {
	// The attested upstream serves chat completions only. Refuse other
	// routes here, as a client error the gateway relays without counting it
	// against the route's breaker (same code as the enclave cache uses).
	if r.URL.Path != "/v1/chat/completions" {
		writeJSONError(w, http.StatusBadRequest, "invalid_request_error", "enclave_cache_route_unsupported", "This endpoint is not available on this TEE route; use /v1/chat/completions")
		return nil, nil, false
	}
	model := extractPayloadModel(preparedBody)
	canonical, ok := tr.attestedPolicy.CanonicalModel(model)
	if !ok {
		writeJSONError(w, http.StatusBadRequest, "invalid_request_error", "model_not_allowed", "Model is not served by this attested upstream")
		return nil, nil, false
	}
	if canonical != model {
		rewritten, err := withModelField(preparedBody, canonical)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", "Request body must be a JSON object")
			return nil, nil, false
		}
		defer clear(rewritten)
		preparedBody, model = rewritten, canonical
	}
	res, err := tr.attested.Do(r.Context(), &attestedupstream.Request{
		Path:      r.URL.Path,
		Model:     model,
		Body:      preparedBody,
		Stream:    isStream,
		RequestID: strings.TrimSpace(r.Header.Get(headerRequestID)),
	})
	if err != nil {
		if errors.Is(err, attestedupstream.ErrNoAttestedInstance) {
			tr.logger.Warn("tee-router: no backend instance passed attestation")
			writeJSONError(w, http.StatusBadGateway, "api_error", "upstream_attestation_failed", "No attested inference backend is available")
			return nil, nil, false
		}
		if errors.Is(err, attestedupstream.ErrResponseTooLarge) {
			writeJSONError(w, http.StatusRequestEntityTooLarge, "invalid_request_error", "upstream_response_too_large", "Inference response exceeded the size limit; lower max_tokens or logprobs")
			return nil, nil, false
		}
		if errors.Is(err, attestedupstream.ErrRequestRefused) {
			writeJSONError(w, http.StatusBadRequest, "invalid_request_error", "upstream_rejected", "Request rejected by the inference backend")
			return nil, nil, false
		}
		if r.Context().Err() != nil {
			// The client went away; nothing is billed or relayed.
			return nil, nil, false
		}
		tr.logger.Warn("tee-router: attested upstream failed", "err", truncateForLog(err.Error()))
		writeJSONError(w, http.StatusBadGateway, "api_error", "upstream_unavailable", "Inference enclave backend unavailable")
		return nil, nil, false
	}
	if res == nil || res.Body == nil {
		writeJSONError(w, http.StatusBadGateway, "api_error", "upstream_unavailable", "Inference enclave backend unavailable")
		return nil, nil, false
	}
	if res.StatusCode < 100 || res.StatusCode > 599 {
		_ = res.Body.Close()
		tr.logger.Error("tee-router: adapter returned an invalid status; refusing")
		writeJSONError(w, http.StatusBadGateway, "api_error", "upstream_unavailable", "Inference enclave backend unavailable")
		return nil, nil, false
	}
	// Only an exact 200 is attested content. Anything else is an error whose
	// body did not come out of the attested instance's encrypted channel, so
	// it is replaced by a generic error and never carries evidence.
	if res.StatusCode != http.StatusOK {
		_ = res.Body.Close()
		status, errType, code, msg := attestedErrorStatus(res.StatusCode)
		writeJSONError(w, status, errType, code, msg)
		return nil, nil, false
	}
	if reason := tr.checkEvidence(res.Evidence); reason != "" {
		_ = res.Body.Close()
		tr.logger.Error("tee-router: adapter evidence refused", "reason", reason)
		writeJSONError(w, http.StatusBadGateway, "api_error", "upstream_attestation_failed", "No attested inference backend is available")
		return nil, nil, false
	}
	hdr := res.Header
	if hdr == nil {
		hdr = http.Header{}
	}
	tr.evidence.Put(res.Evidence)
	w.Header().Set(headerUpstreamAttestation, upstreamAttestedValue)
	w.Header().Set(headerUpstreamEvidence, res.Evidence.DigestString())
	return &http.Response{StatusCode: http.StatusOK, Header: hdr, Body: res.Body}, res.Evidence, true
}

// attestedErrorStatus maps a non-200 adapter status to what the client gets.
// The body is always generic (never the relay's) and carries no evidence.
// Request-shaped refusals stay 4xx, so the gateway relays them without
// counting a backend failure; 429 and 5xx are kept; anything else (a 1xx-3xx
// that is not 200, or a 401/402/403/404 that means our backend access is
// broken) is a 502 backend failure.
func attestedErrorStatus(status int) (int, string, string, string) {
	switch status {
	case http.StatusBadRequest, http.StatusRequestEntityTooLarge, http.StatusUnsupportedMediaType, http.StatusUnprocessableEntity:
		return status, "invalid_request_error", "upstream_rejected", "Request rejected by the inference backend"
	}
	if status == http.StatusTooManyRequests || (status >= 500 && status <= 599) {
		return status, "api_error", "upstream_error", "Inference backend returned an error"
	}
	return http.StatusBadGateway, "api_error", "upstream_error", "Inference backend returned an error"
}

// checkEvidence enforces, in public measured code, the invariants a verifier
// relies on, whatever the adapter does. It re-parses the bundle bytes it will
// serve (attestedupstream.Open: strict, every Seal rule) and checks the bytes
// hash to the digest, were sealed for the loaded policy, are unexpired, reuse
// one verification for at most MaxEvidenceTTL, and do not report a revoked or
// out-of-date platform. It returns "" when ev is acceptable.
func (tr *teeRouter) checkEvidence(ev *attestedupstream.Evidence) string {
	if ev == nil {
		return "missing"
	}
	if sha256.Sum256(ev.Bundle) != ev.Digest {
		return "digest mismatch"
	}
	env, err := attestedupstream.Open(ev.Bundle)
	if err != nil {
		return "malformed bundle"
	}
	if env.PolicySHA256 != tr.attestedPolicy.SHA256Hex() {
		return "policy mismatch"
	}
	now := time.Now().UTC()
	if !now.Before(env.ExpiresAt) || env.VerifiedAt.After(now.Add(time.Minute)) {
		return "outside validity window"
	}
	if env.ExpiresAt.Sub(env.VerifiedAt) > attestedupstream.MaxEvidenceTTL {
		return "validity window too long"
	}
	if !attestedupstream.TCBAcceptable(env.CPU.TCBStatus) {
		return "platform TCB not acceptable"
	}
	return ""
}

// withModelField returns body with its top-level "model" set to model.
func withModelField(body []byte, model string) ([]byte, error) {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(body, &obj); err != nil || obj == nil {
		return nil, errors.New("not a JSON object")
	}
	defer func() {
		for k, v := range obj {
			clear(v)
			delete(obj, k)
		}
	}()
	for k := range obj {
		if strings.EqualFold(k, "model") {
			delete(obj, k)
		}
	}
	obj["model"], _ = json.Marshal(model)
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(obj); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

// maxAdapterResponseHeaderBytes bounds the response headers the adapter's
// HTTP client accepts from the relay.
const maxAdapterResponseHeaderBytes = 64 << 10

// truncateForLog bounds an adapter error in a log line: it may carry
// relay-chosen text.
func truncateForLog(s string) string {
	const max = 512
	if len(s) <= max {
		return s
	}
	cut := max
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "…(truncated)"
}

// parseRequireAttested reads TEE_ROUTER_REQUIRE_ATTESTED_UPSTREAM. Any value
// it does not recognise is an error, so a typo can never start plain mode.
func parseRequireAttested(v string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "", "false", "0":
		return false, nil
	case "true", "1":
		return true, nil
	}
	return false, fmt.Errorf("%s must be true or false", envRequireAttestedUpstream)
}

// writeEvidenceSSEPreamble writes the evidence comment as the first event of
// an encrypted SSE stream.
func writeEvidenceSSEPreamble(ew *ehbp.DerivedResponseWriter, ev *attestedupstream.Evidence) error {
	if ev == nil {
		return nil
	}
	padded := padSSEBucket([]byte(evidenceSSEComment + ev.DigestString() + "\n\n"))
	if _, err := ew.Write(padded); err != nil {
		return err
	}
	ew.Flush()
	return nil
}

// withEvidenceField sets the top-level "malibu_upstream_evidence" field of a
// JSON object response, replacing any copy the backend sent. A body that is
// not a JSON object is refused: the evidence must travel inside the
// encrypted response.
func withEvidenceField(raw []byte, ev *attestedupstream.Evidence) ([]byte, error) {
	if ev == nil {
		return raw, nil
	}
	// json.Unmarshal rejects trailing data and avoids a decoder buffer copy
	// of the plaintext; the encoder writes into a buffer this function owns
	// and does not HTML-escape model output.
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil || obj == nil {
		return nil, errors.New("attested response is not a JSON object")
	}
	digest, _ := json.Marshal(ev.DigestString())
	dropEvidenceKeys(obj)
	obj[evidenceJSONField] = digest
	var buf bytes.Buffer
	buf.Grow(len(raw) + len(digest) + len(evidenceJSONField) + 8)
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	err := enc.Encode(obj)
	for k, v := range obj {
		clear(v)
		delete(obj, k)
	}
	if err != nil {
		clear(buf.Bytes())
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

// withoutEvidenceField removes a top-level "malibu_upstream_evidence" field
// that an upstream planted, so only tee-router can ever write it. changed is
// false (and raw returned) when it has no such field or is not a JSON object.
func withoutEvidenceField(raw []byte) ([]byte, bool) {
	// No byte precheck: a JSON escape or a Unicode case-fold variant can spell
	// the key without its plain bytes, so every body is parsed.
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil || obj == nil {
		return raw, false
	}
	defer func() {
		for k, v := range obj {
			clear(v)
			delete(obj, k)
		}
	}()
	if !dropEvidenceKeys(obj) {
		return raw, false
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(obj); err != nil {
		return []byte(`{}`), true
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), true
}

// dropEvidenceKeys deletes every key equal to the evidence field under
// Unicode case folding (a case-insensitive decoder would read any of them),
// and reports whether it deleted one.
func dropEvidenceKeys(obj map[string]json.RawMessage) bool {
	dropped := false
	for k := range obj {
		if strings.EqualFold(k, evidenceJSONField) {
			delete(obj, k)
			dropped = true
		}
	}
	return dropped
}

// handleUpstreamEvidence serves GET /v1/ehbp/upstream-evidence/{digest}.
// The bundle is content-addressed: the client checks its sha256.
func (tr *teeRouter) handleUpstreamEvidence(w http.ResponseWriter, r *http.Request) {
	if !tr.authorizeInbound(r) {
		writeJSONError(w, http.StatusUnauthorized, "authentication_error", "unauthorized", "Missing or invalid inbound bearer token")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	if tr.evidence == nil {
		writeJSONError(w, http.StatusNotFound, "not_found", "upstream_evidence_unavailable", "This route has no attested upstream")
		return
	}
	d, ok := attestedupstream.ParseDigest(strings.TrimPrefix(r.URL.Path, evidencePathPrefix))
	if !ok {
		writeJSONError(w, http.StatusBadRequest, "invalid_request_error", "invalid_evidence_digest", "Evidence digest must be sha256:<64 lowercase hex>")
		return
	}
	bundle, ok := tr.evidence.Get(d)
	if !ok {
		writeJSONError(w, http.StatusNotFound, "not_found", "upstream_evidence_not_found", "Evidence is no longer held; it is kept for one hour after last use")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set(headerUpstreamPolicy, tr.attestedPolicy.SHA256Hex())
	_, _ = w.Write(bundle)
}
