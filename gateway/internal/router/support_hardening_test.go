package router

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/storage"
)

const hardeningAgentTok = "agent-token-0123456789abcdef0123456789"

func decodeSupportMap(t *testing.T, rr *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil {
		t.Fatalf("unmarshal %s: %v", rr.Body.String(), err)
	}
	return out
}

func createBuyerTicket(t *testing.T, h http.Handler, key, msg string) string {
	t.Helper()
	rr := doSupportJSON(t, h, http.MethodPost, "/v1/tickets", key, "", map[string]any{"message": msg})
	if rr.Code != http.StatusCreated {
		t.Fatalf("create ticket status=%d body=%s", rr.Code, rr.Body.String())
	}
	var created supportThreadResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	return created.Ticket.TicketID
}

func TestSupportCopilotAgentRepliesAreDraftsUntilOperatorApproves(t *testing.T) {
	var clockNanos atomic.Int64
	clockNanos.Store(fixedNow().UnixNano())
	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
		c.Support.AgentToken = hardeningAgentTok
	}, WithHTTPClient(modelsOKClient()), WithNow(func() time.Time { return time.Unix(0, clockNanos.Load()).UTC() }))
	key := seedSupportAccountAndKey(t, store, cfg, "acct_copilot")
	op := cfg.Coordinator.OperatorKey
	id := createBuyerTicket(t, h, key, "My key stopped working")
	createdTicket, _, _ := store.AdminGetSupportTicket(context.Background(), id)
	clockNanos.Add(int64(time.Hour)) // agent acts later; buyer-visible updated_at must not move

	// Agent reply on agent_copilot -> 202 draft; buyer sees nothing new.
	rr := doSupportJSON(t, h, http.MethodPost, "/admin/tickets/"+id+"/reply", hardeningAgentTok, "", map[string]any{
		"sender_role": "agent", "message": "DRAFT-ONE please rotate your key", "next_status": "waiting_on_user",
	})
	if rr.Code != http.StatusAccepted {
		t.Fatalf("agent copilot reply status=%d body=%s, want 202", rr.Code, rr.Body.String())
	}
	draft := decodeSupportMap(t, rr)["draft"].(map[string]any)
	draftID := draft["draft_id"].(string)
	if draft["proposed_next_status"] != "waiting_on_user" || draft["state"] != "pending" {
		t.Fatalf("draft=%v", draft)
	}
	buyer := doSupportJSON(t, h, http.MethodGet, "/v1/tickets/"+id, key, "", nil)
	if strings.Contains(buyer.Body.String(), "DRAFT-ONE") || !strings.Contains(buyer.Body.String(), `"status":"open"`) {
		t.Fatalf("draft leaked or status changed before approval: %s", buyer.Body.String())
	}
	if afterDraft, _, _ := store.AdminGetSupportTicket(context.Background(), id); !afterDraft.UpdatedAt.Equal(createdTicket.UpdatedAt) {
		t.Fatalf("draft moved buyer-visible updated_at: %v -> %v", createdTicket.UpdatedAt, afterDraft.UpdatedAt)
	}
	if list := doSupportJSON(t, h, http.MethodGet, "/v1/tickets", key, "", nil); strings.Contains(list.Body.String(), `"last_sender_role":"agent"`) {
		t.Fatalf("draft visible in buyer list: %s", list.Body.String())
	}

	// Admin thread shows the pending draft to both agent and operator.
	adm := doSupportJSON(t, h, http.MethodGet, "/admin/tickets/"+id, op, "", nil)
	if !strings.Contains(adm.Body.String(), draftID) {
		t.Fatalf("operator does not see draft: %s", adm.Body.String())
	}
	if pend := doSupportJSON(t, h, http.MethodGet, "/admin/tickets?pending_draft=true", op, "", nil); !strings.Contains(pend.Body.String(), id) {
		t.Fatalf("pending_draft filter missed ticket: %s", pend.Body.String())
	}

	// The agent token cannot approve or discard its own drafts.
	for _, decision := range []string{"approve", "discard"} {
		if resp := doSupportJSON(t, h, http.MethodPost, "/admin/tickets/"+id+"/drafts/"+draftID+"/"+decision, hardeningAgentTok, "", map[string]any{}); resp.Code != http.StatusForbidden {
			t.Fatalf("agent %s status=%d, want 403", decision, resp.Code)
		}
	}

	// Operator approves with an edit: the edited text becomes visible as an
	// agent message, the proposed status applies, copilot mode stays.
	appr := doSupportJSON(t, h, http.MethodPost, "/admin/tickets/"+id+"/drafts/"+draftID+"/approve", op, "", map[string]any{
		"message": "APPROVED-EDIT please rotate your key in Console",
	})
	if appr.Code != http.StatusOK {
		t.Fatalf("approve status=%d body=%s", appr.Code, appr.Body.String())
	}
	buyer = doSupportJSON(t, h, http.MethodGet, "/v1/tickets/"+id, key, "", nil)
	if !strings.Contains(buyer.Body.String(), "APPROVED-EDIT") || strings.Contains(buyer.Body.String(), "DRAFT-ONE") ||
		!strings.Contains(buyer.Body.String(), `"status":"waiting_on_user"`) {
		t.Fatalf("approved draft not published as edited: %s", buyer.Body.String())
	}
	tk, _, err := store.AdminGetSupportTicket(context.Background(), id)
	if err != nil || tk.HandlerMode != "agent_copilot" {
		t.Fatalf("handler_mode after approval=%q err=%v, want agent_copilot", tk.HandlerMode, err)
	}
	if again := doSupportJSON(t, h, http.MethodPost, "/admin/tickets/"+id+"/drafts/"+draftID+"/approve", op, "", map[string]any{}); again.Code != http.StatusConflict {
		t.Fatalf("second approve status=%d, want 409", again.Code)
	}

	// A discarded draft never reaches the buyer.
	rr = doSupportJSON(t, h, http.MethodPost, "/admin/tickets/"+id+"/reply", hardeningAgentTok, "", map[string]any{
		"sender_role": "agent", "message": "DRAFT-DISCARD wrong answer",
	})
	d2 := decodeSupportMap(t, rr)["draft"].(map[string]any)["draft_id"].(string)
	if resp := doSupportJSON(t, h, http.MethodPost, "/admin/tickets/"+id+"/drafts/"+d2+"/discard", op, "", nil); resp.Code != http.StatusOK {
		t.Fatalf("discard status=%d body=%s", resp.Code, resp.Body.String())
	}
	if resp := doSupportJSON(t, h, http.MethodPost, "/admin/tickets/"+id+"/drafts/"+d2+"/approve", op, "", map[string]any{}); resp.Code != http.StatusConflict {
		t.Fatalf("approve after discard status=%d, want 409", resp.Code)
	}
	if buyer := doSupportJSON(t, h, http.MethodGet, "/v1/tickets/"+id, key, "", nil); strings.Contains(buyer.Body.String(), "DRAFT-DISCARD") {
		t.Fatalf("discarded draft leaked: %s", buyer.Body.String())
	}
	// Unknown draft or a draft id from another ticket is 404.
	other := createBuyerTicket(t, h, key, "Second question")
	if resp := doSupportJSON(t, h, http.MethodPost, "/admin/tickets/"+other+"/drafts/"+d2+"/discard", op, "", nil); resp.Code != http.StatusNotFound {
		t.Fatalf("cross-ticket draft status=%d, want 404", resp.Code)
	}

	// An agent hand-off on a copilot ticket applies at once (human takes over)
	// while its text still waits for approval.
	rr = doSupportJSON(t, h, http.MethodPost, "/admin/tickets/"+other+"/reply", hardeningAgentTok, "", map[string]any{
		"sender_role": "agent", "message": "DRAFT-HANDOFF a human will follow up", "next_status": "escalated",
	})
	if rr.Code != http.StatusAccepted {
		t.Fatalf("agent escalation status=%d body=%s", rr.Code, rr.Body.String())
	}
	tk, _, _ = store.AdminGetSupportTicket(context.Background(), other)
	if tk.Status != "escalated" || tk.HandlerMode != "human_only" {
		t.Fatalf("escalation not applied: status=%q mode=%q", tk.Status, tk.HandlerMode)
	}
	if buyer := doSupportJSON(t, h, http.MethodGet, "/v1/tickets/"+other, key, "", nil); strings.Contains(buyer.Body.String(), "DRAFT-HANDOFF") {
		t.Fatalf("handoff draft leaked: %s", buyer.Body.String())
	}

	// agent_auto keeps the old behaviour: the agent reply is visible at once.
	auto := createBuyerTicket(t, h, key, "Third question")
	if resp := doSupportJSON(t, h, http.MethodPatch, "/admin/tickets/"+auto, op, "", map[string]any{"handler_mode": "agent_auto"}); resp.Code != http.StatusOK {
		t.Fatalf("operator set agent_auto status=%d body=%s", resp.Code, resp.Body.String())
	}
	if resp := doSupportJSON(t, h, http.MethodPost, "/admin/tickets/"+auto+"/reply", hardeningAgentTok, "", map[string]any{
		"sender_role": "agent", "message": "AUTO-VISIBLE answer",
	}); resp.Code != http.StatusCreated {
		t.Fatalf("agent_auto reply status=%d body=%s, want 201", resp.Code, resp.Body.String())
	}
	if buyer := doSupportJSON(t, h, http.MethodGet, "/v1/tickets/"+auto, key, "", nil); !strings.Contains(buyer.Body.String(), "AUTO-VISIBLE") {
		t.Fatalf("agent_auto reply not visible: %s", buyer.Body.String())
	}

	// On copilot the agent cannot change the customer-visible status by
	// PATCH either; it may only escalate to a human.
	patchT := createBuyerTicket(t, h, key, "Fifth question")
	for _, st := range []string{"resolved", "waiting_on_user", "open"} {
		if resp := doSupportJSON(t, h, http.MethodPatch, "/admin/tickets/"+patchT, hardeningAgentTok, "", map[string]any{"status": st}); resp.Code != http.StatusConflict {
			t.Fatalf("agent PATCH status=%s on copilot code=%d, want 409", st, resp.Code)
		}
	}
	before, _, _ := store.AdminGetSupportTicket(context.Background(), patchT)
	for _, body := range []map[string]any{{"priority": "high"}, {"category": "billing"}} {
		if resp := doSupportJSON(t, h, http.MethodPatch, "/admin/tickets/"+patchT, hardeningAgentTok, "", body); resp.Code != http.StatusConflict {
			t.Fatalf("agent PATCH %v on copilot code=%d, want 409", body, resp.Code)
		}
	}
	if resp := doSupportJSON(t, h, http.MethodPatch, "/admin/tickets/"+patchT, hardeningAgentTok, "", map[string]any{"internal_note": "triaged"}); resp.Code != http.StatusOK {
		t.Fatalf("agent PATCH note code=%d body=%s", resp.Code, resp.Body.String())
	}
	if after, _, _ := store.AdminGetSupportTicket(context.Background(), patchT); !after.UpdatedAt.Equal(before.UpdatedAt) || after.Category != before.Category || after.Priority != before.Priority {
		t.Fatalf("agent actions on copilot changed buyer-visible metadata: before=%+v after=%+v", before, after)
	}
	if resp := doSupportJSON(t, h, http.MethodPatch, "/admin/tickets/"+patchT, hardeningAgentTok, "", map[string]any{"status": "escalated"}); resp.Code != http.StatusOK {
		t.Fatalf("agent PATCH escalate code=%d body=%s", resp.Code, resp.Body.String())
	}

	// The agent cannot switch a copilot ticket to agent_auto to skip review,
	// and its next reply is still held as a draft.
	key2 := seedSupportAccountAndKey(t, store, cfg, "acct_copilot_two")
	modeT := createBuyerTicket(t, h, key2, "Sixth question")
	for _, mode := range []string{"agent_auto", "agent_copilot"} {
		if resp := doSupportJSON(t, h, http.MethodPatch, "/admin/tickets/"+modeT, hardeningAgentTok, "", map[string]any{"handler_mode": mode}); resp.Code != http.StatusForbidden {
			t.Fatalf("agent PATCH handler_mode=%s code=%d, want 403", mode, resp.Code)
		}
	}
	if resp := doSupportJSON(t, h, http.MethodPost, "/admin/tickets/"+modeT+"/reply", hardeningAgentTok, "", map[string]any{
		"sender_role": "agent", "message": "STILL-DRAFT", "set_handler_mode": "agent_auto",
	}); resp.Code != http.StatusForbidden {
		t.Fatalf("agent reply set_handler_mode=agent_auto code=%d, want 403", resp.Code)
	}
	if resp := doSupportJSON(t, h, http.MethodPost, "/admin/tickets/"+modeT+"/reply", hardeningAgentTok, "", map[string]any{
		"sender_role": "agent", "message": "STILL-DRAFT",
	}); resp.Code != http.StatusAccepted {
		t.Fatalf("agent reply after refused mode change code=%d, want 202", resp.Code)
	}
	if buyer := doSupportJSON(t, h, http.MethodGet, "/v1/tickets/"+modeT, key2, "", nil); buyer.Code != http.StatusOK || strings.Contains(buyer.Body.String(), "STILL-DRAFT") {
		t.Fatalf("draft visible after refused mode change: %s", buyer.Body.String())
	}

	// The operator posting as "agent" is a human and is never drafted.
	opAgent := createBuyerTicket(t, h, key, "Fourth question")
	if resp := doSupportJSON(t, h, http.MethodPost, "/admin/tickets/"+opAgent+"/reply", op, "", map[string]any{
		"sender_role": "agent", "message": "OPERATOR-AS-AGENT",
	}); resp.Code != http.StatusCreated {
		t.Fatalf("operator agent-role reply status=%d, want 201", resp.Code)
	}
}

