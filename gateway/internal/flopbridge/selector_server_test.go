package flopbridge

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type fakeRunner struct {
	mu      sync.Mutex
	calls   []SessionRequest
	handler func(ctx context.Context, req SessionRequest) (SessionResult, error)
}

func (f *fakeRunner) RunDirectSession(ctx context.Context, req SessionRequest) (SessionResult, error) {
	f.mu.Lock()
	f.calls = append(f.calls, req)
	h := f.handler
	f.mu.Unlock()
	return h(ctx, req)
}

func boolPtr(v bool) *bool { return &v }

func testBridgeConfig(t *testing.T, pickerURL, catalogURL string, excluded, staticMiners []string) Config {
	t.Helper()
	cfg := DefaultConfig()
	cfg.APIKey = "bridge-test-secret"
	cfg.Network = "local"
	cfg.RPCURL = "ws://127.0.0.1:9944"
	cfg.Wallet = WalletConfig{URI: "//Alice"}
	cfg.Runner.AllowLoopbackMiners = true
	cfg.Picker = PickerConfig{
		Enabled:        boolPtr(pickerURL != ""),
		URL:            pickerURL,
		TimeoutSeconds: 4,
	}
	cfg.Catalog = CatalogConfig{
		Enabled:           boolPtr(catalogURL != ""),
		URL:               catalogURL,
		CacheTTLSeconds:   60,
		TimeoutSeconds:    4,
		MinSettled:        3,
		RequireZeroSlash:  boolPtr(true),
		MaxOfferProbeRank: 6,
	}
	cfg.ExcludedMiners = excluded
	cfg.Session.MaxAttempts = 2
	cfg.Session.MaxQueueDepth = 4
	cfg.Session.TimeoutSeconds = 15
	cfg.Session.BadMinerTTLSeconds = 3600
	cfg.ApplyDefaults()
	return cfg
}

