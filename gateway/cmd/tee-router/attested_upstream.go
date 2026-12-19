package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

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
	up, err := attestedupstream.New(policy, attestedupstream.Deps{
		HTTP:   tr.client,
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
	model := extractPayloadModel(preparedBody)
	if !tr.attestedPolicy.AllowsModel(model) {
		writeJSONError(w, http.StatusBadRequest, "invalid_request_error", "model_not_allowed", "Model is not served by this attested upstream")
		return nil, nil, false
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
		if errors.Is(err, context.Canceled) {
			return nil, nil, false
		}
		tr.logger.Warn("tee-router: attested upstream failed", "err", err)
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
		status := res.StatusCode
		if status != http.StatusTooManyRequests && status < 500 {
			status = http.StatusBadGateway
		}
		writeJSONError(w, status, "api_error", "upstream_error", "Inference backend returned an error")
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

// checkEvidence enforces, in public measured code, the invariants a verifier
// relies on, whatever the adapter does: the bundle hashes to the digest, it
// was sealed for the loaded policy, it has not expired, and one verification
// is reused for at most MaxEvidenceTTL. It returns "" when ev is acceptable.
func (tr *teeRouter) checkEvidence(ev *attestedupstream.Evidence) string {
	if ev == nil {
		return "missing"
	}
	if sha256.Sum256(ev.Bundle) != ev.Digest {
		return "digest mismatch"
	}
	if ev.PolicySHA256 != tr.attestedPolicy.SHA256Hex() {
		return "policy mismatch"
	}
	now := time.Now().UTC()
	if ev.VerifiedAt.IsZero() || ev.ExpiresAt.IsZero() || !now.Before(ev.ExpiresAt) || ev.VerifiedAt.After(now.Add(time.Minute)) {
		return "outside validity window"
	}
	if ev.ExpiresAt.Sub(ev.VerifiedAt) > attestedupstream.MaxEvidenceTTL {
		return "validity window too long"
	}
	return ""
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
	if !bytes.Contains(raw, []byte(evidenceJSONField)) {
		return raw, false
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil || obj == nil {
		return raw, false
	}
	if _, ok := obj[evidenceJSONField]; !ok {
		return raw, false
	}
	delete(obj, evidenceJSONField)
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(obj); err != nil {
		return []byte(`{}`), true
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), true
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
