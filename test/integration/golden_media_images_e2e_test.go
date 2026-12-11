package integration

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// TestGoldenPriority3_GatewayImageGenerationBillsDeliveredImages runs
// POST /v1/images/generations (SPEC-006-R032) through real gateway and
// coordinator binaries against a fake image upstream:
//  1. A three-image job whose upstream returns two valid images is charged
//     for two and delivers exactly two.
//  2. A job whose upstream fails is refunded in full and delivers nothing.
//  3. GET /v1/media/charges lists both line items for the caller only.
func TestGoldenPriority3_GatewayImageGenerationBillsDeliveredImages(t *testing.T) {
	var pngBuf bytes.Buffer
	if err := png.Encode(&pngBuf, image.NewRGBA(image.Rect(0, 0, 2, 2))); err != nil {
		t.Fatal(err)
	}
	pngB64 := base64.StdEncoding.EncodeToString(pngBuf.Bytes())
	var fail atomic.Bool
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/images/generations" || r.Header.Get("Authorization") != "Bearer image-upstream-key" {
			http.Error(w, "bad request", http.StatusNotFound)
			return
		}
		if fail.Load() {
			http.Error(w, "boom", http.StatusInternalServerError)
			return
		}
		_, _ = io.WriteString(w, `{"created":1700000000,"data":[{"b64_json":"`+pngB64+`"},{"b64_json":"`+pngB64+`"},{"b64_json":"bm90LWFuLWltYWdl"}]}`)
	}))
	defer upstream.Close()

	s := newScenario(t, scenarioOpts{
		seedAccount: true, settlementReceiptProvider: true, settlementEnforceMode: true,
		gatewayConfig: func(_ *scenario, cfg map[string]any) {
			cfg["router_backend"] = map[string]any{
				"enabled":                   true,
				"base_url":                  upstream.URL,
				"api_key":                   "image-upstream-key",
				"timeout_s":                 30,
				"max_concurrency":           4,
				"per_model_concurrency":     2,
				"cache_key_secret":          "integration-cache-secret",
				"breaker_failure_threshold": 3,
				"breaker_cooldown_s":        30,
				"models":                    []any{},
				"image_models": []any{map[string]any{
					"id": integrationMediaImageModel, "upstream_id": "upstream-image",
					"sizes": []string{"1024x1024"}, "qualities": []string{"standard"}, "max_images": 4,
				}},
			}
		},
	})
	defer s.shutdown()

	status, _, body := s.jsonRequest(http.MethodPost, "/v1/balance/account", nil, "")
	var created struct {
		APIKey    string `json:"api_key"`
		AccountID string `json:"account_id"`
	}
	if status != http.StatusCreated || json.Unmarshal(body, &created) != nil {
		t.Fatalf("create prepaid account status=%d body=%s", status, string(body))
	}
	coord := s.openCoordDB()
	defer coord.Close()
	for attempt := 0; ; attempt++ {
		_, err := coord.Exec(`INSERT INTO prepaid_balances (account_id, paid_credits) VALUES (?, 5000000)`, created.AccountID)
		if err == nil {
			break
		}
		if attempt == 40 || !strings.Contains(err.Error(), "locked") {
			t.Fatalf("seed prepaid_balances: %v", err)
		}
		time.Sleep(50 * time.Millisecond)
	}
	auth := map[string]string{"Authorization": "Bearer " + created.APIKey, "Content-Type": "application/json"}

	// 1. Three requested, two valid images returned: two charged, two delivered.
	status, hdr, body := s.jsonRequest(http.MethodPost, "/v1/images/generations", auth, `{"model":"`+integrationMediaImageModel+`","prompt":"a lighthouse","n":3}`)
	var out struct {
		Data []struct {
			B64JSON string `json:"b64_json"`
		} `json:"data"`
	}
	if status != http.StatusOK || json.Unmarshal(body, &out) != nil || len(out.Data) != 2 || out.Data[0].B64JSON != pngB64 {
		t.Fatalf("images status=%d body=%.300s", status, string(body))
	}
	if id := hdr.Get("X-Request-ID"); !strings.HasPrefix(id, "img_") {
		t.Fatalf("X-Request-ID = %q", id)
	}

	// 2. An upstream failure refunds and delivers nothing.
	fail.Store(true)
	status, _, body = s.jsonRequest(http.MethodPost, "/v1/images/generations", auth, `{"model":"`+integrationMediaImageModel+`","prompt":"x"}`)
	if status != http.StatusBadGateway || strings.Contains(string(body), pngB64) || strings.Contains(string(body), "boom") {
		t.Fatalf("failed job status=%d body=%s", status, string(body))
	}

	status, _, body = s.jsonRequest(http.MethodGet, "/v1/balance", map[string]string{"Authorization": "Bearer " + created.APIKey}, "")
	var bal map[string]any
	if status != http.StatusOK || json.Unmarshal(body, &bal) != nil || bal["held"] != "0.000000" || bal["available"] != "4.920000" {
		t.Fatalf("balance = %d %s, want held 0.000000 available 4.920000 (two images at 40000)", status, string(body))
	}

	// 3. The buyer's own line items, newest first, without internal fields.
	status, _, body = s.jsonRequest(http.MethodGet, "/v1/media/charges", map[string]string{"Authorization": "Bearer " + created.APIKey}, "")
	var list struct {
		Data []struct {
			Outcome      string `json:"outcome"`
			BilledUnits  int64  `json:"billed_units"`
			HeldUnits    int64  `json:"held_units"`
			GrossCredits int64  `json:"gross_credits"`
		} `json:"data"`
	}
	if status != http.StatusOK || json.Unmarshal(body, &list) != nil || len(list.Data) != 2 ||
		list.Data[0].Outcome != "failed" || list.Data[0].GrossCredits != 0 ||
		list.Data[1].Outcome != "succeeded" || list.Data[1].HeldUnits != 3 || list.Data[1].BilledUnits != 2 || list.Data[1].GrossCredits != 80_000 {
		t.Fatalf("media charges = %d %s", status, string(body))
	}
	if strings.Contains(string(body), "operator_credits") || strings.Contains(string(body), "hold_id") {
		t.Fatalf("buyer charges leak internal fields: %s", string(body))
	}
}
