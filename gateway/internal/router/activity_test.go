package router

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/storage"
)

// activityCoordinator is a fake coordinator for GET /v1/activity: it records
// each internal activity read and answers with a canned page.
type activityCoordinator struct {
	mu       sync.Mutex
	reads    []*http.Request
	budgets  map[string]*int64
	status   int
	page     string
	budgetUp int
}

func (c *activityCoordinator) roundTrip(r *http.Request) (*http.Response, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	jsonHeader := http.Header{"Content-Type": []string{"application/json"}}
	switch {
	case r.URL.Path == "/internal/prepaid/key-budgets" && r.Method == http.MethodGet:
		if c.budgetUp != 0 {
			return responseWithBody(c.budgetUp, jsonHeader, `{}`), nil
		}
		data := []map[string]any{}
		for k, b := range c.budgets {
			data = append(data, map[string]any{"key_id": k, "budget_credits": b, "spent_credits": 0})
		}
		out, _ := json.Marshal(map[string]any{"data": data})
		return responseWithBody(http.StatusOK, jsonHeader, string(out)), nil
	case r.URL.Path == activityUpstreamRoute && r.Method == http.MethodGet:
		c.reads = append(c.reads, r.Clone(context.Background()))
		status := c.status
		if status == 0 {
			status = http.StatusOK
		}
		return responseWithBody(status, jsonHeader, c.page), nil
	}
	return responseWithBody(http.StatusNotFound, jsonHeader, `{}`), nil
}

func (c *activityCoordinator) lastRead(t *testing.T) *http.Request {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.reads) == 0 {
		t.Fatal("no coordinator activity read")
	}
	return c.reads[len(c.reads)-1]
}

func (c *activityCoordinator) readCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.reads)
}

func newActivityHarness(t *testing.T) (http.Handler, *activityCoordinator, string, storage.APIKey, string, storage.APIKey) {
	t.Helper()
	coord := &activityCoordinator{budgets: map[string]*int64{}, page: `{"data":[],"next_cursor":null}`}
	h, store, _, cfg := newRetryHarness(t, &http.Client{Transport: roundTripFunc(coord.roundTrip)}, nil)
	if err := store.CreateAccount(context.Background(), storage.Account{AccountID: "acct-activity", Status: "active", QuotaClass: "default", ConcurrencyClass: "default", CreatedAt: fixedNow()}); err != nil {
		t.Fatal(err)
	}
	ownerKey, owner := issueKey(t, store, cfg, "acct-activity")
	agentKey, agent := issueKey(t, store, cfg, "acct-activity")
	return h, coord, ownerKey, owner, agentKey, agent
}

