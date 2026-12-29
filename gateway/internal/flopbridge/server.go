package flopbridge

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// BridgeProofHeader carries the HMAC-SHA256 signed FLOP channel settlement proof
	// from flop-bridge to the gateway router (never forwarded to buyers).
	BridgeProofHeader = "X-Malibu-Flop-Proof"

	telQueueCap      = 256
	telWorkers       = 2
	telMaxAttempts   = 2
	telRetryBackoff  = 100 * time.Millisecond
	telSubmitTimeout = 5 * time.Second
	telDrainTimeout  = 5 * time.Second
)

func DeterministicBridgeTelemetryID(ch, tx string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(ch) + "\x00" + strings.TrimSpace(tx)))
	return "bridge:" + hex.EncodeToString(sum[:])[:32]
}

type bridgeTelemetryEvent struct {
	RequestID  string `json:"request_id"`
	Proof      string `json:"proof"`
	Model      string `json:"model"`
	ExecutedAt string `json:"executed_at,omitempty"`
}

// BridgeProofPayload is the signed settlement attribution payload emitted on
// completed FLOP channel turns when BridgeProofSecret is configured.
type BridgeProofPayload struct {
	PubkeyHex        string  `json:"pubkey_hex"`
	MinerSS58        string  `json:"miner_ss58"`
	ChannelID        string  `json:"channel_id"`
	SettleTx         string  `json:"settle_tx"`
	FlopGN           float64 `json:"flop_gn"`
	PromptTokens     int     `json:"prompt_tokens"`
	CompletionTokens int     `json:"completion_tokens"`
	TS               int64   `json:"ts"`
}

// SignBridgeProof encodes payload as base64url(json) and signs it with HMAC-SHA256
// hex using secret: `<base64url(payload)>.<hmac_sha256_hex>`.
func SignBridgeProof(secret string, payload BridgeProofPayload) (string, error) {
	if strings.TrimSpace(secret) == "" {
		return "", errors.New("bridge proof secret is empty")
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	encoded := base64.RawURLEncoding.EncodeToString(raw)
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(encoded))
	sigHex := hex.EncodeToString(mac.Sum(nil))
	return encoded + "." + sigHex, nil
}

// Server exposes an OpenAI-compatible HTTP endpoint backed by FLOP Network
// direct compute-channel sessions.
type Server struct {
	cfg          Config
	apiKeyDigest [32]byte
	selector     *Selector
	runner       SessionRunner
	queue        *WalletQueue
	logger       *log.Logger
	mux          *http.ServeMux

	prewarmMu     sync.Mutex
	prewarmCancel context.CancelFunc
	prewarmWG     sync.WaitGroup
	prewarmNow    func() time.Time
	prewarmDelay  time.Duration
	prewarmOpens  []time.Time

	telemetryMu      sync.Mutex
	telemetryClosed  bool
	telemetryCh      chan bridgeTelemetryEvent
	telemetryCancel  context.CancelFunc
	telemetryWG      sync.WaitGroup
	telemetryClient  *http.Client
	telemetryDropped atomic.Uint64
}