func TestSupportAgentTokenReadScope(t *testing.T) {
	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
		c.Support.AgentToken = hardeningAgentTok
	}, WithHTTPClient(modelsOKClient()))
	key := seedSupportAccountAndKey(t, store, cfg, "acct_scope_long_identifier")
	op := cfg.Coordinator.OperatorKey
	id := createBuyerTicket(t, h, key, "Billing question")

	// Visitor ticket with an email.
	vrr := doSupportJSON(t, h, http.MethodPost, "/v1/support/chat", "", "", map[string]any{"message": "hello", "email": "visitor@example.com"})
	if vrr.Code != http.StatusCreated {
		t.Fatalf("visitor create status=%d body=%s", vrr.Code, vrr.Body.String())
	}

	if resp := doSupportJSON(t, h, http.MethodGet, "/admin/tickets?account_id=acct_scope_long_identifier", hardeningAgentTok, "", nil); resp.Code != http.StatusForbidden {
		t.Fatalf("agent account_id filter status=%d, want 403", resp.Code)
	}
	if resp := doSupportJSON(t, h, http.MethodGet, "/admin/tickets?account_id=acct_scope_long_identifier", op, "", nil); resp.Code != http.StatusOK || !strings.Contains(resp.Body.String(), id) {
		t.Fatalf("operator account_id filter status=%d body=%s", resp.Code, resp.Body.String())
	}
	list := doSupportJSON(t, h, http.MethodGet, "/admin/tickets", hardeningAgentTok, "", nil)
	if strings.Contains(list.Body.String(), "visitor@example.com") || strings.Contains(list.Body.String(), "acct_scope_long_identifier") {
		t.Fatalf("agent list leaked contact or full account id: %s", list.Body.String())
	}
	got := doSupportJSON(t, h, http.MethodGet, "/admin/tickets/"+id, hardeningAgentTok, "", nil)
	if strings.Contains(got.Body.String(), "acct_scope_long_identifier") || !strings.Contains(got.Body.String(), `"diagnostics"`) {
		t.Fatalf("agent GET on workable ticket: %s", got.Body.String())
	}

	// Once a human owns the ticket the agent loses the account snapshot;
	// the operator keeps it.
	if resp := doSupportJSON(t, h, http.MethodPatch, "/admin/tickets/"+id, op, "", map[string]any{"handler_mode": "human_only"}); resp.Code != http.StatusOK {
		t.Fatalf("operator takeover status=%d", resp.Code)
	}
	got = doSupportJSON(t, h, http.MethodGet, "/admin/tickets/"+id, hardeningAgentTok, "", nil)
	if got.Code != http.StatusOK || strings.Contains(got.Body.String(), `"diagnostics"`) || !strings.Contains(got.Body.String(), `"messages":[]`) {
		t.Fatalf("agent read thread or diagnostics on human_only ticket: %s", got.Body.String())
	}
	if list := doSupportJSON(t, h, http.MethodGet, "/admin/tickets", hardeningAgentTok, "", nil); strings.Contains(list.Body.String(), id) {
		t.Fatalf("agent list includes human_only ticket: %s", list.Body.String())
	}
	if list := doSupportJSON(t, h, http.MethodGet, "/admin/tickets?status=closed", hardeningAgentTok, "", nil); strings.Contains(list.Body.String(), id) {
		t.Fatalf("agent list widened by status filter: %s", list.Body.String())
	}
	got = doSupportJSON(t, h, http.MethodGet, "/admin/tickets/"+id, op, "", nil)
	if !strings.Contains(got.Body.String(), `"diagnostics"`) || !strings.Contains(got.Body.String(), "acct_scope_long_identifier") {
		t.Fatalf("operator lost diagnostics: %s", got.Body.String())
	}
}

