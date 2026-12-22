package sqlite

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/storage"
)

func seedSupportTicket(t *testing.T, s *Store, id, account, visitorHash, mode string, at time.Time, limits storage.SupportVisitorLimits) error {
	t.Helper()
	return s.CreateSupportTicket(context.Background(), storage.SupportTicket{
		TicketID: id, AccountID: account, VisitorTokenHash: visitorHash, Channel: map[bool]string{true: "console_ticket", false: "web_chat"}[account != ""],
		Category: "general", Subject: "s", Status: "open", Priority: "normal", HandlerMode: mode,
		LastUserActivity: at, CreatedAt: at, UpdatedAt: at,
	}, storage.SupportTicketMessage{MessageID: "m_" + id, SenderLabel: "You", Body: "help", CreatedAt: at}, 0, limits)
}

func TestSupportAgentDraftStoredSeparatelyAndDecided(t *testing.T) {
	ctx := context.Background()
	s := openSupportTestStore(t)
	now := time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)
	if err := seedSupportTicket(t, s, "tkt_d", "acct_d", "", "agent_copilot", now, storage.SupportVisitorLimits{}); err != nil {
		t.Fatal(err)
	}
	res, err := s.AdminReplySupportTicket(ctx, storage.SupportAdminReplyParams{
		TicketID: "tkt_d", NextStatus: "resolved", AgentToken: true, DraftID: "tdft_1", Now: now.Add(time.Second),
		Message: storage.SupportTicketMessage{MessageID: "tmsg_x", SenderRole: "agent", SenderLabel: "Agent", Body: "secret draft"},
	})
	if err != nil || res.Draft == nil || res.Message != nil {
		t.Fatalf("copilot agent reply res=%+v err=%v, want draft only", res, err)
	}
	if res.Ticket.Status != "open" || !res.Ticket.UpdatedAt.Equal(now) {
		t.Fatalf("draft changed buyer-visible ticket: %+v", res.Ticket)
	}
	_, msgs, err := s.GetSupportTicketByAccount(ctx, "tkt_d", "acct_d")
	if err != nil || len(msgs) != 1 {
		t.Fatalf("buyer msgs=%d err=%v, want only the user's message", len(msgs), err)
	}
	_, adminMsgs, _ := s.AdminGetSupportTicket(ctx, "tkt_d")
	if len(adminMsgs) != 1 {
		t.Fatalf("draft stored as a message row: %d", len(adminMsgs))
	}
	// AgentToken may only reply as agent.
	if _, err := s.AdminReplySupportTicket(ctx, storage.SupportAdminReplyParams{
		TicketID: "tkt_d", AgentToken: true, DraftID: "tdft_bad", Now: now,
		Message: storage.SupportTicketMessage{MessageID: "tmsg_bad", SenderRole: "operator", Body: "x"},
	}); err == nil {
		t.Fatal("agent token replying as operator accepted")
	}

	ticket, d, msg, err := s.AdminDecideSupportDraft(ctx, storage.SupportDraftDecisionParams{
		TicketID: "tkt_d", DraftID: "tdft_1", Approve: true, MessageID: "tmsg_pub", Now: now.Add(2 * time.Second),
	})
	if err != nil || msg == nil || msg.Body != "secret draft" || msg.SenderRole != "agent" || d.State != "approved" || d.MessageID != "tmsg_pub" {
		t.Fatalf("approve: ticket=%+v draft=%+v msg=%+v err=%v", ticket, d, msg, err)
	}
	if ticket.Status != "resolved" || ticket.HandlerMode != "agent_copilot" {
		t.Fatalf("approve applied status=%q mode=%q", ticket.Status, ticket.HandlerMode)
	}
	if _, _, _, err := s.AdminDecideSupportDraft(ctx, storage.SupportDraftDecisionParams{
		TicketID: "tkt_d", DraftID: "tdft_1", Approve: false, Now: now,
	}); !errors.Is(err, storage.ErrSupportDraftNotPending) {
		t.Fatalf("discard after approve err=%v", err)
	}

	// Pending-draft cap per ticket.
	for i := 0; i < supportMaxPendingDrafts; i++ {
		if _, err := s.AdminReplySupportTicket(ctx, storage.SupportAdminReplyParams{
			TicketID: "tkt_d", AgentToken: true, DraftID: "tdft_cap_" + string(rune('a'+i)), Now: now,
			Message: storage.SupportTicketMessage{MessageID: "m", SenderRole: "agent", Body: "x"},
		}); err != nil {
			t.Fatalf("draft %d: %v", i, err)
		}
	}
	if _, err := s.AdminReplySupportTicket(ctx, storage.SupportAdminReplyParams{
		TicketID: "tkt_d", AgentToken: true, DraftID: "tdft_over", Now: now,
		Message: storage.SupportTicketMessage{MessageID: "m", SenderRole: "agent", Body: "x"},
	}); !errors.Is(err, storage.ErrSupportDraftLimitReached) {
		t.Fatalf("over draft cap err=%v", err)
	}
	drafts, err := s.AdminListSupportDrafts(ctx, "tkt_d")
	if err != nil || len(drafts) != supportMaxPendingDrafts+1 || drafts[0].State != "pending" {
		t.Fatalf("drafts=%d err=%v", len(drafts), err)
	}

	// Approving on a closed ticket is refused.
	if _, _, err := s.CloseSupportTicket(ctx, "tkt_d", "acct_d", "", now); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := s.AdminDecideSupportDraft(ctx, storage.SupportDraftDecisionParams{
		TicketID: "tkt_d", DraftID: "tdft_cap_a", Approve: true, MessageID: "tmsg_c", Now: now,
	}); !errors.Is(err, storage.ErrSupportTicketClosed) {
		t.Fatalf("approve on closed err=%v", err)
	}

	// agent_auto: the agent token reply is visible at once.
	if err := seedSupportTicket(t, s, "tkt_auto", "acct_d", "", "agent_auto", now, storage.SupportVisitorLimits{}); err != nil {
		t.Fatal(err)
	}
	res, err = s.AdminReplySupportTicket(ctx, storage.SupportAdminReplyParams{
		TicketID: "tkt_auto", AgentToken: true, DraftID: "tdft_auto", Now: now,
		Message: storage.SupportTicketMessage{MessageID: "tmsg_auto", SenderRole: "agent", Body: "visible"},
	})
	if err != nil || res.Message == nil || res.Draft != nil {
		t.Fatalf("agent_auto reply res=%+v err=%v", res, err)
	}
}

