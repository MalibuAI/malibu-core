package activityapi

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/billing"
	"github.com/augstar/macprovider-coordinator/internal/requestlog"
	"github.com/rs/zerolog"
)

const testToken = "gateway-service-token-for-tests"

var testNow = time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)

func newTestHandler(t *testing.T) (*Handler, *sql.DB) {
	t.Helper()
	store, err := requestlog.OpenStore(filepath.Join(t.TempDir(), "coordinator.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if _, err := billing.NewStore(store.DB()); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	i64 := func(v int64) *int64 { return &v }
	f64 := func(v float64) *float64 { return &v }
	// Rows are written in completion order. Each attempt has its own
	// coordinator request_id; the logical request is its X-Request-ID.
	rows := []requestlog.Row{
		{TSUtc: testNow.Add(-40 * 24 * time.Hour), RequestID: "int-ancient", ExternalRequestID: "req-ancient", AccountID: "acct-a", Model: "glm-5.3-flash", Status: 200, BuyerIP: "x"},
		{TSUtc: testNow.Add(-4 * time.Hour), RequestID: "int-b", ExternalRequestID: "req-b", AccountID: "acct-b", Model: "glm-5.3-flash", Status: 200, BuyerIP: "203.0.113.10:1"},
		{TSUtc: testNow.Add(-3 * time.Hour), RequestID: "int-odd", ExternalRequestID: "req-odd-fail", AccountID: "acct-a", Model: "other-model", Status: 502,
			ErrorCode: "supplierx_upstream_meltdown", Error: "raw upstream text", BuyerIP: "203.0.113.9:4444"},
		{TSUtc: testNow.Add(-2 * time.Hour), RequestID: "int-known", ExternalRequestID: "req-known-fail", AccountID: "acct-a", Model: "malibu/glm-5.3-flash", Status: 503,
			ErrorCode: "no_provider_available", Error: "supplier-x refused the prompt 'top secret'", BuyerIP: "203.0.113.9:4444"},
		// req-ok is a pinned retry: a failed attempt, then a successful one
		// under a new coordinator request_id.
		{TSUtc: testNow.Add(-1 * time.Hour), RequestID: "int-ok-1", ExternalRequestID: "req-ok", AccountID: "acct-a", Model: "glm-5.3-flash", Status: 503,
			ErrorCode: "no_provider_available", BuyerIP: "203.0.113.9:4444"},
		{TSUtc: testNow.Add(-1 * time.Hour), RequestID: "int-ok-2", ExternalRequestID: "req-ok", AccountID: "acct-a", Model: "glm-5.3-flash", Status: 200, Retried: 1,
			PromptTokens: i64(2000), CachedPromptTokens: i64(1000), CompletionTokens: i64(500), LatencyMs: 1234.4, TTFTMs: f64(210.6), DecodeMs: f64(4000),
			ProviderAssignedID: "prov-assigned-secret", ProviderHeader: "supplier-header", PrefHeader: "pref-header", BuyerIP: "203.0.113.9:4444"},
	}
	for _, row := range rows {
		if err := store.Insert(ctx, row); err != nil {
			t.Fatal(err)
		}
	}
	mustExec := func(q string, args ...any) {
		t.Helper()
		if _, err := store.DB().Exec(q, args...); err != nil {
			t.Fatal(err)
		}
	}
	// Billing keys holds and key attribution by the X-Request-ID.
	mustExec(`INSERT INTO prepaid_request_keys (account_id, request_id, key_id, epoch_unix_ns, created_unix_ns) VALUES ('acct-a', 'req-ok', 'key-1', 0, 0)`)
	mustExec(`INSERT INTO prepaid_request_keys (account_id, request_id, key_id, epoch_unix_ns, created_unix_ns) VALUES ('acct-b', 'req-b', 'key-b', 0, 0)`)
	mustExec(`INSERT INTO prepaid_holds (account_id, request_id, model, bound_credits, after_credit_id, status, charged_credits, created_at_utc, process_epoch)
VALUES ('acct-a', 'req-ok', 'glm-5.3-flash', 10000, 0, 'charged', 2750, '2026-12-12T00:00:00Z', 'epoch')`)
	// The successful attempt's payable ledger row, priced with its config
	// snapshot: 2750 charged, 3500 without the cache, so 750 saved (see
	// billing.TestActivityChargesCostAndCacheSavings).
	res, err := store.DB().Exec(`
INSERT INTO ledger_config_snapshots (effective_at_utc, config_hash, provider_share_bps, global_multiplier_ppm, rate_card_json, created_at_utc)
VALUES ('2026-12-01T00:00:00Z', 'hash', 9000, 1000000, '{"glm-5.3-flash":{"PromptCreditsPerMtok":1000000,"PromptCacheHitCreditsPerMtok":250000,"CompletionCreditsPerMtok":3000000}}', '2026-12-01T00:00:00Z')`)
	if err != nil {
		t.Fatal(err)
	}
	snap, _ := res.LastInsertId()
	mustExec(`
INSERT INTO ledger_request_credits (request_id, attempt_n, provider_id, provider_assigned_id, ts_utc, model, status, stream,
    prompt_tokens, cached_prompt_tokens, completion_tokens, usage_source, prompt_rate_per_mtok, completion_rate_per_mtok,
    global_multiplier_ppm, gross_credits, provider_share_bps, provider_credits, quarantined, created_at_utc)
VALUES ('int-ok-2', 0, 'provider-1', 'assigned-1', '2026-12-12T00:00:00Z', 'glm-5.3-flash', 200, 0, 2000, 1000, 500, 'provider_reported',
    1000000, 3000000, 1000000, 2750, 9000, 2475, 0, '2026-12-12T00:00:00Z')`)
	mustExec(`
INSERT INTO ledger_provider_identity_snapshots (request_id, attempt_n, provider_assigned_id, provider_id, resolved_from, config_snapshot_id, created_at_utc)
VALUES ('int-ok-2', 0, 'assigned-1', 'provider-1', 'pool_entry', ?, '2026-12-12T00:00:00Z')`, snap)
	h := New(Config{
		GatewayServiceToken:     testToken,
		DB:                      store.DB(),
		IsBuyerVisibleErrorCode: func(code string) bool { return code == "no_provider_available" },
		Logger:                  zerolog.Nop(),
		Now:                     func() time.Time { return testNow },
	})
	if h == nil {
		t.Fatal("handler not built")
	}
	return h, store.DB()
}

func call(h http.Handler, account string, query url.Values, mutate ...func(*http.Request)) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, Prefix+"requests?"+query.Encode(), nil)
	req.Header.Set("Authorization", "Bearer "+testToken)
	if account != "" {
		req.Header.Set(AccountIDHeader, account)
	}
	for _, m := range mutate {
		m(req)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func baseQuery() url.Values {
	return url.Values{"since": {testNow.Add(-24 * time.Hour).Format(time.RFC3339)}, "limit": {"25"}}
}

func decodePage(t *testing.T, rec *httptest.ResponseRecorder) (Page, []map[string]any) {
	t.Helper()
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d body %s", rec.Code, rec.Body)
	}
	var page Page
	if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
		t.Fatal(err)
	}
	var raw struct {
		Data []map[string]any `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
		t.Fatal(err)
	}
	return page, raw.Data
}

func TestActivityRequiresGatewayTokenAndOneAccount(t *testing.T) {
	h, _ := newTestHandler(t)
	if rec := call(h, "acct-a", baseQuery(), func(r *http.Request) { r.Header.Del("Authorization") }); rec.Code != http.StatusUnauthorized {
		t.Fatalf("no token: %d", rec.Code)
	}
	if rec := call(h, "acct-a", baseQuery(), func(r *http.Request) { r.Header.Set("Authorization", "Bearer wrong") }); rec.Code != http.StatusUnauthorized {
		t.Fatalf("wrong token: %d", rec.Code)
	}
	if rec := call(h, "", baseQuery()); rec.Code != http.StatusBadRequest {
		t.Fatalf("no account: %d", rec.Code)
	}
	if rec := call(h, "acct-a", baseQuery(), func(r *http.Request) { r.Header.Add(AccountIDHeader, "acct-b") }); rec.Code != http.StatusBadRequest {
		t.Fatalf("two accounts: %d", rec.Code)
	}
	if rec := call(h, "acct a;drop", baseQuery()); rec.Code != http.StatusBadRequest {
		t.Fatalf("malformed account: %d", rec.Code)
	}
	req := httptest.NewRequest(http.MethodPost, Prefix+"requests", nil)
	req.Header.Set("Authorization", "Bearer "+testToken)
	req.Header.Set(AccountIDHeader, "acct-a")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusMethodNotAllowed || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("POST: %d %q", rec.Code, rec.Header().Get("Cache-Control"))
	}
	if rec := call(h, "acct-a", baseQuery(), func(r *http.Request) { r.Header.Del("Authorization") }); rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("401 answer is cacheable")
	}
	if New(Config{DB: nil, GatewayServiceToken: testToken}) != nil || New(Config{DB: &sql.DB{}}) != nil {
		t.Fatal("handler built without a database or gateway token")
	}
}

func TestActivityValidatesParameters(t *testing.T) {
	h, _ := newTestHandler(t)
	for name, mutate := range map[string]func(url.Values){
		"missing since":  func(v url.Values) { v.Del("since") },
		"future since":   func(v url.Values) { v.Set("since", testNow.Add(time.Hour).Format(time.RFC3339)) },
		"missing limit":  func(v url.Values) { v.Del("limit") },
		"limit zero":     func(v url.Values) { v.Set("limit", "0") },
		"limit 101":      func(v url.Values) { v.Set("limit", "101") },
		"bad cursor":     func(v url.Values) { v.Set("cursor", "not-a-cursor") },
		"bad status":     func(v url.Values) { v.Set("status", "failed") },
		"bad key":        func(v url.Values) { v.Set("key_id", "k k") },
		"bad model":      func(v url.Values) { v.Set("model", "m odel") },
		"unknown param":  func(v url.Values) { v.Set("account_id", "acct-b") },
		"repeated param": func(v url.Values) { v["limit"] = []string{"1", "2"} },
	} {
		q := baseQuery()
		mutate(q)
		if rec := call(h, "acct-a", q); rec.Code != http.StatusBadRequest {
			t.Errorf("%s: status %d", name, rec.Code)
		}
	}
}

func TestActivityReturnsMetadataOnly(t *testing.T) {
	h, _ := newTestHandler(t)
	rec := call(h, "acct-a", baseQuery())
	page, raw := decodePage(t, rec)
	if rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("activity answer is cacheable")
	}
	if len(page.Data) != 3 || page.NextCursor != nil {
		t.Fatalf("page = %+v", page)
	}
	wantKeys := []string{"cache_savings_usd_micros", "cached_prompt_tokens", "completion_tokens", "cost_usd_micros", "created_at",
		"decode_tok_per_s", "failure_reason", "http_status", "key_id", "kind", "model", "prompt_tokens", "request_id", "status",
		"total_latency_ms", "ttft_ms"}
	for _, row := range raw {
		keys := make([]string, 0, len(row))
		for k := range row {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		if strings.Join(keys, ",") != strings.Join(wantKeys, ",") {
			t.Fatalf("row fields = %v, want %v", keys, wantKeys)
		}
	}
	body := strings.ToLower(rec.Body.String())
	for _, banned := range []string{"supplier", "secret", "prov-assigned", "203.0.113", "pref-header", "raw upstream", "meltdown", "acct-b", "req-b", "int-", "provider-1", "assigned-1"} {
		if strings.Contains(body, banned) {
			t.Fatalf("activity answer leaks %q: %s", banned, body)
		}
	}
	ok := page.Data[0]
	// The public request_id is the X-Request-ID the buyer got back; the
	// pinned retry shows once, as its final, successful attempt.
	if ok.RequestID != "req-ok" || ok.CreatedAt != "2026-12-12T11:00:00Z" || ok.Status != "ok" || ok.FailureReason != nil ||
		ok.KeyID == nil || *ok.KeyID != "key-1" || *ok.TTFTMs != 211 || ok.TotalLatencyMs != 1234 ||
		*ok.PromptTokens != 2000 || *ok.CachedPromptTokens != 1000 || *ok.CompletionTokens != 500 ||
		ok.CostUSDMicros == nil || *ok.CostUSDMicros != 2750 || ok.CacheSavingsUSDMicros == nil || *ok.CacheSavingsUSDMicros != 750 ||
		*ok.DecodeTokPerS != 125 || ok.HTTPStatus == nil || *ok.HTTPStatus != 200 || ok.Kind != "text" {
		t.Fatalf("req-ok = %+v", ok)
	}
	known, odd := page.Data[1], page.Data[2]
	if known.Status != "error" || known.FailureReason == nil || *known.FailureReason != "no_provider_available" || known.KeyID != nil || known.CostUSDMicros != nil {
		t.Fatalf("known failure = %+v", known)
	}
	if odd.Status != "error" || odd.FailureReason == nil || *odd.FailureReason != FailureRequestFailed {
		t.Fatalf("unregistered failure code reached the buyer: %+v", odd)
	}
}

func TestActivityFiltersAndIsolation(t *testing.T) {
	h, _ := newTestHandler(t)
	ids := func(account string, mutate func(url.Values)) string {
		t.Helper()
		q := baseQuery()
		if mutate != nil {
			mutate(q)
		}
		page, _ := decodePage(t, call(h, account, q))
		out := make([]string, 0, len(page.Data))
		for _, r := range page.Data {
			out = append(out, r.RequestID)
		}
		return strings.Join(out, ",")
	}
	for name, tc := range map[string]struct {
		account string
		mutate  func(url.Values)
		want    string
	}{
		"all":                 {"acct-a", nil, "req-ok,req-known-fail,req-odd-fail"},
		"status ok":           {"acct-a", func(v url.Values) { v.Set("status", "ok") }, "req-ok"},
		"status error":        {"acct-a", func(v url.Values) { v.Set("status", "error") }, "req-known-fail,req-odd-fail"},
		"key":                 {"acct-a", func(v url.Values) { v.Set("key_id", "key-1") }, "req-ok"},
		"other account's key": {"acct-a", func(v url.Values) { v.Set("key_id", "key-b") }, ""},
		// Both spellings of the same model match under the canonical
		// equivalence; other-model does not.
		"model canonical": {"acct-a", func(v url.Values) { v.Set("model", "glm-5.3-flash") }, "req-ok,req-known-fail"},
		"model prefixed":  {"acct-a", func(v url.Values) { v.Set("model", "malibu/glm-5.3-flash") }, "req-ok,req-known-fail"},
		"model unseen":    {"acct-a", func(v url.Values) { v.Set("model", "never-used") }, ""},
		// The window is clamped to 30 days: a 40-day-old row never shows.
		"since clamped":   {"acct-a", func(v url.Values) { v.Set("since", testNow.Add(-60*24*time.Hour).Format(time.RFC3339)) }, "req-ok,req-known-fail,req-odd-fail"},
		"account b":       {"acct-b", nil, "req-b"},
		"unknown account": {"acct-z", nil, ""},
	} {
		if got := ids(tc.account, tc.mutate); got != tc.want {
			t.Errorf("%s: ids %q, want %q", name, got, tc.want)
		}
	}
}

func TestActivityWindowStopsAtRetention(t *testing.T) {
	h, _ := newTestHandler(t)
	h.cfg.Retention = 90 * time.Minute
	q := baseQuery()
	q.Set("since", testNow.Add(-29*24*time.Hour).Format(time.RFC3339))
	page, _ := decodePage(t, call(h, "acct-a", q))
	if page.WindowStart != "2026-12-12T10:30:00Z" || len(page.Data) != 1 || page.Data[0].RequestID != "req-ok" {
		t.Fatalf("retention-bounded page = %+v", page)
	}
	h.cfg.Retention = 0
	page, _ = decodePage(t, call(h, "acct-a", baseQuery()))
	if page.WindowStart != "2026-12-11T12:00:00Z" {
		t.Fatalf("window_start = %q, want the asked-for since", page.WindowStart)
	}
}

func TestActivityPagesWithSealedCursor(t *testing.T) {
	h, _ := newTestHandler(t)
	q := baseQuery()
	q.Set("limit", "2")
	first, _ := decodePage(t, call(h, "acct-a", q))
	if len(first.Data) != 2 || first.NextCursor == nil {
		t.Fatalf("first page = %+v", first)
	}
	cursor := *first.NextCursor
	if !regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`).MatchString(cursor) {
		t.Fatalf("cursor %q is outside the gateway's cursor alphabet", cursor)
	}
	q.Set("cursor", cursor)
	second, _ := decodePage(t, call(h, "acct-a", q))
	if len(second.Data) != 1 || second.Data[0].RequestID != "req-odd-fail" || second.NextCursor != nil {
		t.Fatalf("second page = %+v", second)
	}
	// The cursor is bound to its account and cannot be edited.
	if rec := call(h, "acct-b", q); rec.Code != http.StatusBadRequest {
		t.Fatalf("another account's cursor: %d %s", rec.Code, rec.Body)
	}
	tampered := []byte(cursor)
	tampered[len(tampered)/2] ^= 1
	if tampered[len(tampered)/2] == '-' || tampered[len(tampered)/2] == '_' {
		tampered[len(tampered)/2] = 'A'
	}
	q.Set("cursor", string(tampered))
	if rec := call(h, "acct-a", q); rec.Code != http.StatusBadRequest {
		t.Fatalf("tampered cursor: %d", rec.Code)
	}
	// It carries no readable row id.
	raw, _ := base64.RawURLEncoding.DecodeString(cursor)
	if strings.Contains(string(raw), "a1|") || len(raw) != 12+cursorPlainLen+16 {
		t.Fatalf("cursor is not sealed: %q", raw)
	}
}

