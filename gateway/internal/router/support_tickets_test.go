package router

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/auth"
	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/notifications"
	"github.com/augstar/macprovider-gateway/internal/storage"
	"github.com/augstar/macprovider-gateway/internal/storage/sqlite"
)

func seedSupportAccountAndKey(t *testing.T, store *sqlite.Store, cfg config.Config, accountID string) string {
	t.Helper()
	now := time.Now().UTC()
	ctx := context.Background()
	if err := store.CreateAccount(ctx, storage.Account{
		AccountID: accountID, Status: "active", QuotaClass: "standard", ConcurrencyClass: "standard", CreatedAt: now,
	}); err != nil {
		t.Fatalf("CreateAccount(%s): %v", accountID, err)
	}
	keyMgr := auth.NewKeyManager(cfg.Auth.KeyPrefix, cfg.Auth.KeyHash, cfg.Auth.KeyHashSecret)
	raw, rec, err := keyMgr.Generate(accountID)
	if err != nil {
		t.Fatalf("keyMgr.Generate: %v", err)
	}
	if err := store.CreateAPIKey(ctx, rec); err != nil {
		t.Fatalf("CreateAPIKey: %v", err)
	}
	return raw
}

func doSupportJSON(t *testing.T, h http.Handler, method, path, bearer, visitorToken string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		rdr = bytes.NewReader(b)
	}
	req := httptest.NewRequest(method, path, rdr)
	req.RemoteAddr = "198.51.100.10:12345"
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	if visitorToken != "" {
		req.Header.Set(supportVisitorTokenHeader, visitorToken)
	}
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	return rr
}

func TestSupportRedactSecrets(t *testing.T) {
	in := "key mp_abcdefghijklmnop and mps_walletsecret12345678 and bearer supersecretvalue12345678 and sk-1234567890abcdefghij and sv_0123456789abcdef0123456789abcdef and -----BEGIN PRIVATE KEY-----\nMIIEvQIBADANBgkqhkiG"
	out, changed := redactSupportSecrets(in)
	if !changed {
		t.Fatal("expected redaction")
	}
	for _, leak := range []string{"mp_abcdefghijklmnop", "mps_walletsecret12345678", "supersecretvalue12345678", "sk-1234567890abcdefghij", "sv_0123456789abcdef0123456789abcdef", "MIIEvQIBADANBgkqhkiG"} {
		if strings.Contains(out, leak) {
			t.Fatalf("secret leaked in %q: %s", out, leak)
		}
	}
	if !strings.Contains(out, "and "+supportRedactedMarker+" and ") {
		t.Fatalf("expected delimiter preserved around bearer redaction, got %q", out)
	}
	if clean, chg := redactSupportSecrets("task-force-long-word-12345678"); chg || clean != "task-force-long-word-12345678" {
		t.Fatalf("ordinary word falsely redacted: changed=%v out=%q", chg, clean)
	}
	if got := cleanSourcePage("/console?token=mp_secret1234567890#hash"); got != "/console" {
		t.Fatalf("cleanSourcePage=%q, want /console", got)
	}
}

func TestSupportCORSPreflightAllowsVisitorToken(t *testing.T) {
	h, _, _, _ := newTestHarness(t, fakeOAuth{}, WithHTTPClient(modelsOKClient()))
	req := httptest.NewRequest(http.MethodOptions, "/v1/support/chat/tkt_123/messages", nil)
	req.Header.Set("Origin", "https://malibu.tech")
	req.Header.Set("Access-Control-Request-Method", "POST")
	req.Header.Set("Access-Control-Request-Headers", "Content-Type, X-Support-Visitor-Token")
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusNoContent {
		t.Fatalf("preflight status=%d", rr.Code)
	}
	if got := rr.Header().Get("Access-Control-Allow-Headers"); !strings.Contains(got, supportVisitorTokenHeader) {
		t.Fatalf("allow-headers=%q missing %s", got, supportVisitorTokenHeader)
	}
}

