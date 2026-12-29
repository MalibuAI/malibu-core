package flopbridge

import (
	"bufio"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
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
	cfg.FlopMesh = FlopMeshConfig{
		Enabled:           boolPtr(false),
		CacheTTLSeconds:   60,
		NetworkMapTTLSecs: 600,
		TimeoutSeconds:    4,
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
	if !strings.Contains(string(cands[0].SignedOffer), `"minerSignature":"0x02"`) {
		t.Fatalf("expected raw SignedOffer preserved on probed candidate, got %q", string(cands[0].SignedOffer))
	}
	if !strings.Contains(string(cands[1].SignedOffer), `"minerSignature":"0x01"`) {
		t.Fatalf("expected raw SignedOffer preserved on second probed candidate, got %q", string(cands[1].SignedOffer))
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

func TestFlopBridgeConfigOptionalAndEnvResolution(t *testing.T) {
	t.Setenv("TEST_FLOP_PROOF_SECRET", "proof-secret-xyz")
	t.Setenv("TEST_FLOP_WEIGHTS_TOKEN", "weights-tok-123")

	tmpDir := t.TempDir()
	cfgPath := filepath.Join(tmpDir, "bridge.yaml")
	yamlBody := `
api_key: "bridge-key"
network: testnet
rpc_url: "wss://testnet.flop.network"
bridge_proof_secret_env: TEST_FLOP_PROOF_SECRET
routing_weights_url: "http://127.0.0.1:8443/internal/flop/routing-weights"
routing_weights_token_env: TEST_FLOP_WEIGHTS_TOKEN
wallet:
  uri: "//Alice"
static_miners:
  - miner: "5GrwvaEF5zXb26Fz9rcQpDWS57CtERHpNehXCPcNoHGKutQY"
    endpoint: "https://miner.example.invalid"
`
	if err := os.WriteFile(cfgPath, []byte(yamlBody), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(cfgPath)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if cfg.BridgeProofSecret != "proof-secret-xyz" {
		t.Fatalf("BridgeProofSecret=%q want proof-secret-xyz", cfg.BridgeProofSecret)
	}
	if cfg.RoutingWeightsToken != "weights-tok-123" {
		t.Fatalf("RoutingWeightsToken=%q want weights-tok-123", cfg.RoutingWeightsToken)
	}

	// Missing env var must fail closed.
	badCfg := cfg
	badCfg.BridgeProofSecret = ""
	badCfg.BridgeProofSecretEnv = "UNSET_FLOP_PROOF_ENV_VAR"
	if err := badCfg.ResolveEnv(); err == nil {
		t.Fatal("expected ResolveEnv to fail when bridge_proof_secret_env is unset")
	}

	// Non-loopback http:// routing_weights_url must fail validation.
	badURL := cfg
	badURL.RoutingWeightsURL = "http://10.0.0.5:8443/internal/flop/routing-weights"
	if err := badURL.Validate(); err == nil {
		t.Fatal("expected private non-loopback routing_weights_url to fail Validate")
	}
}

func TestFlopBridgeRoutingWeightsPriorityExclusionAndFailOpen(t *testing.T) {
	unclaimedAddr, unclaimedPub := syntheticSS58(t, 42, 61)
	claimedAddr, claimedPub := syntheticSS58(t, 42, 62)
	washAddr, washPub := syntheticSS58(t, 42, 63)

	offerSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"offer":          map[string]any{"model": "qwen/qwen3-14b", "minEscrow": "5000000000000000000"},
			"minerSignature": "0x01",
		})
	}))
	defer offerSrv.Close()

	// Picker suggests the unclaimed 1.0x miner.
	pickerSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"miner":           unclaimedAddr,
			"endpoint":        offerSrv.URL,
			"model":           "qwen/qwen3-14b",
			"min_escrow_flop": 5.0,
			"max_tokens":      2048,
			"free_slots":      2,
		})
	}))
	defer pickerSrv.Close()

	catalogSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"miners": []map[string]any{
				{
					"account":     washAddr,
					"status":      "ok",
					"active":      true,
					"keyBinding":  map[string]any{"status": "bound"},
					"model":       "qwen/qwen3-14b",
					"minEscrow":   "5000000000000000000",
					"uptime":      map[string]any{"ready24h": 1.0},
					"reliability": map[string]any{"settled": 500, "slashes": 0},
					"endpoints":   []map[string]any{{"origin": offerSrv.URL, "status": "ok"}},
				},
				{
					"account":     unclaimedAddr,
					"status":      "ok",
					"active":      true,
					"keyBinding":  map[string]any{"status": "bound"},
					"model":       "qwen/qwen3-14b",
					"minEscrow":   "5000000000000000000",
					"uptime":      map[string]any{"ready24h": 0.99},
					"reliability": map[string]any{"settled": 200, "slashes": 0},
					"endpoints":   []map[string]any{{"origin": offerSrv.URL, "status": "ok"}},
				},
				{
					"account":     claimedAddr,
					"status":      "ok",
					"active":      true,
					"keyBinding":  map[string]any{"status": "bound"},
					"model":       "qwen/qwen3-14b",
					"minEscrow":   "5000000000000000000",
					"uptime":      map[string]any{"ready24h": 0.90},
					"reliability": map[string]any{"settled": 30, "slashes": 0},
					"endpoints":   []map[string]any{{"origin": offerSrv.URL, "status": "ok"}},
				},
			},
		})
	}))
	defer catalogSrv.Close()

	var weightsHits atomic.Int32
	var weightsAuth string
	var failWeights atomic.Bool
	weightsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		weightsHits.Add(1)
		weightsAuth = r.Header.Get("Authorization")
		if failWeights.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"weights": []map[string]any{
				{"ss58_address": washAddr, "pubkey_hex": hex.EncodeToString(washPub[:]), "weight": 0.0, "excluded": true, "reason": "wash_flagged"},
				{"ss58_address": unclaimedAddr, "pubkey_hex": hex.EncodeToString(unclaimedPub[:]), "weight": 1.0, "excluded": false},
				{"ss58_address": claimedAddr, "pubkey_hex": hex.EncodeToString(claimedPub[:]), "weight": 2.0, "excluded": false, "claimed": true},
			},
		})
	}))
	defer weightsSrv.Close()

	cfg := testBridgeConfig(t, pickerSrv.URL, catalogSrv.URL, nil, nil)
	cfg.RoutingWeightsURL = weightsSrv.URL
	cfg.RoutingWeightsToken = "weights-bearer-secret"
	sel, err := NewSelector(cfg, NewSafeHTTPClient(5*time.Second, true))
	if err != nil {
		t.Fatalf("NewSelector: %v", err)
	}

	cands, err := sel.SelectCandidates(context.Background(), "qwen/qwen3-14b", 1024, nil, 2)
	if err != nil {
		t.Fatalf("SelectCandidates: %v", err)
	}
	if weightsAuth != "Bearer weights-bearer-secret" {
		t.Fatalf("expected Authorization header on routing-weights fetch, got %q", weightsAuth)
	}
	if len(cands) != 2 {
		t.Fatalf("expected 2 non-excluded candidates (washAddr excluded), got %d", len(cands))
	}
	for _, c := range cands {
		if c.Miner == washAddr {
			t.Fatalf("wash-flagged miner %s must be excluded", washAddr)
		}
	}
	// Claimed clean 2.0x miner must rank first ahead of 1.0x picker/unclaimed miner.
	if cands[0].Miner != claimedAddr {
		t.Fatalf("expected 2.0x claimed miner %s first, got %s", claimedAddr, cands[0].Miner)
	}

	// Second call within 60s uses cached weights (still 1 HTTP hit).
	if _, err := sel.SelectCandidates(context.Background(), "qwen/qwen3-14b", 1024, nil, 1); err != nil {
		t.Fatalf("second SelectCandidates: %v", err)
	}
	if weightsHits.Load() != 1 {
		t.Fatalf("expected routing weights cache hit=1, got %d", weightsHits.Load())
	}

	// Fail-open when routing-weights server is unreachable/failing: inference still selects miners!
	failWeights.Store(true)
	cfgFail := testBridgeConfig(t, "", catalogSrv.URL, nil, nil)
	cfgFail.Picker.Enabled = boolPtr(false)
	cfgFail.RoutingWeightsURL = weightsSrv.URL
	selFail, err := NewSelector(cfgFail, NewSafeHTTPClient(5*time.Second, true))
	if err != nil {
		t.Fatalf("NewSelector fail-open: %v", err)
	}
	candsFail, err := selFail.SelectCandidates(context.Background(), "qwen/qwen3-14b", 512, nil, 1)
	if err != nil || len(candsFail) == 0 {
		t.Fatalf("expected fail-open selection when routing-weights fails, got len=%d err=%v", len(candsFail), err)
	}
}

func TestFlopBridgeRejectsMinerPinningAndSignsProof(t *testing.T) {
	minerAddr, minerPub := syntheticSS58(t, 42, 77)
	offerSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"offer":          map[string]any{"model": "qwen/qwen3-14b", "minEscrow": "5000000000000000000"},
			"minerSignature": "0x01",
		})
	}))
	defer offerSrv.Close()

	catalogSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"miners": []map[string]any{
				{
					"account":     minerAddr,
					"status":      "ok",
					"active":      true,
					"keyBinding":  map[string]any{"status": "bound"},
					"model":       "qwen/qwen3-14b",
					"minEscrow":   "5000000000000000000",
					"uptime":      map[string]any{"ready24h": 1.0},
					"reliability": map[string]any{"settled": 100, "slashes": 0},
					"endpoints":   []map[string]any{{"origin": offerSrv.URL, "status": "ok"}},
				},
			},
		})
	}))
	defer catalogSrv.Close()

	cfg := testBridgeConfig(t, "", catalogSrv.URL, nil, nil)
	cfg.Picker.Enabled = boolPtr(false)
	cfg.BridgeProofSecret = "super-secret-bridge-proof-key"

	runner := &fakeRunner{
		handler: func(ctx context.Context, req SessionRequest) (SessionResult, error) {
			return SessionResult{
				Reply:            "Proofed response",
				FinishReason:     "stop",
				PromptTokens:     120,
				CompletionTokens: 45,
				ChannelID:        "0x1111111111111111111111111111111111111111111111111111111111111111",
				SettleTx:         "0x2222222222222222222222222222222222222222222222222222222222222222",
				FlopGN:           1234.5,
			}, nil
		},
	}

	srv, err := NewServer(cfg, runner, NewSafeHTTPClient(5*time.Second, true), nil)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	// 1. Reject buyer-supplied pinning headers and body miner_ss58 with 400 miner_pinning_forbidden.
	pinCases := []struct {
		name   string
		header string
		body   string
	}{
		{name: "X-Malibu-Flop-Miner", header: "X-Malibu-Flop-Miner", body: `{"model":"Qwen/Qwen3-14B","messages":[{"role":"user","content":"hi"}]}`},
		{name: "X-Flop-Miner", header: "X-Flop-Miner", body: `{"model":"Qwen/Qwen3-14B","messages":[{"role":"user","content":"hi"}]}`},
		{name: "body miner_ss58", body: `{"model":"Qwen/Qwen3-14B","miner_ss58":"` + minerAddr + `","messages":[{"role":"user","content":"hi"}]}`},
	}
	for _, tc := range pinCases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(tc.body))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", "Bearer bridge-test-secret")
			if tc.header != "" {
				req.Header.Set(tc.header, minerAddr)
			}
			rec := httptest.NewRecorder()
			srv.ServeHTTP(rec, req)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("expected 400 on pinning %s, got %d body=%s", tc.name, rec.Code, rec.Body.String())
			}
			var errEnv openAIErrorEnvelope
			_ = json.Unmarshal(rec.Body.Bytes(), &errEnv)
			if errEnv.Error.Code != "miner_pinning_forbidden" || errEnv.Error.Type != "invalid_request_error" {
				t.Fatalf("unexpected error envelope: %+v", errEnv)
			}
		})
	}

	verifyProofHeader := func(t *testing.T, proofHeader string) {
		t.Helper()
		parts := strings.Split(proofHeader, ".")
		if len(parts) != 2 {
			t.Fatalf("expected <b64>.<hex> proof, got %q", proofHeader)
		}
		mac := hmac.New(sha256.New, []byte(cfg.BridgeProofSecret))
		_, _ = mac.Write([]byte(parts[0]))
		wantSig := hex.EncodeToString(mac.Sum(nil))
		if parts[1] != wantSig {
			t.Fatalf("HMAC mismatch: got=%s want=%s", parts[1], wantSig)
		}
		rawPayload, err := base64.RawURLEncoding.DecodeString(parts[0])
		if err != nil {
			t.Fatalf("base64url decode: %v", err)
		}
		var payload BridgeProofPayload
		if err := json.Unmarshal(rawPayload, &payload); err != nil {
			t.Fatalf("json unmarshal: %v", err)
		}
		if payload.PubkeyHex != hex.EncodeToString(minerPub[:]) || payload.MinerSS58 != minerAddr {
			t.Fatalf("unexpected miner identity in proof: %+v", payload)
		}
		if payload.ChannelID != "0x1111111111111111111111111111111111111111111111111111111111111111" ||
			payload.SettleTx != "0x2222222222222222222222222222222222222222222222222222222222222222" ||
			payload.FlopGN != 1234.5 ||
			payload.PromptTokens != 120 ||
			payload.CompletionTokens != 45 ||
			payload.TS <= 0 {
			t.Fatalf("unexpected proof payload: %+v", payload)
		}
	}

	// 2. Non-streaming response attaches X-Malibu-Flop-Proof.
	reqNonStream := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{
		"model": "Qwen/Qwen3-14B",
		"messages": [{"role":"user","content":"hello"}]
	}`))
	reqNonStream.Header.Set("Content-Type", "application/json")
	reqNonStream.Header.Set("Authorization", "Bearer bridge-test-secret")
	recNonStream := httptest.NewRecorder()
	srv.ServeHTTP(recNonStream, reqNonStream)
	if recNonStream.Code != http.StatusOK {
		t.Fatalf("non-stream status=%d body=%s", recNonStream.Code, recNonStream.Body.String())
	}
	verifyProofHeader(t, recNonStream.Header().Get(BridgeProofHeader))

	// 3. Streaming SSE response also attaches X-Malibu-Flop-Proof.
	reqStream := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{
		"model": "Qwen/Qwen3-14B",
		"messages": [{"role":"user","content":"hello"}],
		"stream": true
	}`))
	reqStream.Header.Set("Content-Type", "application/json")
	reqStream.Header.Set("Authorization", "Bearer bridge-test-secret")
	recStream := httptest.NewRecorder()
	srv.ServeHTTP(recStream, reqStream)
	if recStream.Code != http.StatusOK {
		t.Fatalf("stream status=%d body=%s", recStream.Code, recStream.Body.String())
	}
	verifyProofHeader(t, recStream.Header().Get(BridgeProofHeader))
}