func getActivity(h http.Handler, key, query string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, "/v1/activity"+query, nil)
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestActivityGatewayScopesReadToCallerAccount(t *testing.T) {
	h, coord, ownerKey, owner, _, agent := newActivityHarness(t)
	coord.page = `{"data":[
	  {"request_id":"r1","created_at":"2026-05-28T23:00:00Z","kind":"text","model":"anthropic/claude-opus-5.5","key_id":"` + owner.KeyID + `",
	   "ttft_ms":120,"total_latency_ms":900,"decode_tok_per_s":55.5,"prompt_tokens":1000,"cached_prompt_tokens":400,"completion_tokens":100,
	   "cost_usd_micros":840,"cache_savings_usd_micros":360,"status":"ok","http_status":200,"failure_reason":null,
	   "provider_id":"supplier-x","error":"raw upstream text","buyer_ip":"203.0.113.9","prompt":"top secret"},
	  {"request_id":"r2","created_at":"2026-05-28T22:00:00Z","kind":"text","model":"pool/p1/qwen","key_id":"key-of-another-account",
	   "ttft_ms":null,"total_latency_ms":10,"decode_tok_per_s":null,"prompt_tokens":null,"cached_prompt_tokens":null,"completion_tokens":null,
	   "cost_usd_micros":null,"cache_savings_usd_micros":null,"status":"error","http_status":502,"failure_reason":"Supplier X: meltdown!"},
	  {"request_id":"r3","created_at":"2026-05-28T21:00:00Z","kind":"text","model":"glm-unknown","key_id":"` + agent.KeyID + `",
	   "total_latency_ms":5,"status":"error","http_status":503,"failure_reason":"no_provider_available"}
	],"next_cursor":"YTF8Y3Vyc29y"}`

	// A client-sent account header or account parameter changes nothing.
	req := httptest.NewRequest(http.MethodGet, "/v1/activity?account_id=acct-other", nil)
	req.Header.Set("Authorization", "Bearer "+ownerKey)
	req.Header.Set(activityAccountHeader, "acct-other")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d body %s", rec.Code, rec.Body)
	}
	read := coord.lastRead(t)
	if got := read.Header.Values(activityAccountHeader); len(got) != 1 || got[0] != "acct-activity" {
		t.Fatalf("coordinator read for account %v, want the caller's", got)
	}
	if !strings.HasPrefix(read.Header.Get("Authorization"), "Bearer ") || read.Header.Get("Authorization") == "Bearer "+ownerKey {
		t.Fatal("coordinator read not authenticated with the gateway's own bearer")
	}
	q := read.URL.Query()
	if q.Get("limit") != "25" || q.Get("status") != "all" || q.Get("since") == "" || q.Has("account_id") || q.Has("key_id") || q.Has("cursor") {
		t.Fatalf("coordinator query = %v", q)
	}
	if rec.Header().Get("Cache-Control") == "" {
		t.Fatal("activity answer is cacheable")
	}

	var out struct {
		Object     string           `json:"object"`
		Window     string           `json:"window"`
		Start      string           `json:"window_start"`
		HasMore    bool             `json:"has_more"`
		NextCursor *string          `json:"next_cursor"`
		Data       []map[string]any `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out.Object != "list" || out.Window != "24h" || !out.HasMore || out.NextCursor == nil || *out.NextCursor != "YTF8Y3Vyc29y" || len(out.Data) != 3 {
		t.Fatalf("envelope = %+v", out)
	}
	wantKeys := "billing_mode,cache_savings_usd_micros,cached_prompt_tokens,completion_tokens,cost_usd_micros,created_at,decode_tok_per_s,failure_reason,http_status,key_id,key_prefix,kind,model,prompt_tokens,request_id,status,total_latency_ms,ttft_ms"
	for _, row := range out.Data {
		keys := make([]string, 0, len(row))
		for k := range row {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		if strings.Join(keys, ",") != wantKeys {
			t.Fatalf("row fields = %v", keys)
		}
	}
	body := strings.ToLower(rec.Body.String())
	for _, banned := range []string{"supplier", "raw upstream", "203.0.113", "top secret", "meltdown", "key-of-another-account", "anthropic/"} {
		if strings.Contains(body, banned) {
			t.Fatalf("activity answer leaks %q: %s", banned, body)
		}
	}
	r1, r2, r3 := out.Data[0], out.Data[1], out.Data[2]
	if r1["model"] != config.PublicModelIDFor("anthropic/claude-opus-5.5") || r1["model"] != "claude-opus-5.5" {
		t.Fatalf("r1 model = %v, want the public model ID", r1["model"])
	}
	if r1["key_id"] != owner.KeyID || r1["key_prefix"] != owner.KeyHashPrefix || r1["cost_usd_micros"] != float64(840) ||
		r1["cache_savings_usd_micros"] != float64(360) || r1["status"] != "ok" || r1["failure_reason"] != nil {
		t.Fatalf("r1 = %v", r1)
	}
	if r2["model"] != "pool/p1/qwen" || r2["key_id"] != nil || r2["key_prefix"] != nil || r2["status"] != "error" || r2["failure_reason"] != "request_failed" {
		t.Fatalf("r2 = %v", r2)
	}
	if r3["key_id"] != agent.KeyID || r3["failure_reason"] != "no_provider_available" || r3["model"] != "glm-unknown" {
		t.Fatalf("r3 = %v", r3)
	}
}

func TestActivityGatewayValidatesParameters(t *testing.T) {
	h, coord, ownerKey, owner, _, _ := newActivityHarness(t)
	if rec := getActivity(h, "", ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated: %d", rec.Code)
	}
	if rec := getActivity(h, "mp_not_a_real_key", ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("unknown key: %d", rec.Code)
	}
	req := httptest.NewRequest(http.MethodPost, "/v1/activity", nil)
	req.Header.Set("Authorization", "Bearer "+ownerKey)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST: %d", rec.Code)
	}
	for _, bad := range []string{
		"?limit=0", "?limit=101", "?limit=ten", "?limit=1&limit=2",
		"?window=1y", "?window=today", "?status=failed",
		"?cursor=" + url.QueryEscape("a b"), "?cursor=" + strings.Repeat("A", 129),
		"?key_id=" + url.QueryEscape("k'--"), "?model=" + url.QueryEscape("m odel"),
	} {
		if rec := getActivity(h, ownerKey, bad); rec.Code != http.StatusBadRequest {
			t.Fatalf("%s: %d %s", bad, rec.Code, rec.Body)
		}
	}
	if coord.readCount() != 0 {
		t.Fatal("an invalid request reached the coordinator")
	}
	// Valid parameters pass through bounded and normalized.
	rec = getActivity(h, ownerKey, "?limit=100&window=30d&status=error&model=claude-opus-5.5&cursor=YTF8Y3Vyc29y&key_id="+owner.KeyHashPrefix)
	if rec.Code != http.StatusOK {
		t.Fatalf("valid read: %d %s", rec.Code, rec.Body)
	}
	q := coord.lastRead(t).URL.Query()
	if q.Get("limit") != "100" || q.Get("status") != "error" || q.Get("model") != "claude-opus-5.5" || q.Get("cursor") != "YTF8Y3Vyc29y" || q.Get("key_id") != owner.KeyID {
		t.Fatalf("coordinator query = %v", q)
	}
}

func TestActivityGatewayKeyFilter(t *testing.T) {
	h, coord, ownerKey, _, _, agent := newActivityHarness(t)
	// A key id that is not one of the caller's keys matches nothing and is
	// never sent on.
	rec := getActivity(h, ownerKey, "?key_id=key-of-another-account")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"data":[]`) || coord.readCount() != 0 {
		t.Fatalf("foreign key: %d %s reads=%d", rec.Code, rec.Body, coord.readCount())
	}
	rec = getActivity(h, ownerKey, "?key_id="+agent.KeyID)
	if rec.Code != http.StatusOK || coord.lastRead(t).URL.Query().Get("key_id") != agent.KeyID {
		t.Fatalf("own key: %d %s", rec.Code, rec.Body)
	}
}

