package buyer_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/buyer"
	"github.com/augstar/macprovider-coordinator/internal/config"
	"github.com/augstar/macprovider-coordinator/internal/pool"
	"github.com/rs/zerolog"
)

// #117: a pool model is reachable by its public ID (and the malibu/-prefixed
// spelling) as well as its legacy IDs. The node keeps advertising its exact
// HF artifact and receives that artifact ID in the dispatch body, and GET
// /v1/models aliases are unchanged while public IDs are accept-only.
func TestChatCompletionsRoutesPublicModelIDToHFModelID(t *testing.T) {
	const hfID = "mlx-community/Qwen3-Coder-30B-A3B-Instruct-4bit"
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req map[string]any
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("upstream request json: %v", err)
		}
		if req["model"] != hfID {
			t.Errorf("upstream model = %v, want provider ModelID %q", req["model"], hfID)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"chatcmpl-pub","object":"chat.completion","created":1716768000,"model":"` + hfID + `","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":4,"completion_tokens":1,"total_tokens":5}}`))
	}))
	defer upstream.Close()

	registry := pool.NewRegistry([]config.ProviderConfig{{ProviderID: "p1", EndpointURL: upstream.URL}})
	registerWithEndpoint(registry, "p1", "session-1", hfID, pool.StateReady, 20000, 1, upstream.URL, 20)
	server := buyer.NewServer(registry, zerolog.Nop(), time.Unix(1716768000, 0))

	for _, model := range []string{"qwen3-coder-30b", "malibu/qwen3-coder-30b", "qwen3-coder-30b-a3b-instruct", "qwen/qwen3-coder-30b-a3b-instruct", hfID} {
		rr := postChat(t, server, []byte(`{"model":"`+model+`","messages":[{"role":"user","content":"hello"}],"stream":false}`), nil)
		if rr.Code != http.StatusOK {
			t.Fatalf("model %q status = %d, body=%s", model, rr.Code, rr.Body.String())
		}
		if rr.Header().Get("X-MacProvider-Provider") != "p1" {
			t.Fatalf("model %q provider header = %q", model, rr.Header().Get("X-MacProvider-Provider"))
		}
	}

	rr := httptest.NewRecorder()
	server.Handler().ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/v1/models", nil))
	var body struct {
		Data []struct {
			ID      string   `json:"id"`
			Aliases []string `json:"aliases"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if len(body.Data) != 1 || body.Data[0].ID != hfID || slices.Contains(body.Data[0].Aliases, "qwen3-coder-30b") {
		t.Fatalf("/v1/models changed before the flip: %s", rr.Body.String())
	}
}
