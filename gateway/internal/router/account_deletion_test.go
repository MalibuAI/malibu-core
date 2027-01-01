package router

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/auth"
	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/storage"
	"github.com/augstar/macprovider-gateway/internal/storage/sqlite"
	"github.com/decred/dcrd/dcrec/secp256k1/v4"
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
	if _, err := e.db.Exec(`UPDATE account_identities SET provider_email_verified = 1 WHERE account_id = ? AND provider = 'github'`, deletionTestAccount); err != nil {
		t.Fatal(err)
	}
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
	for id, email := range map[string]string{"tkt_2": "Owner@Example.com", "tkt_3": "someone@example.com"} {
		if err := e.store.CreateSupportTicket(ctx, storage.SupportTicket{TicketID: id, VisitorTokenHash: "h" + id, VisitorEmail: email, Channel: "web_chat", Category: "general", Subject: "signed out", Status: "open", Priority: "normal", HandlerMode: "agent_copilot", CreatedAt: fixedNow(), UpdatedAt: fixedNow()},
			storage.SupportTicketMessage{MessageID: "msg_" + id, TicketID: id, SenderRole: "user", Body: "hello", CreatedAt: fixedNow()}, 10, storage.SupportVisitorLimits{}); err != nil {
			t.Fatal(err)
		}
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
	// The chat of another visitor stays.
	if n := e.count(t, `SELECT COUNT(*) FROM support_ticket_messages WHERE ticket_id != 'tkt_3'`); n != 0 {
		t.Fatalf("support messages left: %d", n)
	}
	if n := e.count(t, `SELECT COUNT(*) FROM support_tickets`); n != 1 {
		t.Fatalf("support tickets: %d", n)
	}
	if n := e.count(t, `SELECT COUNT(*) FROM audit_events WHERE event_type = 'account_deletion_requested' AND actor = 'operator' AND payload_json LIKE '%ticket 41%' AND account_id = ?`, deletionTestAccount); n != 1 {
		t.Fatalf("audit events: %d", n)
	}
	if n := e.count(t, `SELECT COUNT(*) FROM signup_events s JOIN account_identities i USING (account_id) WHERE s.client_ip != '' AND i.email != '' AND account_id = 'acct_other'`); n != 1 {
		t.Fatal("another account must stay as it is")
	}

	// Asking again runs every step again, in case a database was restored from a
	// backup, and keeps the time of the first erasure.
	if _, err := e.db.Exec(`UPDATE account_deletions SET erased_at = 5`); err != nil {
		t.Fatal(err)
	}
	if _, err := e.db.Exec(`INSERT INTO email_notification_prefs(account_id, updated_at) VALUES(?, 'x')`, deletionTestAccount); err != nil {
		t.Fatal(err)
	}
	if code, out := e.delete(t, deletionTestAccount); code != http.StatusOK || out["status"] != "deleted" || e.closes != 2 {
		t.Fatalf("repeat: %d %v closes=%d", code, out, e.closes)
	}
	if n := e.count(t, `SELECT (SELECT COUNT(*) FROM email_notification_prefs) + (SELECT COUNT(*) FROM account_deletions WHERE erased_at != 5)`); n != 0 {
		t.Fatal("a repeat must erase again and keep the first erasure time")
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
	e.closeStatus, e.closeBody = http.StatusOK, `{"records_held":false,"erased":true,"complete":false}`
	closes := e.closes
	e.work(t, fixedNow().Add(3*time.Minute))
	if e.closes != closes {
		t.Fatal("a failed attempt must back off")
	}
	e.work(t, fixedNow().Add(10*time.Minute))
	if n := e.count(t, `SELECT COUNT(*) FROM account_identities WHERE account_id = ?`, deletionTestAccount); n != 0 {
		t.Fatal("the worker must erase once the dispute ends")
	}
	state := e.lookup(t, deletionTestAccount)[0].(map[string]any)["deletion"].(map[string]any)
	if state["erased_at"] == nil || state["completed_at"] != nil || state["waiting_on"] != "stripe" {
		t.Fatalf("a deletion is not complete while Stripe is not: %v", state)
	}
	e.closeBody = `{"records_held":false,"erased":true,"complete":true}`
	e.work(t, fixedNow().Add(24*time.Hour))
	if state = e.lookup(t, deletionTestAccount)[0].(map[string]any)["deletion"].(map[string]any); state["completed_at"] == nil || state["waiting_on"] != nil {
		t.Fatalf("complete: %v", state)
	}
	closes = e.closes
	e.work(t, fixedNow().Add(48*time.Hour))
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

func TestAccountDeletionRedactsAuditEvents(t *testing.T) {
	e := newDeletionEnv(t)
	ctx := context.Background()
	for i, ev := range []storage.AuditEvent{
		{AccountID: deletionTestAccount, Type: "wallet_session_created", Payload: `{"wallet_fingerprint":"fp-secret","session_id":"ws1"}`},
		{AccountID: deletionTestAccount, Type: "device_authorization_decided", Payload: `{"client_name":"Owner laptop","start_subnet":"203.0.113.0/24","status":"approved"}`},
		{Type: "seller_payout_wallet_bound", Payload: `{"seller_account_id":"` + deletionTestAccount + `","payout_address":"0xsecret","via":"console"}`},
		{AccountID: deletionTestAccount, Type: "odd", Payload: `not json`},
		{Type: "seller_payout_wallet_bound", Payload: `{"seller_account_id":"acct_other","payout_address":"0xother","via":"console"}`},
	} {
		ev.EventID, ev.CreatedAt = fmt.Sprintf("aud_%d", i), fixedNow()
		if err := e.store.InsertAuditEvent(ctx, ev); err != nil {
			t.Fatal(err)
		}
	}
	if code, out := e.delete(t, deletionTestAccount); code != http.StatusOK || out["status"] != "deleted" {
		t.Fatalf("delete: %d %v", code, out)
	}
	for id, want := range map[string]string{
		"aud_0": `{"session_id":"ws1"}`, "aud_1": `{"status":"approved"}`,
		"aud_2": `{"seller_account_id":"` + deletionTestAccount + `","via":"console"}`, "aud_3": `not json`,
		"aud_4": `{"seller_account_id":"acct_other","payout_address":"0xother","via":"console"}`,
	} {
		var got string
		if err := e.db.QueryRow(`SELECT payload_json FROM audit_events WHERE event_id = ?`, id).Scan(&got); err != nil || got != want {
			t.Errorf("%s: %s %v, want %s", id, got, err, want)
		}
	}
	for _, q := range []string{
		`UPDATE audit_events SET payload_json = '{}' WHERE event_id = 'aud_0'`,
		`UPDATE audit_events SET actor = 'x' WHERE event_id = 'aud_0'`,
		`UPDATE audit_events SET payload_json = json_remove(payload_json, '$.payout_address') WHERE event_id = 'aud_4'`,
		`UPDATE audit_events SET payload_json = '' WHERE event_id = 'aud_3'`,
	} {
		if _, err := e.db.Exec(q); err == nil {
			t.Errorf("audit events must stay append-only: %s", q)
		}
	}
}

func TestAccountDeletionWaivesReferralEarnings(t *testing.T) {
	e := newDeletionEnv(t)
	body := `{"account_id":"acct_deleteme","confirm":"acct_deleteme","note":"ticket 41","waive_referral_earnings":true}`
	e.preview = `{"affiliate_unpaid":"3.20","blockers":["account_under_review","affiliate_earnings_unpaid"]}`
	if code, out := e.admin(t, adminAccountDeletionPath, body); code != http.StatusConflict || errCode(out) != "account_deletion_blocked" {
		t.Fatalf("a waiver lifts no other blocker: %d %v", code, out)
	}
	e.preview = `{"affiliate_unpaid":"3.20","blockers":["affiliate_earnings_unpaid"]}`
	if code, out := e.admin(t, adminAccountDeletionPath, body); code != http.StatusOK || out["status"] != "deleted" {
		t.Fatalf("waived: %d %v", code, out)
	}
	if n := e.count(t, `SELECT COUNT(*) FROM audit_events WHERE event_type = 'account_deletion_requested' AND json_extract(payload_json, '$.waived_referral_earnings') = '3.20'`); n != 1 {
		t.Fatal("the waived amount must be recorded")
	}
}

func TestAccountDeletionInstantEmail(t *testing.T) {
	e := newDeletionEnv(t)
	e.addAccount(t, "acct_instant", instantSignupProvider, "typed@example.com", "typed@example.com")
	in := e.lookup(t, "typed@example.com")[0].(map[string]any)["sign_ins"].([]any)[0].(map[string]any)
	if in["unverified"] != true {
		t.Fatalf("an instant signup address is unverified: %v", in)
	}
	if in = e.lookup(t, deletionTestAccount)[0].(map[string]any)["sign_ins"].([]any)[0].(map[string]any); in["unverified"] != nil {
		t.Fatalf("a GitHub address is verified: %v", in)
	}
	e.closeBody = `{"records_held":true,"erased":false,"complete":false}`
	if code, out := e.delete(t, "acct_instant"); code != http.StatusOK || out["status"] != "in_progress" {
		t.Fatalf("delete: %d %v", code, out)
	}
	if n := e.count(t, `SELECT COUNT(*) FROM account_identities WHERE account_id = 'acct_instant' AND (email != '' OR provider_user_id LIKE '%@%')`); n != 0 {
		t.Fatal("the address must go at once")
	}
}

func TestAccountDeletionOfWalletSeller(t *testing.T) {
	e := newSellerAPIEnv(t, true)
	closes := 0
	e.srv.client = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		hdr := http.Header{"Content-Type": []string{"application/json"}}
		if r.URL.Path != "/internal/prepaid/account-closure" {
			return responseWithBody(http.StatusOK, hdr, `{}`), nil
		}
		if r.Method == http.MethodGet {
			return responseWithBody(http.StatusOK, hdr, `{"blockers":[]}`), nil
		}
		closes++
		return responseWithBody(http.StatusOK, hdr, `{"erased":true,"complete":true}`), nil
	})}
	priv, _ := secp256k1.GeneratePrivateKey()
	mint := func() (int, map[string]any) {
		addr, nonce, sig := e.signedChallenge(t, priv)
		return e.do(t, http.MethodPost, "/v1/seller/auth/keys", "", map[string]any{"address": addr, "nonce": nonce, "signature": sig})
	}
	status, out := mint()
	key, _ := out["api_key"].(string)
	id, _ := out["seller_account_id"].(string)
	if status/100 != 2 || key == "" {
		t.Fatalf("mint: %d %v", status, out)
	}
	addr, _ := signRouterEVMMessage(t, priv, "address")
	operator := e.srv.cfg.Coordinator.OperatorKey
	for _, query := range []string{addr, id} {
		_, out = e.do(t, http.MethodPost, adminAccountDeletionLookupPath, operator, map[string]any{"query": query})
		found, _ := out["accounts"].([]any)
		if len(found) != 1 || found[0].(map[string]any)["account_id"] != id || found[0].(map[string]any)["preview"] == nil {
			t.Fatalf("lookup %s: %v", query, out)
		}
	}
	// A seller-side fault must not leave the billing side open.
	broken, err := sql.Open("sqlite", e.smPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = broken.Close() }()
	if _, err := broken.Exec(`CREATE TRIGGER fault BEFORE UPDATE ON seller_api_keys BEGIN SELECT RAISE(ABORT, 'fault'); END`); err != nil {
		t.Fatal(err)
	}
	del := func(account string) (int, map[string]any) {
		return e.do(t, http.MethodPost, adminAccountDeletionPath, operator, map[string]any{"account_id": account, "confirm": account, "note": "ticket 42"})
	}
	status, out = del(id)
	if state, _ := out["deletion"].(map[string]any); status != http.StatusOK || out["status"] != "in_progress" || state["waiting_on"] != "seller_market" || closes != 1 {
		t.Fatalf("seller fault: %d %v closes=%d", status, out, closes)
	}
	if _, err := broken.Exec(`DROP TRIGGER fault`); err != nil {
		t.Fatal(err)
	}
	if status, out = del(id); status != http.StatusOK || out["status"] != "deleted" {
		t.Fatalf("delete: %d %v", status, out)
	}
	var challenges int
	if err := broken.QueryRow(`SELECT COUNT(*) FROM seller_siwe_challenges`).Scan(&challenges); err != nil || challenges != 0 {
		t.Fatalf("sign-in challenges left: %d %v", challenges, err)
	}
	if status, _ = e.do(t, http.MethodGet, "/v1/seller/offers", key, nil); status != http.StatusUnauthorized {
		t.Fatalf("the seller key must stop working: %d", status)
	}
	if status, out = mint(); status != http.StatusForbidden || errCode(out) != "seller_account_deleted" {
		t.Fatalf("mint after deletion: %d %v", status, out)
	}
	if live, err := e.sm.Store.SellerAccountKnown(context.Background(), id); err != nil || !live {
		t.Fatalf("known: %v %v", live, err)
	}
	var active int
	if err := broken.QueryRow(`SELECT COUNT(*) FROM seller_api_keys WHERE status = 'active' OR wallet_address != ''`).Scan(&active); err != nil || active != 0 {
		t.Fatalf("keys left: %d %v", active, err)
	}
	if status, out = del("seller_wallet_" + strings.Repeat("0", 40)); status != http.StatusNotFound {
		t.Fatalf("unknown seller: %d %v", status, out)
	}
}

