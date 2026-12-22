package router

import (
	"database/sql"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
)

// A request id that already settled for the account (its usage row is kept
// after the concurrency row is pruned) is refused with 409
// duplicate_request_id, not a 500, and the replay never reaches upstream.
func TestChatSettledRequestIDReplayIs409(t *testing.T) {
	var upstream atomic.Int32
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		upstream.Add(1)
		return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, `{
			"id":"chatcmpl_settled_replay",
			"object":"chat.completion",
			"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2},
			"choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]
		}`), nil
	})}
	h, store, dbPath, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Coordinator.BuyerURL = "http://coordinator.test"
		cfg.Quotas.AccountConcurrency = 4
	}, WithHTTPClient(client))
	const account = "acct_settled_replay"
	key := createAccountAndKey(t, store, cfg, account)

	// Seed the state left after the 8-day concurrency prune: a usage row
	// for the id, and no concurrency or quota reservation row.
	replayID := newUUID()
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer db.Close()
	old := time.Now().UTC().Add(-20 * 24 * time.Hour)
	if _, err := db.Exec(`INSERT INTO usage_events(request_id, account_id, window_date, prompt_tokens, completion_tokens, total_tokens, token_source, outcome, created_at)
		VALUES(?, ?, ?, 1, 1, 2, 'provider_reported', 'success', ?)`, replayID, account, old.Format("2006-01-02"), old.Format(time.RFC3339Nano)); err != nil {
		t.Fatalf("seed usage row: %v", err)
	}
	before := gatewaySettlementSnapshot(t, dbPath, account)

	body := `{"model":"llama","max_tokens":8,"messages":[{"role":"user","content":"hi"}]}`
	resp := postChat(t, h, key, body, map[string]string{"X-Request-ID": replayID})
	if resp.Code != http.StatusConflict {
		t.Fatalf("replay status=%d body=%s, want 409", resp.Code, resp.Body.String())
	}
	assertErrorCode(t, resp.Body.String(), "duplicate_request_id")
	if n := upstream.Load(); n != 0 {
		t.Fatalf("replay reached upstream %d times", n)
	}
	// The hold taken before admission is refunded; nothing is billed.
	after := gatewaySettlementSnapshot(t, dbPath, account)
	if after.usageRows != before.usageRows || after.settledRows != before.settledRows ||
		after.refundedRows != before.refundedRows+1 || after.activeRows != 0 || after.heldRows != 0 {
		t.Fatalf("replay settlement state: before=%+v after=%+v", before, after)
	}

	// A fresh id on the same account is still served.
	fresh := postChat(t, h, key, body, distinctRequestID(nil))
	if fresh.Code != http.StatusOK {
		t.Fatalf("fresh id status=%d body=%s", fresh.Code, fresh.Body.String())
	}
}