func TestSupportTicketsEndToEndIDORRedactionTakeoverAndWebhook(t *testing.T) {
	const agentTok = "agent-token-0123456789abcdef0123456789"
	const hookSecret = "hook-secret-0123456789abcdef0123456789"

	var (
		mu         sync.Mutex
		hookBodies []string
		hookSigs   []string
		hookTS     []string
	)
	hookCh := make(chan struct{}, 8)
	hookSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		hookBodies = append(hookBodies, string(b))
		hookSigs = append(hookSigs, r.Header.Get(SupportWebhookSignatureHeader))
		hookTS = append(hookTS, r.Header.Get(SupportWebhookTimestampHeader))
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
		select {
		case hookCh <- struct{}{}:
		default:
		}
	}))
	defer hookSrv.Close()

	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
		c.Support.AgentToken = agentTok
		c.Support.WebhookURL = hookSrv.URL
		c.Support.WebhookSecret = hookSecret
	}, WithHTTPClient(modelsOKClient()))

	keyA := seedSupportAccountAndKey(t, store, cfg, "acct_sup_a")
	keyB := seedSupportAccountAndKey(t, store, cfg, "acct_sup_b")

	// Seed a usage event on acct_b to confirm acct_a cannot leak it via attached_request_id.
	if err := store.EnsureUsageEvent(context.Background(), storage.UsageEvent{
		RequestID: "req_only_b", AccountID: "acct_sup_b", WindowDate: "2026-12-19",
		PromptTokens: 10, CompletionTokens: 20, TotalTokens: 30, TokenSource: "gateway_estimated",
		Outcome: "ok", CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("EnsureUsageEvent: %v", err)
	}

	// Create ticket as A containing a fake mp_* key and attaching acct_b's request_id.
	rr := doSupportJSON(t, h, http.MethodPost, "/v1/tickets", keyA, "", map[string]any{
		"category":   "api_error",
		"subject":    "Help with mp_secretkey1234567890",
		"message":    "My request failed, key was mp_secretkey1234567890",
		"request_id": "req_only_b",
	})
	if rr.Code != http.StatusCreated {
		t.Fatalf("create ticket status=%d body=%s", rr.Code, rr.Body.String())
	}
	var created supportThreadResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &created); err != nil {
		t.Fatalf("unmarshal created: %v", err)
	}
	if !created.Redacted {
		t.Fatal("expected redacted=true")
	}
	if strings.Contains(created.Ticket.Subject, "mp_secretkey1234567890") || strings.Contains(created.Messages[0].Body, "mp_secretkey1234567890") {
		t.Fatalf("secret leaked in stored ticket: %+v", created)
	}
	ticketID := created.Ticket.TicketID

	// Wait for webhook and verify HMAC signature + metadata-only payload.
	select {
	case <-hookCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for support webhook")
	}
	mu.Lock()
	gotBody, gotSig, gotTS := hookBodies[0], hookSigs[0], hookTS[0]
	mu.Unlock()
	if wantSig := signSupportWebhook([]byte(hookSecret), gotTS, []byte(gotBody)); gotSig != wantSig {
		t.Fatalf("webhook sig=%q, want %q", gotSig, wantSig)
	}
	if strings.Contains(gotBody, "My request failed") {
		t.Fatalf("webhook leaked message body: %s", gotBody)
	}

	// IDOR: account B cannot read, reply, or close account A's ticket.
	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, "/v1/tickets/" + ticketID},
		{http.MethodPost, "/v1/tickets/" + ticketID + "/messages"},
		{http.MethodPost, "/v1/tickets/" + ticketID + "/close"},
	} {
		resp := doSupportJSON(t, h, tc.method, tc.path, keyB, "", map[string]any{"message": "peek"})
		if resp.Code != http.StatusNotFound {
			t.Fatalf("IDOR %s %s status=%d, want 404", tc.method, tc.path, resp.Code)
		}
	}

	// Admin unauthorized without operator key or agent token (and empty agent_token fails closed).
	if resp := doSupportJSON(t, h, http.MethodGet, "/admin/tickets/"+ticketID, keyA, "", nil); resp.Code != http.StatusUnauthorized {
		t.Fatalf("buyer calling admin got %d, want 401", resp.Code)
	}
	emptyAgentH, _, _, _ := newTestHarness(t, fakeOAuth{}, WithHTTPClient(modelsOKClient()))
	if resp := doSupportJSON(t, emptyAgentH, http.MethodGet, "/admin/tickets", "", "", nil); resp.Code != http.StatusUnauthorized {
		t.Fatalf("empty bearer with unset agent_token got %d, want 401", resp.Code)
	}

	// Agent token can read ticket + scoped diagnostics; cross-account request_id is NOT found.
	admResp := doSupportJSON(t, h, http.MethodGet, "/admin/tickets/"+ticketID, agentTok, "", nil)
	if admResp.Code != http.StatusOK {
		t.Fatalf("admin get status=%d body=%s", admResp.Code, admResp.Body.String())
	}
	var adm supportAdminThread
	if err := json.Unmarshal(admResp.Body.Bytes(), &adm); err != nil {
		t.Fatalf("unmarshal admin: %v", err)
	}
	if adm.Diagnostics == nil || !adm.Diagnostics.Available {
		t.Fatalf("expected diagnostics available, got %+v", adm.Diagnostics)
	}
	if adm.Diagnostics.ActiveKeyCount < 1 {
		t.Fatalf("expected active_key_count >= 1, got %+v", adm.Diagnostics)
	}
	for _, k := range adm.Diagnostics.APIKeys {
		if k.Prefix != "" {
			t.Fatalf("agent diagnostics leaked API key hash prefix: %+v", adm.Diagnostics.APIKeys)
		}
	}
	if adm.Diagnostics.AttachedFound || adm.Diagnostics.AttachedRequest != nil {
		t.Fatalf("cross-account attached_request leaked: %+v", adm.Diagnostics)
	}

	// Internal note never leaks to buyer GET.
	if resp := doSupportJSON(t, h, http.MethodPatch, "/admin/tickets/"+ticketID, agentTok, "", map[string]any{
		"internal_note": "private operator note",
	}); resp.Code != http.StatusOK {
		t.Fatalf("admin patch note status=%d body=%s", resp.Code, resp.Body.String())
	}
	buyerGet := doSupportJSON(t, h, http.MethodGet, "/v1/tickets/"+ticketID, keyA, "", nil)
	if strings.Contains(buyerGet.Body.String(), "private operator note") {
		t.Fatalf("internal note leaked to buyer: %s", buyerGet.Body.String())
	}

	// Agent token CANNOT impersonate operator or clear human_only takeover.
	if resp := doSupportJSON(t, h, http.MethodPost, "/admin/tickets/"+ticketID+"/reply", agentTok, "", map[string]any{
		"sender_role": "operator",
		"message":     "Impersonation attempt",
	}); resp.Code != http.StatusForbidden {
		t.Fatalf("agent impersonating operator status=%d, want 403", resp.Code)
	}
	if resp := doSupportJSON(t, h, http.MethodPatch, "/admin/tickets/"+ticketID, agentTok, "", map[string]any{
		"handler_mode": "agent_auto",
	}); resp.Code != http.StatusForbidden {
		t.Fatalf("agent clearing human_only status=%d, want 403", resp.Code)
	}

	// Admin channel filter validation.
	if resp := doSupportJSON(t, h, http.MethodGet, "/admin/tickets?channel=invalid_channel", agentTok, "", nil); resp.Code != http.StatusBadRequest {
		t.Fatalf("invalid channel filter status=%d, want 400", resp.Code)
	}

	// Agent reply on the default agent_copilot ticket is held as a draft:
	// 202, no email, and invisible to the buyer.
	agMail := doSupportJSON(t, h, http.MethodPost, "/admin/tickets/"+ticketID+"/reply", agentTok, "", map[string]any{
		"sender_role":  "agent",
		"message":      "First triage reply.",
		"notify_email": true,
	})
	if agMail.Code != http.StatusAccepted || strings.Contains(agMail.Body.String(), `"email_queued":true`) || !strings.Contains(agMail.Body.String(), `"admin.support.draft"`) {
		t.Fatalf("agent reply notify_email status=%d body=%s, want 202 draft and email_queued=false", agMail.Code, agMail.Body.String())
	}
	if got := doSupportJSON(t, h, http.MethodGet, "/v1/tickets/"+ticketID, keyA, "", nil); strings.Contains(got.Body.String(), "First triage reply.") {
		t.Fatalf("copilot draft leaked to buyer: %s", got.Body.String())
	}

	// Operator reply locks human_only; subsequent agent reply gets 409.
	opResp := doSupportJSON(t, h, http.MethodPost, "/admin/tickets/"+ticketID+"/reply", cfg.Coordinator.OperatorKey, "", map[string]any{
		"sender_role":  "operator",
		"message":      "Looking at your account now.",
		"next_status":  "waiting_on_user",
		"notify_email": true,
	})
	if opResp.Code != http.StatusCreated {
		t.Fatalf("operator reply status=%d body=%s", opResp.Code, opResp.Body.String())
	}
	if strings.Contains(opResp.Body.String(), `"email_queued":true`) {
		t.Fatalf("expected email_queued=false when no email exists, got %s", opResp.Body.String())
	}
	if resp := doSupportJSON(t, h, http.MethodPost, "/admin/tickets/"+ticketID+"/reply", agentTok, "", map[string]any{
		"sender_role": "agent",
		"message":     "Auto reply should fail",
	}); resp.Code != http.StatusConflict {
		t.Fatalf("agent reply after takeover status=%d, want 409", resp.Code)
	}
	if resp := doSupportJSON(t, h, http.MethodPatch, "/admin/tickets/"+ticketID, agentTok, "", map[string]any{
		"status": "resolved",
	}); resp.Code != http.StatusConflict {
		t.Fatalf("agent patch on human_only ticket status=%d, want 409", resp.Code)
	}

	// Non-JSON Content-Type rejected with 415; trailing JSON rejected with 400.
	plainReq := httptest.NewRequest(http.MethodPost, "/v1/support/chat", strings.NewReader(`{"message":"hi"}`))
	plainReq.Header.Set("Content-Type", "text/plain")
	plainRR := httptest.NewRecorder()
	h.ServeHTTP(plainRR, plainReq)
	if plainRR.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("text/plain status=%d, want 415", plainRR.Code)
	}
	trailReq := httptest.NewRequest(http.MethodPost, "/v1/support/chat", strings.NewReader(`{"message":"hi"}{"extra":true}`))
	trailReq.Header.Set("Content-Type", "application/json")
	trailRR := httptest.NewRecorder()
	h.ServeHTTP(trailRR, trailReq)
	if trailRR.Code != http.StatusBadRequest {
		t.Fatalf("trailing JSON status=%d, want 400", trailRR.Code)
	}
}