func TestSupportVisitorCapacityCap(t *testing.T) {
	ctx := context.Background()
	s := openSupportTestStore(t)
	now := time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)
	lim := storage.SupportVisitorLimits{MaxOpenVisitorTickets: 2}
	for _, id := range []string{"v1", "v2"} {
		if err := seedSupportTicket(t, s, id, "", "hash_"+id, "agent_copilot", now, lim); err != nil {
			t.Fatal(err)
		}
	}
	if err := seedSupportTicket(t, s, "v3", "", "hash_v3", "agent_copilot", now, lim); !errors.Is(err, storage.ErrSupportVisitorCapacity) {
		t.Fatalf("third visitor err=%v, want capacity", err)
	}
	// Account tickets ignore the visitor cap.
	if err := seedSupportTicket(t, s, "a1", "acct_x", "", "agent_copilot", now, lim); err != nil {
		t.Fatalf("account ticket blocked by visitor cap: %v", err)
	}
	// Resolve v1; a visitor reply reopening it must respect the cap.
	if _, _, err := s.AdminPatchSupportTicket(ctx, storage.SupportAdminPatchParams{TicketID: "v1", Status: "resolved", Now: now}); err != nil {
		t.Fatal(err)
	}
	if err := seedSupportTicket(t, s, "v4", "", "hash_v4", "agent_copilot", now, lim); err != nil {
		t.Fatalf("v4 after resolve: %v", err)
	}
	if _, _, err := s.AppendSupportUserMessage(ctx, storage.SupportUserMessageParams{
		TicketID: "v1", VisitorTokenHash: "hash_v1", VisitorLimits: lim, Now: now,
		Message: storage.SupportTicketMessage{MessageID: "m_reopen", Body: "again"},
	}); !errors.Is(err, storage.ErrSupportVisitorCapacity) {
		t.Fatalf("visitor reopen over cap err=%v", err)
	}
}