// NewServer constructs a validated FLOP bridge HTTP handler. If runner is nil
// and wallet/node config is valid, it instantiates NodeRunner automatically.
func NewServer(cfg Config, runner SessionRunner, httpClient *http.Client, logger *log.Logger) (*Server, error) {
	cfg.ApplyDefaults()
	if err := cfg.ResolveEnv(); err != nil {
		return nil, err
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	selector, err := NewSelector(cfg, httpClient)
	if err != nil {
		return nil, err
	}
	if runner == nil {
		if cfg.Session.Pool.Enabled {
			pr, err := NewPoolRunner(cfg)
			if err != nil {
				return nil, err
			}
			runner = pr
		} else {
			nr, err := NewNodeRunner(cfg)
			if err != nil {
				return nil, err
			}
			runner = nr
		}
	}
	if logger == nil {
		logger = log.Default()
	}
	concurrency := 1
	if cfg.Session.Pool.Enabled && cfg.Session.Pool.MaxConcurrency > 1 {
		concurrency = cfg.Session.Pool.MaxConcurrency
	}
	s := &Server{
		cfg:          cfg,
		apiKeyDigest: sha256.Sum256([]byte(cfg.APIKey)),
		selector:     selector,
		runner:       runner,
		queue:        NewWalletQueueWithConcurrency(concurrency, cfg.Session.MaxQueueDepth),
		logger:       logger,
		mux:          http.NewServeMux(),
		prewarmNow:   time.Now,
		prewarmDelay: 2 * time.Second,
	}
	s.mux.HandleFunc("/healthz", s.handleHealthz)
	s.mux.HandleFunc("/v1/models", s.handleModels)
	s.mux.HandleFunc("/v1/chat/completions", s.handleChatCompletions)
	if strings.TrimSpace(cfg.BridgeTelemetryURL) != "" {
		tc := httpClient
		if tc == nil {
			tc = NewSafeHTTPClient(telSubmitTimeout, cfg.Runner.AllowLoopbackMiners || isLoopbackEndpointURL(cfg.BridgeTelemetryURL))
		}
		tCtx, tCancel := context.WithCancel(context.Background())
		s.telemetryCancel, s.telemetryClient, s.telemetryCh = tCancel, tc, make(chan bridgeTelemetryEvent, telQueueCap)
		for i := 0; i < telWorkers; i++ {
			s.telemetryWG.Add(1)
			go s.runBridgeTelemetryWorker(tCtx)
		}
		if strings.TrimSpace(cfg.BridgeTelemetryToken) == "" {
			s.logger.Printf("WARNING: flop-bridge bridge_telemetry_url set without bridge_telemetry_token")
		}
	}
	if cfg.Session.Pool.Enabled && len(cfg.Session.Pool.PrewarmModels) > 0 {
		if prewarmer, ok := runner.(PrewarmablePoolRunner); ok {
			ctx, cancel := context.WithCancel(context.Background())
			s.prewarmCancel = cancel
			s.prewarmWG.Add(1)
			go s.runPrewarmer(ctx, prewarmer)
		}
	}
	return s, nil
}

// ServeHTTP dispatches HTTP requests to registered bridge routes.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mux.ServeHTTP(w, r)
}

// Close gracefully stops background prewarming and shuts down any persistent
// session pool worker. Safe to call more than once.
func (s *Server) Close(ctx context.Context) error {
	s.prewarmMu.Lock()
	cancel := s.prewarmCancel
	s.prewarmCancel = nil
	s.prewarmMu.Unlock()
	if cancel != nil {
		cancel()
	}
	s.prewarmWG.Wait()

	s.telemetryMu.Lock()
	hasTel, tCancel := s.telemetryCh != nil, s.telemetryCancel
	if !s.telemetryClosed && hasTel {
		s.telemetryClosed = true
		close(s.telemetryCh)
	}
	s.telemetryMu.Unlock()
	if hasTel {
		dCtx, dCancel := context.WithTimeout(ctx, telDrainTimeout)
		done := make(chan struct{})
		go func() { s.telemetryWG.Wait(); close(done) }()
		select {
		case <-done:
		case <-dCtx.Done():
			if tCancel != nil {
				tCancel()
			}
			select {
			case <-done:
			case <-ctx.Done():
			}
		}
		dCancel()
		if tCancel != nil {
			tCancel()
		}
	}

	if pool, ok := s.runner.(PooledSessionRunner); ok {
		return pool.Close(ctx)
	}
	return nil
}

func (s *Server) enqueueBridgeTelemetry(ev bridgeTelemetryEvent) {
	if strings.TrimSpace(s.cfg.BridgeTelemetryURL) == "" {
		return
	}
	s.telemetryMu.Lock()
	defer s.telemetryMu.Unlock()
	if s.telemetryClosed || s.telemetryCh == nil {
		return
	}
	select {
	case s.telemetryCh <- ev:
	default:
		s.logger.Printf("flop-bridge telemetry queue full model=%s dropped_total=%d", ev.Model, s.telemetryDropped.Add(1))
	}
}

