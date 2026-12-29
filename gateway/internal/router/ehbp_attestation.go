package router

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"sync"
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
	// A successful bundle is reused for this long per upstream, so repeated
	// requests do not each ask tee-router for a quote. Keep it short: after a
	// key rotation the cached bundle no longer matches the served keys.
	ehbpAttestationCacheTTL = 5 * time.Second
	// tee-router's error code for a quote it could not produce (503).
	ehbpQuoteUnavailableCode = "tdx_quote_unavailable"
)

var errEHBPAttestationUpstream = errors.New("tee attestation endpoint unusable")

type ehbpAttestationResult struct {
	status int
	body   []byte
	err    error
}

type ehbpAttestationFlight struct {
	done    chan struct{}
	res     ehbpAttestationResult
	waiters int // callers that joined; guarded by ehbpAttestationState.mu
}

type ehbpAttestationCacheEntry struct {
	body      []byte
	expiresAt time.Time
}

// ehbpAttestationState is keyed by upstream base URL.
type ehbpAttestationState struct {
	mu      sync.Mutex
	flights map[string]*ehbpAttestationFlight
	cache   map[string]ehbpAttestationCacheEntry
}

// handleEHBPAttestation passes GET /v1/ehbp/attestation through to the
// tee-router selected exactly like key discovery (matchEHBPTEEModel: the
// EHBP-enabled router-backend model named by X-Malibu-Model or ?model=, else
// the default). Like key discovery it needs no client credentials and sends
// none upstream. A 200 bundle, or tee-router's own 503 quote-unavailable
// error, is returned unchanged; anything else becomes a 502.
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
	if s.publicStatsLimits != nil || s.regionalStatsLimits != nil || s.regionalKeylessLimits != nil {
		verifiedKeyID := ""
		if s.isTrustedRegionalIngress(r) {
			if v, ok := s.resolveVerifiedRegionalKey(r); ok {
				verifiedKeyID = v.KeyID
			}
		}
		decision := s.publicReadRateDecision(r, ehbpAttestationPath, verifiedKeyID, s.now())
		if !decision.Admitted {
			w.Header().Set("Retry-After", strconv.Itoa(max(1, decision.RetryAfterSeconds)))
			writeError(w, http.StatusTooManyRequests, "rate_limit_error", "rate_limited", "Too many attestation requests")
			return
		}
	}
	m, isTEE, err := s.matchEHBPTEEModel(r.Context(), ehbpInboundModel(r))
	if err != nil {
		writeServiceUnavailable(w, r, writeError)
		return
	}
	if !isTEE {
		writeError(w, http.StatusNotFound, "not_found", "ehbp_attestation_unavailable", "No TEE EHBP model is configured")
		return
	}
	res := s.ehbpAttestation.get(r.Context(), strings.TrimRight(m.EHBPUpstreamURL, "/"), s.now, s.fetchEHBPUpstreamAttestation)
	if res.err != nil {
		writeError(w, http.StatusBadGateway, "api_error", "ehbp_attestation_unavailable", "TEE attestation unavailable")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(res.status)
	_, _ = w.Write(res.body)
}

// get returns the cached 200 bundle for baseURL, or joins (or starts) the one
// in-flight upstream fetch for it. The fetch is detached from the caller's
// cancellation so one caller leaving does not fail the others.
func (st *ehbpAttestationState) get(
	ctx context.Context,
	baseURL string,
	now func() time.Time,
	fetch func(context.Context, string) (int, []byte, error),
) ehbpAttestationResult {
	st.mu.Lock()
	if e, ok := st.cache[baseURL]; ok && now().Before(e.expiresAt) {
		st.mu.Unlock()
		return ehbpAttestationResult{status: http.StatusOK, body: e.body}
	}
	f, joined := st.flights[baseURL]
	if !joined {
		if st.flights == nil {
			st.flights = make(map[string]*ehbpAttestationFlight)
		}
		f = &ehbpAttestationFlight{done: make(chan struct{})}
		st.flights[baseURL] = f
	} else {
		f.waiters++
	}
	st.mu.Unlock()

	if !joined {
		// Like the /v1/models coalescer: the deferred cleanup always removes
		// the flight and releases its waiters, also when fetch panics (the
		// panic then continues to the request's recover middleware and the
		// waiters see an error).
		completedNormally := false
		defer func() {
			st.mu.Lock()
			if !completedNormally {
				f.res = ehbpAttestationResult{err: errEHBPAttestationUpstream}
			} else if f.res.err == nil && f.res.status == http.StatusOK {
				if st.cache == nil {
					st.cache = make(map[string]ehbpAttestationCacheEntry)
				}
				st.cache[baseURL] = ehbpAttestationCacheEntry{body: f.res.body, expiresAt: now().Add(ehbpAttestationCacheTTL)}
			}
			delete(st.flights, baseURL)
			close(f.done)
			st.mu.Unlock()
		}()
		status, body, err := fetch(context.WithoutCancel(ctx), baseURL)
		f.res = ehbpAttestationResult{status: status, body: body, err: err}
		completedNormally = true
		return f.res
	}
	select {
	case <-f.done:
		return f.res
	case <-ctx.Done():
		return ehbpAttestationResult{err: ctx.Err()}
	}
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
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusServiceUnavailable {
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
	if resp.StatusCode == http.StatusServiceUnavailable && !isEHBPQuoteUnavailable(body) {
		return 0, nil, errEHBPAttestationUpstream
	}
	return resp.StatusCode, body, nil
}

// isEHBPQuoteUnavailable reports whether body is tee-router's
// {"error":{"code":"tdx_quote_unavailable",...}} error.
func isEHBPQuoteUnavailable(body []byte) bool {
	var e struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	return json.Unmarshal(body, &e) == nil && e.Error.Code == ehbpQuoteUnavailableCode
}