func TestSelectorFirstsetPickHappyPathAndPlanckParams(t *testing.T) {
	pickAddr, _ := syntheticSS58(t, 42, 111)
	fallbackAddr, _ := syntheticSS58(t, 42, 112)

	var offerHits atomic.Int32
	offerSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/session/offer" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		offerHits.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"offer": map[string]any{
				"model":     "qwen/qwen3-14b",
				"minEscrow": "790000000000000000",
				"maxTokens": 2048,
			},
			"minerSignature": "0x01",
		})
	}))
	defer offerSrv.Close()

	var gotModel, gotMaxEscrow, gotN string
	firstsetPickSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotModel = r.URL.Query().Get("model")
		gotMaxEscrow = r.URL.Query().Get("max_escrow")
		gotN = r.URL.Query().Get("n")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"model":      "qwen/qwen3-14b",
			"maxEscrow":  "10000000000000000000",
			"candidates": 122,
			"pick": map[string]any{
				"account": pickAddr,
				"origin":  offerSrv.URL,
				"price": map[string]any{
					"minEscrow":   "790000000000000000",
					"maxDuration": "1200",
					"maxTurns":    1024,
					"seenAt":      "2026-12-08T00:00:00Z",
				},
				"capGflopsPerSec": 71798,
				"ready24h":        0.915,
				"latencyMs":       682,
				"lastReady":       "2026-12-08T00:00:00Z",
			},
			"fallbacks": []map[string]any{
				{
					"account": fallbackAddr,
					"origin":  offerSrv.URL,
					"price":   map[string]any{"minEscrow": "1000000000000000000"},
				},
			},
		})
	}))
	defer firstsetPickSrv.Close()

	var snapshotHits atomic.Int32
	snapshotSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		snapshotHits.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{"miners": []any{}})
	}))
	defer snapshotSrv.Close()

	cfg := testBridgeConfig(t, "", snapshotSrv.URL, nil, nil)
	cfg.Picker.Enabled = boolPtr(false)
	cfg.Catalog.PickURL = firstsetPickSrv.URL
	cfg.Session.EscrowFLOP = 5.0
	cfg.Session.MaxEscrowFLOP = 10.0

	sel, err := NewSelector(cfg, NewSafeHTTPClient(5*time.Second, true))
	if err != nil {
		t.Fatalf("NewSelector: %v", err)
	}
	cands, err := sel.SelectCandidates(context.Background(), "qwen/qwen3-14b", 1024, nil, 1)
	if err != nil {
		t.Fatalf("SelectCandidates: %v", err)
	}
	if gotModel != "qwen/qwen3-14b" {
		t.Fatalf("model query=%q want qwen/qwen3-14b", gotModel)
	}
	if gotMaxEscrow != "10000000000000000000" {
		t.Fatalf("max_escrow query=%q want 10000000000000000000 (planck)", gotMaxEscrow)
	}
	if gotN != "6" {
		t.Fatalf("n query=%q want 6 (MaxOfferProbeRank)", gotN)
	}
	if len(cands) != 1 || cands[0].Miner != pickAddr || cands[0].Source != "firstset-pick" {
		t.Fatalf("unexpected candidates: %+v", cands)
	}
	if offerHits.Load() != 1 {
		t.Fatalf("expected 1 /session/offer probe, got %d", offerHits.Load())
	}
	if snapshotHits.Load() != 0 {
		t.Fatalf("expected snapshot.json NOT to be fetched when /v1/pick satisfies limit, got %d hits", snapshotHits.Load())
	}
}

func TestSelectorFirstsetPickInternalFallbackAndMarkBad(t *testing.T) {
	deadPickAddr, deadPickPub := syntheticSS58(t, 42, 121)
	fallbackAddr, _ := syntheticSS58(t, 42, 122)

	deadSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer deadSrv.Close()

	healthySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"offer": map[string]any{
				"model":     "qwen/qwen3-14b",
				"minEscrow": "6000000000000000000",
				"maxTokens": 2048,
			},
			"minerSignature": "0x02",
		})
	}))
	defer healthySrv.Close()

	firstsetPickSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"model":      "qwen/qwen3-14b",
			"maxEscrow":  "10000000000000000000",
			"candidates": 2,
			"pick": map[string]any{
				"account": deadPickAddr,
				"origin":  deadSrv.URL,
				"price":   map[string]any{"minEscrow": "5000000000000000000"},
			},
			"fallbacks": []map[string]any{
				{
					"account": fallbackAddr,
					"origin":  healthySrv.URL,
					"price":   map[string]any{"minEscrow": "6000000000000000000"},
				},
			},
		})
	}))
	defer firstsetPickSrv.Close()

	var snapshotHits atomic.Int32
	snapshotSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		snapshotHits.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{"miners": []any{}})
	}))
	defer snapshotSrv.Close()

	cfg := testBridgeConfig(t, "", snapshotSrv.URL, nil, nil)
	cfg.Picker.Enabled = boolPtr(false)
	cfg.Catalog.PickURL = firstsetPickSrv.URL

	sel, err := NewSelector(cfg, NewSafeHTTPClient(5*time.Second, true))
	if err != nil {
		t.Fatalf("NewSelector: %v", err)
	}
	cands, err := sel.SelectCandidates(context.Background(), "qwen/qwen3-14b", 1024, nil, 1)
	if err != nil {
		t.Fatalf("SelectCandidates: %v", err)
	}
	if len(cands) != 1 || cands[0].Miner != fallbackAddr || cands[0].Source != "firstset-pick" || cands[0].EffectiveEscrowFLOP != 6.0 {
		t.Fatalf("expected fallback[0] selected with escrow 6.0, got %+v", cands)
	}
	if !sel.isBad(deadPickPub) {
		t.Fatalf("expected failed pick miner to be marked bad in cooldown")
	}
	if snapshotHits.Load() != 0 {
		t.Fatalf("expected snapshot.json NOT to be fetched when /v1/pick fallback satisfied limit, got %d hits", snapshotHits.Load())
	}
}