func TestSupportPublicVisitorChatAndClaim(t *testing.T) {
	h, store, _, cfg := newTestHarness(t, fakeOAuth{}, WithHTTPClient(modelsOKClient()))
	key := seedSupportAccountAndKey(t, store, cfg, "acct_claim_1")

	create := doSupportJSON(t, h, http.MethodPost, "/v1/support/chat", "", "", map[string]any{
		"message":     "Do you support Claude Code?",
		"source_page": "/plans/",
	})
	if create.Code != http.StatusCreated {
		t.Fatalf("public chat create status=%d body=%s", create.Code, create.Body.String())
	}
	var out supportThreadResponse
	if err := json.Unmarshal(create.Body.Bytes(), &out); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if !strings.HasPrefix(out.VisitorToken, "sv_") {
		t.Fatalf("expected sv_ visitor token, got %q", out.VisitorToken)
	}

	// Missing/wrong token gets 404.
	if resp := doSupportJSON(t, h, http.MethodGet, "/v1/support/chat/"+out.Ticket.TicketID, "", "", nil); resp.Code != http.StatusNotFound {
		t.Fatalf("missing token status=%d, want 404", resp.Code)
	}
	if resp := doSupportJSON(t, h, http.MethodGet, "/v1/support/chat/"+out.Ticket.TicketID, "", "sv_"+strings.Repeat("0", 64), nil); resp.Code != http.StatusNotFound {
		t.Fatalf("wrong token status=%d, want 404", resp.Code)
	}

	// Valid visitor token can read and reply with optional email.
	reply := doSupportJSON(t, h, http.MethodPost, "/v1/support/chat/"+out.Ticket.TicketID+"/messages", "", out.VisitorToken, map[string]any{
		"message": "Also asking about pricing.",
		"email":   "visitor@example.com",
	})
	if reply.Code != http.StatusCreated {
		t.Fatalf("visitor reply status=%d body=%s", reply.Code, reply.Body.String())
	}

	// Claim thread into signed-in account.
	claim := doSupportJSON(t, h, http.MethodPost, "/v1/tickets/claim", key, out.VisitorToken, map[string]any{
		"ticket_id": out.Ticket.TicketID,
	})
	if claim.Code != http.StatusOK {
		t.Fatalf("claim status=%d body=%s", claim.Code, claim.Body.String())
	}
	// Buyer now reads it under /v1/tickets/{id}; visitor endpoint returns 404.
	if resp := doSupportJSON(t, h, http.MethodGet, "/v1/tickets/"+out.Ticket.TicketID, key, "", nil); resp.Code != http.StatusOK {
		t.Fatalf("buyer get claimed status=%d body=%s", resp.Code, resp.Body.String())
	}
	if resp := doSupportJSON(t, h, http.MethodGet, "/v1/support/chat/"+out.Ticket.TicketID, "", out.VisitorToken, nil); resp.Code != http.StatusNotFound {
		t.Fatalf("visitor get after claim status=%d, want 404", resp.Code)
	}
	// Repeat claim returns 404 because visitor_token_hash is revoked on claim.
	if resp := doSupportJSON(t, h, http.MethodPost, "/v1/tickets/claim", key, out.VisitorToken, map[string]any{
		"ticket_id": out.Ticket.TicketID,
	}); resp.Code != http.StatusNotFound {
		t.Fatalf("repeat claim status=%d, want 404", resp.Code)
	}
	// Claiming a closed visitor ticket returns 409.
	closedVis := doSupportJSON(t, h, http.MethodPost, "/v1/support/chat", "", "", map[string]any{
		"message": "Quick question to close",
	})
	if closedVis.Code != http.StatusCreated {
		t.Fatalf("closed visitor create status=%d body=%s", closedVis.Code, closedVis.Body.String())
	}
	var closedOut supportThreadResponse
	if err := json.Unmarshal(closedVis.Body.Bytes(), &closedOut); err != nil {
		t.Fatalf("unmarshal closed visitor: %v", err)
	}
	if resp := doSupportJSON(t, h, http.MethodPost, "/v1/support/chat/"+closedOut.Ticket.TicketID+"/close", "", closedOut.VisitorToken, nil); resp.Code != http.StatusOK {
		t.Fatalf("close visitor status=%d body=%s", resp.Code, resp.Body.String())
	}
	if resp := doSupportJSON(t, h, http.MethodPost, "/v1/tickets/claim", key, closedOut.VisitorToken, map[string]any{
		"ticket_id": closedOut.Ticket.TicketID,
	}); resp.Code != http.StatusConflict {
		t.Fatalf("claim closed visitor status=%d, want 409", resp.Code)
	}
	// Rate limit check: 2 chats already created above; next 3 succeed, 6th returns 429.
	for i := 2; i < supportPublicCreatePerIPPerHour; i++ {
		r := doSupportJSON(t, h, http.MethodPost, "/v1/support/chat", "", "", map[string]any{
			"message": "rate limit check",
		})
		if r.Code != http.StatusCreated {
			t.Fatalf("public chat %d status=%d body=%s", i, r.Code, r.Body.String())
		}
	}
	limited := doSupportJSON(t, h, http.MethodPost, "/v1/support/chat", "", "", map[string]any{
		"message": "one too many",
	})
	if limited.Code != http.StatusTooManyRequests {
		t.Fatalf("6th public chat status=%d, want 429", limited.Code)
	}
}

func TestSupportTransactionalResendRequest(t *testing.T) {
	c := notifications.ResendClient{APIKey: "re_test", From: "Malibu <hello@mail.malibu.tech>"}
	body, hdr, err := c.BuildResendRequest(notifications.Message{
		To: "user@example.com", Subject: "Re: Help", Text: "hi", HTML: "<p>hi</p>",
		IdempotencyKey: "ticket-reply:tmsg_1", Transactional: true,
	})
	if err != nil {
		t.Fatalf("BuildResendRequest transactional: %v", err)
	}
	if hdr.Get("Idempotency-Key") != "ticket-reply:tmsg_1" {
		t.Fatalf("missing Idempotency-Key header: %v", hdr)
	}
	if strings.Contains(string(body), "List-Unsubscribe") || strings.Contains(string(body), `"headers"`) {
		t.Fatalf("transactional email should omit List-Unsubscribe and null headers: %s", string(body))
	}
}

