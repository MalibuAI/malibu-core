package flopbridge

import (
	"bytes"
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
	"time"
)

const (
	maxRunnerStdoutBytes = 2 << 20 // 2 MiB
	maxRunnerStderrBytes = 64 << 10
)

// ToolCall represents an OpenAI-compatible tool invocation returned by a miner.
type ToolCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

// ChatTurnPayload mirrors the canonical FLOP SDK CHAT_TURN_KEYS surface with
// gateway-only metadata (store, prompt_cache_key, stream_options) stripped.
type ChatTurnPayload struct {
	Version           string           `json:"version,omitempty"`
	Model             string           `json:"model"`
	Messages          []map[string]any `json:"messages"`
	Temperature       *float64         `json:"temperature,omitempty"`
	TopP              *float64         `json:"top_p,omitempty"`
	MaxTokens         int              `json:"max_tokens,omitempty"`
	Seed              *int64           `json:"seed,omitempty"`
	Stop              any              `json:"stop,omitempty"`
	PresencePenalty   *float64         `json:"presence_penalty,omitempty"`
	FrequencyPenalty  *float64         `json:"frequency_penalty,omitempty"`
	LogitBias         map[string]any   `json:"logit_bias,omitempty"`
	Tools             []any            `json:"tools,omitempty"`
	ToolChoice        any              `json:"tool_choice,omitempty"`
	ParallelToolCalls *bool            `json:"parallel_tool_calls,omitempty"`
	ResponseFormat    any              `json:"response_format,omitempty"`
	ReasoningEffort   string           `json:"reasoning_effort,omitempty"`
	Stream            bool             `json:"stream,omitempty"`
}

// SessionRequest carries a single verified direct-session turn to the worker.
type SessionRequest struct {
	Candidate Candidate
	Chat      ChatTurnPayload
	claimID   int64
}

// SessionResult holds the verified output and token accounting of a FLOP turn.
type SessionResult struct {
	Reply            string     `json:"reply"`
	ReasoningContent string     `json:"reasoning_content,omitempty"`
	ToolCalls        []ToolCall `json:"tool_calls,omitempty"`
	FinishReason     string     `json:"finish_reason,omitempty"`
	PromptTokens     int        `json:"prompt_tokens"`
	CompletionTokens int        `json:"completion_tokens"`
	ChannelID        string     `json:"channel_id,omitempty"`
	SettleTx         string     `json:"settle_tx,omitempty"`
	FlopGN           float64    `json:"flop_gn,omitempty"`
}

// SessionError distinguishes retryable/miner-specific failures from account or
// chain safety stops so the HTTP server knows whether to fail over miners.
type SessionError struct {
	Code                 string
	Message              string
	HTTPStatus           int
	FailoverMiner        bool
	SessionClosed        bool
	ChannelID            string
	RefundableAfterBlock uint64
}

func (e *SessionError) Error() string {
	if e.Message != "" {
		return e.Message
	}
	return e.Code
}

// SessionRunner executes one funded P2P direct session turn against a miner.
type SessionRunner interface {
	RunDirectSession(ctx context.Context, req SessionRequest) (SessionResult, error)
}

type runnerWalletInput struct {
	URI              string `json:"uri,omitempty"`
	KeystorePath     string `json:"keystorePath,omitempty"`
	KeystorePassword string `json:"keystorePassword,omitempty"`
}

type runnerInputEnvelope struct {
	Network            string            `json:"network"`
	RPCURL             string            `json:"rpcUrl"`
	Wallet             runnerWalletInput `json:"wallet"`
	Miner              string            `json:"miner"`
	Endpoint           string            `json:"endpoint"`
	Model              string            `json:"model"`
	EscrowFLOP         float64           `json:"escrowFlop"`
	BalanceFloorFLOP   float64           `json:"balanceFloorFlop"`
	MaxFeeMultiplier   float64           `json:"maxFeeMultiplier"`
	MaxTokens          int               `json:"maxTokens"`
	MaxDurationSeconds int               `json:"maxDurationSeconds,omitempty"`
	Via                string            `json:"via"`
	Chat               ChatTurnPayload   `json:"chat"`
}

type runnerOutputEnvelope struct {
	OK                   bool       `json:"ok"`
	Reply                string     `json:"reply"`
	ReasoningContent     string     `json:"reasoning_content"`
	ToolCalls            []ToolCall `json:"tool_calls"`
	FinishReason         string     `json:"finish_reason"`
	PromptTokens         int        `json:"prompt_tokens"`
	CompletionTokens     int        `json:"completion_tokens"`
	ChannelID            string     `json:"channel_id"`
	SettleTx             string     `json:"settle_tx"`
	FlopGN               float64    `json:"flop_gn"`
	Code                 string     `json:"code"`
	Message              string     `json:"message"`
	FailoverMiner        bool       `json:"failoverMiner"`
	RefundableAfterBlock uint64     `json:"refundable_after_block,omitempty"`
}

