package sqlite

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/storage"
)

func openSupportTestStore(t *testing.T) *Store {
	t.Helper()
	store, err := Open(context.Background(), filepath.Join(t.TempDir(), "support.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func TestSupportTicketLifecycleAndIsolation(t *testing.T) {
	ctx := context.Background()
	s := openSupportTestStore(t)
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)

	t1 := storage.SupportTicket{
		TicketID: "tkt_a1", AccountID: "acct_a", Channel: "console_ticket", Category: "api_error",
		Subject: "400 error", Status: "open", Priority: "normal", HandlerMode: "agent_copilot",
		LastUserActivity: now, CreatedAt: now, UpdatedAt: now,
	}
	m1 := storage.SupportTicketMessage{
		MessageID: "tmsg_1", TicketID: "tkt_a1", SenderRole: "user", SenderLabel: "You",
		Body: "Getting 400 on chat completions", CreatedAt: now,
	}
	if err := s.CreateSupportTicket(ctx, t1, m1, 5, storage.SupportVisitorLimits{}); err != nil {
		t.Fatalf("CreateSupportTicket: %v", err)
	}

	// Cross-account read returns ErrNotFound.
	if _, _, err := s.GetSupportTicketByAccount(ctx, "tkt_a1", "acct_b"); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("cross-account read err=%v, want ErrNotFound", err)
	}

	// Internal note is hidden from buyer reads, visible on admin reads, and leaves updated_at unchanged.
	note := storage.SupportTicketMessage{
		MessageID: "tmsg_note", SenderRole: "agent", SenderLabel: "Agent", Body: "internal triage digest", CreatedAt: now.Add(time.Second),
	}
	afterNote, _, err := s.AdminPatchSupportTicket(ctx, storage.SupportAdminPatchParams{
		TicketID: "tkt_a1", InternalNote: &note, Now: now.Add(time.Second),
	})
	if err != nil {
		t.Fatalf("AdminPatchSupportTicket note: %v", err)
	}
	if !afterNote.UpdatedAt.Equal(now) {
		t.Fatalf("note-only patch mutated updated_at: got %v, want %v", afterNote.UpdatedAt, now)
	}
	_, buyerMsgs, err := s.GetSupportTicketByAccount(ctx, "tkt_a1", "acct_a")
	if err != nil {
		t.Fatalf("GetSupportTicketByAccount: %v", err)
	}
	if len(buyerMsgs) != 1 {
		t.Fatalf("buyerMsgs len=%d, want 1 (internal note leaked)", len(buyerMsgs))
	}
	_, adminMsgs, err := s.AdminGetSupportTicket(ctx, "tkt_a1")
	if err != nil {
		t.Fatalf("AdminGetSupportTicket: %v", err)
	}
	if len(adminMsgs) != 2 {
		t.Fatalf("adminMsgs len=%d, want 2", len(adminMsgs))
	}

	// Operator reply sets human_only; subsequent agent reply fails with ErrSupportHumanTakeover.
	updatedRes, err := s.AdminReplySupportTicket(ctx, storage.SupportAdminReplyParams{
		TicketID:   "tkt_a1",
		NextStatus: "waiting_on_user",
		Message: storage.SupportTicketMessage{
			MessageID: "tmsg_op", SenderRole: "operator", SenderLabel: "Malibu Support", Body: "Checking now", CreatedAt: now.Add(2 * time.Second),
		},
		Now: now.Add(2 * time.Second),
	})
	if err != nil {
		t.Fatalf("operator reply: %v", err)
	}
	updated := updatedRes.Ticket
	if updated.HandlerMode != "human_only" {
		t.Fatalf("handler_mode=%q, want human_only", updated.HandlerMode)
	}
	if _, err := s.AdminReplySupportTicket(ctx, storage.SupportAdminReplyParams{
		TicketID: "tkt_a1",
		Message: storage.SupportTicketMessage{
			MessageID: "tmsg_agent", SenderRole: "agent", SenderLabel: "Agent", Body: "Should be blocked", CreatedAt: now.Add(3 * time.Second),
		},
		Now: now.Add(3 * time.Second),
	}); !errors.Is(err, storage.ErrSupportHumanTakeover) {
		t.Fatalf("agent reply after human takeover err=%v, want ErrSupportHumanTakeover", err)
	}

	// User reply reopens waiting_on_user -> open.
	reopened, _, err := s.AppendSupportUserMessage(ctx, storage.SupportUserMessageParams{
		TicketID: "tkt_a1", AccountID: "acct_a", MaxUserMessages: 10, Now: now.Add(4 * time.Second),
		Message: storage.SupportTicketMessage{MessageID: "tmsg_u2", SenderLabel: "You", Body: "Thanks, still seeing it"},
	})
	if err != nil {
		t.Fatalf("AppendSupportUserMessage: %v", err)
	}
	if reopened.Status != "open" {
		t.Fatalf("status after user reply=%q, want open", reopened.Status)
	}

	// Close ticket blocks further user replies.
	if _, changed, err := s.CloseSupportTicket(ctx, "tkt_a1", "acct_a", "", now.Add(5*time.Second)); err != nil || !changed {
		t.Fatalf("CloseSupportTicket: changed=%v err=%v", changed, err)
	}
	if _, changed, err := s.CloseSupportTicket(ctx, "tkt_a1", "acct_a", "", now.Add(5*time.Second)); err != nil || changed {
		t.Fatalf("second CloseSupportTicket: changed=%v err=%v, want false, nil", changed, err)
	}
	// Reopening via admin reply clears closed_at.
	reopenedRes, err := s.AdminReplySupportTicket(ctx, storage.SupportAdminReplyParams{
		TicketID:   "tkt_a1",
		NextStatus: "waiting_on_user",
		Message: storage.SupportTicketMessage{
			MessageID: "tmsg_reopen", SenderRole: "operator", SenderLabel: "Malibu Support", Body: "Reopening", CreatedAt: now.Add(6 * time.Second),
		},
		Now: now.Add(6 * time.Second),
	})
	if err != nil {
		t.Fatalf("reopen via AdminReplySupportTicket: %v", err)
	}
	reopenedAdmin := reopenedRes.Ticket
	if !reopenedAdmin.ClosedAt.IsZero() {
		t.Fatalf("expected closed_at cleared on reopen, got %v", reopenedAdmin.ClosedAt)
	}
	// Close again so closed reply check runs.
	if _, _, err := s.CloseSupportTicket(ctx, "tkt_a1", "acct_a", "", now.Add(7*time.Second)); err != nil {
		t.Fatalf("CloseSupportTicket 2: %v", err)
	}
	if _, _, err := s.AppendSupportUserMessage(ctx, storage.SupportUserMessageParams{
		TicketID: "tkt_a1", AccountID: "acct_a", Now: now.Add(8 * time.Second),
		Message: storage.SupportTicketMessage{MessageID: "tmsg_u3", SenderLabel: "You", Body: "After close"},
	}); !errors.Is(err, storage.ErrSupportTicketClosed) {
		t.Fatalf("reply on closed err=%v, want ErrSupportTicketClosed", err)
	}

	// Agent PATCH cannot de-escalate an escalated ticket (even if handler_mode is agent_auto)
	// or change status on a human_only ticket; operator PATCH succeeds.
	tEsc := storage.SupportTicket{
		TicketID: "tkt_esc", AccountID: "acct_a", Channel: "console_ticket", Category: "billing",
		Subject: "Escalated", Status: "escalated", Priority: "high", HandlerMode: "agent_auto",
		LastUserActivity: now, CreatedAt: now, UpdatedAt: now,
	}
	if err := s.CreateSupportTicket(ctx, tEsc, storage.SupportTicketMessage{
		MessageID: "tmsg_esc", TicketID: "tkt_esc", SenderRole: "user", SenderLabel: "You", Body: "Help", CreatedAt: now,
	}, 5, storage.SupportVisitorLimits{}); err != nil {
		t.Fatalf("create escalated ticket: %v", err)
	}
	if _, _, err := s.AdminPatchSupportTicket(ctx, storage.SupportAdminPatchParams{
		TicketID: "tkt_esc", Status: "open", RequireOperatorForReopen: true, Now: now.Add(9 * time.Second),
	}); !errors.Is(err, storage.ErrSupportHumanTakeover) {
		t.Fatalf("agent patch escalated->open err=%v, want ErrSupportHumanTakeover", err)
	}
	if _, _, err := s.AdminPatchSupportTicket(ctx, storage.SupportAdminPatchParams{
		TicketID: "tkt_esc", Status: "resolved", RequireOperatorForReopen: true, Now: now.Add(9 * time.Second),
	}); !errors.Is(err, storage.ErrSupportHumanTakeover) {
		t.Fatalf("agent patch escalated->resolved err=%v, want ErrSupportHumanTakeover", err)
	}
	if _, _, err := s.AdminPatchSupportTicket(ctx, storage.SupportAdminPatchParams{
		TicketID: "tkt_esc", HandlerMode: "human_only", Status: "waiting_on_user", RequireOperatorForReopen: false, Now: now.Add(9 * time.Second),
	}); err != nil {
		t.Fatalf("operator patch escalated: %v", err)
	}
	if _, _, err := s.AdminPatchSupportTicket(ctx, storage.SupportAdminPatchParams{
		TicketID: "tkt_esc", Status: "resolved", RequireOperatorForReopen: true, Now: now.Add(10 * time.Second),
	}); !errors.Is(err, storage.ErrSupportHumanTakeover) {
		t.Fatalf("agent patch human_only status change err=%v, want ErrSupportHumanTakeover", err)
	}
	if _, _, err := s.AdminPatchSupportTicket(ctx, storage.SupportAdminPatchParams{
		TicketID: "tkt_esc", Priority: "low", RequireOperatorForReopen: true, Now: now.Add(10 * time.Second),
	}); !errors.Is(err, storage.ErrSupportHumanTakeover) {
		t.Fatalf("agent patch human_only priority change err=%v, want ErrSupportHumanTakeover", err)
	}
	if _, _, err := s.AdminPatchSupportTicket(ctx, storage.SupportAdminPatchParams{
		TicketID: "tkt_esc", Category: "other", RequireOperatorForReopen: true, Now: now.Add(10 * time.Second),
	}); !errors.Is(err, storage.ErrSupportHumanTakeover) {
		t.Fatalf("agent patch human_only category change err=%v, want ErrSupportHumanTakeover", err)
	}

	// Agent reply cannot set handler_mode away from human_only, close, or override escalation lock.
	tOpen := storage.SupportTicket{
		TicketID: "tkt_open_guard", AccountID: "acct_a", Channel: "console_ticket", Category: "api_error",
		Subject: "Open guard", Status: "open", Priority: "normal", HandlerMode: "agent_copilot",
		LastUserActivity: now, CreatedAt: now, UpdatedAt: now,
	}
	if err := s.CreateSupportTicket(ctx, tOpen, storage.SupportTicketMessage{
		MessageID: "tmsg_open_guard", TicketID: "tkt_open_guard", SenderRole: "user", SenderLabel: "You", Body: "Help", CreatedAt: now,
	}, 5, storage.SupportVisitorLimits{}); err != nil {
		t.Fatalf("create open guard ticket: %v", err)
	}
	if _, err := s.AdminReplySupportTicket(ctx, storage.SupportAdminReplyParams{
		TicketID: "tkt_open_guard", SetHandlerMode: "agent_auto",
		Message: storage.SupportTicketMessage{MessageID: "tmsg_ag_mode", SenderRole: "agent", Body: "hi"},
		Now:     now.Add(11 * time.Second),
	}); !errors.Is(err, storage.ErrSupportHumanTakeover) {
		t.Fatalf("agent reply setting agent_auto err=%v, want ErrSupportHumanTakeover", err)
	}
	if _, err := s.AdminReplySupportTicket(ctx, storage.SupportAdminReplyParams{
		TicketID: "tkt_open_guard", NextStatus: "closed",
		Message: storage.SupportTicketMessage{MessageID: "tmsg_ag_close", SenderRole: "agent", Body: "bye"},
		Now:     now.Add(11 * time.Second),
	}); !errors.Is(err, storage.ErrSupportHumanTakeover) {
		t.Fatalf("agent reply closing ticket err=%v, want ErrSupportHumanTakeover", err)
	}
	if _, err := s.AdminReplySupportTicket(ctx, storage.SupportAdminReplyParams{
		TicketID: "tkt_open_guard", NextStatus: "escalated", SetHandlerMode: "agent_auto",
		Message: storage.SupportTicketMessage{MessageID: "tmsg_ag_esc", SenderRole: "agent", Body: "escalate"},
		Now:     now.Add(11 * time.Second),
	}); !errors.Is(err, storage.ErrSupportHumanTakeover) {
		t.Fatalf("agent reply escalating with agent_auto err=%v, want ErrSupportHumanTakeover", err)
	}
	// Agent reply cannot reopen a closed ticket even with explicit NextStatus.
	tClosedAgent := storage.SupportTicket{
		TicketID: "tkt_closed_agent", AccountID: "acct_a", Channel: "console_ticket", Category: "api_error",
		Subject: "Closed agent", Status: "open", Priority: "normal", HandlerMode: "agent_copilot",
		LastUserActivity: now, CreatedAt: now, UpdatedAt: now,
	}
	if err := s.CreateSupportTicket(ctx, tClosedAgent, storage.SupportTicketMessage{
		MessageID: "tmsg_closed_agent", TicketID: "tkt_closed_agent", SenderRole: "user", SenderLabel: "You", Body: "Help", CreatedAt: now,
	}, 5, storage.SupportVisitorLimits{}); err != nil {
		t.Fatalf("create closed agent ticket: %v", err)
	}
	if _, _, err := s.CloseSupportTicket(ctx, "tkt_closed_agent", "acct_a", "", now.Add(11*time.Second)); err != nil {
		t.Fatalf("close agent ticket: %v", err)
	}
	if _, err := s.AdminReplySupportTicket(ctx, storage.SupportAdminReplyParams{
		TicketID: "tkt_closed_agent", NextStatus: "open",
		Message: storage.SupportTicketMessage{MessageID: "tmsg_ag_reopen", SenderRole: "agent", Body: "reopening"},
		Now:     now.Add(12 * time.Second),
	}); !errors.Is(err, storage.ErrSupportTicketClosed) {
		t.Fatalf("agent reply reopening closed ticket err=%v, want ErrSupportTicketClosed", err)
	}
	if _, _, err := s.AdminPatchSupportTicket(ctx, storage.SupportAdminPatchParams{
		TicketID: "tkt_closed_agent", Priority: "low", RequireOperatorForReopen: true,
		Now: now.Add(12 * time.Second),
	}); !errors.Is(err, storage.ErrSupportTicketClosed) {
		t.Fatalf("agent patch priority on closed ticket err=%v, want ErrSupportTicketClosed", err)
	}
	// Operator reply on closed ticket without explicit NextStatus returns ErrSupportTicketClosed.
	if _, err := s.AdminReplySupportTicket(ctx, storage.SupportAdminReplyParams{
		TicketID: "tkt_a1",
		Message:  storage.SupportTicketMessage{MessageID: "tmsg_op_closed", SenderRole: "operator", Body: "late"},
		Now:      now.Add(12 * time.Second),
	}); !errors.Is(err, storage.ErrSupportTicketClosed) {
		t.Fatalf("operator reply on closed without NextStatus err=%v, want ErrSupportTicketClosed", err)
	}
	// Agent PATCH cannot close a ticket or switch handler_mode away from human_only even when open.
	if _, _, err := s.AdminPatchSupportTicket(ctx, storage.SupportAdminPatchParams{
		TicketID: "tkt_open_guard", Status: "closed", RequireOperatorForReopen: true, Now: now.Add(12 * time.Second),
	}); !errors.Is(err, storage.ErrSupportHumanTakeover) {
		t.Fatalf("agent patch closing open ticket err=%v, want ErrSupportHumanTakeover", err)
	}
	if _, _, err := s.AdminPatchSupportTicket(ctx, storage.SupportAdminPatchParams{
		TicketID: "tkt_open_guard", HandlerMode: "agent_auto", RequireOperatorForReopen: true, Now: now.Add(12 * time.Second),
	}); !errors.Is(err, storage.ErrSupportHumanTakeover) {
		t.Fatalf("agent patch setting agent_auto on open ticket err=%v, want ErrSupportHumanTakeover", err)
	}
	// Invalid enum rejected in Go before SQLite CHECK error.
	if _, _, err := s.AdminPatchSupportTicket(ctx, storage.SupportAdminPatchParams{
		TicketID: "tkt_open_guard", Status: "not_a_status", Now: now.Add(12 * time.Second),
	}); err == nil {
		t.Fatal("expected error for invalid status enum")
	}
}