func TestSupportVisitorOpenTicketCap(t *testing.T) {
	h, _, _, _ := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
		c.Support.MaxOpenVisitorTickets = 2
	}, WithHTTPClient(modelsOKClient()))
	var tokens, ids []string
	for i := 0; i < 2; i++ {
		rr := doSupportJSON(t, h, http.MethodPost, "/v1/support/chat", "", "", map[string]any{"message": "hi"})
		if rr.Code != http.StatusCreated {
			t.Fatalf("create %d status=%d body=%s", i, rr.Code, rr.Body.String())
		}
		var c supportThreadResponse
		_ = json.Unmarshal(rr.Body.Bytes(), &c)
		tokens, ids = append(tokens, c.VisitorToken), append(ids, c.Ticket.TicketID)
	}
	rr := doSupportJSON(t, h, http.MethodPost, "/v1/support/chat", "", "", map[string]any{"message": "hi"})
	if rr.Code != http.StatusTooManyRequests || !strings.Contains(rr.Body.String(), "support_chat_busy") {
		t.Fatalf("create over cap status=%d body=%s, want 429 support_chat_busy", rr.Code, rr.Body.String())
	}
	if resp := doSupportJSON(t, h, http.MethodPost, "/v1/support/chat/"+ids[0]+"/close", "", tokens[0], nil); resp.Code != http.StatusOK {
		t.Fatalf("close status=%d", resp.Code)
	}
	if rr := doSupportJSON(t, h, http.MethodPost, "/v1/support/chat", "", "", map[string]any{"message": "hi"}); rr.Code != http.StatusCreated {
		t.Fatalf("create after close status=%d body=%s", rr.Code, rr.Body.String())
	}
}