func TestActivityGatewayBudgetedKeySeesOnlyItsOwnRequests(t *testing.T) {
	h, coord, ownerKey, owner, agentKey, agent := newActivityHarness(t)
	budget := int64(1000)
	coord.budgets[agent.KeyID] = &budget

	rec := getActivity(h, agentKey, "")
	if rec.Code != http.StatusOK || coord.lastRead(t).URL.Query().Get("key_id") != agent.KeyID {
		t.Fatalf("budgeted key read not scoped to itself: %d %s", rec.Code, rec.Body)
	}
	if rec := getActivity(h, agentKey, "?key_id="+owner.KeyID); rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "key_budget_locked") {
		t.Fatalf("budgeted key read another key: %d %s", rec.Code, rec.Body)
	}
	// The unbudgeted key of the same account reads every key.
	before := coord.readCount()
	if rec := getActivity(h, ownerKey, ""); rec.Code != http.StatusOK || coord.readCount() != before+1 || coord.lastRead(t).URL.Query().Has("key_id") {
		t.Fatalf("owner read: %d %s", rec.Code, rec.Body)
	}
	// A coordinator row of another key never reaches a budget-locked key.
	coord.page = `{"data":[{"request_id":"r9","created_at":"2026-05-28T23:00:00Z","kind":"text","model":"m","key_id":"` + owner.KeyID + `",
	  "total_latency_ms":1,"status":"ok","http_status":200}],"next_cursor":null}`
	if rec := getActivity(h, agentKey, ""); rec.Code != http.StatusServiceUnavailable || strings.Contains(rec.Body.String(), "r9") {
		t.Fatalf("foreign-key row passed to a budget-locked key: %d %s", rec.Code, rec.Body)
	}
	coord.page = `{"data":[],"next_cursor":null}`
	// Budgets that cannot be read fail closed.
	coord.budgetUp = http.StatusInternalServerError
	if rec := getActivity(h, agentKey, ""); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("unreadable budgets: %d %s", rec.Code, rec.Body)
	}
}

