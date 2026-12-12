package billing

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/augstar/macprovider-coordinator/internal/requestlog"
)

func openActivityChargesDB(t *testing.T) (*sql.DB, *requestlog.Store) {
	t.Helper()
	reqStore, err := requestlog.OpenStore(filepath.Join(t.TempDir(), "activity.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reqStore.Close() })
	if _, err := NewStore(reqStore.DB()); err != nil {
		t.Fatal(err)
	}
	return reqStore.DB(), reqStore
}

func execActivity(t *testing.T, db *sql.DB, query string, args ...any) {
	t.Helper()
	if _, err := db.Exec(query, args...); err != nil {
		t.Fatalf("%v\n%s", err, query)
	}
}

// insertAttempt writes one coordinator attempt row: its own coordinator
// request_id, the logical request's X-Request-ID.
func insertAttempt(t *testing.T, rl *requestlog.Store, account, internalID, xRequestID string) {
	t.Helper()
	if err := rl.Insert(context.Background(), requestlog.Row{TSUtc: allowanceTestNow, RequestID: internalID, ExternalRequestID: xRequestID,
		AccountID: account, Model: "fleet-model", Status: 200, BuyerIP: "x"}); err != nil {
		t.Fatal(err)
	}
}

func insertPrepaidHold(t *testing.T, db *sql.DB, account, requestID, status string, charged int64) {
	t.Helper()
	execActivity(t, db, `
INSERT INTO prepaid_holds (account_id, request_id, model, bound_credits, after_credit_id, status, charged_credits, created_at_utc, process_epoch)
VALUES (?, ?, 'm', 10000, 0, ?, ?, '2026-12-12T00:00:00Z', 'epoch')`, account, requestID, status, charged)
}

func insertConfigSnapshot(t *testing.T, db *sql.DB, rateCardJSON string, share, mul int64) int64 {
	t.Helper()
	res, err := db.Exec(`
INSERT INTO ledger_config_snapshots (effective_at_utc, config_hash, provider_share_bps, global_multiplier_ppm, rate_card_json, created_at_utc)
VALUES ('2026-12-01T00:00:00Z', 'hash', ?, ?, ?, '2026-12-01T00:00:00Z')`, share, mul, rateCardJSON)
	if err != nil {
		t.Fatal(err)
	}
	id, _ := res.LastInsertId()
	return id
}

type fleetCredit struct {
	requestID, model                 string
	attempt                          int
	prompt, cached, completion       int64
	promptRate, compRate, mul, share int64
	gross                            int64
	quarantined                      bool
	snapshotID                       int64
}

func insertFleetCredit(t *testing.T, db *sql.DB, c fleetCredit) {
	t.Helper()
	providerCredits := c.gross * c.share / 10000
	quarantined := 0
	if c.quarantined {
		quarantined = 1
	}
	assigned := "assigned-" + c.requestID
	execActivity(t, db, `
INSERT INTO ledger_request_credits (request_id, attempt_n, provider_id, provider_assigned_id, ts_utc, model, status, stream,
    prompt_tokens, cached_prompt_tokens, completion_tokens, usage_source, prompt_rate_per_mtok, completion_rate_per_mtok,
    global_multiplier_ppm, gross_credits, provider_share_bps, provider_credits, quarantined, created_at_utc)
VALUES (?, ?, 'provider-1', ?, '2026-12-12T00:00:00Z', ?, 200, 0, ?, ?, ?, 'provider_reported', ?, ?, ?, ?, ?, ?, ?, '2026-12-12T00:00:00Z')`,
		c.requestID, c.attempt, assigned, c.model, c.prompt, c.cached, c.completion, c.promptRate, c.compRate, c.mul, c.gross, c.share, providerCredits, quarantined)
	if c.snapshotID > 0 {
		execActivity(t, db, `
INSERT INTO ledger_provider_identity_snapshots (request_id, attempt_n, provider_assigned_id, provider_id, resolved_from, config_snapshot_id, created_at_utc)
VALUES (?, ?, ?, 'provider-1', 'pool_entry', ?, '2026-12-12T00:00:00Z')`, c.requestID, c.attempt, assigned, c.snapshotID)
	}
}

func TestActivityChargesCostAndCacheSavings(t *testing.T) {
	db, rl := openActivityChargesDB(t)
	ctx := context.Background()

	// Fleet: 2000 prompt (1000 cached), 500 completion; snapshot rates 1e6 /
	// cache 250000 / completion 3e6, multiplier 1.0, share 90%:
	// with cache    = (1000e6 + 1000*250000 + 500*3e6) / 1e6 = 2750
	// without cache = (2000e6 + 500*3e6) / 1e6               = 3500
	snap := insertConfigSnapshot(t, db, `{"fleet-model":{"PromptCreditsPerMtok":1000000,"PromptCacheHitCreditsPerMtok":250000,"CompletionCreditsPerMtok":3000000}}`, 9000, 1_000_000)
	base := fleetCredit{model: "fleet-model", prompt: 2000, cached: 1000, completion: 500, promptRate: 1_000_000, compRate: 3_000_000, mul: 1_000_000, share: 9000, gross: 2750, snapshotID: snap}
	credit := func(internalID string, mut func(*fleetCredit)) {
		c := base
		c.requestID = internalID
		if mut != nil {
			mut(&c)
		}
		insertFleetCredit(t, db, c)
	}

	// X1: a pinned retry. Two attempts, each with its own coordinator id,
	// both payable: the hold under the X-Request-ID charged both (5500), and
	// both saved 750. A quarantined attempt is not payable.
	insertAttempt(t, rl, "acct-a", "int-x1-1", "x1")
	insertAttempt(t, rl, "acct-a", "int-x1-2", "x1")
	credit("int-x1-1", nil)
	credit("int-x1-2", nil)
	credit("int-x1-2", func(c *fleetCredit) { c.attempt, c.quarantined = 1, true })
	insertPrepaidHold(t, db, "acct-a", "x1", "charged", 5500)

	// X2: no cached tokens: it saved exactly nothing.
	insertAttempt(t, rl, "acct-a", "int-x2", "x2")
	credit("int-x2", func(c *fleetCredit) { c.cached, c.gross = 0, 3500 })
	insertPrepaidHold(t, db, "acct-a", "x2", "charged", 3500)

	// X3: hold still open: no cost yet.
	insertAttempt(t, rl, "acct-a", "int-x3", "x3")
	insertPrepaidHold(t, db, "acct-a", "x3", "active", 0)

	// X4: the snapshot's rates disagree with the ledger row; X5: the ledger
	// gross is not what the formula gives (full price despite the cache);
	// X6: a pool model; X7: no config snapshot. None gets a savings figure.
	for id, mut := range map[string]func(*fleetCredit){
		"x4": func(c *fleetCredit) { c.promptRate = 2_000_000 },
		"x5": func(c *fleetCredit) { c.gross = 3500 },
		"x6": func(c *fleetCredit) { c.model = "pool/p1/model" },
		"x7": func(c *fleetCredit) { c.snapshotID = 0 },
	} {
		insertAttempt(t, rl, "acct-a", "int-"+id, id)
		credit("int-"+id, mut)
	}

	// X8: one attempt priced, the other not: the request has no figure.
	insertAttempt(t, rl, "acct-a", "int-x8-1", "x8")
	insertAttempt(t, rl, "acct-a", "int-x8-2", "x8")
	credit("int-x8-1", nil)
	credit("int-x8-2", func(c *fleetCredit) { c.snapshotID = 0 })

	// L1: a legacy direct row without an X-Request-ID is named by its
	// coordinator id.
	insertAttempt(t, rl, "acct-a", "l1", "")
	credit("l1", nil)

	// Another account: a hold under an X-Request-ID account A also uses, and
	// a ledger row behind account B's own request_log row for "y1".
	insertPrepaidHold(t, db, "acct-b", "x3", "charged", 999)
	insertPrepaidHold(t, db, "acct-b", "y1", "charged", 999)
	insertAttempt(t, rl, "acct-b", "int-y1", "y1")
	credit("int-y1", nil)
	// A hold under a coordinator id (never written in production) is not
	// matched by account A's X-Request-ID lookup.
	insertPrepaidHold(t, db, "acct-a", "int-x2", "charged", 777)

	got, err := ActivityCharges(ctx, db, "acct-a", []string{"x1", "x2", "x3", "x4", "x5", "x6", "x7", "x8", "l1", "y1"})
	if err != nil {
		t.Fatal(err)
	}
	type want struct{ cost, savings *int64 }
	v := func(n int64) *int64 { return &n }
	for id, w := range map[string]want{
		"x1": {v(5500), v(1500)},
		"x2": {v(3500), v(0)},
		"x3": {nil, nil},
		"x4": {nil, nil},
		"x5": {nil, nil},
		"x6": {nil, nil},
		"x7": {nil, nil},
		"x8": {nil, nil},
		"l1": {nil, v(750)},
		"y1": {nil, nil},
	} {
		c := got[id]
		if !eqPtr(c.CostCredits, w.cost) || !eqPtr(c.CacheSavingsCredits, w.savings) {
			t.Errorf("%s = cost %v savings %v, want cost %v savings %v", id, deref(c.CostCredits), deref(c.CacheSavingsCredits), deref(w.cost), deref(w.savings))
		}
	}
}

// The hold billing writes for a fleet request is keyed by the X-Request-ID
// (AdmitPrepaidForKey from the allowance hook); an allowance-funded request
// has no prepaid hold and so no cost.
func TestActivityChargesReadsTheHoldBillingWrites(t *testing.T) {
	rl, store := newRequestAndBillingStores(t)
	ctx := context.Background()
	prepaidAccount(t, store, "acct", 1_000_000)
	insertAttempt(t, rl, "acct", "int-1", "gw-1")
	if d, err := store.AdmitPrepaidForKey(ctx, "acct", "gw-1", "fleet-model", "key_a", 10_000, true, allowanceTestNow); err != nil || !d.Held {
		t.Fatalf("admit: %+v %v", d, err)
	}
	insertAttempt(t, rl, "acct", "int-2", "gw-allowance")
	got, err := ActivityCharges(ctx, rl.DB(), "acct", []string{"gw-1", "gw-allowance"})
	if err != nil {
		t.Fatal(err)
	}
	if got["gw-1"].CostCredits != nil || got["gw-allowance"].CostCredits != nil {
		t.Fatalf("open hold or allowance request priced: %+v", got)
	}
	// Settled as chargePrepaidHold does.
	if _, err := rl.DB().ExecContext(ctx, `UPDATE prepaid_holds SET status = 'charged', charged_credits = 4321 WHERE account_id = 'acct' AND request_id = 'gw-1'`); err != nil {
		t.Fatal(err)
	}
	got, err = ActivityCharges(ctx, rl.DB(), "acct", []string{"gw-1", "gw-allowance"})
	if err != nil {
		t.Fatal(err)
	}
	if c := got["gw-1"].CostCredits; c == nil || *c != 4321 {
		t.Fatalf("charged hold cost = %v", deref(c))
	}
	if got["gw-allowance"].CostCredits != nil {
		t.Fatal("allowance-funded request shows a cost")
	}
}

func TestActivityChargesUnreadableSnapshotLeavesSavingsUnknown(t *testing.T) {
	db, rl := openActivityChargesDB(t)
	bad := insertConfigSnapshot(t, db, `{not json`, 9000, 1_000_000)
	insertAttempt(t, rl, "acct", "int-1", "gw-1")
	insertFleetCredit(t, db, fleetCredit{requestID: "int-1", model: "fleet-model", prompt: 2000, cached: 1000, completion: 500,
		promptRate: 1_000_000, compRate: 3_000_000, mul: 1_000_000, share: 9000, gross: 2750, snapshotID: bad})
	got, err := ActivityCharges(context.Background(), db, "acct", []string{"gw-1"})
	if err != nil {
		t.Fatalf("an unreadable snapshot failed the lookup: %v", err)
	}
	if got["gw-1"].CacheSavingsCredits != nil {
		t.Fatalf("savings from an unreadable snapshot: %v", deref(got["gw-1"].CacheSavingsCredits))
	}
}

func TestActivityChargesBounds(t *testing.T) {
	db, _ := openActivityChargesDB(t)
	ctx := context.Background()
	if _, err := ActivityCharges(ctx, db, "", []string{"r"}); err == nil {
		t.Fatal("lookup without account accepted")
	}
	if _, err := ActivityCharges(ctx, db, "acct", make([]string, ActivityMaxRequests+1)); err == nil {
		t.Fatal("oversized lookup accepted")
	}
	got, err := ActivityCharges(ctx, db, "acct", nil)
	if err != nil || len(got) != 0 {
		t.Fatalf("empty lookup = %v, %v", got, err)
	}
}

func eqPtr(a, b *int64) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

func deref(p *int64) any {
	if p == nil {
		return nil
	}
	return *p
}