func TestSelectorExcludesCrossPrefixAndSelectsCatalogWithOfferProbe(t *testing.T) {
	excl0, _ := syntheticSS58(t, 0, 10)
	excl42, _ := syntheticSS58(t, 42, 10)
	deadAddr, _ := syntheticSS58(t, 42, 20)
	healthyLowAddr, _ := syntheticSS58(t, 42, 30)
	healthyHighAddr, _ := syntheticSS58(t, 42, 40)

	// Picker returns excluded miner (under prefix 42 while excluded_miners has prefix 0)
	// so selector must ignore picker result and fall back to catalog!
	pickerSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"miner":           excl42,
			"endpoint":        "http://127.0.0.1:19999",
			"model":           "qwen/qwen3-14b",
			"min_escrow_flop": 5.0,
			"max_tokens":      2048,
			"free_slots":      2,
		})
	}))
	defer pickerSrv.Close()

	// Dead miner fails /session/offer with 503; healthyLow & healthyHigh succeed.
	deadSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer deadSrv.Close()

	healthyLowSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"offer": map[string]any{
				"model":     "qwen/qwen3-14b",
				"minEscrow": "5000000000000000000",
				"maxTokens": 1500,
			},
			"minerSignature": "0x01",
		})
	}))
	defer healthyLowSrv.Close()

	healthyHighSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"offer": map[string]any{
				"model":     "qwen/qwen3-14b",
				"minEscrow": "6000000000000000000",
				"maxTokens": 4096,
			},
			"minerSignature": "0x02",
		})
	}))
	defer healthyHighSrv.Close()

	var catalogHits atomic.Int32
	catalogSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		catalogHits.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"generatedAt": "2026-12-08T00:00:00Z",
			"miners": []map[string]any{
				{
					"account":    excl42,
					"status":     "ok",
					"active":     true,
					"keyBinding": map[string]any{"status": "bound"},
					"model":      "qwen/qwen3-14b",
					"minEscrow":  "5000000000000000000",
					"uptime":     map[string]any{"ready24h": 1.0},
					"reliability": map[string]any{
						"settled": 500, "timeouts": 0, "slashes": 0,
					},
					"endpoints": []map[string]any{{"origin": healthyHighSrv.URL, "status": "ok"}},
				},
				{
					"account":    deadAddr,
					"status":     "ok",
					"active":     true,
					"keyBinding": map[string]any{"status": "bound"},
					"model":      "qwen/qwen3-14b",
					"minEscrow":  "5000000000000000000",
					"uptime":     map[string]any{"ready24h": 1.0},
					"reliability": map[string]any{
						"settled": 200, "timeouts": 0, "slashes": 0,
					},
					"endpoints": []map[string]any{{"origin": deadSrv.URL, "status": "ok"}},
				},
				{
					"account":    healthyHighAddr,
					"status":     "ok",
					"active":     true,
					"keyBinding": map[string]any{"status": "bound"},
					"model":      "qwen/qwen3-14b",
					"minEscrow":  "5000000000000000000",
					"uptime":     map[string]any{"ready24h": 1.0},
					"reliability": map[string]any{
						"settled": 100, "timeouts": 0, "slashes": 0,
					},
					"endpoints": []map[string]any{{"origin": healthyHighSrv.URL, "status": "ok"}},
				},
				{
					"account":    healthyLowAddr,
					"status":     "ok",
					"active":     true,
					"keyBinding": map[string]any{"status": "bound"},
					"model":      "qwen/qwen3-14b",
					"minEscrow":  "5000000000000000000",
					"uptime":     map[string]any{"ready24h": 0.9},
					"reliability": map[string]any{
						"settled": 20, "timeouts": 2, "slashes": 0,
					},
					"endpoints": []map[string]any{{"origin": healthyLowSrv.URL, "status": "ok"}},
				},
			},
		})
	}))
	defer catalogSrv.Close()

	cfg := testBridgeConfig(t, pickerSrv.URL, catalogSrv.URL, []string{excl0}, nil)
	sel, err := NewSelector(cfg, NewSafeHTTPClient(5*time.Second, true))
	if err != nil {
		t.Fatalf("NewSelector: %v", err)
	}

	cands, err := sel.SelectCandidates(context.Background(), "qwen/qwen3-14b", 2048, nil, 2)
	if err != nil {
		t.Fatalf("SelectCandidates: %v", err)
	}
	if len(cands) != 2 {
		t.Fatalf("expected 2 candidates, got %d (%+v)", len(cands), cands)
	}
	if cands[0].Miner != healthyHighAddr || cands[0].EffectiveEscrowFLOP != 6.0 {
		t.Fatalf("expected highest reliability healthy miner first with offer escrow 6.0, got %+v", cands[0])
	}
	if cands[1].Miner != healthyLowAddr || cands[1].MaxTokens != 1500 {
		t.Fatalf("expected second ranked miner capped at 1500 tokens, got %+v", cands[1])
	}

	// Second selection should use cached catalog (still 1 HTTP hit) and keep deadAddr in cooldown.
	if _, err := sel.SelectCandidates(context.Background(), "qwen/qwen3-14b", 1024, nil, 1); err != nil {
		t.Fatalf("second SelectCandidates: %v", err)
	}
	if catalogHits.Load() != 1 {
		t.Fatalf("expected catalog TTL cache hit=1, got %d", catalogHits.Load())
	}
}

func TestSelectorPickerRetryMinFlopAndStaticFallback(t *testing.T) {
	for _, minField := range []string{"min_flop_now", "min_escrow_flop"} {
		t.Run(minField, func(t *testing.T) {
			staticAddr, _ := syntheticSS58(t, 42, 88)
			pickerAddr, _ := syntheticSS58(t, 42, 89)

			offerSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"offer":          map[string]any{"model": "qwen/qwen3-32b-fp8", "minEscrow": "7000000000000000000"},
					"minerSignature": "0x03",
				})
			}))
			defer offerSrv.Close()

			pickerSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Query().Get("flop") == "5" {
					_ = json.NewEncoder(w).Encode(map[string]any{
						"error":  "escrow_too_low",
						minField: 7.0,
					})
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"miner":           pickerAddr,
					"endpoint":        offerSrv.URL,
					"model":           "qwen/qwen3-32b-fp8",
					"min_escrow_flop": 7.0,
					"max_tokens":      2048,
					"free_slots":      1,
				})
			}))
			defer pickerSrv.Close()

			cfg := testBridgeConfig(t, pickerSrv.URL, "", nil, nil)
			cfg.Catalog.Enabled = boolPtr(false)
			cfg.StaticMiners = []StaticMinerConfig{{
				Miner:    staticAddr,
				Endpoint: offerSrv.URL,
				Models:   []string{"qwen/qwen3-32b-fp8"},
			}}
			cfg.ApplyDefaults()

			sel, err := NewSelector(cfg, NewSafeHTTPClient(5*time.Second, true))
			if err != nil {
				t.Fatalf("NewSelector: %v", err)
			}
			cands, err := sel.SelectCandidates(context.Background(), "qwen/qwen3-32b-fp8", 512, nil, 2)
			if err != nil {
				t.Fatalf("SelectCandidates: %v", err)
			}
			if len(cands) != 2 || cands[0].Source != "picker" || cands[0].EffectiveEscrowFLOP != 7.0 || cands[1].Source != "static" {
				t.Fatalf("unexpected candidates: %+v", cands)
			}
		})
	}
}

