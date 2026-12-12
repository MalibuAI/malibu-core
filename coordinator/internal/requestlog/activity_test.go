package requestlog

import (
	"context"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"
)

// activityFixture writes request_log rows for two accounts plus a key
// attribution table shaped like billing's prepaid_request_keys.
func activityFixture(t *testing.T) (*Store, time.Time) {
	t.Helper()
	store := openTestStore(t)
	t.Cleanup(func() { _ = store.Close() })
	ctx := context.Background()
	if _, err := store.DB().ExecContext(ctx, `
CREATE TABLE prepaid_request_keys (
    account_id TEXT NOT NULL,
    request_id TEXT NOT NULL,
    key_id TEXT NOT NULL,
    epoch_unix_ns INTEGER NOT NULL DEFAULT 0,
    base_credits INTEGER NOT NULL DEFAULT 0,
    counted_credits INTEGER NOT NULL DEFAULT 0,
    open_hold INTEGER NOT NULL DEFAULT 0,
    created_unix_ns INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY(account_id, request_id))`); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	i64 := func(v int64) *int64 { return &v }
	f64 := func(v float64) *float64 { return &v }
	insert := func(row Row, keyID string) {
		t.Helper()
		if row.BuyerIP == "" {
			row.BuyerIP = "198.51.100.7:1"
		}
		if err := store.Insert(ctx, row); err != nil {
			t.Fatal(err)
		}
		if keyID != "" {
			// Billing attributes under the X-Request-ID (AdmitPrepaidForKey).
			if _, err := store.DB().ExecContext(ctx, `INSERT OR IGNORE INTO prepaid_request_keys(account_id, request_id, key_id) VALUES (?, ?, ?)`, row.AccountID, row.ExternalRequestID, keyID); err != nil {
				t.Fatal(err)
			}
		}
	}
	// Rows are written in completion order. Each attempt has its own
	// coordinator request_id; the logical request is the X-Request-ID
	// (ExternalRequestID), which billing keys attribution by.
	// Outside a 24h window.
	insert(Row{TSUtc: now.Add(-48 * time.Hour), RequestID: "int-a5", ExternalRequestID: "a5", AccountID: "acct-a", Model: "glm-5.3-flash", Status: 200}, "key-1")
	// a4 is a pinned retry: the first attempt failed, the second, with a new
	// coordinator request_id, succeeded.
	insert(Row{TSUtc: now.Add(-3 * time.Hour), RequestID: "int-a4-1", ExternalRequestID: "a4", AccountID: "acct-a", Model: "glm-5.3-flash", Status: 503, ErrorCode: "no_provider_available"}, "key-2")
	insert(Row{TSUtc: now.Add(-3 * time.Hour), RequestID: "int-a4-2", ExternalRequestID: "a4", AccountID: "acct-a", Model: "glm-5.3-flash", Status: 200, Retried: 1}, "")
	insert(Row{TSUtc: now.Add(-2 * time.Hour), RequestID: "int-a3", ExternalRequestID: "a3", AccountID: "acct-a", Model: "glm-5.3-flash", Status: 200}, "key-1")
	insert(Row{TSUtc: now.Add(-2 * time.Hour), RequestID: "int-a2", ExternalRequestID: "a2", AccountID: "acct-a", Model: "other-model", Status: 502,
		ErrorCode: "provider_error", Error: "upstream supplier-x said: prompt was 'secret'"}, "key-2")
	insert(Row{TSUtc: now.Add(-1 * time.Hour), RequestID: "int-a1", ExternalRequestID: "a1", AccountID: "acct-a", Model: "glm-5.3-flash", Status: 200,
		PromptTokens: i64(100), CachedPromptTokens: i64(40), CompletionTokens: i64(50), LatencyMs: 900, TTFTMs: f64(120), DecodeMs: f64(500),
		ProviderAssignedID: "prov-secret-1", ProviderHeader: "supplier-x", PrefHeader: "pref", Error: ""}, "key-1")
	// Relay-blind: never listed.
	insert(Row{TSUtc: now.Add(-30 * time.Minute), RequestID: "int-a6", ExternalRequestID: "a6", AccountID: "acct-a", Model: "glm-5.3-flash", Status: 200,
		RequestedPrivacyMode: "relay_blind_required", EffectivePrivacyOutcome: "relay_blind_satisfied"}, "key-1")
	// Account B reuses account A's X-Request-ID.
	insert(Row{TSUtc: now.Add(-20 * time.Minute), RequestID: "int-b-a1", ExternalRequestID: "a1", AccountID: "acct-b", Model: "glm-5.3-flash", Status: 200}, "key-b")
	insert(Row{TSUtc: now.Add(-10 * time.Minute), RequestID: "int-b1", ExternalRequestID: "b1", AccountID: "acct-b", Model: "glm-5.3-flash", Status: 200}, "key-b")
	// A legacy direct row with no account.
	insert(Row{TSUtc: now.Add(-5 * time.Minute), RequestID: "n1", Model: "glm-5.3-flash", Status: 200}, "")
	return store, now
}

