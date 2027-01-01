package router

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/augstar/macprovider-gateway/internal/auth"
	"github.com/augstar/macprovider-gateway/internal/storage"
	"github.com/augstar/macprovider-gateway/internal/storage/sqlite"
)

// consoleSignInURL opens the console's sign-in dialog, which shows the Tier 1
// disclosure and ties the sign-in to the browser tab that started it.
const consoleSignInURL = "https://malibu.tech/console/?auth=retry"

type oauthFlowConfig struct {
	provider      string
	enabled       bool
	cookieName    string
	cookiePath    string
	callbackPath  string
	allowSeller   bool
	auditActor    string
	providerImpl  auth.OAuthProvider
	authURLFn     func(redirectURI, state string) string
	scopesValidFn func([]string) bool
}

func (s *Server) githubOAuthFlow() oauthFlowConfig {
	return oauthFlowConfig{
		provider:     "github",
		enabled:      s.cfg.Auth.GitHubOAuthEnabled,
		cookieName:   "mp_oauth_session",
		cookiePath:   "/auth/github",
		callbackPath: "/auth/github/callback",
		allowSeller:  true,
		auditActor:   "github_oauth",
		providerImpl: s.oauth,
		authURLFn: func(redirectURI, state string) string {
			return auth.NewGitHubProvider(s.cfg.Auth.OAuth.GitHub, http.DefaultClient).AuthURL(redirectURI, state)
		},
		scopesValidFn: auth.ScopesAllowed,
	}
}

func (s *Server) googleOAuthFlow() oauthFlowConfig {
	return oauthFlowConfig{
		provider:     "google",
		enabled:      s.cfg.Auth.GoogleOAuthEnabled,
		cookieName:   "mp_google_oauth_session",
		cookiePath:   "/auth/google",
		callbackPath: "/auth/google/callback",
		allowSeller:  true,
		auditActor:   "google_oauth",
		providerImpl: s.googleOAuth,
		authURLFn: func(redirectURI, state string) string {
			return auth.NewGoogleProvider(s.cfg.Auth.OAuth.Google, http.DefaultClient).AuthURL(redirectURI, state)
		},
		scopesValidFn: auth.GoogleScopesAllowed,
	}
}

func (s *Server) handleGitHubStart(w http.ResponseWriter, r *http.Request) {
	s.handleOAuthStart(s.githubOAuthFlow(), w, r)
}

func (s *Server) handleGitHubCallback(w http.ResponseWriter, r *http.Request) {
	s.handleOAuthCallback(s.githubOAuthFlow(), w, r)
}

func (s *Server) handleGoogleStart(w http.ResponseWriter, r *http.Request) {
	s.handleOAuthStart(s.googleOAuthFlow(), w, r)
}

func (s *Server) handleGoogleCallback(w http.ResponseWriter, r *http.Request) {
	s.handleOAuthCallback(s.googleOAuthFlow(), w, r)
}

func (flow oauthFlowConfig) actionAllowed(action string) bool {
	switch action {
	case "", "mint", oauthActionDeleteAccount:
		return true
	case oauthActionSellerBind:
		return flow.allowSeller
	}
	return false
}

// ticketAction reports an action that returns a ticket in the URL fragment,
// which only a web page may receive.
func ticketAction(action string) bool {
	return action == oauthActionSellerBind || action == oauthActionDeleteAccount
}

type oauthPKCEStore interface {
	StoreOAuthStatePKCE(ctx context.Context, state storage.OAuthState, maxPerIP int, now time.Time, codeChallenge string) error
	ConsumeOAuthStatePKCE(ctx context.Context, stateHash []byte, sessionID string, now time.Time) (string, string, string, string, error)
	StoreOAuthHandoffPKCE(ctx context.Context, handoff storage.OAuthHandoff, codeChallenge string) error
	ConsumeOAuthHandoffPKCE(ctx context.Context, tokenHash []byte, key storage.APIKey, now time.Time, codeVerifier string) (storage.OAuthHandoff, error)
}

func isValidS256CodeChallenge(challenge string) bool {
	if len(challenge) != 43 {
		return false
	}
	for i := 0; i < len(challenge); i++ {
		c := challenge[i]
		ok := (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' || c == '_'
		if !ok {
			return false
		}
	}
	return true
}

func isCustomSchemeURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	scheme := strings.ToLower(u.Scheme)
	return scheme != "" && scheme != "http" && scheme != "https"
}

