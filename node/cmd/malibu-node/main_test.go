package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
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
