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

// PrewarmablePoolRunner extends PooledSessionRunner with background session
// pre-opening and cooperative idle reaping.
type PrewarmablePoolRunner interface {
	PooledSessionRunner
	Prewarm(ctx context.Context, cand Candidate) error
	ReapExpired(ctx context.Context) error
}

// BusyMinerProvider reports miner pubkeys with active in-flight pooled operations.
type BusyMinerProvider interface {
	BusyMiners(model string) [][32]byte
}

// BusyPooledSessionLookup locates an in-flight pooled session with spare turn capacity.
type BusyPooledSessionLookup interface {
	LookupBusyPooled(model string) (Candidate, bool)
}

// PooledSlotClaimer atomically reserves idle pooled or fresh miner slots before dispatch.
type PooledSlotClaimer interface {
	TryClaimPooled(model string, exclude map[[32]byte]struct{}) (Candidate, int64, func(), bool)
	TryClaimCandidate(model string, cand Candidate) (int64, func(), bool)
}

type poolWorkerInitConfig struct {
	Network               string            `json:"network"`
	RPCURL                string            `json:"rpcUrl"`
	Wallet                runnerWalletInput `json:"wallet"`
	BalanceFloorFLOP      float64           `json:"balanceFloorFlop"`
	MaxFeeMultiplier      float64           `json:"maxFeeMultiplier"`
	TimeoutSeconds        int               `json:"timeoutSeconds"`
	JournalDir            string            `json:"journalDir"`
	IndexerURL            string            `json:"indexerUrl,omitempty"`
	WindowSeconds         int               `json:"windowSeconds"`
	MinOfferWindowSeconds int               `json:"minOfferWindowSeconds"`
	MaxLockSeconds        int               `json:"maxLockSeconds"`
	MaxChannelFLOP        float64           `json:"maxChannelFlop"`
	BudgetFLOP            float64           `json:"budgetFlop"`
	IdleTTLSeconds        int               `json:"idleTtlSeconds"`
	MaxTurnsPerSession    int               `json:"maxTurnsPerSession"`
	MaxSessions           int               `json:"maxSessions"`
	MaxConcurrency        int               `json:"maxConcurrency,omitempty"`
}

type poolWorkerRequest struct {
	ID          int64                 `json:"id"`
	Op          string                `json:"op"`
	TargetID    int64                 `json:"targetId,omitempty"`
	Config      *poolWorkerInitConfig `json:"config,omitempty"`
	RequestID   string                `json:"requestId,omitempty"`
	Miner       string                `json:"miner,omitempty"`
	Endpoint    string                `json:"endpoint,omitempty"`
	Model       string                `json:"model,omitempty"`
	EscrowFLOP  float64               `json:"escrowFlop,omitempty"`
	MaxTokens   int                   `json:"maxTokens,omitempty"`
	SignedOffer json.RawMessage       `json:"signedOffer,omitempty"`
	Chat        *ChatTurnPayload      `json:"chat,omitempty"`
}

type poolSlot struct {
	Model      string `json:"model"`
	Miner      string `json:"miner"`
	Turns      int    `json:"turns"`
	LastUsedAt int64  `json:"last_used_at"`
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
	SessionClosed        bool       `json:"session_closed,omitempty"`
	PreservedSession     bool       `json:"preserved_session,omitempty"`
	PoolActiveSessions   int        `json:"pool_active_sessions,omitempty"`
	Sessions             []poolSlot `json:"sessions,omitempty"`
	Evicted              bool       `json:"evicted,omitempty"`
	Code                 string     `json:"code,omitempty"`
	Message              string     `json:"message,omitempty"`
	FailoverMiner        bool       `json:"failoverMiner,omitempty"`
	RefundableAfterBlock uint64     `json:"refundable_after_block,omitempty"`
}

type poolReply struct {
	resp poolWorkerResponse
	seq  uint64
	err  error
}

type trackedPooledSession struct {
	candidate Candidate
	turns     int
	lastUsed  time.Time
	mutSeq    uint64
}

type inFlightCall struct {
	id       int64
	cand     Candidate
	draining bool
}

type pendingCall struct {
	ch       chan poolReply
	key      string
	canceled bool
	permit   func()
}

type queuePermitKey struct{}

type queuePermitHolder struct {
	release func()
	adopted atomic.Bool
}

func withQueuePermit(ctx context.Context, release func()) (context.Context, func()) {
	h := &queuePermitHolder{release: release}
	return context.WithValue(ctx, queuePermitKey{}, h), func() {
		if !h.adopted.Load() && h.release != nil {
			h.release()
		}
	}
}

