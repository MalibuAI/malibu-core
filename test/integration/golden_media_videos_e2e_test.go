package integration

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestGoldenPriority3_GatewayVideoJobsBillOnCompletion runs /v1/videos
// (SPEC-006-R033) through real gateway and coordinator binaries against a
// fake video upstream:
//  1. A job is created queued, completes upstream, is charged for its
//     seconds by the gateway's poller, and only then downloads.
//  2. A cancelled job is refunded in full and asks the upstream to stop.
//  3. The balance reflects exactly the one charged job.
func TestGoldenPriority3_GatewayVideoJobsBillOnCompletion(t *testing.T) {
	var mu sync.Mutex
	status := map[string]string{}
	var deletes []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer video-upstream-key" || !strings.HasPrefix(r.URL.Path, "/v1/videos") {
			http.Error(w, "bad request", http.StatusNotFound)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		rest := strings.TrimPrefix(strings.TrimPrefix(r.URL.Path, "/v1/videos"), "/")
		switch {
		case r.Method == http.MethodPost && rest == "":
			if err := r.ParseMultipartForm(1 << 20); err != nil || r.FormValue("model") != "upstream-video" || r.FormValue("seconds") != "8" {
				http.Error(w, "bad create", http.StatusBadRequest)
				return
			}
			id := "vup" + string(rune('a'+len(status)))
			status[id] = "queued"
			_, _ = io.WriteString(w, `{"id":"`+id+`","object":"video","status":"queued","progress":0}`)
		case r.Method == http.MethodGet && strings.HasSuffix(rest, "/content"):
			w.Header().Set("Content-Type", "video/mp4")
			_, _ = io.WriteString(w, "MP4BYTES")
		case r.Method == http.MethodGet:
			st, ok := status[rest]
			if !ok {
				http.NotFound(w, r)
				return
			}
			// The first job completes on its first poll; the second stays
			// in progress until it is cancelled.
			if rest == "vupa" {
				st = "completed"
			}
			_, _ = io.WriteString(w, `{"id":"`+rest+`","object":"video","status":"`+st+`","progress":50}`)
		case r.Method == http.MethodDelete:
			deletes = append(deletes, rest)
			_, _ = io.WriteString(w, `{"deleted":true}`)
		}
	}))
	defer upstream.Close()

	s := newScenario(t, scenarioOpts{
		seedAccount: true, settlementReceiptProvider: true, settlementEnforceMode: true,
		gatewayConfig: func(_ *scenario, cfg map[string]any) {
			cfg["router_backend"] = map[string]any{
				"enabled":                   true,
				"base_url":                  upstream.URL,
				"api_key":                   "video-upstream-key",
				"timeout_s":                 30,
				"max_concurrency":           4,
				"per_model_concurrency":     2,
				"cache_key_secret":          "integration-cache-secret",
				"breaker_failure_threshold": 3,
				"breaker_cooldown_s":        30,
				"models":                    []any{},
				"video_models": []any{map[string]any{
					"id": integrationMediaVideoModel, "upstream_id": "upstream-video",
					"sizes": []string{"720x1280"}, "seconds": []int{8},
				}},
			}
		},
	})
	defer s.shutdown()

	status2, _, body := s.jsonRequest(http.MethodPost, "/v1/balance/account", nil, "")
	var created struct {
		APIKey    string `json:"api_key"`
		AccountID string `json:"account_id"`
	}
	if status2 != http.StatusCreated || json.Unmarshal(body, &created) != nil {
		t.Fatalf("create prepaid account status=%d body=%s", status2, string(body))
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
	bearer := map[string]string{"Authorization": "Bearer " + created.APIKey}
	auth := map[string]string{"Authorization": "Bearer " + created.APIKey, "Content-Type": "application/json"}
	type video struct {
		ID     string `json:"id"`
		Status string `json:"status"`
	}
	create := func() video {
		t.Helper()
		st, hdr, body := s.jsonRequest(http.MethodPost, "/v1/videos", auth, `{"model":"`+integrationMediaVideoModel+`","prompt":"a lighthouse at dusk"}`)
		var v video
		if st != http.StatusOK || json.Unmarshal(body, &v) != nil || v.Status != "queued" || !strings.HasPrefix(hdr.Get("X-Request-ID"), "vid_") {
			t.Fatalf("create video status=%d body=%s", st, string(body))
		}
		return v
	}

	// 1. Completed upstream, charged by the poller, then downloadable.
	first := create()
	deadline := time.Now().Add(45 * time.Second)
	for {
		st, _, body := s.jsonRequest(http.MethodGet, "/v1/videos/"+first.ID, bearer, "")
		var v video
		if st == http.StatusOK && json.Unmarshal(body, &v) == nil && v.Status == "completed" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("video never completed: %d %s", st, string(body))
		}
		time.Sleep(500 * time.Millisecond)
	}
	st, _, body := s.jsonRequest(http.MethodGet, "/v1/videos/"+first.ID+"/content", bearer, "")
	if st != http.StatusOK || string(body) != "MP4BYTES" {
		t.Fatalf("content = %d %q", st, string(body))
	}

	// 2. A cancelled job is refunded and stopped upstream.
	second := create()
	st, _, body = s.jsonRequest(http.MethodPost, "/v1/videos/"+second.ID+"/cancel", bearer, "")
	var cancelled video
	if st != http.StatusOK || json.Unmarshal(body, &cancelled) != nil || cancelled.Status != "cancelled" {
		t.Fatalf("cancel = %d %s", st, string(body))
	}
	mu.Lock()
	gotDeletes := append([]string(nil), deletes...)
	mu.Unlock()
	if len(gotDeletes) != 1 || gotDeletes[0] != "vupb" {
		t.Fatalf("upstream deletes = %v", gotDeletes)
	}

	// 3. Only the completed job's 8 seconds at 10000 credits were charged.
	st, _, body = s.jsonRequest(http.MethodGet, "/v1/balance", bearer, "")
	var bal map[string]any
	if st != http.StatusOK || json.Unmarshal(body, &bal) != nil || bal["held"] != "0.000000" || bal["available"] != "4.920000" {
		t.Fatalf("balance = %d %s, want held 0.000000 available 4.920000", st, string(body))
	}
}