func TestSupportOpenLimitAndVisitorClaim(t *testing.T) {
	ctx := context.Background()
	s := openSupportTestStore(t)
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)

	for i := 0; i < 5; i++ {
		id := fmt.Sprintf("tkt_lim_%d", i)
		err := s.CreateSupportTicket(ctx, storage.SupportTicket{
			TicketID: id, AccountID: "acct_lim", Channel: "console_ticket", Category: "general",
			Subject: "sub", Status: "open", Priority: "normal", HandlerMode: "agent_copilot",
			CreatedAt: now, UpdatedAt: now,
		}, storage.SupportTicketMessage{
			MessageID: fmt.Sprintf("tmsg_lim_%d", i), TicketID: id, SenderRole: "user", Body: "hi", CreatedAt: now,
		}, 5, storage.SupportVisitorLimits{})
		if err != nil {
			t.Fatalf("create %d: %v", i, err)
		}
	}
	err := s.CreateSupportTicket(ctx, storage.SupportTicket{
		TicketID: "tkt_lim_6", AccountID: "acct_lim", Channel: "console_ticket", Category: "general",
		Subject: "sub", Status: "open", Priority: "normal", HandlerMode: "agent_copilot",
		CreatedAt: now, UpdatedAt: now,
	}, storage.SupportTicketMessage{
		MessageID: "tmsg_lim_6", TicketID: "tkt_lim_6", SenderRole: "user", Body: "hi", CreatedAt: now,
	}, 5, storage.SupportVisitorLimits{})
	if !errors.Is(err, storage.ErrSupportOpenLimitReached) {
		t.Fatalf("6th open ticket err=%v, want ErrSupportOpenLimitReached", err)
	}

	// Visitor ticket isolation + claim into an account.
	vt := storage.SupportTicket{
		TicketID: "tkt_vis_1", VisitorTokenHash: "hash_123", VisitorEmail: "unverified@example.com", Channel: "web_chat", Category: "general",
		Subject: "Anon question", Status: "open", Priority: "normal", HandlerMode: "agent_copilot",
		CreatedAt: now, UpdatedAt: now,
	}
	if err := s.CreateSupportTicket(ctx, vt, storage.SupportTicketMessage{
		MessageID: "tmsg_vis_1", TicketID: "tkt_vis_1", SenderRole: "user", Body: "Hello", CreatedAt: now,
	}, 0, storage.SupportVisitorLimits{}); err != nil {
		t.Fatalf("create visitor ticket: %v", err)
	}
	if _, _, err := s.GetSupportTicketByVisitorHash(ctx, "tkt_vis_1", "wrong"); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("wrong visitor hash err=%v, want ErrNotFound", err)
	}
	// Claim with wrong hash fails.
	if _, _, err := s.ClaimVisitorSupportTicket(ctx, "tkt_vis_1", "wrong", "acct_new", 5, now); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("claim wrong hash err=%v, want ErrNotFound", err)
	}
	// Claim into account already at open cap fails.
	if _, _, err := s.ClaimVisitorSupportTicket(ctx, "tkt_vis_1", "hash_123", "acct_lim", 5, now); !errors.Is(err, storage.ErrSupportOpenLimitReached) {
		t.Fatalf("claim over limit err=%v, want ErrSupportOpenLimitReached", err)
	}
	claimed, changed, err := s.ClaimVisitorSupportTicket(ctx, "tkt_vis_1", "hash_123", "acct_new", 5, now)
	if err != nil || !changed {
		t.Fatalf("ClaimVisitorSupportTicket: changed=%v err=%v", changed, err)
	}
	if claimed.AccountID != "acct_new" || claimed.VisitorEmail != "" || claimed.VisitorTokenHash != "" {
		t.Fatalf("claimed account_id=%q visitor_email=%q hash=%q, want acct_new and empty email/hash", claimed.AccountID, claimed.VisitorEmail, claimed.VisitorTokenHash)
	}
	// Repeat claim fails because visitor_token_hash was permanently revoked on claim.
	if _, _, err := s.ClaimVisitorSupportTicket(ctx, "tkt_vis_1", "hash_123", "acct_new", 5, now); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("repeat claim err=%v, want ErrNotFound", err)
	}
	// Claiming a closed visitor ticket returns ErrSupportTicketClosed.
	vtClosed := storage.SupportTicket{
		TicketID: "tkt_vis_closed", VisitorTokenHash: "hash_closed", Channel: "web_chat", Category: "general",
		Subject: "Closed question", Status: "open", Priority: "normal", HandlerMode: "agent_copilot",
		CreatedAt: now, UpdatedAt: now,
	}
	if err := s.CreateSupportTicket(ctx, vtClosed, storage.SupportTicketMessage{
		MessageID: "tmsg_vis_closed", TicketID: "tkt_vis_closed", SenderRole: "user", Body: "Done", CreatedAt: now,
	}, 0, storage.SupportVisitorLimits{}); err != nil {
		t.Fatalf("create closed visitor ticket: %v", err)
	}
	if _, _, err := s.CloseSupportTicket(ctx, "tkt_vis_closed", "", "hash_closed", now.Add(time.Second)); err != nil {
		t.Fatalf("close visitor ticket: %v", err)
	}
	if _, _, err := s.ClaimVisitorSupportTicket(ctx, "tkt_vis_closed", "hash_closed", "acct_new", 5, now.Add(2*time.Second)); !errors.Is(err, storage.ErrSupportTicketClosed) {
		t.Fatalf("claim closed visitor ticket err=%v, want ErrSupportTicketClosed", err)
	}
	// Once claimed, anonymous visitor hash lookup returns ErrNotFound.
	if _, _, err := s.GetSupportTicketByVisitorHash(ctx, "tkt_vis_1", "hash_123"); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("post-claim visitor lookup err=%v, want ErrNotFound", err)
	}
	if _, _, err := s.GetSupportTicketByAccount(ctx, "tkt_vis_1", "acct_new"); err != nil {
		t.Fatalf("post-claim account lookup err=%v", err)
	}

	// Fixed-width timestamp ordering: exact second must sort BEFORE +500ms.
	tOrd := storage.SupportTicket{
		TicketID: "tkt_ord", AccountID: "acct_ord", Channel: "console_ticket", Category: "general",
		Subject: "order", Status: "open", Priority: "normal", HandlerMode: "agent_copilot",
		CreatedAt: now, UpdatedAt: now,
	}
	if err := s.CreateSupportTicket(ctx, tOrd, storage.SupportTicketMessage{
		MessageID: "tmsg_ord_1", TicketID: "tkt_ord", SenderRole: "user", Body: "first", CreatedAt: now,
	}, 5, storage.SupportVisitorLimits{}); err != nil {
		t.Fatalf("create ord: %v", err)
	}
	if _, _, err := s.AppendSupportUserMessage(ctx, storage.SupportUserMessageParams{
		TicketID: "tkt_ord", AccountID: "acct_ord", Now: now.Add(500 * time.Millisecond),
		Message: storage.SupportTicketMessage{MessageID: "tmsg_ord_2", SenderLabel: "You", Body: "second", CreatedAt: now.Add(500 * time.Millisecond)},
	}); err != nil {
		t.Fatalf("append ord: %v", err)
	}
	_, ordMsgs, err := s.GetSupportTicketByAccount(ctx, "tkt_ord", "acct_ord")
	if err != nil || len(ordMsgs) != 2 || ordMsgs[0].Body != "first" || ordMsgs[1].Body != "second" {
		t.Fatalf("timestamp order broken: err=%v msgs=%+v", err, ordMsgs)
	}
}