func (s *Server) runBridgeTelemetryWorker(wCtx context.Context) {
	defer s.telemetryWG.Done()
	u, tok := strings.TrimSpace(s.cfg.BridgeTelemetryURL), strings.TrimSpace(s.cfg.BridgeTelemetryToken)
	client := s.telemetryClient
	if client == nil {
		client = NewSafeHTTPClient(telSubmitTimeout, s.cfg.Runner.AllowLoopbackMiners || isLoopbackEndpointURL(u))
	}
	if wCtx == nil {
		wCtx = context.Background()
	}
	for ev := range s.telemetryCh {
		if wCtx.Err() != nil {
			s.logger.Printf("flop-bridge telemetry dropped on shutdown model=%s dropped_total=%d", ev.Model, s.telemetryDropped.Add(1))
			continue
		}
		b, err := json.Marshal(ev)
		if err != nil {
			continue
		}
		for att := 1; att <= telMaxAttempts; att++ {
			rCtx, cancel := context.WithTimeout(wCtx, telSubmitTimeout)
			req, rErr := http.NewRequestWithContext(rCtx, http.MethodPost, u, bytes.NewReader(b))
			if rErr != nil {
				cancel()
				break
			}
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("User-Agent", FlopBridgeUserAgent)
			if tok != "" {
				req.Header.Set("Authorization", "Bearer "+tok)
			}
			resp, doErr := client.Do(req)
			if doErr != nil {
				cancel()
				if att < telMaxAttempts && waitRetryBackoff(wCtx, telRetryBackoff) {
					continue
				}
				s.logger.Printf("flop-bridge telemetry transport_error model=%s dropped_total=%d", ev.Model, s.telemetryDropped.Add(1))
				break
			}
			body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()
			cancel()
			if (resp.StatusCode == 429 || resp.StatusCode >= 500) && att < telMaxAttempts && waitRetryBackoff(wCtx, telRetryBackoff) {
				continue
			}
			if resp.StatusCode == 409 && strings.Contains(string(body), "proof_replayed") {
				break
			}
			if resp.StatusCode < 200 || resp.StatusCode >= 300 {
				if d := s.telemetryDropped.Add(1); d <= 3 || d%100 == 0 {
					s.logger.Printf("WARNING: flop-bridge telemetry rejected status=%d model=%s dropped_total=%d", resp.StatusCode, ev.Model, d)
				}
			}
			break
		}
	}
}

func waitRetryBackoff(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}

func (s *Server) getPrewarmDelay() time.Duration {
	s.prewarmMu.Lock()
	defer s.prewarmMu.Unlock()
	return s.prewarmDelay
}

func (s *Server) prewarmNowLocked() time.Time {
	if s.prewarmNow != nil {
		return s.prewarmNow()
	}
	return time.Now()
}

func (s *Server) prunePrewarmOpensLocked(now time.Time) {
	cutoff := now.Add(-time.Hour)
	kept := s.prewarmOpens[:0]
	for _, ts := range s.prewarmOpens {
		if ts.After(cutoff) {
			kept = append(kept, ts)
		}
	}
	s.prewarmOpens = kept
}

func (s *Server) hasPrewarmCapacity() bool {
	maxOpens := s.cfg.Session.Pool.PrewarmMaxOpensPerHour
	if maxOpens <= 0 {
		return false
	}
	s.prewarmMu.Lock()
	defer s.prewarmMu.Unlock()
	s.prunePrewarmOpensLocked(s.prewarmNowLocked())
	return len(s.prewarmOpens) < maxOpens
}

func (s *Server) reservePrewarmOpen() bool {
	maxOpens := s.cfg.Session.Pool.PrewarmMaxOpensPerHour
	if maxOpens <= 0 {
		return false
	}
	s.prewarmMu.Lock()
	defer s.prewarmMu.Unlock()
	now := s.prewarmNowLocked()
	s.prunePrewarmOpensLocked(now)
	if len(s.prewarmOpens) >= maxOpens {
		return false
	}
	s.prewarmOpens = append(s.prewarmOpens, now)
	return true
}