func TestPruneVisitorSupportTickets(t *testing.T) {
	ctx := context.Background()
	s := openSupportTestStore(t)
	old := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	recent := time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC)
	none := storage.SupportVisitorLimits{}
	for _, c := range []struct {
		id, acct string
		at       time.Time
	}{{"old_visitor", "", old}, {"old_visitor2", "", old}, {"new_visitor", "", recent}, {"old_account", "acct_keep", old}} {
		hash := ""
		if c.acct == "" {
			hash = "hash_" + c.id
		}
		if err := seedSupportTicket(t, s, c.id, c.acct, hash, "agent_copilot", c.at, none); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.AdminReplySupportTicket(ctx, storage.SupportAdminReplyParams{
		TicketID: "old_visitor", AgentToken: true, DraftID: "tdft_old", Now: old,
		Message: storage.SupportTicketMessage{MessageID: "m_d", SenderRole: "agent", Body: "x"},
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.CloseSupportTicket(ctx, "old_visitor2", "", "hash_old_visitor2", old); err != nil {
		t.Fatal(err)
	}
	cutoff := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)
	n, err := s.PruneVisitorSupportTickets(ctx, cutoff, cutoff, 1)
	if err != nil || n != 1 {
		t.Fatalf("first batch n=%d err=%v, want 1", n, err)
	}
	n, err = s.PruneVisitorSupportTickets(ctx, cutoff, cutoff, 100)
	if err != nil || n != 1 {
		t.Fatalf("second batch n=%d err=%v, want 1", n, err)
	}
	if n, _ := s.PruneVisitorSupportTickets(ctx, cutoff, cutoff, 100); n != 0 {
		t.Fatalf("third batch n=%d, want 0", n)
	}
	for _, gone := range []string{"old_visitor", "old_visitor2"} {
		if _, _, err := s.AdminGetSupportTicket(ctx, gone); !errors.Is(err, storage.ErrNotFound) {
			t.Fatalf("%s not pruned: %v", gone, err)
		}
	}
	for _, kept := range []string{"new_visitor", "old_account"} {
		if _, _, err := s.AdminGetSupportTicket(ctx, kept); err != nil {
			t.Fatalf("%s wrongly pruned: %v", kept, err)
		}
	}
	var orphans int
	if err := s.db.QueryRowContext(ctx, `SELECT
		(SELECT COUNT(*) FROM support_ticket_messages WHERE ticket_id IN ('old_visitor','old_visitor2')) +
		(SELECT COUNT(*) FROM support_ticket_drafts WHERE ticket_id = 'old_visitor')`).Scan(&orphans); err != nil || orphans != 0 {
		t.Fatalf("orphan rows=%d err=%v", orphans, err)
	}
}

func TestAdminListSupportTicketsKeysetCursor(t *testing.T) {
	ctx := context.Background()
	s := openSupportTestStore(t)
	base := time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)
	for i, id := range []string{"t1", "t2", "t3", "t4"} {
		if err := seedSupportTicket(t, s, id, "acct_k", "", "agent_copilot", base.Add(time.Duration(i)*time.Second), storage.SupportVisitorLimits{}); err != nil {
			t.Fatal(err)
		}
	}
	page, err := s.AdminListSupportTickets(ctx, storage.SupportTicketAdminFilter{Limit: 2})
	if err != nil || len(page) != 2 || page[0].TicketID != "t4" || page[1].TicketID != "t3" {
		t.Fatalf("page1=%+v err=%v", page, err)
	}
	page, err = s.AdminListSupportTickets(ctx, storage.SupportTicketAdminFilter{Limit: 2, BeforeUpdatedAt: page[1].UpdatedAt, BeforeTicketID: page[1].TicketID})
	if err != nil || len(page) != 2 || page[0].TicketID != "t2" || page[1].TicketID != "t1" {
		t.Fatalf("page2=%+v err=%v", page, err)
	}
}