func TestSelectorFirstsetPickFallsBackToSnapshotOn404And500(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{
		{name: "404_empty_pick", status: http.StatusNotFound, body: `{"pick":null,"fallbacks":[],"candidates":0}`},
		{name: "500_server_error", status: http.StatusInternalServerError, body: `{"error":"internal"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			snapAddr, _ := syntheticSS58(t, 42, 131)

			offerSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"offer":          map[string]any{"model": "qwen/qwen3-14b", "minEscrow": "5000000000000000000"},
					"minerSignature": "0x01",
				})
			}))
			defer offerSrv.Close()

			firstsetPickSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer firstsetPickSrv.Close()

			var snapshotHits atomic.Int32
			snapshotSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				snapshotHits.Add(1)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"miners": []map[string]any{
						{
							"account":     snapAddr,
							"status":      "ok",
							"active":      true,
							"keyBinding":  map[string]any{"status": "bound"},
							"model":       "qwen/qwen3-14b",
							"minEscrow":   "5000000000000000000",
							"uptime":      map[string]any{"ready24h": 1.0},
							"reliability": map[string]any{"settled": 50, "slashes": 0},
							"endpoints":   []map[string]any{{"origin": offerSrv.URL, "status": "ok"}},
						},
					},
				})
			}))
			defer snapshotSrv.Close()

			cfg := testBridgeConfig(t, "", snapshotSrv.URL, nil, nil)
			cfg.Picker.Enabled = boolPtr(false)
			cfg.Catalog.PickURL = firstsetPickSrv.URL

			sel, err := NewSelector(cfg, NewSafeHTTPClient(5*time.Second, true))
			if err != nil {
				t.Fatalf("NewSelector: %v", err)
			}
			cands, err := sel.SelectCandidates(context.Background(), "qwen/qwen3-14b", 1024, nil, 1)
			if err != nil {
				t.Fatalf("SelectCandidates: %v", err)
			}
			if len(cands) != 1 || cands[0].Miner != snapAddr || cands[0].Source != "catalog" {
				t.Fatalf("expected snapshot fallback candidate, got %+v", cands)
			}
			if snapshotHits.Load() != 1 {
				t.Fatalf("expected 1 snapshot.json fallback hit, got %d", snapshotHits.Load())
			}
		})
	}
}

func TestSelectorFirstsetPickChecksSnapshotForBoostedRoutingWeights(t *testing.T) {
	pickAddr, pickPub := syntheticSS58(t, 42, 141)
	boostedAddr, boostedPub := syntheticSS58(t, 42, 142)

	offerSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"offer":          map[string]any{"model": "qwen/qwen3-14b", "minEscrow": "5000000000000000000"},
			"minerSignature": "0x01",
		})
	}))
	defer offerSrv.Close()

	firstsetPickSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"model":      "qwen/qwen3-14b",
			"maxEscrow":  "10000000000000000000",
			"candidates": 10,
			"pick": map[string]any{
				"account": pickAddr,
				"origin":  offerSrv.URL,
				"price":   map[string]any{"minEscrow": "5000000000000000000"},
			},
			"fallbacks": []any{},
		})
	}))
	defer firstsetPickSrv.Close()

	var snapshotHits atomic.Int32
	snapshotSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		snapshotHits.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"miners": []map[string]any{
				{
					"account":     boostedAddr,
					"status":      "ok",
					"active":      true,
					"keyBinding":  map[string]any{"status": "bound"},
					"model":       "qwen/qwen3-14b",
					"minEscrow":   "5000000000000000000",
					"uptime":      map[string]any{"ready24h": 0.95},
					"reliability": map[string]any{"settled": 25, "slashes": 0},
					"endpoints":   []map[string]any{{"origin": offerSrv.URL, "status": "ok"}},
				},
			},
		})
	}))
	defer snapshotSrv.Close()

	weightsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"weights": []map[string]any{
				{"ss58_address": pickAddr, "pubkey_hex": hex.EncodeToString(pickPub[:]), "weight": 1.0, "excluded": false},
				{"ss58_address": boostedAddr, "pubkey_hex": hex.EncodeToString(boostedPub[:]), "weight": 2.0, "excluded": false, "claimed": true},
			},
		})
	}))
	defer weightsSrv.Close()

	cfg := testBridgeConfig(t, "", snapshotSrv.URL, nil, nil)
	cfg.Picker.Enabled = boolPtr(false)
	cfg.Catalog.PickURL = firstsetPickSrv.URL
	cfg.RoutingWeightsURL = weightsSrv.URL

	sel, err := NewSelector(cfg, NewSafeHTTPClient(5*time.Second, true))
	if err != nil {
		t.Fatalf("NewSelector: %v", err)
	}
	cands, err := sel.SelectCandidates(context.Background(), "qwen/qwen3-14b", 1024, nil, 1)
	if err != nil {
		t.Fatalf("SelectCandidates: %v", err)
	}
	if snapshotHits.Load() != 1 {
		t.Fatalf("expected snapshot.json to be consulted for boosted routing weights, got %d hits", snapshotHits.Load())
	}
	if len(cands) != 1 || cands[0].Miner != boostedAddr {
		t.Fatalf("expected 2.0x boosted miner %s first, got %+v", boostedAddr, cands)
	}
}

func TestSelectorFlopMeshDiscoveryRankingAndUserAgent(t *testing.T) {
	boostedAddr, boostedPub := syntheticSS58(t, 42, 151)
	cheapAddr, _ := syntheticSS58(t, 42, 152)
	busyAddr, _ := syntheticSS58(t, 42, 153)
	slowAddr, _ := syntheticSS58(t, 42, 154)
	pausedAddr, _ := syntheticSS58(t, 42, 155)
	unsignedAddr, _ := syntheticSS58(t, 42, 156)
	fullAddr, _ := syntheticSS58(t, 42, 157)
	expAddr, _ := syntheticSS58(t, 42, 158)

	offerSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"offer":          map[string]any{"model": "qwen/qwen3-14b", "minEscrow": "3000000000000000000"},
			"minerSignature": "0x01",
		})
	}))
	defer offerSrv.Close()

	var gotUA string
	meshSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotUA = r.Header.Get("User-Agent")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"updatedAt":  "2026-12-26T00:00:00Z",
			"readyCount": 8,
			"data": []map[string]any{
				{"miner": pausedAddr, "endpoint": offerSrv.URL, "model": "qwen/qwen3-14b", "ready": true, "gasPaused": true, "signed_offer": true, "capacity_fits": true, "capacity_free_slots": 2, "minEscrowFlop": 1.0, "in_progress": 0, "latencyMs": 10},
				{"miner": unsignedAddr, "endpoint": offerSrv.URL, "model": "qwen/qwen3-14b", "ready": true, "gasPaused": false, "signed_offer": false, "capacity_fits": true, "capacity_free_slots": 2, "minEscrowFlop": 1.0, "in_progress": 0, "latencyMs": 10},
				{"miner": fullAddr, "endpoint": offerSrv.URL, "model": "qwen/qwen3-14b", "ready": true, "gasPaused": false, "signed_offer": true, "capacity_fits": true, "capacity_free_slots": 0, "minEscrowFlop": 1.0, "in_progress": 0, "latencyMs": 10},
				{"miner": expAddr, "endpoint": offerSrv.URL, "model": "qwen/qwen3-14b", "ready": true, "gasPaused": false, "signed_offer": true, "capacity_fits": true, "capacity_free_slots": 2, "minEscrowFlop": 25.0, "in_progress": 0, "latencyMs": 10},
				{"miner": slowAddr, "endpoint": offerSrv.URL, "model": "qwen/qwen3-14b", "ready": true, "gasPaused": false, "signed_offer": true, "capacity_fits": true, "capacity_free_slots": 2, "minEscrowFlop": 2.0, "in_progress": 0, "latencyMs": 200},
				{"miner": busyAddr, "endpoint": offerSrv.URL, "model": "qwen/qwen3-14b", "ready": true, "gasPaused": false, "signed_offer": true, "capacity_fits": true, "capacity_free_slots": 2, "minEscrowFlop": 2.0, "in_progress": 3, "latencyMs": 20},
				{"miner": cheapAddr, "endpoint": offerSrv.URL, "model": "qwen/qwen3-14b", "ready": true, "gasPaused": false, "signed_offer": true, "capacity_fits": true, "capacity_free_slots": 2, "minEscrowFlop": 2.0, "in_progress": 0, "latencyMs": 50},
				{"miner": boostedAddr, "endpoint": offerSrv.URL, "model": "qwen/qwen3-14b", "ready": true, "gasPaused": false, "signed_offer": true, "capacity_fits": true, "capacity_free_slots": 2, "minEscrowFlop": 8.0, "in_progress": 1, "latencyMs": 90},
			},
		})
	}))
	defer meshSrv.Close()

	weightsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"weights": []map[string]any{
				{"ss58_address": boostedAddr, "pubkey_hex": hex.EncodeToString(boostedPub[:]), "weight": 2.0, "excluded": false},
			},
		})
	}))
	defer weightsSrv.Close()

	cfg := testBridgeConfig(t, "", "", nil, nil)
	cfg.Picker.Enabled = boolPtr(false)
	cfg.Catalog.Enabled = boolPtr(false)
	cfg.FlopMesh = FlopMeshConfig{
		Enabled:           boolPtr(true),
		MinersURL:         meshSrv.URL,
		CacheTTLSeconds:   60,
		NetworkMapTTLSecs: 600,
		TimeoutSeconds:    4,
		MaxOfferProbeRank: 6,
	}
	cfg.RoutingWeightsURL = weightsSrv.URL

	sel, err := NewSelector(cfg, NewSafeHTTPClient(5*time.Second, true))
	if err != nil {
		t.Fatalf("NewSelector: %v", err)
	}
	cands, err := sel.SelectCandidates(context.Background(), "qwen/qwen3-14b", 1024, nil, 4)
	if err != nil {
		t.Fatalf("SelectCandidates: %v", err)
	}
	if gotUA != FlopBridgeUserAgent {
		t.Fatalf("FLOPMesh User-Agent=%q want %q", gotUA, FlopBridgeUserAgent)
	}
	wantOrder := []string{boostedAddr, cheapAddr, slowAddr, busyAddr}
	if len(cands) != len(wantOrder) {
		t.Fatalf("got %d candidates, want %d: %+v", len(cands), len(wantOrder), cands)
	}
	for i, want := range wantOrder {
		if cands[i].Miner != want || cands[i].Source != "flopmesh" {
			t.Fatalf("rank %d got %s (%s), want %s (flopmesh)", i, cands[i].Miner, cands[i].Source, want)
		}
	}
}

func TestSelectorFlopMeshSybilFilterAndFallbackExpiry(t *testing.T) {
	sybOpAddr, _ := syntheticSS58(t, 42, 161)
	clusterAddr, _ := syntheticSS58(t, 42, 162)
	zeroOrgAddr, _ := syntheticSS58(t, 42, 163)
	cleanAddr, _ := syntheticSS58(t, 42, 164)

	offerSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"offer":          map[string]any{"model": "qwen/qwen3-14b", "minEscrow": "3000000000000000000"},
			"minerSignature": "0x01",
		})
	}))
	defer offerSrv.Close()

	meshSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": []map[string]any{
				{"miner": sybOpAddr, "endpoint": offerSrv.URL, "model": "qwen/qwen3-14b", "ready": true, "signed_offer": true, "capacity_fits": true, "capacity_free_slots": 2, "minEscrowFlop": 1.0, "latencyMs": 10},
				{"miner": clusterAddr, "endpoint": offerSrv.URL, "model": "qwen/qwen3-14b", "ready": true, "signed_offer": true, "capacity_fits": true, "capacity_free_slots": 2, "minEscrowFlop": 1.0, "latencyMs": 11},
				{"miner": zeroOrgAddr, "endpoint": offerSrv.URL, "model": "qwen/qwen3-14b", "ready": true, "signed_offer": true, "capacity_fits": true, "capacity_free_slots": 2, "minEscrowFlop": 1.0, "latencyMs": 12},
				{"miner": cleanAddr, "endpoint": offerSrv.URL, "model": "qwen/qwen3-14b", "ready": true, "signed_offer": true, "capacity_fits": true, "capacity_free_slots": 2, "minEscrowFlop": 5.0, "latencyMs": 90},
			},
		})
	}))
	defer meshSrv.Close()

	var failMode atomic.Int32 // 0=ok, 1=ok:false, 2=503
	netMapSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch failMode.Load() {
		case 1:
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": false})
			return
		case 2:
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok": true,
			"excludedSybilOperators": []map[string]any{
				{"operator": "spoofed-name", "isSybil": true, "sampleSs58": sybOpAddr},
			},
			"closedLoopClusters": []map[string]any{
				{"clusterId": "c1", "topMiners": []map[string]any{{"miner": clusterAddr}}},
			},
			"operators": []map[string]any{
				{
					"operator": "mixed-op",
					"vOrganic": 10,
					"miners": []map[string]any{
						{"miner": zeroOrgAddr, "vOrganic": 0, "vSybilExcluded": 50},
						{"miner": cleanAddr, "vOrganic": 10, "vSybilExcluded": 2},
					},
				},
			},
		})
	}))
	defer netMapSrv.Close()

	cfg := testBridgeConfig(t, "", "", nil, nil)
	cfg.Picker.Enabled = boolPtr(false)
	cfg.Catalog.Enabled = boolPtr(false)
	cfg.FlopMesh = FlopMeshConfig{
		Enabled:           boolPtr(true),
		MinersURL:         meshSrv.URL,
		NetworkMapURL:     netMapSrv.URL,
		CacheTTLSeconds:   60,
		NetworkMapTTLSecs: 600,
		TimeoutSeconds:    4,
		MaxOfferProbeRank: 6,
	}

	sel, err := NewSelector(cfg, NewSafeHTTPClient(5*time.Second, true))
	if err != nil {
		t.Fatalf("NewSelector: %v", err)
	}
	cur := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	sel.now = func() time.Time { return cur }

	cands, err := sel.SelectCandidates(context.Background(), "qwen/qwen3-14b", 1024, nil, 4)
	if err != nil {
		t.Fatalf("SelectCandidates: %v", err)
	}
	if len(cands) != 1 || cands[0].Miner != cleanAddr {
		t.Fatalf("expected only cleanAddr %s after Sybil filtering, got %+v", cleanAddr, cands)
	}

	// Outage within 1h fallback window keeps last-good Sybil exclusions even on ok:false.
	failMode.Store(1)
	cur = cur.Add(20 * time.Minute)
	candsFallback, err := sel.SelectCandidates(context.Background(), "qwen/qwen3-14b", 1024, nil, 4)
	if err != nil {
		t.Fatalf("SelectCandidates fallback: %v", err)
	}
	if len(candsFallback) != 1 || candsFallback[0].Miner != cleanAddr {
		t.Fatalf("expected fallback to keep Sybil exclusions, got %+v", candsFallback)
	}

	// Outage past 1h fallback expiry fails open so routing never halts.
	failMode.Store(2)
	cur = cur.Add(45 * time.Minute)
	candsOpen, err := sel.SelectCandidates(context.Background(), "qwen/qwen3-14b", 1024, nil, 4)
	if err != nil {
		t.Fatalf("SelectCandidates fail-open: %v", err)
	}
	if len(candsOpen) != 4 {
		t.Fatalf("expected fail-open after 1h Sybil outage expiry (4 miners), got %d", len(candsOpen))
	}

	// Cold-start outage (no prior good snapshot) also fails open so routing can proceed.
	coldSel, err := NewSelector(cfg, NewSafeHTTPClient(5*time.Second, true))
	if err != nil {
		t.Fatalf("NewSelector cold: %v", err)
	}
	coldSel.now = func() time.Time { return cur }
	coldCands, err := coldSel.SelectCandidates(context.Background(), "qwen/qwen3-14b", 1024, nil, 4)
	if err != nil {
		t.Fatalf("SelectCandidates cold-start fail-open: %v", err)
	}
	if len(coldCands) != 4 {
		t.Fatalf("expected cold-start fail-open (4 miners), got %d", len(coldCands))
	}
}

type fakePoolRunner struct {
	mu      sync.Mutex
	pooled  map[string]Candidate
	evicted []string
	closed  bool
	handler func(ctx context.Context, req SessionRequest) (SessionResult, error)
}

func (f *fakePoolRunner) RunDirectSession(ctx context.Context, req SessionRequest) (SessionResult, error) {
	return f.handler(ctx, req)
}

func (f *fakePoolRunner) LookupPooled(model string) (Candidate, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	c, ok := f.pooled[strings.ToLower(model)]
	return c, ok
}

func (f *fakePoolRunner) Evict(_ context.Context, model, miner string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.pooled, strings.ToLower(model))
	f.evicted = append(f.evicted, miner)
	return nil
}

func (f *fakePoolRunner) ActiveSessions() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.pooled)
}

func (f *fakePoolRunner) Close(_ context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closed = true
	return nil
}

func TestServerPrefersPooledMinerEvictsOnFailureAndExposesHealthz(t *testing.T) {
	pooledAddr, pooledPub := syntheticSS58(t, 42, 171)
	freshAddr, freshPub := syntheticSS58(t, 42, 172)

	offerSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"offer":          map[string]any{"model": "qwen/qwen3-14b", "minEscrow": "5000000000000000000"},
			"minerSignature": "0x01",
		})
	}))
	defer offerSrv.Close()

	cfg := testBridgeConfig(t, "", "", nil, nil)
	cfg.Picker.Enabled = boolPtr(false)
	cfg.Catalog.Enabled = boolPtr(false)
	cfg.StaticMiners = []StaticMinerConfig{{Miner: freshAddr, Endpoint: offerSrv.URL, Models: []string{"qwen/qwen3-14b"}}}
	cfg.Session.Pool.Enabled = true
	cfg.ApplyDefaults()

	pool := &fakePoolRunner{
		pooled: map[string]Candidate{
			"qwen/qwen3-14b": {
				Miner:               pooledAddr,
				Pubkey:              pooledPub,
				Endpoint:            offerSrv.URL,
				Model:               "qwen/qwen3-14b",
				EffectiveEscrowFLOP: 5.0,
				MaxTokens:           1024,
				Source:              "pool",
			},
		},
	}
	var failPooled atomic.Bool
	pool.handler = func(_ context.Context, req SessionRequest) (SessionResult, error) {
		if req.Candidate.Pubkey == pooledPub && failPooled.Load() {
			return SessionResult{}, &SessionError{Code: "turn_failed", Message: "boom", HTTPStatus: http.StatusBadGateway, FailoverMiner: true}
		}
		return SessionResult{Reply: "from:" + req.Candidate.Miner, PromptTokens: 5, CompletionTokens: 3}, nil
	}

	srv, err := NewServer(cfg, pool, NewSafeHTTPClient(5*time.Second, true), nil)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	// /healthz exposes pool_enabled and pool_active_sessions.
	hRec := httptest.NewRecorder()
	srv.ServeHTTP(hRec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	var hz map[string]any
	_ = json.Unmarshal(hRec.Body.Bytes(), &hz)
	if hz["pool_enabled"] != true || hz["pool_active_sessions"] != float64(1) {
		t.Fatalf("unexpected /healthz pool status: %+v", hz)
	}

	doChat := func() string {
		body := `{"model":"Qwen/Qwen3-14B","messages":[{"role":"user","content":"hi"}]}`
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+cfg.APIKey)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("chat status=%d body=%s", rec.Code, rec.Body.String())
		}
		return rec.Body.String()
	}

	// First turn reuses pooled miner directly.
	if got := doChat(); !strings.Contains(got, "from:"+pooledAddr) {
		t.Fatalf("expected pooled miner response, got %s", got)
	}

	// Pooled miner failure evicts, marks bad, and fails over to freshAddr.
	failPooled.Store(true)
	if got := doChat(); !strings.Contains(got, "from:"+freshAddr) {
		t.Fatalf("expected failover to %s, got %s", freshAddr, got)
	}
	if len(pool.evicted) != 1 || pool.evicted[0] != pooledAddr {
		t.Fatalf("expected %s evicted, got %+v", pooledAddr, pool.evicted)
	}
	if !srv.selector.isBad(pooledPub) || srv.selector.isBad(freshPub) {
		t.Fatalf("expected only pooledPub marked bad")
	}

	// Non-failover buyer-side error (fee_too_high) must NOT evict or mark bad a healthy pooled session.
	pool.mu.Lock()
	pool.pooled["qwen/qwen3-14b"] = Candidate{
		Miner: freshAddr, Pubkey: freshPub, Endpoint: offerSrv.URL, Model: "qwen/qwen3-14b", EffectiveEscrowFLOP: 5.0, MaxTokens: 1024, Source: "pool",
	}
	pool.handler = func(_ context.Context, _ SessionRequest) (SessionResult, error) {
		return SessionResult{}, &SessionError{Code: "fee_too_high", Message: "fee spike", HTTPStatus: http.StatusServiceUnavailable, FailoverMiner: false}
	}
	pool.mu.Unlock()
	feeReq := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"Qwen/Qwen3-14B","messages":[{"role":"user","content":"hi"}]}`))
	feeReq.Header.Set("Authorization", "Bearer "+cfg.APIKey)
	feeRec := httptest.NewRecorder()
	srv.ServeHTTP(feeRec, feeReq)
	if feeRec.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 on fee_too_high, got %d", feeRec.Code)
	}
	if len(pool.evicted) != 1 {
		t.Fatalf("non-failover error must not evict healthy pooled session, evicted=%+v", pool.evicted)
	}
	if srv.selector.isBad(freshPub) {
		t.Fatalf("non-failover error must not mark healthy pooled miner bad")
	}

	if err := srv.Close(context.Background()); err != nil || !pool.closed {
		t.Fatalf("expected Server.Close to close pool, err=%v closed=%v", err, pool.closed)
	}
}

