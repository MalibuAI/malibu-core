package ws

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	gobwas "github.com/gobwas/ws"
	"github.com/gobwas/ws/wsutil"

	"github.com/MalibuAI/malibu-core/node/internal/backend/llamaserver"
)

type fakeExecutor struct {
	fn func(ctx context.Context, req llamaserver.ChatRequest, onChunk func(llamaserver.StreamChunk) error) (*llamaserver.ChatResult, error)
}

func (f *fakeExecutor) ChatCompletion(ctx context.Context, req llamaserver.ChatRequest, onChunk func(llamaserver.StreamChunk) error) (*llamaserver.ChatResult, error) {
	return f.fn(ctx, req, onChunk)
}

func TestClientHandshakeInferenceCancelPreflightAndHeartbeat(t *testing.T) {
	var (
		mu             sync.Mutex
		gotAuth        string
		gotHello       Hello
		gotState       StateUpdate
		gotHeartbeat   bool
		gotChunks      []InferenceResponseChunk
		gotEndStream   InferenceResponseEnd
		gotEndCancel   InferenceResponseEnd
		gotPreflightOK PreflightAck
		gotPreflightNo PreflightAck
	)

	testDone := make(chan struct{})
	var testErr atomic.Value

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		gotAuth = r.Header.Get("Authorization")
		mu.Unlock()

		conn, _, _, err := gobwas.UpgradeHTTP(r, w)
		if err != nil {
			testErr.Store(err)
			return
		}
		defer conn.Close()

		// 1. Read hello
		raw, err := wsutil.ReadClientText(conn)
		if err != nil {
			testErr.Store(err)
			return
		}
		var hello Hello
		if err := json.Unmarshal(raw, &hello); err != nil {
			testErr.Store(err)
			return
		}
		mu.Lock()
		gotHello = hello
		mu.Unlock()

		// 2. Send hello_ack
		ackRaw, _ := json.Marshal(HelloAck{
			Type:               "hello_ack",
			CoordinatorVersion: 1,
			AssignedID:         "sess-001",
			HeartbeatIntervalS: 1,
			AuthState:          "bearer_validated",
		})
		_ = wsutil.WriteServerText(conn, ackRaw)

		// 3. Read state_update
		raw, err = wsutil.ReadClientText(conn)
		if err != nil {
			testErr.Store(err)
			return
		}
		var st StateUpdate
		_ = json.Unmarshal(raw, &st)
		mu.Lock()
		gotState = st
		mu.Unlock()

		// 4. Send preflight (accepted) and preflight (context exceeded)
		p1, _ := json.Marshal(PreflightRequest{Type: "preflight", RequestID: "pre-1", EstimatedTokens: 1024})
		_ = wsutil.WriteServerText(conn, p1)
		p2, _ := json.Marshal(PreflightRequest{Type: "preflight", RequestID: "pre-2", EstimatedTokens: 999999})
		_ = wsutil.WriteServerText(conn, p2)

		// 5. Send streaming inference_request
		infReq, _ := json.Marshal(InferenceRequest{
			Type:      "inference_request",
			RequestID: "req-stream-1",
			Stream:    true,
			Body:      `{"model":"qwen","messages":[{"role":"user","content":"hi"}]}`,
		})
		_ = wsutil.WriteServerText(conn, infReq)

		// 6. Send cancellable inference_request + cancel_request
		infCancel, _ := json.Marshal(InferenceRequest{
			Type:      "inference_request",
			RequestID: "req-cancel-1",
			Stream:    true,
			Body:      `{"model":"qwen","messages":[{"role":"user","content":"cancel me"}]}`,
		})
		_ = wsutil.WriteServerText(conn, infCancel)
		time.Sleep(30 * time.Millisecond)
		cancelFrame, _ := json.Marshal(CancelRequest{
			Type:      "cancel_request",
			RequestID: "req-cancel-1",
			Reason:    "buyer_disconnected",
		})
		_ = wsutil.WriteServerText(conn, cancelFrame)

		// Read until we have both inference_response_end frames, both preflights, and at least one heartbeat.
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
			msg, op, err := wsutil.ReadClientData(conn)
			if err != nil {
				return
			}
			if op != gobwas.OpText {
				continue
			}
			var head struct {
				Type string `json:"type"`
			}
			_ = json.Unmarshal(msg, &head)
			mu.Lock()
			switch head.Type {
			case "heartbeat":
				gotHeartbeat = true
			case "preflight_ack":
				var pa PreflightAck
				_ = json.Unmarshal(msg, &pa)
				if pa.RequestID == "pre-1" {
					gotPreflightOK = pa
				} else if pa.RequestID == "pre-2" {
					gotPreflightNo = pa
				}
			case "inference_response_chunk":
				var ch InferenceResponseChunk
				_ = json.Unmarshal(msg, &ch)
				if ch.RequestID == "req-stream-1" {
					gotChunks = append(gotChunks, ch)
				}
			case "inference_response_end":
				var end InferenceResponseEnd
				_ = json.Unmarshal(msg, &end)
				if end.RequestID == "req-stream-1" {
					gotEndStream = end
				} else if end.RequestID == "req-cancel-1" {
					gotEndCancel = end
				}
			}
			done := gotHeartbeat && gotPreflightOK.RequestID != "" && gotPreflightNo.RequestID != "" && gotEndStream.RequestID != "" && gotEndCancel.RequestID != ""
			mu.Unlock()
			if done {
				close(testDone)
				return
			}
		}
	}))
	defer srv.Close()

	exec := &fakeExecutor{
		fn: func(ctx context.Context, req llamaserver.ChatRequest, onChunk func(llamaserver.StreamChunk) error) (*llamaserver.ChatResult, error) {
			if strings.Contains(string(req.Body), "cancel me") {
				<-ctx.Done()
				return nil, ctx.Err()
			}
			if err := onChunk(llamaserver.StreamChunk{Data: "data: {\"delta\":\"hello\"}\n\n"}); err != nil {
				return nil, err
			}
			return &llamaserver.ChatResult{
				Usage: llamaserver.Usage{
					PromptTokens:       12,
					CompletionTokens:   4,
					TotalTokens:        16,
					CachedPromptTokens: 8,
				},
				FinishReason: "stop",
				TPS:          91.2,
			}, nil
		},
	}

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	client, err := NewClient(ClientConfig{
		WSURL:             wsURL,
		ProviderToken:     "tok-test-123",
		HeartbeatInterval: 100 * time.Millisecond,
		InitialBackoff:    20 * time.Millisecond,
		MaxBackoff:        50 * time.Millisecond,
		Logger:            log.New(io.Discard, "", 0),
		Hello: Hello{
			ProviderID:       "prov-nv-1",
			Hostname:         "gpu-node-1",
			ModelID:          "qwen2.5-32b",
			RuntimeSource:    "llamacpp_loopback",
			ModelParamsB:     32.5,
			RAMGB:            24,
			MaxContextTokens: 32768,
			MaxConcurrency:   4,
			BinaryVersion:    "0.1.0",
			HardwareSummary: &HardwareSummary{
				Chip:           "NVIDIA GeForce RTX 4090 24GB",
				HardwareVendor: "nvidia",
				GPUModel:       "NVIDIA GeForce RTX 4090",
				VRAMGB:         24,
				GPUCount:       1,
				DriverVersion:  "550.54.14",
			},
		},
	}, exec)
	if err != nil {
		t.Fatalf("NewClient() error = %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	runDone := make(chan error, 1)
	go func() {
		runDone <- client.RunWithReconnect(ctx)
	}()

	select {
	case <-testDone:
		cancel()
	case <-time.After(6 * time.Second):
		cancel()
		t.Fatal("timed out waiting for coordinator WS exchange")
	}

	if err := <-runDone; err != nil {
		t.Fatalf("RunWithReconnect() error = %v", err)
	}
	if v := testErr.Load(); v != nil {
		t.Fatalf("server error: %v", v)
	}

	mu.Lock()
	defer mu.Unlock()
	if gotAuth != "Bearer tok-test-123" {
		t.Fatalf("Authorization = %q, want Bearer tok-test-123", gotAuth)
	}
	if gotHello.Type != "hello" || gotHello.HardwareSummary == nil || gotHello.HardwareSummary.HardwareVendor != "nvidia" {
		t.Fatalf("gotHello = %+v", gotHello)
	}
	if gotState.State != "ready" || gotState.MetricsSnapshot.SlotsTotal != 4 {
		t.Fatalf("gotState = %+v", gotState)
	}
	if !gotPreflightOK.Accepted {
		t.Fatalf("gotPreflightOK = %+v, want Accepted=true", gotPreflightOK)
	}
	if gotPreflightNo.Accepted || gotPreflightNo.Reason != "context_exceeds_capacity" {
		t.Fatalf("gotPreflightNo = %+v, want context_exceeds_capacity", gotPreflightNo)
	}
	if len(gotChunks) != 2 || gotChunks[1].Data != "data: [DONE]\n\n" {
		t.Fatalf("gotChunks = %+v", gotChunks)
	}
	if gotEndStream.Status != "complete" || gotEndStream.ChunksSent != 2 {
		t.Fatalf("gotEndStream = %+v", gotEndStream)
	}
	if gotEndCancel.Status != "cancelled" {
		t.Fatalf("gotEndCancel = %+v, want status=cancelled", gotEndCancel)
	}
}

func TestClientExponentialBackoffReconnect(t *testing.T) {
	var connections atomic.Int32
	reconnected := make(chan struct{})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := connections.Add(1)
		conn, _, _, err := gobwas.UpgradeHTTP(r, w)
		if err != nil {
			return
		}
		defer conn.Close()

		// Read hello
		if _, err := wsutil.ReadClientText(conn); err != nil {
			return
		}
		ackRaw, _ := json.Marshal(HelloAck{
			Type:               "hello_ack",
			CoordinatorVersion: 1,
			AssignedID:         "sess-reconnect",
			HeartbeatIntervalS: 10,
		})
		_ = wsutil.WriteServerText(conn, ackRaw)

		if n == 1 {
			// Drop first session immediately to trigger reconnect.
			return
		}
		if n == 2 {
			close(reconnected)
			time.Sleep(200 * time.Millisecond)
		}
	}))
	defer srv.Close()

	exec := &fakeExecutor{
		fn: func(ctx context.Context, req llamaserver.ChatRequest, onChunk func(llamaserver.StreamChunk) error) (*llamaserver.ChatResult, error) {
			return &llamaserver.ChatResult{}, nil
		},
	}

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	client, err := NewClient(ClientConfig{
		WSURL:          wsURL,
		InitialBackoff: 20 * time.Millisecond,
		MaxBackoff:     80 * time.Millisecond,
		Logger:         log.New(io.Discard, "", 0),
		Hello: Hello{
			ProviderID:       "prov-reconn",
			Hostname:         "node-reconn",
			ModelID:          "qwen",
			MaxContextTokens: 8192,
			MaxConcurrency:   2,
			BinaryVersion:    "0.1.0",
		},
	}, exec)
	if err != nil {
		t.Fatalf("NewClient() error = %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan error, 1)
	go func() {
		done <- client.RunWithReconnect(ctx)
	}()

	select {
	case <-reconnected:
		cancel()
	case <-time.After(3 * time.Second):
		cancel()
		t.Fatalf("timed out waiting for reconnect (connections=%d)", connections.Load())
	}

	if err := <-done; err != nil {
		t.Fatalf("RunWithReconnect() error = %v", err)
	}
	if connections.Load() < 2 {
		t.Fatalf("connections = %d, want >= 2", connections.Load())
	}
}

func TestReceiptEdgeCases_ZeroCompletionNormalDoneAndEmptyBuyerCancel(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	keyID, err := ReceiptKeyID(pub)
	if err != nil {
		t.Fatalf("ReceiptKeyID: %v", err)
	}
	meta := &SettlementReceiptMetadata{
		AccountScope:               "anonymous",
		RequestID:                  "req-edge-1",
		AttemptN:                   0,
		ProviderID:                 "prov-nv-edge",
		ProviderReceiptKeyID:       keyID,
		ModelID:                    "model-a",
		ExpectedCatalogModelHash:   strings.Repeat("a", 64),
		CatalogID:                  "cat-1",
		CatalogBodyDigest:          strings.Repeat("b", 64),
		RouteSnapshotDigest:        strings.Repeat("c", 64),
		RouteSnapshotPolicyVersion: "v1",
		RouteSnapshotMode:          "enforce",
		PromptHash:                 strings.Repeat("d", 64),
	}

	// 1. normal_done with 0 completion tokens must sign cleanly.
	rNormal, err := signSettlementReceipt(priv, meta, "", &llamaserver.ChatResult{
		Usage:        llamaserver.Usage{PromptTokens: 11, CompletionTokens: 0},
		FinishReason: "stop",
	}, "normal_done", 123456)
	if err != nil {
		t.Fatalf("signSettlementReceipt(normal_done, 0 completion) error = %v", err)
	}
	tupleB64, sigB64, _ := strings.Cut(rNormal, ".")
	rawTuple, _ := base64.StdEncoding.DecodeString(tupleB64)
	sigBytes, _ := base64.StdEncoding.DecodeString(sigB64)
	if !ed25519.Verify(pub, rawTuple, sigBytes) {
		t.Fatal("invalid Ed25519 signature on 0-completion normal_done receipt")
	}
	var parsed map[string]any
	_ = json.Unmarshal(rawTuple, &parsed)
	usageMap := parsed["usage"].(map[string]any)
	if usageMap["billable_input_tokens"].(float64) != 11 || usageMap["billable_output_tokens"].(float64) != 0 {
		t.Fatalf("unexpected normal_done usage = %+v", usageMap)
	}

	// 2. Empty-prefix buyer_cancel signs 0/0 billable tokens cleanly while keeping observed counts.
	rCancel, err := signSettlementReceipt(priv, meta, "", &llamaserver.ChatResult{
		Usage: llamaserver.Usage{PromptTokens: 9, CompletionTokens: 2},
	}, "buyer_cancel", 123457)
	if err != nil {
		t.Fatalf("signSettlementReceipt(buyer_cancel, 0 delivered bytes) error = %v", err)
	}
	cTupleB64, _, _ := strings.Cut(rCancel, ".")
	cRaw, _ := base64.StdEncoding.DecodeString(cTupleB64)
	var cParsed map[string]any
	_ = json.Unmarshal(cRaw, &cParsed)
	cUsage := cParsed["usage"].(map[string]any)
	if cUsage["billable_input_tokens"].(float64) != 0 || cUsage["billable_output_tokens"].(float64) != 0 ||
		cUsage["observed_input_tokens"].(float64) != 9 || cUsage["observed_output_tokens"].(float64) != 2 ||
		cUsage["delivered_output_bytes"].(float64) != 0 {
		t.Fatalf("unexpected empty buyer_cancel usage = %+v", cUsage)
	}

	// 3. executeInference signs empty-prefix buyer_cancel receipt when cancelled at 0 delivered bytes.
	exec := &fakeExecutor{
		fn: func(ctx context.Context, req llamaserver.ChatRequest, onChunk func(llamaserver.StreamChunk) error) (*llamaserver.ChatResult, error) {
			<-ctx.Done()
			return &llamaserver.ChatResult{Usage: llamaserver.Usage{PromptTokens: 7, CompletionTokens: 0}}, ctx.Err()
		},
	}
	sess := &session{
		client: &Client{
			cfg: ClientConfig{
				ReceiptKey: priv,
				Hello: Hello{
					ProviderID:    "prov-nv-edge",
					ModelID:       "model-a",
					ModelHash:     strings.Repeat("a", 64),
					RuntimeSource: "llamacpp_loopback",
				},
			},
			executor: exec,
			log:      log.New(io.Discard, "", 0),
		},
	}
	cancelledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	end := sess.executeInference(cancelledCtx, InferenceRequest{
		Type:       "inference_request",
		RequestID:  "req-edge-1",
		Stream:     true,
		Settlement: meta,
	}, &activeRequest{})
	if end.Status != "cancelled" || end.Receipt == "" {
		t.Fatalf("expected cancelled end with signed empty-prefix receipt, got status=%q receipt=%q", end.Status, end.Receipt)
	}
}