func TestPruneVisitorKeepsHumanOwnedThreadsLonger(t *testing.T) {
	ctx := context.Background()
	s := openSupportTestStore(t)
	old := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	if err := seedSupportTicket(t, s, "esc_visitor", "", "hash_esc", "agent_copilot", old, storage.SupportVisitorLimits{}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.AdminPatchSupportTicket(ctx, storage.SupportAdminPatchParams{TicketID: "esc_visitor", Status: "escalated", Now: old}); err != nil {
		t.Fatal(err)
	}
	cutoff := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)
	humanCutoff := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
	if n, err := s.PruneVisitorSupportTickets(ctx, cutoff, humanCutoff, 100); err != nil || n != 0 {
		t.Fatalf("escalated visitor pruned early n=%d err=%v", n, err)
	}
	if n, err := s.PruneVisitorSupportTickets(ctx, cutoff, cutoff, 100); err != nil || n != 1 {
		t.Fatalf("escalated visitor past human cutoff n=%d err=%v, want 1", n, err)
	}
}

func TestSupportVisitorCapCountsOnlyRecentlyActive(t *testing.T) {
	s := openSupportTestStore(t)
	ctx := context.Background()
	old := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)
	for _, id := range []string{"stale1", "stale2"} {
		if err := seedSupportTicket(t, s, id, "", "hash_"+id, "agent_copilot", old, storage.SupportVisitorLimits{}); err != nil {
			t.Fatal(err)
		}
	}
	lim := storage.SupportVisitorLimits{MaxOpenVisitorTickets: 2, ActiveSince: now.Add(-24 * time.Hour)}
	if n, err := s.CountActiveVisitorSupportTickets(ctx, lim.ActiveSince); err != nil || n != 0 {
		t.Fatalf("recent count=%d err=%v, want 0", n, err)
	}
	if err := seedSupportTicket(t, s, "fresh", "", "hash_fresh", "agent_copilot", now, lim); err != nil {
		t.Fatalf("stale chats still hold cap slots: %v", err)
	}
	if n, _ := s.CountActiveVisitorSupportTickets(ctx, time.Time{}); n != 3 {
		t.Fatalf("all-time count=%d, want 3", n)
	}
}

func TestSupportVisitorCapIgnoresRepliesOnOldChats(t *testing.T) {
	s := openSupportTestStore(t)
	ctx := context.Background()
	old := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)
	if err := seedSupportTicket(t, s, "kept_alive", "", "hash_ka", "agent_copilot", old, storage.SupportVisitorLimits{}); err != nil {
		t.Fatal(err)
	}
	// A fresh reply moves updated_at but must not make the chat hold a slot.
	if _, _, err := s.AppendSupportUserMessage(ctx, storage.SupportUserMessageParams{
		TicketID: "kept_alive", VisitorTokenHash: "hash_ka", Now: now,
		Message: storage.SupportTicketMessage{MessageID: "m_ka", Body: "still here"},
	}); err != nil {
		t.Fatal(err)
	}
	if n, err := s.CountActiveVisitorSupportTickets(ctx, now.Add(-24*time.Hour)); err != nil || n != 0 {
		t.Fatalf("kept-alive old chat counted=%d err=%v, want 0", n, err)
	}
}

func TestPruneVisitorKeepsThreadsWithPendingDraftsLonger(t *testing.T) {
	ctx := context.Background()
	s := openSupportTestStore(t)
	old := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	if err := seedSupportTicket(t, s, "draft_visitor", "", "hash_dv", "agent_copilot", old, storage.SupportVisitorLimits{}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AdminReplySupportTicket(ctx, storage.SupportAdminReplyParams{
		TicketID: "draft_visitor", AgentToken: true, DraftID: "tdft_dv", Now: old,
		Message: storage.SupportTicketMessage{MessageID: "m", SenderRole: "agent", Body: "x"},
	}); err != nil {
		t.Fatal(err)
	}
	cutoff := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)
	humanCutoff := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
	if n, _ := s.PruneVisitorSupportTickets(ctx, cutoff, humanCutoff, 100); n != 0 {
		t.Fatalf("thread with pending draft pruned early n=%d", n)
	}
}

