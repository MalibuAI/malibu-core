package router

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"strings"
	"time"
)

const (
	// ehbpAttestationPath is served by tee-router (TDXAttestationBundle) and
	// passed through unchanged, so `macprovider-verify tee --url <gateway>`
	// reads the keys and the attestation bundle of the same tee-router.
	ehbpAttestationPath = "/v1/ehbp/attestation"
	// Same cap as the verifier's response limit (verify/internal/tee).
	ehbpMaxAttestationBytes = 1 << 20
	// A fresh TDX quote is generated on a key change, so allow more than the
	// 5s key-discovery budget.
	ehbpAttestationTimeout = 15 * time.Second
)

var errEHBPAttestationUpstream = errors.New("tee attestation endpoint unusable")

// handleEHBPAttestation passes GET /v1/ehbp/attestation through to the
// tee-router selected exactly like key discovery (matchEHBPTEEModel: the
// EHBP-enabled router-backend model named by X-Malibu-Model or ?model=, else
// the default). Like key discovery it needs no client credentials and sends
// none upstream. The upstream status and JSON body are returned unchanged.
func (s *Server) handleEHBPAttestation(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	if !s.cfg.Features.EHBP.Enabled {
		writeError(w, http.StatusNotFound, "not_found", "ehbp_disabled", "EHBP is disabled")
		return
	}
	m, isTEE, err := s.matchEHBPTEEModel(r.Context(), ehbpInboundModel(r))
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "api_error", "coordinator_unavailable", "Coordinator status unavailable")
		return
	}
	if !isTEE {
		writeError(w, http.StatusNotFound, "not_found", "ehbp_attestation_unavailable", "No TEE EHBP model is configured")
		return
	}
	status, body, err := s.fetchEHBPUpstreamAttestation(r.Context(), strings.TrimRight(m.EHBPUpstreamURL, "/"))
	if err != nil {
		writeError(w, http.StatusBadGateway, "api_error", "ehbp_attestation_unavailable", "TEE attestation unavailable")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

func (s *Server) fetchEHBPUpstreamAttestation(ctx context.Context, baseURL string) (int, []byte, error) {
	reqCtx, cancel := context.WithTimeout(ctx, ehbpAttestationTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, baseURL+ehbpAttestationPath, nil)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Accept-Encoding", "identity")
	resp, err := s.ehbpNoRedirectClient().Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 599 || (resp.StatusCode >= 300 && resp.StatusCode < 400) {
		return 0, nil, errEHBPAttestationUpstream
	}
	if mediaType, _, mtErr := mime.ParseMediaType(resp.Header.Get("Content-Type")); mtErr != nil || mediaType != "application/json" {
		return 0, nil, errEHBPAttestationUpstream
	}
	if ce := strings.TrimSpace(resp.Header.Get("Content-Encoding")); ce != "" && !strings.EqualFold(ce, "identity") {
		return 0, nil, errEHBPAttestationUpstream
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, ehbpMaxAttestationBytes+1))
	if err != nil || len(body) > ehbpMaxAttestationBytes || !json.Valid(body) {
		return 0, nil, errEHBPAttestationUpstream
	}
	return resp.StatusCode, body, nil
}
