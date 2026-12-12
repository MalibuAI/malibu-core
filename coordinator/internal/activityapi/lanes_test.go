package activityapi

import (
	"database/sql"
	"fmt"
	"math/rand"
	"net/http"
	"net/url"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/billing"
	"github.com/augstar/macprovider-coordinator/internal/requestlog"
	"github.com/rs/zerolog"
)

// Routed (router-backend, TEE) and media lanes (malibu-core#169).

type routedFixture struct {
	account, requestID, model, funding, reason, key string
	created, charged                                time.Time
	prompt, cached, completion, gross, bound        int64
}

var fixtureSeq int

func addRouted(t *testing.T, db *sql.DB, f routedFixture) {
	t.Helper()
	fixtureSeq++
	hold := fmt.Sprintf("rh-%d", fixtureSeq)
	if f.funding == "" {
		f.funding = "prepaid"
	}
	if f.reason == "" {
		f.reason = "completed"
	}
	if f.bound == 0 {
		f.bound = 10000
	}
	if f.charged.IsZero() {
		f.charged = f.created.Add(1500 * time.Millisecond)
	}
	day := f.created.UTC().Format("2006-01-02")
	exec(t, db, `INSERT INTO routed_holds (hold_id, account_id, request_id, model, normalized_model, funding, day,
    max_prompt_tokens, max_output_tokens, bound_credits, prompt_rate_per_mtok, prompt_cache_hit_rate_per_mtok,
    completion_rate_per_mtok, global_multiplier_ppm, status, created_at, closed_at)
VALUES (?, ?, ?, ?, ?, ?, ?, 100000, 100000, ?, 1000000, 250000, 3000000, 1000000, 'closed', ?, ?)`,
		hold, f.account, f.requestID, f.model, f.model, f.funding, day, f.bound,
		f.created.UTC().Format(time.RFC3339Nano), f.charged.UTC().Format(time.RFC3339Nano))
	exec(t, db, `INSERT INTO routed_billing_charges (hold_id, request_id, account_id, model, normalized_model, funding, day,
    prompt_tokens, completion_tokens, cached_prompt_tokens, prompt_rate_per_mtok, prompt_cache_hit_rate_per_mtok,
    completion_rate_per_mtok, global_multiplier_ppm, gross_credits, operator_credits, settle_reason, charged_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 1000000, 250000, 3000000, 1000000, ?, ?, ?, ?)`,
		hold, f.requestID, f.account, f.model, f.model, f.funding, day,
		f.prompt, f.completion, f.cached, f.gross, f.gross, f.reason, f.charged.UTC().Format(time.RFC3339Nano))
	if f.key != "" {
		exec(t, db, `INSERT INTO prepaid_request_keys (account_id, request_id, key_id, epoch_unix_ns, created_unix_ns) VALUES (?, ?, ?, 0, 0)`,
			f.account, f.requestID, f.key)
	}
}

type mediaFixture struct {
	account, requestID, model, kind, funding, outcome, key string
	created                                                time.Time
	held, billed, unit                                     int64
}