func adoptQueuePermit(ctx context.Context) func() {
	if h, ok := ctx.Value(queuePermitKey{}).(*queuePermitHolder); ok && h != nil && h.release != nil && h.adopted.CompareAndSwap(false, true) {
		return h.release
	}
	return nil
}

// PoolRunner manages a persistent Node pool_worker.mjs subprocess over NDJSON
// stdin/stdout to reuse open LongSession compute channels across turns.
//
// Lock discipline:
//   - activeMu guards active map only so LookupPooled/ActiveSessions (/healthz)
//     never block behind in-flight turns.
//   - lifeMu guards worker process start/stop and generation counter.
//   - writeMu serializes writes to worker stdin.
//   - pendMu guards pending response waiters matched by request ID.
//
// Caller context cancellation cancels only that turn via op:"cancel" without
// killing the worker process and orphaning other healthy pooled channels.
type PoolRunner struct {
	cfg        Config
	scriptPath string
	journalDir string
	seq        atomic.Int64
	replySeq   atomic.Uint64
	nowFunc    func() time.Time

	lifeMu   sync.Mutex
	initMu   sync.Mutex
	closed   bool
	ready    bool
	cmd      *exec.Cmd
	waitDone chan struct{}
	stdin    io.WriteCloser
	gen      uint64
	stderr   cappedBuffer
	writeMu  sync.Mutex

	pendMu  sync.Mutex
	pending map[int64]*pendingCall

	activeMu sync.Mutex
	mutSeq   uint64
	active   map[string]trackedPooledSession
	replyAt  map[string]uint64
	inFlight map[string][]inFlightCall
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
		pending:    make(map[int64]*pendingCall),
		active:     make(map[string]trackedPooledSession),
		replyAt:    make(map[string]uint64),
		inFlight:   make(map[string][]inFlightCall),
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

func (p *PoolRunner) clearActive() {
	p.activeMu.Lock()
	p.mutSeq++
	clear(p.active)
	clear(p.replyAt)
	clear(p.inFlight)
	p.activeMu.Unlock()
}

func (p *PoolRunner) pruneReplySeqLocked(key string) {
	if _, alive := p.active[key]; !alive && len(p.inFlight[key]) == 0 {
		delete(p.replyAt, key)
	}
}

func (p *PoolRunner) deleteActive(key string) {
	p.activeMu.Lock()
	p.mutSeq++
	delete(p.active, key)
	p.pruneReplySeqLocked(key)
	p.activeMu.Unlock()
}

func (p *PoolRunner) applyWorkerDelete(key string, rseq uint64) {
	p.activeMu.Lock()
	if rseq == 0 || rseq >= p.replyAt[key] {
		if rseq > 0 {
			p.replyAt[key] = rseq
		}
		p.mutSeq++
		delete(p.active, key)
	}
	p.pruneReplySeqLocked(key)
	p.activeMu.Unlock()
}

func (p *PoolRunner) applyWorkerActive(key string, rseq uint64, entry trackedPooledSession, preserveReusedLastUsed bool) {
	p.activeMu.Lock()
	if rseq == 0 || rseq >= p.replyAt[key] {
		if rseq > 0 {
			p.replyAt[key] = rseq
		}
		if preserveReusedLastUsed {
			if existing, ok := p.active[key]; ok && existing.candidate.Endpoint == entry.candidate.Endpoint {
				entry.lastUsed = existing.lastUsed
			}
		}
		p.mutSeq++
		entry.mutSeq = p.mutSeq
		p.active[key] = entry
	}
	p.activeMu.Unlock()
}

func (p *PoolRunner) setActive(key string, entry trackedPooledSession) {
	p.applyWorkerActive(key, 0, entry, false)
}

// LookupPooled returns the most recently used healthy pooled miner candidate for model.
// Never blocks behind in-flight worker I/O.
func (p *PoolRunner) LookupPooled(model string) (Candidate, bool) {
	p.activeMu.Lock()
	defer p.activeMu.Unlock()
	_, best, found := p.findIdlePooledLocked(model, nil)
	if !found {
		return Candidate{}, false
	}
	return best.candidate, true
}

func (p *PoolRunner) findIdlePooledLocked(model string, exclude map[[32]byte]struct{}) (string, trackedPooledSession, bool) {
	if len(p.active) == 0 {
		return "", trackedPooledSession{}, false
	}
	now := p.nowFunc()
	idleTTL := time.Duration(p.cfg.Session.Pool.IdleTTLSeconds) * time.Second
	maxTurns := p.cfg.Session.Pool.MaxTurnsPerSession
	wantModel := strings.ToLower(strings.TrimSpace(model))

	var bestKey string
	var best trackedPooledSession
	var found bool
	for key, entry := range p.active {
		if len(p.inFlight[key]) > 0 {
			continue
		}
		if idleTTL > 0 && now.Sub(entry.lastUsed) >= idleTTL {
			delete(p.active, key)
			p.pruneReplySeqLocked(key)
			continue
		}
		if maxTurns > 0 && entry.turns >= maxTurns {
			delete(p.active, key)
			p.pruneReplySeqLocked(key)
			continue
		}
		if strings.ToLower(strings.TrimSpace(entry.candidate.Model)) != wantModel {
			continue
		}
		if exclude != nil {
			if _, skip := exclude[entry.candidate.Pubkey]; skip {
				continue
			}
		}
		if !found || entry.lastUsed.After(best.lastUsed) {
			bestKey = key
			best = entry
			found = true
		}
	}
	return bestKey, best, found
}

func normalizeInFlightCandidate(cand Candidate) Candidate {
	var zero [32]byte
	if cand.Pubkey == zero && strings.TrimSpace(cand.Miner) != "" {
		if _, decoded, err := DecodeSS58(cand.Miner); err == nil {
			cand.Pubkey = decoded
		}
	}
	cand.SignedOffer = nil
	return cand
}

func (p *PoolRunner) beginInFlight(key string, callID int64, cand Candidate) {
	cand = normalizeInFlightCandidate(cand)
	p.activeMu.Lock()
	p.inFlight[key] = append(p.inFlight[key], inFlightCall{id: callID, cand: cand})
	p.activeMu.Unlock()
}

func (p *PoolRunner) setDraining(key string, callID int64, val bool) {
	p.activeMu.Lock()
	for i := range p.inFlight[key] {
		if p.inFlight[key][i].id == callID {
			p.inFlight[key][i].draining = val
			break
		}
	}
	p.activeMu.Unlock()
}

func (p *PoolRunner) TryClaimPooled(model string, exclude map[[32]byte]struct{}) (Candidate, int64, func(), bool) {
	p.activeMu.Lock()
	bestKey, best, found := p.findIdlePooledLocked(model, exclude)
	if !found {
		p.activeMu.Unlock()
		return Candidate{}, 0, nil, false
	}
	callID := p.seq.Add(1)
	p.inFlight[bestKey] = append(p.inFlight[bestKey], inFlightCall{id: callID, cand: normalizeInFlightCandidate(best.candidate)})
	p.activeMu.Unlock()
	return best.candidate, callID, sync.OnceFunc(func() { p.endInFlight(bestKey, callID) }), true
}

func (p *PoolRunner) TryClaimCandidate(model string, cand Candidate) (int64, func(), bool) {
	candCopy := cand
	candCopy.Model = model
	candCopy = normalizeInFlightCandidate(candCopy)
	key := poolKey(model, cand.Miner)
	p.activeMu.Lock()
	if len(p.inFlight[key]) > 0 {
		p.activeMu.Unlock()
		return 0, nil, false
	}
	callID := p.seq.Add(1)
	p.inFlight[key] = append(p.inFlight[key], inFlightCall{id: callID, cand: candCopy})
	p.activeMu.Unlock()
	return callID, sync.OnceFunc(func() { p.endInFlight(key, callID) }), true
}

func (p *PoolRunner) endInFlight(key string, callID int64) {
	p.endInFlightMode(key, callID, false)
}

func (p *PoolRunner) endInFlightMode(key string, callID int64, fromWorker bool) {
	p.activeMu.Lock()
	calls := p.inFlight[key]
	for i := range calls {
		if calls[i].id == callID {
			if calls[i].draining && !fromWorker {
				p.activeMu.Unlock()
				return
			}
			calls = append(calls[:i], calls[i+1:]...)
			break
		}
	}
	if len(calls) == 0 {
		delete(p.inFlight, key)
	} else {
		p.inFlight[key] = calls
	}
	p.pruneReplySeqLocked(key)
	p.activeMu.Unlock()
}

func (p *PoolRunner) BusyMiners(model string) [][32]byte {
	p.activeMu.Lock()
	defer p.activeMu.Unlock()
	if len(p.inFlight) == 0 {
		return nil
	}
	wantModel := strings.ToLower(strings.TrimSpace(model))
	var zero [32]byte
	seen := make(map[[32]byte]struct{}, len(p.inFlight))
	out := make([][32]byte, 0, len(p.inFlight))
	for key, calls := range p.inFlight {
		if len(calls) == 0 {
			continue
		}
		cand := calls[len(calls)-1].cand
		if tracked, ok := p.active[key]; ok {
			cand = tracked.candidate
		}
		if strings.ToLower(strings.TrimSpace(cand.Model)) != wantModel {
			continue
		}
		pub := normalizeInFlightCandidate(cand).Pubkey
		if _, dup := seen[pub]; pub != zero && !dup {
			seen[pub] = struct{}{}
			out = append(out, pub)
		}
	}
	return out
}

func (p *PoolRunner) LookupBusyPooled(model string) (Candidate, bool) {
	p.activeMu.Lock()
	defer p.activeMu.Unlock()
	maxTurns, wantModel := p.cfg.Session.Pool.MaxTurnsPerSession, strings.ToLower(strings.TrimSpace(model))
	var best trackedPooledSession
	var found bool
	for key, entry := range p.active {
		inflight := len(p.inFlight[key])
		if inflight == 0 || (maxTurns > 0 && entry.turns+inflight >= maxTurns) || strings.ToLower(strings.TrimSpace(entry.candidate.Model)) != wantModel {
			continue
		}
		if !found || entry.lastUsed.After(best.lastUsed) {
			best, found = entry, true
		}
	}
	if found {
		return best.candidate, true
	}
	for key, calls := range p.inFlight {
		if len(calls) == 0 || (maxTurns > 0 && len(calls) >= maxTurns) {
			continue
		}
		if _, active := p.active[key]; !active && strings.ToLower(strings.TrimSpace(calls[0].cand.Model)) == wantModel {
			return calls[0].cand, true
		}
	}
	return Candidate{}, false
}

// ActiveSessions returns the number of currently tracked non-expired pooled sessions.
// Never blocks behind in-flight worker I/O.
func (p *PoolRunner) ActiveSessions() int {
	p.activeMu.Lock()
	defer p.activeMu.Unlock()
	now := p.nowFunc()
	idleTTL := time.Duration(p.cfg.Session.Pool.IdleTTLSeconds) * time.Second
	count := 0
	for key, entry := range p.active {
		if len(p.inFlight[key]) == 0 && idleTTL > 0 && now.Sub(entry.lastUsed) >= idleTTL {
			delete(p.active, key)
			p.pruneReplySeqLocked(key)
			continue
		}
		count++
	}
	return count
}

func (p *PoolRunner) failPending(err error) {
	p.pendMu.Lock()
	var permits []func()
	for id, pc := range p.pending {
		delete(p.pending, id)
		if pc.canceled {
			if pc.permit != nil {
				permits = append(permits, pc.permit)
			}
			continue
		}
		select {
		case pc.ch <- poolReply{err: err}:
		default:
		}
	}
	p.pendMu.Unlock()
	for _, rel := range permits {
		rel()
	}
}

func (p *PoolRunner) finishCanceledCall(key string, callID int64, out poolWorkerResponse, rseq uint64) {
	if (!out.OK && strings.TrimSpace(out.Code) != "server_busy" && !out.PreservedSession) || out.SessionClosed {
		p.applyWorkerDelete(key, rseq)
	}
	p.endInFlightMode(key, callID, true)
}

func (p *PoolRunner) readLoop(gen uint64, stdout io.ReadCloser) {
	reader := bufio.NewReaderSize(stdout, 64<<10)
	var loopErr error
	for {
		var buf []byte
		for {
			part, isPrefix, rErr := reader.ReadLine()
			if len(buf)+len(part) > maxPoolLineBytes {
				loopErr = errors.New("pool worker response exceeds line limit")
				break
			}
			buf = append(buf, part...)
			if rErr != nil {
				loopErr = rErr
				break
			}
			if !isPrefix {
				break
			}
		}
		if loopErr != nil {
			break
		}
		if len(buf) == 0 {
			continue
		}
		var out poolWorkerResponse
		if err := json.Unmarshal(buf, &out); err != nil {
			loopErr = fmt.Errorf("decode pool worker response: %w", err)
			break
		}
		rseq := p.replySeq.Add(1)
		p.pendMu.Lock()
		pc, ok := p.pending[out.ID]
		var canceled bool
		var permit func()
		if ok {
			delete(p.pending, out.ID)
			canceled, permit = pc.canceled, pc.permit
		}
		p.pendMu.Unlock()
		if ok {
			if canceled {
				p.finishCanceledCall(pc.key, out.ID, out, rseq)
				if permit != nil {
					permit()
				}
			} else {
				select {
				case pc.ch <- poolReply{resp: out, seq: rseq}:
				default:
				}
			}
		}
	}

	_ = stdout.Close()
	if loopErr == nil {
		loopErr = io.EOF
	}
	p.lifeMu.Lock()
	var (
		cmd      *exec.Cmd
		stdin    io.WriteCloser
		waitDone chan struct{}
	)
	if p.gen == gen {
		cmd, stdin, waitDone = p.detachWorkerLocked()
	}
	p.lifeMu.Unlock()
	if cmd != nil {
		p.stopWorkerGraceful(cmd, stdin, waitDone, defaultWorkerStopGrace)
	}
	p.failPending(fmt.Errorf("read pool worker response: %w", loopErr))
}

const defaultWorkerStopGrace = 5 * time.Second

func (p *PoolRunner) detachWorkerLocked() (*exec.Cmd, io.WriteCloser, chan struct{}) {
	p.ready = false
	cmd := p.cmd
	stdin := p.stdin
	waitDone := p.waitDone
	p.cmd = nil
	p.stdin = nil
	p.waitDone = nil
	p.clearActive()
	return cmd, stdin, waitDone
}

func (p *PoolRunner) stopWorkerGraceful(cmd *exec.Cmd, stdin io.WriteCloser, waitDone chan struct{}, grace time.Duration) {
	if stdin != nil {
		// Closing stdin triggers pool_worker.mjs's EOF handler to cooperatively
		// close open LongSession channels before exiting.
		_ = stdin.Close()
	}
	if cmd == nil {
		return
	}
	if waitDone != nil && grace > 0 {
		timer := time.NewTimer(grace)
		defer timer.Stop()
		select {
		case <-waitDone:
			return
		case <-timer.C:
		}
	}
	if cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
	if waitDone != nil {
		<-waitDone
	} else {
		_ = cmd.Wait()
	}
}

func (p *PoolRunner) ensureWorker(ctx context.Context) error {
	p.initMu.Lock()
	defer p.initMu.Unlock()

	p.lifeMu.Lock()
	if p.closed {
		p.lifeMu.Unlock()
		return errors.New("pool runner is closed")
	}
	if p.ready && p.cmd != nil && p.stdin != nil {
		p.lifeMu.Unlock()
		return nil
	}

	p.killWorkerLocked()

	cmd := exec.Command(p.cfg.Runner.NodeBinary, p.scriptPath)
	cmd.Env = minimalRunnerEnv()
	p.stderr = cappedBuffer{limit: maxRunnerStderrBytes}
	cmd.Stderr = &p.stderr

	stdin, err := cmd.StdinPipe()
	if err != nil {
		p.lifeMu.Unlock()
		return fmt.Errorf("pool worker stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		p.lifeMu.Unlock()
		return fmt.Errorf("pool worker stdout pipe: %w", err)
	}
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		p.lifeMu.Unlock()
		return fmt.Errorf("start pool worker: %w", err)
	}

	p.gen++
	gen := p.gen
	waitDone := make(chan struct{})
	p.cmd = cmd
	p.stdin = stdin
	p.waitDone = waitDone
	p.clearActive()
	go func() {
		_ = cmd.Wait()
		close(waitDone)
	}()
	go p.readLoop(gen, stdout)
	p.lifeMu.Unlock()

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
			IndexerURL:            strings.TrimSpace(p.cfg.Session.Pool.IndexerURL),
			WindowSeconds:         p.cfg.Session.Pool.WindowSeconds,
			MinOfferWindowSeconds: p.cfg.Session.Pool.MinOfferWindowSeconds,
			MaxLockSeconds:        p.cfg.Session.Pool.MaxLockSeconds,
			MaxChannelFLOP:        p.cfg.Session.Pool.MaxChannelFLOP,
			BudgetFLOP:            p.cfg.Session.Pool.BudgetFLOP,
			IdleTTLSeconds:        p.cfg.Session.Pool.IdleTTLSeconds,
			MaxTurnsPerSession:    p.cfg.Session.Pool.MaxTurnsPerSession,
			MaxSessions:           p.cfg.Session.Pool.MaxSessions,
			MaxConcurrency:        p.cfg.Session.Pool.MaxConcurrency,
		},
	}
	resp, err := p.exchange(ctx, initReq)
	if err != nil {
		p.lifeMu.Lock()
		var (
			c  *exec.Cmd
			in io.WriteCloser
			wd chan struct{}
		)
		if p.gen == gen {
			c, in, wd = p.detachWorkerLocked()
		}
		p.lifeMu.Unlock()
		if c != nil {
			p.stopWorkerGraceful(c, in, wd, defaultWorkerStopGrace)
		}
		return err
	}
	if !resp.OK {
		p.lifeMu.Lock()
		var (
			c  *exec.Cmd
			in io.WriteCloser
			wd chan struct{}
		)
		if p.gen == gen {
			c, in, wd = p.detachWorkerLocked()
		}
		p.lifeMu.Unlock()
		if c != nil {
			p.stopWorkerGraceful(c, in, wd, defaultWorkerStopGrace)
		}
		return mapRunnerError(runnerOutputEnvelope{
			Code:          resp.Code,
			Message:       resp.Message,
			FailoverMiner: resp.FailoverMiner,
		})
	}
	p.lifeMu.Lock()
	if p.gen == gen {
		p.ready = true
	}
	p.lifeMu.Unlock()
	return nil
}