// After a restore of the gateway alone, billing still knows the closure: its
// blockers no longer matter, on the screen or for the deletion.
func TestAccountDeletionAfterGatewayRestore(t *testing.T) {
	e := newDeletionEnv(t)
	e.preview = `{"closed":true,"seller_unpaid":"0.40","blockers":["seller_earnings_unpaid","partner_account"]}`
	p := e.lookup(t, deletionTestAccount)[0].(map[string]any)["preview"].(map[string]any)
	if blockers, ok := p["blockers"].([]any); !ok || len(blockers) != 0 || p["closed"] != true {
		t.Fatalf("preview of a closed account: %v", p)
	}
	if code, out := e.delete(t, deletionTestAccount); code != http.StatusOK || out["status"] != "deleted" {
		t.Fatalf("delete: %d %v", code, out)
	}
}

func TestSellerOfferInFlightDuringDeletionIsRemoved(t *testing.T) {
	e := newSellerAPIEnv(t, true)
	e.pickProvider(t)
	ctx := context.Background()
	priv, _ := secp256k1.GeneratePrivateKey()
	addr, nonce, sig := e.signedChallenge(t, priv)
	_, out := e.do(t, http.MethodPost, "/v1/seller/auth/keys", "", map[string]any{"address": addr, "nonce": nonce, "signature": sig})
	key, _ := out["api_key"].(string)
	id, _ := out["seller_account_id"].(string)
	if err := e.srv.store.(accountDeletionStore).BeginAccountDeletion(ctx, storage.AccountDeletionRequest{AccountID: id, WalletSeller: true, Note: "t", RequestID: "r", AuditEventID: "a", Now: fixedNow()}); err != nil {
		t.Fatal(err)
	}
	status, out := e.do(t, http.MethodPost, "/v1/seller/offers", key, map[string]any{"provider_id": e.provider, "api_key": sellerAPIKey, "ack_provider_terms": true, "ack_persists_state": true, "model": e.model, "discount_percent": 50})
	if status != http.StatusForbidden || errCode(out) != "seller_account_deleted" {
		t.Fatalf("offer during a deletion: %d %v", status, out)
	}
	if offers, err := e.sm.Store.ListOffersByAccount(ctx, id); err != nil || len(offers) != 0 {
		t.Fatalf("offers left: %v %v", offers, err)
	}

	// The check outlives the caller, and a fault reopens a finished deletion.
	store := e.srv.store.(accountDeletionStore)
	if err := store.MarkAccountDeletionDone(ctx, id, fixedNow()); err != nil {
		t.Fatal(err)
	}
	gone, cancel := context.WithCancel(ctx)
	cancel()
	if deleted, err := e.srv.recloseDeletedSeller(gone, e.sm, id); !deleted || err != nil {
		t.Fatalf("after the caller left: %v %v", deleted, err)
	}
	db, err := sql.Open("sqlite", e.smPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if _, err := db.Exec(`CREATE TRIGGER fault BEFORE UPDATE ON seller_api_keys BEGIN SELECT RAISE(ABORT, 'fault'); END`); err != nil {
		t.Fatal(err)
	}
	if deleted, err := e.srv.recloseDeletedSeller(gone, e.sm, id); !deleted || err == nil {
		t.Fatalf("with a fault: %v %v", deleted, err)
	}
	if due, err := store.DueAccountDeletions(ctx, fixedNow().Add(24*time.Hour), 5); err != nil || !slices.Contains(due, id) {
		t.Fatalf("due after the fault: %v %v", due, err)
	}
}

func TestAccountDeletionReportsBillingBlockedOn409(t *testing.T) {
	e := newDeletionEnv(t)
	e.closeStatus = http.StatusConflict
	e.closeBody = `{"error":{"code":"account_deletion_blocked","message":"blocked"},"blockers":["seller_earnings_unpaid"]}`
	code, out := e.delete(t, deletionTestAccount)
	state, _ := out["deletion"].(map[string]any)
	if code != http.StatusOK || out["status"] != "in_progress" || state["waiting_on"] != "billing_blocked" {
		t.Fatalf("expected billing_blocked, got %d %v", code, out)
	}
}

func TestAccountDeletionAllowsWaiverOnRetryAndGuardsAttempt(t *testing.T) {
	e := newDeletionEnv(t)
	e.closeStatus = http.StatusConflict
	e.closeBody = `{"error":{"code":"account_deletion_blocked","message":"blocked"},"blockers":["affiliate_earnings_unpaid"]}`
	code, out := e.delete(t, deletionTestAccount)
	if code != http.StatusOK || out["status"] != "in_progress" {
		t.Fatalf("initial blocked delete: %d %v", code, out)
	}
	// Retry with waive_referral_earnings records the waiver and completes.
	e.preview = `{"affiliate_unpaid":"2.50","blockers":["affiliate_earnings_unpaid"]}`
	e.closeStatus = http.StatusOK
	e.closeBody = `{"records_held":false,"erased":true,"complete":true}`
	code, out = e.admin(t, adminAccountDeletionPath, `{"account_id":"acct_deleteme","confirm":"acct_deleteme","note":"ticket 41","waive_referral_earnings":true}`)
	if code != http.StatusOK || out["status"] != "deleted" {
		t.Fatalf("waiver retry failed: %d %v", code, out)
	}
	if n := e.count(t, `SELECT COUNT(*) FROM audit_events WHERE event_type = 'account_deletion_referral_waiver' AND json_extract(payload_json, '$.waived_referral_earnings') = '2.50'`); n != 1 {
		t.Fatal("expected account_deletion_referral_waiver audit event")
	}
	// Confirm validDeletionNote rejects bidi format and fullwidth @.
	if validDeletionNote("ticket \u202E41") || validDeletionNote("foo\uFF20bar") {
		t.Fatal("validDeletionNote must reject bidi format and fullwidth @")
	}
}
