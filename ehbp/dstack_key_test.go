package ehbp

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func startFakeDstackKeyServer(t *testing.T, handler http.HandlerFunc) string {
	t.Helper()
	// Keep path short for macOS sun_path (104-byte) limit.
	dir, err := os.MkdirTemp("/tmp", "dk-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sockPath := filepath.Join(dir, "d.sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: handler}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() {
		_ = srv.Close()
		_ = ln.Close()
	})
	return sockPath
}

func TestDstackSocketKeyProvider(t *testing.T) {
	want := bytes.Repeat([]byte{0x42}, 32)
	wantHex := hex.EncodeToString(want)

	for _, tc := range []struct {
		name     string
		wantPath string
		respKey  string
	}{
		{"v0 default", "/GetKey", wantHex},
		{"v0 explicit fallback", "/v0/GetKey", "0x" + wantHex},
		{"prpc fallback", "/prpc/Dstack.GetKey", wantHex},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var gotReq map[string]string
			sock := startFakeDstackKeyServer(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != tc.wantPath {
					http.NotFound(w, r)
					return
				}
				if err := json.NewDecoder(r.Body).Decode(&gotReq); err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return
				}
				_ = json.NewEncoder(w).Encode(DstackKeyResponse{Key: tc.respKey})
			})
			p := &DstackSocketKeyProvider{SocketPath: sock}
			got, err := p.GetKey(context.Background(), "malibu-gateway-peer/v1", "peer-mtls", "ED25519")
			if err != nil {
				t.Fatalf("GetKey failed: %v", err)
			}
			if !bytes.Equal(got, want) {
				t.Fatalf("got %x, want %x", got, want)
			}
			if gotReq["path"] != "malibu-gateway-peer/v1" || gotReq["purpose"] != "peer-mtls" || gotReq["algorithm"] != "ED25519" {
				t.Fatalf("unexpected request body: %v", gotReq)
			}
		})
	}
}

func TestDstackSocketKeyProviderRejectsBadResponses(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{"missing key", `{}`},
		{"short key", `{"key":"010203"}`},
		{"all zero", `{"key":"` + strings.Repeat("00", 32) + `"}`},
		{"bad hex", `{"key":"not-hex"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sock := startFakeDstackKeyServer(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(tc.body))
			})
			p := &DstackSocketKeyProvider{SocketPath: sock}
			if _, err := p.GetKey(context.Background(), "malibu-gateway-peer/v1", "peer-mtls", "ed25519"); err == nil {
				t.Fatalf("%s: expected error", tc.name)
			}
		})
	}

	t.Run("stops fallback on HTTP 500 even if next endpoint returns 200", func(t *testing.T) {
		var calls int
		sock := startFakeDstackKeyServer(t, func(w http.ResponseWriter, r *http.Request) {
			calls++
			if r.URL.Path == "/GetKey" {
				http.Error(w, "boom", http.StatusInternalServerError)
				return
			}
			_ = json.NewEncoder(w).Encode(DstackKeyResponse{Key: strings.Repeat("42", 32)})
		})
		p := &DstackSocketKeyProvider{SocketPath: sock}
		_, err := p.GetKey(context.Background(), "malibu-gateway-peer/v1", "peer-mtls", "ed25519")
		if err == nil || !strings.Contains(err.Error(), "HTTP 500") {
			t.Fatalf("expected HTTP 500 error, got %v", err)
		}
		if calls != 1 {
			t.Fatalf("expected no fallback after non-404, got %d calls", calls)
		}
	})

	t.Run("never calls v1 endpoint", func(t *testing.T) {
		var v1Called bool
		sock := startFakeDstackKeyServer(t, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v1/GetKey" {
				v1Called = true
			}
			http.NotFound(w, r)
		})
		p := &DstackSocketKeyProvider{SocketPath: sock}
		if _, err := p.GetKey(context.Background(), "malibu-gateway-peer/v1", "peer-mtls", "ed25519"); err == nil {
			t.Fatal("expected error when all v0 endpoints return 404")
		}
		if v1Called {
			t.Fatal("must not mix v1 endpoint with v0 KDF")
		}
	})

	t.Run("disables redirects", func(t *testing.T) {
		sock := startFakeDstackKeyServer(t, func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "http://dstack/v0/GetKey", http.StatusFound)
		})
		p := &DstackSocketKeyProvider{SocketPath: sock}
		if _, err := p.GetKey(context.Background(), "malibu-gateway-peer/v1", "peer-mtls", "ed25519"); err == nil {
			t.Fatal("expected redirect to fail closed")
		}
	})
}