func (p *PoolRunner) writeRequest(req poolWorkerRequest) error {
	raw, err := json.Marshal(req)
	if err != nil {
		return fmt.Errorf("encode pool worker request: %w", err)
	}
	p.lifeMu.Lock()
	stdin := p.stdin
	p.lifeMu.Unlock()
	if stdin == nil {
		return errors.New("pool worker is not running")
	}
	p.writeMu.Lock()
	_, err = stdin.Write(append(raw, '\n'))
	p.writeMu.Unlock()
	if err != nil {
		return fmt.Errorf("write pool worker request: %w", err)
	}
	return nil
}

func (p *PoolRunner) exchange(ctx context.Context, req poolWorkerRequest) (poolWorkerResponse, error) {
	resp, _, err := p.exchangeSeq(ctx, "", req)
	return resp, err
}

func (p *PoolRunner) exchangeSeq(ctx context.Context, key string, req poolWorkerRequest) (poolWorkerResponse, uint64, error) {
	pc := &pendingCall{ch: make(chan poolReply, 1), key: key}
	p.pendMu.Lock()
	p.pending[req.ID] = pc
	p.pendMu.Unlock()

	if err := p.writeRequest(req); err != nil {
		p.pendMu.Lock()
		delete(p.pending, req.ID)
		p.pendMu.Unlock()
		return poolWorkerResponse{}, 0, err
	}

	select {
	case <-ctx.Done():
		trackDrain := req.Op == "turn" || req.Op == "prewarm"
		if trackDrain {
			p.setDraining(key, req.ID, true)
		}
		p.pendMu.Lock()
		_, stillPending := p.pending[req.ID]
		if stillPending && trackDrain {
			pc.canceled = true
			pc.permit = adoptQueuePermit(ctx)
		} else {
			delete(p.pending, req.ID)
		}
		p.pendMu.Unlock()
		if !stillPending {
			if trackDrain {
				p.setDraining(key, req.ID, false)
			}
			reply := <-pc.ch
			if reply.err != nil {
				return poolWorkerResponse{}, 0, reply.err
			}
			return reply.resp, reply.seq, nil
		}
		if trackDrain {
			_ = p.writeRequest(poolWorkerRequest{ID: p.seq.Add(1), Op: "cancel", TargetID: req.ID})
		}
		return poolWorkerResponse{}, 0, ctx.Err()
	case reply := <-pc.ch:
		if reply.err != nil {
			return poolWorkerResponse{}, 0, reply.err
		}
		return reply.resp, reply.seq, nil
	}
}