func TestSupportAgentInternalNoteCap(t *testing.T) {
	ctx := context.Background()
	s := openSupportTestStore(t)
	now := time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)
	if err := seedSupportTicket(t, s, "tkt_notes", "acct_n", "", "agent_auto", now, storage.SupportVisitorLimits{}); err != nil {
		t.Fatal(err)
	}
	note := func(i int, role string) error {
		_, _, err := s.AdminPatchSupportTicket(ctx, storage.SupportAdminPatchParams{
			TicketID: "tkt_notes", RequireOperatorForReopen: role == "agent", Now: now,
			InternalNote: &storage.SupportTicketMessage{MessageID: fmt.Sprintf("n_%s_%d", role, i), SenderRole: role, Body: "n"},
		})
		return err
	}
	for i := 0; i < supportMaxAgentNotes; i++ {
		if err := note(i, "agent"); err != nil {
			t.Fatalf("agent note %d: %v", i, err)
		}
	}
	if err := note(999, "agent"); !errors.Is(err, storage.ErrSupportMessageLimitReached) {
		t.Fatalf("agent note over cap err=%v", err)
	}
	if err := note(1, "operator"); err != nil {
		t.Fatalf("operator note blocked by agent cap: %v", err)
	}
}

func TestSupportTicketMessagesApproverRoleMigration(t *testing.T) {
	ctx := context.Background()
	s := openSupportTestStore(t)
	now := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	if err := seedSupportTicket(t, s, "tkt_mig", "acct_m", "", "agent_copilot", now, storage.SupportVisitorLimits{}); err != nil {
		t.Fatal(err)
	}
	// Simulate a pre-v20 database whose support_ticket_messages CHECK excludes 'approver'.
	for _, stmt := range []string{
		`PRAGMA foreign_keys = OFF`,
		`ALTER TABLE support_ticket_messages RENAME TO support_ticket_messages_v20`,
		`CREATE TABLE support_ticket_messages (
			message_id TEXT PRIMARY KEY,
			ticket_id TEXT NOT NULL REFERENCES support_tickets(ticket_id),
			sender_role TEXT NOT NULL CHECK (sender_role IN ('user', 'agent', 'operator')),
			sender_label TEXT NOT NULL DEFAULT '',
			body TEXT NOT NULL,
			is_internal_note INTEGER NOT NULL DEFAULT 0 CHECK (is_internal_note IN (0, 1)),
			created_at TEXT NOT NULL
		)`,
		`INSERT INTO support_ticket_messages SELECT message_id, ticket_id, sender_role, sender_label, body, is_internal_note, created_at FROM support_ticket_messages_v20`,
		`DROP TABLE support_ticket_messages_v20`,
		`DELETE FROM schema_migrations WHERE version >= 20`,
		`PRAGMA foreign_keys = ON`,
	} {
		if _, err := s.db.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("downgrade stmt %q: %v", stmt, err)
		}
	}
	if err := s.Migrate(ctx); err != nil {
		t.Fatalf("Migrate v19->v20: %v", err)
	}
	var version int64
	if err := s.db.QueryRowContext(ctx, `SELECT MAX(version) FROM schema_migrations`).Scan(&version); err != nil || version != maxKnownSchemaVersion {
		t.Fatalf("schema version=%d err=%v, want %d", version, err, maxKnownSchemaVersion)
	}
	if err := s.checkSchemaVersionGateAt(ctx, 19); err == nil {
		t.Fatal("v19 gateway accepted v20 database")
	}
	// Existing message survived and approver reply now succeeds.
	_, msgs, err := s.AdminGetSupportTicket(ctx, "tkt_mig")
	if err != nil || len(msgs) != 1 {
		t.Fatalf("existing messages after migration: len=%d err=%v", len(msgs), err)
	}
	res, err := s.AdminReplySupportTicket(ctx, storage.SupportAdminReplyParams{
		TicketID: "tkt_mig", RequireOperatorForReopen: true, Now: now.Add(time.Second),
		Message: storage.SupportTicketMessage{MessageID: "tmsg_app", SenderRole: "approver", SenderLabel: "Malibu Support", Body: "approved"},
	})
	if err != nil || res.Message == nil || res.Message.SenderRole != "approver" {
		t.Fatalf("approver reply after migration: res=%+v err=%v", res, err)
	}
}
