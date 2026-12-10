package router

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/mail"
	"strings"
	"time"

	"github.com/augstar/macprovider-gateway/internal/storage"
)

// SPEC-006-R031: POST /v1/signup/instant creates a free-tier account and its
// first API key for a coding agent, with no browser step.
//
// The email is not verified, so it carries no authority: it is never linked
// to another sign-in method, and an email any account already carries never
// gets a key from this endpoint (409 email_sign_in_required). Every attempt
// that passes input validation spends the per-IP, per-subnet and per-email
// slots before the existence check runs, so probing which emails have
// accounts costs the same quota as creating them.

const (
	instantSignupProvider      = "instant_email"
	instantSignupAccountPrefix = "acct_inst"
	instantSignupConcurrency   = "instant_signup"
	instantSignupMaxBodyBytes  = 4 << 10
)

var instantSignupAgents = map[string]bool{
	"claude-code": true,
	"cursor":      true,
	"codex":       true,
	"pi":          true,
	"opencode":    true,
	"hermes":      true,
	"other":       true,
}

type instantSignupStore interface {
	CreateInstantSignupAccount(ctx context.Context, account storage.Account, identity storage.AccountIdentity, event storage.SignupEvent, key storage.APIKey) error
}

func (s *Server) handleInstantSignup(w http.ResponseWriter, r *http.Request) {
	setNoStoreHeaders(w.Header())
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	s.mu.RLock()
	enabled := s.cfg.Features.InstantSignup.Enabled && !s.cfg.KillSwitch.InstantSignupOff
	s.mu.RUnlock()
	store, storeOK := s.store.(instantSignupStore)
	// Without auth.key_hash_secret the per-email cap key would be a plain,
	// dictionary-reversible hash of the address, so the route stays off.
	if !enabled || !storeOK || s.cfg.Auth.KeyHashSecret == "" {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "instant_signup_disabled", "Instant signup is turned off. Sign in at "+s.instantSignupConsoleURL()+"/keys to create a key.")
		return
	}
	// A JSON content type forces a CORS preflight, which this route never
	// answers, so a web page cannot spend a visitor's signup quota.
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		writeError(w, http.StatusUnsupportedMediaType, "invalid_request_error", "invalid_request_body", "Content-Type must be application/json")
		return
	}
	var req struct {
		Email string `json:"email"`
		Agent string `json:"agent"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, instantSignupMaxBodyBytes))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		drainIfMaxBytesExceeded(w, r, err, instantSignupMaxBodyBytes+1)
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request_body", "Body must be a JSON object with email and agent")
		return
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request_body", "Body must be a single JSON object")
		return
	}
	agent := strings.ToLower(strings.TrimSpace(req.Agent))
	if !instantSignupAgents[agent] {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_agent", "agent must be one of claude-code, cursor, codex, pi, opencode, hermes, other")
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

	ctx := r.Context()
	ip, now := s.clientIP(r), s.now()
	window := now.Add(-24 * time.Hour)
	// Narrowest cap first, so one client cannot spend its whole subnet's slots.
	// Capacity stop plus the shared per-IP daily cap every new account counts
	// toward; IPv6 clients are keyed by their /64.
	if err := s.admitSignup(w, ctx, ip, now); err != nil {
		return
	}
	if !s.reserveInstantSignup(w, ctx, "instant_signup_subnet", signupSubnetKey(ip), s.cfg.Quotas.InstantSignupPerSubnetPerDay, window, now) {
		return
	}
	if !s.reserveInstantSignup(w, ctx, "instant_signup_email", s.signupEmailKey(canonical), s.cfg.Quotas.InstantSignupPerEmailPerDay, window, now) {
		return
	}
	// Network-wide ceiling: bounds how many free accounts any number of
	// addresses can create per day.
	if !s.reserveInstantSignup(w, ctx, "instant_signup_global", "all", s.cfg.Quotas.InstantSignupGlobalPerDay, window, now) {
		return
	}

	accountID := mustID(instantSignupAccountPrefix)
	fullKey, key, err := s.keyMgr.Generate(accountID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "server_error", "api_key_issuance_failed", "Could not issue API key")
		return
	}
	key.AccountID = accountID
	key.Status = "active"
	key.CreatedAt = now
	err = store.CreateInstantSignupAccount(ctx,
		storage.Account{AccountID: accountID, Status: "active", QuotaClass: "default", ConcurrencyClass: instantSignupConcurrency, CreatedAt: now},
		storage.AccountIdentity{AccountID: accountID, Provider: instantSignupProvider, ProviderUserID: canonical, Email: email, CreatedAt: now},
		storage.SignupEvent{EventID: mustID("signup"), AccountID: accountID, ClientIP: ip, Provider: instantSignupProvider, CreatedAt: now},
		key,
	)
	if errors.Is(err, storage.ErrEmailAccountExists) {
		writeError(w, http.StatusConflict, "invalid_request_error", "email_sign_in_required",
			"Instant signup is not available for this email. Sign in at "+s.instantSignupConsoleURL()+"/keys to create a key.")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "server_error", "account_create_failed", "Could not create account")
		return
	}
	_ = s.store.InsertAuditEvent(ctx, storage.AuditEvent{
		EventID: mustID("audit"), RequestID: requestID(r), AccountID: accountID, Actor: accountID,
		Type:      "api_key_minted_via_instant_signup",
		Payload:   fmt.Sprintf(`{"key_id":%q,"key_prefix":%q,"agent":%q}`, key.KeyID, key.KeyHashPrefix, agent),
		CreatedAt: now,
	})

	consoleURL := s.instantSignupConsoleURL()
	resp := map[string]any{
		"api_key":           fullKey,
		"key_id":            key.KeyID,
		"key_prefix":        key.KeyHashPrefix,
		"free_daily_tokens": s.effectiveAccountDailyQuota(ctx),
		"console_url":       consoleURL,
		"next_steps": []string{
			"Save api_key to a file only you can read and expose it as the MALIBU_API_KEY environment variable. Never print it or put it in a file a repository tracks. It is shown once.",
			"api_key is this account's only credential: there is no password or email sign-in. Back it up; a lost key cannot be recovered.",
			"Point the agent's OpenAI-compatible base URL at base_url and list models with GET base_url/models.",
			"To manage or revoke the key or add balance, open " + consoleURL + "/keys and choose Paste an API key.",
		},
	}
	if base := strings.TrimRight(strings.TrimSpace(s.cfg.Public.BaseURL), "/"); base != "" {
		resp["base_url"] = base + "/v1"
	}
	if model := strings.TrimSpace(s.cfg.Features.InstantSignup.DefaultModel); model != "" {
		resp["default_model"] = model
	}
	writeJSON(w, http.StatusCreated, resp)
}

func (s *Server) reserveInstantSignup(w http.ResponseWriter, ctx context.Context, surface, subject string, limit int, windowStart, now time.Time) bool {
	err := s.store.ReservePublicIssuance(ctx, storage.PublicIssuanceReservation{
		Surface: surface, ClientIP: subject, WindowStart: windowStart, Limit: limit, CreatedAt: now,
	})
	if err == nil {
		return true
	}
	if errors.Is(err, storage.ErrRateLimit) {
		writeError(w, http.StatusTooManyRequests, "rate_limit_exceeded", "signup_rate_limited", "Signup limit exceeded")
		return false
	}
	writeError(w, http.StatusInternalServerError, "server_error", "signup_limit_check_failed", "Could not check signup limit")
	return false
}

func (s *Server) instantSignupConsoleURL() string {
	u := strings.TrimRight(strings.TrimSpace(s.cfg.Features.InstantSignup.ConsoleURL), "/")
	if u == "" {
		return "https://malibu.tech/console"
	}
	return u
}

// signupEmailKey keys the per-email cap without storing the address in the
// issuance table.
func (s *Server) signupEmailKey(canonical string) string {
	mac := hmac.New(sha256.New, []byte(s.cfg.Auth.KeyHashSecret))
	mac.Write([]byte("instant-signup-email\x00" + canonical))
	return "email:" + hex.EncodeToString(mac.Sum(nil))
}

// signupIPKey is the per-IP cap key: the IPv4 address, or the IPv6 /64 a
// single host usually controls.
func signupIPKey(ip string) string {
	parsed := net.ParseIP(strings.TrimSpace(ip))
	if parsed == nil || parsed.To4() != nil {
		return ip
	}
	return parsed.Mask(net.CIDRMask(64, 128)).String() + "/64"
}

// signupSubnetKey groups IPv4 by /24 and IPv6 by /48.
func signupSubnetKey(ip string) string {
	parsed := net.ParseIP(strings.TrimSpace(ip))
	if parsed == nil {
		return "raw:" + ip
	}
	if v4 := parsed.To4(); v4 != nil {
		return "v4:" + v4.Mask(net.CIDRMask(24, 32)).String() + "/24"
	}
	return "v6:" + parsed.Mask(net.CIDRMask(48, 128)).String() + "/48"
}

// normalizeSignupEmail returns the lowercased address and the canonical form
// used for identity and caps: "+tag" removed, and for Gmail dots removed and
// googlemail.com folded into gmail.com.
func normalizeSignupEmail(raw string) (email, canonical string, ok bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" || len(raw) > 254 {
		return "", "", false
	}
	for i := 0; i < len(raw); i++ {
		if c := raw[i]; c <= 0x20 || c >= 0x7f {
			return "", "", false
		}
	}
	addr, err := mail.ParseAddress(raw)
	if err != nil || addr.Name != "" || addr.Address != raw {
		return "", "", false
	}
	at := strings.LastIndexByte(raw, '@')
	if at <= 0 || at > 64 || strings.IndexByte(raw[:at], '@') >= 0 || strings.ContainsAny(raw[:at], `"\`) {
		return "", "", false
	}
	local := strings.ToLower(raw[:at])
	domain := strings.ToLower(raw[at+1:])
	if !validSignupDomain(domain) {
		return "", "", false
	}
	email = local + "@" + domain
	canonical = storage.CanonicalEmail(email)
	if strings.HasPrefix(canonical, "@") {
		return "", "", false
	}
	return email, canonical, true
}

func validSignupDomain(domain string) bool {
	if len(domain) < 4 || len(domain) > 253 {
		return false
	}
	labels := strings.Split(domain, ".")
	if len(labels) < 2 {
		return false
	}
	for _, label := range labels {
		if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for i := 0; i < len(label); i++ {
			c := label[i]
			if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-') {
				return false
			}
		}
	}
	tld := labels[len(labels)-1]
	if len(tld) < 2 {
		return false
	}
	for i := 0; i < len(tld); i++ {
		if tld[i] < 'a' || tld[i] > 'z' {
			return tld[:2] == "xn" && len(tld) > 4
		}
	}
	return true
}

func emailDomain(email string) string {
	return email[strings.LastIndexByte(email, '@')+1:]
}
