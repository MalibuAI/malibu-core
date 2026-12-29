package replica

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
)

func TestDatabasesManifestRetiredRoundTrip(t *testing.T) {
	seed := bytes.Repeat([]byte{0x11}, SeedBytes)
	peerID, err := NewPeerIdentity(seed)
	if err != nil {
		t.Fatal(err)
	}

	t.Run("omitted when empty or blank", func(t *testing.T) {
		for _, retired := range [][]string{nil, {}, {"", "   "}} {
			func() {
				srv := httptest.NewUnstartedServer(Handler(map[string]*Source{}, HandlerOptions{
					Configured: []string{"gateway"},
					Retired:    retired,
				}))
				srv.TLS = peerID.ServerTLS()
				srv.StartTLS()
				defer srv.Close()

				client := peerID.Client(0)
				resp, err := client.Get(srv.URL + "/peer/v1/databases")
				if err != nil {
					t.Fatal(err)
				}
				body, err := io.ReadAll(resp.Body)
				_ = resp.Body.Close()
				if err != nil {
					t.Fatal(err)
				}
				if resp.StatusCode != http.StatusOK {
					t.Fatalf("status = %d body = %s", resp.StatusCode, body)
				}
				var raw map[string]any
				if err := json.Unmarshal(body, &raw); err != nil {
					t.Fatal(err)
				}
				if _, exists := raw["retired"]; exists {
					t.Fatalf("expected retired key omitted, got %s", body)
				}
				m, err := FetchDatabasesManifest(context.Background(), client, srv.URL)
				if err != nil {
					t.Fatal(err)
				}
				if len(m.Retired) != 0 {
					t.Fatalf("expected empty retired slice, got %v", m.Retired)
				}
			}()
		}
	})

	t.Run("trimmed deduplicated sorted", func(t *testing.T) {
		srv := httptest.NewUnstartedServer(Handler(map[string]*Source{}, HandlerOptions{
			Configured: []string{"gateway"},
			Retired:    []string{" seller ", "", "analytics", "seller", "   "},
		}))
		srv.TLS = peerID.ServerTLS()
		srv.StartTLS()
		defer srv.Close()

		m, err := FetchDatabasesManifest(context.Background(), peerID.Client(0), srv.URL)
		if err != nil {
			t.Fatal(err)
		}
		want := []string{"analytics", "seller"}
		if !slices.Equal(m.Retired, want) {
			t.Fatalf("Retired = %v, want %v", m.Retired, want)
		}
	})

	t.Run("fetch sorts retired from wire", func(t *testing.T) {
		srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"v":1,"databases":["gateway"],"configured":["gateway"],"retired":["zeta","alpha","mid"]}`))
		}))
		srv.TLS = peerID.ServerTLS()
		srv.StartTLS()
		defer srv.Close()

		m, err := FetchDatabasesManifest(context.Background(), peerID.Client(0), srv.URL)
		if err != nil {
			t.Fatal(err)
		}
		want := []string{"alpha", "mid", "zeta"}
		if !slices.Equal(m.Retired, want) {
			t.Fatalf("Retired = %v, want %v", m.Retired, want)
		}
	})
}