func (s *Server) handleOAuthStart(flow oauthFlowConfig, w http.ResponseWriter, r *http.Request) {
	if !flow.enabled {
		http.Error(w, "oauth_disabled", http.StatusServiceUnavailable)
		return
	}
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	redirectURI := r.URL.Query().Get("redirect_uri")
	if redirectURI == "" {
		redirectURI = s.defaultCallbackFor(flow.provider, flow.callbackPath)
	}
	if !s.callbackAllowedFor(flow.provider, redirectURI) {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "oauth_callback_not_allowed", "OAuth callback URL is not allowed")
		return
	}
	// `?action=mint` opts the flow into issuing a fresh API key for an
	// existing account on callback. Without this, only a new account gets a key.
	// `?action=seller_bind` (GitHub only, SPEC-056) proves a fresh GitHub sign-in
	// for a seller's first payout wallet bind: the callback returns a short-lived
	// seller bind ticket instead of a key.
	// `?action=delete_account` proves a fresh sign-in for account deletion: the
	// callback returns a deletion ticket and never creates an account or key.
	// The action is bound to the OAuthState row (not a sibling cookie) so it
	// is single-use, state-linked, and impossible to leak across parallel
	// flows or stick around after an early callback failure.
	action := r.URL.Query().Get("action")
	if !flow.actionAllowed(action) {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "oauth_action_unknown", "Unknown OAuth action")
		return
	}
	returnTo := strings.TrimSpace(r.URL.Query().Get("return_to"))
	if returnTo == "" {
		http.Redirect(w, r, consoleSignInURL, http.StatusFound)
		return
	}
	if !s.returnToAllowed(returnTo) {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "oauth_return_to_not_allowed", "OAuth return URL is not allowed")
		return
	}
	codeChallenge := strings.TrimSpace(r.URL.Query().Get("code_challenge"))
	codeChallengeMethod := strings.TrimSpace(r.URL.Query().Get("code_challenge_method"))
	if isCustomSchemeURL(returnTo) && ticketAction(action) {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "oauth_return_to_not_allowed", "Custom-scheme callbacks are not allowed for this action")
		return
	}
	if isCustomSchemeURL(returnTo) && codeChallenge == "" {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "oauth_pkce_required", "PKCE S256 code_challenge is required for custom-scheme callbacks")
		return
	}
	if codeChallenge != "" {
		if codeChallengeMethod != "S256" || !isValidS256CodeChallenge(codeChallenge) {
			writeError(w, http.StatusBadRequest, "invalid_request_error", "oauth_pkce_invalid", "code_challenge must be a 43-character base64url S256 digest with code_challenge_method=S256")
			return
		}
	} else if codeChallengeMethod != "" {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "oauth_pkce_invalid", "code_challenge_method requires code_challenge")
		return
	}
	state, err := auth.StateToken()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "server_error", "state_generation_failed", "Could not start OAuth flow")
		return
	}
	sessionID, err := auth.StateToken()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "server_error", "session_generation_failed", "Could not start OAuth flow")
		return
	}
	now := s.now()
	oauthState := storage.OAuthState{
		StateHash: auth.StateHash(state), SessionID: sessionID, RedirectURI: redirectURI,
		ReturnTo: returnTo, ClientIP: s.clientIP(r), Action: action, CreatedAt: now, ExpiresAt: auth.OAuthStateExpiry(now),
	}
	if pkceStore, ok := s.store.(oauthPKCEStore); ok {
		err = pkceStore.StoreOAuthStatePKCE(r.Context(), oauthState, s.cfg.Auth.OAuth.StateMaxPerIP, now, codeChallenge)
	} else if codeChallenge != "" {
		writeError(w, http.StatusInternalServerError, "server_error", "oauth_state_store_failed", "Could not store PKCE challenge")
		return
	} else {
		err = s.store.StoreOAuthStateWithCap(r.Context(), oauthState, s.cfg.Auth.OAuth.StateMaxPerIP, now)
	}
	if err != nil {
		if errors.Is(err, storage.ErrOAuthStateCap) {
			writeError(w, http.StatusTooManyRequests, "rate_limit_exceeded", "oauth_state_rate_limited", "OAuth start limit exceeded")
			return
		}
		writeError(w, http.StatusInternalServerError, "server_error", "oauth_state_store_failed", "Could not start OAuth flow")
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name: flow.cookieName, Value: sessionID, Path: flow.cookiePath, HttpOnly: true,
		SameSite: http.SameSiteLaxMode, Secure: s.secureCookies(), MaxAge: 600,
	})
	http.Redirect(w, r, flow.authURLFn(redirectURI, state), http.StatusFound)
}