func TestServerOpenAIChatStreamingFailoverAndSecurity(t *testing.T) {
	miner1, _ := syntheticSS58(t, 42, 101)
	miner2, _ := syntheticSS58(t, 42, 102)

	minerSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"offer":          map[string]any{"model": "qwen/qwen3-14b", "minEscrow": "5000000000000000000"},
			"minerSignature": "0x01",
		})
	}))
	defer minerSrv.Close()

	catalogSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"miners": []map[string]any{
				{
					"account":     miner1,
					"status":      "ok",
					"active":      true,
					"keyBinding":  map[string]any{"status": "bound"},
					"model":       "qwen/qwen3-14b",
					"minEscrow":   "5000000000000000000",
					"uptime":      map[string]any{"ready24h": 1.0},
					"reliability": map[string]any{"settled": 100, "slashes": 0},
					"endpoints":   []map[string]any{{"origin": minerSrv.URL, "status": "ok"}},
				},
				{
					"account":     miner2,
					"status":      "ok",
					"active":      true,
					"keyBinding":  map[string]any{"status": "bound"},
					"model":       "qwen/qwen3-14b",
					"minEscrow":   "5000000000000000000",
					"uptime":      map[string]any{"ready24h": 0.99},
					"reliability": map[string]any{"settled": 80, "slashes": 0},
					"endpoints":   []map[string]any{{"origin": minerSrv.URL, "status": "ok"}},
				},
			},
		})
	}))
	defer catalogSrv.Close()

	cfg := testBridgeConfig(t, "", catalogSrv.URL, nil, nil)
	cfg.Picker.Enabled = boolPtr(false)
	cfg.ApplyDefaults()

	var attempt atomic.Int32
	runner := &fakeRunner{
		handler: func(ctx context.Context, req SessionRequest) (SessionResult, error) {
			n := attempt.Add(1)
			// Verify gateway-only fields were stripped and developer role mapped to system.
			if len(req.Chat.Messages) < 1 || req.Chat.Messages[0]["role"] != "system" {
				t.Errorf("expected developer role mapped to system, got %+v", req.Chat.Messages)
			}
			if n == 1 {
				return SessionResult{}, &SessionError{
					Code:                 "miner_rejected",
					Message:              "session open rejected",
					HTTPStatus:           http.StatusBadGateway,
					FailoverMiner:        true,
					ChannelID:            "0xabababababababababababababababababababababababababababababababab",
					RefundableAfterBlock: 1136046,
				}
			}
			return SessionResult{
				Reply:            "Hello from FLOP",
				FinishReason:     "stop",
				PromptTokens:     14,
				CompletionTokens: 5,
			}, nil
		},
	}

	srv, err := NewServer(cfg, runner, NewSafeHTTPClient(5*time.Second, true), nil)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	// 1. Auth check: missing/invalid Bearer -> 401.
	unauthReq := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	unauthRec := httptest.NewRecorder()
	srv.ServeHTTP(unauthRec, unauthReq)
	if unauthRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without token, got %d", unauthRec.Code)
	}

	// 2. Non-streaming completion with miner1 -> miner2 failover and gateway metadata.
	body := `{
		"model": "Qwen/Qwen3-14B",
		"messages": [{"role":"developer","content":"Be concise."},{"role":"user","content":"Hi"}],
		"max_completion_tokens": 128,
		"store": false,
		"prompt_cache_key": "gateway-cache-key",
		"stream_options": {"include_usage": true}
	}`
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer bridge-test-secret")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 after failover, got %d: %s", rec.Code, rec.Body.String())
	}
	var parsedResp chatCompletionResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &parsedResp); err != nil {
		t.Fatalf("unmarshal completion JSON: %v", err)
	}
	if parsedResp.Model != "Qwen/Qwen3-14B" || len(parsedResp.Choices) != 1 || parsedResp.Choices[0].Message.Content == nil || *parsedResp.Choices[0].Message.Content != "Hello from FLOP" {
		t.Fatalf("unexpected completion response: %+v", parsedResp)
	}
	if parsedResp.Usage.PromptTokens != 14 || parsedResp.Usage.CompletionTokens != 5 || parsedResp.Usage.TotalTokens != 19 {
		t.Fatalf("unexpected usage: %+v", parsedResp.Usage)
	}
	if attempt.Load() != 2 {
		t.Fatalf("expected 2 attempts (failover miner1 -> miner2), got %d", attempt.Load())
	}

	// 3. Streaming SSE response.
	streamReq := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{
		"model": "Qwen/Qwen3-14B",
		"messages": [{"role":"developer","content":"Be brief"},{"role":"user","content":"Stream"}],
		"stream": true
	}`))
	streamReq.Header.Set("Content-Type", "application/json")
	streamReq.Header.Set("Authorization", "Bearer bridge-test-secret")
	streamRec := httptest.NewRecorder()
	srv.ServeHTTP(streamRec, streamReq)
	if streamRec.Code != http.StatusOK {
		t.Fatalf("expected 200 SSE, got %d: %s", streamRec.Code, streamRec.Body.String())
	}
	if !strings.Contains(streamRec.Header().Get("Content-Type"), "text/event-stream") {
		t.Fatalf("expected text/event-stream Content-Type, got %q", streamRec.Header().Get("Content-Type"))
	}
	scanner := bufio.NewScanner(strings.NewReader(streamRec.Body.String()))
	var sawDone, sawUsage bool
	for scanner.Scan() {
		line := scanner.Text()
		if line == "data: [DONE]" {
			sawDone = true
		}
		if strings.Contains(line, `"prompt_tokens":14`) {
			sawUsage = true
		}
	}
	if !sawDone || !sawUsage {
		t.Fatalf("incomplete SSE output (done=%v usage=%v): %s", sawDone, sawUsage, streamRec.Body.String())
	}

	// 4. Safety stop (fee_too_high with leaked URL in message -> scrubbed to safe fallback).
	runner.mu.Lock()
	runner.handler = func(ctx context.Context, req SessionRequest) (SessionResult, error) {
		return SessionResult{}, &SessionError{
			Code:          "fee_too_high",
			Message:       "https://internal-secret.invalid failed with mnemonic xyz",
			HTTPStatus:    http.StatusServiceUnavailable,
			FailoverMiner: false,
		}
	}
	runner.mu.Unlock()

	failReq := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{
		"model": "Qwen/Qwen3-14B",
		"messages": [{"role":"user","content":"Hi"}]
	}`))
	failReq.Header.Set("Content-Type", "application/json")
	failReq.Header.Set("Authorization", "Bearer bridge-test-secret")
	failRec := httptest.NewRecorder()
	srv.ServeHTTP(failRec, failReq)
	if failRec.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 on fee_too_high, got %d", failRec.Code)
	}
	if strings.Contains(failRec.Body.String(), "internal-secret") || strings.Contains(failRec.Body.String(), "mnemonic") {
		t.Fatalf("error response leaked internal string: %s", failRec.Body.String())
	}

	// 5. Post-turn settlement failure must not fail over to a second miner.
	attempt.Store(0)
	runner.mu.Lock()
	runner.handler = func(ctx context.Context, req SessionRequest) (SessionResult, error) {
		attempt.Add(1)
		return SessionResult{}, mapRunnerError(runnerOutputEnvelope{
			OK:                   false,
			Code:                 "settlement_failed",
			Message:              "FLOP post-turn settlement did not finalize; inspect channel before retrying",
			FailoverMiner:        false,
			ChannelID:            "0xefefefefefefefefefefefefefefefefefefefefefefefefefefefefefefefef",
			RefundableAfterBlock: 1149383,
		})
	}
	runner.mu.Unlock()

	settleFailReq := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{
		"model": "Qwen/Qwen3-14B",
		"messages": [{"role":"user","content":"Hi"}]
	}`))
	settleFailReq.Header.Set("Content-Type", "application/json")
	settleFailReq.Header.Set("Authorization", "Bearer bridge-test-secret")
	settleFailRec := httptest.NewRecorder()
	srv.ServeHTTP(settleFailRec, settleFailReq)
	if settleFailRec.Code != http.StatusBadGateway {
		t.Fatalf("expected 502 on settlement_failed, got %d: %s", settleFailRec.Code, settleFailRec.Body.String())
	}
	if attempt.Load() != 1 {
		t.Fatalf("expected 1 attempt on post-turn settlement_failed (no failover), got %d", attempt.Load())
	}
	if !strings.Contains(settleFailRec.Body.String(), `"code":"settlement_failed"`) {
		t.Fatalf("expected settlement_failed error code, got %s", settleFailRec.Body.String())
	}
}

func TestWalletQueueSerializationSaturationAndNodeRunner(t *testing.T) {
	q := NewWalletQueue(2)
	rel1, err := q.Acquire(context.Background())
	if err != nil {
		t.Fatalf("first Acquire: %v", err)
	}

	acquired2 := make(chan func(), 1)
	go func() {
		rel2, err := q.Acquire(context.Background())
		if err == nil {
			acquired2 <- rel2
		}
	}()
	// Wait until queued caller increments depth to 2.
	deadline := time.Now().Add(2 * time.Second)
	for q.Depth() < 2 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if _, err := q.Acquire(context.Background()); err != ErrQueueFull {
		t.Fatalf("expected ErrQueueFull when depth at cap, got %v", err)
	}
	rel1()
	rel2 := <-acquired2
	rel2()
	if q.Depth() != 0 {
		t.Fatalf("expected queue depth 0 after release, got %d", q.Depth())
	}

	nodePath, lookErr := exec.LookPath("node")
	tmpDir := t.TempDir()
	cfg := DefaultConfig()
	cfg.APIKey = "secret"
	cfg.Wallet = WalletConfig{URI: "//Alice"}

	if lookErr == nil {
		mockScript := filepath.Join(tmpDir, "mock_runner.mjs")
		err = os.WriteFile(mockScript, []byte(`