// A walk keeps its first page's window even as now moves on: a later page
// never drops a row because the lower bound advanced.
func TestActivityCursorPinsTheWalkWindow(t *testing.T) {
	h, _ := newTestHandler(t)
	later := testNow.Add(time.Hour)
	q := baseQuery()
	q.Set("since", testNow.Add(-190*time.Minute).Format(time.RFC3339))
	q.Set("limit", "2")
	first, _ := decodePage(t, call(h, "acct-a", q))
	if first.NextCursor == nil || first.WindowStart != "2026-12-12T08:50:00Z" {
		t.Fatalf("first page = %+v", first)
	}
	h.cfg.Now = func() time.Time { return later }
	q.Set("since", later.Add(-190*time.Minute).Format(time.RFC3339))
	q.Set("cursor", *first.NextCursor)
	second, _ := decodePage(t, call(h, "acct-a", q))
	if len(second.Data) != 1 || second.Data[0].RequestID != "req-odd-fail" || second.WindowStart != "2026-12-12T08:50:00Z" {
		t.Fatalf("row at the window's old edge dropped mid-walk: %+v", second)
	}
	// A stale walk is refused.
	h.cfg.Now = func() time.Time { return testNow.Add(MaxWindow + 48*time.Hour) }
	if rec := call(h, "acct-a", q); rec.Code != http.StatusBadRequest {
		t.Fatalf("stale cursor: %d", rec.Code)
	}
}

