package flopbridge

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"strings"
	"time"
)

const (
	// BridgeProofHeader carries the HMAC-SHA256 signed FLOP channel settlement proof
	// from flop-bridge to the gateway router (never forwarded to buyers).
	BridgeProofHeader = "X-Malibu-Flop-Proof"
)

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
	s := &Server{
		cfg:          cfg,
		apiKeyDigest: sha256.Sum256([]byte(cfg.APIKey)),
		selector:     selector,
		runner:       runner,
		queue:        NewWalletQueue(cfg.Session.MaxQueueDepth),
		logger:       logger,
		mux:          http.NewServeMux(),
	}
	s.mux.HandleFunc("/healthz", s.handleHealthz)
	s.mux.HandleFunc("/v1/models", s.handleModels)
	s.mux.HandleFunc("/v1/chat/completions", s.handleChatCompletions)
	return s, nil
}

// ServeHTTP dispatches HTTP requests to registered bridge routes.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mux.ServeHTTP(w, r)
}

// Close gracefully shuts down any persistent session pool worker.
func (s *Server) Close(ctx context.Context) error {
	if pool, ok := s.runner.(PooledSessionRunner); ok {
		return pool.Close(ctx)
	}
	return nil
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
		"pool_enabled":         s.cfg.Session.Pool.Enabled,
		"pool_active_sessions": poolActive,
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
	defer release()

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

	// Prefer any healthy active pooled miner for this model when eligible
	// (not bad, not Sybil-flagged, not excluded, not zero-weighted).
	if hasPool {
		if pooled, ok := pool.LookupPooled(parsed.ModelCfg.UpstreamID); ok && s.selector.IsMinerEligible(ctx, pooled.Pubkey, attempted) {
			attempted[pooled.Pubkey] = struct{}{}
			pooled.MaxTokens = clampPositiveTokens(parsed.RequestedTokens, pooled.MaxTokens, s.cfg.Session.MaxTokens)
			chatCopy := parsed.Chat
			if chatCopy.MaxTokens == 0 || chatCopy.MaxTokens > pooled.MaxTokens {
				chatCopy.MaxTokens = pooled.MaxTokens
			}
			res, runErr := pool.RunDirectSession(ctx, SessionRequest{
				Candidate: pooled,
				Chat:      chatCopy,
			})
			if runErr == nil {
				return pooled, res, nil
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
				evictCtx, evictCancel := context.WithTimeout(context.Background(), 15*time.Second)
				_ = pool.Evict(evictCtx, parsed.ModelCfg.UpstreamID, pooled.Miner)
				evictCancel()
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

	candidates, err := s.selector.SelectCandidates(ctx, parsed.ModelCfg.UpstreamID, parsed.RequestedTokens, attempted, s.cfg.Session.MaxAttempts)
	if err != nil {
		if lastErr != nil {
			return Candidate{}, SessionResult{}, lastErr
		}
		return Candidate{}, SessionResult{}, err
	}

	for idx := 0; idx < s.cfg.Session.MaxAttempts && idx < len(candidates); idx++ {
		if ctx.Err() != nil {
			return Candidate{}, SessionResult{}, ctx.Err()
		}
		cand := candidates[idx]
		attempted[cand.Pubkey] = struct{}{}

		chatCopy := parsed.Chat
		if chatCopy.MaxTokens == 0 || chatCopy.MaxTokens > cand.MaxTokens {
			chatCopy.MaxTokens = cand.MaxTokens
		}

		res, runErr := s.runner.RunDirectSession(ctx, SessionRequest{
			Candidate: cand,
			Chat:      chatCopy,
		})
		if runErr == nil {
			return cand, res, nil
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
			if hasPool {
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
	if lastErr == nil {
		return Candidate{}, SessionResult{}, ErrNoHealthyMiner
	}
	return Candidate{}, SessionResult{}, lastErr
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
		}
		return status, errType, se.Code, scrubErrorText(se.Message, "FLOP upstream session failed")
	}
	return http.StatusBadGateway, "upstream_error", "upstream_error", "FLOP upstream session failed"
}
