package router

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strings"
	"time"

	"github.com/augstar/macprovider-gateway/internal/auth"
	"github.com/augstar/macprovider-gateway/internal/storage"
	"github.com/augstar/macprovider-gateway/internal/storage/sqlite"
)

const (
	appleAuthMaxBodyBytes   = 8 << 10
	appleExchangePerIPPerHr = 20
	appleProviderName       = "apple"
)

type verifiedAuthStore interface {
	ResolveOrCreateVerifiedAccount(ctx context.Context, req sqlite.VerifiedAccountRequest) (sqlite.VerifiedAccountResult, error)
	ResolveVerifiedAccountAndMintKey(ctx context.Context, req sqlite.VerifiedAccountRequest, key storage.APIKey) (sqlite.VerifiedAccountResult, error)
}

// WithAppleVerifier overrides the Apple Sign-In JWT verifier (used in tests).
func WithAppleVerifier(verifier auth.AppleTokenVerifier) Option {
	return func(s *Server) {
		s.appleVerifier = verifier
	}
}

func (s *Server) handleAppleExchange(w http.ResponseWriter, r *http.Request) {
	setNoStoreHeaders(w.Header())
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	if !s.cfg.Auth.AppleAuthEnabled || s.cfg.Auth.KeyHashSecret == "" {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "apple_auth_disabled", "Sign in with Apple is not enabled")
		return
	}
	store, ok := s.store.(verifiedAuthStore)
	if !ok || s.appleVerifier == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "apple_auth_disabled", "Sign in with Apple is not available")
		return
	}
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		writeError(w, http.StatusUnsupportedMediaType, "invalid_request_error", "invalid_request_body", "Content-Type must be application/json")
		return
	}
	var req struct {
		IdentityToken string `json:"identity_token"`
		Nonce         string `json:"nonce"`
		Ref           string `json:"ref"`
		FirstClickAt  string `json:"first_click_at"`
		ClientName    string `json:"client_name"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, appleAuthMaxBodyBytes))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		drainIfMaxBytesExceeded(w, r, err, appleAuthMaxBodyBytes+1)
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request_body", "Body must be a JSON object with identity_token and nonce")
		return
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request_body", "Body must be a single JSON object")
		return
	}
	req.IdentityToken = strings.TrimSpace(req.IdentityToken)
	req.Nonce = strings.TrimSpace(req.Nonce)
	if req.IdentityToken == "" || req.Nonce == "" {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request_body", "identity_token and nonce are required")
		return
	}

	ctx := r.Context()
	ip, now := s.clientIP(r), s.now().UTC()
	if err := s.store.ReservePublicIssuance(ctx, storage.PublicIssuanceReservation{
		Surface: storage.SignupSurfaceAppleExchangeIP, ClientIP: signupIPKey(ip),
		WindowStart: now.Add(-time.Hour), Limit: appleExchangePerIPPerHr, CreatedAt: now,
	}); err != nil {
		if errors.Is(err, storage.ErrRateLimit) {
			writeError(w, http.StatusTooManyRequests, "rate_limit_exceeded", "apple_auth_rate_limited", "Too many Apple sign-in attempts")
			return
		}
		writeError(w, http.StatusInternalServerError, "server_error", "apple_auth_check_failed", "Could not verify Apple sign-in")
		return
	}

	identity, err := s.appleVerifier.Verify(ctx, req.IdentityToken, req.Nonce, now)
	if err != nil {
		writeError(w, http.StatusUnauthorized, "authentication_error", "apple_token_invalid", "Apple identity token is invalid")
		return
	}
	tokenHash := identity.TokenHash
	if len(tokenHash) == 0 {
		writeError(w, http.StatusUnauthorized, "authentication_error", "apple_token_invalid", "Apple identity token is invalid")
		return
	}

	fullKey, key, err := s.signInKeyMinter(req.ClientName)("")
	if err != nil {
		writeError(w, http.StatusInternalServerError, "server_error", "api_key_issuance_failed", "Could not issue API key")
		return
	}
	q := s.policy().Quotas
	caps := []storage.IssuanceCap{
		{Surface: storage.SignupSurfaceAppleGlobal, Key: "all", Limit: q.AppleSignupGlobalPerDay},
		{Surface: storage.SignupSurfaceApple, Key: signupIPKey(ip), Limit: q.AppleSignupAccountsPerIPPerDay},
		{Surface: storage.SignupSurfaceAppleSubnet, Key: signupSubnetKey(ip), Limit: q.AppleSignupAccountsPerSubnetPerDay},
	}
	linkByEmail := identity.EmailVerified && !identity.IsPrivateEmail && auth.DeliverableEmail(identity.Email)
	res, err := store.ResolveVerifiedAccountAndMintKey(ctx, sqlite.VerifiedAccountRequest{
		Provider:       appleProviderName,
		ProviderUserID: identity.Sub,
		Email:          identity.Email,
		LinkByEmail:    linkByEmail,
		AccountID:      mustID("acct"),
		SignupEventID:  mustID("signup"),
		ClientIP:       ip,
		WindowStart:    now.Add(-24 * time.Hour),
		Caps:           caps,
		Now:            now,
		TokenHash:      tokenHash,
		TokenExpiresAt: identity.ExpiresAt,
	}, key)
	if err != nil {
		switch {
		case errors.Is(err, storage.ErrAppleTokenReused):
			writeError(w, http.StatusUnauthorized, "authentication_error", "apple_token_reused", "Apple identity token was already used")
		case errors.Is(err, storage.ErrQuotaExceeded):
			writeError(w, http.StatusServiceUnavailable, "service_unavailable", "capacity_signup_closed", "Signup is closed while capacity catches up. Existing keys continue to work.")
		case errors.Is(err, storage.ErrRateLimit):
			s.signupDenials.record(signupRailApple, now)
			writeError(w, http.StatusTooManyRequests, "rate_limit_exceeded", "signup_rate_limited", "Signup limit exceeded")
		case errors.Is(err, storage.ErrAccountInactive):
			writeError(w, http.StatusForbidden, "authentication_error", "account_inactive", "Account is not active")
		case errors.Is(err, storage.ErrAccountLinkAmbiguous):
			writeError(w, http.StatusConflict, "invalid_request_error", "account_link_ambiguous", "Multiple accounts match this email. Contact support or sign in with your original method.")
		default:
			writeError(w, http.StatusInternalServerError, "server_error", "account_create_failed", "Could not complete Apple sign-in")
		}
		return
	}
	_ = s.store.InsertAuditEvent(ctx, storage.AuditEvent{
		EventID: mustID("audit"), RequestID: requestID(r), AccountID: res.Account.AccountID, Actor: res.Account.AccountID,
		Type: "api_key_minted_via_apple",
		Payload: fmt.Sprintf(`{"key_id":%q,"key_prefix":%q,"is_new":%t,"linked_existing":%t}`,
			key.KeyID, key.KeyHashPrefix, res.IsNewAccount, res.LinkedExisting),
		CreatedAt: now,
	})
	if strings.TrimSpace(req.Ref) != "" {
		s.attributeReferralBestEffort(ctx, res.Account.AccountID, req.Ref, req.FirstClickAt, "apple_auth")
	}
	resp := map[string]any{
		"api_key":                 fullKey,
		"key_id":                  key.KeyID,
		"key_prefix":              key.KeyHashPrefix,
		"is_new_account":          res.IsNewAccount,
		"linked_existing_account": res.LinkedExisting,
	}
	if res.Email != "" {
		resp["email"] = res.Email
	}
	writeJSON(w, http.StatusOK, resp)
}