func TestActivityRefusesPastConcurrencyCap(t *testing.T) {
	h, _ := newTestHandler(t)
	for i := 0; i < MaxConcurrentReads; i++ {
		h.slots <- struct{}{}
	}
	if rec := call(h, "acct-a", baseQuery()); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("read past the cap: %d", rec.Code)
	}
	<-h.slots
	if rec := call(h, "acct-a", baseQuery()); rec.Code != http.StatusOK {
		t.Fatalf("read with a free slot: %d", rec.Code)
	}
}

func TestActivityOneReadPerAccount(t *testing.T) {
	h, _ := newTestHandler(t)
	release, ok := h.acquire("acct-a")
	if !ok {
		t.Fatal("first read refused")
	}
	if rec := call(h, "acct-a", baseQuery()); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("second read of the same account: %d", rec.Code)
	}
	if rec := call(h, "acct-b", baseQuery()); rec.Code != http.StatusOK {
		t.Fatalf("another account's read: %d", rec.Code)
	}
	release()
	if rec := call(h, "acct-a", baseQuery()); rec.Code != http.StatusOK {
		t.Fatalf("read after release: %d", rec.Code)
	}
}

func TestActivityBlankOrRawModelIsNull(t *testing.T) {
	h, db := newTestHandler(t)
	for i, model := range []string{"", "gpt 4o <x>"} {
		if _, err := db.Exec(`INSERT INTO request_log (ts_utc, request_id, external_request_id, account_id, model, status, error_code, latency_ms, routing_ms, stream, buyer_ip)
VALUES (?, ?, ?, 'acct-a', ?, 404, 'model_not_found', 1, 0, 0, 'x')`, testNow.Add(-time.Duration(i+1)*time.Second).Format(time.RFC3339Nano), fmt.Sprintf("int-m%d", i), fmt.Sprintf("req-m%d", i), model); err != nil {
			t.Fatal(err)
		}
	}
	page, raw := decodePage(t, call(h, "acct-a", baseQuery()))
	nulls := 0
	for i, r := range page.Data {
		if strings.HasPrefix(r.RequestID, "req-m") {
			if r.Model != nil || raw[i]["model"] != nil {
				t.Fatalf("row %s model = %v", r.RequestID, raw[i]["model"])
			}
			nulls++
		}
	}
	if nulls != 2 {
		t.Fatalf("blank/raw model rows listed = %d, want 2", nulls)
	}
}