func TestPoolRunnerSyncsActiveOnNonFailoverErrorAndClosesCooperatively(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "cooperative-shutdown.txt")
	script := filepath.Join(dir, "mock_pool_worker.mjs")
	src := `import fs from "node:fs";
import readline from "node:readline";
const marker = ` + fmt.Sprintf("%q", marker) + `;
const rl = readline.createInterface({ input: process.stdin, crlfDelay: Infinity });
rl.on("line", (line) => {
  const msg = JSON.parse(line);
  if (msg.op === "init") {
    process.stdout.write(JSON.stringify({ id: msg.id, ok: true }) + "\n");
  } else if (msg.op === "turn") {
    if (msg.chat?.messages?.[0]?.content === "fail-non-failover") {
      process.stdout.write(JSON.stringify({ id: msg.id, ok: false, code: "fee_too_high", message: "fee spike", failoverMiner: false }) + "\n");
    } else {
      process.stdout.write(JSON.stringify({ id: msg.id, ok: true, reply: "ok", session_turns: 1, pool_active_sessions: 1 }) + "\n");
    }
  } else if (msg.op === "shutdown") {
    setTimeout(() => {
      fs.writeFileSync(marker, "clean-shutdown");
      process.stdout.write(JSON.stringify({ id: msg.id, ok: true, pool_active_sessions: 0 }) + "\n");
      process.exit(0);
    }, 50);
  }
});
rl.on("close", () => {
  setTimeout(() => {
    fs.writeFileSync(marker, "clean-eof");
    process.exit(0);
  }, 50);
});
`
	if err := os.WriteFile(script, []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := testBridgeConfig(t, "", "", nil, nil)
	cfg.Session.Pool.Enabled = true
	cfg.Session.Pool.ScriptPath = script
	cfg.Session.Pool.JournalDir = filepath.Join(dir, "journal")
	cfg.ApplyDefaults()

	pr, err := NewPoolRunner(cfg)
	if err != nil {
		t.Fatalf("NewPoolRunner: %v", err)
	}
	cand := Candidate{Miner: "miner-1", Endpoint: "https://miner.example.invalid", Model: "qwen/qwen3-14b", EffectiveEscrowFLOP: 5, MaxTokens: 64}
	// First turn starts the worker and tracks the active session.
	if _, err := pr.RunDirectSession(context.Background(), SessionRequest{Candidate: cand, Chat: ChatTurnPayload{Messages: []map[string]any{{"role": "user", "content": "ok"}}}}); err != nil {
		t.Fatalf("initial RunDirectSession: %v", err)
	}
	if pr.ActiveSessions() != 1 {
		t.Fatalf("expected 1 active session after successful turn, got %d", pr.ActiveSessions())
	}
	// Second turn returns a non-failover error; Go active map must clear to stay in sync with pool_worker.mjs.
	if _, err := pr.RunDirectSession(context.Background(), SessionRequest{Candidate: cand, Chat: ChatTurnPayload{Messages: []map[string]any{{"role": "user", "content": "fail-non-failover"}}}}); err == nil {
		t.Fatalf("expected error on non-failover turn")
	}
	if pr.ActiveSessions() != 0 {
		t.Fatalf("expected non-failover error to clear stale active entry, got %d", pr.ActiveSessions())
	}

	// Open another session and ensure Close waits for cooperative shutdown instead of immediate SIGKILL.
	if _, err := pr.RunDirectSession(context.Background(), SessionRequest{Candidate: cand, Chat: ChatTurnPayload{Messages: []map[string]any{{"role": "user", "content": "ok"}}}}); err != nil {
		t.Fatalf("second RunDirectSession: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := pr.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
	got, err := os.ReadFile(marker)
	if err != nil || string(got) != "clean-shutdown" {
		t.Fatalf("expected clean-shutdown marker, got %q err=%v", string(got), err)
	}
}

func TestPoolRunnerForwardsIndexerURLAndSignedOffer(t *testing.T) {
	dir := t.TempDir()
	capture := filepath.Join(dir, "capture.ndjson")
	script := filepath.Join(dir, "capture_pool_worker.mjs")
	src := `import fs from "node:fs"; import readline from "node:readline";
const rl = readline.createInterface({ input: process.stdin, crlfDelay: Infinity });
rl.on("line", (line) => {
  const m = JSON.parse(line); fs.appendFileSync(` + fmt.Sprintf("%q", capture) + `, line + "\n");
  if (m.op === "init") process.stdout.write(JSON.stringify({ id: m.id, ok: true }) + "\n");
  else if (m.op === "turn") process.stdout.write(JSON.stringify({ id: m.id, ok: true, reply: "ok", session_turns: 1, pool_active_sessions: 1 }) + "\n");
  else if (m.op === "shutdown") { process.stdout.write(JSON.stringify({ id: m.id, ok: true, pool_active_sessions: 0 }) + "\n"); process.exit(0); }
});`
	if err := os.WriteFile(script, []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := testBridgeConfig(t, "", "", nil, nil)
	cfg.Session.Pool.Enabled = true
	cfg.Session.Pool.ScriptPath = script
	cfg.Session.Pool.JournalDir = filepath.Join(dir, "journal")
	cfg.Session.Pool.IndexerURL = "https://flopmesh.com"
	cfg.ApplyDefaults()

	pr, err := NewPoolRunner(cfg)
	if err != nil {
		t.Fatalf("NewPoolRunner: %v", err)
	}
	cand := Candidate{
		Miner: "miner-1", Endpoint: "https://miner.example.invalid", Model: "qwen/qwen3-14b",
		EffectiveEscrowFLOP: 5, MaxTokens: 64,
		SignedOffer: json.RawMessage(`{"offer":{"miner":"miner-1","nonce":"42"},"minerSignature":"0xaa"}`),
	}
	if _, err := pr.RunDirectSession(context.Background(), SessionRequest{Candidate: cand, Chat: ChatTurnPayload{Messages: []map[string]any{{"role": "user", "content": "hi"}}}}); err != nil {
		t.Fatalf("RunDirectSession: %v", err)
	}
	if pooled, ok := pr.LookupPooled("qwen/qwen3-14b"); !ok || len(pooled.SignedOffer) != 0 {
		t.Fatalf("expected pooled candidate without stale SignedOffer, ok=%v len=%d", ok, len(pooled.SignedOffer))
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_ = pr.Close(ctx)

	data, err := os.ReadFile(capture)
	if err != nil {
		t.Fatalf("read capture: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) < 2 {
		t.Fatalf("expected init and turn messages, got %d", len(lines))
	}
	var initMsg, turnMsg poolWorkerRequest
	if err := json.Unmarshal([]byte(lines[0]), &initMsg); err != nil || initMsg.Config == nil || initMsg.Config.IndexerURL != "https://flopmesh.com" {
		t.Fatalf("expected indexerUrl forwarded in init, got %+v err=%v", initMsg.Config, err)
	}
	if err := json.Unmarshal([]byte(lines[1]), &turnMsg); err != nil || !strings.Contains(string(turnMsg.SignedOffer), `"nonce":"42"`) || !strings.Contains(string(turnMsg.SignedOffer), `"minerSignature":"0xaa"`) {
		t.Fatalf("expected signedOffer forwarded in turn, got %q err=%v", string(turnMsg.SignedOffer), err)
	}
}

func testHex32(fill string) string {
	return "0x" + strings.Repeat(fill, 32)
}

func testHex64(fill string) string {
	return "0x" + strings.Repeat(fill, 64)
}

func TestSelectorMailboxOfferFallbackHappyAndNoFallbackOn200Or500(t *testing.T) {
	minerAddr42, minerPub := syntheticSS58(t, 42, 151)
	minerAddr0, _ := syntheticSS58(t, 0, 151)
	wrongAddr, _ := syntheticSS58(t, 42, 152)
	modelHash := testHex32("aa")
	wrongModelHash := testHex32("bb")
	enclaveKey := testHex32("cc")
	validSig := testHex64("dd")
	activeTrue := true
	activeFalse := false

	// 1) Direct 200 never calls mailbox.
	var mailboxHits atomic.Int32
	mailboxSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mailboxHits.Add(1)
		w.WriteHeader(http.StatusNotFound)
	}))
	defer mailboxSrv.Close()

	direct200Srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"offer": map[string]any{
				"model":     "qwen/qwen3-14b",
				"minEscrow": "1000000000000000000",
				"maxTokens": 1024,
			},
			"minerSignature": validSig,
		})
	}))
	defer direct200Srv.Close()

	cfg200 := testBridgeConfig(t, "", "", nil, nil)
	cfg200.Session.OfferIndexerURL = mailboxSrv.URL
	sel200, err := NewSelector(cfg200, NewSafeHTTPClient(5*time.Second, true))
	if err != nil {
		t.Fatalf("NewSelector: %v", err)
	}
	cand := Candidate{
		Miner:               minerAddr42,
		Pubkey:              minerPub,
		Endpoint:            direct200Srv.URL,
		Model:               "qwen/qwen3-14b",
		ModelHash:           modelHash,
		EffectiveEscrowFLOP: 5.0,
		MaxTokens:           2048,
	}
	maxWei, err := FlopDecimalToWei(10.0)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := sel200.probeCandidateOffer(context.Background(), cand, maxWei); !ok {
		t.Fatalf("expected direct 200 probe to succeed")
	}
	if mailboxHits.Load() != 0 {
		t.Fatalf("expected 0 mailbox hits on direct 200, got %d", mailboxHits.Load())
	}

	// 2) Direct 500 does NOT trigger mailbox fallback.
	direct500Srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer direct500Srv.Close()
	cand500 := cand
	cand500.Endpoint = direct500Srv.URL
	if _, ok := sel200.probeCandidateOffer(context.Background(), cand500, maxWei); ok {
		t.Fatalf("expected direct 500 probe to fail")
	}
	if mailboxHits.Load() != 0 {
		t.Fatalf("expected 0 mailbox hits on direct 500, got %d", mailboxHits.Load())
	}

	// 3) Direct 503 queries mailbox, filters invalid rows strictly, and selects best offer.
	direct503Srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer direct503Srv.Close()

	var gotPath, gotMiner, gotLimit, gotLease, gotModelHash string
	offerRows := []map[string]any{
		// Forward object -> reject
		{
			"offer": map[string]any{
				"miner": minerAddr42, "modelHash": modelHash, "enclaveKey": enclaveKey,
				"minEscrow": "100000000000000000", "maxDuration": "3600", "expiry": "9999999", "nonce": "1",
				"precision": 1, "maxTurns": 16, "reattestEvery": 1, "capacityHint": 4, "feeProfile": 0,
				"forward": map[string]any{"to": wrongAddr},
			},
			"minerSignature": validSig,
		},
		// Forward bool true -> reject
		{
			"offer": map[string]any{
				"miner": minerAddr42, "modelHash": modelHash, "enclaveKey": enclaveKey,
				"minEscrow": "100000000000000000", "maxDuration": "3600", "expiry": "9999999", "nonce": "2",
				"precision": 1, "maxTurns": 16, "reattestEvery": 1, "capacityHint": 4, "feeProfile": 0,
				"forward": true,
			},
			"minerSignature": validSig,
		},
		// Wrong miner SS58 -> reject
		{
			"offer": map[string]any{
				"miner": wrongAddr, "modelHash": modelHash, "enclaveKey": enclaveKey,
				"minEscrow": "100000000000000000", "maxDuration": "3600", "expiry": "9999999", "nonce": "3",
				"precision": 1, "maxTurns": 16, "reattestEvery": 1, "capacityHint": 4, "feeProfile": 0,
			},
			"minerSignature": validSig,
		},
		// Wrong modelHash -> reject
		{
			"offer": map[string]any{
				"miner": minerAddr42, "modelHash": wrongModelHash, "enclaveKey": enclaveKey,
				"minEscrow": "100000000000000000", "maxDuration": "3600", "expiry": "9999999", "nonce": "4",
				"precision": 1, "maxTurns": 16, "reattestEvery": 1, "capacityHint": 4, "feeProfile": 0,
			},
			"minerSignature": validSig,
		},
		// Over maxEscrowWei (11 FLOP > 10 FLOP) -> reject
		{
			"offer": map[string]any{
				"miner": minerAddr42, "modelHash": modelHash, "enclaveKey": enclaveKey,
				"minEscrow": "11000000000000000000", "maxDuration": "3600", "expiry": "9999999", "nonce": "5",
				"precision": 1, "maxTurns": 16, "reattestEvery": 1, "capacityHint": 4, "feeProfile": 0,
			},
			"minerSignature": validSig,
		},
		// Blacklisted onChainFacts -> reject
		{
			"offer": map[string]any{
				"miner": minerAddr42, "modelHash": modelHash, "enclaveKey": enclaveKey,
				"minEscrow": "100000000000000000", "maxDuration": "3600", "expiry": "9999999", "nonce": "6",
				"precision": 1, "maxTurns": 16, "reattestEvery": 1, "capacityHint": 4, "feeProfile": 0,
			},
			"minerSignature": validSig,
			"onChainFacts":   map[string]any{"active": activeTrue, "blacklisted": true},
		},
		// Inactive onChainFacts -> reject
		{
			"offer": map[string]any{
				"miner": minerAddr42, "modelHash": modelHash, "enclaveKey": enclaveKey,
				"minEscrow": "100000000000000000", "maxDuration": "3600", "expiry": "9999999", "nonce": "7",
				"precision": 1, "maxTurns": 16, "reattestEvery": 1, "capacityHint": 4, "feeProfile": 0,
			},
			"minerSignature": validSig,
			"onChainFacts":   map[string]any{"active": activeFalse, "blacklisted": false},
		},
		// Malformed signature -> reject
		{
			"offer": map[string]any{
				"miner": minerAddr42, "modelHash": modelHash, "enclaveKey": enclaveKey,
				"minEscrow": "100000000000000000", "maxDuration": "3600", "expiry": "9999999", "nonce": "8",
				"precision": 1, "maxTurns": 16, "reattestEvery": 1, "capacityHint": 4, "feeProfile": 0,
			},
			"minerSignature": "0x1234",
		},
		// Non-matching model -> reject
		{
			"offer": map[string]any{
				"miner": minerAddr42, "model": "qwen/qwen3-8b", "modelHash": modelHash, "enclaveKey": enclaveKey,
				"minEscrow": "100000000000000000", "maxDuration": "3600", "expiry": "9999999", "nonce": "81",
				"precision": 1, "maxTurns": 16, "reattestEvery": 1, "capacityHint": 4, "feeProfile": 0,
			},
			"minerSignature": validSig,
		},
		// Zero expiry -> reject
		{
			"offer": map[string]any{
				"miner": minerAddr42, "modelHash": modelHash, "enclaveKey": enclaveKey,
				"minEscrow": "100000000000000000", "maxDuration": "3600", "expiry": "0", "nonce": "82",
				"precision": 1, "maxTurns": 16, "reattestEvery": 1, "capacityHint": 4, "feeProfile": 0,
			},
			"minerSignature": validSig,
		},
		// Zero maxDuration -> reject
		{
			"offer": map[string]any{
				"miner": minerAddr42, "modelHash": modelHash, "enclaveKey": enclaveKey,
				"minEscrow": "100000000000000000", "maxDuration": "0", "expiry": "9999999", "nonce": "83",
				"precision": 1, "maxTurns": 16, "reattestEvery": 1, "capacityHint": 4, "feeProfile": 0,
			},
			"minerSignature": validSig,
		},
		// Valid single-turn, lowest escrow (2 FLOP) -> wins when Pool.Enabled=false
		{
			"offer": map[string]any{
				"miner": minerAddr0, "modelHash": modelHash, "enclaveKey": enclaveKey,
				"minEscrow": "2000000000000000000", "maxDuration": 3600, "expiry": 2051867, "nonce": "9",
				"precision": 1, "maxTurns": 1, "reattestEvery": 1, "capacityHint": 4, "feeProfile": 0,
				"maxTokens": 512, "forward": false,
			},
			"minerSignature": validSig,
			"onChainFacts":   map[string]any{"active": activeTrue, "blacklisted": false},
			"venue":          "mailbox",
		},
		// Valid multi-turn, higher escrow (6 FLOP) -> wins when Pool.Enabled=true
		{
			"offer": map[string]any{
				"miner": minerAddr0, "modelHash": modelHash, "enclaveKey": enclaveKey,
				"minEscrow": "6000000000000000000", "maxDuration": "3600", "expiry": "2051900", "nonce": "10",
				"precision": 1, "maxTurns": 8, "reattestEvery": 1, "capacityHint": 4, "feeProfile": 0,
				"maxTokens": 1536, "forward": nil,
			},
			"minerSignature": validSig,
			"onChainFacts":   map[string]any{"active": activeTrue, "blacklisted": false},
			"venue":          "mailbox",
		},
	}

	mailboxDataSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotMiner = r.URL.Query().Get("miner")
		gotLimit = r.URL.Query().Get("limit")
		gotLease = r.URL.Query().Get("lease")
		gotModelHash = r.URL.Query().Get("modelHash")
		_ = json.NewEncoder(w).Encode(map[string]any{"data": offerRows})
	}))
	defer mailboxDataSrv.Close()

	cand503 := cand
	cand503.Endpoint = direct503Srv.URL

	// Pool.Enabled=false -> picks lowest escrow (nonce "9", 2 FLOP, maxTokens 512)
	cfgNoPool := testBridgeConfig(t, "", "", nil, nil)
	cfgNoPool.Session.OfferIndexerURL = mailboxDataSrv.URL
	cfgNoPool.Session.Pool.Enabled = false
	selNoPool, err := NewSelector(cfgNoPool, NewSafeHTTPClient(5*time.Second, true))
	if err != nil {
		t.Fatalf("NewSelector: %v", err)
	}
	gotNoPool, ok := selNoPool.probeCandidateOffer(context.Background(), cand503, maxWei)
	if !ok {
		t.Fatalf("expected mailbox fallback with Pool.Enabled=false to succeed")
	}
	if gotPath != "/api/session-offers" || gotMiner != minerAddr42 || gotLimit != "10" || gotLease != "1" || gotModelHash != "" {
		t.Fatalf("unexpected mailbox query: path=%q miner=%q limit=%q lease=%q modelHash=%q", gotPath, gotMiner, gotLimit, gotLease, gotModelHash)
	}
	if gotNoPool.MinEscrowWei.String() != "2000000000000000000" || gotNoPool.EffectiveEscrowFLOP != 5.0 || gotNoPool.MaxTokens != 512 {
		t.Fatalf("unexpected no-pool candidate: minEscrow=%v effFLOP=%v maxTokens=%d", gotNoPool.MinEscrowWei, gotNoPool.EffectiveEscrowFLOP, gotNoPool.MaxTokens)
	}
	signedStr := string(gotNoPool.SignedOffer)
	if !strings.Contains(signedStr, `"nonce":"9"`) || !strings.Contains(signedStr, `"minerSignature":"`+validSig+`"`) {
		t.Fatalf("unexpected no-pool SignedOffer: %s", signedStr)
	}
	if strings.Contains(signedStr, "onChainFacts") || strings.Contains(signedStr, "venue") {
		t.Fatalf("expected wrapper fields stripped from SignedOffer: %s", signedStr)
	}

	// Pool.Enabled=true -> prefers multi-turn (nonce "10", 6 FLOP, maxTokens 1536)
	cfgPool := testBridgeConfig(t, "", "", nil, nil)
	cfgPool.Session.OfferIndexerURL = mailboxDataSrv.URL
	cfgPool.Session.Pool.Enabled = true
	selPool, err := NewSelector(cfgPool, NewSafeHTTPClient(5*time.Second, true))
	if err != nil {
		t.Fatalf("NewSelector: %v", err)
	}
	gotPool, ok := selPool.probeCandidateOffer(context.Background(), cand503, maxWei)
	if !ok {
		t.Fatalf("expected mailbox fallback with Pool.Enabled=true to succeed")
	}
	if gotPool.MinEscrowWei.String() != "6000000000000000000" || gotPool.EffectiveEscrowFLOP != 6.0 || gotPool.MaxTokens != 1536 {
		t.Fatalf("unexpected pool candidate: minEscrow=%v effFLOP=%v maxTokens=%d", gotPool.MinEscrowWei, gotPool.EffectiveEscrowFLOP, gotPool.MaxTokens)
	}
	poolSignedStr := string(gotPool.SignedOffer)
	if !strings.Contains(poolSignedStr, `"nonce":"10"`) || !strings.Contains(poolSignedStr, `"feeProfile":0`) {
		t.Fatalf("unexpected pool SignedOffer: %s", poolSignedStr)
	}
	if strings.Contains(poolSignedStr, "onChainFacts") || strings.Contains(poolSignedStr, "venue") {
		t.Fatalf("expected wrapper fields stripped from pool SignedOffer: %s", poolSignedStr)
	}

	// X-Flop-Offer-Lease: leased preserves first valid server-leased row over lower-escrow later row.
	var sendLeased atomic.Bool
	leasedRows := []map[string]any{
		{"offer": map[string]any{"miner": minerAddr42, "modelHash": wrongModelHash, "enclaveKey": enclaveKey, "minEscrow": "1000000000000000000", "maxDuration": "3600", "expiry": "9999999", "nonce": "20", "precision": 1, "maxTurns": 4, "reattestEvery": 1, "capacityHint": 4, "feeProfile": 0}, "minerSignature": validSig},
		{"offer": map[string]any{"miner": minerAddr0, "modelHash": modelHash, "enclaveKey": enclaveKey, "minEscrow": "3000000000000000000", "maxDuration": "3600", "expiry": "9999999", "nonce": "21", "precision": 1, "maxTurns": 4, "reattestEvery": 1, "capacityHint": 4, "feeProfile": 0}, "minerSignature": validSig},
		{"offer": map[string]any{"miner": minerAddr0, "modelHash": modelHash, "enclaveKey": enclaveKey, "minEscrow": "2000000000000000000", "maxDuration": "3600", "expiry": "9999999", "nonce": "22", "precision": 1, "maxTurns": 4, "reattestEvery": 1, "capacityHint": 4, "feeProfile": 0}, "minerSignature": validSig},
	}
	leasedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("lease") != "1" {
			t.Errorf("expected lease=1, got %q", r.URL.RawQuery)
		}
		if sendLeased.Load() {
			w.Header().Set("X-Flop-Offer-Lease", " Leased ")
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": leasedRows})
	}))
	defer leasedSrv.Close()
	cfgLeased := testBridgeConfig(t, "", "", nil, nil)
	cfgLeased.Session.OfferIndexerURL = leasedSrv.URL
	selLeased, err := NewSelector(cfgLeased, NewSafeHTTPClient(5*time.Second, true))
	if err != nil {
		t.Fatalf("NewSelector: %v", err)
	}
	sendLeased.Store(true)
	if gotL, ok := selLeased.probeCandidateOffer(context.Background(), cand503, maxWei); !ok || !strings.Contains(string(gotL.SignedOffer), `"nonce":"21"`) {
		t.Fatalf("expected server-leased row nonce 21, ok=%v offer=%s", ok, string(gotL.SignedOffer))
	}
	sendLeased.Store(false)
	if gotU, ok := selLeased.probeCandidateOffer(context.Background(), cand503, maxWei); !ok || !strings.Contains(string(gotU.SignedOffer), `"nonce":"22"`) {
		t.Fatalf("expected unleased fallback to pick lower-escrow nonce 22, ok=%v offer=%s", ok, string(gotU.SignedOffer))
	}
}

