package storage

import "time"

// SupportTicket represents one unified support conversation (web chat,
// Console chat, Console ticket, or email).
type SupportTicket struct {
	TicketID          string    `json:"ticket_id"`
	AccountID         string    `json:"account_id,omitempty"`
	VisitorTokenHash  string    `json:"-"`
	VisitorEmail      string    `json:"visitor_email,omitempty"`
	Channel           string    `json:"channel"`
	Category          string    `json:"category"`
	Subject           string    `json:"subject"`
	Status            string    `json:"status"`
	Priority          string    `json:"priority"`
	HandlerMode       string    `json:"handler_mode"`
	AttachedRequestID string    `json:"attached_request_id,omitempty"`
	SourcePage        string    `json:"source_page,omitempty"`
	LastUserActivity  time.Time `json:"last_user_activity_at,omitempty"`
	CreatedAt         time.Time `json:"created_at"`
	UpdatedAt         time.Time `json:"updated_at"`
	ClosedAt          time.Time `json:"closed_at,omitempty"`
}

// SupportTicketSummary is one list row returned to buyers or operators.
type SupportTicketSummary struct {
	TicketID          string    `json:"ticket_id"`
	AccountID         string    `json:"account_id,omitempty"`
	VisitorEmail      string    `json:"visitor_email,omitempty"`
	Channel           string    `json:"channel"`
	Category          string    `json:"category"`
	Subject           string    `json:"subject"`
	Status            string    `json:"status"`
	Priority          string    `json:"priority"`
	HandlerMode       string    `json:"handler_mode"`
	AttachedRequestID string    `json:"attached_request_id,omitempty"`
	SourcePage        string    `json:"source_page,omitempty"`
	MessageCount      int       `json:"message_count"`
	LastSenderRole    string    `json:"last_sender_role,omitempty"`
	CreatedAt         time.Time `json:"created_at"`
	UpdatedAt         time.Time `json:"updated_at"`
	ClosedAt          time.Time `json:"closed_at,omitempty"`
}

// SupportTicketMessage is one message or internal note in a ticket thread.
// IsInternalNote rows are stripped before leaving storage on buyer/visitor reads.
type SupportTicketMessage struct {
	MessageID      string    `json:"message_id"`
	TicketID       string    `json:"ticket_id"`
	SenderRole     string    `json:"sender_role"`
	SenderLabel    string    `json:"sender_label"`
	Body           string    `json:"body"`
	IsInternalNote bool      `json:"is_internal_note,omitempty"`
	CreatedAt      time.Time `json:"created_at"`
}

// SupportUserMessageParams appends a customer message to a ticket they own.
type SupportUserMessageParams struct {
	TicketID          string
	AccountID         string
	VisitorTokenHash  string
	VisitorEmail      string
	Message           SupportTicketMessage
	MaxUserMessages   int
	MaxOpenPerAccount int
	// VisitorLimits applies to anonymous visitor tickets reopening.
	VisitorLimits SupportVisitorLimits
	Now           time.Time
}

// SupportTicketAdminFilter narrows GET /admin/tickets.
type SupportTicketAdminFilter struct {
	Status      string
	Category    string
	Channel     string
	HandlerMode string
	AccountID   string
	// HasAccount filters by account binding: "true" (account tickets) or
	// "false" (anonymous visitor tickets); empty means both.
	HasAccount string
	// PendingDraft keeps only tickets with an agent draft awaiting approval.
	PendingDraft bool
	// AwaitingReply keeps only tickets whose last visible message is the user's.
	AwaitingReply bool
	// AgentScope keeps only tickets the support agent may work on: not
	// closed, escalated or human_only.
	AgentScope bool
	// Before is a keyset cursor: only rows ordered after (UpdatedAt, TicketID).
	BeforeUpdatedAt time.Time
	BeforeTicketID  string
	Limit           int
}

// SupportAdminReplyParams posts an agent or operator reply atomically.
type SupportAdminReplyParams struct {
	TicketID       string
	Message        SupportTicketMessage
	NextStatus     string
	SetHandlerMode string
	// AgentToken marks a reply from the scoped support agent token. On an
	// agent_copilot ticket it is stored as a draft for operator/approver
	// approval instead of a visible message. DraftID names that draft.
	AgentToken bool
	// RequireOperatorForReopen prevents non-operator callers (agent and
	// approver) from replying to or reopening a closed ticket.
	RequireOperatorForReopen bool
	DraftID                  string
	Now                      time.Time
}

// SupportAdminPatchParams updates ticket metadata and/or appends an internal note.
type SupportAdminPatchParams struct {
	TicketID                 string
	Status                   string
	Priority                 string
	HandlerMode              string
	Category                 string
	InternalNote             *SupportTicketMessage
	RequireOperatorForReopen bool
	// ApproverToken allows ticket-scoped approver actions (closing tickets,
	// clearing human takeover, mutating escalated/human_only/agent_copilot
	// tickets) while still enforcing RequireOperatorForReopen on closed tickets.
	ApproverToken bool
	Now           time.Time
}

// SupportTicketDraft is an agent reply held for operator approval on an
// agent_copilot ticket. Drafts live in their own table and never leave
// storage on buyer or visitor reads.
type SupportTicketDraft struct {
	DraftID            string    `json:"draft_id"`
	TicketID           string    `json:"ticket_id"`
	SenderLabel        string    `json:"sender_label"`
	Body               string    `json:"body"`
	ProposedNextStatus string    `json:"proposed_next_status,omitempty"`
	State              string    `json:"state"`
	MessageID          string    `json:"message_id,omitempty"`
	CreatedAt          time.Time `json:"created_at"`
	DecidedAt          time.Time `json:"decided_at,omitempty"`
}

// SupportAdminReplyResult is the outcome of an admin reply: either a visible
// message, or (for the agent token on an agent_copilot ticket) a held draft.
type SupportAdminReplyResult struct {
	Ticket  SupportTicket
	Message *SupportTicketMessage
	Draft   *SupportTicketDraft
}

// SupportDraftDecisionParams approves (optionally with an edited body) or
// discards a pending agent draft. Only operators decide drafts.
type SupportDraftDecisionParams struct {
	TicketID   string
	DraftID    string
	Approve    bool
	EditedBody string
	// NextStatus overrides the draft's proposed status when set.
	NextStatus string
	MessageID  string
	Now        time.Time
}

// SupportVisitorLimits bounds anonymous web chat across all visitors.
type SupportVisitorLimits struct {
	// MaxOpenVisitorTickets caps active unclaimed visitor tickets (0 = no cap).
	MaxOpenVisitorTickets int
	// ActiveSince limits the cap to active tickets created at or after this
	// time. Counting by creation (not last update) means replies cannot keep
	// a chat holding a slot: the cap is a rolling budget of new open chats.
	ActiveSince time.Time
}