func mustAccount(t *testing.T, id string) AuthenticatedAccount {
	t.Helper()
	a, err := NewAuthenticatedAccount(id)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func activityIDs(rows []ActivityRow) string {
	ids := make([]string, 0, len(rows))
	for _, r := range rows {
		ids = append(ids, r.RequestID)
	}
	return strings.Join(ids, ",")
}

func TestListActivityOrdersNewestFirstAndPagesByCursor(t *testing.T) {
	store, now := activityFixture(t)
	ctx := context.Background()
	acct := mustAccount(t, "acct-a")
	q := ActivityQuery{Since: now.Add(-24 * time.Hour), Limit: 2}
	var got []string
	for pages := 0; ; pages++ {
		if pages > 5 {
			t.Fatal("pagination does not terminate")
		}
		page, err := ListActivity(ctx, store.DB(), acct, q)
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, activityIDs(page.Rows))
		if page.Next == nil {
			break
		}
		if page.Next.ID != page.Rows[len(page.Rows)-1].ID {
			t.Fatalf("cursor %+v does not name the last row", page.Next)
		}
		q.Cursor = page.Next
		if pages == 0 {
			// A long request that started before page 1's rows ends now:
			// it is written above the cursor, never skipped below it.
			if err := store.Insert(ctx, Row{TSUtc: now.Add(-4 * time.Hour), RequestID: "int-slow", ExternalRequestID: "slow", AccountID: "acct-a", Model: "glm-5.3-flash", Status: 200, BuyerIP: "x"}); err != nil {
				t.Fatal(err)
			}
		}
	}
	// Public ids are the X-Request-IDs; a2 and a3 share a timestamp and the
	// page boundary between them neither repeats nor drops a row.
	if strings.Join(got, "|") != "a1,a2|a3,a4" {
		t.Fatalf("pages = %q, want a1,a2|a3,a4", strings.Join(got, "|"))
	}
	page, err := ListActivity(ctx, store.DB(), acct, ActivityQuery{Since: now.Add(-24 * time.Hour), Limit: 1})
	if err != nil || activityIDs(page.Rows) != "slow" {
		t.Fatalf("late row not at the top of a fresh walk: %+v, %v", page, err)
	}
}

