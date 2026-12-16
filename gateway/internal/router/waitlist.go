package router

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/augstar/macprovider-gateway/internal/notifications"
	"github.com/augstar/macprovider-gateway/internal/storage"
)

// Launch waitlists. POST /v1/waitlist adds an address to a campaign from the
// public site (CORS allowed origins only) and, for a new address, sends one
// confirmation email. GET /admin/waitlist lists a campaign in signup order.
//
// The answer to a valid signup is the same 202 whether the address is new or
// already listed, so the endpoint cannot be used to test whether someone
// signed up. Only a new row sends mail, so it cannot be used to flood an
// inbox either. A repeat signup keeps its original place.

const (
	waitlistMaxBodyBytes  = 2 << 10
	waitlistPerIPPerHour  = 5
	waitlistGlobalPerDay  = 5000
	waitlistAdminMaxRows  = 10000
	waitlistMaxSourceLen  = 64
	waitlistSendTimeout   = time.Minute
	waitlistMaxConcurrent = 4
	waitlistIssuanceLabel = "waitlist"
)

// waitlistCampaigns are the campaigns POST /v1/waitlist accepts.
var waitlistCampaigns = map[string]bool{
	"unlimited-pilot": true,
}

// waitlistMailSlots bounds confirmation sends in flight.
var waitlistMailSlots = make(chan struct{}, waitlistMaxConcurrent)

type waitlistStore interface {
	InsertWaitlistSignup(ctx context.Context, campaign, email, canonical, source string, now time.Time, globalPerDay int) (int64, bool, error)
	SetWaitlistEmailStatus(ctx context.Context, id int64, status, providerID string, now time.Time) error
	UnsubscribeWaitlistSignup(ctx context.Context, id int64, now time.Time) error
}

type waitlistListStore interface {
	ListWaitlistSignups(ctx context.Context, campaign string, limit int) ([]storage.WaitlistSignup, error)
}