func TestSupportVisitorDailyMessageCeiling(t *testing.T) {
	h, _, _, _ := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
		c.Support.VisitorMessagesPerDay = 2
	}, WithHTTPClient(modelsOKClient()))
	rr := doSupportJSON(t, h, http.MethodPost, "/v1/support/chat", "", "", map[string]any{"message": "hi"})
	if rr.Code != http.StatusCreated {
		t.Fatalf("create status=%d", rr.Code)
	}
	var c supportThreadResponse
	_ = json.Unmarshal(rr.Body.Bytes(), &c)
	path := "/v1/support/chat/" + c.Ticket.TicketID + "/messages"
	if resp := doSupportJSON(t, h, http.MethodPost, path, "", c.VisitorToken, map[string]any{"message": "two"}); resp.Code != http.StatusCreated {
		t.Fatalf("second message status=%d body=%s", resp.Code, resp.Body.String())
	}
	resp := doSupportJSON(t, h, http.MethodPost, path, "", c.VisitorToken, map[string]any{"message": "three"})
	if resp.Code != http.StatusTooManyRequests || !strings.Contains(resp.Body.String(), "support_chat_busy") {
		t.Fatalf("third message status=%d body=%s, want 429 support_chat_busy", resp.Code, resp.Body.String())
	}
	if rr := doSupportJSON(t, h, http.MethodPost, "/v1/support/chat", "", "", map[string]any{"message": "new"}); rr.Code != http.StatusTooManyRequests {
		t.Fatalf("new chat over daily ceiling status=%d, want 429", rr.Code)
	}
}

func TestSupportAdminListPaginationAndFilters(t *testing.T) {
	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
		c.Support.AgentToken = hardeningAgentTok
	}, WithHTTPClient(modelsOKClient()))
	op := cfg.Coordinator.OperatorKey
	key := seedSupportAccountAndKey(t, store, cfg, "acct_pages")
	acctTicket := createBuyerTicket(t, h, key, "account ticket")
	want := map[string]bool{acctTicket: true}
	for i := 0; i < 4; i++ {
		rr := doSupportJSON(t, h, http.MethodPost, "/v1/support/chat", "", "", map[string]any{"message": "spam"})
		if rr.Code != http.StatusCreated {
			t.Fatalf("visitor create status=%d body=%s", rr.Code, rr.Body.String())
		}
		var c supportThreadResponse
		_ = json.Unmarshal(rr.Body.Bytes(), &c)
		want[c.Ticket.TicketID] = true
	}

	seen := map[string]bool{}
	cursor := ""
	for page := 0; page < 10; page++ {
		path := "/admin/tickets?limit=2"
		if cursor != "" {
			path += "&cursor=" + cursor
		}
		rr := doSupportJSON(t, h, http.MethodGet, path, op, "", nil)
		if rr.Code != http.StatusOK {
			t.Fatalf("page status=%d body=%s", rr.Code, rr.Body.String())
		}
		var body struct {
			Data       []storage.SupportTicketSummary `json:"data"`
			HasMore    bool                           `json:"has_more"`
			NextCursor string                         `json:"next_cursor"`
		}
		if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		if len(body.Data) > 2 {
			t.Fatalf("page size %d > limit", len(body.Data))
		}
		for _, it := range body.Data {
			if seen[it.TicketID] {
				t.Fatalf("duplicate %s across pages", it.TicketID)
			}
			seen[it.TicketID] = true
		}
		if !body.HasMore {
			break
		}
		cursor = body.NextCursor
	}
	if len(seen) != len(want) {
		t.Fatalf("paged %d tickets, want %d", len(seen), len(want))
	}

	// has_account=true isolates real account tickets from visitor spam.
	rr := doSupportJSON(t, h, http.MethodGet, "/admin/tickets?has_account=true", op, "", nil)
	var acct struct {
		Data []storage.SupportTicketSummary `json:"data"`
	}
	_ = json.Unmarshal(rr.Body.Bytes(), &acct)
	if len(acct.Data) != 1 || acct.Data[0].TicketID != acctTicket {
		t.Fatalf("has_account=true returned %+v", acct.Data)
	}
	rr = doSupportJSON(t, h, http.MethodGet, "/admin/tickets?has_account=false&awaiting_reply=true", op, "", nil)
	var vis struct {
		Data []storage.SupportTicketSummary `json:"data"`
	}
	_ = json.Unmarshal(rr.Body.Bytes(), &vis)
	if len(vis.Data) != 4 {
		t.Fatalf("visitor awaiting_reply returned %d, want 4", len(vis.Data))
	}
	for _, bad := range []string{"limit=0", "limit=201", "limit=x", "cursor=nope", "cursor=123.", "has_account=maybe", "pending_draft=1"} {
		if resp := doSupportJSON(t, h, http.MethodGet, "/admin/tickets?"+bad, op, "", nil); resp.Code != http.StatusBadRequest {
			t.Fatalf("%s status=%d, want 400", bad, resp.Code)
		}
	}
}