func (s *Server) dedupPrewarmModels() []string {
	seen := make(map[string]struct{}, len(s.cfg.Session.Pool.PrewarmModels))
	out := make([]string, 0, len(s.cfg.Session.Pool.PrewarmModels))
	for _, raw := range s.cfg.Session.Pool.PrewarmModels {
		m, ok := s.cfg.ResolveModel(raw)
		if !ok {
			continue
		}
		key := strings.ToLower(strings.TrimSpace(m.UpstreamID))
		if key == "" {
			continue
		}
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, m.UpstreamID)
	}
	return out
}

func (s *Server) runPrewarmer(ctx context.Context, prewarmer PrewarmablePoolRunner) {
	defer s.prewarmWG.Done()
	if delay := s.getPrewarmDelay(); delay > 0 {
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
	s.prewarmTick(ctx, prewarmer)

	interval := time.Duration(s.cfg.Session.Pool.PrewarmIntervalSeconds) * time.Second
	if interval <= 0 {
		return
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.prewarmTick(ctx, prewarmer)
		}
	}
}

func (s *Server) prewarmTick(ctx context.Context, prewarmer PrewarmablePoolRunner) {
	if ctx.Err() != nil {
		return
	}
	release, ok := s.queue.TryAcquire()
	if !ok {
		return
	}
	ctx, callerRelease := withQueuePermit(ctx, release)
	defer callerRelease()

	reapCtx, reapCancel := context.WithTimeout(ctx, 15*time.Second)
	if err := prewarmer.ReapExpired(reapCtx); err != nil && ctx.Err() == nil {
		s.logger.Printf("flop-bridge prewarm reap error err=%v", err)
	}
	reapCancel()

	openTimeout := s.cfg.Session.TimeoutSeconds
	if openTimeout > 180 {
		openTimeout = 180
	}
	if openTimeout <= 0 {
		openTimeout = 60
	}

	for _, upstreamID := range s.dedupPrewarmModels() {
		if ctx.Err() != nil {
			return
		}
		if pooled, ok := prewarmer.LookupPooled(upstreamID); ok && s.selector.IsMinerEligible(ctx, pooled.Pubkey, nil) {
			continue
		}
		if !s.hasPrewarmCapacity() {
			s.logger.Printf("flop-bridge prewarm cap_reached model=%s limit=%d", upstreamID, s.cfg.Session.Pool.PrewarmMaxOpensPerHour)
			return
		}

		tickCtx, tickCancel := context.WithTimeout(ctx, time.Duration(openTimeout)*time.Second)
		cands, err := s.selector.SelectCandidates(tickCtx, upstreamID, s.cfg.Session.MaxTokens, nil, 2)
		tickCancel()
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			s.logger.Printf("flop-bridge prewarm select error model=%s err=%v", upstreamID, err)
			continue
		}

		for _, cand := range cands {
			if ctx.Err() != nil {
				return
			}
			if !s.reservePrewarmOpen() {
				s.logger.Printf("flop-bridge prewarm cap_reached model=%s limit=%d", upstreamID, s.cfg.Session.Pool.PrewarmMaxOpensPerHour)
				return
			}
			openStarted := time.Now()
			openCtx, openCancel := context.WithTimeout(ctx, time.Duration(openTimeout)*time.Second)
			prewarmErr := prewarmer.Prewarm(openCtx, cand)
			openCancel()
			if prewarmErr == nil {
				s.logger.Printf("flop-bridge prewarm ok model=%s miner=%s dur_ms=%d", upstreamID, cand.Miner, time.Since(openStarted).Milliseconds())
				break
			}
			if ctx.Err() != nil {
				return
			}
			code := "prewarm_failed"
			failover := true
			var se *SessionError
			if errors.As(prewarmErr, &se) {
				if strings.TrimSpace(se.Code) != "" {
					code = se.Code
				}
				failover = se.FailoverMiner
			} else if errors.Is(prewarmErr, context.DeadlineExceeded) {
				code = "timeout"
			}
			s.logger.Printf("flop-bridge prewarm error model=%s miner=%s code=%s dur_ms=%d", upstreamID, cand.Miner, code, time.Since(openStarted).Milliseconds())
			if !failover {
				break
			}
			s.selector.MarkBad(cand.Pubkey, code)
		}
	}
}

