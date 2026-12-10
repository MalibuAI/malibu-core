package router

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/augstar/macprovider-gateway/internal/config"
)

const testAttestationBody = `{"key_id":"kid-1","ohttp_keys_sha256":"ab","report_data_hex":"cd","boundary":"tee"}`

func newAttestationGateway(t *testing.T, upstream string, withModel bool) *httptest.Server {
	t.Helper()
	h, _, _, _ := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
		c.Coordinator.BuyerURL = upstream
		c.Coordinator.OperatorURL = upstream
		c.Features.EHBP = config.EHBPConfig{Enabled: true, MaxRequestBytes: 4 << 20}
		model := config.RouterBackendModelConfig{
			ID:              "tee-model",
			UpstreamID:      "tee-upstream",
			MaxOutputTokens: 1024,
			ContextWindow:   65536,
		}
		if withModel {
			model.EHBPEnabled = true
			model.EHBPUpstreamURL = upstream
		}
		c.RouterBackend = config.RouterBackendConfig{
			Enabled:             true,
			BaseURL:             upstream,
			APIKey:              "tee-secret",
			TimeoutSeconds:      10,
			MaxConcurrency:      4,
			PerModelConcurrency: 2,
			Models:              []config.RouterBackendModelConfig{model},
		}
	})
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return srv
}

func getAttestation(t *testing.T, url string, method string) (*http.Response, string) {
	t.Helper()
	req, err := http.NewRequest(method, url+ehbpAttestationPath+"?model=tee-model", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp, string(body)
}

// upstreamWithAttestation serves the tee-router attestation route and an
// empty model list (so the coordinator does not claim the model).
func upstreamWithAttestation(t *testing.T, status int, contentType, body string, sawAuth *bool) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case ehbpAttestationPath:
			if r.Method != http.MethodGet {
				t.Errorf("upstream method = %s", r.Method)
			}
			if sawAuth != nil && (r.Header.Get("Authorization") != "" || r.Header.Get("X-Api-Key") != "") {
				*sawAuth = true
			}
			w.Header().Set("Content-Type", contentType)
			w.WriteHeader(status)
			_, _ = io.WriteString(w, body)
		case "/v1/models":
			writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": []any{}})
		default:
			writeJSON(w, http.StatusOK, map[string]any{})
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestEHBPAttestationPassThrough(t *testing.T) {
	sawAuth := false
	up := upstreamWithAttestation(t, http.StatusOK, "application/json", testAttestationBody, &sawAuth)
	gw := newAttestationGateway(t, up.URL, true)

	req, _ := http.NewRequest(http.MethodGet, gw.URL+ehbpAttestationPath, nil)
	req.Header.Set("Authorization", "Bearer client-token")
	req.Header.Set(ehbpModelHeader, "tee-model")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body) != testAttestationBody {
		t.Fatalf("status=%d body=%q", resp.StatusCode, body)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "application/json" {
		t.Fatalf("content-type=%q", ct)
	}
	if cc := resp.Header.Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("cache-control=%q", cc)
	}
	if sawAuth {
		t.Fatal("client credentials were forwarded upstream")
	}

	// Without credentials, using ?model=, the same body comes back.
	resp2, body2 := getAttestation(t, gw.URL, http.MethodGet)
	if resp2.StatusCode != http.StatusOK || body2 != testAttestationBody {
		t.Fatalf("anonymous status=%d body=%q", resp2.StatusCode, body2)
	}
}

func TestEHBPAttestationUpstreamErrorStatusPassedThrough(t *testing.T) {
	const errBody = `{"error":{"type":"api_error","code":"tdx_quote_unavailable","message":"Hardware attestation quote unavailable"}}`
	up := upstreamWithAttestation(t, http.StatusServiceUnavailable, "application/json", errBody, nil)
	gw := newAttestationGateway(t, up.URL, true)
	resp, body := getAttestation(t, gw.URL, http.MethodGet)
	if resp.StatusCode != http.StatusServiceUnavailable || body != errBody {
		t.Fatalf("status=%d body=%q", resp.StatusCode, body)
	}
}

func TestEHBPAttestationUpstreamUnusable(t *testing.T) {
	cases := []struct {
		name        string
		status      int
		contentType string
		body        string
	}{
		{"not json", http.StatusOK, "application/json", "not-json"},
		{"wrong content type", http.StatusOK, "text/html", testAttestationBody},
		{"redirect", http.StatusFound, "application/json", "{}"},
		{"oversized", http.StatusOK, "application/json", `"` + string(make([]byte, ehbpMaxAttestationBytes)) + `"`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			up := upstreamWithAttestation(t, tc.status, tc.contentType, tc.body, nil)
			gw := newAttestationGateway(t, up.URL, true)
			resp, body := getAttestation(t, gw.URL, http.MethodGet)
			if resp.StatusCode != http.StatusBadGateway {
				t.Fatalf("status=%d body=%q", resp.StatusCode, body)
			}
		})
	}

	t.Run("unreachable", func(t *testing.T) {
		up := upstreamWithAttestation(t, http.StatusOK, "application/json", testAttestationBody, nil)
		// Keep the coordinator reachable but point the model upstream at a closed port.
		closed := httptest.NewServer(http.NotFoundHandler())
		closedURL := closed.URL
		closed.Close()
		gw2 := newAttestationGatewayWithUpstream(t, up.URL, closedURL)
		resp, body := getAttestation(t, gw2.URL, http.MethodGet)
		if resp.StatusCode != http.StatusBadGateway {
			t.Fatalf("status=%d body=%q", resp.StatusCode, body)
		}
	})
}

func newAttestationGatewayWithUpstream(t *testing.T, coordinator, ehbpUpstream string) *httptest.Server {
	t.Helper()
	h, _, _, _ := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
		c.Coordinator.BuyerURL = coordinator
		c.Coordinator.OperatorURL = coordinator
		c.Features.EHBP = config.EHBPConfig{Enabled: true, MaxRequestBytes: 4 << 20}
		c.RouterBackend = config.RouterBackendConfig{
			Enabled: true, BaseURL: ehbpUpstream, APIKey: "tee-secret", TimeoutSeconds: 10,
			MaxConcurrency: 4, PerModelConcurrency: 2,
			Models: []config.RouterBackendModelConfig{{
				ID: "tee-model", UpstreamID: "tee-upstream", MaxOutputTokens: 1024, ContextWindow: 65536,
				EHBPEnabled: true, EHBPUpstreamURL: ehbpUpstream,
			}},
		}
	})
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return srv
}

func TestEHBPAttestationMethodNotAllowed(t *testing.T) {
	up := upstreamWithAttestation(t, http.StatusOK, "application/json", testAttestationBody, nil)
	gw := newAttestationGateway(t, up.URL, true)
	for _, m := range []string{http.MethodPost, http.MethodPut, http.MethodDelete} {
		resp, _ := getAttestation(t, gw.URL, m)
		if resp.StatusCode != http.StatusMethodNotAllowed {
			t.Fatalf("%s status=%d", m, resp.StatusCode)
		}
	}
}

func TestEHBPAttestationNoTEEModelConfigured(t *testing.T) {
	up := upstreamWithAttestation(t, http.StatusOK, "application/json", testAttestationBody, nil)
	gw := newAttestationGateway(t, up.URL, false)
	resp, body := getAttestation(t, gw.URL, http.MethodGet)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("status=%d body=%q", resp.StatusCode, body)
	}
}
