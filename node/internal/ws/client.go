package ws

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"sync"
	"time"

	gobwas "github.com/gobwas/ws"
	"github.com/gobwas/ws/wsutil"

	"github.com/MalibuAI/malibu-core/node/internal/backend/llamaserver"
)

const (
	defaultDialTimeout       = 15 * time.Second
	defaultReadTimeout       = 60 * time.Second
	defaultWriteTimeout      = 30 * time.Second
	defaultHeartbeatInterval = 5 * time.Second
	defaultInitialBackoff    = 1 * time.Second
	defaultMaxBackoff        = 30 * time.Second
)

// InferenceExecutor runs one inference request against a local backend.
type InferenceExecutor interface {
	ChatCompletion(ctx context.Context, req llamaserver.ChatRequest, onChunk func(llamaserver.StreamChunk) error) (*llamaserver.ChatResult, error)
}

// ClientConfig configures a Coordinator WebSocket Client.
type ClientConfig struct {
	WSURL             string
	ProviderToken     string
	Hello             Hello
	HeartbeatInterval time.Duration
	DialTimeout       time.Duration
	ReadTimeout       time.Duration
	WriteTimeout      time.Duration
	InitialBackoff    time.Duration
	MaxBackoff        time.Duration
	Logger            *log.Logger
	OnConnected       func(HelloAck)
}

// Client manages the provider WebSocket lifecycle and inference dispatch.
type Client struct {
	cfg      ClientConfig
	executor InferenceExecutor
	log      *log.Logger
}

// NewClient constructs a coordinator WebSocket client.
func NewClient(cfg ClientConfig, executor InferenceExecutor) (*Client, error) {
	if cfg.WSURL == "" {
		return nil, errors.New("ws_url is required")
	}
	if executor == nil {
		return nil, errors.New("inference executor is required")
	}
	if cfg.HeartbeatInterval <= 0 {
		cfg.HeartbeatInterval = defaultHeartbeatInterval
	}
	if cfg.DialTimeout <= 0 {
		cfg.DialTimeout = defaultDialTimeout
	}
	if cfg.ReadTimeout <= 0 {
		cfg.ReadTimeout = defaultReadTimeout
	}
	if cfg.WriteTimeout <= 0 {
		cfg.WriteTimeout = defaultWriteTimeout
	}
	if cfg.InitialBackoff <= 0 {
		cfg.InitialBackoff = defaultInitialBackoff
	}
	if cfg.MaxBackoff <= 0 {
		cfg.MaxBackoff = defaultMaxBackoff
	}
	if cfg.Hello.Type == "" {
		cfg.Hello.Type = "hello"
	}
	if cfg.Hello.Version == 0 {
		cfg.Hello.Version = 1
	}
	if cfg.Hello.Tier == 0 {
		cfg.Hello.Tier = 1
	}
	if cfg.Hello.MaxConcurrency < 1 {
		cfg.Hello.MaxConcurrency = 1
	}
	logger := cfg.Logger
	if logger == nil {
		logger = log.Default()
	}
	return &Client{
		cfg:      cfg,
		executor: executor,
		log:      logger,
	}, nil
}

// RunWithReconnect connects to the coordinator and automatically reconnects
// with exponential backoff until ctx is cancelled.
func (c *Client) RunWithReconnect(ctx context.Context) error {
	backoff := c.cfg.InitialBackoff
	for {
		if ctx.Err() != nil {
			return nil
		}
		connected, err := c.runOnce(ctx)
		if ctx.Err() != nil {
			return nil
		}
		if connected {
			backoff = c.cfg.InitialBackoff
		}
		c.log.Printf("coordinator session ended: %v; reconnecting in %s", err, backoff)
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, c.cfg.MaxBackoff)
	}
}