func TestListActivityLegacyRowsWithoutXRequestID(t *testing.T) {
	store := openTestStore(t)
	defer store.Close()
	ctx := context.Background()
	now := time.Now().UTC()
	for _, row := range []Row{
		{TSUtc: now.Add(-3 * time.Minute), RequestID: "legacy-1", AccountID: "acct", Model: "m", Status: 500, ErrorCode: "x", BuyerIP: "x"},
		{TSUtc: now.Add(-2 * time.Minute), RequestID: "legacy-1", AccountID: "acct", Model: "m", Status: 200, BuyerIP: "x"},
		{TSUtc: now.Add(-1 * time.Minute), RequestID: "legacy-2", AccountID: "acct", Model: "m", Status: 200, BuyerIP: "x"},
	} {
		if err := store.Insert(ctx, row); err != nil {
			t.Fatal(err)
		}
	}
	page, err := ListActivity(ctx, store.DB(), mustAccount(t, "acct"), ActivityQuery{Since: now.Add(-time.Hour), Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if got := activityIDs(page.Rows); got != "legacy-2,legacy-1" || page.Rows[1].Failed {
		t.Fatalf("legacy rows = %q %+v, want one row per request_id, latest attempt", got, page.Rows)
	}
}

func TestListActivityReturnsLatestAttemptOnly(t *testing.T) {
	store, now := activityFixture(t)
	page, err := ListActivity(context.Background(), store.DB(), mustAccount(t, "acct-a"), ActivityQuery{Since: now.Add(-24 * time.Hour), Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	var a4 []ActivityRow
	for _, r := range page.Rows {
		if r.RequestID == "a4" {
			a4 = append(a4, r)
		}
	}
	if len(a4) != 1 || a4[0].Status != 200 || a4[0].Failed {
		t.Fatalf("a4 rows = %+v, want the one successful final attempt", a4)
	}
}

func TestListActivityFilters(t *testing.T) {
	store, now := activityFixture(t)
	ctx := context.Background()
	acct := mustAccount(t, "acct-a")
	day := now.Add(-24 * time.Hour)
	for _, tc := range []struct {
		name string
		q    ActivityQuery
		want string
	}{
		{"window 24h", ActivityQuery{Since: day}, "a1,a2,a3,a4"},
		{"window 7d", ActivityQuery{Since: now.Add(-7 * 24 * time.Hour)}, "a1,a2,a3,a4,a5"},
		{"status ok", ActivityQuery{Since: day, Status: ActivityStatusOK}, "a1,a3,a4"},
		{"status error", ActivityQuery{Since: day, Status: ActivityStatusError}, "a2"},
		{"status all", ActivityQuery{Since: day, Status: ActivityStatusAll}, "a1,a2,a3,a4"},
		{"key", ActivityQuery{Since: day, KeyID: "key-1"}, "a1,a3"},
		{"key with retried request", ActivityQuery{Since: day, KeyID: "key-2"}, "a2,a4"},
		{"other account's key", ActivityQuery{Since: day, KeyID: "key-b"}, ""},
		{"model", ActivityQuery{Since: day, Models: []string{"other-model"}}, "a2"},
		{"model resolved to nothing", ActivityQuery{Since: day, Models: []string{}}, ""},
		{"key and status", ActivityQuery{Since: day, KeyID: "key-2", Status: ActivityStatusError}, "a2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.q.Limit = 10
			page, err := ListActivity(ctx, store.DB(), acct, tc.q)
			if err != nil {
				t.Fatal(err)
			}
			if got := activityIDs(page.Rows); got != tc.want {
				t.Fatalf("ids = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestListActivityIsolatesAccounts(t *testing.T) {
	store, now := activityFixture(t)
	ctx := context.Background()
	page, err := ListActivity(ctx, store.DB(), mustAccount(t, "acct-b"), ActivityQuery{Since: now.Add(-24 * time.Hour), Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if got := activityIDs(page.Rows); got != "b1,a1" || page.Rows[1].Model != "glm-5.3-flash" {
		t.Fatalf("account B ids = %q, want b1,a1 (its own a1 only)", got)
	}
	for _, r := range page.Rows {
		if r.KeyID != "key-b" {
			t.Fatalf("account B row %s carries key %q", r.RequestID, r.KeyID)
		}
	}
	// A's cursor used by B only positions B's own rows.
	pageA, err := ListActivity(ctx, store.DB(), mustAccount(t, "acct-a"), ActivityQuery{Since: now.Add(-24 * time.Hour), Limit: 1})
	if err != nil || pageA.Next == nil {
		t.Fatalf("account A first page: %+v, %v", pageA, err)
	}
	pageB, err := ListActivity(ctx, store.DB(), mustAccount(t, "acct-b"), ActivityQuery{Since: now.Add(-24 * time.Hour), Limit: 10, Cursor: pageA.Next})
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range pageB.Rows {
		if r.RequestID != "b1" && r.RequestID != "a1" {
			t.Fatalf("account B read %s through account A's cursor", r.RequestID)
		}
	}
	if _, err := ListActivity(ctx, store.DB(), AuthenticatedAccount{}, ActivityQuery{Since: now, Limit: 1}); err == nil {
		t.Fatal("read without an authenticated account succeeded")
	}
}

func TestListActivityCarriesMetadataOnly(t *testing.T) {
	store, now := activityFixture(t)
	page, err := ListActivity(context.Background(), store.DB(), mustAccount(t, "acct-a"), ActivityQuery{Since: now.Add(-24 * time.Hour), Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	a1 := page.Rows[0]
	if a1.RequestID != "a1" || *a1.PromptTokens != 100 || *a1.CachedPromptTokens != 40 || *a1.CompletionTokens != 50 ||
		a1.LatencyMs != 900 || *a1.TTFTMs != 120 || *a1.DecodeMs != 500 || a1.KeyID != "key-1" || a1.Failed {
		t.Fatalf("a1 = %+v", a1)
	}
	// The row type cannot carry the sensitive request_log columns.
	allowed := map[string]bool{"ID": true, "TSUtc": true, "RequestID": true, "Model": true, "KeyID": true,
		"PromptTokens": true, "CachedPromptTokens": true, "CompletionTokens": true, "LatencyMs": true,
		"TTFTMs": true, "DecodeMs": true, "Status": true, "ErrorCode": true, "Failed": true,
		// Whether the attempt reached a provider: a boolean, never which one.
		"Dispatched": true}
	typ := reflect.TypeOf(ActivityRow{})
	for i := 0; i < typ.NumField(); i++ {
		if !allowed[typ.Field(i).Name] {
			t.Fatalf("ActivityRow gained field %s; review it for ZDR before allowing it", typ.Field(i).Name)
		}
	}
	for _, r := range page.Rows {
		blob := strings.ToLower(r.Model + r.ErrorCode + r.KeyID + r.RequestID)
		for _, banned := range []string{"supplier", "secret", "prov-", "198.51.100.7", "pref"} {
			if strings.Contains(blob, banned) {
				t.Fatalf("row %s leaks %q", r.RequestID, banned)
			}
		}
	}
}

func TestListActivityWithoutKeyTable(t *testing.T) {
	store := openTestStore(t)
	defer store.Close()
	ctx := context.Background()
	now := time.Now().UTC()
	if err := store.Insert(ctx, Row{TSUtc: now.Add(-time.Minute), RequestID: "r1", AccountID: "acct", Model: "m", Status: 200, BuyerIP: "x"}); err != nil {
		t.Fatal(err)
	}
	acct := mustAccount(t, "acct")
	page, err := ListActivity(ctx, store.DB(), acct, ActivityQuery{Since: now.Add(-time.Hour), Limit: 5})
	if err != nil || activityIDs(page.Rows) != "r1" || page.Rows[0].KeyID != "" {
		t.Fatalf("page = %+v, %v", page, err)
	}
	page, err = ListActivity(ctx, store.DB(), acct, ActivityQuery{Since: now.Add(-time.Hour), Limit: 5, KeyID: "k"})
	if err != nil || len(page.Rows) != 0 {
		t.Fatalf("key filter without attribution = %+v, %v", page, err)
	}
}

func TestListActivityRejectsUnboundedQueries(t *testing.T) {
	store, now := activityFixture(t)
	ctx := context.Background()
	acct := mustAccount(t, "acct-a")
	for name, q := range map[string]ActivityQuery{
		"zero limit":      {Since: now, Limit: 0},
		"limit too big":   {Since: now, Limit: ActivityMaxLimit + 1},
		"bad key":         {Since: now, Limit: 1, KeyID: "k' OR 1=1 --"},
		"bad status":      {Since: now, Limit: 1, Status: "weird"},
		"too many models": {Since: now, Limit: 1, Models: make([]string, ActivityMaxModels+1)},
	} {
		if _, err := ListActivity(ctx, store.DB(), acct, q); err == nil {
			t.Fatalf("%s accepted", name)
		}
	}
}

func TestListActivityRejectsBadCursor(t *testing.T) {
	store, now := activityFixture(t)
	for _, id := range []int64{0, -3} {
		if _, err := ListActivity(context.Background(), store.DB(), mustAccount(t, "acct-a"), ActivityQuery{Since: now, Limit: 1, Cursor: &ActivityCursor{ID: id}}); err == nil {
			t.Fatalf("cursor id %d accepted", id)
		}
	}
}

func TestActivityModelsScopedToAccountAndWindow(t *testing.T) {
	store, now := activityFixture(t)
	models, err := ActivityModels(context.Background(), store.DB(), mustAccount(t, "acct-b"), now.Add(-24*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(models, ",") != "glm-5.3-flash" {
		t.Fatalf("account B models = %v", models)
	}
}

func TestMigrateIndexesBuildsAndReportsActivityReadIndex(t *testing.T) {
	store := openTestStore(t)
	defer store.Close()
	ctx := context.Background()
	readIndex := func(state MigrationStatus) (present, found bool) {
		for _, k := range state.Keys {
			if k.IndexName == "idx_request_log_account_id" {
				if k.Key != "account_id_order" || (k.IndexPresent && k.State != "indexed") || (!k.IndexPresent && k.State != "unindexed") {
					t.Fatalf("read key state %+v", k)
				}
				return k.IndexPresent, true
			}
		}
		return false, false
	}
	// Without the read index a deployment is never `indexed`, so the deploy
	// path that runs migrate-indexes on a non-indexed --check builds it.
	if _, err := store.DB().ExecContext(ctx, `DROP INDEX IF EXISTS idx_request_log_account_id`); err != nil {
		t.Fatal(err)
	}
	before, err := store.MigrationState(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if present, found := readIndex(before); !found || present || before.Aggregate == "indexed" {
		t.Fatalf("missing read index: aggregate %s, keys %+v", before.Aggregate, before.Keys)
	}
	if err := store.MigrateIndexes(ctx); err != nil {
		t.Fatal(err)
	}
	after, err := store.MigrationState(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if present, found := readIndex(after); !found || !present {
		t.Fatalf("read index not built: %+v", after.Keys)
	}
	if after.Aggregate != "indexed" {
		t.Fatalf("aggregate after migrate-indexes = %s", after.Aggregate)
	}
	// The planner uses it for the activity read, with no sort.
	rows, err := store.DB().QueryContext(ctx, `EXPLAIN QUERY PLAN
SELECT rl.id FROM request_log rl
 WHERE rl.account_id = ? AND rl.ts_utc >= ? AND rl.id < ?
 ORDER BY rl.id DESC LIMIT 26`, "acct", "2026-12-01T00:00:00.000000000Z", 1000)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var plan strings.Builder
	for rows.Next() {
		var id, parent, notused int
		var detail string
		if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
			t.Fatal(err)
		}
		plan.WriteString(detail + "\n")
	}
	if !strings.Contains(plan.String(), "idx_request_log_account_id") || strings.Contains(plan.String(), "TEMP B-TREE") {
		t.Fatalf("activity read plan does not use the index without a sort:\n%s", plan.String())
	}
}

// An attempt that did no provider work (an idempotent replay's 409, an
// admission refusal) never hides the attempt that ran; a request that never
// reached a provider shows its latest attempt, blank model included.
func TestListActivityShowsTheAttemptThatRan(t *testing.T) {
	store := openTestStore(t)
	defer store.Close()
	ctx := context.Background()
	now := time.Now().UTC()
	tok := int64(500)
	for _, row := range []Row{
		{TSUtc: now.Add(-5 * time.Minute), RequestID: "int-1", ExternalRequestID: "gw-1", AccountID: "acct", Model: "m", Status: 200,
			ProviderAssignedID: "assigned-1", CompletionTokens: &tok, BuyerIP: "x"},
		// The idempotent replay of gw-1, logged before any dispatch.
		{TSUtc: now.Add(-4 * time.Minute), RequestID: "int-2", ExternalRequestID: "gw-1", AccountID: "acct", Model: "m", Status: 409, BuyerIP: "x"},
		// gw-2 never reached a provider: a model_not_found row, blank model.
		{TSUtc: now.Add(-3 * time.Minute), RequestID: "int-3", ExternalRequestID: "gw-2", AccountID: "acct", Model: "", Status: 404, ErrorCode: "model_not_found", BuyerIP: "x"},
		// gw-3: a dispatched failure, then a dispatched success.
		{TSUtc: now.Add(-2 * time.Minute), RequestID: "int-4", ExternalRequestID: "gw-3", AccountID: "acct", Model: "m", Status: 502, ErrorCode: "provider_error", ProviderAssignedID: "assigned-2", BuyerIP: "x"},
		{TSUtc: now.Add(-1 * time.Minute), RequestID: "int-5", ExternalRequestID: "gw-3", AccountID: "acct", Model: "m", Status: 200, ProviderAssignedID: "assigned-3", Retried: 1, BuyerIP: "x"},
	} {
		if err := store.Insert(ctx, row); err != nil {
			t.Fatal(err)
		}
	}
	page, err := ListActivity(ctx, store.DB(), mustAccount(t, "acct"), ActivityQuery{Since: now.Add(-time.Hour), Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if got := activityIDs(page.Rows); got != "gw-3,gw-2,gw-1" {
		t.Fatalf("ids = %q, want gw-3,gw-2,gw-1", got)
	}
	gw3, gw2, gw1 := page.Rows[0], page.Rows[1], page.Rows[2]
	if gw3.Status != 200 || gw3.Failed {
		t.Fatalf("gw-3 = %+v, want its final dispatched success", gw3)
	}
	if gw2.Model != "" || !gw2.Failed || gw2.ErrorCode != "model_not_found" {
		t.Fatalf("gw-2 = %+v", gw2)
	}
	if gw1.Status != 200 || gw1.CompletionTokens == nil || *gw1.CompletionTokens != 500 {
		t.Fatalf("gw-1 = %+v, want the success the replay did not hide", gw1)
	}
}

// Many attempts under one X-Request-ID (a client reusing its id) must not
// make the read walk every attempt for every row: each probe seeks by id.
func TestListActivityManyAttemptsOfOneRequestStayFast(t *testing.T) {
	store := openTestStore(t)
	defer store.Close()
	ctx := context.Background()
	if err := store.MigrateIndexes(ctx); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	tx, err := store.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	const n = 10000
	for i := 0; i < n; i++ {
		assigned := ""
		if i == 0 {
			assigned = "assigned-0"
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO request_log (ts_utc, request_id, external_request_id, account_id, model, status, latency_ms, routing_ms, stream, buyer_ip, provider_assigned_id)
VALUES (?, ?, 'gw-reused', 'acct', '', 404, 1, 0, 0, 'x', NULLIF(?, ''))`, now.Add(-time.Duration(n-i)*time.Millisecond).Format(time.RFC3339Nano), "int-"+strconv.Itoa(i), assigned); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	page, err := ListActivity(ctx, store.DB(), mustAccount(t, "acct"), ActivityQuery{Since: now.Add(-time.Hour), Limit: 25})
	if err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(started); elapsed > 1500*time.Millisecond {
		t.Fatalf("read over %d attempts of one request took %s", n, elapsed)
	}
	if len(page.Rows) != 1 || page.Rows[0].RequestID != "gw-reused" || page.Rows[0].Status != 404 || page.Next != nil {
		t.Fatalf("page = %+v, want the one dispatched attempt", page.Rows)
	}
}

// Under a walk's ceiling, an attempt written after the walk began neither
// shows nor hides the request's older attempt.
func TestListActivityCeilingKeepsOlderAttempt(t *testing.T) {
	store, now := activityFixture(t)
	ctx := context.Background()
	acct := mustAccount(t, "acct-a")
	q := ActivityQuery{Since: now.Add(-24 * time.Hour), Limit: 50}
	before, err := ListActivity(ctx, store.DB(), acct, q)
	if err != nil {
		t.Fatal(err)
	}
	ceiling, err := ActivityCeiling(ctx, store.DB())
	if err != nil {
		t.Fatal(err)
	}
	target := before.Rows[len(before.Rows)-1]
	if err := store.Insert(ctx, Row{TSUtc: now.Add(-time.Minute), RequestID: "int-late-retry", ExternalRequestID: target.RequestID,
		AccountID: "acct-a", Model: target.Model, Status: 200, ProviderAssignedID: "p-late", BuyerIP: "x"}); err != nil {
		t.Fatal(err)
	}
	q.Ceiling = ceiling
	after, err := ListActivity(ctx, store.DB(), acct, q)
	if err != nil {
		t.Fatal(err)
	}
	if len(after.Rows) != len(before.Rows) || after.Rows[len(after.Rows)-1].ID != target.ID {
		t.Fatalf("rows under the ceiling changed: before %d (last %d), after %d", len(before.Rows), target.ID, len(after.Rows))
	}
	q.Ceiling = 0
	open, err := ListActivity(ctx, store.DB(), acct, q)
	if err != nil {
		t.Fatal(err)
	}
	if open.Rows[0].ID == target.ID || open.Rows[0].RequestID != target.RequestID {
		t.Fatalf("without a ceiling the newer attempt should stand for the request: %+v", open.Rows[0])
	}
}
