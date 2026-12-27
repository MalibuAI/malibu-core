package router

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"log/slog"
	"math/big"
	"mime"
	"net/http"
	"strings"
	"time"

	"github.com/augstar/macprovider-gateway/internal/auth"
	"github.com/augstar/macprovider-gateway/internal/notifications"
	"github.com/augstar/macprovider-gateway/internal/storage"
	"github.com/augstar/macprovider-gateway/internal/storage/sqlite"
)

const (
	emailAuthMaxBodyBytes      = 4 << 10
	emailAuthCodeTTL           = 10 * time.Minute
	emailAuthMaxAttempts       = 5
	emailOTPStartPerIPPerHr    = 10
	emailOTPStartPerSubPerHr   = 25
	emailOTPStartPerEmailPerHr = 5
	emailOTPStartGlobalPerHr   = 500
	emailOTPVerifyPerIPPerHr   = 30
	emailProviderName          = "email"
)

type emailAuthStore interface {
	StoreEmailAuthCode(ctx context.Context, code storage.EmailAuthCode, windowStart time.Time, caps []storage.IssuanceCap) error
	ConsumePriorEmailAuthCodes(ctx context.Context, canonicalEmail, keepCodeID string, now time.Time) error
	DiscardEmailAuthCode(ctx context.Context, codeID string) error
	VerifyAndConsumeEmailAuthCode(ctx context.Context, req sqlite.EmailOTPVerifyRequest) (sqlite.VerifiedAccountResult, error)
}

// WithEmailAuthSender overrides the Resend client used for Email OTP codes (tests).
func WithEmailAuthSender(sender notifications.Sender) Option {
	return func(s *Server) {
		s.emailAuthSender = sender
	}
}

func (s *Server) resolveEmailAuthSender() (notifications.Sender, bool) {
	if s.emailAuthSender != nil {
		return s.emailAuthSender, true
	}
	cfg := s.cfg.Notifications
	if !cfg.Enabled || strings.TrimSpace(cfg.APIKey) == "" || strings.TrimSpace(cfg.From) == "" {
		return nil, false
	}
	return notifications.ResendClient{
		APIURL:  cfg.APIURL,
		APIKey:  cfg.APIKey,
		From:    cfg.From,
		ReplyTo: cfg.ReplyTo,
		DryRun:  cfg.DryRun,
	}, true
}

func (s *Server) emailOTPCodeHash(codeID, canonical, code string) []byte {
	mac := hmac.New(sha256.New, []byte(s.cfg.Auth.KeyHashSecret))
	mac.Write([]byte("email_otp:"))
	mac.Write([]byte(codeID))
	mac.Write([]byte{':'})
	mac.Write([]byte(canonical))
	mac.Write([]byte{':'})
	mac.Write([]byte(code))
	return mac.Sum(nil)
}

func generateSixDigitCode() (string, error) {
	n, err := rand.Int(rand.Reader, big.NewInt(1_000_000))
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%06d", n.Int64()), nil
}