// NodeRunner executes the standalone @flop-labs/sdk Node worker per session,
// passing wallet credentials strictly via stdin (never argv or shell).
type NodeRunner struct {
	cfg        Config
	scriptPath string
}

// NewNodeRunner validates and resolves the Node runner script path.
func NewNodeRunner(cfg Config) (*NodeRunner, error) {
	resolved, err := ResolveRunnerScriptPath(cfg.Runner.ScriptPath)
	if err != nil {
		return nil, err
	}
	return &NodeRunner{
		cfg:        cfg,
		scriptPath: resolved,
	}, nil
}

// ResolveRunnerScriptPath locates runner/session_runner.mjs cleanly across
// binary installs and local development invocations.
func ResolveRunnerScriptPath(configured string) (string, error) {
	if trimmed := strings.TrimSpace(configured); trimmed != "" {
		clean := filepath.Clean(trimmed)
		info, err := os.Stat(clean)
		if err != nil || info.IsDir() {
			return "", fmt.Errorf("runner script %q is missing or not a file", clean)
		}
		return clean, nil
	}
	var candidates []string
	if exe, err := os.Executable(); err == nil {
		exeDir := filepath.Dir(exe)
		candidates = append(candidates,
			filepath.Join(exeDir, "runner", "session_runner.mjs"),
			filepath.Join(exeDir, "..", "gateway", "cmd", "flop-bridge", "runner", "session_runner.mjs"),
		)
	}
	candidates = append(candidates,
		filepath.Join("gateway", "cmd", "flop-bridge", "runner", "session_runner.mjs"),
		filepath.Join("cmd", "flop-bridge", "runner", "session_runner.mjs"),
		filepath.Join("runner", "session_runner.mjs"),
	)
	for _, cand := range candidates {
		info, err := os.Stat(cand)
		if err == nil && !info.IsDir() {
			abs, err := filepath.Abs(cand)
			if err == nil {
				return abs, nil
			}
			return cand, nil
		}
	}
	return "", errors.New("could not locate flop-bridge runner/session_runner.mjs (set runner.script_path)")
}

// RunDirectSession launches the configured Node binary on session_runner.mjs
// and translates structured errors into SessionError values.
func (r *NodeRunner) RunDirectSession(ctx context.Context, req SessionRequest) (SessionResult, error) {
	in := runnerInputEnvelope{
		Network: r.cfg.Network,
		RPCURL:  r.cfg.RPCURL,
		Wallet: runnerWalletInput{
			URI:              r.cfg.Wallet.URI,
			KeystorePath:     r.cfg.Wallet.KeystorePath,
			KeystorePassword: r.cfg.Wallet.KeystorePassword,
		},
		Miner:            req.Candidate.Miner,
		Endpoint:         req.Candidate.Endpoint,
		Model:            req.Candidate.Model,
		EscrowFLOP:       req.Candidate.EffectiveEscrowFLOP,
		BalanceFloorFLOP: r.cfg.Session.BalanceFloorFLOP,
		MaxFeeMultiplier: r.cfg.Session.MaxFeeMultiplier,
		MaxTokens:        req.Candidate.MaxTokens,
		Via:              strings.ToLower(strings.TrimSpace(r.cfg.Session.Via)),
		Chat:             req.Chat,
	}
	encoded, err := json.Marshal(in)
	if err != nil {
		return SessionResult{}, fmt.Errorf("encode runner input: %w", err)
	}

	cmd := exec.CommandContext(ctx, r.cfg.Runner.NodeBinary, r.scriptPath)
	cmd.Stdin = bytes.NewReader(encoded)
	cmd.Env = minimalRunnerEnv()
	cmd.WaitDelay = 3 * time.Second

	var stdout, stderr cappedBuffer
	stdout.limit = maxRunnerStdoutBytes
	stderr.limit = maxRunnerStderrBytes
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	runErr := cmd.Run()
	rawOut := strings.TrimSpace(stdout.String())
	if rawOut == "" {
		if ctx.Err() != nil {
			return SessionResult{}, &SessionError{
				Code:          "timeout",
				Message:       "FLOP direct session timed out",
				HTTPStatus:    http.StatusGatewayTimeout,
				FailoverMiner: true,
			}
		}
		return SessionResult{}, &SessionError{
			Code:          "unavailable",
			Message:       sanitizeRunnerFailure(runErr, stderr.String()),
			HTTPStatus:    http.StatusBadGateway,
			FailoverMiner: true,
		}
	}

	var out runnerOutputEnvelope
	if err := json.Unmarshal([]byte(rawOut), &out); err != nil {
		return SessionResult{}, &SessionError{
			Code:          "unavailable",
			Message:       "malformed JSON output from FLOP session runner",
			HTTPStatus:    http.StatusBadGateway,
			FailoverMiner: true,
		}
	}
	if !out.OK {
		return SessionResult{}, mapRunnerError(out)
	}
	finish := strings.TrimSpace(out.FinishReason)
	if finish == "" {
		if len(out.ToolCalls) > 0 {
			finish = "tool_calls"
		} else {
			finish = "stop"
		}
	}
	return SessionResult{
		Reply:            out.Reply,
		ReasoningContent: out.ReasoningContent,
		ToolCalls:        out.ToolCalls,
		FinishReason:     finish,
		PromptTokens:     out.PromptTokens,
		CompletionTokens: out.CompletionTokens,
		ChannelID:        out.ChannelID,
		SettleTx:         out.SettleTx,
		FlopGN:           out.FlopGN,
	}, nil
}

