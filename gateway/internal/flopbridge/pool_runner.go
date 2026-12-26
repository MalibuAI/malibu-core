package flopbridge

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	maxPoolLineBytes = 4 << 20 // 4 MiB NDJSON line limit
)

// PooledSessionRunner extends SessionRunner with persistent LongSession lookup,
// eviction on failure, active count telemetry, and graceful shutdown.
type PooledSessionRunner interface {
	SessionRunner
	LookupPooled(model string) (Candidate, bool)
	Evict(ctx context.Context, model, miner string) error
	ActiveSessions() int
	Close(ctx context.Context) error
}

type poolWorkerInitConfig struct {
	Network               string            `json:"network"`
	RPCURL                string            `json:"rpcUrl"`
	Wallet                runnerWalletInput `json:"wallet"`
	BalanceFloorFLOP      float64           `json:"balanceFloorFlop"`
	MaxFeeMultiplier      float64           `json:"maxFeeMultiplier"`
	TimeoutSeconds        int               `json:"timeoutSeconds"`
	JournalDir            string            `json:"journalDir"`
	WindowSeconds         int               `json:"windowSeconds"`
	MinOfferWindowSeconds int               `json:"minOfferWindowSeconds"`
	MaxLockSeconds        int               `json:"maxLockSeconds"`
	MaxChannelFLOP        float64           `json:"maxChannelFlop"`
	BudgetFLOP            float64           `json:"budgetFlop"`
	IdleTTLSeconds        int               `json:"idleTtlSeconds"`
	MaxTurnsPerSession    int               `json:"maxTurnsPerSession"`
	MaxSessions           int               `json:"maxSessions"`
}

type poolWorkerRequest struct {
	ID         int64                 `json:"id"`
	Op         string                `json:"op"`
	Config     *poolWorkerInitConfig `json:"config,omitempty"`
	RequestID  string                `json:"requestId,omitempty"`
	Miner      string                `json:"miner,omitempty"`
	Endpoint   string                `json:"endpoint,omitempty"`
	Model      string                `json:"model,omitempty"`
	EscrowFLOP float64               `json:"escrowFlop,omitempty"`
	MaxTokens  int                   `json:"maxTokens,omitempty"`
	Chat       *ChatTurnPayload      `json:"chat,omitempty"`
}

type poolWorkerResponse struct {
	ID                   int64      `json:"id"`
	OK                   bool       `json:"ok"`
	Payer                string     `json:"payer,omitempty"`
	Reply                string     `json:"reply,omitempty"`
	ReasoningContent     string     `json:"reasoning_content,omitempty"`
	ToolCalls            []ToolCall `json:"tool_calls,omitempty"`
	FinishReason         string     `json:"finish_reason,omitempty"`
	PromptTokens         int        `json:"prompt_tokens,omitempty"`
	CompletionTokens     int        `json:"completion_tokens,omitempty"`
	ChannelID            string     `json:"channel_id,omitempty"`
	SettleTx             string     `json:"settle_tx,omitempty"`
	FlopGN               float64    `json:"flop_gn,omitempty"`
	Reused               bool       `json:"reused,omitempty"`
	SessionTurns         int        `json:"session_turns,omitempty"`
	PoolActiveSessions   int        `json:"pool_active_sessions,omitempty"`
	Evicted              bool       `json:"evicted,omitempty"`
	Code                 string     `json:"code,omitempty"`
	Message              string     `json:"message,omitempty"`
	FailoverMiner        bool       `json:"failoverMiner,omitempty"`
	RefundableAfterBlock uint64     `json:"refundable_after_block,omitempty"`
}

type trackedPooledSession struct {
	candidate Candidate
	turns     int
	lastUsed  time.Time
}

// PoolRunner manages a persistent Node pool_worker.mjs subprocess over NDJSON
// stdin/stdout to reuse open LongSession compute channels across turns.
type PoolRunner struct {
	cfg        Config
	scriptPath string
	journalDir string
	seq        atomic.Int64

	mu      sync.Mutex
	closed  bool
	cmd     *exec.Cmd
	stdin   io.WriteCloser
	reader  *bufio.Reader
	stderr  cappedBuffer
	active  map[string]trackedPooledSession
	nowFunc func() time.Time
}