func TestSupportWebhookRetriesThenSucceeds(t *testing.T) {
	var calls atomic.Int32
	done := make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		if n <= 2 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
		done <- struct{}{}
	}))
	defer srv.Close()
	d := newSupportWebhookDispatcher(srv.URL, "secret-0123456789abcdef0123456789ab", time.Now)
	d.backoff = []time.Duration{time.Millisecond, time.Millisecond, time.Millisecond}
	d.enqueue(supportWebhookEvent{EventID: "tev_1", Event: "ticket.created", TicketID: "tkt_1"})
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("webhook never succeeded")
	}
	d.close(context.Background())
	if calls.Load() != 3 || d.sent.Load() != 1 || d.retried.Load() != 2 || d.failed.Load() != 0 {
		t.Fatalf("calls=%d sent=%d retried=%d failed=%d", calls.Load(), d.sent.Load(), d.retried.Load(), d.failed.Load())
	}
	if m := d.prometheus(); !strings.Contains(m, `gateway_support_webhook_events_total{outcome="sent"} 1`) || !strings.Contains(m, "gateway_support_webhook_retries_total 2") {
		t.Fatalf("metrics=%s", m)
	}
}

func waitSupportHookFailed(t *testing.T, d *supportWebhookDispatcher) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for d.failed.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
}

func TestSupportWebhookBoundedRetryAndPermanentFailure(t *testing.T) {
	var calls atomic.Int32
	status := atomic.Int32{}
	status.Store(http.StatusInternalServerError)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(int(status.Load()))
	}))
	defer srv.Close()

	d := newSupportWebhookDispatcher(srv.URL, "secret-0123456789abcdef0123456789ab", time.Now)
	d.backoff = []time.Duration{time.Millisecond, time.Millisecond}
	d.enqueue(supportWebhookEvent{EventID: "tev_a", Event: "ticket.created", TicketID: "tkt_a"})
	waitSupportHookFailed(t, d)
	d.close(context.Background())
	if calls.Load() != 3 || d.failed.Load() != 1 || d.sent.Load() != 0 {
		t.Fatalf("5xx: calls=%d failed=%d sent=%d, want 3 attempts then failed", calls.Load(), d.failed.Load(), d.sent.Load())
	}

	// A 4xx other than 408/429 is final after one attempt.
	calls.Store(0)
	status.Store(http.StatusBadRequest)
	d2 := newSupportWebhookDispatcher(srv.URL, "secret-0123456789abcdef0123456789ab", time.Now)
	d2.backoff = []time.Duration{time.Millisecond, time.Millisecond}
	d2.enqueue(supportWebhookEvent{EventID: "tev_b", Event: "ticket.created", TicketID: "tkt_b"})
	waitSupportHookFailed(t, d2)
	d2.close(context.Background())
	if calls.Load() != 1 || d2.failed.Load() != 1 {
		t.Fatalf("4xx: calls=%d failed=%d, want 1 and 1", calls.Load(), d2.failed.Load())
	}
}

func TestSupportWebhookShutdownCutsRetryWait(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer srv.Close()
	d := newSupportWebhookDispatcher(srv.URL, "secret-0123456789abcdef0123456789ab", time.Now)
	d.backoff = []time.Duration{time.Hour}
	d.enqueue(supportWebhookEvent{EventID: "tev_s", Event: "ticket.created", TicketID: "tkt_s"})
	deadline := time.Now().Add(5 * time.Second)
	for calls.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(20 * time.Millisecond) // worker is now in the hour-long wait
	start := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	d.close(ctx)
	if time.Since(start) > 3*time.Second {
		t.Fatalf("close waited %v for an hour-long backoff", time.Since(start))
	}
	if d.failed.Load() != 1 || calls.Load() != 1 {
		t.Fatalf("failed=%d calls=%d, want 1 and 1 (lost at shutdown)", d.failed.Load(), calls.Load())
	}
}

func TestSupportWebhookQueueFullCountsDrop(t *testing.T) {
	block := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-block
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	defer close(block)
	d := newSupportWebhookDispatcher(srv.URL, "secret-0123456789abcdef0123456789ab", time.Now)
	// One ticket id -> one shard; overfill it.
	for i := 0; i < supportWebhookQueueSize; i++ {
		d.enqueue(supportWebhookEvent{EventID: "tev", Event: "ticket.user_replied", TicketID: "tkt_same"})
	}
	if d.dropped.Load() == 0 {
		t.Fatal("expected dropped events when the shard queue is full")
	}
	if m := d.prometheus(); !strings.Contains(m, `outcome="dropped"`) {
		t.Fatalf("metrics missing dropped: %s", m)
	}
}