func (s *Server) authorize(r *http.Request) bool {
	auth := strings.TrimSpace(r.Header.Get("Authorization"))
	const prefix = "Bearer "
	if len(auth) <= len(prefix) || !strings.EqualFold(auth[:len(prefix)], prefix) {
		return false
	}
	token := strings.TrimSpace(auth[len(prefix):])
	if token == "" {
		return false
	}
	sum := sha256.Sum256([]byte(token))
	return subtle.ConstantTimeCompare(sum[:], s.apiKeyDigest[:]) == 1
}

func (s *Server) handleHealthz(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeOpenAIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "method not allowed")
		return
	}
	models := make([]string, 0, len(s.cfg.Models))
	for _, m := range s.cfg.Models {
		models = append(models, m.ID)
	}
	poolActive := 0
	if pool, ok := s.runner.(PooledSessionRunner); ok {
		poolActive = pool.ActiveSessions()
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":                   true,
		"service":              "macprovider-flop-bridge",
		"network":              s.cfg.Network,
		"queue_depth":          s.queue.Depth(),
		"max_concurrency":      s.queue.MaxConcurrency(),
		"pool_enabled":         s.cfg.Session.Pool.Enabled,
		"pool_active_sessions": poolActive,
		"telemetry_dropped":    s.telemetryDropped.Load(),
		"models":               models,
	})
}

func (s *Server) handleModels(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeOpenAIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "method not allowed")
		return
	}
	if !s.authorize(r) {
		writeOpenAIError(w, http.StatusUnauthorized, "authentication_error", "invalid_api_key", "invalid or missing API key")
		return
	}
	now := time.Now().Unix()
	items := make([]map[string]any, 0, len(s.cfg.Models))
	for _, m := range s.cfg.Models {
		owner := "flop-network"
		if org, _, ok := strings.Cut(m.ID, "/"); ok && org != "" {
			owner = org
		}
		items = append(items, map[string]any{
			"id":       m.ID,
			"object":   "model",
			"created":  now,
			"owned_by": owner,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"object": "list",
		"data":   items,
	})
}

