package router

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/auth"
	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/storage"
	"github.com/augstar/macprovider-gateway/internal/storage/sqlite"
)

const deletionTestAccount = "acct_deleteme"

type deletionEnv struct {
	h        http.Handler
	store    *sqlite.Store
	cfg      config.Config
	db       *sql.DB
	client   *http.Client
	key      string
	identity *mutableFakeOAuth
	// The coordinator's answers.
	preview     string
	closeStatus int
	closeBody   string
	closes      int
	sticky      int
}

func newDeletionEnv(t *testing.T) *deletionEnv {
	t.Helper()
	e := &deletionEnv{
		identity:    &mutableFakeOAuth{identity: auth.OAuthIdentity{ProviderUserID: "gh-1", Email: "owner@example.com", Scopes: []string{"read:user"}}},
		preview:     `{"closed":false,"unspent_balance":"4.50","open_dispute":false,"blockers":[]}`,
		closeStatus: http.StatusOK,
		closeBody:   `{"records_held":false,"erased":true,"complete":true}`,
	}
	e.client = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		hdr := http.Header{"Content-Type": []string{"application/json"}}
		switch {
		case r.URL.Path == "/internal/prepaid/account-closure" && r.Method == http.MethodGet:
			return responseWithBody(http.StatusOK, hdr, e.preview), nil
		case r.URL.Path == "/internal/prepaid/account-closure" && r.Method == http.MethodPost:
			e.closes++
			return responseWithBody(e.closeStatus, hdr, e.closeBody), nil
		case r.URL.Path == "/internal/sticky" && r.Method == http.MethodDelete:
			e.sticky++
			return responseWithBody(http.StatusOK, hdr, `{}`), nil
		}
		return responseWithBody(http.StatusNotFound, hdr, `{}`), nil
	})}
	var path string
	e.h, e.store, path, e.cfg = newTestHarness(t, e.identity, WithHTTPClient(e.client))
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	e.db = db
	e.addAccount(t, deletionTestAccount, "github", "gh-1", "owner@example.com")
	e.key, _ = issueKey(t, e.store, e.cfg, deletionTestAccount)
	return e
}

func (e *deletionEnv) addAccount(t *testing.T, id, provider, userID, email string) {
	t.Helper()
	if err := e.store.CreateSignupAccount(context.Background(),
		storage.Account{AccountID: id, Status: "active", QuotaClass: "default", ConcurrencyClass: "default", CreatedAt: fixedNow()},
		storage.AccountIdentity{AccountID: id, Provider: provider, ProviderUserID: userID, Email: email, CreatedAt: fixedNow()},
		storage.SignupEvent{EventID: "signup_" + id, AccountID: id, ClientIP: "203.0.113.9", Provider: provider, CreatedAt: fixedNow()}); err != nil {
		t.Fatal(err)
	}
}