func TestSupportWebhookDrainTimeoutLogsQueuedEventsAsLost(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	defer close(release)
	d := newSupportWebhookDispatcher(srv.URL, "secret-0123456789abcdef0123456789ab", time.Now)
	for i := 0; i < 5; i++ {
		d.enqueue(supportWebhookEvent{EventID: "tev", Event: "ticket.created", TicketID: "tkt_q"})
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	d.close(ctx)
	if time.Since(start) > 3*time.Second {
		t.Fatalf("close took %v", time.Since(start))
	}
	if d.failed.Load() != 5 || d.sent.Load() != 0 {
		t.Fatalf("failed=%d sent=%d, want all 5 queued/in-flight events counted lost", d.failed.Load(), d.sent.Load())
	}
	d.enqueue(supportWebhookEvent{EventID: "tev_late", Event: "ticket.created", TicketID: "tkt_late"})
	if d.dropped.Load() != 1 {
		t.Fatalf("enqueue after close dropped=%d, want 1", d.dropped.Load())
	}
}

func TestSupportDraftPendingWebhookAndMetrics(t *testing.T) {
	events := make(chan string, 8)
	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var ev supportWebhookEvent
		_ = json.NewDecoder(r.Body).Decode(&ev)
		events <- ev.Event
		w.WriteHeader(http.StatusOK)
	}))
	defer hook.Close()
	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
		c.Support.AgentToken = hardeningAgentTok
		c.Support.WebhookURL = hook.URL
		c.Support.WebhookSecret = "hook-secret-0123456789abcdef0123456789"
	}, WithHTTPClient(modelsOKClient()))
	key := seedSupportAccountAndKey(t, store, cfg, "acct_hookdraft")
	id := createBuyerTicket(t, h, key, "help")
	rr := doSupportJSON(t, h, http.MethodPost, "/admin/tickets/"+id+"/reply", hardeningAgentTok, "", map[string]any{"sender_role": "agent", "message": "draft"})
	if rr.Code != http.StatusAccepted {
		t.Fatalf("draft status=%d", rr.Code)
	}
	seen := map[string]bool{}
	deadline := time.After(5 * time.Second)
	for !seen["ticket.draft_pending"] {
		select {
		case e := <-events:
			seen[e] = true
		case <-deadline:
			t.Fatalf("no ticket.draft_pending webhook; saw %v", seen)
		}
	}
	draftID := decodeSupportMap(t, rr)["draft"].(map[string]any)["draft_id"].(string)
	if resp := doSupportJSON(t, h, http.MethodPost, "/admin/tickets/"+id+"/drafts/"+draftID+"/discard", cfg.Coordinator.OperatorKey, "", nil); resp.Code != http.StatusOK {
		t.Fatalf("discard status=%d", resp.Code)
	}
	m := doSupportJSON(t, h, http.MethodGet, "/admin/metrics", cfg.Coordinator.OperatorKey, "", nil).Body.String()
	for _, want := range []string{`gateway_support_drafts_total{state="created"} 1`, `gateway_support_drafts_total{state="discarded"} 1`, "gateway_support_webhook_events_total"} {
		if !strings.Contains(m, want) {
			t.Fatalf("metrics missing %q", want)
		}
	}
}

func TestSupportVisitorCapRejectsBeforeChargingDailyBudget(t *testing.T) {
	h, _, _, _ := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
		c.Support.MaxOpenVisitorTickets = 1
		c.Support.VisitorMessagesPerDay = 2
	}, WithHTTPClient(modelsOKClient()))
	rr := doSupportJSON(t, h, http.MethodPost, "/v1/support/chat", "", "", map[string]any{"message": "hi"})
	if rr.Code != http.StatusCreated {
		t.Fatalf("create status=%d", rr.Code)
	}
	var c supportThreadResponse
	_ = json.Unmarshal(rr.Body.Bytes(), &c)
	for i := 0; i < 3; i++ {
		if resp := doSupportJSON(t, h, http.MethodPost, "/v1/support/chat", "", "", map[string]any{"message": "again"}); resp.Code != http.StatusTooManyRequests {
			t.Fatalf("create over cap status=%d", resp.Code)
		}
	}
	// The refused creates did not use the shared daily budget.
	if resp := doSupportJSON(t, h, http.MethodPost, "/v1/support/chat/"+c.Ticket.TicketID+"/messages", "", c.VisitorToken, map[string]any{"message": "two"}); resp.Code != http.StatusCreated {
		t.Fatalf("reply after refused creates status=%d body=%s", resp.Code, resp.Body.String())
	}
}

const hardeningApproverTok = "support-approver-token-0123456789abcdef0123456789"