func (s *Server) handleWaitlist(w http.ResponseWriter, r *http.Request) {
	setNoStoreHeaders(w.Header())
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	store, ok := s.store.(waitlistStore)
	if !ok {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "waitlist_unavailable", "The waitlist is not available")
		return
	}
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		writeError(w, http.StatusUnsupportedMediaType, "invalid_request_error", "invalid_request_body", "Content-Type must be application/json")
		return
	}
	var req struct {
		Email    string `json:"email"`
		Campaign string `json:"campaign"`
		Source   string `json:"source"`
		// CompanyURL is a field real visitors never see or fill.
		CompanyURL string `json:"company_url"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, waitlistMaxBodyBytes))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		drainIfMaxBytesExceeded(w, r, err, waitlistMaxBodyBytes+1)
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request_body", "Body must be a JSON object with email and campaign")
		return
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request_body", "Body must be a single JSON object")
		return
	}
	campaign := strings.TrimSpace(req.Campaign)
	if !waitlistCampaigns[campaign] {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_campaign", "campaign is not open")
		return
	}
	if req.CompanyURL != "" {
		// Bot: answer like a success and store nothing.
		writeJSON(w, http.StatusAccepted, map[string]any{"status": "ok"})
		return
	}
	email, canonical, ok := normalizeSignupEmail(req.Email)
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_email", "email is not a valid address")
		return
	}
	if blockedSignupEmailDomain(emailDomain(email)) {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "email_not_accepted", "Use a permanent email address")
		return
	}

	ctx, now := r.Context(), s.now()
	if err := s.store.ReservePublicIssuance(ctx, storage.PublicIssuanceReservation{
		Surface: waitlistIssuanceLabel, ClientIP: signupIPKey(s.clientIP(r)), WindowStart: now.Add(-time.Hour), Limit: waitlistPerIPPerHour, CreatedAt: now,
	}); err != nil {
		if errors.Is(err, storage.ErrRateLimit) {
			writeError(w, http.StatusTooManyRequests, "rate_limit_exceeded", "waitlist_rate_limited", "Too many signups from this network")
			return
		}
		writeError(w, http.StatusInternalServerError, "server_error", "waitlist_limit_check_failed", "Could not check the signup limit")
		return
	}
	id, created, err := store.InsertWaitlistSignup(ctx, campaign, email, canonical, waitlistSource(req.Source), now, waitlistGlobalPerDay)
	if errors.Is(err, storage.ErrQuotaExceeded) {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "waitlist_closed", "The waitlist is not taking more signups today")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "server_error", "waitlist_store_failed", "Could not save the signup")
		return
	}
	if created {
		s.sendWaitlistConfirmation(store, id, email)
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"status": "ok"})
}

// waitlistSource keeps a short attribution label (utm_source, ref or the
// referring host) and drops anything else, so no full URL or query string
// is stored.
func waitlistSource(raw string) string {
	raw = strings.ToLower(strings.TrimSpace(raw))
	if raw == "" || len(raw) > waitlistMaxSourceLen {
		return ""
	}
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '.' || c == '-' || c == '_') {
			return ""
		}
	}
	return raw
}

// sendWaitlistConfirmation sends the confirmation in the background and
// records the outcome on the row. It sends nothing (status skipped) unless
// the email sender is configured.
func (s *Server) sendWaitlistConfirmation(store waitlistStore, id int64, email string) {
	cfg := s.cfg.Notifications
	now := s.now()
	signer, err := notifications.NewWaitlistTokenSigner(cfg.UnsubscribeHMACSecret)
	if !cfg.Enabled || !cfg.UnsubscribeEnabled() || err != nil {
		_ = store.SetWaitlistEmailStatus(context.Background(), id, storage.WaitlistEmailSkipped, "", now)
		return
	}
	idText := strconv.FormatInt(id, 10)
	token, err := signer.Sign(idText, now)
	if err != nil {
		_ = store.SetWaitlistEmailStatus(context.Background(), id, storage.WaitlistEmailFailed, "", now)
		return
	}
	unsubscribeURL := strings.TrimRight(cfg.PublicAPIBaseURL, "/") + notifications.WaitlistUnsubscribePath + "?token=" + url.QueryEscape(token)
	subject, htmlBody, textBody := notifications.RenderWaitlistUnlimited(unsubscribeURL)
	sender := notifications.ResendClient{APIURL: cfg.APIURL, APIKey: cfg.APIKey, From: cfg.From, ReplyTo: cfg.ReplyTo, DryRun: cfg.DryRun}
	msg := notifications.Message{
		To: email, Subject: subject, HTML: htmlBody, Text: textBody,
		UnsubscribeURL: unsubscribeURL, IdempotencyKey: "waitlist-" + idText,
	}
	s.waitlistMail.Add(1)
	go func() {
		defer s.waitlistMail.Done()
		waitlistMailSlots <- struct{}{}
		defer func() { <-waitlistMailSlots }()
		ctx, cancel := context.WithTimeout(context.Background(), waitlistSendTimeout)
		defer cancel()
		status := storage.WaitlistEmailSent
		providerID, err := sender.Send(ctx, msg)
		if err != nil {
			status, providerID = storage.WaitlistEmailFailed, ""
			slog.Warn("waitlist confirmation email failed", "signup_id", id, "error", err)
		}
		if err := store.SetWaitlistEmailStatus(context.Background(), id, status, providerID, s.now()); err != nil {
			slog.Warn("waitlist email status update failed", "signup_id", id, "error", err)
		}
	}()
}

var waitlistUnsubscribeCopy = unsubscribeCopy{
	path:         notifications.WaitlistUnsubscribePath,
	doneBody:     "You're off the Malibu Unlimited pilot list and will get no more emails about it.",
	confirmTitle: "Leave the pilot waitlist?",
	confirmBody:  "You will lose your place on the Malibu Unlimited pilot list and get no more emails about it.",
}

// handleWaitlistUnsubscribe serves GET and POST
// /v1/waitlist/unsubscribe?token=..., with the same rules as the
// quota-refill unsubscribe: GET only shows a confirm button, POST (the
// button, or a mail client's RFC 8058 one-click request) unsubscribes.
func (s *Server) handleWaitlistUnsubscribe(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodPost {
		w.Header().Set("Allow", "GET, POST")
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	if r.Method == http.MethodPost && r.Body != nil {
		_, _ = io.Copy(io.Discard, io.LimitReader(r.Body, unsubscribeBodyLimit))
	}
	setNoStoreHeaders(w.Header())
	w.Header().Set("Referrer-Policy", "no-referrer")
	token := r.URL.Query().Get("token")
	signer, err := notifications.NewWaitlistTokenSigner(s.cfg.Notifications.UnsubscribeHMACSecret)
	if err != nil {
		s.writeUnsubscribeResult(w, r, http.StatusBadRequest, "", waitlistUnsubscribeCopy)
		return
	}
	subject, err := signer.Verify(token, s.now())
	id, parseErr := strconv.ParseInt(subject, 10, 64)
	if err != nil || parseErr != nil || id <= 0 {
		s.writeUnsubscribeResult(w, r, http.StatusBadRequest, "", waitlistUnsubscribeCopy)
		return
	}
	if r.Method == http.MethodGet {
		s.writeUnsubscribeResult(w, r, http.StatusOK, token, waitlistUnsubscribeCopy)
		return
	}
	store, ok := s.store.(waitlistStore)
	if !ok {
		s.writeUnsubscribeResult(w, r, http.StatusServiceUnavailable, "", waitlistUnsubscribeCopy)
		return
	}
	if err := store.UnsubscribeWaitlistSignup(r.Context(), id, s.now()); err != nil {
		slog.Warn("waitlist unsubscribe failed", "error", err)
		s.writeUnsubscribeResult(w, r, http.StatusServiceUnavailable, "", waitlistUnsubscribeCopy)
		return
	}
	s.writeUnsubscribeResult(w, r, http.StatusOK, "", waitlistUnsubscribeCopy)
}

type waitlistAdminRow struct {
	Position     int    `json:"position"`
	Email        string `json:"email"`
	Source       string `json:"source"`
	SignedUpAt   string `json:"signed_up_at"`
	EmailStatus  string `json:"email_status"`
	Unsubscribed bool   `json:"unsubscribed"`
}

// handleAdminWaitlist serves GET /admin/waitlist?campaign=... (operator
// key): the campaign's signups in signup order, position 1 first.
func (s *Server) handleAdminWaitlist(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	if !s.operatorAuthorized(w, r) {
		return
	}
	setNoStoreHeaders(w.Header())
	campaign := r.URL.Query().Get("campaign")
	if !waitlistCampaigns[campaign] {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_campaign", "campaign is not known")
		return
	}
	store, ok := s.readStore().(waitlistListStore)
	if !ok {
		store, ok = s.store.(waitlistListStore)
	}
	if !ok {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "waitlist_unavailable", "The waitlist is not available")
		return
	}
	rows, err := store.ListWaitlistSignups(r.Context(), campaign, waitlistAdminMaxRows)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "server_error", "waitlist_list_failed", "Could not load the waitlist")
		return
	}
	out := make([]waitlistAdminRow, 0, len(rows))
	for i, row := range rows {
		out = append(out, waitlistAdminRow{
			Position: i + 1, Email: row.Email, Source: row.Source,
			SignedUpAt: row.CreatedAt.UTC().Format(time.RFC3339), EmailStatus: row.EmailStatus,
			Unsubscribed: !row.UnsubscribedAt.IsZero(),
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"campaign": campaign, "count": len(out), "signups": out})
}