func (e *deletionEnv) count(t *testing.T, query string, args ...any) int {
	t.Helper()
	var n int
	if err := e.db.QueryRow(query, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return n
}

// admin posts to a staff route with the operator key.
func (e *deletionEnv) admin(t *testing.T, path, body string) (int, map[string]any) {
	t.Helper()
	rec := doWalletJSON(t, e.h, http.MethodPost, path, e.cfg.Coordinator.OperatorKey, body)
	out := map[string]any{}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

func (e *deletionEnv) delete(t *testing.T, id string) (int, map[string]any) {
	t.Helper()
	return e.admin(t, adminAccountDeletionPath, fmt.Sprintf(`{"account_id":%q,"confirm":%q,"note":"ticket 41"}`, id, id))
}

// lookup returns the accounts a staff query finds.
func (e *deletionEnv) lookup(t *testing.T, query string) []any {
	t.Helper()
	code, out := e.admin(t, adminAccountDeletionLookupPath, fmt.Sprintf(`{"query":%q}`, query))
	if code != http.StatusOK {
		t.Fatalf("lookup %s: %d %v", query, code, out)
	}
	return out["accounts"].([]any)
}

// work runs one worker pass at the given time.
func (e *deletionEnv) work(t *testing.T, at time.Time) {
	t.Helper()
	srv := New(e.cfg, e.store, nil, WithNow(func() time.Time { return at }), WithHTTPClient(e.client))
	defer srv.StopBackgroundLoops()
	srv.workAccountDeletions(context.Background(), e.store)
}

func TestAccountDeletionErasesPersonalData(t *testing.T) {
	e := newDeletionEnv(t)
	ctx := context.Background()
	if err := e.store.InsertFeedbackEvent(ctx, storage.FeedbackEvent{EventID: "fb1", RequestID: "r1", AccountID: deletionTestAccount, Scope: "request", Rating: 3, Comment: "call me on 555", CreatedAt: fixedNow()}); err != nil {
		t.Fatal(err)
	}
	if err := e.store.CreateSupportTicket(ctx, storage.SupportTicket{TicketID: "tkt_1", AccountID: deletionTestAccount, VisitorEmail: "owner@example.com", Channel: "console_ticket", Category: "general", Subject: "my address", Status: "open", Priority: "normal", HandlerMode: "agent_copilot", CreatedAt: fixedNow(), UpdatedAt: fixedNow()},
		storage.SupportTicketMessage{MessageID: "msg_1", TicketID: "tkt_1", SenderRole: "user", Body: "I live at", CreatedAt: fixedNow()}, 10, storage.SupportVisitorLimits{}); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{`UPDATE feedback_events SET comment = ''`, `UPDATE signup_events SET client_ip = ''`} {
		if _, err := e.db.Exec(q); err == nil {
			t.Fatalf("%s: rows of a live account must stay append-only", q)
		}
	}
	e.addAccount(t, "acct_other", "github", "gh-2", "other@example.com")

	if code, out := e.delete(t, deletionTestAccount); code != http.StatusOK || out["status"] != "deleted" {
		t.Fatalf("delete: %d %v", code, out)
	}
	if e.closes != 1 || e.sticky != 1 {
		t.Fatalf("coordinator calls: closes=%d sticky=%d", e.closes, e.sticky)
	}
	if rec := doWalletJSON(t, e.h, http.MethodGet, "/v1/usage", e.key, ""); rec.Code != http.StatusForbidden && rec.Code != http.StatusUnauthorized {
		t.Fatalf("the key must stop working: %d", rec.Code)
	}
	for _, q := range []string{
		`SELECT COUNT(*) FROM account_identities WHERE account_id = ?`,
		`SELECT COUNT(*) FROM support_tickets WHERE account_id = ?`,
		`SELECT COUNT(*) FROM api_keys WHERE status = 'active' AND account_id = ?`,
		`SELECT COUNT(*) FROM feedback_events WHERE comment != '' AND account_id = ?`,
		`SELECT COUNT(*) FROM signup_events WHERE client_ip != '' AND account_id = ?`,
		`SELECT COUNT(*) FROM accounts WHERE status = 'active' AND account_id = ?`,
	} {
		if n := e.count(t, q, deletionTestAccount); n != 0 {
			t.Fatalf("%s = %d after deletion", q, n)
		}
	}
	if n := e.count(t, `SELECT COUNT(*) FROM support_ticket_messages`); n != 0 {
		t.Fatalf("support messages left: %d", n)
	}
	if n := e.count(t, `SELECT COUNT(*) FROM audit_events WHERE event_type = 'account_deletion_requested' AND actor = 'operator' AND payload_json LIKE '%ticket 41%' AND account_id = ?`, deletionTestAccount); n != 1 {
		t.Fatalf("audit events: %d", n)
	}
	if n := e.count(t, `SELECT COUNT(*) FROM signup_events s JOIN account_identities i USING (account_id) WHERE s.client_ip != '' AND i.email != '' AND account_id = 'acct_other'`); n != 1 {
		t.Fatal("another account must stay as it is")
	}

	// Asking again changes nothing, and the lookup shows the finished deletion.
	if code, out := e.delete(t, deletionTestAccount); code != http.StatusOK || out["status"] != "deleted" || e.closes != 1 {
		t.Fatalf("repeat: %d %v closes=%d", code, out, e.closes)
	}
	found := e.lookup(t, deletionTestAccount)
	if len(found) != 1 || found[0].(map[string]any)["deletion"].(map[string]any)["erased_at"] == nil {
		t.Fatalf("lookup after deletion: %v", found)
	}
	// The same GitHub sign-in can open a new account.
	if back := oauthActionTo(t, e.h, "", testReturnTo); back.Query().Get("handoff") == "" {
		t.Fatalf("a deleted sign-in must be able to join again: %s", back)
	}
}

func TestAccountDeletionLookup(t *testing.T) {
	e := newDeletionEnv(t)
	const wallet = "0x52908400098527886E0F7030069857D2E4169EE7"
	address, err := auth.CanonicalizeWalletAddress("evm", wallet)
	if err != nil {
		t.Fatal(err)
	}
	e.addAccount(t, "acct_wallet", "evm", address, "")
	for query, want := range map[string]string{
		deletionTestAccount: deletionTestAccount, "OWNER@example.com": deletionTestAccount,
		wallet: "acct_wallet", strings.ToLower(wallet): "acct_wallet",
	} {
		found := e.lookup(t, query)
		if len(found) != 1 || found[0].(map[string]any)["account_id"] != want {
			t.Fatalf("lookup %s: %v", query, found)
		}
	}
	if p := e.lookup(t, deletionTestAccount)[0].(map[string]any)["preview"].(map[string]any); p["unspent_balance"] != "4.50" {
		t.Fatalf("preview: %v", p)
	}
	// Neither a GitHub id nor a part of an email finds an account.
	for _, query := range []string{"gh-1", "owner", "%", "nobody@example.com"} {
		if found := e.lookup(t, query); len(found) != 0 {
			t.Fatalf("lookup %q: %v", query, found)
		}
	}
}

func TestAccountDeletionRefusals(t *testing.T) {
	e := newDeletionEnv(t)
	for _, path := range []string{adminAccountDeletionPath, adminAccountDeletionLookupPath} {
		for _, key := range []string{"", e.key} {
			if rec := doWalletJSON(t, e.h, http.MethodPost, path, key, `{}`); rec.Code != http.StatusUnauthorized {
				t.Fatalf("%s without the operator key: %d", path, rec.Code)
			}
		}
	}
	for _, tc := range []struct {
		body, preview, code string
		status              int
	}{
		{`{"account_id":"acct_deleteme","confirm":"acct_deletem","note":"n"}`, e.preview, "deletion_not_confirmed", http.StatusBadRequest},
		{`{"account_id":"acct_deleteme","confirm":"acct_deleteme"}`, e.preview, "invalid_account_deletion", http.StatusBadRequest},
		{`{"account_id":"acct_deleteme","confirm":"acct_deleteme","note":"owner@example.com"}`, e.preview, "invalid_account_deletion", http.StatusBadRequest},
		{`{"account_id":"acct_none","confirm":"acct_none","note":"n"}`, e.preview, "deletion_account_not_found", http.StatusNotFound},
		{`{"account_id":"acct_deleteme","confirm":"acct_deleteme","note":"n"}`, `{"blockers":["affiliate_earnings_unpaid"]}`, "account_deletion_blocked", http.StatusConflict},
		{`{"account_id":"acct_deleteme","confirm":"acct_deleteme","note":"n"}`, `{"error":{"code":"account_closure_unavailable"}}`, "account_deletion_unavailable", http.StatusServiceUnavailable},
	} {
		e.preview = tc.preview
		if code, out := e.admin(t, adminAccountDeletionPath, tc.body); code != tc.status || errCode(out) != tc.code {
			t.Fatalf("%s: %d %v, want %d %s", tc.body, code, out, tc.status, tc.code)
		}
		if n := e.count(t, `SELECT COUNT(*) FROM accounts WHERE status = 'active' AND account_id = ?`, deletionTestAccount); n != 1 || e.closes != 0 {
			t.Fatalf("%s must leave the account untouched", tc.code)
		}
	}
}

func TestAccountDeletionFinishesInBackground(t *testing.T) {
	e := newDeletionEnv(t)
	e.preview = `{"open_dispute":true,"blockers":[]}`
	e.closeBody = `{"records_held":true,"erased":false,"complete":false}`
	code, out := e.delete(t, deletionTestAccount)
	if state, _ := out["deletion"].(map[string]any); code != http.StatusOK || out["status"] != "in_progress" || state["waiting_on"] != "open_dispute" {
		t.Fatalf("held deletion: %d %v", code, out)
	}
	if n := e.count(t, `SELECT COUNT(*) FROM account_identities WHERE email != '' AND account_id = ?`, deletionTestAccount); n != 0 {
		t.Fatal("the email address must go at once, so nothing is sent to it")
	}
	if back := oauthActionTo(t, e.h, "mint", testReturnTo); back.Query().Get("error") != "account_blocked" {
		t.Fatalf("sign-in while held: %s", back)
	}
	e.closeStatus = http.StatusServiceUnavailable
	e.work(t, fixedNow().Add(2*time.Minute))
	e.closeStatus, e.closeBody = http.StatusOK, `{"records_held":false,"erased":true}`
	closes := e.closes
	e.work(t, fixedNow().Add(3*time.Minute))
	if e.closes != closes {
		t.Fatal("a failed attempt must back off")
	}
	e.work(t, fixedNow().Add(10*time.Minute))
	if n := e.count(t, `SELECT COUNT(*) FROM account_identities WHERE account_id = ?`, deletionTestAccount); n != 0 {
		t.Fatal("the worker must erase once the dispute ends")
	}
	closes = e.closes
	e.work(t, fixedNow().Add(24*time.Hour))
	if e.closes != closes {
		t.Fatal("a finished deletion must not run again")
	}
}

func TestAccountDeletionRenamesWalletSessionIdentity(t *testing.T) {
	e := newDeletionEnv(t)
	at := fixedNow().Format(time.RFC3339Nano)
	for _, q := range []string{
		`INSERT INTO wallet_identities(wallet_namespace, wallet_fingerprint, account_id, status, verification_public_key, created_at) VALUES('evm', 'fp-secret', '` + deletionTestAccount + `', 'active', x'01', '` + at + `')`,
		`INSERT INTO wallet_sessions(session_id, account_id, wallet_namespace, wallet_fingerprint, status, expires_at, total_token_cap, per_request_token_cap, model_allowlist_json, bearer_hash, bearer_key_id, verification_public_key, session_public_key, created_at)
			VALUES('ws1', '` + deletionTestAccount + `', 'evm', 'fp-secret', 'active', '` + at + `', 1, 1, '[]', x'02', 'k', x'01', x'03', '` + at + `')`,
	} {
		if _, err := e.db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	if code, out := e.delete(t, deletionTestAccount); code != http.StatusOK || out["status"] != "deleted" {
		t.Fatalf("delete: %d %v", code, out)
	}
	if n := e.count(t, `SELECT COUNT(*) FROM wallet_sessions s JOIN wallet_identities i USING (wallet_namespace, wallet_fingerprint)
		WHERE s.status = 'revoked' AND i.status = 'revoked' AND s.wallet_fingerprint LIKE 'deleted:%' AND length(i.verification_public_key) = 0`); n != 1 {
		t.Fatal("the wallet session must stay linked under a name that says nothing about the wallet")
	}
}
