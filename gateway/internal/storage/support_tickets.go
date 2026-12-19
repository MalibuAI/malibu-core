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
	Now               time.Time
}

// SupportTicketAdminFilter narrows GET /admin/tickets.
type SupportTicketAdminFilter struct {
	Status      string
	Category    string
	Channel     string
	HandlerMode string
	AccountID   string
	Limit       int
}

// SupportAdminReplyParams posts an agent or operator reply atomically.
type SupportAdminReplyParams struct {
	TicketID       string
	Message        SupportTicketMessage
	NextStatus     string
	SetHandlerMode string
	Now            time.Time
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
	Now                      time.Time
}