// runOnce dials, handshakes, and runs one session. It reports whether the
// handshake succeeded so RunWithReconnect can reset backoff.
func (c *Client) runOnce(ctx context.Context) (bool, error) {
	headers := http.Header{}
	if c.cfg.ProviderToken != "" {
		headers.Set("Authorization", "Bearer "+c.cfg.ProviderToken)
	}
	dialer := gobwas.Dialer{
		Timeout: c.cfg.DialTimeout,
		Header:  gobwas.HandshakeHeaderHTTP(headers),
	}
	raw, buffered, _, err := dialer.Dial(ctx, c.cfg.WSURL)
	if err != nil {
		return false, fmt.Errorf("dial %s: %w", c.cfg.WSURL, err)
	}
	if buffered != nil {
		gobwas.PutReader(buffered)
	}

	s := &session{
		client: c,
		conn:   &lockedConn{Conn: raw, readTimeout: c.cfg.ReadTimeout, writeTimeout: c.cfg.WriteTimeout},
		active: make(map[string]context.CancelFunc),
		tps:    c.cfg.Hello.ThroughputTPSEstimate,
	}
	stopOnCancel := context.AfterFunc(ctx, func() {
		_ = raw.Close()
	})
	defer stopOnCancel()
	defer raw.Close()

	ack, err := s.handshake()
	if err != nil {
		return false, fmt.Errorf("handshake: %w", err)
	}
	if c.cfg.OnConnected != nil {
		c.cfg.OnConnected(ack)
	}
	return true, s.run(ctx, ack)
}

type lockedConn struct {
	net.Conn
	mu           sync.Mutex
	readTimeout  time.Duration
	writeTimeout time.Duration
}

func (c *lockedConn) Write(b []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	_ = c.SetWriteDeadline(time.Now().Add(c.writeTimeout))
	n, err := c.Conn.Write(b)
	if err != nil {
		_ = c.Conn.Close()
	}
	return n, err
}

func (c *lockedConn) Read(b []byte) (int, error) {
	_ = c.SetReadDeadline(time.Now().Add(c.readTimeout))
	return c.Conn.Read(b)
}

type session struct {
	client *Client
	conn   *lockedConn

	mu       sync.Mutex
	active   map[string]context.CancelFunc
	draining bool
	served   int
	busy     time.Duration
	tps      float64
	wg       sync.WaitGroup
}

func (s *session) handshake() (HelloAck, error) {
	if err := s.send(s.client.cfg.Hello); err != nil {
		return HelloAck{}, err
	}
	raw, err := wsutil.ReadServerText(s.conn)
	if err != nil {
		return HelloAck{}, err
	}
	var ack HelloAck
	if err := json.Unmarshal(raw, &ack); err != nil {
		return HelloAck{}, fmt.Errorf("decode hello_ack: %w", err)
	}
	if ack.Type != "hello_ack" {
		return HelloAck{}, fmt.Errorf("expected hello_ack, got %q", ack.Type)
	}
	if err := s.sendReady(); err != nil {
		return HelloAck{}, err
	}
	return ack, nil
}

func (s *session) run(ctx context.Context, ack HelloAck) error {
	sessCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer s.wg.Wait()

	hbInterval := s.client.cfg.HeartbeatInterval
	if ack.HeartbeatIntervalS > 0 {
		hbInterval = time.Duration(ack.HeartbeatIntervalS) * time.Second
	}

	go func() {
		ticker := time.NewTicker(hbInterval)
		defer ticker.Stop()
		for {
			select {
			case <-sessCtx.Done():
				return
			case <-ticker.C:
				if err := s.sendHeartbeat(); err != nil {
					cancel()
					_ = s.conn.Close()
					return
				}
			}
		}
	}()

	for {
		frame, err := wsutil.ReadServerText(s.conn)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return err
		}
		if err := s.handleFrame(sessCtx, frame); err != nil {
			return err
		}
	}
}

func (s *session) handleFrame(ctx context.Context, frame []byte) error {
	var head struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(frame, &head); err != nil {
		return fmt.Errorf("decode frame header: %w", err)
	}

	switch head.Type {
	case "inference_request":
		var req InferenceRequest
		if err := json.Unmarshal(frame, &req); err != nil {
			return fmt.Errorf("decode inference_request: %w", err)
		}
		return s.dispatchInference(ctx, req)

	case "cancel_request":
		var cancelReq CancelRequest
		if err := json.Unmarshal(frame, &cancelReq); err != nil {
			return fmt.Errorf("decode cancel_request: %w", err)
		}
		s.mu.Lock()
		if fn := s.active[cancelReq.RequestID]; fn != nil {
			fn()
		}
		s.mu.Unlock()
		return nil

	case "preflight":
		var pre PreflightRequest
		if err := json.Unmarshal(frame, &pre); err != nil {
			return fmt.Errorf("decode preflight: %w", err)
		}
		return s.handlePreflight(pre)

	case "warm_up":
		return s.sendReady()

	case "drain":
		go s.drain()
		return nil

	default:
		// Ignore unknown control frames for forward compatibility.
		return nil
	}
}