func (s *Server) handleChatCompletions(w http.ResponseWriter, r *http.Request) {
	started := time.Now()
	if r.Method != http.MethodPost {
		writeOpenAIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "method not allowed")
		return
	}
	if !s.authorize(r) {
		writeOpenAIError(w, http.StatusUnauthorized, "authentication_error", "invalid_api_key", "invalid or missing API key")
		return
	}
	if len(r.Header.Values("X-Malibu-Flop-Miner")) > 0 || len(r.Header.Values("X-Flop-Miner")) > 0 {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "miner_pinning_forbidden", "miner pinning headers are forbidden")
		return
	}
	parsed, status, errCode, err := decodeAndSanitizeChatRequest(w, r, s.cfg)
	if err != nil {
		writeOpenAIError(w, status, "invalid_request_error", errCode, err.Error())
		return
	}

	reqCtx, cancel := context.WithTimeout(r.Context(), time.Duration(s.cfg.Session.TimeoutSeconds)*time.Second)
	defer cancel()

	release, err := s.queue.Acquire(reqCtx)
	if err != nil {
		if errors.Is(err, ErrQueueFull) {
			writeOpenAIError(w, http.StatusTooManyRequests, "rate_limit_error", "server_busy", "FLOP bridge execution queue is saturated")
			return
		}
		writeOpenAIError(w, http.StatusGatewayTimeout, "timeout_error", "request_timeout", "request canceled or timed out waiting for wallet queue")
		return
	}
	reqCtx, callerRelease := withQueuePermit(reqCtx, release)
	defer callerRelease()

	cand, res, err := s.executeWithFailover(reqCtx, parsed)
	if err != nil {
		status, errType, code, msg := classifyExecutionError(err)
		s.logger.Printf("flop-bridge chat error model=%s status=%d code=%s dur_ms=%d", parsed.ModelCfg.UpstreamID, status, code, time.Since(started).Milliseconds())
		writeOpenAIError(w, status, errType, code, msg)
		return
	}

	if s.cfg.BridgeProofSecret != "" && strings.TrimSpace(res.ChannelID) != "" && strings.TrimSpace(res.SettleTx) != "" {
		usage := buildUsage(parsed.Chat, res)
		proof, signErr := SignBridgeProof(s.cfg.BridgeProofSecret, BridgeProofPayload{
			PubkeyHex:        hex.EncodeToString(cand.Pubkey[:]),
			MinerSS58:        cand.Miner,
			ChannelID:        strings.TrimSpace(res.ChannelID),
			SettleTx:         strings.TrimSpace(res.SettleTx),
			FlopGN:           res.FlopGN,
			PromptTokens:     usage.PromptTokens,
			CompletionTokens: usage.CompletionTokens,
			TS:               time.Now().UTC().Unix(),
		})
		if signErr != nil {
			s.logger.Printf("flop-bridge proof signing error model=%s err=%v", parsed.ModelCfg.UpstreamID, signErr)
		} else {
			w.Header().Set(BridgeProofHeader, proof)
			s.enqueueBridgeTelemetry(bridgeTelemetryEvent{RequestID: DeterministicBridgeTelemetryID(res.ChannelID, res.SettleTx), Proof: proof, Model: parsed.ModelCfg.UpstreamID})
		}
	}

	s.logger.Printf("flop-bridge chat ok model=%s prompt_tokens=%d completion_tokens=%d dur_ms=%d", parsed.ModelCfg.UpstreamID, res.PromptTokens, res.CompletionTokens, time.Since(started).Milliseconds())
	if parsed.Stream {
		writeSSECompletion(w, parsed.RequestedModel, parsed.Chat, res)
		return
	}
	writeJSONCompletion(w, parsed.RequestedModel, parsed.Chat, res)
}