func TestSupportReplyMessageHashLink(t *testing.T) {
	srv := &Server{}
	srv.cfg.Support.ConsoleBaseURL = "https://malibu.tech/console/tickets/"
	msg := srv.supportReplyMessage(
		"user@example.com",
		storage.SupportTicket{
			TicketID:  "tkt_abc123",
			AccountID: "acct_1",
			Subject:   "Need help",
		},
		storage.SupportTicketMessage{
			MessageID:   "tmsg_1",
			SenderLabel: "Malibu Support",
			Body:        "We took a look.",
		},
	)
	const wantLink = "https://malibu.tech/console/tickets/#ticket=tkt_abc123"
	if !strings.Contains(msg.Text, wantLink) {
		t.Fatalf("text body missing hash link %q: %s", wantLink, msg.Text)
	}
	if !strings.Contains(msg.HTML, `href="`+wantLink+`"`) {
		t.Fatalf("html body missing hash link %q: %s", wantLink, msg.HTML)
	}
	if strings.Contains(msg.Text, "/?ticket=") || strings.Contains(msg.HTML, "/?ticket=") {
		t.Fatalf("reply message must not emit /?ticket= query link: text=%s html=%s", msg.Text, msg.HTML)
	}
}

func jsonTestResponse(status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func TestSupportDiagnosticsHasPaidHistory(t *testing.T) {
	const agentTok = "agent-token-paid-history-0123456789abcdef"

	cases := []struct {
		name      string
		balStatus int
		balBody   string
		plStatus  int
		plBody    string
		wantSet   bool
		wantPaid  bool
	}{
		{
			name:      "paid_via_prepaid_balance",
			balStatus: http.StatusOK,
			balBody:   `{"paid":"10.00","available":"0.00","credit_balance":"0.00"}`,
			plStatus:  http.StatusOK,
			plBody:    `{"paid_credits":0}`,
			wantSet:   true,
			wantPaid:  true,
		},
		{
			name:      "paid_via_stripe_dispute_frozen",
			balStatus: http.StatusOK,
			balBody:   `{"paid":"0.00","stripe_dispute_frozen":true}`,
			plStatus:  http.StatusOK,
			plBody:    `{"paid_credits":0}`,
			wantSet:   true,
			wantPaid:  true,
		},
		{
			name:      "paid_via_plans_unlimited_active",
			balStatus: http.StatusOK,
			balBody:   `{"paid":"0.00"}`,
			plStatus:  http.StatusOK,
			plBody:    `{"paid_credits":0,"unlimited":{"active":true,"subscription_status":"active","period_start_utc":"2026-12-01T00:00:00Z"}}`,
			wantSet:   true,
			wantPaid:  true,
		},
		{
			name:      "unpaid_legacy_trial_active_without_paid_status",
			balStatus: http.StatusOK,
			balBody:   `{"paid":"0.00"}`,
			plStatus:  http.StatusOK,
			plBody:    `{"paid_credits":0,"unlimited":{"active":true,"trial_active":true,"subscription_status":"trialing"}}`,
			wantSet:   true,
			wantPaid:  false,
		},
		{
			name:      "paid_via_plans_historical_subscription_status",
			balStatus: http.StatusOK,
			balBody:   `{"paid":"0.00"}`,
			plStatus:  http.StatusOK,
			plBody:    `{"paid_credits":0,"unlimited":{"active":false,"subscription_status":"canceled","period_start_utc":"2026-11-01T00:00:00Z"}}`,
			wantSet:   true,
			wantPaid:  true,
		},
		{
			name:      "unpaid_legacy_incomplete_subscription",
			balStatus: http.StatusOK,
			balBody:   `{"paid":"0.00"}`,
			plStatus:  http.StatusOK,
			plBody:    `{"paid_credits":0,"unlimited":{"active":false,"subscription_status":"incomplete","subscription_mode":"trial"}}`,
			wantSet:   true,
			wantPaid:  false,
		},
		{
			name:      "unpaid_legacy_canceled_without_period",
			balStatus: http.StatusOK,
			balBody:   `{"paid":"0.00"}`,
			plStatus:  http.StatusOK,
			plBody:    `{"paid_credits":0,"unlimited":{"active":false,"subscription_status":"canceled"}}`,
			wantSet:   true,
			wantPaid:  false,
		},
		{
			name:      "paid_via_authoritative_plans_flag_true",
			balStatus: http.StatusServiceUnavailable,
			balBody:   `{"error":"should_not_be_called"}`,
			plStatus:  http.StatusOK,
			plBody:    `{"has_paid_history":true,"paid_credits":0}`,
			wantSet:   true,
			wantPaid:  true,
		},
		{
			name:      "unpaid_via_authoritative_plans_flag_false",
			balStatus: http.StatusServiceUnavailable,
			balBody:   `{"error":"should_not_be_called"}`,
			plStatus:  http.StatusOK,
			plBody:    `{"has_paid_history":false,"paid_credits":0,"unlimited":{"active":false,"subscription_status":"incomplete"}}`,
			wantSet:   true,
			wantPaid:  false,
		},
		{
			name:      "paid_via_account_frozen_legacy_fallback",
			balStatus: http.StatusOK,
			balBody:   `{"paid":"0.00","account_frozen":true}`,
			plStatus:  http.StatusOK,
			plBody:    `{"paid_credits":0}`,
			wantSet:   true,
			wantPaid:  true,
		},
		{
			name:      "paid_via_plans_paid_credits",
			balStatus: http.StatusOK,
			balBody:   `{"paid":"0.00"}`,
			plStatus:  http.StatusOK,
			plBody:    `{"paid_credits":5000000}`,
			wantSet:   true,
			wantPaid:  true,
		},
		{
			name:      "paid_via_member_tier",
			balStatus: http.StatusOK,
			balBody:   `{"paid":"0.00"}`,
			plStatus:  http.StatusOK,
			plBody:    `{"paid_credits":0,"member":{"tier":"starter","deposits_30d_credits":9000000}}`,
			wantSet:   true,
			wantPaid:  true,
		},
		{
			name:      "unpaid_with_promo_and_trial_eligible",
			balStatus: http.StatusOK,
			balBody:   `{"paid":"0.00","available":"5.00","credit_balance":"5.00"}`,
			plStatus:  http.StatusOK,
			plBody:    `{"active":false,"paid_credits":0,"available_credits":5000000,"unlimited":{"active":false,"trial_eligible":true},"member":{"deposits_30d_credits":0}}`,
			wantSet:   true,
			wantPaid:  false,
		},
		{
			name:      "fail_open_on_balance_error",
			balStatus: http.StatusServiceUnavailable,
			balBody:   `{"error":"down"}`,
			plStatus:  http.StatusOK,
			plBody:    `{"paid_credits":0}`,
			wantSet:   false,
		},
		{
			name:      "fail_open_on_plans_error",
			balStatus: http.StatusOK,
			balBody:   `{"paid":"0.00"}`,
			plStatus:  http.StatusServiceUnavailable,
			plBody:    `{"error":"down"}`,
			wantSet:   false,
		},
		{
			name:      "fail_open_on_missing_paid_field",
			balStatus: http.StatusOK,
			balBody:   `{"available":"0.00"}`,
			plStatus:  http.StatusOK,
			plBody:    `{"paid_credits":0}`,
			wantSet:   false,
		},
		{
			name:      "fail_open_on_missing_paid_credits_field",
			balStatus: http.StatusOK,
			balBody:   `{"paid":"0.00"}`,
			plStatus:  http.StatusOK,
			plBody:    `{"active":false}`,
			wantSet:   false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				switch r.URL.Path {
				case "/internal/prepaid/balance":
					return jsonTestResponse(tc.balStatus, tc.balBody), nil
				case "/internal/plans/me":
					return jsonTestResponse(tc.plStatus, tc.plBody), nil
				default:
					return jsonTestResponse(http.StatusOK, `{}`), nil
				}
			})}
			h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
				c.Support.AgentToken = agentTok
			}, WithHTTPClient(client))

			key := seedSupportAccountAndKey(t, store, cfg, "acct_diag_1")
			create := doSupportJSON(t, h, http.MethodPost, "/v1/tickets", key, "", map[string]any{
				"category": "general",
				"subject":  "Diag check",
				"message":  "Checking paid history flag.",
			})
			if create.Code != http.StatusCreated {
				t.Fatalf("create ticket status=%d body=%s", create.Code, create.Body.String())
			}
			var created supportThreadResponse
			if err := json.Unmarshal(create.Body.Bytes(), &created); err != nil {
				t.Fatalf("unmarshal created: %v", err)
			}
			admResp := doSupportJSON(t, h, http.MethodGet, "/admin/tickets/"+created.Ticket.TicketID, agentTok, "", nil)
			if admResp.Code != http.StatusOK {
				t.Fatalf("admin get status=%d body=%s", admResp.Code, admResp.Body.String())
			}
			var adm supportAdminThread
			if err := json.Unmarshal(admResp.Body.Bytes(), &adm); err != nil {
				t.Fatalf("unmarshal admin: %v", err)
			}
			if adm.Diagnostics == nil || !adm.Diagnostics.Available {
				t.Fatalf("expected diagnostics available, got %+v", adm.Diagnostics)
			}
			if !tc.wantSet {
				if adm.Diagnostics.HasPaidHistory != nil {
					t.Fatalf("got has_paid_history=%v, want nil", *adm.Diagnostics.HasPaidHistory)
				}
				if strings.Contains(admResp.Body.String(), `"has_paid_history"`) {
					t.Fatalf("expected has_paid_history omitted when nil, got %s", admResp.Body.String())
				}
				return
			}
			if adm.Diagnostics.HasPaidHistory == nil || *adm.Diagnostics.HasPaidHistory != tc.wantPaid {
				t.Fatalf("got has_paid_history=%v, want %v", adm.Diagnostics.HasPaidHistory, tc.wantPaid)
			}
		})
	}
}