func (s *Server) handleOAuthCallback(flow oauthFlowConfig, w http.ResponseWriter, r *http.Request) {
	if !flow.enabled {
		http.Error(w, "oauth_disabled", http.StatusServiceUnavailable)
		return
	}
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	state := r.URL.Query().Get("state")
	code := r.URL.Query().Get("code")
	cookie, err := r.Cookie(flow.cookieName)
	if err != nil || state == "" || code == "" {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "oauth_state_invalid", "OAuth state is invalid")
		return
	}
	// ConsumeOAuthState atomically reads + marks-consumed the state row, and
	// returns the action bound to it at /auth/<provider>/start time. Action lives
	// in the state row exactly so it is single-use and impossible to leak
	// across browser tabs, stale cookies, or early callback failures.
	var redirectURI, action, returnTo, codeChallenge string
	if pkceStore, ok := s.store.(oauthPKCEStore); ok {
		redirectURI, action, returnTo, codeChallenge, err = pkceStore.ConsumeOAuthStatePKCE(r.Context(), auth.StateHash(state), cookie.Value, s.now())
	} else {
		redirectURI, action, returnTo, err = s.store.ConsumeOAuthState(r.Context(), auth.StateHash(state), cookie.Value, s.now())
	}
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "oauth_state_invalid", "OAuth state is invalid")
		return
	}
	if !s.callbackAllowedFor(flow.provider, redirectURI) {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "oauth_callback_not_allowed", "OAuth callback URL is not allowed")
		return
	}
	if !s.returnToAllowed(returnTo) {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "oauth_return_to_not_allowed", "OAuth return URL is not allowed")
		return
	}
	if isCustomSchemeURL(returnTo) && (ticketAction(action) || codeChallenge == "") {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "oauth_pkce_required", "PKCE S256 code_challenge is required for custom-scheme callbacks")
		return
	}
	if !flow.actionAllowed(action) {
		s.redirectOAuthReturn(w, r, returnTo, "oauth_action_unknown")
		return
	}
	if flow.providerImpl == nil {
		s.redirectOAuthReturn(w, r, returnTo, "oauth_exchange_failed")
		return
	}
	identity, err := flow.providerImpl.Exchange(r.Context(), code, redirectURI)
	if errors.Is(err, auth.ErrForbiddenScope) || (err == nil && !flow.scopesValidFn(identity.Scopes)) {
		_ = s.store.InsertAuditEvent(r.Context(), storage.AuditEvent{
			EventID: mustID("audit"), RequestID: requestID(r), Actor: flow.auditActor, Type: "oauth_scope_rejected",
			Payload: fmt.Sprintf(`{"scopes":%q}`, strings.Join(identity.Scopes, " ")), CreatedAt: s.now(),
		})
		s.redirectOAuthReturn(w, r, returnTo, "oauth_scope_forbidden")
		return
	}
	if err != nil || strings.TrimSpace(identity.ProviderUserID) == "" {
		s.redirectOAuthReturn(w, r, returnTo, "oauth_exchange_failed")
		return
	}

	// From here on return_to is allowlisted, so every failure sends the
	// browser back to the console with ?error=<code> rather than stranding
	// it on a JSON error page on the API host.
	issueKey := false
	keyAction := ""
	isNewAccount := false
	account, err := s.store.LookupAccountByIdentity(r.Context(), flow.provider, identity.ProviderUserID)
	if action == oauthActionDeleteAccount {
		s.finishDeletionSignIn(w, r, returnTo, account, err)
		return
	}
	if err == nil && account.Status == "blocked" {
		// Its keys cannot be used, and a deletion may be waiting on a dispute.
		s.redirectOAuthReturn(w, r, returnTo, "account_blocked")
		return
	}
	if errors.Is(err, storage.ErrNotFound) {
		if (flow.provider == "google" || flow.provider == "github") && auth.DeliverableEmail(identity.Email) {
			if vs, ok := s.store.(verifiedAuthStore); ok {
				ip, now := s.clientIP(r), s.now().UTC()
				q := s.policy().Quotas
				var caps []storage.IssuanceCap
				var rail string
				if flow.provider == "github" {
					rail = signupRailGitHub
					caps = []storage.IssuanceCap{
						{Surface: storage.SignupSurfaceGitHubGlobal, Key: "all", Limit: q.GitHubSignupGlobalPerDay},
						{Surface: storage.SignupSurfaceGitHub, Key: signupIPKey(ip), Limit: q.GitHubSignupAccountsPerIPPerDay},
						{Surface: storage.SignupSurfaceGitHubSubnet, Key: signupSubnetKey(ip), Limit: q.GitHubSignupAccountsPerSubnetPerDay},
					}
				} else {
					rail = signupRailGoogle
					caps = []storage.IssuanceCap{
						{Surface: storage.SignupSurfaceGoogleGlobal, Key: "all", Limit: q.GoogleSignupGlobalPerDay},
						{Surface: storage.SignupSurfaceGoogle, Key: signupIPKey(ip), Limit: q.GoogleSignupAccountsPerIPPerDay},
						{Surface: storage.SignupSurfaceGoogleSubnet, Key: signupSubnetKey(ip), Limit: q.GoogleSignupAccountsPerSubnetPerDay},
					}
				}
				var providerCreatedAt *time.Time
				if !identity.ProviderCreatedAt.IsZero() {
					t := identity.ProviderCreatedAt.UTC()
					providerCreatedAt = &t
				}
				res, verr := vs.ResolveOrCreateVerifiedAccount(r.Context(), sqlite.VerifiedAccountRequest{
					Provider:          flow.provider,
					ProviderUserID:    identity.ProviderUserID,
					Email:             identity.Email,
					ProviderCreatedAt: providerCreatedAt,
					LinkByEmail:       true,
					AccountID:         mustID("acct"),
					SignupEventID:     mustID("signup"),
					ClientIP:          ip,
					WindowStart:       now.Add(-24 * time.Hour),
					Caps:              caps,
					Now:               now,
				})
				switch {
				case verr == nil:
					account = res.Account
					issueKey = res.IsNewAccount || res.LinkedExisting || action == "mint"
					isNewAccount = res.IsNewAccount
					if !res.IsNewAccount && action == "mint" {
						keyAction = "mint"
					}
					if res.LinkedExisting {
						_ = s.store.InsertAuditEvent(r.Context(), storage.AuditEvent{
							EventID: mustID("audit"), RequestID: requestID(r), AccountID: res.Account.AccountID, Actor: flow.auditActor,
							Type: "account_linked_via_verified_email", Payload: fmt.Sprintf(`{"provider":%q}`, flow.provider), CreatedAt: now,
						})
					}
				case errors.Is(verr, storage.ErrQuotaExceeded):
					s.redirectOAuthReturn(w, r, returnTo, "capacity_signup_closed")
					return
				case errors.Is(verr, storage.ErrRateLimit):
					s.signupDenials.record(rail, now)
					s.redirectOAuthReturn(w, r, returnTo, "signup_rate_limited")
					return
				case errors.Is(verr, storage.ErrAccountInactive):
					s.redirectOAuthReturn(w, r, returnTo, "account_inactive")
					return
				case errors.Is(verr, storage.ErrAccountLinkAmbiguous):
					s.redirectOAuthReturn(w, r, returnTo, "account_link_ambiguous")
					return
				default:
					s.redirectOAuthReturn(w, r, returnTo, "account_create_failed")
					return
				}
			}
		}
		if account.AccountID == "" {
			var ref *signupRefusal
			account, ref = s.createSignupAccount(r.Context(), r, flow.provider, identity)
			if ref != nil {
				s.redirectOAuthReturn(w, r, returnTo, ref.code)
				return
			}
			issueKey = true
			isNewAccount = true
		}
	} else if err != nil {
		s.redirectOAuthReturn(w, r, returnTo, "account_lookup_failed")
		return
	} else {
		// Returning OAuth user: fill a missing verified email (#208).
		s.backfillIdentityEmail(r.Context(), flow.provider, identity)
		if action == "mint" {
			issueKey = true
			keyAction = "mint"
		}
	}
	if _, err := s.applySignInHold(r.Context(), account.AccountID, flow.provider, identity.ProviderUserID, identity.Email); err != nil {
		s.redirectOAuthReturn(w, r, returnTo, "account_lookup_failed")
		return
	}
	// The seller bind ticket rides in the URL fragment, which browsers never
	// send to a server, so it stays out of access logs.
	// Google accounts require a verified deliverable email (email_verified: true)
	// before gaining seller scope or a seller_bind ticket (SPEC-056 v0.4.19).
	googleUnverified := flow.provider == "google" && !auth.DeliverableEmail(identity.Email)
	var extra, fragment url.Values
	if flow.allowSeller && action == oauthActionSellerBind && !isCustomSchemeURL(returnTo) {
		var ticket, code string
		if googleUnverified {
			code = "seller_console_auth_required"
		} else {
			ticket, code = s.issueSellerBindTicket(r, account.AccountID)
		}
		switch {
		case code != "" && !issueKey:
			s.redirectOAuthReturn(w, r, returnTo, code)
			return
		case code != "": // a new account still gets its first key
			extra = url.Values{"seller_bind_error": {code}}
		default:
			fragment = url.Values{"seller_bind": {ticket}}
		}
		if !issueKey {
			if err := redirectWithParams(w, r, returnTo, nil, fragment); err != nil {
				s.redirectOAuthReturn(w, r, returnTo, "handoff_failed")
			}
			return
		}
	}
	if !issueKey {
		s.redirectOAuthReturn(w, r, returnTo, "no_key")
		return
	}
	if flow.allowSeller && action != oauthActionSellerBind && !googleUnverified {
		fragment = s.optionalSellerBindFragment(r, returnTo, account.AccountID)
	}
	// The key is created when the console exchanges the handoff, so a failure
	// here leaves no key behind.
	if err := s.redirectOAuthHandoff(r.Context(), w, r, returnTo, account.AccountID, keyAction, isNewAccount, codeChallenge, extra, fragment); err != nil {
		s.redirectOAuthReturn(w, r, returnTo, "handoff_failed")
	}
}

