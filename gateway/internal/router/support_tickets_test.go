package router

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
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