func doSupportJSONFromIP(t *testing.T, h http.Handler, method, path, bearer, remoteAddr string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		rdr = bytes.NewReader(b)
	}
	req := httptest.NewRequest(method, path, rdr)
	req.RemoteAddr = remoteAddr
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	return rr
}

func TestSupportUnpaidRateLimitsAndPaidUnaffected(t *testing.T) {
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	paidAccounts := map[string]bool{
		"acct_paid_1": true,
	}
	coordDown := false

	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		mu.Lock()
		down := coordDown
		acct := r.Header.Get(prepaidAccountHeader)
		if acct == "" {
			acct = r.Header.Get(affiliateAccountHeader)
		}
		isPaid := paidAccounts[acct]
		mu.Unlock()

		if down {
			return jsonTestResponse(http.StatusServiceUnavailable, `{"error":"down"}`), nil
		}
		switch r.URL.Path {
		case "/internal/prepaid/balance":
			if isPaid {
				return jsonTestResponse(http.StatusOK, `{"paid":"25.00"}`), nil
			}
			return jsonTestResponse(http.StatusOK, `{"paid":"0.00"}`), nil
		case "/internal/plans/me":
			return jsonTestResponse(http.StatusOK, `{"active":false,"paid_credits":0}`), nil
		default:
			return jsonTestResponse(http.StatusOK, `{}`), nil
		}
	})}

	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {},
		WithNow(func() time.Time { return now }), WithHTTPClient(client))

	unpaidKey := seedSupportAccountAndKey(t, store, cfg, "acct_unpaid_1")
	paidKey := seedSupportAccountAndKey(t, store, cfg, "acct_paid_1")
	failOpenKey := seedSupportAccountAndKey(t, store, cfg, "acct_failopen_1")

	// Unpaid account: 1st ticket succeeds.
	r1 := doSupportJSONFromIP(t, h, http.MethodPost, "/v1/tickets", unpaidKey, "198.51.100.20:1001", map[string]any{
		"category": "general", "subject": "First", "message": "First unpaid ticket",
	})
	if r1.Code != http.StatusCreated {
		t.Fatalf("unpaid 1st ticket status=%d body=%s", r1.Code, r1.Body.String())
	}
	var first supportThreadResponse
	if err := json.Unmarshal(r1.Body.Bytes(), &first); err != nil {
		t.Fatalf("unmarshal 1st: %v", err)
	}

	// Unpaid account: 2nd ticket while 1st is open hits maxOpen=1 (too_many_open_tickets).
	r2 := doSupportJSONFromIP(t, h, http.MethodPost, "/v1/tickets", unpaidKey, "198.51.100.20:1002", map[string]any{
		"category": "general", "subject": "Second", "message": "Should hit open limit",
	})
	if r2.Code != http.StatusTooManyRequests || !strings.Contains(r2.Body.String(), `"too_many_open_tickets"`) {
		t.Fatalf("unpaid 2nd open ticket status=%d body=%s, want 429 too_many_open_tickets", r2.Code, r2.Body.String())
	}

	// Close 1st ticket; 2nd ticket within 24h hits 1/24h rate limit (support_rate_limited).
	if cl := doSupportJSONFromIP(t, h, http.MethodPost, "/v1/tickets/"+first.Ticket.TicketID+"/close", unpaidKey, "198.51.100.20:1003", nil); cl.Code != http.StatusOK {
		t.Fatalf("close 1st ticket status=%d body=%s", cl.Code, cl.Body.String())
	}
	r3 := doSupportJSONFromIP(t, h, http.MethodPost, "/v1/tickets", unpaidKey, "198.51.100.20:1004", map[string]any{
		"category": "general", "subject": "After close", "message": "Should hit 24h cap",
	})
	if r3.Code != http.StatusTooManyRequests || !strings.Contains(r3.Body.String(), `"support_rate_limited"`) {
		t.Fatalf("unpaid same-day after close status=%d body=%s, want 429 support_rate_limited", r3.Code, r3.Body.String())
	}

	// After 24h+, unpaid account can open a new ticket again.
	now = now.Add(24*time.Hour + time.Minute)
	r4 := doSupportJSONFromIP(t, h, http.MethodPost, "/v1/tickets", unpaidKey, "198.51.100.20:1005", map[string]any{
		"category": "general", "subject": "Next day", "message": "Allowed after 24h",
	})
	if r4.Code != http.StatusCreated {
		t.Fatalf("unpaid next-day ticket status=%d body=%s", r4.Code, r4.Body.String())
	}

	// Per-IP wallet-rotation limit: 5 fresh unpaid wallets from same IP succeed, 6th returns 429.
	const sharedIP = "203.0.113.50:2000"
	for i := 0; i < supportUnpaidCreatePerIPPerHour; i++ {
		acctID := "acct_rot_" + string(rune('a'+i))
		k := seedSupportAccountAndKey(t, store, cfg, acctID)
		rr := doSupportJSONFromIP(t, h, http.MethodPost, "/v1/tickets", k, sharedIP, map[string]any{
			"category": "general", "subject": "Rot", "message": "Rotated wallet ticket",
		})
		if rr.Code != http.StatusCreated {
			t.Fatalf("rotated unpaid %d status=%d body=%s", i, rr.Code, rr.Body.String())
		}
	}
	rot6Key := seedSupportAccountAndKey(t, store, cfg, "acct_rot_f")
	rot6 := doSupportJSONFromIP(t, h, http.MethodPost, "/v1/tickets", rot6Key, sharedIP, map[string]any{
		"category": "general", "subject": "Rot6", "message": "Should be IP limited",
	})
	if rot6.Code != http.StatusTooManyRequests || !strings.Contains(rot6.Body.String(), `"support_rate_limited"`) {
		t.Fatalf("6th rotated unpaid wallet status=%d body=%s, want 429 support_rate_limited", rot6.Code, rot6.Body.String())
	}

	// Paying account sharing the exact same IP is completely unaffected (can open all 5 tickets).
	for i := 0; i < supportMaxOpenPerAccount; i++ {
		rr := doSupportJSONFromIP(t, h, http.MethodPost, "/v1/tickets", paidKey, sharedIP, map[string]any{
			"category": "billing", "subject": "Paid", "message": "Paying customer ticket",
		})
		if rr.Code != http.StatusCreated {
			t.Fatalf("paid ticket %d on shared IP status=%d body=%s", i, rr.Code, rr.Body.String())
		}
	}

	// Coordinator outage fails open: account can open >1 ticket on the shared IP.
	mu.Lock()
	coordDown = true
	mu.Unlock()
	for i := 0; i < 2; i++ {
		rr := doSupportJSONFromIP(t, h, http.MethodPost, "/v1/tickets", failOpenKey, sharedIP, map[string]any{
			"category": "general", "subject": "Outage", "message": "Fail-open ticket",
		})
		if rr.Code != http.StatusCreated {
			t.Fatalf("fail-open ticket %d status=%d body=%s", i, rr.Code, rr.Body.String())
		}
	}
}