func TestSelectorMailboxOfferFallbackEdgeCases(t *testing.T) {
	minerAddr, minerPub := syntheticSS58(t, 42, 161)
	modelHash := testHex32("aa")
	enclaveKey := testHex32("cc")
	validSig := testHex64("dd")
	maxWei, err := FlopDecimalToWei(10.0)
	if err != nil {
		t.Fatal(err)
	}

	direct503Srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer direct503Srv.Close()

	cand := Candidate{
		Miner:               minerAddr,
		Pubkey:              minerPub,
		Endpoint:            direct503Srv.URL,
		Model:               "qwen/qwen3-14b",
		ModelHash:           modelHash,
		EffectiveEscrowFLOP: 5.0,
		MaxTokens:           2048,
	}

	// Direct transport error (closed server) must NOT fall back to mailbox.
	var mailboxHits atomic.Int32
	countingMailbox := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mailboxHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer countingMailbox.Close()

	closedDirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	closedDirectURL := closedDirect.URL
	closedDirect.Close()

	cfgClosedDirect := testBridgeConfig(t, "", "", nil, nil)
	cfgClosedDirect.Session.OfferIndexerURL = countingMailbox.URL
	selClosedDirect, err := NewSelector(cfgClosedDirect, NewSafeHTTPClient(5*time.Second, true))
	if err != nil {
		t.Fatalf("NewSelector: %v", err)
	}
	candClosedDirect := cand
	candClosedDirect.Endpoint = closedDirectURL
	if _, ok := selClosedDirect.probeCandidateOffer(context.Background(), candClosedDirect, maxWei); ok {
		t.Fatalf("expected closed direct server probe to fail")
	}
	if mailboxHits.Load() != 0 {
		t.Fatalf("expected 0 mailbox hits on direct transport error, got %d", mailboxHits.Load())
	}

	// Mailbox non-200 status -> false.
	errSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer errSrv.Close()
	cfgErr := testBridgeConfig(t, "", "", nil, nil)
	cfgErr.Session.OfferIndexerURL = errSrv.URL
	selErr, _ := NewSelector(cfgErr, NewSafeHTTPClient(5*time.Second, true))
	if _, ok := selErr.probeCandidateOffer(context.Background(), cand, maxWei); ok {
		t.Fatalf("expected mailbox 502 to fail")
	}

	// Mailbox empty data array -> false.
	emptySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"data": []any{}})
	}))
	defer emptySrv.Close()
	cfgEmpty := testBridgeConfig(t, "", "", nil, nil)
	cfgEmpty.Session.OfferIndexerURL = emptySrv.URL
	selEmpty, _ := NewSelector(cfgEmpty, NewSafeHTTPClient(5*time.Second, true))
	if _, ok := selEmpty.probeCandidateOffer(context.Background(), cand, maxWei); ok {
		t.Fatalf("expected empty mailbox data to fail")
	}

	// Mailbox oversized body (> maxOfferBodyBytes) -> false.
	bigSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[],"pad":"` + strings.Repeat("x", maxOfferBodyBytes+64) + `"}`))
	}))
	defer bigSrv.Close()
	cfgBig := testBridgeConfig(t, "", "", nil, nil)
	cfgBig.Session.OfferIndexerURL = bigSrv.URL
	selBig, _ := NewSelector(cfgBig, NewSafeHTTPClient(5*time.Second, true))
	if _, ok := selBig.probeCandidateOffer(context.Background(), cand, maxWei); ok {
		t.Fatalf("expected oversized mailbox body to fail")
	}

	// Mailbox transport error (closed server) -> false.
	closedMailbox := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	closedMailboxURL := closedMailbox.URL
	closedMailbox.Close()
	cfgClosedMB := testBridgeConfig(t, "", "", nil, nil)
	cfgClosedMB.Session.OfferIndexerURL = closedMailboxURL
	selClosedMB, _ := NewSelector(cfgClosedMB, NewSafeHTTPClient(5*time.Second, true))
	if _, ok := selClosedMB.probeCandidateOffer(context.Background(), cand, maxWei); ok {
		t.Fatalf("expected mailbox transport error to fail")
	}

	// All rows exceed maxEscrowWei -> false.
	overCapSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": []map[string]any{
				{
					"offer": map[string]any{
						"miner": minerAddr, "modelHash": modelHash, "enclaveKey": enclaveKey,
						"minEscrow": "15000000000000000000", "maxDuration": "3600", "expiry": "9999999", "nonce": "1",
						"precision": 1, "maxTurns": 4, "reattestEvery": 1, "capacityHint": 2, "feeProfile": 0,
					},
					"minerSignature": validSig,
				},
			},
		})
	}))
	defer overCapSrv.Close()
	cfgOverCap := testBridgeConfig(t, "", "", nil, nil)
	cfgOverCap.Session.OfferIndexerURL = overCapSrv.URL
	selOverCap, _ := NewSelector(cfgOverCap, NewSafeHTTPClient(5*time.Second, true))
	if _, ok := selOverCap.probeCandidateOffer(context.Background(), cand, maxWei); ok {
		t.Fatalf("expected over-cap mailbox rows to fail")
	}

	// Empty cand.ModelHash: reject when offer.model is empty; accept when offer.model matches.
	noModelRowSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": []map[string]any{
				{
					"offer": map[string]any{
						"miner": minerAddr, "modelHash": modelHash, "enclaveKey": enclaveKey,
						"minEscrow": "1000000000000000000", "maxDuration": "3600", "expiry": "9999999", "nonce": "2",
						"precision": 1, "maxTurns": 4, "reattestEvery": 1, "capacityHint": 2, "feeProfile": 0,
					},
					"minerSignature": validSig,
				},
			},
		})
	}))
	defer noModelRowSrv.Close()
	cfgNoModel := testBridgeConfig(t, "", "", nil, nil)
	cfgNoModel.Session.OfferIndexerURL = noModelRowSrv.URL
	selNoModel, _ := NewSelector(cfgNoModel, NewSafeHTTPClient(5*time.Second, true))
	candNoHash := cand
	candNoHash.ModelHash = ""
	if _, ok := selNoModel.probeCandidateOffer(context.Background(), candNoHash, maxWei); ok {
		t.Fatalf("expected empty cand.ModelHash with empty offer.model to fail closed")
	}

	withModelRowSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": []map[string]any{
				{
					"offer": map[string]any{
						"miner": minerAddr, "model": "qwen/qwen3-14b", "modelHash": modelHash, "enclaveKey": enclaveKey,
						"minEscrow": "1000000000000000000", "maxDuration": "3600", "expiry": "9999999", "nonce": "3",
						"precision": 1, "maxTurns": 4, "reattestEvery": 1, "capacityHint": 2, "feeProfile": 0,
					},
					"minerSignature": validSig,
				},
			},
		})
	}))
	defer withModelRowSrv.Close()
	cfgWithModel := testBridgeConfig(t, "", "", nil, nil)
	cfgWithModel.Session.OfferIndexerURL = withModelRowSrv.URL
	selWithModel, _ := NewSelector(cfgWithModel, NewSafeHTTPClient(5*time.Second, true))
	if _, ok := selWithModel.probeCandidateOffer(context.Background(), candNoHash, maxWei); !ok {
		t.Fatalf("expected empty cand.ModelHash with matching offer.model to succeed")
	}

	// Non-integer numeric forms (decimal float, exponent) and oversized int fields must be rejected.
	badNumsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"data":[` +
			`{"offer":{"miner":"` + minerAddr + `","modelHash":"` + modelHash + `","enclaveKey":"` + enclaveKey + `","minEscrow":"1000000000000000000","maxDuration":3600.0,"expiry":"9999999","nonce":"4","precision":1,"maxTurns":4,"reattestEvery":1,"capacityHint":2,"feeProfile":0},"minerSignature":"` + validSig + `"},` +
			`{"offer":{"miner":"` + minerAddr + `","modelHash":"` + modelHash + `","enclaveKey":"` + enclaveKey + `","minEscrow":"1000000000000000000","maxDuration":1e3,"expiry":"9999999","nonce":"5","precision":1,"maxTurns":4,"reattestEvery":1,"capacityHint":2,"feeProfile":0},"minerSignature":"` + validSig + `"},` +
			`{"offer":{"miner":"` + minerAddr + `","modelHash":"` + modelHash + `","enclaveKey":"` + enclaveKey + `","minEscrow":"1000000000000000000","maxDuration":"3600","expiry":"9999999","nonce":"6","precision":1,"maxTurns":99999999999999999999,"reattestEvery":1,"capacityHint":2,"feeProfile":0},"minerSignature":"` + validSig + `"}` +
			`]}`))
	}))
	defer badNumsSrv.Close()
	cfgBadNums := testBridgeConfig(t, "", "", nil, nil)
	cfgBadNums.Session.OfferIndexerURL = badNumsSrv.URL
	selBadNums, _ := NewSelector(cfgBadNums, NewSafeHTTPClient(5*time.Second, true))
	if _, ok := selBadNums.probeCandidateOffer(context.Background(), cand, maxWei); ok {
		t.Fatalf("expected decimal float, exponent, and oversized int rows to be rejected")
	}
}

func TestWalletQueueTryAcquire(t *testing.T) {
	q := NewWalletQueue(2)
	if q.Depth() != 0 {
		t.Fatalf("expected initial depth 0, got %d", q.Depth())
	}

	rel, ok := q.TryAcquire()
	if !ok || rel == nil {
		t.Fatalf("expected TryAcquire to succeed on idle queue")
	}
	if q.Depth() != 1 {
		t.Fatalf("expected depth 1 while held, got %d", q.Depth())
	}
	if _, ok := q.TryAcquire(); ok {
		t.Fatalf("expected TryAcquire to fail while slot is held")
	}

	// Idempotent release returns queue to idle.
	rel()
	rel()
	if q.Depth() != 0 {
		t.Fatalf("expected depth 0 after release, got %d", q.Depth())
	}

	// Hold via Acquire and queue a waiter; TryAcquire must fail immediately.
	holder, err := q.Acquire(context.Background())
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	waitCtx, cancel := context.WithCancel(context.Background())
	waitDone := make(chan struct{})
	go func() {
		defer close(waitDone)
		_, _ = q.Acquire(waitCtx)
	}()
	deadline := time.Now().Add(2 * time.Second)
	for q.Depth() < 2 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if _, ok := q.TryAcquire(); ok {
		t.Fatalf("expected TryAcquire to fail when queue has active and waiting callers")
	}
	cancel()
	<-waitDone
	holder()
	if q.Depth() != 0 {
		t.Fatalf("expected depth 0 after cleanup, got %d", q.Depth())
	}

	rel2, ok := q.TryAcquire()
	if !ok || rel2 == nil {
		t.Fatalf("expected TryAcquire to succeed again once idle")
	}
	rel2()
}