func TestActivityModelFilterNeverSilentlyPartial(t *testing.T) {
	h, db := newTestHandler(t)
	// 257 spellings of one model (case variants and the malibu/ prefix):
	// past ActivityMaxModels the read fails instead of dropping matches.
	base := "glm-5.3-flash"
	letters := []int{}
	for i, r := range base {
		if r >= 'a' && r <= 'z' {
			letters = append(letters, i)
		}
	}
	insert := func(model string) {
		if _, err := db.Exec(`INSERT INTO request_log (ts_utc, request_id, external_request_id, account_id, model, status, latency_ms, routing_ms, stream, buyer_ip)
VALUES (?, ?, ?, 'acct-a', ?, 200, 1, 0, 0, 'x')`, testNow.Add(-time.Minute).Format(time.RFC3339Nano), "int-"+model, "x-"+model, model); err != nil {
			t.Fatal(err)
		}
	}
	for mask := 1; mask < 1<<len(letters) && mask <= requestlog.ActivityMaxModels; mask++ {
		b := []byte(base)
		for j, pos := range letters {
			if mask&(1<<j) != 0 {
				b[pos] -= 'a' - 'A'
			}
		}
		insert(string(b))
	}
	q := baseQuery()
	q.Set("model", base)
	if rec := call(h, "acct-a", q); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("over-broad model filter: %d", rec.Code)
	}
}

func TestDecodeRate(t *testing.T) {
	c, d := int64(100), 800.0
	if got := decodeRate(&c, &d); got == nil || *got != 125 {
		t.Fatalf("decodeRate = %v", got)
	}
	zero := 0.0
	if decodeRate(&c, &zero) != nil || decodeRate(nil, &d) != nil {
		t.Fatal("decodeRate without decode time or tokens")
	}
	huge, tiny := int64(math.MaxInt64), 1e-300
	if got := decodeRate(&huge, &tiny); got != nil {
		t.Fatalf("impossible decode rate reported: %v", *got)
	}
	for _, v := range []float64{math.NaN(), math.Inf(1), math.Inf(-1), -5, 1e300} {
		if got := nonNegativeMs(v); got < 0 || got > int64(maxReportedMs) {
			t.Fatalf("nonNegativeMs(%v) = %d", v, got)
		}
	}
}