func (p *PoolRunner) killWorkerLocked() {
	cmd, stdin, waitDone := p.detachWorkerLocked()
	if stdin != nil {
		_ = stdin.Close()
	}
	if cmd != nil {
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		if waitDone != nil {
			<-waitDone
		} else {
			_ = cmd.Wait()
		}
	}
	p.failPending(errors.New("pool worker stopped"))
}

// RunDirectSession executes a turn through the persistent LongSession worker,
// reusing an existing healthy channel for (model, miner) whenever available.
func (p *PoolRunner) RunDirectSession(ctx context.Context, req SessionRequest) (SessionResult, error) {
	if err := p.ensureWorker(ctx); err != nil {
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
	key := poolKey(req.Candidate.Model, req.Candidate.Miner)
	turnID := req.claimID
	if turnID == 0 {
		turnID = p.seq.Add(1)
		p.beginInFlight(key, turnID, req.Candidate)
	}
	defer p.endInFlight(key, turnID)
	resp, rseq, err := p.exchangeSeq(ctx, key, poolWorkerRequest{
		ID:          turnID,
		Op:          "turn",
		RequestID:   fmt.Sprintf("fb-%d-%d", p.nowFunc().UnixNano(), turnID),
		Miner:       req.Candidate.Miner,
		Endpoint:    req.Candidate.Endpoint,
		Model:       req.Candidate.Model,
		EscrowFLOP:  req.Candidate.EffectiveEscrowFLOP,
		MaxTokens:   req.Candidate.MaxTokens,
		SignedOffer: req.Candidate.SignedOffer,
		Chat:        &chat,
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
		p.deleteActive(key)
		return SessionResult{}, &SessionError{
			Code:          "unavailable",
			Message:       "FLOP pool worker disconnected during turn",
			HTTPStatus:    http.StatusBadGateway,
			FailoverMiner: true,
		}
	}

	if !resp.OK {
		mapped := mapRunnerError(runnerOutputEnvelope{
			Code:                 resp.Code,
			Message:              resp.Message,
			FailoverMiner:        resp.FailoverMiner,
			ChannelID:            resp.ChannelID,
			RefundableAfterBlock: resp.RefundableAfterBlock,
		})
		mapped.SessionClosed = true
		if strings.TrimSpace(resp.Code) != "server_busy" && !resp.PreservedSession {
			p.applyWorkerDelete(key, rseq)
		}
		return SessionResult{}, mapped
	}

	maxTurns := p.cfg.Session.Pool.MaxTurnsPerSession
	if resp.SessionClosed || (maxTurns > 0 && resp.SessionTurns >= maxTurns) {
		p.applyWorkerDelete(key, rseq)
	} else {
		trackedCand := req.Candidate
		trackedCand.SignedOffer = nil
		p.applyWorkerActive(key, rseq, trackedPooledSession{
			candidate: trackedCand,
			turns:     resp.SessionTurns,
			lastUsed:  p.nowFunc(),
		}, false)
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

// Prewarm opens (or confirms an existing healthy) pooled LongSession for cand,
// running one minimal warmup turn to eagerly open the on-chain channel.
func (p *PoolRunner) Prewarm(ctx context.Context, cand Candidate) error {
	if err := p.ensureWorker(ctx); err != nil {
		if ctx.Err() != nil {
			return &SessionError{
				Code:          "timeout",
				Message:       "FLOP pooled session prewarm timed out",
				HTTPStatus:    http.StatusGatewayTimeout,
				FailoverMiner: true,
			}
		}
		var se *SessionError
		if errors.As(err, &se) {
			return se
		}
		return &SessionError{
			Code:          "unavailable",
			Message:       "FLOP pool worker failed to start",
			HTTPStatus:    http.StatusBadGateway,
			FailoverMiner: true,
		}
	}

	prewarmID := p.seq.Add(1)
	key := poolKey(cand.Model, cand.Miner)
	p.beginInFlight(key, prewarmID, cand)
	defer p.endInFlight(key, prewarmID)
	resp, rseq, err := p.exchangeSeq(ctx, key, poolWorkerRequest{
		ID:          prewarmID,
		Op:          "prewarm",
		Miner:       cand.Miner,
		Endpoint:    cand.Endpoint,
		Model:       cand.Model,
		EscrowFLOP:  cand.EffectiveEscrowFLOP,
		MaxTokens:   cand.MaxTokens,
		SignedOffer: cand.SignedOffer,
	})
	if err != nil {
		if ctx.Err() != nil {
			return &SessionError{
				Code:          "timeout",
				Message:       "FLOP pooled session prewarm timed out",
				HTTPStatus:    http.StatusGatewayTimeout,
				FailoverMiner: true,
			}
		}
		p.deleteActive(key)
		return &SessionError{
			Code:          "unavailable",
			Message:       "FLOP pool worker disconnected during prewarm",
			HTTPStatus:    http.StatusBadGateway,
			FailoverMiner: true,
		}
	}
	if !resp.OK {
		if strings.TrimSpace(resp.Code) != "server_busy" {
			p.applyWorkerDelete(key, rseq)
		}
		return mapRunnerError(runnerOutputEnvelope{
			Code:                 resp.Code,
			Message:              resp.Message,
			FailoverMiner:        resp.FailoverMiner,
			ChannelID:            resp.ChannelID,
			RefundableAfterBlock: resp.RefundableAfterBlock,
		})
	}

	if maxTurns := p.cfg.Session.Pool.MaxTurnsPerSession; resp.SessionClosed || (maxTurns > 0 && resp.SessionTurns >= maxTurns) {
		if resp.SessionClosed {
			p.applyWorkerDelete(key, rseq)
		} else {
			_ = p.Evict(ctx, cand.Model, cand.Miner)
		}
		return nil
	}

	trackedCand := cand
	trackedCand.SignedOffer = nil
	p.applyWorkerActive(key, rseq, trackedPooledSession{
		candidate: trackedCand,
		turns:     resp.SessionTurns,
		lastUsed:  p.nowFunc(),
	}, resp.Reused)
	return nil
}

// ReapExpired prunes locally expired entries and triggers cooperative idle
// reaping inside pool_worker.mjs if the worker process is running.
func (p *PoolRunner) ReapExpired(ctx context.Context) error {
	_ = p.ActiveSessions()
	p.lifeMu.Lock()
	running := p.cmd != nil && p.stdin != nil
	p.lifeMu.Unlock()
	if !running {
		return nil
	}
	p.activeMu.Lock()
	snapSeq := p.mutSeq
	p.activeMu.Unlock()
	resp, statusSeq, err := p.exchangeSeq(ctx, "", poolWorkerRequest{
		ID: p.seq.Add(1),
		Op: "status",
	})
	if err != nil {
		return err
	}
	if !resp.OK {
		return mapRunnerError(runnerOutputEnvelope{
			Code:          resp.Code,
			Message:       resp.Message,
			FailoverMiner: resp.FailoverMiner,
		})
	}
	if resp.Sessions != nil {
		liveKeys := make(map[string]int, len(resp.Sessions))
		for _, s := range resp.Sessions {
			liveKeys[poolKey(s.Model, s.Miner)] = s.Turns
		}
		p.activeMu.Lock()
		for key, entry := range p.active {
			if len(p.inFlight[key]) > 0 || entry.mutSeq > snapSeq || (statusSeq > 0 && p.replyAt[key] > statusSeq) {
				continue
			}
			turns, alive := liveKeys[key]
			if !alive {
				p.mutSeq++
				delete(p.active, key)
				p.pruneReplySeqLocked(key)
				continue
			}
			if turns > 0 && turns != entry.turns {
				p.mutSeq++
				entry.turns = turns
				entry.mutSeq = p.mutSeq
				p.active[key] = entry
			}
		}
		p.activeMu.Unlock()
	}
	return nil
}

// Evict cooperatively closes and removes a failed/bad pooled session.
func (p *PoolRunner) Evict(ctx context.Context, model, miner string) error {
	key := poolKey(model, miner)
	p.deleteActive(key)
	p.lifeMu.Lock()
	running := p.cmd != nil && p.stdin != nil
	p.lifeMu.Unlock()
	if !running {
		return nil
	}
	_, err := p.exchange(ctx, poolWorkerRequest{
		ID:    p.seq.Add(1),
		Op:    "evict",
		Model: model,
		Miner: miner,
	})
	return err
}

// Close cooperatively shuts down all pooled sessions and disconnects the worker.
func (p *PoolRunner) Close(ctx context.Context) error {
	p.lifeMu.Lock()
	if p.closed {
		p.lifeMu.Unlock()
		return nil
	}
	p.closed = true
	running := p.cmd != nil && p.stdin != nil
	p.lifeMu.Unlock()

	p.clearActive()
	if !running {
		return nil
	}
	_, _ = p.exchange(ctx, poolWorkerRequest{
		ID: p.seq.Add(1),
		Op: "shutdown",
	})
	grace := defaultWorkerStopGrace
	if deadline, ok := ctx.Deadline(); ok {
		if rem := time.Until(deadline); rem > 0 {
			grace = rem
		} else {
			grace = 0
		}
	}
	p.lifeMu.Lock()
	cmd, stdin, waitDone := p.detachWorkerLocked()
	p.lifeMu.Unlock()
	p.stopWorkerGraceful(cmd, stdin, waitDone, grace)
	p.failPending(errors.New("pool worker closed"))
	return nil
}

var _ PooledSessionRunner = (*PoolRunner)(nil)
var _ PrewarmablePoolRunner = (*PoolRunner)(nil)
var _ BusyMinerProvider = (*PoolRunner)(nil)
var _ BusyPooledSessionLookup = (*PoolRunner)(nil)
var _ PooledSlotClaimer = (*PoolRunner)(nil)