// NewPoolRunner resolves pool_worker.mjs and prepares the owner-only journal directory.
func NewPoolRunner(cfg Config) (*PoolRunner, error) {
	resolved, err := ResolvePoolWorkerScriptPath(cfg.Session.Pool.ScriptPath, cfg.Runner.ScriptPath)
	if err != nil {
		return nil, err
	}
	journalDir := strings.TrimSpace(cfg.Session.Pool.JournalDir)
	if journalDir == "" {
		journalDir = filepath.Join(os.TempDir(), "flop-bridge-journal")
	}
	if err := os.MkdirAll(journalDir, 0o700); err != nil {
		return nil, fmt.Errorf("create pool journal_dir: %w", err)
	}
	if err := os.Chmod(journalDir, 0o700); err != nil {
		return nil, fmt.Errorf("chmod pool journal_dir: %w", err)
	}
	return &PoolRunner{
		cfg:        cfg,
		scriptPath: resolved,
		journalDir: journalDir,
		active:     make(map[string]trackedPooledSession),
		nowFunc:    time.Now,
	}, nil
}

// ResolvePoolWorkerScriptPath locates runner/pool_worker.mjs using an explicit
// path, sibling of runner.script_path, or standard install/dev paths.
func ResolvePoolWorkerScriptPath(configured, runnerScriptPath string) (string, error) {
	if trimmed := strings.TrimSpace(configured); trimmed != "" {
		clean := filepath.Clean(trimmed)
		info, err := os.Stat(clean)
		if err != nil || info.IsDir() {
			return "", fmt.Errorf("pool worker script %q is missing or not a file", clean)
		}
		return clean, nil
	}
	var candidates []string
	if r := strings.TrimSpace(runnerScriptPath); r != "" {
		candidates = append(candidates, filepath.Join(filepath.Dir(filepath.Clean(r)), "pool_worker.mjs"))
	}
	if exe, err := os.Executable(); err == nil {
		exeDir := filepath.Dir(exe)
		candidates = append(candidates,
			filepath.Join(exeDir, "runner", "pool_worker.mjs"),
			filepath.Join(exeDir, "..", "gateway", "cmd", "flop-bridge", "runner", "pool_worker.mjs"),
		)
	}
	candidates = append(candidates,
		filepath.Join("gateway", "cmd", "flop-bridge", "runner", "pool_worker.mjs"),
		filepath.Join("cmd", "flop-bridge", "runner", "pool_worker.mjs"),
		filepath.Join("runner", "pool_worker.mjs"),
	)
	for _, cand := range candidates {
		info, err := os.Stat(cand)
		if err == nil && !info.IsDir() {
			if abs, err := filepath.Abs(cand); err == nil {
				return abs, nil
			}
			return cand, nil
		}
	}
	return "", errors.New("could not locate flop-bridge runner/pool_worker.mjs (set session.pool.script_path)")
}

func poolKey(model, miner string) string {
	return strings.ToLower(strings.TrimSpace(model)) + "\n" + strings.TrimSpace(miner)
}

// LookupPooled returns the most recently used healthy pooled miner candidate for model.
func (p *PoolRunner) LookupPooled(model string) (Candidate, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed || len(p.active) == 0 {
		return Candidate{}, false
	}
	now := p.nowFunc()
	idleTTL := time.Duration(p.cfg.Session.Pool.IdleTTLSeconds) * time.Second
	maxTurns := p.cfg.Session.Pool.MaxTurnsPerSession
	wantModel := strings.ToLower(strings.TrimSpace(model))

	var best trackedPooledSession
	var found bool
	for key, entry := range p.active {
		if idleTTL > 0 && now.Sub(entry.lastUsed) >= idleTTL {
			delete(p.active, key)
			continue
		}
		if maxTurns > 0 && entry.turns >= maxTurns {
			delete(p.active, key)
			continue
		}
		if strings.ToLower(strings.TrimSpace(entry.candidate.Model)) != wantModel {
			continue
		}
		if !found || entry.lastUsed.After(best.lastUsed) {
			best = entry
			found = true
		}
	}
	if !found {
		return Candidate{}, false
	}
	return best.candidate, true
}

// ActiveSessions returns the number of currently tracked non-expired pooled sessions.
func (p *PoolRunner) ActiveSessions() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.nowFunc()
	idleTTL := time.Duration(p.cfg.Session.Pool.IdleTTLSeconds) * time.Second
	count := 0
	for key, entry := range p.active {
		if idleTTL > 0 && now.Sub(entry.lastUsed) >= idleTTL {
			delete(p.active, key)
			continue
		}
		count++
	}
	return count
}