func TestSupportUnpaidClaimReopenAtomicBatchAndTTL(t *testing.T) {
	const agentTok = "agent-token-claim-reopen-0123456789abcdef"
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)

	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/internal/plans/me":
			return jsonTestResponse(http.StatusOK, `{"has_paid_history":false,"active":false,"paid_credits":0}`), nil
		default:
			return jsonTestResponse(http.StatusOK, `{}`), nil
		}
	})}

	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
		c.Support.AgentToken = agentTok
	}, WithNow(func() time.Time { return now }), WithHTTPClient(client))

	// 1. Atomic batch: shared IP rejection must NOT burn the blocked unpaid user's 24h account slot.
	const natIP = "203.0.113.77:3000"
	for i := 0; i < supportUnpaidCreatePerIPPerHour; i++ {
		k := seedSupportAccountAndKey(t, store, cfg, "acct_nat_"+string(rune('a'+i)))
		rr := doSupportJSONFromIP(t, h, http.MethodPost, "/v1/tickets", k, natIP, map[string]any{
			"category": "general", "subject": "Fill", "message": "Filling shared IP",
		})
		if rr.Code != http.StatusCreated {
			t.Fatalf("nat fill %d status=%d body=%s", i, rr.Code, rr.Body.String())
		}
	}
	victimKey := seedSupportAccountAndKey(t, store, cfg, "acct_nat_victim")
	blocked := doSupportJSONFromIP(t, h, http.MethodPost, "/v1/tickets", victimKey, natIP, map[string]any{
		"category": "general", "subject": "Blocked", "message": "Blocked by shared IP",
	})
	if blocked.Code != http.StatusTooManyRequests {
		t.Fatalf("victim on saturated IP status=%d, want 429", blocked.Code)
	}
	// Advance just 1h+1m (IP window resets, account 24h window would NOT have reset if burned).
	now = now.Add(time.Hour + time.Minute)
	recovered := doSupportJSONFromIP(t, h, http.MethodPost, "/v1/tickets", victimKey, natIP, map[string]any{
		"category": "general", "subject": "Recovered", "message": "Should succeed without burning 24h slot",
	})
	if recovered.Code != http.StatusCreated {
		t.Fatalf("victim after IP window reset status=%d body=%s, want 201", recovered.Code, recovered.Body.String())
	}

	// 2. Unpaid /v1/tickets/claim respects maxOpen=1 and 1/24h.
	claimKey := seedSupportAccountAndKey(t, store, cfg, "acct_unpaid_claim")
	vis1 := doSupportJSON(t, h, http.MethodPost, "/v1/support/chat", "", "", map[string]any{"message": "vis 1"})
	vis2 := doSupportJSON(t, h, http.MethodPost, "/v1/support/chat", "", "", map[string]any{"message": "vis 2"})
	var v1, v2 supportThreadResponse
	if err := json.Unmarshal(vis1.Body.Bytes(), &v1); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(vis2.Body.Bytes(), &v2); err != nil {
		t.Fatal(err)
	}
	doClaim := func(acctKey, remoteAddr, ticketID, visitorToken string) *httptest.ResponseRecorder {
		b, _ := json.Marshal(map[string]any{"ticket_id": ticketID})
		req := httptest.NewRequest(http.MethodPost, "/v1/tickets/claim", bytes.NewReader(b))
		req.RemoteAddr = remoteAddr
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+acctKey)
		req.Header.Set(supportVisitorTokenHeader, visitorToken)
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		return rr
	}
	c1 := doClaim(claimKey, "198.51.100.88:1001", v1.Ticket.TicketID, v1.VisitorToken)
	if c1.Code != http.StatusOK {
		t.Fatalf("claim 1 status=%d body=%s", c1.Code, c1.Body.String())
	}
	c2 := doClaim(claimKey, "198.51.100.88:1002", v2.Ticket.TicketID, v2.VisitorToken)
	if c2.Code != http.StatusTooManyRequests || !strings.Contains(c2.Body.String(), `"too_many_open_tickets"`) {
		t.Fatalf("claim 2 status=%d body=%s, want 429 too_many_open_tickets", c2.Code, c2.Body.String())
	}
	// Close ticket 1; claiming ticket 2 within 24h hits support_rate_limited.
	if cl := doSupportJSONFromIP(t, h, http.MethodPost, "/v1/tickets/"+v1.Ticket.TicketID+"/close", claimKey, "198.51.100.88:1003", nil); cl.Code != http.StatusOK {
		t.Fatalf("close claimed 1 status=%d", cl.Code)
	}
	c2b := doClaim(claimKey, "198.51.100.88:1004", v2.Ticket.TicketID, v2.VisitorToken)
	if c2b.Code != http.StatusTooManyRequests || !strings.Contains(c2b.Body.String(), `"support_rate_limited"`) {
		t.Fatalf("claim 2 after close status=%d body=%s, want 429 support_rate_limited", c2b.Code, c2b.Body.String())
	}

	// 3. Unpaid reply to resolved ticket cannot reopen above maxOpen=1.
	reopenKey := seedSupportAccountAndKey(t, store, cfg, "acct_unpaid_reopen")
	t1Resp := doSupportJSONFromIP(t, h, http.MethodPost, "/v1/tickets", reopenKey, "198.51.100.90:1001", map[string]any{
		"category": "general", "subject": "T1", "message": "First ticket",
	})
	if t1Resp.Code != http.StatusCreated {
		t.Fatalf("reopen t1 create status=%d body=%s", t1Resp.Code, t1Resp.Body.String())
	}
	var t1 supportThreadResponse
	if err := json.Unmarshal(t1Resp.Body.Bytes(), &t1); err != nil {
		t.Fatal(err)
	}
	if p := doSupportJSON(t, h, http.MethodPatch, "/admin/tickets/"+t1.Ticket.TicketID, cfg.Coordinator.OperatorKey, "", map[string]any{"status": "resolved"}); p.Code != http.StatusOK {
		t.Fatalf("resolve t1 status=%d body=%s", p.Code, p.Body.String())
	}
	now = now.Add(24*time.Hour + time.Minute)
	t2Resp := doSupportJSONFromIP(t, h, http.MethodPost, "/v1/tickets", reopenKey, "198.51.100.90:1002", map[string]any{
		"category": "general", "subject": "T2", "message": "Second ticket next day",
	})
	if t2Resp.Code != http.StatusCreated {
		t.Fatalf("reopen t2 create status=%d body=%s", t2Resp.Code, t2Resp.Body.String())
	}
	reopenResp := doSupportJSONFromIP(t, h, http.MethodPost, "/v1/tickets/"+t1.Ticket.TicketID+"/messages", reopenKey, "198.51.100.90:1003", map[string]any{
		"message": "Trying to reopen T1 while T2 is open",
	})
	if reopenResp.Code != http.StatusTooManyRequests || !strings.Contains(reopenResp.Body.String(), `"too_many_open_tickets"`) {
		t.Fatalf("reopen t1 status=%d body=%s, want 429 too_many_open_tickets", reopenResp.Code, reopenResp.Body.String())
	}

	// 4. 24h memory bucket is NOT prematurely evicted at 5m idle.
	lim := newRequestRateLimiter()
	t0 := time.Date(2026, 12, 29, 0, 0, 0, 0, time.UTC)
	if !lim.allowWithRefillPeriod("day:acct", 1, t0, 24*time.Hour).Admitted {
		t.Fatal("expected initial 24h allow")
	}
	// Trigger pruning 10 minutes later; bucket must remain enforced.
	lim.allowWithRefillPeriod("other:key", 5, t0.Add(10*time.Minute), time.Hour)
	if lim.peekWithRefillPeriod("day:acct", 1, t0.Add(10*time.Minute), 24*time.Hour) {
		t.Fatal("24h bucket was prematurely evicted after 10 minutes")
	}
}