func (s *session) handlePreflight(pre PreflightRequest) error {
	maxCtx := s.client.cfg.Hello.MaxContextTokens
	maxConc := s.client.cfg.Hello.MaxConcurrency
	ack := PreflightAck{
		Type:             "preflight_ack",
		RequestID:        pre.RequestID,
		MaxContextTokens: maxCtx,
	}
	s.mu.Lock()
	switch {
	case s.draining:
		ack.Reason = "draining"
	case len(s.active) >= maxConc:
		ack.Reason = "queue_full"
	case pre.EstimatedTokens > maxCtx && maxCtx > 0:
		ack.Reason = "context_exceeds_capacity"
	default:
		ack.Accepted = true
	}
	s.mu.Unlock()
	return s.send(ack)
}

func (s *session) drain() {
	s.mu.Lock()
	if s.draining {
		s.mu.Unlock()
		return
	}
	s.draining = true
	inflight := len(s.active)
	s.mu.Unlock()

	_ = s.send(DrainStatus{
		Type:             "drain_status",
		Phase:            "starting",
		InflightRequests: inflight,
	})
	s.wg.Wait()
	_ = s.send(DrainStatus{
		Type:             "drain_status",
		Phase:            "complete",
		InflightRequests: 0,
	})
}

func (s *session) dispatchInference(ctx context.Context, req InferenceRequest) error {
	maxConc := s.client.cfg.Hello.MaxConcurrency
	s.mu.Lock()
	if s.draining || len(s.active) >= maxConc || s.active[req.RequestID] != nil {
		s.mu.Unlock()
		return s.send(InferenceResponseEnd{
			Type:                  "inference_response_end",
			RequestID:             req.RequestID,
			Status:                "error_queue_full",
			Error:                 "provider queue full or draining",
			TerminalStateTSUnixMS: time.Now().UnixMilli(),
		})
	}
	reqCtx, cancel := context.WithCancel(ctx)
	s.active[req.RequestID] = cancel
	s.wg.Add(1)
	s.mu.Unlock()

	go func() {
		defer s.wg.Done()
		defer cancel()
		started := time.Now()
		end := s.executeInference(reqCtx, req)
		s.mu.Lock()
		delete(s.active, req.RequestID)
		if end.Status == "complete" {
			s.served++
			s.busy += time.Since(started)
		}
		s.mu.Unlock()
		if err := s.send(end); err != nil {
			s.client.log.Printf("send inference_response_end %s: %v", req.RequestID, err)
		}
	}()
	return nil
}