func (p *PoolRunner) ensureWorkerLocked(ctx context.Context) error {
	if p.closed {
		return errors.New("pool runner is closed")
	}
	if p.cmd != nil && p.cmd.ProcessState == nil && p.stdin != nil && p.reader != nil {
		return nil
	}
	p.killWorkerLocked()

	cmd := exec.Command(p.cfg.Runner.NodeBinary, p.scriptPath)
	cmd.Env = minimalRunnerEnv()
	p.stderr = cappedBuffer{limit: maxRunnerStderrBytes}
	cmd.Stderr = &p.stderr

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return fmt.Errorf("pool worker stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return fmt.Errorf("pool worker stdout pipe: %w", err)
	}
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		return fmt.Errorf("start pool worker: %w", err)
	}

	p.cmd = cmd
	p.stdin = stdin
	p.reader = bufio.NewReaderSize(stdout, 64<<10)
	clear(p.active)

	initReq := poolWorkerRequest{
		ID: p.seq.Add(1),
		Op: "init",
		Config: &poolWorkerInitConfig{
			Network: p.cfg.Network,
			RPCURL:  p.cfg.RPCURL,
			Wallet: runnerWalletInput{
				URI:              p.cfg.Wallet.URI,
				KeystorePath:     p.cfg.Wallet.KeystorePath,
				KeystorePassword: p.cfg.Wallet.KeystorePassword,
			},
			BalanceFloorFLOP:      p.cfg.Session.BalanceFloorFLOP,
			MaxFeeMultiplier:      p.cfg.Session.MaxFeeMultiplier,
			TimeoutSeconds:        p.cfg.Session.TimeoutSeconds,
			JournalDir:            p.journalDir,
			WindowSeconds:         p.cfg.Session.Pool.WindowSeconds,
			MinOfferWindowSeconds: p.cfg.Session.Pool.MinOfferWindowSeconds,
			MaxLockSeconds:        p.cfg.Session.Pool.MaxLockSeconds,
			MaxChannelFLOP:        p.cfg.Session.Pool.MaxChannelFLOP,
			BudgetFLOP:            p.cfg.Session.Pool.BudgetFLOP,
			IdleTTLSeconds:        p.cfg.Session.Pool.IdleTTLSeconds,
			MaxTurnsPerSession:    p.cfg.Session.Pool.MaxTurnsPerSession,
			MaxSessions:           p.cfg.Session.Pool.MaxSessions,
		},
	}
	resp, err := p.exchangeLocked(ctx, initReq)
	if err != nil {
		p.killWorkerLocked()
		return err
	}
	if !resp.OK {
		p.killWorkerLocked()
		return mapRunnerError(runnerOutputEnvelope{
			Code:          resp.Code,
			Message:       resp.Message,
			FailoverMiner: resp.FailoverMiner,
		})
	}
	return nil
}

func (p *PoolRunner) exchangeLocked(ctx context.Context, req poolWorkerRequest) (poolWorkerResponse, error) {
	if p.stdin == nil || p.reader == nil {
		return poolWorkerResponse{}, errors.New("pool worker is not running")
	}
	raw, err := json.Marshal(req)
	if err != nil {
		return poolWorkerResponse{}, fmt.Errorf("encode pool worker request: %w", err)
	}
	if _, err := p.stdin.Write(append(raw, '\n')); err != nil {
		return poolWorkerResponse{}, fmt.Errorf("write pool worker request: %w", err)
	}

	type readResult struct {
		line []byte
		err  error
	}
	ch := make(chan readResult, 1)
	reader := p.reader
	go func() {
		var buf []byte
		for {
			part, isPrefix, rErr := reader.ReadLine()
			if len(buf)+len(part) > maxPoolLineBytes {
				ch <- readResult{err: errors.New("pool worker response exceeds line limit")}
				return
			}
			buf = append(buf, part...)
			if rErr != nil {
				ch <- readResult{err: rErr}
				return
			}
			if !isPrefix {
				ch <- readResult{line: buf}
				return
			}
		}
	}()

	select {
	case <-ctx.Done():
		p.killWorkerLocked()
		return poolWorkerResponse{}, ctx.Err()
	case res := <-ch:
		if res.err != nil {
			p.killWorkerLocked()
			return poolWorkerResponse{}, fmt.Errorf("read pool worker response: %w", res.err)
		}
		var out poolWorkerResponse
		if err := json.Unmarshal(res.line, &out); err != nil {
			p.killWorkerLocked()
			return poolWorkerResponse{}, fmt.Errorf("decode pool worker response: %w", err)
		}
		return out, nil
	}
}

func (p *PoolRunner) killWorkerLocked() {
	if p.stdin != nil {
		_ = p.stdin.Close()
		p.stdin = nil
	}
	if p.cmd != nil {
		if p.cmd.Process != nil {
			_ = p.cmd.Process.Kill()
		}
		_ = p.cmd.Wait()
		p.cmd = nil
	}
	p.reader = nil
	clear(p.active)
}