func mapRunnerError(out runnerOutputEnvelope) *SessionError {
	code := strings.TrimSpace(out.Code)
	channelID := strings.TrimSpace(out.ChannelID)
	switch code {
	case "server_busy":
		return &SessionError{
			Code:                 code,
			Message:              scrubErrorText(out.Message, "all pooled FLOP session slots are busy"),
			HTTPStatus:           http.StatusTooManyRequests,
			FailoverMiner:        false,
			ChannelID:            channelID,
			RefundableAfterBlock: out.RefundableAfterBlock,
		}
	case "insufficient_balance", "fee_too_high":
		return &SessionError{
			Code:                 code,
			Message:              scrubErrorText(out.Message, "upstream FLOP session paused by wallet safety policy"),
			HTTPStatus:           http.StatusServiceUnavailable,
			FailoverMiner:        false,
			ChannelID:            channelID,
			RefundableAfterBlock: out.RefundableAfterBlock,
		}
	case "settlement_failed":
		return &SessionError{
			Code:                 code,
			Message:              scrubErrorText(out.Message, "FLOP post-turn settlement did not finalize; inspect channel before retrying"),
			HTTPStatus:           http.StatusBadGateway,
			FailoverMiner:        false,
			ChannelID:            channelID,
			RefundableAfterBlock: out.RefundableAfterBlock,
		}
	case "timeout":
		return &SessionError{
			Code:                 code,
			Message:              scrubErrorText(out.Message, "FLOP miner session timed out"),
			HTTPStatus:           http.StatusGatewayTimeout,
			FailoverMiner:        true,
			ChannelID:            channelID,
			RefundableAfterBlock: out.RefundableAfterBlock,
		}
	case "miner_rejected", "turn_failed":
		return &SessionError{
			Code:                 code,
			Message:              scrubErrorText(out.Message, "FLOP miner rejected or failed session turn"),
			HTTPStatus:           http.StatusBadGateway,
			FailoverMiner:        true,
			ChannelID:            channelID,
			RefundableAfterBlock: out.RefundableAfterBlock,
		}
	default:
		return &SessionError{
			Code:                 "unavailable",
			Message:              scrubErrorText(out.Message, "FLOP upstream session failed"),
			HTTPStatus:           http.StatusBadGateway,
			FailoverMiner:        out.FailoverMiner,
			ChannelID:            channelID,
			RefundableAfterBlock: out.RefundableAfterBlock,
		}
	}
}

func minimalRunnerEnv() []string {
	allowed := []string{"PATH", "HOME", "NODE_ENV", "NODE_OPTIONS", "NODE_EXTRA_CA_CERTS", "SSL_CERT_FILE", "SSL_CERT_DIR", "TMPDIR"}
	out := make([]string, 0, len(allowed))
	for _, key := range allowed {
		if val, ok := os.LookupEnv(key); ok {
			out = append(out, key+"="+val)
		}
	}
	return out
}

func sanitizeRunnerFailure(runErr error, stderr string) string {
	_ = stderr
	if runErr == nil {
		return "FLOP session worker exited without output"
	}
	var exitErr *exec.ExitError
	if errors.As(runErr, &exitErr) {
		return fmt.Sprintf("FLOP session worker exited with code %d", exitErr.ExitCode())
	}
	return "FLOP session worker execution failed"
}

func scrubErrorText(raw, fallback string) string {
	msg := strings.TrimSpace(raw)
	if msg == "" || len(msg) > 220 {
		return fallback
	}
	lower := strings.ToLower(msg)
	for _, forbidden := range []string{"http://", "https://", "wss://", "ws://", "/users/", "/home/", "mnemonic", "seed", "password", "keystore", "bearer "} {
		if strings.Contains(lower, forbidden) {
			return fallback
		}
	}
	return msg
}

type cappedBuffer struct {
	buf   bytes.Buffer
	limit int
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	if b.limit <= 0 {
		return len(p), nil
	}
	rem := b.limit - b.buf.Len()
	if rem > 0 {
		if len(p) > rem {
			_, _ = b.buf.Write(p[:rem])
		} else {
			_, _ = b.buf.Write(p)
		}
	}
	// Report full write to avoid breaking child stdout/stderr pipes.
	return len(p), nil
}

func (b *cappedBuffer) String() string {
	return b.buf.String()
}

var _ io.Writer = (*cappedBuffer)(nil)
