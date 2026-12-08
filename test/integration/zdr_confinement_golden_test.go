package integration

import (
	"crypto/sha256"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/augstar/macprovider-ehbp"
)

// TestGoldenPath_ZDRConfinement verifies end-to-end EHBP HPKE encryption +
// TDX report_data confinement binding + response AEAD framing over HTTP.
func TestGoldenPath_ZDRConfinement(t *testing.T) {
	id, err := ehbp.NewIdentity()
	if err != nil {
		t.Fatalf("NewIdentity: %v", err)
	}
	keysDoc, err := id.MarshalConfig()
	if err != nil {
		t.Fatalf("MarshalConfig: %v", err)
	}
	confinementDigest := sha256.Sum256([]byte("malibu-tee-seccomp-profile-v1"))
	reportData, err := ehbp.ReportDataWithConfinement(id, confinementDigest)
	if err != nil {
		t.Fatalf("ReportDataWithConfinement: %v", err)
	}
	if err := ehbp.VerifyReportDataWithConfinement(keysDoc, confinementDigest, reportData); err != nil {
		t.Fatalf("VerifyReportDataWithConfinement: %v", err)
	}

	mux := http.NewServeMux()
	mux.HandleFunc(ehbp.KeysPath, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", ehbp.KeysMediaType)
		_, _ = w.Write(keysDoc)
	})
	mux.Handle("/v1/chat/completions", id.Middleware()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, readErr := io.ReadAll(r.Body)
		if readErr != nil {
			http.Error(w, readErr.Error(), http.StatusBadRequest)
			return
		}
		if !strings.Contains(string(body), "strict zdr prompt") {
			http.Error(w, "unexpected prompt", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"chatcmpl-zdr","choices":[{"message":{"content":"ok"}}]}`))
	})))

	srv := httptest.NewServer(mux)
	defer srv.Close()

	transport, err := ehbp.NewTransport(srv.URL, ehbp.WithHTTPClient(srv.Client()))
	if err != nil {
		t.Fatalf("NewTransport: %v", err)
	}
	client := &http.Client{Transport: transport}
	req, err := http.NewRequest(http.MethodPost, srv.URL+"/v1/chat/completions", strings.NewReader(`{"model":"qwen","messages":[{"role":"user","content":"strict zdr prompt"}]}`))
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("client.Do: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	got, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	if !strings.Contains(string(got), "chatcmpl-zdr") {
		t.Fatalf("unexpected decrypted response: %s", string(got))
	}
}