// RunDirectSession executes a turn through the persistent LongSession worker,
// reusing an existing healthy channel for (model, miner) whenever available.
func (p *PoolRunner) RunDirectSession(ctx context.Context, req SessionRequest) (SessionResult, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	if err := p.ensureWorkerLocked(ctx); err != nil {
		if ctx.Err() != nil {
			return SessionResult{}, &SessionError{
				Code:          "timeout",
				Message:       "FLOP pooled session timed out",
				HTTPStatus:    http.StatusGatewayTimeout,
				FailoverMiner: true,
			}
		}
		var se *SessionError
		if errors.As(err, &se) {
			return SessionResult{}, se
		}
		return SessionResult{}, &SessionError{
			Code:          "unavailable",
			Message:       "FLOP pool worker failed to start",
			HTTPStatus:    http.StatusBadGateway,
			FailoverMiner: true,
		}
	}

	chat := req.Chat
	turnID := p.seq.Add(1)
	key := poolKey(req.Candidate.Model, req.Candidate.Miner)
	resp, err := p.exchangeLocked(ctx, poolWorkerRequest{
		ID:         turnID,
		Op:         "turn",
		RequestID:  fmt.Sprintf("fb-%d-%d", p.nowFunc().UnixNano(), turnID),
		Miner:      req.Candidate.Miner,
		Endpoint:   req.Candidate.Endpoint,
		Model:      req.Candidate.Model,
		EscrowFLOP: req.Candidate.EffectiveEscrowFLOP,
		MaxTokens:  req.Candidate.MaxTokens,
		Chat:       &chat,
	})
	if err != nil {
		if ctx.Err() != nil {
			return SessionResult{}, &SessionError{
				Code:          "timeout",
				Message:       "FLOP pooled session timed out",
				HTTPStatus:    http.StatusGatewayTimeout,
				FailoverMiner: true,
			}
		}
		return SessionResult{}, &SessionError{
			Code:          "unavailable",
			Message:       "FLOP pool worker disconnected during turn",
			HTTPStatus:    http.StatusBadGateway,
			FailoverMiner: true,
		}
	}

	if !resp.OK {
		delete(p.active, key)
		return SessionResult{}, mapRunnerError(runnerOutputEnvelope{
			Code:                 resp.Code,
			Message:              resp.Message,
			FailoverMiner:        resp.FailoverMiner,
			ChannelID:            resp.ChannelID,
			RefundableAfterBlock: resp.RefundableAfterBlock,
		})
	}

	maxTurns := p.cfg.Session.Pool.MaxTurnsPerSession
	if maxTurns > 0 && resp.SessionTurns >= maxTurns {
		delete(p.active, key)
	} else {
		p.active[key] = trackedPooledSession{
			candidate: req.Candidate,
			turns:     resp.SessionTurns,
			lastUsed:  p.nowFunc(),
		}
	}

	finish := strings.TrimSpace(resp.FinishReason)
	if finish == "" {
		if len(resp.ToolCalls) > 0 {
			finish = "tool_calls"
		} else {
			finish = "stop"
		}
	}
	return SessionResult{
		Reply:            resp.Reply,
		ReasoningContent: resp.ReasoningContent,
		ToolCalls:        resp.ToolCalls,
		FinishReason:     finish,
		PromptTokens:     resp.PromptTokens,
		CompletionTokens: resp.CompletionTokens,
		ChannelID:        resp.ChannelID,
		SettleTx:         resp.SettleTx,
		FlopGN:           resp.FlopGN,
	}, nil
}

// Evict cooperatively closes and removes a failed/bad pooled session.
func (p *PoolRunner) Evict(ctx context.Context, model, miner string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	key := poolKey(model, miner)
	delete(p.active, key)
	if p.cmd == nil || p.stdin == nil || p.reader == nil {
		return nil
	}
	_, err := p.exchangeLocked(ctx, poolWorkerRequest{
		ID:    p.seq.Add(1),
		Op:    "evict",
		Model: model,
		Miner: miner,
	})
	return err
}

// Close cooperatively shuts down all pooled sessions and disconnects the worker.
func (p *PoolRunner) Close(ctx context.Context) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return nil
	}
	p.closed = true
	clear(p.active)
	if p.cmd == nil {
		return nil
	}
	if p.stdin != nil && p.reader != nil {
		_, _ = p.exchangeLocked(ctx, poolWorkerRequest{
			ID: p.seq.Add(1),
			Op: "shutdown",
		})
	}
	if p.cmd != nil {
		p.killWorkerLocked()
	}
	return nil
}

var _ PooledSessionRunner = (*PoolRunner)(nil)