type fakeSupportDiagReadStore struct {
	ReadStore
	fn func(ctx context.Context, accountID string, now time.Time, recentLimit int) (storage.SupportAccountDiagnosticsData, error)
}

func (f fakeSupportDiagReadStore) SupportAccountDiagnostics(ctx context.Context, accountID string, now time.Time, recentLimit int) (storage.SupportAccountDiagnosticsData, error) {
	return f.fn(ctx, accountID, now, recentLimit)
}

func TestSupportDiagnosticsOperatorPrefixRedactionAndErrors(t *testing.T) {
	const agentTok = "agent-token-diag-err-0123456789abcdef"
	now := time.Date(2026, 12, 30, 6, 0, 0, 0, time.UTC)
	today := now.Format("2006-01-02")
	yesterday := now.Add(-24 * time.Hour).Format("2006-01-02")

	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
		c.Support.AgentToken = agentTok
	}, WithNow(func() time.Time { return now }), WithHTTPClient(modelsOKClient()))

	keyA := seedSupportAccountAndKey(t, store, cfg, "acct_diag_busy")
	keyB := seedSupportAccountAndKey(t, store, cfg, "acct_diag_other")

	// Seed 15 requests spanning yesterday-within-24h and today UTC, plus 12 active reservations.
	var wantToday, want24h, wantReserved int64
	for i := 0; i < 6; i++ {
		toks := int64(100 + i)
		if err := store.EnsureUsageEvent(context.Background(), storage.UsageEvent{
			RequestID: fmt.Sprintf("diag_y_%02d", i), AccountID: "acct_diag_busy", WindowDate: yesterday,
			PromptTokens: toks, CompletionTokens: 0, TotalTokens: toks,
			TokenSource: "provider_reported", Outcome: "ok", CreatedAt: now.Add(-time.Duration(18-i) * time.Hour),
		}); err != nil {
			t.Fatalf("seed yday %d: %v", i, err)
		}
		want24h += toks
	}
	for i := 0; i < 9; i++ {
		toks := int64(200 + i)
		if err := store.EnsureUsageEvent(context.Background(), storage.UsageEvent{
			RequestID: fmt.Sprintf("diag_t_%02d", i), AccountID: "acct_diag_busy", WindowDate: today,
			PromptTokens: toks, CompletionTokens: 0, TotalTokens: toks,
			TokenSource: "provider_reported", Outcome: "ok", CreatedAt: now.Add(-time.Duration(9-i) * 10 * time.Minute),
		}); err != nil {
			t.Fatalf("seed today %d: %v", i, err)
		}
		wantToday += toks
		want24h += toks
	}
	for i := 0; i < 12; i++ {
		toks := int64(30 + i)
		if _, err := store.ReserveQuota(context.Background(), storage.ReservationRequest{
			AccountID: "acct_diag_busy", RequestID: fmt.Sprintf("diag_res_%02d", i), WindowDate: today,
			RequestedTokens: toks, DailyQuota: 100000, CreatedAt: now.Add(-time.Minute), ExpiresAt: now.Add(10 * time.Minute),
		}); err != nil {
			t.Fatalf("ReserveQuota %d: %v", i, err)
		}
		wantReserved += toks
	}
	// Cross-account event/key must stay isolated.
	if err := store.EnsureUsageEvent(context.Background(), storage.UsageEvent{
		RequestID: "diag_other_ev", AccountID: "acct_diag_other", WindowDate: today,
		PromptTokens: 99999, CompletionTokens: 0, TotalTokens: 99999,
		TokenSource: "provider_reported", Outcome: "ok", CreatedAt: now.Add(-5 * time.Minute),
	}); err != nil {
		t.Fatalf("seed other: %v", err)
	}
	_ = keyB

	// Anonymous visitor ticket returns nil diagnostics (omitted from JSON).
	anonCreate := doSupportJSON(t, h, http.MethodPost, "/v1/support/chat", "", "", map[string]any{"message": "anonymous question"})
	if anonCreate.Code != http.StatusCreated {
		t.Fatalf("anon create status=%d body=%s", anonCreate.Code, anonCreate.Body.String())
	}
	var anonCreated supportThreadResponse
	if err := json.Unmarshal(anonCreate.Body.Bytes(), &anonCreated); err != nil {
		t.Fatal(err)
	}
	anonAdm := doSupportJSON(t, h, http.MethodGet, "/admin/tickets/"+anonCreated.Ticket.TicketID, cfg.Coordinator.OperatorKey, "", nil)
	if anonAdm.Code != http.StatusOK {
		t.Fatalf("anon admin get status=%d body=%s", anonAdm.Code, anonAdm.Body.String())
	}
	var anonThread supportAdminThread
	if err := json.Unmarshal(anonAdm.Body.Bytes(), &anonThread); err != nil {
		t.Fatal(err)
	}
	if anonThread.Diagnostics != nil || strings.Contains(anonAdm.Body.String(), `"diagnostics"`) {
		t.Fatalf("expected nil/omitted diagnostics for anonymous ticket, got %s", anonAdm.Body.String())
	}

	// Create ticket for busy account.
	create := doSupportJSON(t, h, http.MethodPost, "/v1/tickets", keyA, "", map[string]any{
		"category": "general", "subject": "Usage check", "message": "Checking full sums.",
	})
	if create.Code != http.StatusCreated {
		t.Fatalf("create ticket status=%d body=%s", create.Code, create.Body.String())
	}
	var created supportThreadResponse
	if err := json.Unmarshal(create.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}

	// Operator gets key_hash_prefix + exact sums across all rows.
	opResp := doSupportJSON(t, h, http.MethodGet, "/admin/tickets/"+created.Ticket.TicketID, cfg.Coordinator.OperatorKey, "", nil)
	if opResp.Code != http.StatusOK {
		t.Fatalf("operator get status=%d body=%s", opResp.Code, opResp.Body.String())
	}
	var opThread supportAdminThread
	if err := json.Unmarshal(opResp.Body.Bytes(), &opThread); err != nil {
		t.Fatal(err)
	}
	if opThread.Diagnostics == nil || !opThread.Diagnostics.Available {
		t.Fatalf("expected operator diagnostics available, got %+v", opThread.Diagnostics)
	}
	if opThread.Diagnostics.TokensToday != wantToday || opThread.Diagnostics.Tokens24h != want24h || opThread.Diagnostics.TokensToday == opThread.Diagnostics.Tokens24h {
		t.Fatalf("unexpected token sums: today=%d (want %d) 24h=%d (want %d)", opThread.Diagnostics.TokensToday, wantToday, opThread.Diagnostics.Tokens24h, want24h)
	}
	if opThread.Diagnostics.ActiveReserved != wantReserved {
		t.Fatalf("active_reserved_tokens=%d, want %d", opThread.Diagnostics.ActiveReserved, wantReserved)
	}
	if len(opThread.Diagnostics.RecentRequests) != 10 {
		t.Fatalf("len(recent_requests)=%d, want 10", len(opThread.Diagnostics.RecentRequests))
	}
	if len(opThread.Diagnostics.APIKeys) != 1 || opThread.Diagnostics.APIKeys[0].Prefix == "" {
		t.Fatalf("expected operator diagnostics to include key_hash_prefix, got %+v", opThread.Diagnostics.APIKeys)
	}

	// Agent gets empty key prefix.
	agResp := doSupportJSON(t, h, http.MethodGet, "/admin/tickets/"+created.Ticket.TicketID, agentTok, "", nil)
	if agResp.Code != http.StatusOK {
		t.Fatalf("agent get status=%d body=%s", agResp.Code, agResp.Body.String())
	}
	var agThread supportAdminThread
	if err := json.Unmarshal(agResp.Body.Bytes(), &agThread); err != nil {
		t.Fatal(err)
	}
	if agThread.Diagnostics == nil || len(agThread.Diagnostics.APIKeys) != 1 || agThread.Diagnostics.APIKeys[0].Prefix != "" {
		t.Fatalf("expected agent diagnostics prefix redacted, got %+v", agThread.Diagnostics)
	}

	// Distinct error reasons + no account_id in slog warnings.
	cases := []struct {
		name string
		err  error
		want string
	}{
		{name: "deadline_exceeded", err: context.DeadlineExceeded, want: "account_snapshot_timeout"},
		{name: "canceled", err: context.Canceled, want: "account_snapshot_timeout"},
		{name: "not_found", err: storage.ErrNotFound, want: "account_not_found"},
		{name: "query_error", err: errors.New("sqlite busy"), want: "account_snapshot_query_error"},
	}
	origLogger := slog.Default()
	defer slog.SetDefault(origLogger)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var logBuf bytes.Buffer
			slog.SetDefault(slog.New(slog.NewTextHandler(&logBuf, nil)))
			srv := &Server{
				readOnlyStore: fakeSupportDiagReadStore{
					fn: func(_ context.Context, _ string, _ time.Time, _ int) (storage.SupportAccountDiagnosticsData, error) {
						return storage.SupportAccountDiagnosticsData{}, tc.err
					},
				},
				now: func() time.Time { return now },
			}
			diag := srv.buildSupportDiagnostics(context.Background(), storage.SupportTicket{AccountID: "acct_secret_id_123"}, true)
			if diag == nil || diag.Available || diag.Error != tc.want {
				t.Fatalf("got diag=%+v, want error=%q", diag, tc.want)
			}
			if strings.Contains(logBuf.String(), "acct_secret_id_123") {
				t.Fatalf("diagnostics warning log leaked account_id: %s", logBuf.String())
			}
		})
	}

	// Store not implementing supportDiagnosticsReader returns account_snapshot_query_error.
	t.Run("unsupported_store", func(t *testing.T) {
		var logBuf bytes.Buffer
		slog.SetDefault(slog.New(slog.NewTextHandler(&logBuf, nil)))
		srv := &Server{
			readOnlyStore: struct{ ReadStore }{},
			now:           func() time.Time { return now },
		}
		diag := srv.buildSupportDiagnostics(context.Background(), storage.SupportTicket{AccountID: "acct_secret_id_456"}, true)
		if diag == nil || diag.Available || diag.Error != "account_snapshot_query_error" {
			t.Fatalf("got diag=%+v, want error=account_snapshot_query_error", diag)
		}
		if strings.Contains(logBuf.String(), "acct_secret_id_456") {
			t.Fatalf("unsupported store warning log leaked account_id: %s", logBuf.String())
		}
	})
}