func isSixDigits(s string) bool {
	if len(s) != 6 {
		return false
	}
	for i := 0; i < 6; i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func emailOTPMessage(to, code string) notifications.Message {
	subject := "Your Malibu sign-in code"
	text := fmt.Sprintf("Your Malibu sign-in code is: %s\n\nIt expires in 10 minutes. If you did not request this code, you can ignore this email.\n", code)
	body := fmt.Sprintf(
		`<div style="font-family:-apple-system,BlinkMacSystemFont,'Segoe UI',sans-serif;max-width:460px;margin:0 auto;padding:24px;color:#111">`+
			`<h2 style="margin:0 0 12px;font-size:20px">Malibu<span style="color:#E8674A">.</span></h2>`+
			`<p style="margin:0 0 16px;font-size:15px;line-height:1.5">Enter this 6-digit code to finish signing in:</p>`+
			`<p style="margin:0 0 20px;font-size:32px;font-weight:700;letter-spacing:6px;font-variant-numeric:tabular-nums">%s</p>`+
			`<p style="margin:0;font-size:13px;color:#666">This code expires in 10 minutes. If you did not request it, ignore this email.</p>`+
			`</div>`,
		html.EscapeString(code),
	)
	return notifications.Message{
		To:            to,
		Subject:       subject,
		HTML:          body,
		Text:          text,
		Transactional: true,
	}
}

func (s *Server) handleEmailAuthStart(w http.ResponseWriter, r *http.Request) {
	setNoStoreHeaders(w.Header())
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	if !s.cfg.Auth.EmailOTPAuthEnabled || s.cfg.Auth.KeyHashSecret == "" {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "email_auth_disabled", "Email sign-in is not enabled")
		return
	}
	store, ok := s.store.(emailAuthStore)
	sender, senderOK := s.resolveEmailAuthSender()
	if !ok || !senderOK {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "email_auth_disabled", "Email sign-in is not available")
		return
	}
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		writeError(w, http.StatusUnsupportedMediaType, "invalid_request_error", "invalid_request_body", "Content-Type must be application/json")
		return
	}
	var req struct {
		Email string `json:"email"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, emailAuthMaxBodyBytes))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		drainIfMaxBytesExceeded(w, r, err, emailAuthMaxBodyBytes+1)
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request_body", "Body must be a JSON object with email")
		return
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request_body", "Body must be a single JSON object")
		return
	}
	email, canonical, valid := normalizeSignupEmail(req.Email)
	if !valid {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_email", "Enter a valid email address")
		return
	}
	if blockedSignupEmailDomain(emailDomain(email)) || auth.IsApplePrivateRelayAddress(email) {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "email_not_accepted", "Use a permanent email address")
		return
	}

	ctx := r.Context()
	ip, now := s.clientIP(r), s.now().UTC()
	codeID := mustID("eotp")
	code, err := generateSixDigitCode()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "server_error", "email_code_store_failed", "Could not create sign-in code")
		return
	}
	caps := []storage.IssuanceCap{
		{Surface: storage.SignupSurfaceEmailOTPStartGlobal, Key: "all", Limit: emailOTPStartGlobalPerHr},
		{Surface: storage.SignupSurfaceEmailOTPStartIP, Key: signupIPKey(ip), Limit: emailOTPStartPerIPPerHr},
		{Surface: storage.SignupSurfaceEmailOTPStartSubnet, Key: signupSubnetKey(ip), Limit: emailOTPStartPerSubPerHr},
		{Surface: storage.SignupSurfaceEmailOTPStartEmail, Key: s.signupEmailKey(canonical), Limit: emailOTPStartPerEmailPerHr},
	}
	err = store.StoreEmailAuthCode(ctx, storage.EmailAuthCode{
		CodeID:         codeID,
		CanonicalEmail: canonical,
		Email:          email,
		CodeHash:       s.emailOTPCodeHash(codeID, canonical, code),
		ClientIP:       signupIPKey(ip),
		MaxAttempts:    emailAuthMaxAttempts,
		CreatedAt:      now,
		ExpiresAt:      now.Add(emailAuthCodeTTL),
	}, now.Add(-time.Hour), caps)
	if err != nil {
		if errors.Is(err, storage.ErrRateLimit) {
			writeError(w, http.StatusTooManyRequests, "rate_limit_exceeded", "email_auth_rate_limited", "Too many sign-in codes requested. Try again later.")
			return
		}
		writeError(w, http.StatusInternalServerError, "server_error", "email_code_store_failed", "Could not create sign-in code")
		return
	}

	msg := emailOTPMessage(email, code)
	msg.IdempotencyKey = "email_otp:" + codeID
	if _, err := sender.Send(ctx, msg); err != nil {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if derr := store.DiscardEmailAuthCode(cleanupCtx, codeID); derr != nil {
			slog.Warn("email otp discard failed", "error", derr)
		}
		slog.Warn("email otp send failed", "error", err)
		writeError(w, http.StatusBadGateway, "server_error", "email_send_failed", "Could not send sign-in code email")
		return
	}
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if cerr := store.ConsumePriorEmailAuthCodes(cleanupCtx, canonical, codeID, now); cerr != nil {
		slog.Warn("email otp consume prior failed", "error", cerr)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"challenge_id": codeID,
		"expires_in":   int(emailAuthCodeTTL.Seconds()),
	})
}

func (s *Server) handleEmailAuthVerify(w http.ResponseWriter, r *http.Request) {
	setNoStoreHeaders(w.Header())
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	if !s.cfg.Auth.EmailOTPAuthEnabled || s.cfg.Auth.KeyHashSecret == "" {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "email_auth_disabled", "Email sign-in is not enabled")
		return
	}
	store, ok := s.store.(emailAuthStore)
	if !ok {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "email_auth_disabled", "Email sign-in is not available")
		return
	}
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		writeError(w, http.StatusUnsupportedMediaType, "invalid_request_error", "invalid_request_body", "Content-Type must be application/json")
		return
	}
	var req struct {
		ChallengeID  string `json:"challenge_id"`
		Email        string `json:"email"`
		Code         string `json:"code"`
		Ref          string `json:"ref"`
		FirstClickAt string `json:"first_click_at"`
		ClientName   string `json:"client_name"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, emailAuthMaxBodyBytes))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		drainIfMaxBytesExceeded(w, r, err, emailAuthMaxBodyBytes+1)
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request_body", "Body must be a JSON object with challenge_id, email, and code")
		return
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request_body", "Body must be a single JSON object")
		return
	}
	ctx := r.Context()
	ip, now := s.clientIP(r), s.now().UTC()
	// Reserve the per-IP verify cap in its own committed transaction so invalid,
	// expired, locked, or mismatched probes still count against the limit.
	if err := s.store.ReservePublicIssuance(ctx, storage.PublicIssuanceReservation{
		Surface: storage.SignupSurfaceEmailOTPVerifyIP, ClientIP: signupIPKey(ip),
		WindowStart: now.Add(-time.Hour), Limit: emailOTPVerifyPerIPPerHr, CreatedAt: now,
	}); err != nil {
		if errors.Is(err, storage.ErrRateLimit) {
			writeError(w, http.StatusTooManyRequests, "rate_limit_exceeded", "email_auth_rate_limited", "Too many verification attempts. Try again later.")
			return
		}
		writeError(w, http.StatusInternalServerError, "server_error", "account_create_failed", "Could not verify sign-in code")
		return
	}
	req.ChallengeID = strings.TrimSpace(req.ChallengeID)
	req.Code = strings.TrimSpace(req.Code)
	email, canonical, valid := normalizeSignupEmail(req.Email)
	if req.ChallengeID == "" || !valid || !isSixDigits(req.Code) {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "email_code_invalid", "Enter the 6-digit code from your email")
		return
	}

	fullKey, key, err := s.signInKeyMinter(req.ClientName)("")
	if err != nil {
		writeError(w, http.StatusInternalServerError, "server_error", "api_key_issuance_failed", "Could not issue API key")
		return
	}
	q := s.policy().Quotas
	signupCaps := []storage.IssuanceCap{
		{Surface: storage.SignupSurfaceEmailGlobal, Key: "all", Limit: q.EmailSignupGlobalPerDay},
		{Surface: storage.SignupSurfaceEmail, Key: signupIPKey(ip), Limit: q.EmailSignupAccountsPerIPPerDay},
		{Surface: storage.SignupSurfaceEmailSubnet, Key: signupSubnetKey(ip), Limit: q.EmailSignupAccountsPerSubnetPerDay},
	}
	res, err := store.VerifyAndConsumeEmailAuthCode(ctx, sqlite.EmailOTPVerifyRequest{
		CodeID:         req.ChallengeID,
		CanonicalEmail: canonical,
		CodeHash:       s.emailOTPCodeHash(req.ChallengeID, canonical, req.Code),
		AccountReq: sqlite.VerifiedAccountRequest{
			Provider:       emailProviderName,
			ProviderUserID: canonical,
			Email:          email,
			LinkByEmail:    true,
			AccountID:      mustID("acct"),
			SignupEventID:  mustID("signup"),
			ClientIP:       ip,
			WindowStart:    now.Add(-24 * time.Hour),
			Caps:           signupCaps,
			Now:            now,
		},
		APIKey: key,
	})
	if err != nil {
		switch {
		case errors.Is(err, storage.ErrEmailCodeInvalid):
			writeError(w, http.StatusUnauthorized, "authentication_error", "email_code_invalid", "Invalid verification code")
		case errors.Is(err, storage.ErrEmailCodeExpired):
			writeError(w, http.StatusUnauthorized, "authentication_error", "email_code_expired", "Verification code expired. Request a new one.")
		case errors.Is(err, storage.ErrEmailCodeLocked):
			writeError(w, http.StatusTooManyRequests, "rate_limit_exceeded", "email_code_locked", "Too many wrong codes. Request a new code.")
		case errors.Is(err, storage.ErrQuotaExceeded):
			writeError(w, http.StatusServiceUnavailable, "service_unavailable", "capacity_signup_closed", "Signup is closed while capacity catches up. Existing keys continue to work.")
		case errors.Is(err, storage.ErrRateLimit):
			s.signupDenials.record(signupRailEmail, now)
			writeError(w, http.StatusTooManyRequests, "rate_limit_exceeded", "signup_rate_limited", "Too many attempts. Try again later.")
		case errors.Is(err, storage.ErrAccountInactive):
			writeError(w, http.StatusForbidden, "authentication_error", "account_inactive", "Account is not active")
		case errors.Is(err, storage.ErrAccountLinkAmbiguous):
			writeError(w, http.StatusConflict, "invalid_request_error", "account_link_ambiguous", "Multiple accounts match this email. Contact support or sign in with your original method.")
		default:
			writeError(w, http.StatusInternalServerError, "server_error", "account_create_failed", "Could not finish email sign-in")
		}
		return
	}
	_ = s.store.InsertAuditEvent(ctx, storage.AuditEvent{
		EventID: mustID("audit"), RequestID: requestID(r), AccountID: res.Account.AccountID, Actor: res.Account.AccountID,
		Type: "api_key_minted_via_email_otp",
		Payload: fmt.Sprintf(`{"key_id":%q,"key_prefix":%q,"is_new":%t,"linked_existing":%t}`,
			key.KeyID, key.KeyHashPrefix, res.IsNewAccount, res.LinkedExisting),
		CreatedAt: now,
	})
	if strings.TrimSpace(req.Ref) != "" {
		s.attributeReferralBestEffort(ctx, res.Account.AccountID, req.Ref, req.FirstClickAt, "email_otp")
	}
	outEmail := res.Email
	if outEmail == "" {
		outEmail = email
	}
	resp := map[string]any{
		"api_key":                 fullKey,
		"key_id":                  key.KeyID,
		"key_prefix":              key.KeyHashPrefix,
		"is_new_account":          res.IsNewAccount,
		"linked_existing_account": res.LinkedExisting,
	}
	if outEmail != "" {
		resp["email"] = outEmail
	}
	writeJSON(w, http.StatusOK, resp)
}