func TestPoolRunnerPrewarmAndReapExpired(t *testing.T) {
	dir := t.TempDir()
	capture := filepath.Join(dir, "capture.ndjson")
	script := filepath.Join(dir, "prewarm_pool_worker.mjs")
	src := `import fs from "node:fs"; import readline from "node:readline";
const rl = readline.createInterface({ input: process.stdin, crlfDelay: Infinity });
rl.on("line", (line) => {
  const m = JSON.parse(line);
  fs.appendFileSync(` + fmt.Sprintf("%q", capture) + `, line + "\n");
  if (m.op === "init") {
    process.stdout.write(JSON.stringify({ id: m.id, ok: true }) + "\n");
  } else if (m.op === "prewarm") {
    if (m.miner === "fail-miner") {
      process.stdout.write(JSON.stringify({ id: m.id, ok: false, code: "turn_failed", message: "boom", failoverMiner: true }) + "\n");
    } else if (m.miner === "exhausted-miner") {
      process.stdout.write(JSON.stringify({ id: m.id, ok: true, reused: false, session_turns: 20, pool_active_sessions: 1 }) + "\n");
    } else if (m.miner === "reuse-miner") {
      process.stdout.write(JSON.stringify({ id: m.id, ok: true, reused: true, session_turns: 2, pool_active_sessions: 1 }) + "\n");
    } else {
      process.stdout.write(JSON.stringify({ id: m.id, ok: true, reused: false, session_turns: 1, pool_active_sessions: 1 }) + "\n");
    }
  } else if (m.op === "evict") {
    process.stdout.write(JSON.stringify({ id: m.id, ok: true, evicted: true, pool_active_sessions: 0 }) + "\n");
  } else if (m.op === "status") {
    process.stdout.write(JSON.stringify({ id: m.id, ok: true, pool_active_sessions: 1 }) + "\n");
  } else if (m.op === "shutdown") {
    process.stdout.write(JSON.stringify({ id: m.id, ok: true, pool_active_sessions: 0 }) + "\n");
    process.exit(0);
  }
});`
	if err := os.WriteFile(script, []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := testBridgeConfig(t, "", "", nil, nil)
	cfg.Session.Pool.Enabled = true
	cfg.Session.Pool.ScriptPath = script
	cfg.Session.Pool.JournalDir = filepath.Join(dir, "journal")
	cfg.ApplyDefaults()

	pr, err := NewPoolRunner(cfg)
	if err != nil {
		t.Fatalf("NewPoolRunner: %v", err)
	}
	cur := time.Date(2026, 12, 27, 8, 0, 0, 0, time.UTC)
	pr.nowFunc = func() time.Time { return cur }

	// ReapExpired before worker start is a no-op.
	if err := pr.ReapExpired(context.Background()); err != nil {
		t.Fatalf("ReapExpired before start: %v", err)
	}

	cand := Candidate{
		Miner: "miner-1", Endpoint: "https://miner.example.invalid", Model: "qwen/qwen3-14b",
		EffectiveEscrowFLOP: 5, MaxTokens: 128,
		SignedOffer: json.RawMessage(`{"offer":{"miner":"miner-1","nonce":"99"},"minerSignature":"0xbb"}`),
	}
	if err := pr.Prewarm(context.Background(), cand); err != nil {
		t.Fatalf("Prewarm: %v", err)
	}
	if pooled, ok := pr.LookupPooled("qwen/qwen3-14b"); !ok || pooled.Miner != "miner-1" || len(pooled.SignedOffer) != 0 {
		t.Fatalf("expected prewarmed candidate without SignedOffer, ok=%v pooled=%+v", ok, pooled)
	}

	// Reused prewarm preserves existing lastUsed timestamp.
	reuseCand := Candidate{
		Miner: "reuse-miner", Endpoint: "https://miner.example.invalid", Model: "qwen/qwen3-8b",
		EffectiveEscrowFLOP: 5, MaxTokens: 128,
	}
	existingTime := cur.Add(-2 * time.Minute)
	pr.setActive(poolKey(reuseCand.Model, reuseCand.Miner), trackedPooledSession{
		candidate: reuseCand,
		turns:     1,
		lastUsed:  existingTime,
	})
	if err := pr.Prewarm(context.Background(), reuseCand); err != nil {
		t.Fatalf("Prewarm reused: %v", err)
	}
	pr.activeMu.Lock()
	gotEntry := pr.active[poolKey(reuseCand.Model, reuseCand.Miner)]
	pr.activeMu.Unlock()
	if !gotEntry.lastUsed.Equal(existingTime) || gotEntry.turns != 2 {
		t.Fatalf("expected reused prewarm to preserve lastUsed=%v and update turns=2, got %+v", existingTime, gotEntry)
	}

	// Failing prewarm clears any stale active entry and maps SessionError.
	failCand := Candidate{
		Miner: "fail-miner", Endpoint: "https://miner.example.invalid", Model: "qwen/qwen3-14b",
		EffectiveEscrowFLOP: 5, MaxTokens: 128,
	}
	pr.setActive(poolKey(failCand.Model, failCand.Miner), trackedPooledSession{
		candidate: failCand,
		lastUsed:  cur,
	})
	err = pr.Prewarm(context.Background(), failCand)
	var se *SessionError
	if !errors.As(err, &se) || se.Code != "turn_failed" || !se.FailoverMiner {
		t.Fatalf("expected mapped SessionError turn_failed, got %v", err)
	}
	pr.activeMu.Lock()
	_, stillPresent := pr.active[poolKey(failCand.Model, failCand.Miner)]
	pr.activeMu.Unlock()
	if stillPresent {
		t.Fatalf("expected failing prewarm to delete stale active entry")
	}

	// Exhausted prewarm response drops local tracking and evicts from the worker.
	exhaustedCand := Candidate{
		Miner: "exhausted-miner", Endpoint: "https://miner.example.invalid", Model: "qwen/qwen3-14b",
		EffectiveEscrowFLOP: 5, MaxTokens: 128,
	}
	if err := pr.Prewarm(context.Background(), exhaustedCand); err != nil {
		t.Fatalf("Prewarm exhausted: %v", err)
	}
	pr.activeMu.Lock()
	_, exhaustedTracked := pr.active[poolKey(exhaustedCand.Model, exhaustedCand.Miner)]
	pr.activeMu.Unlock()
	if exhaustedTracked {
		t.Fatalf("expected exhausted prewarm to drop active tracking")
	}

	// ReapExpired sends op:status to running worker.
	if err := pr.ReapExpired(context.Background()); err != nil {
		t.Fatalf("ReapExpired running: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_ = pr.Close(ctx)

	data, err := os.ReadFile(capture)
	if err != nil {
		t.Fatalf("read capture: %v", err)
	}
	var ops []string
	var sawSignedOffer bool
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		var msg poolWorkerRequest
		if err := json.Unmarshal([]byte(line), &msg); err != nil {
			t.Fatalf("decode capture line %q: %v", line, err)
		}
		ops = append(ops, msg.Op)
		if msg.Op == "prewarm" && msg.Miner == "miner-1" && strings.Contains(string(msg.SignedOffer), `"nonce":"99"`) {
			sawSignedOffer = true
		}
	}
	if !sawSignedOffer {
		t.Fatalf("expected signedOffer forwarded in prewarm request")
	}
	if !slices.Contains(ops, "prewarm") || !slices.Contains(ops, "evict") || !slices.Contains(ops, "status") {
		t.Fatalf("expected prewarm, evict, and status ops, got %v", ops)
	}
}

type fakePrewarmPoolRunner struct {
	*fakePoolRunner
	prewarmFn func(ctx context.Context, cand Candidate) error
	reapFn    func(ctx context.Context) error
	prewarms  []Candidate
	reaps     int
}

func (f *fakePrewarmPoolRunner) Prewarm(ctx context.Context, cand Candidate) error {
	f.mu.Lock()
	f.prewarms = append(f.prewarms, cand)
	fn := f.prewarmFn
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, cand)
	}
	f.mu.Lock()
	c := cand
	c.SignedOffer = nil
	f.pooled[strings.ToLower(cand.Model)] = c
	f.mu.Unlock()
	return nil
}

func (f *fakePrewarmPoolRunner) ReapExpired(ctx context.Context) error {
	f.mu.Lock()
	f.reaps++
	fn := f.reapFn
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx)
	}
	return nil
}

func TestServerPrewarmerLifecycleCapsAndFailover(t *testing.T) {
	miner1Addr, miner1Pub := syntheticSS58(t, 42, 181)
	miner2Addr, miner2Pub := syntheticSS58(t, 42, 182)

	offerSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"offer":          map[string]any{"model": "qwen/qwen3-14b", "minEscrow": "5000000000000000000"},
			"minerSignature": "0x01",
		})
	}))
	defer offerSrv.Close()

	baseCfg := func() Config {
		cfg := testBridgeConfig(t, "", "", nil, nil)
		cfg.Picker.Enabled = boolPtr(false)
		cfg.Catalog.Enabled = boolPtr(false)
		cfg.StaticMiners = []StaticMinerConfig{
			{Miner: miner1Addr, Endpoint: offerSrv.URL, Models: []string{"qwen/qwen3-14b"}},
			{Miner: miner2Addr, Endpoint: offerSrv.URL, Models: []string{"qwen/qwen3-14b"}},
		}
		cfg.Session.Pool.Enabled = true
		cfg.Session.Pool.PrewarmIntervalSeconds = 60
		cfg.Session.Pool.PrewarmMaxOpensPerHour = 2
		cfg.ApplyDefaults()
		return cfg
	}

	// 1) Prewarm tick behavior: skips busy queue, skips warm model, enforces cap,
	//    fails over on failover error, stops on non-failover error without marking bad.
	cfg := baseCfg()
	cfg.Session.Pool.PrewarmModels = nil // drive ticks deterministically
	pool := &fakePrewarmPoolRunner{
		fakePoolRunner: &fakePoolRunner{
			pooled:  make(map[string]Candidate),
			handler: func(_ context.Context, _ SessionRequest) (SessionResult, error) { return SessionResult{}, nil },
		},
	}
	srv, err := NewServer(cfg, pool, NewSafeHTTPClient(5*time.Second, true), nil)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	srv.cfg.Session.Pool.PrewarmModels = []string{"Qwen/Qwen3-14B", "qwen/qwen3-14b"}
	cur := time.Date(2026, 12, 27, 8, 0, 0, 0, time.UTC)
	srv.prewarmNow = func() time.Time { return cur }

	// Busy queue skips both reaping and prewarming.
	rel, err := srv.queue.Acquire(context.Background())
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	srv.prewarmTick(context.Background(), pool)
	rel()
	if pool.reaps != 0 || len(pool.prewarms) != 0 {
		t.Fatalf("expected busy queue to skip tick, reaps=%d prewarms=%d", pool.reaps, len(pool.prewarms))
	}

	// Cold model opens once; duplicate model entry in PrewarmModels is deduplicated.
	srv.prewarmTick(context.Background(), pool)
	if pool.reaps != 1 || len(pool.prewarms) != 1 {
		t.Fatalf("expected 1 reap and 1 prewarm, got reaps=%d prewarms=%d", pool.reaps, len(pool.prewarms))
	}

	// Already-warm model skips prewarming (still reaps).
	srv.prewarmTick(context.Background(), pool)
	if pool.reaps != 2 || len(pool.prewarms) != 1 {
		t.Fatalf("expected warm model to skip prewarm, got reaps=%d prewarms=%d", pool.reaps, len(pool.prewarms))
	}

	// Evict and test non-failover error stops candidate loop without marking bad.
	_ = pool.Evict(context.Background(), "qwen/qwen3-14b", pool.prewarms[0].Miner)
	pool.prewarmFn = func(_ context.Context, _ Candidate) error {
		return &SessionError{Code: "fee_too_high", Message: "fee spike", HTTPStatus: http.StatusServiceUnavailable, FailoverMiner: false}
	}
	srv.prewarmTick(context.Background(), pool)
	if len(pool.prewarms) != 2 {
		t.Fatalf("expected non-failover error to stop trying further candidates, got %d total prewarms", len(pool.prewarms))
	}
	if srv.selector.isBad(miner1Pub) || srv.selector.isBad(miner2Pub) {
		t.Fatalf("non-failover error must not mark miner bad")
	}

	// Hourly cap (2 opens in sliding 1h window) blocks further opens until window advances.
	pool.prewarmFn = nil
	srv.prewarmTick(context.Background(), pool)
	if len(pool.prewarms) != 2 {
		t.Fatalf("expected hourly cap to block 3rd open, got %d", len(pool.prewarms))
	}

	// Advance past 1h window; first candidate fails with failover error, second succeeds.
	cur = cur.Add(61 * time.Minute)
	var firstFailed atomic.Bool
	var failedPub [32]byte
	pool.prewarmFn = func(_ context.Context, cand Candidate) error {
		if firstFailed.CompareAndSwap(false, true) {
			failedPub = cand.Pubkey
			return &SessionError{Code: "turn_failed", Message: "miner down", HTTPStatus: http.StatusBadGateway, FailoverMiner: true}
		}
		pool.mu.Lock()
		pool.pooled[strings.ToLower(cand.Model)] = cand
		pool.mu.Unlock()
		return nil
	}
	srv.prewarmTick(context.Background(), pool)
	if len(pool.prewarms) != 4 {
		t.Fatalf("expected failover to second candidate (4 total prewarms), got %d", len(pool.prewarms))
	}
	if !srv.selector.isBad(failedPub) {
		t.Fatalf("expected failing candidate to be marked bad")
	}
	if _, ok := pool.LookupPooled("qwen/qwen3-14b"); !ok {
		t.Fatalf("expected second candidate to be active after failover")
	}

	// 2) Startup goroutine launches when PrewarmModels is configured and closes cleanly (idempotent).
	startupCfg := baseCfg()
	startupCfg.Session.Pool.PrewarmModels = []string{"Qwen/Qwen3-14B"}
	startupDone := make(chan struct{}, 1)
	startupPool := &fakePrewarmPoolRunner{
		fakePoolRunner: &fakePoolRunner{
			pooled:  make(map[string]Candidate),
			handler: func(_ context.Context, _ SessionRequest) (SessionResult, error) { return SessionResult{}, nil },
		},
		prewarmFn: func(_ context.Context, cand Candidate) error {
			select {
			case startupDone <- struct{}{}:
			default:
			}
			return nil
		},
	}
	startupSrv, err := NewServer(startupCfg, startupPool, NewSafeHTTPClient(5*time.Second, true), nil)
	if err != nil {
		t.Fatalf("NewServer startup: %v", err)
	}
	select {
	case <-startupDone:
	case <-time.After(5 * time.Second):
		t.Fatalf("expected startup prewarmer to run initial tick")
	}
	if err := startupSrv.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := startupSrv.Close(context.Background()); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	if !startupPool.closed {
		t.Fatalf("expected pool closed on Server.Close")
	}

	// 3) Close before initial delay cancels goroutine without running prewarm.
	cancelPool := &fakePrewarmPoolRunner{
		fakePoolRunner: &fakePoolRunner{
			pooled:  make(map[string]Candidate),
			handler: func(_ context.Context, _ SessionRequest) (SessionResult, error) { return SessionResult{}, nil },
		},
	}
	cancelSrv, err := NewServer(startupCfg, cancelPool, NewSafeHTTPClient(5*time.Second, true), nil)
	if err != nil {
		t.Fatalf("NewServer cancel: %v", err)
	}
	if err := cancelSrv.Close(context.Background()); err != nil {
		t.Fatalf("Close cancelSrv: %v", err)
	}
	if cancelPool.reaps != 0 || len(cancelPool.prewarms) != 0 {
		t.Fatalf("expected Close before delay to prevent prewarm tick, reaps=%d prewarms=%d", cancelPool.reaps, len(cancelPool.prewarms))
	}
}