func TestActivityGatewayCoordinatorFailures(t *testing.T) {
	h, coord, ownerKey, _, _, _ := newActivityHarness(t)
	for _, tc := range []struct {
		status int
		page   string
	}{
		{http.StatusNotFound, `{}`},
		{http.StatusInternalServerError, `{}`},
		{http.StatusOK, `not json`},
		{http.StatusOK, `{"data":[],"next_cursor":"bad cursor!"}`},
	} {
		coord.status, coord.page = tc.status, tc.page
		if rec := getActivity(h, ownerKey, ""); rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "activity_unavailable") {
			t.Fatalf("coordinator %d %q: %d %s", tc.status, tc.page, rec.Code, rec.Body)
		}
	}
	// More rows than asked for is refused rather than passed on.
	coord.status = http.StatusOK
	coord.page = `{"data":[{"request_id":"a","status":"ok"},{"request_id":"b","status":"ok"}],"next_cursor":null}`
	if rec := getActivity(h, ownerKey, "?limit=1"); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("oversized page: %d %s", rec.Code, rec.Body)
	}
}

func TestValidActivityRow(t *testing.T) {
	i := func(v int64) *int64 { return &v }
	f := func(v float64) *float64 { return &v }
	k := func(v string) *string { return &v }
	n := func(v int) *int { return &v }
	good := activityUpstreamRequest{RequestID: "req_1", CreatedAt: "2026-12-12T11:00:00Z", Model: k("malibu/glm-5.3-flash"), KeyID: k("key-1"),
		TTFTMs: i(10), TotalLatencyMs: 20, DecodeTokPerS: f(55), PromptTokens: i(1), CachedPromptTokens: i(0), CompletionTokens: i(1),
		CostUSDMicros: i(5), CacheSavingsUSDMicros: i(0), Status: "ok", HTTPStatus: n(200), Kind: "text"}
	if !validActivityRow(good, "") || !validActivityRow(good, "key-1") {
		t.Fatal("good row refused")
	}
	for name, mut := range map[string]func(*activityUpstreamRequest){
		"bad request id":  func(r *activityUpstreamRequest) { r.RequestID = "a b" },
		"bad created_at":  func(r *activityUpstreamRequest) { r.CreatedAt = "yesterday" },
		"bad status":      func(r *activityUpstreamRequest) { r.Status = "weird" },
		"http 999":        func(r *activityUpstreamRequest) { r.HTTPStatus = n(999) },
		"http 0":          func(r *activityUpstreamRequest) { r.HTTPStatus = n(0) },
		"no kind or http": func(r *activityUpstreamRequest) { r.Kind, r.HTTPStatus = "", nil },
		"bad kind":        func(r *activityUpstreamRequest) { r.Kind = "<b>" },
		"negative cost":   func(r *activityUpstreamRequest) { r.CostUSDMicros = i(-1) },
		"negative ttft":   func(r *activityUpstreamRequest) { r.TTFTMs = i(-1) },
		"negative total":  func(r *activityUpstreamRequest) { r.TotalLatencyMs = -1 },
		"bad rate":        func(r *activityUpstreamRequest) { r.DecodeTokPerS = f(-3) },
		"other key":       func(r *activityUpstreamRequest) { r.KeyID = k("key-2") },
	} {
		row := good
		mut(&row)
		if validActivityRow(row, "key-1") {
			t.Errorf("%s accepted", name)
		}
	}
	// A row from a coordinator that predates kind is a fleet text row.
	legacy := good
	legacy.Kind = ""
	if !validActivityRow(legacy, "key-1") || activityRowKind(legacy.Kind) != "text" {
		t.Error("pre-kind fleet row refused")
	}
	// A routed or media row records no HTTP status.
	for _, kind := range []string{"text", "image", "video"} {
		row := good
		row.HTTPStatus, row.Kind = nil, kind
		if !validActivityRow(row, "key-1") {
			t.Errorf("%s row without http_status refused", kind)
		}
	}
	// A blank or unusual model never fails the page; it is shown as null.
	for _, m := range []*string{nil, k(""), k("<script>")} {
		row := good
		row.Model = m
		if !validActivityRow(row, "key-1") || activityRowModel(m) != nil {
			t.Errorf("model %v: valid=%v shown=%v", m, validActivityRow(row, "key-1"), activityRowModel(m))
		}
	}
}

