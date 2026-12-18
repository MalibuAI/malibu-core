package router

import (
	"encoding/json"
	"net/http"
	"reflect"
	"testing"

	"github.com/augstar/macprovider-gateway/internal/config"
)

// GET /v1/models carries the catalog [serving] precision on models that
// declare one and nothing on models that do not; coordinator-supplied
// precision fields never survive.
func TestModelsResponseServingPrecision(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, `{
			"object":"list",
			"data":[
				{"id":"deepseek/deepseek-v4-pro","object":"model","created":1716768000,"owned_by":"deepseek","provider_count":1},
				{"id":"zai-org/glm-5.3-uncensored","object":"model","created":1716768000,"owned_by":"zai-org","provider_count":1},
				{"id":"moonshotai/kimi-k3","object":"model","created":1716768000,"owned_by":"moonshotai","provider_count":1,
				 "quantization":"bf16","quantizations":["bf16","fp8"],"precision_source":"declared"}
			]
		}`), nil
	})}
	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Coordinator.BuyerURL = "http://coordinator.test"
	}, WithHTTPClient(client))
	fullKey := createAccountAndKey(t, store, cfg, "acct_models_serving")
	for _, key := range []string{fullKey, ""} {
		resp := assertStatus(t, h, http.MethodGet, "/v1/models", key, "", "1.2.3.4", http.StatusOK)
		var body struct {
			Data []map[string]any `json:"data"`
		}
		if err := json.Unmarshal(resp.Body.Bytes(), &body); err != nil {
			t.Fatalf("models json: %v", err)
		}
		byAlias := map[string]map[string]any{}
		for _, e := range body.Data {
			byAlias[e["id"].(string)] = e
			if aliases, ok := e["aliases"].([]any); ok {
				for _, a := range aliases {
					byAlias[a.(string)] = e
				}
			}
		}
		pro := byAlias["deepseek/deepseek-v4-pro"]
		if pro == nil || pro["quantization"] != "fp8" || pro["precision_source"] != "declared" {
			t.Fatalf("deepseek-v4-pro serving precision = %v", pro)
		}
		if _, ok := pro["quantizations"]; ok {
			t.Fatalf("quantizations must be omitted unless mixed: %v", pro)
		}
		glm := byAlias["zai-org/glm-5.3-uncensored"]
		if glm == nil || glm["quantization"] != "unknown" || glm["precision_source"] != "unknown" {
			t.Fatalf("glm-5.3-uncensored serving precision = %v", glm)
		}
		kimi := byAlias["moonshotai/kimi-k3"]
		if kimi == nil {
			t.Fatalf("kimi-k3 missing: %s", resp.Body.String())
		}
		for _, field := range []string{"quantization", "quantizations", "precision_source"} {
			if _, ok := kimi[field]; ok {
				t.Fatalf("model without [serving] must not carry %s: %v", field, kimi)
			}
		}
	}
}

func TestAnnotateModelServingPrecision(t *testing.T) {
	body := map[string]any{"data": []any{
		map[string]any{"id": "deepseek-v4-pro"},
		map[string]any{"id": "qwen/qwen-4-35b-a3b-uncensored"},
		map[string]any{"id": "pool/deepseek/deepseek-v4-pro"},
		map[string]any{"id": "deepseek/deepseek-v4-pro", "modality": "image"},
		map[string]any{"id": "kimi-k3", "quantization": "fp4", "precision_source": "declared"},
	}}
	annotateModelServingPrecision(body)
	data := body["data"].([]any)
	want := []map[string]any{
		{"id": "deepseek-v4-pro", "quantization": "fp8", "precision_source": "declared"},
		{"id": "qwen/qwen-4-35b-a3b-uncensored", "quantization": "unknown", "precision_source": "unknown"},
		{"id": "pool/deepseek/deepseek-v4-pro"},
		{"id": "deepseek/deepseek-v4-pro", "modality": "image"},
		{"id": "kimi-k3"},
	}
	for i := range want {
		if !reflect.DeepEqual(data[i], want[i]) {
			t.Fatalf("entry %d = %v, want %v", i, data[i], want[i])
		}
	}
}

// The OpenRouter feed's fixed quantization covers Mac-pool weights only. No
// fixed listing may also have a catalog [serving] table, or the two
// documents could report different precision for one model.
func TestOpenRouterFixedListingsHaveNoCatalogServing(t *testing.T) {
	for _, listing := range openRouterListings {
		for _, id := range []string{listing.CatalogKey, listing.PoolID} {
			if sp, ok := config.ServingPrecisionFor(id); ok {
				t.Fatalf("%s: OpenRouter listing also has catalog [serving] %+v; derive its quantization from config.ServingPrecisionFor", id, sp)
			}
		}
	}
}