func TestConfigBridgeTelemetryURLValidation(t *testing.T) {
	b := DefaultConfig()
	b.APIKey, b.Wallet, b.Runner.AllowLoopbackMiners = "k", WalletConfig{URI: "//Alice"}, false
	b.ApplyDefaults()
	m := b
	m.BridgeTelemetryURL = "http://127.0.0.1:8445/x"
	if e := m.Validate(); e == nil || !strings.Contains(e.Error(), "bridge_proof_secret") {
		t.Fatalf("secret: %v", e)
	}
	for _, u := range []string{"http://10.0.0.5:8445/x", "http://c.invalid/x", "https://u:p@c.invalid/x", "https://c.invalid/x#f"} {
		c := b
		c.BridgeProofSecret, c.BridgeTelemetryURL = "s", u
		if e := c.Validate(); e == nil || !strings.Contains(e.Error(), "bridge_telemetry_url") {
			t.Fatalf("bad=%q: %v", u, e)
		}
	}
	for _, u := range []string{"http://127.0.0.1:8445/x", "http://localhost:8445/x", "http://[::1]:8445/x", "https://c.invalid/x"} {
		c := b
		c.BridgeProofSecret, c.BridgeTelemetryURL = "s", u
		if e := c.Validate(); e != nil {
			t.Fatalf("good=%q: %v", u, e)
		}
	}
}

func TestServerAsyncBridgeTelemetryAndDrainOnClose(t *testing.T) {
	if got := DeterministicBridgeTelemetryID("0xch_golden_v1", "0xtx_golden_v1"); got != "bridge:73fbacfdbe668473a0d981f3e4f1cbcd" {
		t.Fatalf("golden: %q", got)
	}
	mA, mP := syntheticSS58(t, 42, 91)
	oSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"offer": map[string]any{"model": "qwen/qwen3-14b", "minEscrow": "5000000000000000000"}, "minerSignature": "0x01"})
	}))
	defer oSrv.Close()

	var (
		mu         sync.Mutex
		got        []bridgeTelemetryEvent
		ua, authH  string
		ret1, rep1 atomic.Bool
	)
	gate := make(chan struct{})
	tSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-gate
		if ret1.CompareAndSwap(false, true) {
			w.WriteHeader(503)
			return
		}
		var ev bridgeTelemetryEvent
		if r.Method != "POST" || json.NewDecoder(r.Body).Decode(&ev) != nil {
			w.WriteHeader(400)
			return
		}
		mu.Lock()
		got, ua, authH = append(got, ev), r.Header.Get("User-Agent"), r.Header.Get("Authorization")
		mu.Unlock()
		if rep1.CompareAndSwap(false, true) {
			w.WriteHeader(409)
			_, _ = w.Write([]byte(`{"error":{"code":"proof_replayed"}}`))
			return
		}
		_, _ = w.Write([]byte(`{"active_bridge":true}`))
	}))
	defer tSrv.Close()

	cfg := testBridgeConfig(t, "", "", nil, nil)
	cfg.StaticMiners = []StaticMinerConfig{{Miner: mA, Endpoint: oSrv.URL, Models: []string{"qwen/qwen3-14b"}}}
	cfg.BridgeProofSecret, cfg.BridgeTelemetryToken, cfg.BridgeTelemetryURL = "s", "tok", tSrv.URL+"/x"
	var seq atomic.Int32
	srv, err := NewServer(cfg, &fakeRunner{handler: func(_ context.Context, _ SessionRequest) (SessionResult, error) {
		n := seq.Add(1)
		return SessionResult{Reply: "ok", FinishReason: "stop", PromptTokens: 8, CompletionTokens: 4, ChannelID: fmt.Sprintf("0x%064x", n), SettleTx: fmt.Sprintf("0x%064x", 99+n), FlopGN: 77.5}, nil
	}}, NewSafeHTTPClient(5*time.Second, true), nil)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"Qwen/Qwen3-14B","messages":[{"role":"user","content":"hi"}]}`))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Authorization", "Bearer bridge-test-secret")
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, r)
		if rec.Code != 200 || rec.Header().Get(BridgeProofHeader) == "" {
			t.Fatalf("t%d=%d", i, rec.Code)
		}
	}
	close(gate)
	cctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := srv.Close(cctx); err != nil {
		t.Fatal(err)
	}
	_ = srv.Close(cctx)
	srv.enqueueBridgeTelemetry(bridgeTelemetryEvent{RequestID: "late", Proof: "x", Model: "qwen/qwen3-14b"})

	mu.Lock()
	evs := append([]bridgeTelemetryEvent(nil), got...)
	mu.Unlock()
	if len(evs) != 3 || ua != FlopBridgeUserAgent || authH != "Bearer tok" || srv.telemetryDropped.Load() != 0 {
		t.Fatalf("d=%d/%q/%q/%d", len(evs), ua, authH, srv.telemetryDropped.Load())
	}
	for i, ev := range evs {
		parts := strings.Split(ev.Proof, ".")
		if ev.Model != "qwen/qwen3-14b" || ev.RequestID == "" || len(parts) != 2 {
			t.Fatalf("ev[%d]=%+v", i, ev)
		}
		mac := hmac.New(sha256.New, []byte("s"))
		_, _ = mac.Write([]byte(parts[0]))
		raw, err := base64.RawURLEncoding.DecodeString(parts[0])
		var p BridgeProofPayload
		if parts[1] != hex.EncodeToString(mac.Sum(nil)) || err != nil || json.Unmarshal(raw, &p) != nil || p.MinerSS58 != mA || p.PubkeyHex != hex.EncodeToString(mP[:]) || p.FlopGN != 77.5 {
			t.Fatalf("bad[%d]=%+v", i, p)
		}
	}

	blk := make(chan struct{})
	stall := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) { <-blk }))
	defer func() { close(blk); stall.Close() }()
	scfg := cfg
	scfg.BridgeTelemetryURL = stall.URL + "/x"
	ssrv, _ := NewServer(scfg, &fakeRunner{handler: func(_ context.Context, _ SessionRequest) (SessionResult, error) { return SessionResult{}, nil }}, NewSafeHTTPClient(5*time.Second, true), nil)
	ssrv.enqueueBridgeTelemetry(bridgeTelemetryEvent{RequestID: "s1", Proof: "p", Model: "q"})
	sCtx, sCancel := context.WithTimeout(context.Background(), 5*time.Millisecond)
	defer sCancel()
	t0 := time.Now()
	if _ = ssrv.Close(sCtx); time.Since(t0) > time.Second {
		t.Fatalf("slow: %s", time.Since(t0))
	}
}

func TestPoolRunnerEvictsActiveOnSessionClosedBelowMaxTurns(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "offer_bounded_worker.mjs")
	src := `import readline from "node:readline";
let turns = 0;
const rl = readline.createInterface({ input: process.stdin, crlfDelay: Infinity });
rl.on("line", (line) => {
  const m = JSON.parse(line);
  if (m.op === "init") {
    process.stdout.write(JSON.stringify({ id: m.id, ok: true }) + "\n");
  } else if (m.op === "turn") {
    turns += 1;
    const closed = turns >= 3;
    process.stdout.write(JSON.stringify({ id: m.id, ok: true, reply: "ok", reused: turns > 1, session_turns: turns, session_closed: closed, pool_active_sessions: closed ? 0 : 1 }) + "\n");
    if (closed) turns = 0;
  } else if (m.op === "prewarm") {
    process.stdout.write(JSON.stringify({ id: m.id, ok: true, reused: false, session_turns: 1, session_closed: true, pool_active_sessions: 0 }) + "\n");
  } else if (m.op === "shutdown") {
    process.stdout.write(JSON.stringify({ id: m.id, ok: true, pool_active_sessions: 0 }) + "\n");
    process.exit(0);
  }
});`
	if err := os.WriteFile(script, []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := testBridgeConfig(t, "", "", nil, nil)
	cfg.Session.Pool.Enabled = true
	cfg.Session.Pool.ScriptPath = script
	cfg.Session.Pool.JournalDir = filepath.Join(dir, "journal")
	cfg.Session.Pool.MaxTurnsPerSession = 20
	cfg.ApplyDefaults()

	pr, err := NewPoolRunner(cfg)
	if err != nil {
		t.Fatalf("NewPoolRunner: %v", err)
	}
	defer func() {
		cctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = pr.Close(cctx)
	}()

	cand := Candidate{Miner: "miner-ds", Endpoint: "https://miner.example.invalid", Model: "deepseek-ai/deepseek-v4.1-flash-1017", EffectiveEscrowFLOP: 5, MaxTokens: 128}
	req := SessionRequest{Candidate: cand, Chat: ChatTurnPayload{Messages: []map[string]any{{"role": "user", "content": "hi"}}}}

	for i := 1; i <= 2; i++ {
		if _, err := pr.RunDirectSession(context.Background(), req); err != nil {
			t.Fatalf("turn %d: %v", i, err)
		}
		if _, ok := pr.LookupPooled(cand.Model); !ok || pr.ActiveSessions() != 1 {
			t.Fatalf("turn %d expected active pooled session", i)
		}
	}
	if _, err := pr.RunDirectSession(context.Background(), req); err != nil {
		t.Fatalf("turn 3: %v", err)
	}
	if _, ok := pr.LookupPooled(cand.Model); ok || pr.ActiveSessions() != 0 {
		t.Fatalf("expected session_closed=true at turn 3 (<20) to evict active session")
	}
	if err := pr.Prewarm(context.Background(), cand); err != nil {
		t.Fatalf("prewarm: %v", err)
	}
	if _, ok := pr.LookupPooled(cand.Model); ok || pr.ActiveSessions() != 0 {
		t.Fatalf("expected prewarm session_closed=true to drop active session")
	}
}

func TestWalletQueueWithConcurrencyAndTryAcquire(t *testing.T) {
	q := NewWalletQueueWithConcurrency(3, 6)
	if q.MaxConcurrency() != 3 {
		t.Fatalf("expected MaxConcurrency=3, got %d", q.MaxConcurrency())
	}

	// TryAcquire succeeds only when Depth == 0.
	tryRel, ok := q.TryAcquire()
	if !ok || tryRel == nil {
		t.Fatalf("expected TryAcquire to succeed when idle")
	}
	if _, ok := q.TryAcquire(); ok {
		t.Fatalf("expected second TryAcquire to fail while depth=%d", q.Depth())
	}
	tryRel()
	if q.Depth() != 0 {
		t.Fatalf("expected depth 0 after TryAcquire release, got %d", q.Depth())
	}

	// 3 concurrent Acquire calls succeed immediately without blocking.
	rels := make([]func(), 3)
	for i := 0; i < 3; i++ {
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		rel, err := q.Acquire(ctx)
		cancel()
		if err != nil {
			t.Fatalf("Acquire %d: %v", i+1, err)
		}
		rels[i] = rel
	}
	if q.Depth() != 3 {
		t.Fatalf("expected depth 3 with 3 active slots, got %d", q.Depth())
	}
	if _, ok := q.TryAcquire(); ok {
		t.Fatalf("expected TryAcquire to fail while live requests are active")
	}

	// Callers 4..6 queue cleanly up to maxDepth=6.
	queuedRels := make(chan func(), 3)
	for i := 0; i < 3; i++ {
		go func() {
			rel, err := q.Acquire(context.Background())
			if err == nil {
				queuedRels <- rel
			}
		}()
	}
	deadline := time.Now().Add(2 * time.Second)
	for q.Depth() < 6 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if q.Depth() != 6 {
		t.Fatalf("expected depth 6 (3 active + 3 queued), got %d", q.Depth())
	}

	// 7th caller is rejected immediately with ErrQueueFull.
	if _, err := q.Acquire(context.Background()); !errors.Is(err, ErrQueueFull) {
		t.Fatalf("expected 7th Acquire to fail with ErrQueueFull, got %v", err)
	}

	// Release active callers so queued callers acquire and release cleanly.
	for _, rel := range rels {
		rel()
	}
	for i := 0; i < 3; i++ {
		select {
		case qRel := <-queuedRels:
			qRel()
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for queued caller %d", i+1)
		}
	}
	if q.Depth() != 0 {
		t.Fatalf("expected depth 0 after draining all 6 callers, got %d", q.Depth())
	}

	// Race TryAcquire against concurrent Acquire/release bursts and verify depth never leaks or goes negative.
	var wg sync.WaitGroup
	for g := 0; g < 6; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for iter := 0; iter < 100; iter++ {
				if id%2 == 0 {
					if rel, ok := q.TryAcquire(); ok {
						if d := q.Depth(); d < 1 {
							t.Errorf("TryAcquire observed invalid depth %d", d)
						}
						rel()
					}
				} else {
					if rel, err := q.Acquire(context.Background()); err == nil {
						if d := q.Depth(); d < 1 {
							t.Errorf("Acquire observed invalid depth %d", d)
						}
						rel()
					}
				}
			}
		}(g)
	}
	wg.Wait()
	if q.Depth() != 0 {
		t.Fatalf("expected depth 0 after concurrent Acquire/TryAcquire stress, got %d", q.Depth())
	}
}

func TestServerPoolRunnerConcurrentSameModelSpreadsMinersAndFallsBackSingleMiner(t *testing.T) {
	minerA, pubA := syntheticSS58(t, 42, 201)
	minerB, pubB := syntheticSS58(t, 42, 202)

	offerSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"offer": map[string]any{
				"model":     "qwen/qwen3-32b-fp8",
				"minEscrow": "5000000000000000000",
				"maxTokens": 4096,
			},
			"minerSignature": "0x01",
		})
	}))
	defer offerSrv.Close()

	var singleMinerMode atomic.Bool
	catalogSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		miners := []map[string]any{
			{
				"account":     minerA,
				"status":      "ok",
				"active":      true,
				"keyBinding":  map[string]any{"status": "bound"},
				"model":       "qwen/qwen3-32b-fp8",
				"minEscrow":   "5000000000000000000",
				"uptime":      map[string]any{"ready24h": 1.0},
				"reliability": map[string]any{"settled": 200, "slashes": 0},
				"endpoints":   []map[string]any{{"origin": offerSrv.URL, "status": "ok"}},
			},
		}
		if !singleMinerMode.Load() {
			miners = append(miners, map[string]any{
				"account":     minerB,
				"status":      "ok",
				"active":      true,
				"keyBinding":  map[string]any{"status": "bound"},
				"model":       "qwen/qwen3-32b-fp8",
				"minEscrow":   "5000000000000000000",
				"uptime":      map[string]any{"ready24h": 0.99},
				"reliability": map[string]any{"settled": 150, "slashes": 0},
				"endpoints":   []map[string]any{{"origin": offerSrv.URL, "status": "ok"}},
			})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"miners": miners})
	}))
	defer catalogSrv.Close()

	dir := t.TempDir()
	script := filepath.Join(dir, "concurrent_mock_pool_worker.mjs")
	// Concurrent NDJSON worker:
	// - "spread-hold" on minerA blocks until a concurrent turn on minerB arrives (proving true parallelism!).
	// - per-slot lock serializes concurrent turns routed to the SAME miner (single-miner fallback).
	// - "trigger-busy" emits code:"server_busy" (HTTP 429, FailoverMiner:false).
	src := `import readline from "node:readline";