func TestActivityGatewayBlankModelRowAndRefusedCursor(t *testing.T) {
	h, coord, ownerKey, _, _, _ := newActivityHarness(t)
	coord.page = `{"data":[{"request_id":"r1","created_at":"2026-05-28T23:00:00Z","kind":"text","model":null,"key_id":null,
	  "total_latency_ms":1,"status":"error","http_status":404,"failure_reason":"model_not_found"}],"next_cursor":null}`
	rec := getActivity(h, ownerKey, "")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"model":null`) {
		t.Fatalf("blank-model row: %d %s", rec.Code, rec.Body)
	}
	coord.status, coord.page = http.StatusBadRequest, `{"error":{"code":"invalid_cursor","message":"Invalid cursor"}}`
	if rec := getActivity(h, ownerKey, "?cursor=abc"); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "invalid_cursor") {
		t.Fatalf("refused cursor: %d %s", rec.Code, rec.Body)
	}
	coord.page = `{"error":{"code":"invalid_since","message":"x"}}`
	if rec := getActivity(h, ownerKey, ""); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("other coordinator 400: %d %s", rec.Code, rec.Body)
	}
}

func TestActivityGatewayErrorsAreNotCacheable(t *testing.T) {
	h, _, _, _, _, _ := newActivityHarness(t)
	if rec := getActivity(h, "", ""); rec.Code != http.StatusUnauthorized || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("401: %d %q", rec.Code, rec.Header().Get("Cache-Control"))
	}
	req := httptest.NewRequest(http.MethodDelete, "/v1/activity", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusMethodNotAllowed || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("405: %d %q", rec.Code, rec.Header().Get("Cache-Control"))
	}
}

func TestResolveActivityKey(t *testing.T) {
	keys := []storage.APIKeySummary{{KeyID: "k1", KeyHashPrefix: "mp_abc"}, {KeyID: "k2", KeyHashPrefix: "mp_abc"}, {KeyID: "k3", KeyHashPrefix: "mp_xyz"}}
	if id, amb := resolveActivityKey(keys, "k2"); id != "k2" || amb {
		t.Fatalf("by id: %q %v", id, amb)
	}
	if id, amb := resolveActivityKey(keys, "mp_xyz"); id != "k3" || amb {
		t.Fatalf("by prefix: %q %v", id, amb)
	}
	if _, amb := resolveActivityKey(keys, "mp_abc"); !amb {
		t.Fatal("shared prefix not ambiguous")
	}
	if id, amb := resolveActivityKey(keys, "nope"); id != "" || amb {
		t.Fatalf("unknown: %q %v", id, amb)
	}
}

func TestActivityGatewayReportsCoordinatorWindowStart(t *testing.T) {
	h, coord, ownerKey, _, _, _ := newActivityHarness(t)
	windowStart := func(page string) string {
		t.Helper()
		coord.page = page
		rec := getActivity(h, ownerKey, "?window=30d")
		var out struct {
			Start string `json:"window_start"`
		}
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &out) != nil {
			t.Fatalf("read: %d %s", rec.Code, rec.Body)
		}
		return out.Start
	}
	asked := windowStart(`{"data":[],"next_cursor":null}`)
	since, err := time.Parse(time.RFC3339, coord.lastRead(t).URL.Query().Get("since"))
	if err != nil || asked != since.Format(time.RFC3339) {
		t.Fatalf("window_start %q, asked since %v (%v)", asked, since, err)
	}
	// A coordinator bounded by a 14-day retention starts later; the answer
	// says so.
	later := since.Add(16 * 24 * time.Hour).Format(time.RFC3339)
	if got := windowStart(`{"window_start":"` + later + `","data":[],"next_cursor":null}`); got != later {
		t.Fatalf("window_start %q, want the coordinator's %q", got, later)
	}
	// On a later page the coordinator reports the walk's pinned, earlier
	// start; the answer says so.
	earlier := since.Add(-time.Hour).Format(time.RFC3339)
	if got := windowStart(`{"window_start":"` + earlier + `","data":[],"next_cursor":null}`); got != earlier {
		t.Fatalf("window_start %q, want the walk's %q", got, earlier)
	}
	// A start beyond any window, in the future, or malformed is ignored.
	ancient := since.Add(-30 * 24 * time.Hour).Format(time.RFC3339)
	future := time.Now().Add(48 * time.Hour).UTC().Format(time.RFC3339)
	for _, bad := range []string{ancient, future, "yesterday"} {
		if got := windowStart(`{"window_start":"` + bad + `","data":[],"next_cursor":null}`); got != asked {
			t.Fatalf("window_start %q from %q, want %q", got, bad, asked)
		}
	}
}

// Routed (router-backend, TEE) and media rows (malibu-core#169) carry their
// kind and no HTTP status.
func TestActivityGatewayRoutedAndMediaRows(t *testing.T) {
	h, coord, ownerKey, owner, _, _ := newActivityHarness(t)
	coord.page = `{"data":[
	  {"request_id":"video_1","created_at":"2026-05-28T23:00:00Z","kind":"video","model":"video-model-1","key_id":"` + owner.KeyID + `",
	   "total_latency_ms":20000,"cost_usd_micros":0,"status":"error","http_status":null,"failure_reason":"request_canceled"},
	  {"request_id":"req-routed","created_at":"2026-05-28T22:00:00Z","kind":"text","model":"kimi-k3","key_id":null,
	   "total_latency_ms":1500,"prompt_tokens":2000,"cached_prompt_tokens":1000,"completion_tokens":500,
	   "cost_usd_micros":2750,"cache_savings_usd_micros":750,"status":"ok","http_status":null,"failure_reason":null}
	],"next_cursor":null}`
	rec := getActivity(h, ownerKey, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d %s", rec.Code, rec.Body)
	}
	var body struct {
		Data []map[string]any `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || len(body.Data) != 2 {
		t.Fatalf("body %s (%v)", rec.Body, err)
	}
	video, routed := body.Data[0], body.Data[1]
	if video["kind"] != "video" || video["http_status"] != nil || video["failure_reason"] != "request_canceled" || video["key_id"] != owner.KeyID {
		t.Fatalf("video row = %v", video)
	}
	if routed["kind"] != "text" || routed["http_status"] != nil || routed["cache_savings_usd_micros"] != float64(750) || routed["status"] != "ok" {
		t.Fatalf("routed row = %v", routed)
	}
}