func (s *session) executeInference(ctx context.Context, req InferenceRequest) InferenceResponseEnd {
	chunksSent := 0
	sendChunk := func(data string) error {
		frame := InferenceResponseChunk{
			Type:      "inference_response_chunk",
			RequestID: req.RequestID,
			Seq:       chunksSent,
			Data:      data,
		}
		chunksSent++
		return s.send(frame)
	}

	var onChunk func(llamaserver.StreamChunk) error
	if req.Stream {
		onChunk = func(ch llamaserver.StreamChunk) error {
			return sendChunk(ch.Data)
		}
	}

	result, err := s.client.executor.ChatCompletion(ctx, llamaserver.ChatRequest{
		Body:            []byte(req.Body),
		Stream:          req.Stream,
		MaxOutputTokens: req.MaxOutputTokens,
		ModelOverride:   req.ServedModelID,
	}, onChunk)

	if err != nil {
		end := InferenceResponseEnd{
			Type:                  "inference_response_end",
			RequestID:             req.RequestID,
			Status:                "error_internal",
			ChunksSent:            chunksSent,
			Error:                 err.Error(),
			TerminalStateTSUnixMS: time.Now().UnixMilli(),
		}
		switch {
		case ctx.Err() != nil:
			end.Status = "cancelled"
			end.Error = ""
		case errors.Is(err, llamaserver.ErrContextExceeded):
			end.Status = "error_context_exceeded"
		case errors.Is(err, llamaserver.ErrServerLoading):
			end.Status = "error_model_not_loaded"
		}
		return end
	}

	if req.Stream {
		if err := sendChunk("data: [DONE]\n\n"); err != nil {
			return InferenceResponseEnd{
				Type:                  "inference_response_end",
				RequestID:             req.RequestID,
				Status:                "error_internal",
				ChunksSent:            chunksSent,
				Error:                 err.Error(),
				TerminalStateTSUnixMS: time.Now().UnixMilli(),
			}
		}
	} else {
		if err := sendChunk(string(result.RawBody)); err != nil {
			return InferenceResponseEnd{
				Type:                  "inference_response_end",
				RequestID:             req.RequestID,
				Status:                "error_internal",
				ChunksSent:            chunksSent,
				Error:                 err.Error(),
				TerminalStateTSUnixMS: time.Now().UnixMilli(),
			}
		}
	}

	if result.TPS > 0 {
		s.mu.Lock()
		s.tps = result.TPS
		s.mu.Unlock()
	}

	usageRaw, _ := json.Marshal(result.Usage)
	return InferenceResponseEnd{
		Type:                  "inference_response_end",
		RequestID:             req.RequestID,
		Status:                "complete",
		ChunksSent:            chunksSent,
		Usage:                 usageRaw,
		TerminalStateTSUnixMS: time.Now().UnixMilli(),
	}
}

func (s *session) sendReady() error {
	s.mu.Lock()
	slotsTotal := s.client.cfg.Hello.MaxConcurrency
	slotsFree := max(slotsTotal-len(s.active), 0)
	s.mu.Unlock()

	return s.send(StateUpdate{
		Type:  "state_update",
		State: "ready",
		MetricsSnapshot: MetricsSnapshot{
			SlotsFree:  slotsFree,
			SlotsTotal: slotsTotal,
		},
	})
}

func (s *session) sendHeartbeat() error {
	h := s.client.cfg.Hello
	s.mu.Lock()
	slotsTotal := h.MaxConcurrency
	slotsFree := max(slotsTotal-len(s.active), 0)
	status := "ready"
	if s.draining {
		status = "draining"
	} else if slotsFree == 0 {
		status = "busy"
	}
	served := s.served
	busy := s.busy
	tps := s.tps
	s.served = 0
	s.busy = 0
	s.mu.Unlock()

	avgLatencyMS := 0.0
	tpsSinceLast := 0.0
	if served > 0 {
		avgLatencyMS = float64(busy.Milliseconds()) / float64(served)
		tpsSinceLast = tps
	}

	hb := Heartbeat{
		Type:                    "heartbeat",
		Status:                  status,
		ModelID:                 h.ModelID,
		ModelParamsB:            h.ModelParamsB,
		RAMGB:                   h.RAMGB,
		MaxContextTokens:        h.MaxContextTokens,
		MaxConcurrency:          slotsTotal,
		SlotsFree:               slotsFree,
		SlotsTotal:              slotsTotal,
		ThroughputTPSEstimate:   tps,
		RequestsServedSinceLast: served,
		AvgLatencyMSSinceLast:   avgLatencyMS,
		ThroughputTPSSinceLast:  tpsSinceLast,
		HardwareSummary:         h.HardwareSummary,
	}
	if err := s.send(hb); err != nil {
		return err
	}
	return s.writeFrame(gobwas.NewPingFrame(nil))
}

func (s *session) send(v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return s.writeFrame(gobwas.NewTextFrame(bytes.Clone(raw)))
}

func (s *session) writeFrame(f gobwas.Frame) error {
	compiled, err := gobwas.CompileFrame(gobwas.MaskFrameInPlace(f))
	if err != nil {
		return err
	}
	_, err = s.conn.Write(compiled)
	return err
}