const minerA = ` + fmt.Sprintf("%q", minerA) + `;
const minerB = ` + fmt.Sprintf("%q", minerB) + `;
let releaseSpreadA = null;
let sawSpreadB = false;
const slotLocks = new Map();

async function withSlot(key, fn) {
  const prev = slotLocks.get(key) ?? Promise.resolve();
  let rel;
  const next = new Promise((r) => { rel = r; });
  const tail = prev.then(() => next);
  slotLocks.set(key, tail);
  await prev;
  try { return await fn(); }
  finally {
    rel();
    if (slotLocks.get(key) === tail) slotLocks.delete(key);
  }
}

const rl = readline.createInterface({ input: process.stdin, crlfDelay: Infinity });
rl.on("line", (line) => {
  const m = JSON.parse(line);
  if (m.op === "init") {
    process.stdout.write(JSON.stringify({ id: m.id, ok: true }) + "\n");
    return;
  }
  if (m.op === "shutdown") {
    process.stdout.write(JSON.stringify({ id: m.id, ok: true, pool_active_sessions: 0 }) + "\n");
    process.exit(0);
    return;
  }
  if (m.op === "evict") {
    process.stdout.write(JSON.stringify({ id: m.id, ok: true, evicted: true, pool_active_sessions: 1 }) + "\n");
    return;
  }
  if (m.op === "turn") {
    const prompt = m.chat?.messages?.[0]?.content ?? "";
    if (prompt === "trigger-busy") {
      process.stdout.write(JSON.stringify({
        id: m.id, ok: false, code: "server_busy", message: "all pooled FLOP session slots are busy", failoverMiner: false,
      }) + "\n");
      return;
    }
    const key = m.model + "\n" + m.miner;
    withSlot(key, async () => {
      if (prompt === "spread-hold" && m.miner === minerA) {
        if (!sawSpreadB) {
          await new Promise((res) => { releaseSpreadA = res; });
        }
      } else if (prompt === "spread-peer" && m.miner === minerB) {
        sawSpreadB = true;
        if (releaseSpreadA) {
          const r = releaseSpreadA;
          releaseSpreadA = null;
          r();
        }
      } else if (prompt === "single-hold") {
        await new Promise((r) => setTimeout(r, 60));
      }
      process.stdout.write(JSON.stringify({
        id: m.id,
        ok: true,
        reply: "miner:" + m.miner,
        finish_reason: "stop",
        prompt_tokens: 10,
        completion_tokens: 5,
        session_turns: 1,
        pool_active_sessions: 1,
      }) + "\n");
    });
  }
});`
	if err := os.WriteFile(script, []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := testBridgeConfig(t, "", catalogSrv.URL, nil, nil)
	cfg.Picker.Enabled = boolPtr(false)
	cfg.Catalog.PickURL = ""
	cfg.Catalog.CacheTTLSeconds = 1
	cfg.Session.MaxQueueDepth = 6
	cfg.Session.Pool.Enabled = true
	cfg.Session.Pool.MaxSessions = 3
	cfg.Session.Pool.MaxConcurrency = 3
	cfg.Session.Pool.ScriptPath = script
	cfg.Session.Pool.JournalDir = filepath.Join(dir, "journal")
	cfg.ApplyDefaults()

	srv, err := NewServer(cfg, nil, NewSafeHTTPClient(5*time.Second, true), nil)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	defer func() {
		cctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = srv.Close(cctx)
	}()

	// Verify /healthz exposes max_concurrency=3.
	hRec := httptest.NewRecorder()
	srv.ServeHTTP(hRec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	var hz map[string]any
	if err := json.Unmarshal(hRec.Body.Bytes(), &hz); err != nil {
		t.Fatalf("unmarshal healthz: %v", err)
	}
	if hz["max_concurrency"] != float64(3) {
		t.Fatalf("expected /healthz max_concurrency=3, got %v", hz["max_concurrency"])
	}

	doChat := func(prompt string) (int, string) {
		body := fmt.Sprintf(`{"model":"Qwen/Qwen3-32B-FP8","messages":[{"role":"user","content":%q}]}`, prompt)
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+cfg.APIKey)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec.Code, rec.Body.String()
	}

	// Warm minerA first so minerA is tracked in PoolRunner.active.
	codeWarm, bodyWarm := doChat("warm")
	if codeWarm != http.StatusOK || !strings.Contains(bodyWarm, "miner:"+minerA) {
		t.Fatalf("expected initial warm turn on minerA, code=%d body=%s", codeWarm, bodyWarm)
	}

	// 1) Multi-miner concurrency: Request 1 reuses warm minerA and blocks until Request 2
	//    skips busy minerA (via LookupPooled + BusyMiners) and runs concurrently on minerB!
	type chatOut struct {
		code int
		body string
	}
	res1Ch := make(chan chatOut, 1)
	res2Ch := make(chan chatOut, 1)
	go func() {
		c, b := doChat("spread-hold")
		res1Ch <- chatOut{c, b}
	}()
	// Wait until minerA is marked busy in PoolRunner.
	pr := srv.runner.(*PoolRunner)
	deadline := time.Now().Add(2 * time.Second)
	for len(pr.BusyMiners("qwen/qwen3-32b-fp8")) == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	go func() {
		c, b := doChat("spread-peer")
		res2Ch <- chatOut{c, b}
	}()

	var out1, out2 chatOut
	select {
	case out1 = <-res1Ch:
	case <-time.After(4 * time.Second):
		t.Fatalf("timed out waiting for concurrent Request 1 on minerA (Request 2 did not run concurrently on minerB)")
	}
	select {
	case out2 = <-res2Ch:
	case <-time.After(4 * time.Second):
		t.Fatalf("timed out waiting for concurrent Request 2 on minerB")
	}
	if out1.code != http.StatusOK || !strings.Contains(out1.body, "miner:"+minerA) {
		t.Fatalf("Request 1 unexpected status=%d body=%s", out1.code, out1.body)
	}
	if out2.code != http.StatusOK || !strings.Contains(out2.body, "miner:"+minerB) {
		t.Fatalf("Request 2 expected routing to minerB, got status=%d body=%s", out2.code, out2.body)
	}

	// 2) server_busy returns HTTP 429 without marking miner bad or evicting active sessions.
	busyCode, busyBody := doChat("trigger-busy")
	if busyCode != http.StatusTooManyRequests || !strings.Contains(busyBody, `"code":"server_busy"`) {
		t.Fatalf("expected 429 server_busy, got code=%d body=%s", busyCode, busyBody)
	}
	if srv.selector.isBad(pubA) || srv.selector.isBad(pubB) {
		t.Fatalf("server_busy must not mark miners bad")
	}
	if pr.ActiveSessions() != 2 {
		t.Fatalf("server_busy must not evict active sessions, got %d", pr.ActiveSessions())
	}

	// 3) Single-miner fallback: evict minerB and switch catalog to ONLY minerA.
	//    While Request 1 holds minerA, Request 2 falls back to minerA instead of 503 no_healthy_miners.
	_ = pr.Evict(context.Background(), "qwen/qwen3-32b-fp8", minerB)
	singleMinerMode.Store(true)
	futureNow := time.Now().Add(5 * time.Minute)
	srv.selector.mu.Lock()
	srv.selector.now = func() time.Time { return futureNow }
	srv.selector.mu.Unlock()

	s1Ch := make(chan chatOut, 1)
	s2Ch := make(chan chatOut, 1)
	go func() {
		c, b := doChat("single-hold")
		s1Ch <- chatOut{c, b}
	}()
	deadline = time.Now().Add(2 * time.Second)
	for len(pr.BusyMiners("qwen/qwen3-32b-fp8")) == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	go func() {
		c, b := doChat("single-follow")
		s2Ch <- chatOut{c, b}
	}()
	s1 := <-s1Ch
	s2 := <-s2Ch
	if s1.code != http.StatusOK || !strings.Contains(s1.body, "miner:"+minerA) {
		t.Fatalf("single-miner Request 1 failed: code=%d body=%s", s1.code, s1.body)
	}
	if s2.code != http.StatusOK || !strings.Contains(s2.body, "miner:"+minerA) {
		t.Fatalf("single-miner fallback Request 2 expected 200 on minerA, got code=%d body=%s", s2.code, s2.body)
	}
}

func TestPoolRunnerDelayedStatusReconciliationPreservesNewerSessions(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "delayed_status_worker.mjs")
	// Worker captures an older snapshot when op:"status" arrives, blocks until
	// concurrent turns finish in Go, and then emits the stale status snapshot.
	src := `import readline from "node:readline";
let releaseStatus = null;
let statusPending = false;
let completedTurnsWhileStatusHeld = 0;
const rl = readline.createInterface({ input: process.stdin, crlfDelay: Infinity });
rl.on("line", (line) => {
  const m = JSON.parse(line);
  if (m.op === "init") {
    process.stdout.write(JSON.stringify({ id: m.id, ok: true }) + "\n");
    return;
  }
  if (m.op === "shutdown") {
    process.stdout.write(JSON.stringify({ id: m.id, ok: true, pool_active_sessions: 0 }) + "\n");
    process.exit(0);
    return;
  }
  if (m.op === "status") {
    statusPending = true;
    // Older pre-turn snapshot: miner-bumped had turns=1, miner-new & miner-stale absent.
    const staleSessions = [{ model: "qwen/qwen3-14b", miner: "miner-bumped", turns: 1, last_used_at: 1000 }];
    (async () => {
      await new Promise((res) => { releaseStatus = res; });
      // Wait briefly so Go finishes recording both turn completions before receiving delayed status.
      await new Promise((r) => setTimeout(r, 25));
      process.stdout.write(JSON.stringify({ id: m.id, ok: true, pool_active_sessions: 1, sessions: staleSessions }) + "\n");
    })();
    return;
  }
  if (m.op === "turn") {
    const turns = m.miner === "miner-bumped" ? 4 : 1;
    process.stdout.write(JSON.stringify({
      id: m.id, ok: true, reply: "ok", finish_reason: "stop", prompt_tokens: 4, completion_tokens: 2,
      session_turns: turns, pool_active_sessions: 2,
    }) + "\n");
    if (statusPending) {
      completedTurnsWhileStatusHeld += 1;
      if (completedTurnsWhileStatusHeld >= 2 && releaseStatus) {
        const r = releaseStatus;
        releaseStatus = null;
        r();
      }
    }
  }
});`
	if err := os.WriteFile(script, []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := testBridgeConfig(t, "", "", nil, nil)
	cfg.Session.Pool.Enabled = true
	cfg.Session.Pool.ScriptPath = script
	cfg.Session.Pool.JournalDir = filepath.Join(dir, "journal")
	cfg.ApplyDefaults()

	pr, err := NewPoolRunner(cfg)
	if err != nil {
		t.Fatalf("NewPoolRunner: %v", err)
	}
	defer func() {
		cctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = pr.Close(cctx)
	}()

	now := time.Now()
	staleCand := Candidate{Miner: "miner-stale", Endpoint: "https://stale.example.invalid", Model: "qwen/qwen3-8b", EffectiveEscrowFLOP: 5, MaxTokens: 64}
	bumpedCand := Candidate{Miner: "miner-bumped", Endpoint: "https://bumped.example.invalid", Model: "qwen/qwen3-14b", EffectiveEscrowFLOP: 5, MaxTokens: 64}
	newCand := Candidate{Miner: "miner-new", Endpoint: "https://new.example.invalid", Model: "qwen/qwen3-32b-fp8", EffectiveEscrowFLOP: 5, MaxTokens: 64}

	// Start worker with an initial turn on miner-bumped, plus seed a stale pre-snapshot entry.
	chat := ChatTurnPayload{Messages: []map[string]any{{"role": "user", "content": "hi"}}}
	if _, err := pr.RunDirectSession(context.Background(), SessionRequest{Candidate: bumpedCand, Chat: chat}); err != nil {
		t.Fatalf("initial turn: %v", err)
	}
	pr.setActive(poolKey(staleCand.Model, staleCand.Miner), trackedPooledSession{
		candidate: staleCand,
		turns:     1,
		lastUsed:  now,
	})

	reapErrCh := make(chan error, 1)
	go func() {
		reapErrCh <- pr.ReapExpired(context.Background())
	}()
	time.Sleep(20 * time.Millisecond)

	// While ReapExpired's op:"status" is in flight, complete a turn bumping miner-bumped to 4
	// and a turn opening brand-new miner-new.
	if _, err := pr.RunDirectSession(context.Background(), SessionRequest{Candidate: bumpedCand, Chat: chat}); err != nil {
		t.Fatalf("bumped turn: %v", err)
	}
	if _, err := pr.RunDirectSession(context.Background(), SessionRequest{Candidate: newCand, Chat: chat}); err != nil {
		t.Fatalf("new turn: %v", err)
	}

	if err := <-reapErrCh; err != nil {
		t.Fatalf("ReapExpired: %v", err)
	}

	// Stale pre-snapshot entry (not modified since snapSeq and absent from status) must be pruned.
	if _, ok := pr.LookupPooled(staleCand.Model); ok {
		t.Fatalf("expected pre-snapshot stale session to be pruned by ReapExpired")
	}
	// Newly opened session must NOT be deleted by the older status snapshot.
	if got, ok := pr.LookupPooled(newCand.Model); !ok || got.Miner != newCand.Miner {
		t.Fatalf("expected newer session %s preserved across delayed status reconciliation, ok=%v got=%+v", newCand.Miner, ok, got)
	}
	// Bumped turn count (4) must NOT be rolled back to stale snapshot's turns=1.
	pr.activeMu.Lock()
	bumpedEntry, hasBumped := pr.active[poolKey(bumpedCand.Model, bumpedCand.Miner)]
	pr.activeMu.Unlock()
	if !hasBumped || bumpedEntry.turns != 4 {
		t.Fatalf("expected bumped turns=4 preserved across delayed status reconciliation, got %+v (ok=%v)", bumpedEntry, hasBumped)
	}
}