let raw = "";
for await (const c of process.stdin) raw += c;
const input = JSON.parse(raw);
if (process.argv.some(a => a.includes("Alice"))) {
  process.stderr.write("leaked uri in argv");
  process.exit(2);
}
process.stdout.write(JSON.stringify({
  ok: true,
  reply: "mock-node:" + input.model,
  finish_reason: "stop",
  prompt_tokens: 7,
  completion_tokens: 3
}) + "\n");
`), 0600)
		if err != nil {
			t.Fatal(err)
		}
		cfg.Runner.NodeBinary = nodePath
		cfg.Runner.ScriptPath = mockScript
	} else {
		// Fallback POSIX shell runner so subprocess stdin/stdout tests run in minimal Go containers too.
		shScript := filepath.Join(tmpDir, "mock_runner.sh")
		err = os.WriteFile(shScript, []byte(`#!/bin/sh
cat >/dev/null
printf '{"ok":true,"reply":"mock-node:qwen/qwen3-8b","finish_reason":"stop","prompt_tokens":7,"completion_tokens":3}\n'
`), 0600)
		if err != nil {
			t.Fatal(err)
		}
		cfg.Runner.NodeBinary = "/bin/sh"
		cfg.Runner.ScriptPath = shScript
	}

	nr, err := NewNodeRunner(cfg)
	if err != nil {
		t.Fatalf("NewNodeRunner: %v", err)
	}
	res, err := nr.RunDirectSession(context.Background(), SessionRequest{
		Candidate: Candidate{
			Miner:               "5GrwvaEF5zXb26Fz9rcQpDWS57CtERHpNehXCPcNoHGKutQY",
			Endpoint:            "https://miner.example.invalid",
			Model:               "qwen/qwen3-8b",
			EffectiveEscrowFLOP: 5,
			MaxTokens:           256,
		},
		Chat: ChatTurnPayload{
			Model:    "qwen/qwen3-8b",
			Messages: []map[string]any{{"role": "user", "content": "hi"}},
		},
	})
	if err != nil {
		t.Fatalf("NodeRunner RunDirectSession: %v", err)
	}
	if res.Reply != "mock-node:qwen/qwen3-8b" || res.PromptTokens != 7 || res.CompletionTokens != 3 {
		t.Fatalf("unexpected NodeRunner result: %+v", res)
	}
}

func TestSafeHTTPClientBlocksLoopbackWhenDisabled(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	strictClient := NewSafeHTTPClient(2*time.Second, false)
	if _, err := strictClient.Get(srv.URL); err == nil {
		t.Fatalf("expected SafeHTTPClient with allowLoopback=false to block %s", srv.URL)
	}

	loopbackClient := NewSafeHTTPClient(2*time.Second, true)
	resp, err := loopbackClient.Get(srv.URL)
	if err != nil {
		t.Fatalf("expected allowLoopback=true to reach %s: %v", srv.URL, err)
	}
	_ = resp.Body.Close()
}