func (s *Server) executeWithFailover(ctx context.Context, parsed parsedChatInput) (Candidate, SessionResult, error) {
	attempted := make(map[[32]byte]struct{}, s.cfg.Session.MaxAttempts+1)
	var lastErr error
	pool, hasPool := s.runner.(PooledSessionRunner)
	claimer, hasClaimer := s.runner.(PooledSlotClaimer)

	// Prefer any healthy active pooled miner for this model when eligible
	// (not bad, not Sybil-flagged, not excluded, not zero-weighted).
	if hasPool {
		var pooled Candidate
		var claimID int64
		var releaseClaim func()
		var ok bool
		if hasClaimer {
			skip := make(map[[32]byte]struct{})
			for {
				var found bool
				pooled, claimID, releaseClaim, found = claimer.TryClaimPooled(parsed.ModelCfg.UpstreamID, skip)
				if !found {
					break
				}
				if s.selector.IsMinerEligible(ctx, pooled.Pubkey, attempted) {
					ok = true
					break
				}
				releaseClaim()
				skip[pooled.Pubkey] = struct{}{}
			}
		} else if p, found := pool.LookupPooled(parsed.ModelCfg.UpstreamID); found && s.selector.IsMinerEligible(ctx, p.Pubkey, attempted) {
			pooled, ok = p, true
		}
		if ok {
			attempted[pooled.Pubkey] = struct{}{}
			pooled.MaxTokens = clampPositiveTokens(parsed.RequestedTokens, pooled.MaxTokens, s.cfg.Session.MaxTokens)
			chatCopy := parsed.Chat
			if chatCopy.MaxTokens == 0 || chatCopy.MaxTokens > pooled.MaxTokens {
				chatCopy.MaxTokens = pooled.MaxTokens
			}
			res, runErr := pool.RunDirectSession(ctx, SessionRequest{
				Candidate: pooled,
				Chat:      chatCopy,
				claimID:   claimID,
			})
			if releaseClaim != nil {
				releaseClaim()
			}
			if runErr == nil {
				return pooled, res, nil
			}
			if ctx.Err() != nil {
				return Candidate{}, SessionResult{}, ctx.Err()
			}
			lastErr = runErr

			var se *SessionError
			if errors.As(runErr, &se) {
				if se.ChannelID != "" {
					s.logger.Printf("flop-bridge deferred refund model=%s channel=%s refundable_after_block=%d code=%s", parsed.ModelCfg.UpstreamID, se.ChannelID, se.RefundableAfterBlock, se.Code)
				}
				if !se.FailoverMiner {
					return Candidate{}, SessionResult{}, se
				}
				if !se.SessionClosed {
					evictCtx, evictCancel := context.WithTimeout(context.Background(), 15*time.Second)
					_ = pool.Evict(evictCtx, parsed.ModelCfg.UpstreamID, pooled.Miner)
					evictCancel()
				}
				s.selector.MarkBad(pooled.Pubkey, se.Code)
			} else {
				evictCtx, evictCancel := context.WithTimeout(context.Background(), 15*time.Second)
				_ = pool.Evict(evictCtx, parsed.ModelCfg.UpstreamID, pooled.Miner)
				evictCancel()
				if ctx.Err() != nil {
					return Candidate{}, SessionResult{}, ctx.Err()
				}
				s.selector.MarkBad(pooled.Pubkey, "pooled_session_failed")
			}
		}
	}

	contended := make(map[[32]byte]struct{})
	requireIdle := true
	usedBusyExclude := false
	fallbackTried := false
	var firstSelectErr error
	var candidates []Candidate
	idx, attempts, spins := 0, 0, 0

	for attempts < s.cfg.Session.MaxAttempts {
		if idx >= len(candidates) {
			candidates = nil
			idx = 0
			if requireIdle && spins < 8 {
				spins++
				selectExclude := attempted
				var busy [][32]byte
				if bp, ok := s.runner.(BusyMinerProvider); ok {
					busy = bp.BusyMiners(parsed.ModelCfg.UpstreamID)
				}
				if len(busy) > 0 || len(contended) > 0 {
					selectExclude = make(map[[32]byte]struct{}, len(attempted)+len(busy)+len(contended))
					for k := range attempted {
						selectExclude[k] = struct{}{}
					}
					for _, pub := range busy {
						selectExclude[pub] = struct{}{}
					}
					for k := range contended {
						selectExclude[k] = struct{}{}
					}
				}
				if len(selectExclude) > len(attempted) {
					usedBusyExclude = true
				}
				cands, err := s.selector.SelectCandidates(ctx, parsed.ModelCfg.UpstreamID, parsed.RequestedTokens, selectExclude, s.cfg.Session.MaxAttempts-attempts)
				if err == nil && len(cands) > 0 {
					candidates = cands
					if !hasClaimer {
						spins = 8
					}
					continue
				}
				if firstSelectErr == nil && err != nil && !usedBusyExclude {
					firstSelectErr = err
				}
				requireIdle = false
			}
			if !usedBusyExclude || fallbackTried {
				break
			}
			fallbackTried = true
			requireIdle = false
			fbCands, fbErr := s.selector.SelectCandidates(ctx, parsed.ModelCfg.UpstreamID, parsed.RequestedTokens, attempted, s.cfg.Session.MaxAttempts-attempts)
			if fbErr != nil || len(fbCands) == 0 {
				if bl, ok := s.runner.(BusyPooledSessionLookup); ok {
					if busyCand, hasBusy := bl.LookupBusyPooled(parsed.ModelCfg.UpstreamID); hasBusy && s.selector.IsMinerEligible(ctx, busyCand.Pubkey, attempted) {
						busyCand.MaxTokens = clampPositiveTokens(parsed.RequestedTokens, busyCand.MaxTokens, s.cfg.Session.MaxTokens)
						fbCands, fbErr = []Candidate{busyCand}, nil
					}
				}
			}
			if fbErr != nil || len(fbCands) == 0 {
				if fbErr != nil && lastErr == nil && firstSelectErr == nil {
					firstSelectErr = fbErr
				}
				break
			}
			candidates = fbCands
		}
		if ctx.Err() != nil {
			return Candidate{}, SessionResult{}, ctx.Err()
		}
		cand := candidates[idx]
		idx++
		if _, seen := attempted[cand.Pubkey]; seen {
			continue
		}
		var claimID int64
		var releaseClaim func()
		if requireIdle && hasClaimer {
			var claimed bool
			claimID, releaseClaim, claimed = claimer.TryClaimCandidate(parsed.ModelCfg.UpstreamID, cand)
			if !claimed {
				contended[cand.Pubkey] = struct{}{}
				continue
			}
		}
		attempted[cand.Pubkey] = struct{}{}
		attempts++

		chatCopy := parsed.Chat
		if chatCopy.MaxTokens == 0 || chatCopy.MaxTokens > cand.MaxTokens {
			chatCopy.MaxTokens = cand.MaxTokens
		}

		res, runErr := s.runner.RunDirectSession(ctx, SessionRequest{
			Candidate: cand,
			Chat:      chatCopy,
			claimID:   claimID,
		})
		if releaseClaim != nil {
			releaseClaim()
		}
		if runErr == nil {
			return cand, res, nil
		}
		if ctx.Err() != nil {
			return Candidate{}, SessionResult{}, ctx.Err()
		}
		lastErr = runErr

		var se *SessionError
		if errors.As(runErr, &se) {
			if se.ChannelID != "" {
				s.logger.Printf("flop-bridge deferred refund model=%s channel=%s refundable_after_block=%d code=%s", parsed.ModelCfg.UpstreamID, se.ChannelID, se.RefundableAfterBlock, se.Code)
			}
			if !se.FailoverMiner {
				return Candidate{}, SessionResult{}, se
			}
			if hasPool && !se.SessionClosed {
				evictCtx, evictCancel := context.WithTimeout(context.Background(), 15*time.Second)
				_ = pool.Evict(evictCtx, parsed.ModelCfg.UpstreamID, cand.Miner)
				evictCancel()
			}
			s.selector.MarkBad(cand.Pubkey, se.Code)
			continue
		}
		if hasPool {
			evictCtx, evictCancel := context.WithTimeout(context.Background(), 15*time.Second)
			_ = pool.Evict(evictCtx, parsed.ModelCfg.UpstreamID, cand.Miner)
			evictCancel()
		}
		if ctx.Err() != nil {
			return Candidate{}, SessionResult{}, ctx.Err()
		}
		s.selector.MarkBad(cand.Pubkey, "session_failed")
	}
	if lastErr != nil {
		return Candidate{}, SessionResult{}, lastErr
	}
	if firstSelectErr != nil {
		return Candidate{}, SessionResult{}, firstSelectErr
	}
	return Candidate{}, SessionResult{}, ErrNoHealthyMiner
}

func classifyExecutionError(err error) (int, string, string, string) {
	if errors.Is(err, ErrNoHealthyMiner) {
		return http.StatusServiceUnavailable, "upstream_unavailable", "no_healthy_miners", "no healthy FLOP Network miners are available"
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return http.StatusGatewayTimeout, "timeout_error", "upstream_timeout", "FLOP direct session timed out"
	}
	var se *SessionError
	if errors.As(err, &se) {
		status := se.HTTPStatus
		if status < 400 || status >= 600 {
			status = http.StatusBadGateway
		}
		errType := "upstream_error"
		if status == http.StatusServiceUnavailable {
			errType = "upstream_unavailable"
		} else if status == http.StatusGatewayTimeout {
			errType = "timeout_error"
		} else if status == http.StatusTooManyRequests {
			errType = "rate_limit_error"
		}
		return status, errType, se.Code, scrubErrorText(se.Message, "FLOP upstream session failed")
	}
	return http.StatusBadGateway, "upstream_error", "upstream_error", "FLOP upstream session failed"
}
