package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MalibuAI/malibu-core/node/internal/backend/llamaserver"
	"github.com/MalibuAI/malibu-core/node/internal/config"
	"github.com/MalibuAI/malibu-core/node/internal/ws"
)

func TestCLIVersion(t *testing.T) {
	var out, errBuf bytes.Buffer
	code := run(context.Background(), []string{"version"}, &out, &errBuf)
	if code != 0 {
		t.Fatalf("exit code = %d, stderr = %s", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "malibu-node ") {
		t.Fatalf("stdout = %q, want malibu-node version", out.String())
	}
}

func TestCLIDoctorHealthyBackend(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	})
	mux.HandleFunc("/v1/models", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"data":[{"id":"llama-3.3-70b-q4","owned_by":"llamacpp"}]}`))
	})
	mux.HandleFunc("/props", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"total_slots":4,"default_generation_settings":{"n_ctx":32768}}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	cfgPath := filepath.Join(t.TempDir(), "node.yaml")
	yamlCfg := "coordinator_url: https://coordinator.malibu.tech\nbackend: llama-server\nllama_server_url: " + srv.URL + "\ngpu_telemetry:\n  enabled: false\n"
	if err := os.WriteFile(cfgPath, []byte(yamlCfg), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	var out, errBuf bytes.Buffer
	code := run(context.Background(), []string{"--config", cfgPath, "doctor", "--json"}, &out, &errBuf)
	if code != 0 {
		t.Fatalf("exit code = %d, stdout = %s, stderr = %s", code, out.String(), errBuf.String())
	}
	var report struct {
		BackendHealthy bool `json:"backend_healthy"`
		Models         []struct {
			ID string `json:"id"`
		} `json:"models"`
	}
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatalf("unmarshal doctor JSON: %v (raw=%s)", err, out.String())
	}
	if !report.BackendHealthy || len(report.Models) != 1 || report.Models[0].ID != "llama-3.3-70b-q4" {
		t.Fatalf("unexpected doctor report: %+v", report)
	}
}

func TestCLIUnknownCommand(t *testing.T) {
	var out, errBuf bytes.Buffer
	code := run(context.Background(), []string{"bogus"}, &out, &errBuf)
	if code != 2 {
		t.Fatalf("exit code = %d, want 2", code)
	}
}

func TestBuildServeClientConfigLoadsKeysGGUFHashAndCatalogEnvelope(t *testing.T) {
	dir := t.TempDir()
	ggufPath := filepath.Join(dir, "model.gguf")
	ggufContent := []byte("GGUF-fake-weights-for-sha256")
	if err := os.WriteFile(ggufPath, ggufContent, 0o600); err != nil {
		t.Fatalf("write gguf: %v", err)
	}
	sum := sha256.Sum256(ggufContent)
	wantGGUFHash := hex.EncodeToString(sum[:])

	candidateDoc := []byte(`{"version":"rel-2026","policy_version":"pol-1","source":"operator_curated_autotune_candidate_catalog","rows":{"qwen2.5-32b":{"model_id":"qwen2.5-32b","model_sha256":"` + strings.Repeat("1", 64) + `","min_ram_gb":24,"min_bandwidth_tier":"standard","bench_gate":{"min_sustained_tps":10,"max_4k_ttft_ms":5000},"runtime_status":"recommendable"}}}`)
	candSum := sha256.Sum256(candidateDoc)
	candSHA := hex.EncodeToString(candSum[:])

	coordSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/autotune-release":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status":         "live_verified",
				"release_id":     "rel-2026",
				"policy_version": "pol-1",
				"feeds": map[string]any{
					"autotune_candidates": map[string]any{
						"sha256":        candSHA,
						"signer_key_id": "key-1",
					},
				},
			})
		case "/v1/autotune-candidates":
			_, _ = w.Write(candidateDoc)
		default:
			http.NotFound(w, r)
		}
	}))
	defer coordSrv.Close()

	llamaMux := http.NewServeMux()
	llamaMux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	})
	llamaMux.HandleFunc("/v1/models", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"data":[{"id":"qwen2.5-32b","owned_by":"llamacpp"}]}`))
	})
	llamaMux.HandleFunc("/props", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"model_path":  ggufPath,
			"total_slots": 4,
			"default_generation_settings": map[string]any{
				"n_ctx": 32768,
			},
		})
	})
	llamaSrv := httptest.NewServer(llamaMux)
	defer llamaSrv.Close()

	keyFile := filepath.Join(dir, "receipt.pem")
	cfg := config.Default()
	cfg.CoordinatorURL = coordSrv.URL
	cfg.ProviderID = "prov-nv-1"
	cfg.LlamaServerURL = llamaSrv.URL
	cfg.ReceiptKeyFile = keyFile
	cfg.GPUTelemetry.Enabled = false

	backendClient, err := llamaserver.NewClient(cfg.LlamaServerURL)
	if err != nil {
		t.Fatalf("llamaserver.NewClient: %v", err)
	}
	wsCfg, err := buildServeClientConfig(context.Background(), cfg, backendClient, log.New(io.Discard, "", 0))
	if err != nil {
		t.Fatalf("buildServeClientConfig: %v", err)
	}
	if !wsCfg.UseAuthV2 || wsCfg.Hello.Version != 2 {
		t.Fatalf("expected auth v2 enabled, got UseAuthV2=%v Version=%d", wsCfg.UseAuthV2, wsCfg.Hello.Version)
	}
	if len(wsCfg.ReceiptKey) != ed25519.PrivateKeySize {
		t.Fatalf("ReceiptKey length = %d", len(wsCfg.ReceiptKey))
	}
	if _, err := ws.ReceiptKeyID(wsCfg.ReceiptKey.Public().(ed25519.PublicKey)); err != nil {
		t.Fatalf("ReceiptKeyID: %v", err)
	}
	if wsCfg.Hello.ModelHash != wantGGUFHash || wsCfg.Hello.ModelHashAlgorithm != "macprovider.gguf-file.v1" {
		t.Fatalf("ModelHash=(%q, %q), want (%q, macprovider.gguf-file.v1)", wsCfg.Hello.ModelHash, wsCfg.Hello.ModelHashAlgorithm, wantGGUFHash)
	}
	if wsCfg.Hello.CatalogReleaseID != "rel-2026" || wsCfg.Hello.CandidateCatalogSHA256 != candSHA || wsCfg.Hello.CatalogSignerKeyID != "key-1" || wsCfg.Hello.CandidateRowIdentity == "" {
		t.Fatalf("unexpected catalog envelope: %+v", wsCfg.Hello)
	}
}