func addMedia(t *testing.T, db *sql.DB, f mediaFixture) {
	t.Helper()
	fixtureSeq++
	hold := fmt.Sprintf("mh-%d", fixtureSeq)
	if f.funding == "" {
		f.funding = "prepaid"
	}
	if f.outcome == "" {
		f.outcome = "succeeded"
	}
	if f.kind == "" {
		f.kind = "image"
	}
	if f.held == 0 {
		f.held, f.unit = 1, 40000
	}
	if f.outcome == "succeeded" && f.billed == 0 {
		f.billed = f.held
	}
	day := f.created.UTC().Format("2006-01-02")
	created := f.created.UTC().Format(time.RFC3339Nano)
	charged := f.created.Add(20 * time.Second).UTC().Format(time.RFC3339Nano)
	exec(t, db, `INSERT INTO media_holds (hold_id, account_id, request_id, model, kind, size, quality, funding, day,
    max_units, unit_credits, bound_credits, rate_card_sha256, key_id, status, created_at, closed_at)
VALUES (?, ?, ?, ?, ?, '1024x1024', 'hd', ?, ?, ?, ?, ?, 'ratecardsha-secret', ?, 'closed', ?, ?)`,
		hold, f.account, f.requestID, f.model, f.kind, f.funding, day, f.held, f.unit, f.held*f.unit, f.key, created, charged)
	exec(t, db, `INSERT INTO media_billing_charges (hold_id, request_id, account_id, model, kind, size, quality, funding, day,
    held_units, billed_units, unit_credits, bound_credits, gross_credits, refunded_credits, operator_credits, outcome, charged_at)
VALUES (?, ?, ?, ?, ?, '1024x1024', 'hd', ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		hold, f.requestID, f.account, f.model, f.kind, f.funding, day, f.held, f.billed, f.unit, f.held*f.unit,
		f.billed*f.unit, (f.held-f.billed)*f.unit, f.billed*f.unit, f.outcome, charged)
}

func exec(t *testing.T, db *sql.DB, q string, args ...any) {
	t.Helper()
	if _, err := db.Exec(q, args...); err != nil {
		t.Fatal(err)
	}
}

func registeredCodes(code string) bool {
	switch code {
	case "no_provider_available", "request_canceled", "provider_timeout", "provider_error":
		return true
	}
	return false
}

// seedLanes adds routed and media rows to newTestHandler's fleet rows.
func seedLanes(t *testing.T, db *sql.DB) {
	addRouted(t, db, routedFixture{account: "acct-a", requestID: "req-routed-ok", model: "kimi-k3", key: "key-1",
		created: testNow.Add(-90 * time.Minute), prompt: 2000, cached: 1000, completion: 500, gross: 2750})
	addRouted(t, db, routedFixture{account: "acct-a", requestID: "req-routed-gone", model: "kimi-k3", funding: "allowance",
		reason: "client_disconnect", created: testNow.Add(-30 * time.Minute), prompt: 100, completion: 0, gross: 100})
	addRouted(t, db, routedFixture{account: "acct-b", requestID: "req-routed-b", model: "kimi-k3", key: "key-b",
		created: testNow.Add(-20 * time.Minute), prompt: 10, completion: 10, gross: 40})
	addMedia(t, db, mediaFixture{account: "acct-a", requestID: "img_media-ok", model: "image-model-1", key: "key-1",
		created: testNow.Add(-150 * time.Minute)})
	addMedia(t, db, mediaFixture{account: "acct-a", requestID: "video_cancel", model: "video-model-1", kind: "video",
		outcome: "cancelled", held: 8, unit: 50000, created: testNow.Add(-10 * time.Minute)})
}

func TestActivityListsRoutedAndMediaLanes(t *testing.T) {
	h, db := newTestHandler(t)
	h.cfg.IsBuyerVisibleErrorCode = registeredCodes
	seedLanes(t, db)
	rec := call(h, "acct-a", baseQuery())
	page, _ := decodePage(t, rec)
	var ids []string
	byID := map[string]Request{}
	for _, r := range page.Data {
		ids = append(ids, r.RequestID)
		byID[r.RequestID] = r
	}
	want := "video_cancel,req-routed-gone,req-ok,req-routed-ok,req-known-fail,img_media-ok,req-odd-fail"
	if got := strings.Join(ids, ","); got != want {
		t.Fatalf("rows = %s, want %s", got, want)
	}
	ok := byID["req-routed-ok"]
	if ok.Kind != "text" || ok.Status != "ok" || ok.HTTPStatus != nil || ok.KeyID == nil || *ok.KeyID != "key-1" ||
		ok.Model == nil || *ok.Model != "kimi-k3" || ok.TotalLatencyMs != 1500 || ok.TTFTMs != nil ||
		*ok.PromptTokens != 2000 || *ok.CachedPromptTokens != 1000 || *ok.CompletionTokens != 500 ||
		ok.CostUSDMicros == nil || *ok.CostUSDMicros != 2750 ||
		ok.CacheSavingsUSDMicros == nil || *ok.CacheSavingsUSDMicros != 750 || ok.FailureReason != nil {
		t.Fatalf("routed ok row = %+v", ok)
	}
	gone := byID["req-routed-gone"]
	if gone.Status != "error" || gone.FailureReason == nil || *gone.FailureReason != "request_canceled" ||
		gone.CostUSDMicros != nil || gone.KeyID != nil {
		t.Fatalf("allowance-funded disconnect row = %+v", gone)
	}
	img := byID["img_media-ok"]
	if img.Kind != "image" || img.Status != "ok" || img.CostUSDMicros == nil || *img.CostUSDMicros != 40000 ||
		img.PromptTokens != nil || img.CacheSavingsUSDMicros != nil || img.KeyID == nil || *img.KeyID != "key-1" {
		t.Fatalf("image row = %+v", img)
	}
	vid := byID["video_cancel"]
	if vid.Kind != "video" || vid.Status != "error" || *vid.FailureReason != "request_canceled" ||
		vid.CostUSDMicros == nil || *vid.CostUSDMicros != 0 || vid.TotalLatencyMs != 20000 {
		t.Fatalf("cancelled video row = %+v", vid)
	}
	if byID["req-ok"].Kind != "text" {
		t.Fatalf("fleet row kind = %q", byID["req-ok"].Kind)
	}
	// ZDR: nothing of the line items' internals reaches the wire.
	body := rec.Body.String()
	for _, leak := range []string{"client_disconnect", "1024x1024", "ratecardsha-secret", "rh-", "mh-", "allowance", "req-routed-b", "\"hd\""} {
		if strings.Contains(body, leak) {
			t.Fatalf("response carries %q: %s", leak, body)
		}
	}
}

func TestActivityLaneFilters(t *testing.T) {
	h, db := newTestHandler(t)
	h.cfg.IsBuyerVisibleErrorCode = registeredCodes
	seedLanes(t, db)
	list := func(set map[string]string) string {
		t.Helper()
		q := baseQuery()
		for k, v := range set {
			q.Set(k, v)
		}
		page, _ := decodePage(t, call(h, "acct-a", q))
		var ids []string
		for _, r := range page.Data {
			ids = append(ids, r.RequestID)
		}
		return strings.Join(ids, ",")
	}
	for _, tc := range []struct {
		set  map[string]string
		want string
	}{
		{map[string]string{"key_id": "key-1"}, "req-ok,req-routed-ok,img_media-ok"},
		{map[string]string{"status": "error"}, "video_cancel,req-routed-gone,req-known-fail,req-odd-fail"},
		{map[string]string{"status": "ok"}, "req-ok,req-routed-ok,img_media-ok"},
		{map[string]string{"model": "KIMI-K3"}, "req-routed-gone,req-routed-ok"},
		{map[string]string{"model": "video-model-1"}, "video_cancel"},
		{map[string]string{"model": "kimi-k3", "status": "ok"}, "req-routed-ok"},
		{map[string]string{"model": "no-such-model"}, ""},
		{map[string]string{"key_id": "key-b"}, ""},
	} {
		if got := list(tc.set); got != tc.want {
			t.Errorf("%v: rows = %s, want %s", tc.set, got, tc.want)
		}
	}
	// The other account sees only its own routed row and its fleet row.
	page, _ := decodePage(t, call(h, "acct-b", baseQuery()))
	if len(page.Data) != 2 || page.Data[0].RequestID != "req-routed-b" || page.Data[1].RequestID != "req-b" {
		t.Fatalf("acct-b rows = %+v", page.Data)
	}
}

// A fleet request refused before dispatch that spilled over to the routed
// lane under the same request id is listed once, as its routed row.
func TestActivitySpilloverListedOnce(t *testing.T) {
	h, db := newTestHandler(t)
	exec(t, db, `INSERT INTO request_log (ts_utc, request_id, external_request_id, account_id, model, status, error_code, latency_ms, routing_ms, stream, buyer_ip)
VALUES (?, 'int-spill', 'req-spill', 'acct-a', 'kimi-k3', 503, 'no_provider_available', 1, 0, 0, 'x')`, testNow.Add(-5*time.Minute).Format(time.RFC3339Nano))
	addRouted(t, db, routedFixture{account: "acct-a", requestID: "req-spill", model: "kimi-k3",
		created: testNow.Add(-5 * time.Minute), prompt: 10, completion: 10, gross: 40})
	for _, limit := range []string{"1", "25"} {
		seen := 0
		q := baseQuery()
		q.Set("limit", limit)
		for {
			page, _ := decodePage(t, call(h, "acct-a", q))
			for _, r := range page.Data {
				if r.RequestID == "req-spill" {
					seen++
					if r.Status != "ok" || r.HTTPStatus != nil {
						t.Fatalf("spillover shown as its fleet attempt: %+v", r)
					}
				}
			}
			if page.NextCursor == nil {
				break
			}
			q.Set("cursor", *page.NextCursor)
		}
		if seen != 1 {
			t.Fatalf("limit %s: spillover request listed %d times", limit, seen)
		}
	}
}

// Every walk, at every page size, lists each row exactly once, in the order
// of a single full page, and a row written mid-walk joins no later page.
func TestActivityUnifiedWalkIsExact(t *testing.T) {
	h, db := newTestHandler(t)
	rng := rand.New(rand.NewSource(169))
	// Lanes are written in time order, as production writes them: a row is
	// written when its request settles.
	offsets := rng.Perm(20 * 60)[:60]
	sort.Sort(sort.Reverse(sort.IntSlice(offsets)))
	for i := 0; i < 60; i++ {
		at := testNow.Add(-time.Duration(offsets[i]) * time.Minute)
		id := "w" + strconv.Itoa(i)
		switch i % 3 {
		case 0:
			exec(t, db, `INSERT INTO request_log (ts_utc, request_id, external_request_id, account_id, model, status, latency_ms, routing_ms, stream, buyer_ip)
VALUES (?, ?, ?, 'acct-a', 'glm-5.3-flash', 200, 1, 0, 0, 'x')`, at.Format(time.RFC3339Nano), "int-"+id, "req-"+id)
		case 1:
			addRouted(t, db, routedFixture{account: "acct-a", requestID: "req-" + id, model: "kimi-k3", created: at, prompt: 1, completion: 1, gross: 4})
		default:
			addMedia(t, db, mediaFixture{account: "acct-a", requestID: "img_" + id, model: "image-model-1", created: at})
		}
	}
	rows := 63
	for _, limit := range []int{1, 2, 3, 7, 64} {
		full, _ := decodePage(t, call(h, "acct-a", url.Values{"since": {testNow.Add(-24 * time.Hour).Format(time.RFC3339)}, "limit": {"100"}}))
		if full.NextCursor != nil || len(full.Data) != rows {
			t.Fatalf("full page: %d rows, want %d, next %v", len(full.Data), rows, full.NextCursor != nil)
		}
		var want []string
		prev := ""
		for _, r := range full.Data {
			want = append(want, r.RequestID)
			// newTestHandler's own fleet rows were written first, with
			// later times; the walk's rows were written in time order.
			if strings.Contains(r.RequestID, "_w") || strings.HasPrefix(r.RequestID, "req-w") {
				if prev != "" && r.CreatedAt > prev {
					t.Fatalf("lanes merged out of time order: %s after %s", r.CreatedAt, prev)
				}
				prev = r.CreatedAt
			}
		}
		rows += 2
		q := baseQuery()
		q.Set("limit", strconv.Itoa(limit))
		var got []string
		for pages := 0; ; pages++ {
			if pages > 200 {
				t.Fatalf("limit %d: walk does not end", limit)
			}
			page, _ := decodePage(t, call(h, "acct-a", q))
			if len(page.Data) == 0 && page.NextCursor != nil {
				t.Fatalf("limit %d: empty page with a cursor", limit)
			}
			for _, r := range page.Data {
				got = append(got, r.RequestID)
			}
			if pages == 0 {
				// Written after the walk began, in every lane.
				addRouted(t, db, routedFixture{account: "acct-a", requestID: fmt.Sprintf("req-late-%d", limit), model: "kimi-k3", created: testNow, prompt: 1, completion: 1, gross: 4})
				addMedia(t, db, mediaFixture{account: "acct-a", requestID: fmt.Sprintf("img_late-%d", limit), model: "image-model-1", created: testNow})
			}
			if page.NextCursor == nil {
				break
			}
			q.Set("cursor", *page.NextCursor)
		}
		if strings.Join(got, ",") != strings.Join(want, ",") {
			t.Fatalf("limit %d walk:\n got %v\nwant %v", limit, got, want)
		}
	}
}

func TestActivityCursorRejectsSpentWalk(t *testing.T) {
	h, _ := newTestHandler(t)
	var done cursor
	for i := range done.pos {
		done.pos[i] = laneDone
	}
	done.since = testNow.Add(-time.Hour)
	sealed, err := h.sealCursor("acct-a", done)
	if err != nil {
		t.Fatal(err)
	}
	q := baseQuery()
	q.Set("cursor", sealed)
	if rec := call(h, "acct-a", q); rec.Code != http.StatusBadRequest {
		t.Fatalf("spent cursor: %d", rec.Code)
	}
	open := done
	open.pos[laneMedia] = 0
	sealed, _ = h.sealCursor("acct-a", open)
	q.Set("cursor", sealed)
	if rec := call(h, "acct-a", q); rec.Code != http.StatusBadRequest {
		t.Fatalf("cursor with a zero position: %d", rec.Code)
	}
}

func emptyHandler(t *testing.T) (*Handler, *sql.DB) {
	t.Helper()
	store, err := requestlog.OpenStore(filepath.Join(t.TempDir(), "coordinator.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if _, err := billing.NewStore(store.DB()); err != nil {
		t.Fatal(err)
	}
	h := New(Config{GatewayServiceToken: testToken, DB: store.DB(),
		IsBuyerVisibleErrorCode: registeredCodes, Logger: zerolog.Nop(), Now: func() time.Time { return testNow }})
	return h, store.DB()
}

func fleet(t *testing.T, db *sql.DB, ext string, at time.Time, status int, code string, providerAssigned string) {
	t.Helper()
	exec(t, db, `INSERT INTO request_log (ts_utc, request_id, external_request_id, account_id, model, status, error_code, latency_ms, routing_ms, stream, buyer_ip, provider_assigned_id)
VALUES (?, ?, ?, 'acct-a', 'kimi-k3', ?, ?, 1, 0, 0, 'x', ?)`, at.UTC().Format(time.RFC3339Nano), fmt.Sprintf("int-%s-%d", ext, rand.Int63()), ext, status, code, providerAssigned)
}

type walkResult struct {
	ids        []string
	emptyPages int
	pages      int
}

func walk(t *testing.T, h *Handler, limit int, extra url.Values, between func(page int)) walkResult {
	t.Helper()
	q := baseQuery()
	q.Set("limit", strconv.Itoa(limit))
	for k, v := range extra {
		q[k] = v
	}
	var out walkResult
	for p := 0; ; p++ {
		if p > 500 {
			t.Fatalf("walk does not end")
		}
		page, _ := decodePage(t, call(h, "acct-a", q))
		out.pages++
		if len(page.Data) == 0 && page.NextCursor != nil {
			out.emptyPages++
		}
		for _, r := range page.Data {
			out.ids = append(out.ids, r.RequestID)
		}
		if between != nil {
			between(p)
		}
		if page.NextCursor == nil {
			return out
		}
		q.Set("cursor", *page.NextCursor)
	}
}

// a routed settle written mid-walk for a spillover request whose
// failed fleet attempt has not been paged yet hides the fleet row, while
// the routed row is above the walk's pinned routed position: the request
// is listed zero times.
func TestActivitySpilloverSettledMidWalkListedOnce(t *testing.T) {
	h, db := emptyHandler(t)
	fleet(t, db, "req-old", testNow.Add(-30*time.Minute), 200, "", "p")
	fleet(t, db, "req-spill", testNow.Add(-10*time.Minute), 503, "no_provider_available", "")
	fleet(t, db, "req-new", testNow.Add(-1*time.Minute), 200, "", "p")
	got := walk(t, h, 1, nil, func(p int) {
		if p == 0 {
			// The routed leg of req-spill (admitted before the walk) settles now.
			addRouted(t, db, routedFixture{account: "acct-a", requestID: "req-spill", model: "kimi-k3",
				created: testNow.Add(-10*time.Minute + time.Second), charged: testNow, prompt: 1, completion: 1, gross: 4})
		}
	})
	t.Logf("walk ids: %v", got.ids)
	n := 0
	for _, id := range got.ids {
		if id == "req-spill" {
			n++
		}
	}
	if n != 1 {
		t.Errorf("req-spill listed %d times (want 1)", n)
	}
}

// a fleet retry (new attempt row, same X-Request-ID) written mid-walk
// hides the request's older attempt; the new row is above the pinned fleet
// position, so the request vanishes from the walk. (Pre-existing #156
// behaviour, still reachable.)
func TestActivityFleetRetryMidWalkListedOnce(t *testing.T) {
	h, db := emptyHandler(t)
	fleet(t, db, "req-r", testNow.Add(-20*time.Minute), 502, "provider_error", "p")
	fleet(t, db, "req-new", testNow.Add(-1*time.Minute), 200, "", "p")
	got := walk(t, h, 1, nil, func(p int) {
		if p == 0 {
			fleet(t, db, "req-r", testNow.Add(-20*time.Minute), 200, "", "p2")
		}
	})
	t.Logf("walk ids: %v", got.ids)
	if strings.Count(strings.Join(got.ids, ","), "req-r") != 1 {
		t.Errorf("req-r listed %d times (want 1)", strings.Count(strings.Join(got.ids, ","), "req-r"))
	}
}

// an empty page with a next_cursor (the lane's whole fetch is
// hidden spillover rows) followed by a non-empty page.
func TestActivityNoEmptyPageWithCursor(t *testing.T) {
	h, db := emptyHandler(t)
	fleet(t, db, "req-w", testNow.Add(-60*time.Minute), 200, "", "p")
	fleet(t, db, "req-a", testNow.Add(-10*time.Minute-time.Second), 503, "no_provider_available", "")
	fleet(t, db, "req-z", testNow.Add(-10*time.Minute-500*time.Millisecond), 200, "", "p")
	addRouted(t, db, routedFixture{account: "acct-a", requestID: "req-a", model: "kimi-k3",
		created: testNow.Add(-10 * time.Minute), prompt: 1, completion: 1, gross: 4})
	got := walk(t, h, 1, nil, nil)
	t.Logf("walk ids: %v pages=%d empty-with-cursor=%d", got.ids, got.pages, got.emptyPages)
	if got.emptyPages > 0 {
		t.Errorf("%d empty page(s) carried a next_cursor", got.emptyPages)
	}
}

// Lanes merge on when requests were recorded: a long request admitted early
// and settled late is listed by its settlement, and does not hold back the
// rest of its lane.
func TestActivityMergesByRecordingTime(t *testing.T) {
	h, db := emptyHandler(t)
	addRouted(t, db, routedFixture{account: "acct-a", requestID: "req-short", model: "kimi-k3",
		created: testNow.Add(-5 * time.Minute), charged: testNow.Add(-5*time.Minute + 2*time.Second), prompt: 1, completion: 1, gross: 4})
	addRouted(t, db, routedFixture{account: "acct-a", requestID: "req-long", model: "kimi-k3",
		created: testNow.Add(-20 * time.Minute), charged: testNow, prompt: 1, completion: 1, gross: 4})
	fleet(t, db, "req-f15", testNow.Add(-15*time.Minute), 200, "", "p")
	fleet(t, db, "req-f10", testNow.Add(-10*time.Minute), 200, "", "p")
	page, _ := decodePage(t, call(h, "acct-a", baseQuery()))
	var ids []string
	for _, r := range page.Data {
		ids = append(ids, r.RequestID)
	}
	if got := strings.Join(ids, ","); got != "req-long,req-short,req-f10,req-f15" {
		t.Fatalf("order = %s", got)
	}
}

// A walk at any page size lists exactly what one full page lists, with
// spillovers and settlement order unlike admission order.
func TestActivityWalksMatchOnePage(t *testing.T) {
	bad := 0
	for seed := int64(1); seed <= 150 && bad < 3; seed++ {
		h, db := emptyHandler(t)
		rng := rand.New(rand.NewSource(seed))
		type ev struct {
			kind int
			id   string
			at   time.Time
		}
		var evs []ev
		n := 4 + rng.Intn(10)
		for i := 0; i < n; i++ {
			at := testNow.Add(-time.Duration(1+rng.Intn(600)) * time.Second)
			id := fmt.Sprintf("r%d", i)
			switch rng.Intn(4) {
			case 0:
				evs = append(evs, ev{0, id, at})
			case 1: // spillover: fleet failure + routed row
				evs = append(evs, ev{1, id, at})
			case 2:
				evs = append(evs, ev{2, id, at})
			default:
				evs = append(evs, ev{3, id, at})
			}
		}
		rng.Shuffle(len(evs), func(i, j int) { evs[i], evs[j] = evs[j], evs[i] })
		for _, e := range evs {
			switch e.kind {
			case 0:
				fleet(t, db, e.id, e.at, 200, "", "p")
			case 1:
				fleet(t, db, e.id, e.at, 503, "no_provider_available", "")
				addRouted(t, db, routedFixture{account: "acct-a", requestID: e.id, model: "kimi-k3", created: e.at.Add(time.Second), prompt: 1, completion: 1, gross: 4})
			case 2:
				addRouted(t, db, routedFixture{account: "acct-a", requestID: e.id, model: "kimi-k3", created: e.at, prompt: 1, completion: 1, gross: 4})
			case 3:
				addMedia(t, db, mediaFixture{account: "acct-a", requestID: "img_" + e.id, model: "image-model-1", created: e.at})
			}
		}
		full := walk(t, h, 100, nil, nil)
		for limit := 1; limit <= 4; limit++ {
			w := walk(t, h, limit, nil, nil)
			if strings.Join(w.ids, ",") != strings.Join(full.ids, ",") || w.emptyPages > 0 {
				bad++
				t.Errorf("seed %d limit %d:\n full %v\n walk %v (empty-with-cursor pages %d)", seed, limit, full.ids, w.ids, w.emptyPages)
				break
			}
		}
	}
}