type accountEmailStore interface {
	PrimaryAccountEmail(ctx context.Context, accountID string) (string, error)
}

func (s *Server) handleHandoffExchange(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	setNoStoreHeaders(w.Header())
	var req struct {
		Handoff      string `json:"handoff"`
		CodeVerifier string `json:"code_verifier"`
		Ref          string `json:"ref"`
		FirstClickAt string `json:"first_click_at"`
		ClientName   string `json:"client_name"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
		drainIfMaxBytesExceeded(w, r, err, 1<<20+1)
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_handoff", "Handoff token is invalid")
		return
	}
	req.Handoff = strings.TrimSpace(req.Handoff)
	req.CodeVerifier = strings.TrimSpace(req.CodeVerifier)
	if req.Handoff == "" {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_handoff", "Handoff token is invalid")
		return
	}
	apiKey, key, err := s.signInKeyMinter(req.ClientName)("")
	if err != nil {
		writeError(w, http.StatusInternalServerError, "server_error", "api_key_issuance_failed", "Could not issue API key")
		return
	}
	var handoff storage.OAuthHandoff
	if pkceStore, ok := s.store.(oauthPKCEStore); ok {
		handoff, err = pkceStore.ConsumeOAuthHandoffPKCE(r.Context(), auth.StateHash(req.Handoff), key, s.now(), req.CodeVerifier)
	} else if req.CodeVerifier != "" {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_handoff", "Handoff token is invalid")
		return
	} else {
		handoff, err = s.store.ConsumeOAuthHandoff(r.Context(), auth.StateHash(req.Handoff), key, s.now())
	}
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_handoff", "Handoff token is invalid")
		return
	}
	if handoff.Action == "mint" {
		s.recordOAuthKeyMint(r, handoff.AccountID, key)
	}
	// Record the verified GitHub/Google link on the coordinator now, so an
	// operator grant works for a brand-new account before it opens Billing.
	s.syncAccountIdentityAsync(handoff.AccountID, true)
	if strings.TrimSpace(req.Ref) != "" {
		s.attributeReferralBestEffort(r.Context(), handoff.AccountID, req.Ref, req.FirstClickAt, "oauth_handoff")
	}
	resp := map[string]any{
		"api_key":        apiKey,
		"key_id":         key.KeyID,
		"key_prefix":     key.KeyHashPrefix,
		"is_new_account": handoff.IsNewAccount,
	}
	if es, ok := s.store.(accountEmailStore); ok {
		if email, err := es.PrimaryAccountEmail(r.Context(), handoff.AccountID); err == nil && email != "" {
			resp["email"] = email
		}
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) recordOAuthKeyMint(r *http.Request, accountID string, key storage.APIKey) {
	_ = s.store.InsertAuditEvent(r.Context(), storage.AuditEvent{
		EventID: mustID("audit"), RequestID: requestID(r), Actor: accountID,
		Type: "api_key_minted_via_oauth",
		Payload: fmt.Sprintf(`{"action":"mint","key_id":%q,"key_prefix":%q}`,
			key.KeyID, key.KeyHashPrefix),
		CreatedAt: s.now(),
	})
}

// signupRefusal is a sign-up refusal not yet written, so the GitHub callback
// can send the browser back to the console with the code instead of leaving it
// on a JSON error page.
type signupRefusal struct {
	status        int
	errType, code string
	message       string
	err           error
}

func (r *signupRefusal) write(w http.ResponseWriter) {
	writeError(w, r.status, r.errType, r.code, r.message)
}

// checkSignup applies the capacity stop, then reserves one slot in every cap
// of a sign-up rail, all or nothing: a refusal spends no slot. rail names the
// rail for the signup_rate_limited counts.
func (s *Server) checkSignup(ctx context.Context, rail string, caps []storage.IssuanceCap, now time.Time) *signupRefusal {
	tier, err := s.store.GetCapacityTier(ctx)
	if err != nil {
		return &signupRefusal{http.StatusInternalServerError, "server_error", "capacity_tier_load_failed", "Could not check capacity state", err}
	}
	if tier.Tier >= 1 {
		return capacityClosedRefusal()
	}
	window := now.Add(-24 * time.Hour)
	if len(caps) == 1 {
		err = s.store.ReservePublicIssuance(ctx, storage.PublicIssuanceReservation{
			Surface: caps[0].Surface, ClientIP: caps[0].Key, WindowStart: window, Limit: caps[0].Limit, CreatedAt: now,
		})
	} else {
		err = s.store.ReserveSignupIssuance(ctx, window, now, caps)
	}
	if err != nil {
		if errors.Is(err, storage.ErrRateLimit) {
			s.signupDenials.record(rail, now)
			return &signupRefusal{http.StatusTooManyRequests, "rate_limit_exceeded", "signup_rate_limited", "Signup limit exceeded", err}
		}
		return &signupRefusal{http.StatusInternalServerError, "server_error", "signup_limit_check_failed", "Could not check signup limit", err}
	}
	return nil
}

func capacityClosedRefusal() *signupRefusal {
	return &signupRefusal{http.StatusServiceUnavailable, "service_unavailable", "capacity_signup_closed", "Signup is closed while capacity catches up. Existing keys continue to work.", storage.ErrQuotaExceeded}
}

// admitSignup is checkSignup on the shared per-IP bucket (keyless prepaid
// accounts), writing the refusal.
func (s *Server) admitSignup(w http.ResponseWriter, ctx context.Context, ip string, now time.Time) error {
	caps := []storage.IssuanceCap{{Surface: storage.SignupSurfaceShared, Key: signupIPKey(ip), Limit: s.policy().Quotas.SignupAccountsPerIPPerDay}}
	if ref := s.checkSignup(ctx, signupRailPrepaid, caps, now); ref != nil {
		ref.write(w)
		return ref.err
	}
	return nil
}

type atomicSignupStore interface {
	CreateSignupAccount(ctx context.Context, account storage.Account, identity storage.AccountIdentity, event storage.SignupEvent) error
}

// cappedSignupStore checks the capacity tier and the rail's caps, creates the
// account and writes the cap rows in one transaction, so a refused or failed
// signup spends no slot.
type cappedSignupStore interface {
	CreateSignupAccountCapped(ctx context.Context, windowStart time.Time, caps []storage.IssuanceCap, account storage.Account, identity storage.AccountIdentity, event storage.SignupEvent) error
}

// createSignupAccount creates an OAuth account against the provider rail's
// global, per-IP and per-subnet caps. It writes nothing to w; the caller turns a refusal into a
// redirect back to the console.
func (s *Server) createSignupAccount(ctx context.Context, r *http.Request, provider string, identity auth.OAuthIdentity) (storage.Account, *signupRefusal) {
	ip, now := s.clientIP(r), s.now()
	q := s.policy().Quotas
	var rail string
	var caps []storage.IssuanceCap
	switch provider {
	case "github":
		rail = signupRailGitHub
		caps = []storage.IssuanceCap{
			{Surface: storage.SignupSurfaceGitHubGlobal, Key: "all", Limit: q.GitHubSignupGlobalPerDay},
			{Surface: storage.SignupSurfaceGitHub, Key: signupIPKey(ip), Limit: q.GitHubSignupAccountsPerIPPerDay},
			{Surface: storage.SignupSurfaceGitHubSubnet, Key: signupSubnetKey(ip), Limit: q.GitHubSignupAccountsPerSubnetPerDay},
		}
	case "google":
		rail = signupRailGoogle
		caps = []storage.IssuanceCap{
			{Surface: storage.SignupSurfaceGoogleGlobal, Key: "all", Limit: q.GoogleSignupGlobalPerDay},
			{Surface: storage.SignupSurfaceGoogle, Key: signupIPKey(ip), Limit: q.GoogleSignupAccountsPerIPPerDay},
			{Surface: storage.SignupSurfaceGoogleSubnet, Key: signupSubnetKey(ip), Limit: q.GoogleSignupAccountsPerSubnetPerDay},
		}
	default:
		return storage.Account{}, &signupRefusal{http.StatusInternalServerError, "server_error", "oauth_provider_unknown", "Unknown OAuth provider", nil}
	}
	capped, isCapped := s.store.(cappedSignupStore)
	if isCapped {
		// Fail fast on a closed capacity tier; the store re-reads it inside
		// the transaction.
		tier, err := s.store.GetCapacityTier(ctx)
		if err != nil {
			return storage.Account{}, &signupRefusal{http.StatusInternalServerError, "server_error", "capacity_tier_load_failed", "Could not check capacity state", err}
		}
		if tier.Tier >= 1 {
			return storage.Account{}, capacityClosedRefusal()
		}
	} else if ref := s.checkSignup(ctx, rail, caps, now); ref != nil {
		return storage.Account{}, ref
	}
	accountID := mustID("acct")
	account := storage.Account{AccountID: accountID, Status: "active", QuotaClass: "default", ConcurrencyClass: "default", CreatedAt: now}
	var providerCreatedAt *time.Time
	if !identity.ProviderCreatedAt.IsZero() {
		t := identity.ProviderCreatedAt.UTC()
		providerCreatedAt = &t
	}
	acctIdentity := storage.AccountIdentity{
		AccountID: accountID, Provider: provider, ProviderUserID: identity.ProviderUserID, Email: identity.Email, CreatedAt: now, ProviderCreatedAt: providerCreatedAt,
	}
	signupEvent := storage.SignupEvent{
		EventID: mustID("signup"), AccountID: accountID, ClientIP: ip, Provider: provider, CreatedAt: now,
	}
	createFailed := func(code, msg string, err error) *signupRefusal {
		return &signupRefusal{http.StatusInternalServerError, "server_error", code, msg, err}
	}
	if isCapped {
		err := capped.CreateSignupAccountCapped(ctx, now.Add(-24*time.Hour), caps, account, acctIdentity, signupEvent)
		switch {
		case err == nil:
			return account, nil
		case errors.Is(err, storage.ErrQuotaExceeded):
			return storage.Account{}, capacityClosedRefusal()
		case errors.Is(err, storage.ErrRateLimit):
			s.signupDenials.record(rail, now)
			return storage.Account{}, &signupRefusal{http.StatusTooManyRequests, "rate_limit_exceeded", "signup_rate_limited", "Signup limit exceeded", err}
		default:
			return storage.Account{}, createFailed("account_create_failed", "Could not create account", err)
		}
	}
	if atomicStore, ok := s.store.(atomicSignupStore); ok {
		if err := atomicStore.CreateSignupAccount(ctx, account, acctIdentity, signupEvent); err != nil {
			return storage.Account{}, createFailed("account_create_failed", "Could not create account", err)
		}
		return account, nil
	}
	if err := s.store.CreateAccount(ctx, account); err != nil {
		return storage.Account{}, createFailed("account_create_failed", "Could not create account", err)
	}
	if err := s.store.AddAccountIdentity(ctx, acctIdentity); err != nil {
		return storage.Account{}, createFailed("identity_create_failed", "Could not create identity", err)
	}
	if err := s.store.RecordSignupEvent(ctx, signupEvent); err != nil {
		return storage.Account{}, createFailed("signup_event_failed", "Could not record signup", err)
	}
	return account, nil
}

func (s *Server) handleDemoSession(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	if s.demoPaused() {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "demo_paused", "Demo access is paused while capacity catches up. API keys continue to work.")
		return
	}
	ip := s.clientIP(r)
	now := s.now()
	if err := s.store.ReservePublicIssuance(r.Context(), storage.PublicIssuanceReservation{
		Surface: "demo_session", ClientIP: ip, WindowStart: now.Add(-time.Hour), Limit: s.policy().Quotas.DemoSessionsPerIPPerHour, CreatedAt: now,
	}); err != nil {
		if errors.Is(err, storage.ErrRateLimit) {
			writeError(w, http.StatusTooManyRequests, "rate_limit_exceeded", "demo_session_rate_limited", "Demo session limit exceeded")
			return
		}
		writeError(w, http.StatusInternalServerError, "server_error", "demo_session_check_failed", "Could not check demo session limit")
		return
	}
	token, cookieVal, expires, err := s.demoMgr.IssueWithCookie(ip, now, 24*time.Hour)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "server_error", "demo_token_issuance_failed", "Could not issue demo token")
		return
	}
	if err := s.store.RecordDemoSessionEvent(r.Context(), storage.DemoSessionEvent{EventID: mustID("demo"), ClientIP: ip, CreatedAt: now}); err != nil {
		writeError(w, http.StatusInternalServerError, "server_error", "demo_session_record_failed", "Could not record demo session")
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name:     auth.DemoCookieName,
		Value:    cookieVal,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   s.secureCookies(),
		MaxAge:   int((24 * time.Hour).Seconds()),
	})
	setNoStoreHeaders(w.Header())
	writeJSON(w, http.StatusCreated, map[string]any{"demo_token": token, "expires_at": expires.Format(time.RFC3339)})
}

func (s *Server) handleAPIKeys(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	if gatedRequest(r.Context()) || auth.IsGatedKey(bearerTokenOf(r)) {
		writeGatedKeyForbidden(w, "This key cannot be rotated; sign in again for a new one")
		return
	}
	if isResellerChildRequest(r.Context()) || auth.IsResellerChildKey(bearerTokenOf(r)) {
		writeChildKeyForbidden(w, "Child keys cannot be rotated")
		return
	}
	if isResellerProvisioningRequest(r.Context()) || auth.IsResellerProvisioningKey(bearerTokenOf(r)) {
		writeProvisioningKeyForbidden(w, "Provisioning keys cannot be rotated")
		return
	}
	validation, ok := s.requireBearer(w, r)
	if !ok {
		return
	}
	// SPEC-052-R006: a rotation would leave the new key without the old
	// key's budget, so a key with a budget is not rotated.
	unlock, locked := lockKeyManagement(r.Context(), validation.AccountID)
	if !locked {
		writeKeyBudgetsUnavailable(w)
		return
	}
	defer unlock()
	// A revoke may have landed while this request waited for the lock.
	if keys, err := s.store.ListAPIKeys(r.Context(), validation.AccountID); err != nil {
		writeError(w, http.StatusInternalServerError, "server_error", "api_keys_unavailable", "Could not list API keys")
		return
	} else if !accountHasActiveKey(keys, validation.KeyID) {
		writeError(w, http.StatusForbidden, "permission_error", "api_key_revoked", "API key revoked")
		return
	}
	if blocked, err := s.keyRotationBlocked(r.Context(), validation.AccountID, validation.KeyID, requestID(r)); err != nil {
		writeKeyBudgetsUnavailable(w)
		return
	} else if blocked {
		writeError(w, http.StatusConflict, "invalid_request_error", "key_budget_rotation_blocked", "This API key has a spending budget; remove the budget before rotating the key")
		return
	}
	fullKey, key, err := s.keyMgr.Generate(validation.AccountID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "server_error", "api_key_issuance_failed", "Could not issue API key")
		return
	}
	if err := s.store.RotateAPIKey(r.Context(), validation.KeyID, validation.AccountID, key, "account", requestID(r)); errors.Is(err, storage.ErrNotFound) {
		writeError(w, http.StatusForbidden, "permission_error", "api_key_revoked", "API key revoked")
		return
	} else if err != nil {
		writeError(w, http.StatusInternalServerError, "server_error", "api_key_rotation_failed", "Could not rotate API key")
		return
	}
	setNoStoreHeaders(w.Header())
	writeJSON(w, http.StatusCreated, map[string]any{"api_key": fullKey, "key_id": key.KeyID, "key_prefix": key.KeyHashPrefix})
}

func (s *Server) handleAPIKeyAction(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	keyID := strings.TrimPrefix(r.URL.Path, "/auth/api-keys/")
	keyID = strings.TrimSuffix(keyID, "/revoke")
	if keyID == "" || !strings.HasSuffix(r.URL.Path, "/revoke") {
		writeError(w, http.StatusNotFound, "invalid_request_error", "not_found", "Not found")
		return
	}
	validation, meta, ok := s.requireBearerWithMeta(w, r)
	if !ok {
		return
	}
	// A gated key revokes only itself: refused before any lock or lookup.
	if keyID != validation.KeyID && (gatedRequest(r.Context()) || auth.IsGatedKey(bearerTokenOf(r))) {
		writeGatedKeyForbidden(w, "This key can only revoke itself")
		return
	}
	if meta.KeyKind == storage.KeyKindResellerChild || isResellerChildRequest(r.Context()) || auth.IsResellerChildKey(bearerTokenOf(r)) {
		writeChildKeyForbidden(w, "Child keys cannot revoke keys")
		return
	}
	if meta.KeyKind == storage.KeyKindResellerProvisioning || isResellerProvisioningRequest(r.Context()) || auth.IsResellerProvisioningKey(bearerTokenOf(r)) {
		writeProvisioningKeyForbidden(w, "Provisioning keys must revoke child keys via POST /v1/keys/{id}/revoke")
		return
	}
	unlock, locked := lockKeyManagement(r.Context(), validation.AccountID)
	if !locked {
		writeKeyBudgetsUnavailable(w)
		return
	}
	defer unlock()
	if keyID != validation.KeyID {
		// A revoke may have landed while this request waited for the lock.
		if keys, err := s.store.ListAPIKeys(r.Context(), validation.AccountID); err != nil {
			writeError(w, http.StatusInternalServerError, "server_error", "api_keys_unavailable", "Could not list API keys")
			return
		} else if !accountHasActiveKey(keys, validation.KeyID) {
			writeError(w, http.StatusForbidden, "permission_error", "api_key_revoked", "API key revoked")
			return
		}
		if locked, err := s.keyRevokeLocked(r.Context(), validation.AccountID, validation.KeyID, requestID(r)); err != nil {
			writeKeyBudgetsUnavailable(w)
			return
		} else if locked {
			writeKeyBudgetLocked(w)
			return
		}
	}
	if err := s.store.RevokeAPIKeyForAccount(r.Context(), validation.AccountID, keyID, "account", requestID(r)); err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			writeError(w, http.StatusNotFound, "invalid_request_error", "api_key_not_found", "API key not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "server_error", "api_key_revoke_failed", "Could not revoke API key")
		return
	}
	// revoked_current is derived from exact key IDs after a successful
	// account-scoped revoke. It is a non-secret boolean so a console can
	// drop the local bearer before any follow-up authenticated refresh.
	setNoStoreHeaders(w.Header())
	writeJSON(w, http.StatusOK, map[string]any{
		"status":          "revoked",
		"key_id":          keyID,
		"revoked_current": keyID == validation.KeyID,
	})
}

func (s *Server) callbackAllowed(callback string) bool {
	for _, allowed := range s.cfg.Auth.OAuth.CallbackAllowlist {
		if callback == allowed {
			return true
		}
	}
	return false
}

func (s *Server) defaultCallbackFor(provider, callbackPath string) string {
	for _, allowed := range s.cfg.Auth.OAuth.CallbackAllowlist {
		if u, err := url.Parse(allowed); err == nil && u.Path == callbackPath {
			return allowed
		}
	}
	if provider == "google" {
		return ""
	}
	if len(s.cfg.Auth.OAuth.CallbackAllowlist) > 0 {
		return s.cfg.Auth.OAuth.CallbackAllowlist[0]
	}
	return ""
}

func (s *Server) callbackAllowedFor(provider, callback string) bool {
	if !s.callbackAllowed(callback) {
		return false
	}
	u, err := url.Parse(callback)
	if err != nil {
		return false
	}
	if provider == "google" {
		return u.Path == "/auth/google/callback"
	}
	return u.Path != "/auth/google/callback"
}

func (s *Server) redirectOAuthHandoff(ctx context.Context, w http.ResponseWriter, r *http.Request, returnTo, accountID, action string, isNewAccount bool, codeChallenge string, extra, fragment url.Values) error {
	token, err := auth.StateToken()
	if err != nil {
		return err
	}
	now := s.now()
	handoff := storage.OAuthHandoff{
		TokenHash:    auth.StateHash(token),
		AccountID:    accountID,
		Action:       action,
		IsNewAccount: isNewAccount,
		CreatedAt:    now,
		ExpiresAt:    now.Add(5 * time.Minute),
	}
	if pkceStore, ok := s.store.(oauthPKCEStore); ok {
		err = pkceStore.StoreOAuthHandoffPKCE(ctx, handoff, codeChallenge)
	} else {
		err = s.store.StoreOAuthHandoff(ctx, handoff)
	}
	if err != nil {
		return err
	}
	params := url.Values{"handoff": {token}}
	for k, v := range extra {
		params[k] = v
	}
	return redirectWithParams(w, r, returnTo, params, fragment)
}

// oauthReturnParams are the values only the callback may put on return_to;
// a caller-supplied return_to never carries them through.
var oauthReturnParams = []string{"handoff", "seller_bind", "seller_bind_error", "delete_ticket", "error"}

// returnTarget parses an allowlisted return_to and drops any preset
// oauthReturnParams from its query and fragment.
func returnTarget(returnTo string) (*url.URL, url.Values, error) {
	target, err := url.Parse(returnTo)
	if err != nil {
		return nil, nil, err
	}
	values := target.Query()
	for _, k := range oauthReturnParams {
		values.Del(k)
	}
	// A preset fragment carrying a callback-owned param is dropped whole;
	// any other fragment (e.g. hash routing) is kept byte for byte.
	if frag, err := url.ParseQuery(target.EscapedFragment()); err == nil {
		for _, k := range oauthReturnParams {
			if frag.Has(k) {
				target.Fragment, target.RawFragment = "", ""
				break
			}
		}
	}
	return target, values, nil
}

// redirectWithParams sends the browser to the allowlisted returnTo with
// one-time secrets: the handoff as a query param, the seller bind ticket in
// the fragment.
func redirectWithParams(w http.ResponseWriter, r *http.Request, returnTo string, params, fragment url.Values) error {
	target, values, err := returnTarget(returnTo)
	if err != nil {
		return err
	}
	for k, v := range params {
		values[k] = v
	}
	target.RawQuery = values.Encode()
	if len(fragment) > 0 {
		target.Fragment, target.RawFragment = fragment.Encode(), ""
	}
	// The raw handoff token rides in the redirect URL as a query param, so it
	// lands in nginx access logs and browser history. Suppress the outbound
	// referrer from the Malibu callback page so the token does not leak to
	// third parties Malibu subsequently fetches, and mark the redirect
	// response as no-store so intermediary proxies do not cache the URL.
	w.Header().Set("Referrer-Policy", "no-referrer")
	setNoStoreHeaders(w.Header())
	http.Redirect(w, r, target.String(), http.StatusFound)
	return nil
}

func (s *Server) redirectOAuthReturn(w http.ResponseWriter, r *http.Request, returnTo, errCode string) {
	target, values, err := returnTarget(returnTo)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "oauth_return_to_not_allowed", "OAuth return URL is not allowed")
		return
	}
	values.Set("error", errCode)
	target.RawQuery = values.Encode()
	w.Header().Set("Referrer-Policy", "no-referrer")
	setNoStoreHeaders(w.Header())
	http.Redirect(w, r, target.String(), http.StatusFound)
}

// returnToAllowed matches a caller-supplied return_to URL against the
// allowlist. Scheme and Host match case-insensitively. Path semantics:
//
//   - Reject any target whose Path contains a "." or ".." segment (before
//     or after URL-decoding), so `/console/auth/callback.html/../admin`
//     cannot smuggle a token onto an unintended route on the same host.
//   - Allowlist path "" or "/" matches any target path on that host.
//   - Allowlist path with a trailing "/" is an explicit directory prefix
//     match; the target path must have the allowlist path as a prefix.
//   - Any other allowlist path requires an exact match — so
//     `/console/auth/callback.html` does NOT accept
//     `/console/auth/callback.htmlx` or
//     `/console/auth/callback.html/other`.
func (s *Server) returnToAllowed(returnTo string) bool {
	target, err := url.Parse(returnTo)
	if err != nil || target.Scheme == "" || target.Host == "" || target.User != nil {
		return false
	}
	if hasDotSegment(target.Path) || hasDotSegment(target.EscapedPath()) {
		return false
	}
	if isCustomSchemeURL(returnTo) && strings.Contains(returnTo, "\\") {
		return false
	}
	for _, allowed := range s.cfg.Auth.OAuth.ReturnToAllowlist {
		u, err := url.Parse(allowed)
		if err != nil || u.Scheme == "" || u.Host == "" {
			continue
		}
		if !strings.EqualFold(target.Scheme, u.Scheme) || !strings.EqualFold(target.Host, u.Host) {
			continue
		}
		switch {
		case u.Path == "" || u.Path == "/":
			return true
		case strings.HasSuffix(u.Path, "/"):
			if strings.HasPrefix(target.Path, u.Path) {
				return true
			}
		default:
			if target.Path == u.Path {
				return true
			}
		}
	}
	return false
}

func hasDotSegment(p string) bool {
	for _, seg := range strings.Split(p, "/") {
		if seg == "." || seg == ".." {
			return true
		}
		lowered := strings.ToLower(seg)
		if lowered == "%2e" || lowered == "%2e%2e" {
			return true
		}
	}
	return false
}