// TestSupportRoleAuthMatrix exercises all four callers (operator, approver,
// agent, none) against every /admin/tickets* action plus a non-ticket admin route.
func TestSupportRoleAuthMatrix(t *testing.T) {
	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
		c.Support.AgentToken = hardeningAgentTok
		c.Support.ApproverToken = hardeningApproverTok
	}, WithHTTPClient(modelsOKClient()))

	type caller struct {
		name  string
		token string
	}
	callers := []caller{
		{"operator", cfg.Coordinator.OperatorKey},
		{"approver", hardeningApproverTok},
		{"agent", hardeningAgentTok},
		{"none", ""},
	}
	acctSeq := 0
	newTicket := func(t *testing.T, subject string) string {
		t.Helper()
		acctSeq++
		k := seedSupportAccountAndKey(t, store, cfg, fmt.Sprintf("acct_matrix_%d", acctSeq))
		return createBuyerTicket(t, h, k, subject)
	}

	// 1. Non-ticket admin route (/admin/metrics): only operator gets 200; all others get 401.
	t.Run("non_ticket_admin_metrics", func(t *testing.T) {
		for _, c := range callers {
			rr := doSupportJSON(t, h, http.MethodGet, "/admin/metrics", c.token, "", nil)
			want := http.StatusUnauthorized
			if c.name == "operator" {
				want = http.StatusOK
			}
			if rr.Code != want {
				t.Fatalf("%s /admin/metrics = %d, want %d", c.name, rr.Code, want)
			}
		}
	})

	// 2. List tickets & account_id filter + redaction/scope.
	t.Run("list_and_read_scope_redaction", func(t *testing.T) {
		key := seedSupportAccountAndKey(t, store, cfg, "acct_matrix")
		openID := createBuyerTicket(t, h, key, "open copilot ticket")
		humanID := createBuyerTicket(t, h, key, "human owned ticket")
		if rr := doSupportJSON(t, h, http.MethodPatch, "/admin/tickets/"+humanID, cfg.Coordinator.OperatorKey, "", map[string]any{"handler_mode": "human_only"}); rr.Code != http.StatusOK {
			t.Fatalf("setup human_only status=%d", rr.Code)
		}

		for _, c := range callers {
			rr := doSupportJSON(t, h, http.MethodGet, "/admin/tickets", c.token, "", nil)
			if c.name == "none" {
				if rr.Code != http.StatusUnauthorized {
					t.Fatalf("none list = %d, want 401", rr.Code)
				}
				continue
			}
			if rr.Code != http.StatusOK {
				t.Fatalf("%s list = %d, want 200", c.name, rr.Code)
			}
			body := rr.Body.String()
			if c.name == "operator" {
				if !strings.Contains(body, humanID) || !strings.Contains(body, "acct_matrix") {
					t.Fatalf("operator list missing human ticket or account_id: %s", body)
				}
			} else {
				if strings.Contains(body, humanID) {
					t.Fatalf("%s list leaked human_only ticket: %s", c.name, body)
				}
				if strings.Contains(body, "acct_matrix") {
					t.Fatalf("%s list leaked account_id: %s", c.name, body)
				}
			}

			// Filter by account_id: operator 200, approver/agent 403.
			rf := doSupportJSON(t, h, http.MethodGet, "/admin/tickets?account_id=acct_matrix", c.token, "", nil)
			wantFilter := http.StatusForbidden
			if c.name == "operator" {
				wantFilter = http.StatusOK
			}
			if rf.Code != wantFilter {
				t.Fatalf("%s list?account_id = %d, want %d", c.name, rf.Code, wantFilter)
			}

			// Read open ticket: approver/agent get redacted account_id and redacted key prefix.
			ro := doSupportJSON(t, h, http.MethodGet, "/admin/tickets/"+openID, c.token, "", nil)
			if ro.Code != http.StatusOK {
				t.Fatalf("%s get open = %d, want 200", c.name, ro.Code)
			}
			var gotOpen supportAdminThread
			_ = json.Unmarshal(ro.Body.Bytes(), &gotOpen)
			if c.name == "operator" {
				if gotOpen.Ticket.AccountID != "acct_matrix" {
					t.Fatalf("operator get open account_id=%q", gotOpen.Ticket.AccountID)
				}
				if gotOpen.Diagnostics == nil || len(gotOpen.Diagnostics.APIKeys) == 0 || gotOpen.Diagnostics.APIKeys[0].Prefix == "" {
					t.Fatalf("operator diagnostics missing key prefix: %+v", gotOpen.Diagnostics)
				}
			} else {
				if gotOpen.Ticket.AccountID != "" {
					t.Fatalf("%s get open leaked account_id=%q", c.name, gotOpen.Ticket.AccountID)
				}
				if gotOpen.Diagnostics == nil || len(gotOpen.Diagnostics.APIKeys) == 0 || gotOpen.Diagnostics.APIKeys[0].Prefix != "" {
					t.Fatalf("%s diagnostics leaked key prefix: %+v", c.name, gotOpen.Diagnostics)
				}
			}

			// Read human_only ticket: operator sees thread; approver/agent get state-only.
			rh := doSupportJSON(t, h, http.MethodGet, "/admin/tickets/"+humanID, c.token, "", nil)
			if rh.Code != http.StatusOK {
				t.Fatalf("%s get human_only = %d, want 200", c.name, rh.Code)
			}
			var gotHuman supportAdminThread
			_ = json.Unmarshal(rh.Body.Bytes(), &gotHuman)
			if c.name == "operator" {
				if len(gotHuman.Messages) == 0 || gotHuman.Diagnostics == nil {
					t.Fatalf("operator get human_only missing thread/diagnostics")
				}
			} else {
				if len(gotHuman.Messages) != 0 || gotHuman.Diagnostics != nil || gotHuman.Ticket.AccountID != "" {
					t.Fatalf("%s get human_only leaked thread/diagnostics: %+v", c.name, gotHuman)
				}
			}
		}
	})

	// 3. Reply on agent_copilot ticket: operator & approver send directly (201), agent creates draft (202), none 401.
	t.Run("reply_copilot", func(t *testing.T) {
		for _, tc := range []struct {
			caller     caller
			senderRole string
			wantCode   int
			wantObj    string
		}{
			{callers[0], "operator", http.StatusCreated, "admin.support.message"},
			{callers[1], "approver", http.StatusCreated, "admin.support.message"},
			{callers[1], "agent", http.StatusCreated, "admin.support.message"},
			{callers[1], "operator", http.StatusForbidden, ""},
			{callers[2], "agent", http.StatusAccepted, "admin.support.draft"},
			{callers[2], "approver", http.StatusForbidden, ""},
			{callers[2], "operator", http.StatusForbidden, ""},
			{callers[3], "agent", http.StatusUnauthorized, ""},
		} {
			id := newTicket(t, "reply-"+tc.caller.name+"-"+tc.senderRole)
			rr := doSupportJSON(t, h, http.MethodPost, "/admin/tickets/"+id+"/reply", tc.caller.token, "", map[string]any{
				"sender_role": tc.senderRole, "message": "hello from " + tc.caller.name,
			})
			if rr.Code != tc.wantCode {
				t.Fatalf("%s reply(sender_role=%s) = %d, want %d; body=%s", tc.caller.name, tc.senderRole, rr.Code, tc.wantCode, rr.Body.String())
			}
			if tc.wantObj != "" {
				m := decodeSupportMap(t, rr)
				if m["object"] != tc.wantObj {
					t.Fatalf("%s reply object=%v, want %s", tc.caller.name, m["object"], tc.wantObj)
				}
				if tc.wantObj == "admin.support.message" {
					msg := m["message"].(map[string]any)
					if msg["sender_role"] != tc.senderRole {
						t.Fatalf("%s reply recorded sender_role=%v, want %s", tc.caller.name, msg["sender_role"], tc.senderRole)
					}
				}
				if tc.caller.name != "operator" {
					tkt := m["ticket"].(map[string]any)
					if tkt["account_id"] != nil && tkt["account_id"] != "" {
						t.Fatalf("%s reply leaked account_id=%v", tc.caller.name, tkt["account_id"])
					}
				}
			}
		}
	})

	// 4. Draft approve & discard: operator & approver 200, agent 403, none 401.
	for _, decision := range []string{"approve", "discard"} {
		t.Run("draft_"+decision, func(t *testing.T) {
			for _, c := range callers {
				id := newTicket(t, "draft-"+decision+"-"+c.name)
				dr := doSupportJSON(t, h, http.MethodPost, "/admin/tickets/"+id+"/reply", hardeningAgentTok, "", map[string]any{
					"sender_role": "agent", "message": "draft body",
				})
				if dr.Code != http.StatusAccepted {
					t.Fatalf("seed draft = %d", dr.Code)
				}
				draftID := decodeSupportMap(t, dr)["draft"].(map[string]any)["draft_id"].(string)
				rr := doSupportJSON(t, h, http.MethodPost, "/admin/tickets/"+id+"/drafts/"+draftID+"/"+decision, c.token, "", nil)
				want := http.StatusOK
				switch c.name {
				case "agent":
					want = http.StatusForbidden
				case "none":
					want = http.StatusUnauthorized
				}
				if rr.Code != want {
					t.Fatalf("%s draft %s = %d, want %d; body=%s", c.name, decision, rr.Code, want, rr.Body.String())
				}
				if rr.Code == http.StatusOK && c.name == "approver" {
					tkt := decodeSupportMap(t, rr)["ticket"].(map[string]any)
					if tkt["account_id"] != nil && tkt["account_id"] != "" {
						t.Fatalf("approver draft %s leaked account_id=%v", decision, tkt["account_id"])
					}
				}
			}
		})
	}

	// 5. PATCH close ticket: operator & approver 200, agent 403, none 401.
	t.Run("patch_close", func(t *testing.T) {
		for _, c := range callers {
			id := newTicket(t, "close-"+c.name)
			rr := doSupportJSON(t, h, http.MethodPatch, "/admin/tickets/"+id, c.token, "", map[string]any{"status": "closed"})
			want := http.StatusOK
			switch c.name {
			case "agent":
				want = http.StatusForbidden
			case "none":
				want = http.StatusUnauthorized
			}
			if rr.Code != want {
				t.Fatalf("%s close = %d, want %d; body=%s", c.name, rr.Code, want, rr.Body.String())
			}
		}
	})

	// 6. PATCH clear human takeover: operator & approver 200, agent 403, none 401.
	t.Run("patch_clear_human_takeover", func(t *testing.T) {
		for _, c := range callers {
			id := newTicket(t, "handback-"+c.name)
			if rr := doSupportJSON(t, h, http.MethodPatch, "/admin/tickets/"+id, cfg.Coordinator.OperatorKey, "", map[string]any{"handler_mode": "human_only"}); rr.Code != http.StatusOK {
				t.Fatalf("setup human_only = %d", rr.Code)
			}
			rr := doSupportJSON(t, h, http.MethodPatch, "/admin/tickets/"+id, c.token, "", map[string]any{"handler_mode": "agent_copilot"})
			want := http.StatusOK
			switch c.name {
			case "agent":
				want = http.StatusForbidden
			case "none":
				want = http.StatusUnauthorized
			}
			if rr.Code != want {
				t.Fatalf("%s clear takeover = %d, want %d; body=%s", c.name, rr.Code, want, rr.Body.String())
			}
		}
	})

	// 7. PATCH internal note records the acting role (operator / approver / agent).
	t.Run("patch_internal_note_records_role", func(t *testing.T) {
		id := newTicket(t, "notes-roles")
		for _, c := range callers {
			rr := doSupportJSON(t, h, http.MethodPatch, "/admin/tickets/"+id, c.token, "", map[string]any{"internal_note": "note by " + c.name})
			if c.name == "none" {
				if rr.Code != http.StatusUnauthorized {
					t.Fatalf("none note = %d, want 401", rr.Code)
				}
				continue
			}
			if rr.Code != http.StatusOK {
				t.Fatalf("%s note = %d, want 200; body=%s", c.name, rr.Code, rr.Body.String())
			}
			note := decodeSupportMap(t, rr)["internal_note"].(map[string]any)
			if note["sender_role"] != c.name {
				t.Fatalf("%s note recorded sender_role=%v, want %s", c.name, note["sender_role"], c.name)
			}
		}
	})

	// 8. Reopen closed ticket (via PATCH and via reply): operator-only!
	t.Run("reopen_operator_only", func(t *testing.T) {
		for _, c := range callers {
			id := newTicket(t, "reopen-patch-"+c.name)
			if rr := doSupportJSON(t, h, http.MethodPatch, "/admin/tickets/"+id, cfg.Coordinator.OperatorKey, "", map[string]any{"status": "closed"}); rr.Code != http.StatusOK {
				t.Fatalf("setup close = %d", rr.Code)
			}
			rr := doSupportJSON(t, h, http.MethodPatch, "/admin/tickets/"+id, c.token, "", map[string]any{"status": "open"})
			want := http.StatusConflict
			switch c.name {
			case "operator":
				want = http.StatusOK
			case "none":
				want = http.StatusUnauthorized
			}
			if rr.Code != want {
				t.Fatalf("%s reopen patch = %d, want %d; body=%s", c.name, rr.Code, want, rr.Body.String())
			}

			// Also verify reopen via reply on a closed ticket.
			id2 := newTicket(t, "reopen-reply-"+c.name)
			if rr := doSupportJSON(t, h, http.MethodPatch, "/admin/tickets/"+id2, cfg.Coordinator.OperatorKey, "", map[string]any{"status": "closed"}); rr.Code != http.StatusOK {
				t.Fatalf("setup close2 = %d", rr.Code)
			}
			replyRole := c.name
			if replyRole == "none" {
				replyRole = "agent"
			}
			rr2 := doSupportJSON(t, h, http.MethodPost, "/admin/tickets/"+id2+"/reply", c.token, "", map[string]any{
				"sender_role": replyRole, "message": "try reopen", "next_status": "open",
			})
			wantReply := http.StatusConflict
			switch c.name {
			case "operator":
				wantReply = http.StatusCreated
			case "none":
				wantReply = http.StatusUnauthorized
			}
			if rr2.Code != wantReply {
				t.Fatalf("%s reopen reply = %d, want %d; body=%s", c.name, rr2.Code, wantReply, rr2.Body.String())
			}
		}
	})
}
