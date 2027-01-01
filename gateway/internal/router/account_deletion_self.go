package router

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"html"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/augstar/macprovider-gateway/internal/auth"
	"github.com/augstar/macprovider-gateway/internal/notifications"
	"github.com/augstar/macprovider-gateway/internal/sellermarket"
	"github.com/augstar/macprovider-gateway/internal/storage"
)

// SPEC-006 §5.16 self-serve account deletion. An API key alone never deletes
// an account: the owner proves a fresh sign-in (OAuth action=delete_account, a
// wallet signature or a mailed code), which yields a single-use ticket, and
// POST /v1/account/deletion spends it. The steps after that are the ones an
// operator's deletion runs (account_deletion.go).

const (
	accountDeletionPath                = "/v1/account/deletion"
	accountDeletionWalletChallengePath = "/v1/account/deletion/wallet/challenge"
	accountDeletionWalletVerifyPath    = "/v1/account/deletion/wallet/verify"
	accountDeletionEmailStartPath      = "/v1/account/deletion/email/start"
	accountDeletionEmailVerifyPath     = "/v1/account/deletion/email/verify"

	oauthActionDeleteAccount = "delete_account"
	deletionTicketPrefix     = "madt_"
	deletionTicketBytes      = 32
	deletionTicketTTL        = 10 * time.Minute
	deletionConfirmation     = "DELETE"
	deletionAccountRPM       = 10
	deletionSelfNote         = "self-serve"
	// deletionCodesPerHour is below the sign-in limit of an address, so that a
	// stolen key cannot use up the owner's sign-in codes.
	deletionCodesPerHour = 3
	// deletionCodesPerDay keeps a stolen key from guessing codes for weeks.
	deletionCodesPerDay = 5

	// deletionBlockerNoSignIn: nothing but an API key ties the owner to the
	// account, so support has to check the request.
	deletionBlockerNoSignIn = "no_sign_in"
	// deletionBlockerOwed: support settles or writes off a debt first.
	deletionBlockerOwed = "amount_owed"
)

type selfDeletionStore interface {
	accountDeletionStore
	StoreDeletionTicket(ctx context.Context, ticketHash, accountID string, expiresAt, now time.Time) error
	CheckDeletionTicket(ctx context.Context, ticketHash, accountID string, now time.Time) error
	ConsumeWalletAuthChallenge(ctx context.Context, nonceHash []byte, now time.Time) error
	ConsumeEmailCode(ctx context.Context, codeID, canonicalEmail string, codeHash []byte, now time.Time) error
}

// selfDeletionPreview is what the owner sees before deleting.
type selfDeletionPreview struct {
	accountDeletionPreview
	AccountID string `json:"account_id"`
	// SeparateSellerAccount: the owner's wallet also has a wallet-only seller
	// account (SPEC-056), which this deletion leaves open.
	SeparateSellerAccount bool     `json:"separate_seller_account"`
	SignInMethods         []string `json:"sign_in_methods"`
	// EmailHint is the masked address a code would go to.
	EmailHint string `json:"email_hint,omitempty"`
}

func (s *Server) selfDeletionPreview(ctx context.Context, accountID, reqID string, identities []storage.AccountIdentity) (selfDeletionPreview, error) {
	p := selfDeletionPreview{AccountID: accountID, SignInMethods: []string{}}
	var err error
	if p.accountDeletionPreview, err = s.accountDeletionPreview(ctx, accountID, reqID); err != nil {
		return p, err
	}
	for _, i := range identities {
		offered := false
		switch i.Provider {
		case "github":
			offered = s.cfg.Auth.GitHubOAuthEnabled
		case "google":
			offered = s.cfg.Auth.GoogleOAuthEnabled
		case auth.WalletAuthChainEVM, auth.WalletAuthChainSolana:
			offered = true
		}
		if offered && !slices.Contains(p.SignInMethods, i.Provider) {
			p.SignInMethods = append(p.SignInMethods, i.Provider)
		}
		if i.Provider == auth.WalletAuthChainEVM {
			open, err := s.walletSellerOpen(ctx, sellermarket.SellerAccountIDForWallet(i.ProviderUserID))
			if errors.Is(err, errRetiredSeller) {
				// Only the notice is lost; a deletion still waits for the clean-up.
				slog.Error("wallet-only seller account not looked up", "error", err)
				err = nil
			}
			if err != nil {
				return p, err
			}
			p.SeparateSellerAccount = p.SeparateSellerAccount || open
		}
	}
	if email := s.deletionEmail(identities); email != "" {
		p.SignInMethods = append(p.SignInMethods, emailProviderName)
		p.EmailHint = maskEmail(email)
	}
	if len(p.SignInMethods) == 0 {
		p.Blockers = append(p.Blockers, deletionBlockerNoSignIn)
	}
	if owed, ok := parseUSDCToCredits(p.AmountOwed); !p.Closed && ok && owed > 0 {
		p.Blockers = append(p.Blockers, deletionBlockerOwed)
	}
	return p, nil
}

// walletSellerOpen reports a wallet-only seller account that is not deleted.
// Its rows stay after a deletion.
func (s *Server) walletSellerOpen(ctx context.Context, sellerID string) (bool, error) {
	known, err := s.walletSellerKnown(ctx, sellerID)
	store, ok := s.store.(accountDeletionStore)
	if err != nil || !known || !ok {
		return known, err
	}
	deletion, err := store.LookupAccountDeletion(ctx, sellerID)
	return deletion == nil, err
}

// deletionEmail is the address a deletion code goes to: that of an email or
// Apple sign-in, never one the caller names. "" when there is none or codes
// cannot be sent. Google and GitHub accounts prove themselves there.
func (s *Server) deletionEmail(identities []storage.AccountIdentity) string {
	if !s.cfg.Auth.EmailOTPAuthEnabled || s.cfg.Auth.KeyHashSecret == "" {
		return ""
	}
	if _, ok := s.resolveEmailAuthSender(); !ok {
		return ""
	}
	for _, provider := range []string{emailProviderName, appleProviderName} {
		for _, i := range identities {
			if i.Provider == provider && auth.DeliverableEmail(i.Email) && !auth.IsApplePrivateRelayAddress(i.Email) {
				return i.Email
			}
		}
	}
	return ""
}

func maskEmail(email string) string {
	local, domain, ok := strings.Cut(email, "@")
	if !ok || local == "" {
		return ""
	}
	return string([]rune(local)[:1]) + "***@" + domain
}

// admitSelfDeletion checks the method, authenticates an account key, applies
// the rate limit and decodes the body, if one is wanted.
func (s *Server) admitSelfDeletion(w http.ResponseWriter, r *http.Request, body any) (string, selfDeletionStore, bool) {
	setNoStoreHeaders(w.Header())
	if r.Method != http.MethodPost && (body != nil || r.Method != http.MethodGet) {
		w.Header().Set("Allow", http.MethodPost)
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return "", nil, false
	}
	validation, ok := s.rejectEphemeralTokensForBilling(&discardResponseWriter{hdr: http.Header{}}, r)
	if !ok {
		// Asked after the refusal, so that a deletion that revokes the key right
		// now is not taken for a revoked key.
		state, err := s.deletionOfKeyAccount(r)
		if err != nil {
			slog.Warn("account deletion state read failed", "request_id", requestID(r), "error", err)
			writeDeletionUnknown(w)
			return "", nil, false
		}
		if state != nil {
			writeAccountDeleted(w, state)
			return "", nil, false
		}
		if validation, ok = s.rejectEphemeralTokensForBilling(w, r); !ok {
			return "", nil, false
		}
	}
	// Per key, so that a stolen one cannot keep the owner from deleting.
	if d := s.programRateLimiter().allowPerMinute("acct|"+validation.AccountID+"|"+validation.KeyID+"|account_deletion", deletionAccountRPM, s.now()); !d.Admitted {
		w.Header().Set("Retry-After", strconv.Itoa(max(d.RetryAfterSeconds, 1)))
		writeError(w, http.StatusTooManyRequests, "rate_limit_error", "rate_limited", "Too many account deletion requests")
		return "", nil, false
	}
	store, ok := s.store.(selfDeletionStore)
	if !ok {
		writeDeletionUnavailable(w)
		return "", nil, false
	}
	if body != nil && !decodeWalletAuthJSON(w, r, walletAuthVerifyMaxBody, body) {
		return "", nil, false
	}
	return validation.AccountID, store, true
}

// deletionOfKeyAccount returns the started deletion of the account whose key
// the request carries. A deletion revokes the keys, so without this a repeated
// request could not tell a deleted account from a merely revoked key.
func (s *Server) deletionOfKeyAccount(r *http.Request) (*storage.AccountDeletionState, error) {
	token, ok := extractBearerToken(r.Header.Get("Authorization"))
	store, storeOK := s.store.(accountDeletionStore)
	if !ok || token == "" || !storeOK || sellermarket.IsSellerAPIKey(token) || strings.HasPrefix(token, walletSessionBearerPrefix) {
		return nil, nil
	}
	v, err := s.keyMgr.Validate(r.Context(), s.readStore(), token)
	if errors.Is(err, storage.ErrNotFound) {
		return nil, nil
	}
	if err != nil || v.Active || v.AccountID == "" {
		return nil, err
	}
	return store.LookupAccountDeletion(r.Context(), v.AccountID)
}

// answerStartedDeletion answers with the state of a deletion that another
// click, tab or gateway started. It returns false, without an answer, when
// there is none: only then may a refusal say that nothing was deleted.
func answerStartedDeletion(w http.ResponseWriter, r *http.Request, store selfDeletionStore, accountID string) bool {
	state, err := store.LookupAccountDeletion(r.Context(), accountID)
	if err != nil {
		slog.Warn("account deletion state read failed", "request_id", requestID(r), "error", err)
		writeDeletionUnknown(w)
		return true
	}
	if state == nil {
		return false
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": deletionStatus(state)})
	return true
}

func writeDeletionUnknown(w http.ResponseWriter) {
	writeError(w, http.StatusServiceUnavailable, "service_unavailable", "account_deletion_unknown", "Could not check whether this account was deleted. Retry shortly")
}

func writeAccountDeleted(w http.ResponseWriter, state *storage.AccountDeletionState) {
	if deletionStatus(state) == deletionStatusNeedsSupport {
		writeError(w, http.StatusForbidden, "permission_error", "account_deletion_needs_support", "This account is closed, but support has to finish its deletion")
		return
	}
	writeError(w, http.StatusForbidden, "permission_error", "account_deleted", "This account was deleted")
}

const deletionStatusNeedsSupport = "needs_support"

// deletionStatus is what the owner is told about a started deletion.
func deletionStatus(state *storage.AccountDeletionState) string {
	switch {
	case state == nil:
		return "in_progress"
	case !state.DoneAt.IsZero():
		return "deleted"
	case state.LastStep == deletionStepBillingBlocked:
		return deletionStatusNeedsSupport
	}
	return "in_progress"
}

// handleAccountDeletion serves GET /v1/account/deletion, what the owner loses
// and what blocks the deletion, and POST, the deletion itself.
func (s *Server) handleAccountDeletion(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		s.handleSelfDeletionPreview(w, r)
	case http.MethodPost:
		s.handleSelfDeletion(w, r)
	default:
		setNoStoreHeaders(w.Header())
		w.Header().Set("Allow", "GET, POST")
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
	}
}

func (s *Server) handleSelfDeletionPreview(w http.ResponseWriter, r *http.Request) {
	accountID, store, ok := s.admitSelfDeletion(w, r, nil)
	if !ok {
		return
	}
	identities, err := store.ListAccountIdentities(r.Context(), accountID)
	if err != nil {
		writeDeletionUnavailable(w)
		return
	}
	preview, err := s.selfDeletionPreview(r.Context(), accountID, requestID(r), identities)
	if err != nil {
		slog.Warn("account deletion preview failed", "request_id", requestID(r), "error", err)
		writeDeletionUnavailable(w)
		return
	}
	writeJSON(w, http.StatusOK, preview)
}

// handleSelfDeletion serves POST /v1/account/deletion
// {"confirm":"DELETE","ticket","shown","waive_referral_earnings"}. shown is
// what the owner saw they would lose; more than that is not deleted. The last
// field is the unpaid referral amount the owner was shown and gives up.
func (s *Server) handleSelfDeletion(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Confirm               string      `json:"confirm"`
		Ticket                string      `json:"ticket"`
		WaiveReferralEarnings string      `json:"waive_referral_earnings"`
		Shown                 shownLosses `json:"shown"`
	}
	accountID, store, ok := s.admitSelfDeletion(w, r, &req)
	if !ok {
		return
	}
	if req.Confirm != deletionConfirmation {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "deletion_not_confirmed", `Set confirm to "DELETE" to delete this account for good`)
		return
	}
	ticketHash, ok := deletionTicketHash(req.Ticket)
	if !ok {
		writeDeletionSignInRequired(w)
		return
	}
	if err := store.CheckDeletionTicket(r.Context(), ticketHash, accountID, s.now()); err != nil {
		// The deletion that spent the ticket may be this owner's other click.
		if !answerStartedDeletion(w, r, store, accountID) {
			writeDeletionTicketError(w, err)
		}
		return
	}
	unlock, locked := lockKeyManagement(r.Context(), accountID)
	if !locked { // what holds the lock may be a deletion
		writeDeletionUnknown(w)
		return
	}
	// A second click or tab may have started the deletion meanwhile.
	if answerStartedDeletion(w, r, store, accountID) {
		unlock()
		return
	}
	waived, ok := s.beginSelfDeletion(w, r, store, accountID, ticketHash, req.WaiveReferralEarnings, req.Shown)
	// Release the striped key-management lock before calling coordinator/Stripe.
	unlock()
	if !ok {
		return
	}
	// The account is shut. What follows must not stop if the browser leaves.
	ctx := context.WithoutCancel(r.Context())
	s.finishAccountDeletion(ctx, store, accountID, waived, 0)
	// An unreadable state counts as in progress; the worker goes on.
	state, _ := store.LookupAccountDeletion(ctx, accountID)
	writeJSON(w, http.StatusOK, map[string]any{"status": deletionStatus(state)})
}

// shownLosses is what the preview told the owner. A missing field counts as
// nothing shown.
type shownLosses struct {
	UnspentBalance      string `json:"unspent_balance"`
	PromoCredit         string `json:"promo_credit"`
	SubscriptionActive  bool   `json:"subscription_active"`
	SubscriptionEndsUTC string `json:"subscription_ends_utc"`
}

// cover reports whether the owner loses no more than they were shown.
func (l shownLosses) cover(p accountDeletionPreview) bool {
	covered := func(now, shown string) bool {
		n, ok := parseUSDCToCredits(now)
		seen, _ := parseUSDCToCredits(shown)
		return n <= seen && (ok || now == "")
	}
	return covered(p.UnspentBalance, l.UnspentBalance) && covered(p.PromoCredit, l.PromoCredit) && l.coverPlan(p)
}

// coverPlan: a renewal since then adds paid time the owner did not see.
func (l shownLosses) coverPlan(p accountDeletionPreview) bool {
	if !p.SubscriptionActive {
		return true
	}
	if !l.SubscriptionActive || p.SubscriptionEndsUTC == "" {
		return l.SubscriptionActive
	}
	ends, err := time.Parse(time.RFC3339, p.SubscriptionEndsUTC)
	seen, seenErr := time.Parse(time.RFC3339, l.SubscriptionEndsUTC)
	return err == nil && seenErr == nil && !ends.After(seen)
}

// beginSelfDeletion refuses a blocked account and shuts any other. It has
// answered the request when it returns false. The first return value is the
// unpaid referral amount given up, or "".
func (s *Server) beginSelfDeletion(w http.ResponseWriter, r *http.Request, store selfDeletionStore, accountID, ticketHash, waive string, shown shownLosses) (string, bool) {
	identities, err := store.ListAccountIdentities(r.Context(), accountID)
	if err != nil {
		writeDeletionUnavailable(w)
		return "", false
	}
	preview, err := s.selfDeletionPreview(r.Context(), accountID, requestID(r), identities)
	if err != nil {
		slog.Warn("account deletion preview failed", "request_id", requestID(r), "error", err)
		writeDeletionUnavailable(w)
		return "", false
	}
	waived := ""
	if slices.Contains(preview.Blockers, deletionBlockerReferrals) {
		// Earnings that grew since the owner looked are not given up.
		agreed, agreedOK := parseUSDCToCredits(waive)
		unpaid, unpaidOK := parseUSDCToCredits(preview.AffiliateUnpaid)
		if agreedOK && unpaidOK && unpaid <= agreed {
			waived = preview.AffiliateUnpaid
			preview.Blockers = slices.DeleteFunc(preview.Blockers, func(b string) bool { return b == deletionBlockerReferrals })
		}
	}
	if len(preview.Blockers) > 0 {
		writeError(w, http.StatusConflict, "invalid_request_error", "account_deletion_blocked", "This account cannot be deleted yet: "+strings.Join(preview.Blockers, ", "))
		return "", false
	}
	if !shown.cover(preview.accountDeletionPreview) {
		writeError(w, http.StatusConflict, "invalid_request_error", "account_deletion_changed", "The account has more to lose than you were shown; check it again before you delete it")
		return "", false
	}
	err = store.BeginAccountDeletion(r.Context(), storage.AccountDeletionRequest{
		AccountID: accountID, Note: deletionSelfNote, WaivedEarnings: waived, TicketHash: ticketHash, SignInHashes: s.signInHashes(identities),
		RequestID: requestID(r), AuditEventID: mustID("audit"), Now: s.now(),
	})
	if err != nil && !errors.Is(err, storage.ErrAccountDeletionStarted) {
		if !errors.Is(err, storage.ErrDeletionTicketInvalid) {
			slog.Error("account deletion could not start", "request_id", requestID(r), "error", err)
		}
		// A commit whose answer was lost, or another gateway's deletion.
		if !answerStartedDeletion(w, r, store, accountID) {
			writeDeletionTicketError(w, err)
		}
		return "", false
	}
	return waived, true
}

func writeDeletionSignInRequired(w http.ResponseWriter) {
	writeError(w, http.StatusForbidden, "permission_error", "deletion_sign_in_required", "Sign in to this account again to delete it")
}

func writeDeletionTicketError(w http.ResponseWriter, err error) {
	if errors.Is(err, storage.ErrDeletionTicketInvalid) {
		writeDeletionSignInRequired(w)
		return
	}
	writeDeletionUnavailable(w)
}

func deletionTicketHash(raw string) (string, bool) {
	body, ok := strings.CutPrefix(strings.TrimSpace(raw), deletionTicketPrefix)
	if !ok || len(body) != 2*deletionTicketBytes {
		return "", false
	}
	if _, err := hex.DecodeString(body); err != nil {
		return "", false
	}
	sum := sha256.Sum256([]byte(deletionTicketPrefix + body))
	return hex.EncodeToString(sum[:]), true
}

func (s *Server) issueDeletionTicket(ctx context.Context, store selfDeletionStore, accountID string) (string, error) {
	buf := make([]byte, deletionTicketBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	raw := deletionTicketPrefix + hex.EncodeToString(buf)
	hash, _ := deletionTicketHash(raw)
	now := s.now()
	return raw, store.StoreDeletionTicket(ctx, hash, accountID, now.Add(deletionTicketTTL), now)
}

func (s *Server) writeDeletionTicket(w http.ResponseWriter, r *http.Request, store selfDeletionStore, accountID string) {
	ticket, err := s.issueDeletionTicket(r.Context(), store, accountID)
	if err != nil {
		writeDeletionUnavailable(w)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ticket": ticket, "expires_in": int(deletionTicketTTL.Seconds())})
}

// finishDeletionSignIn ends an OAuth sign-in made to delete an account. It
// never creates an account or a key: the redirect carries only the ticket, in
// the URL fragment, which browsers never send to a server.
func (s *Server) finishDeletionSignIn(w http.ResponseWriter, r *http.Request, returnTo string, account storage.Account, lookupErr error) {
	if errors.Is(lookupErr, storage.ErrNotFound) {
		s.redirectOAuthReturn(w, r, returnTo, "deletion_account_not_found")
		return
	}
	store, ok := s.store.(selfDeletionStore)
	if lookupErr != nil || !ok {
		s.redirectOAuthReturn(w, r, returnTo, "account_lookup_failed")
		return
	}
	if account.Status != "active" {
		s.redirectOAuthReturn(w, r, returnTo, "account_blocked")
		return
	}
	ticket, err := s.issueDeletionTicket(r.Context(), store, account.AccountID)
	if err == nil {
		err = redirectWithParams(w, r, returnTo, nil, url.Values{"delete_ticket": {ticket}})
	}
	if err != nil {
		slog.Error("account deletion ticket failed", "request_id", requestID(r), "error", err)
		s.redirectOAuthReturn(w, r, returnTo, "handoff_failed")
	}
}

// handleDeletionWalletChallenge returns the message the account's own wallet
// must sign. The message states the deletion and its nonce lives in a separate
// namespace, so neither a sign-in signature nor this one can stand in for the
// other.
func (s *Server) handleDeletionWalletChallenge(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Chain   string `json:"chain"`
		Address string `json:"address"`
	}
	accountID, store, ok := s.admitSelfDeletion(w, r, &req)
	if !ok {
		return
	}
	chain, address, ok := s.deletionWallet(w, r, store, accountID, req.Chain, req.Address)
	if !ok {
		return
	}
	nonce, err := auth.NewWalletAuthChallengeNonce()
	if err != nil {
		writeDeletionUnavailable(w)
		return
	}
	now := s.now().UTC()
	expiresAt := now.Add(auth.WalletAuthChallengeTTL)
	msg, err := auth.FormatWalletDeletionMessage(chain, address, auth.WalletAuthDomain, auth.WalletAuthURI, nonce, now, expiresAt)
	if err != nil {
		writeDeletionUnavailable(w)
		return
	}
	err = s.store.StoreWalletAuthChallengeWithCap(r.Context(), storage.WalletAuthChallenge{
		NonceHash: walletDeletionNonceHash(nonce), Chain: chain, WalletAddress: address, Domain: auth.WalletAuthDomain,
		Message: msg, ClientIP: auth.NormalizeIPBucket(s.clientIP(r)), CreatedAt: now, ExpiresAt: expiresAt,
	}, walletAuthChallengeCapPerIP, now)
	if errors.Is(err, storage.ErrRateLimit) {
		writeError(w, http.StatusTooManyRequests, "rate_limit_error", "wallet_challenge_rate_limited", "Too many wallet challenges for this IP window")
		return
	}
	if err != nil {
		writeDeletionUnavailable(w)
		return
	}
	resp := map[string]any{
		"chain": chain, "address": address, "nonce": nonce, "message": msg, "expires_at": expiresAt.Format(time.RFC3339),
	}
	if chain == auth.WalletAuthChainEVM {
		resp["chain_id"] = auth.WalletAuthChainID
	}
	writeJSON(w, http.StatusOK, resp)
}

// handleDeletionWalletVerify trades the signed deletion message for a ticket.
func (s *Server) handleDeletionWalletVerify(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Chain     string `json:"chain"`
		Address   string `json:"address"`
		Nonce     string `json:"nonce"`
		Signature string `json:"signature"`
	}
	accountID, store, ok := s.admitSelfDeletion(w, r, &req)
	if !ok {
		return
	}
	chain, address, ok := s.deletionWallet(w, r, store, accountID, req.Chain, req.Address)
	if !ok {
		return
	}
	nonceHash := walletDeletionNonceHash(strings.TrimSpace(req.Nonce))
	now := s.now().UTC()
	challenge, err := s.store.LookupWalletAuthChallenge(r.Context(), nonceHash)
	if err != nil && !errors.Is(err, storage.ErrNotFound) {
		writeDeletionUnavailable(w)
		return
	}
	if err != nil || challenge.ConsumedAt != nil || !challenge.ExpiresAt.After(now) || challenge.Chain != chain || challenge.WalletAddress != address {
		writeError(w, http.StatusUnauthorized, "authentication_error", "invalid_challenge", "Wallet challenge is invalid or has expired; start again")
		return
	}
	if err := auth.VerifyWalletAuthSignature(chain, address, challenge.Message, strings.TrimSpace(req.Signature)); err != nil {
		writeError(w, http.StatusUnauthorized, "authentication_error", "invalid_signature", "Wallet signature verification failed")
		return
	}
	if err := store.ConsumeWalletAuthChallenge(r.Context(), nonceHash, now); err != nil {
		if errors.Is(err, storage.ErrWalletChallengeConsumed) {
			writeError(w, http.StatusUnauthorized, "authentication_error", "challenge_reused", "Wallet challenge was already used")
		} else {
			writeDeletionUnavailable(w)
		}
		return
	}
	s.writeDeletionTicket(w, r, store, accountID)
}

// deletionWallet accepts only a wallet that signs in to this account.
func (s *Server) deletionWallet(w http.ResponseWriter, r *http.Request, store selfDeletionStore, accountID, rawChain, rawAddress string) (string, string, bool) {
	chain, err := auth.NormalizeWalletAuthChain(rawChain)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_wallet_chain", "chain must be \"evm\" or \"solana\"")
		return "", "", false
	}
	address, err := auth.CanonicalizeWalletAddress(chain, rawAddress)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_wallet_address", err.Error())
		return "", "", false
	}
	identities, err := store.ListAccountIdentities(r.Context(), accountID)
	if err != nil {
		writeDeletionUnavailable(w)
		return "", "", false
	}
	for _, i := range identities {
		if i.Provider == chain && i.ProviderUserID == address {
			return chain, address, true
		}
	}
	writeError(w, http.StatusForbidden, "permission_error", "deletion_wallet_mismatch", "Connect the wallet that signs in to this account")
	return "", "", false
}

func walletDeletionNonceHash(nonce string) []byte {
	return auth.StateHash("wallet_delete:" + nonce)
}

// deletionCodeAddress keeps deletion codes apart from sign-in codes, which
// share a table: neither can be used as the other.
func deletionCodeAddress(email string) string {
	return "account_deletion:" + storage.CanonicalEmail(email)
}

func deletionCodeMessage(to, code string) notifications.Message {
	const warning = "If you did not ask for this, do not share the code. Someone may have one of your API keys: sign in to Malibu and revoke them."
	return notifications.Message{
		To:      to,
		Subject: "Your code to delete your Malibu account",
		Text:    fmt.Sprintf("Your code to delete your Malibu account is: %s\n\nIt expires in 10 minutes. Deletion cannot be undone.\n\n%s\n", code, warning),
		HTML: fmt.Sprintf(`<div style="font-family:-apple-system,BlinkMacSystemFont,'Segoe UI',sans-serif;max-width:460px;margin:0 auto;padding:24px;color:#111">`+
			`<h2 style="margin:0 0 12px;font-size:20px">Malibu<span style="color:#E8674A">.</span></h2>`+
			`<p style="margin:0 0 16px;font-size:15px;line-height:1.5">Enter this code to delete your Malibu account. Deletion cannot be undone.</p>`+
			`<p style="margin:0 0 20px;font-size:32px;font-weight:700;letter-spacing:6px;font-variant-numeric:tabular-nums">%s</p>`+
			`<p style="margin:0;font-size:13px;color:#666">The code expires in 10 minutes. %s</p></div>`, html.EscapeString(code), warning),
		Transactional: true,
	}
}

// handleDeletionEmailStart mails a code to the account's own address.
func (s *Server) handleDeletionEmailStart(w http.ResponseWriter, r *http.Request) {
	accountID, store, ok := s.admitSelfDeletion(w, r, &struct{}{})
	if !ok {
		return
	}
	identities, err := store.ListAccountIdentities(r.Context(), accountID)
	if err != nil {
		writeDeletionUnavailable(w)
		return
	}
	email := s.deletionEmail(identities)
	if email == "" {
		writeDeletionSignInRequired(w)
		return
	}
	codes, ok := s.store.(emailAuthStore)
	sender, senderOK := s.resolveEmailAuthSender()
	code, err := generateSixDigitCode()
	if !ok || !senderOK || err != nil {
		writeDeletionUnavailable(w)
		return
	}
	ctx, now, address, codeID := r.Context(), s.now().UTC(), deletionCodeAddress(email), mustID("eotp")
	err = codes.StoreEmailAuthCode(ctx, storage.EmailAuthCode{
		CodeID: codeID, CanonicalEmail: address, Email: email, CodeHash: s.emailOTPCodeHash(codeID, address, code),
		ClientIP: signupIPKey(s.clientIP(r)), MaxAttempts: emailAuthMaxAttempts, CreatedAt: now, ExpiresAt: now.Add(emailAuthCodeTTL),
	}, now.Add(-time.Hour), append(s.emailCodeStartCaps(s.clientIP(r), storage.CanonicalEmail(email)),
		storage.IssuanceCap{Surface: storage.SignupSurfaceDeletionCodeAccount, Key: accountID, Limit: deletionCodesPerHour},
		storage.IssuanceCap{Surface: storage.SignupSurfaceDeletionCodeDaily, Key: accountID, Limit: deletionCodesPerDay, Since: now.Add(-24 * time.Hour)}))
	if errors.Is(err, storage.ErrRateLimit) {
		writeError(w, http.StatusTooManyRequests, "rate_limit_exceeded", "email_auth_rate_limited", "Too many codes requested. An account gets at most 3 an hour and 5 a day.")
		return
	}
	if err != nil {
		writeDeletionUnavailable(w)
		return
	}
	msg := deletionCodeMessage(email, code)
	msg.IdempotencyKey = "account_deletion:" + codeID
	if _, err := sender.Send(ctx, msg); err != nil {
		slog.Warn("account deletion code send failed", "request_id", requestID(r), "error", err)
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if err := codes.DiscardEmailAuthCode(cleanupCtx, codeID); err != nil {
			slog.Warn("account deletion code discard failed", "error", err)
		} else if err := codes.ReleaseIssuance(cleanupCtx, storage.SignupSurfaceDeletionCodeDaily, accountID, now); err != nil {
			// Nobody can use a discarded code, so it does not count for the day.
			slog.Warn("account deletion code not given back", "error", err)
		}
		writeError(w, http.StatusBadGateway, "server_error", "email_send_failed", "Could not send the code")
		return
	}
	// Only the newest code stays valid, as with sign-in codes.
	if err := codes.ConsumePriorEmailAuthCodes(context.WithoutCancel(ctx), address, codeID, now); err != nil {
		slog.Warn("earlier account deletion codes not cancelled", "request_id", requestID(r), "error", err)
	}
	writeJSON(w, http.StatusOK, map[string]any{"challenge_id": codeID, "expires_in": int(emailAuthCodeTTL.Seconds()), "email_hint": maskEmail(email)})
}

// handleDeletionEmailVerify trades a mailed code for a ticket.
func (s *Server) handleDeletionEmailVerify(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ChallengeID string `json:"challenge_id"`
		Code        string `json:"code"`
	}
	accountID, store, ok := s.admitSelfDeletion(w, r, &req)
	if !ok {
		return
	}
	identities, err := store.ListAccountIdentities(r.Context(), accountID)
	if err != nil {
		writeDeletionUnavailable(w)
		return
	}
	email := s.deletionEmail(identities)
	if email == "" {
		writeDeletionSignInRequired(w)
		return
	}
	id, code, address := strings.TrimSpace(req.ChallengeID), strings.TrimSpace(req.Code), deletionCodeAddress(email)
	switch err := store.ConsumeEmailCode(r.Context(), id, address, s.emailOTPCodeHash(id, address, code), s.now()); {
	case err == nil:
		s.writeDeletionTicket(w, r, store, accountID)
	case errors.Is(err, storage.ErrEmailCodeInvalid):
		writeError(w, http.StatusUnauthorized, "authentication_error", "email_code_invalid", "Invalid verification code")
	case errors.Is(err, storage.ErrEmailCodeExpired):
		writeError(w, http.StatusUnauthorized, "authentication_error", "email_code_expired", "Verification code expired. Request a new one.")
	case errors.Is(err, storage.ErrEmailCodeLocked):
		writeError(w, http.StatusTooManyRequests, "rate_limit_exceeded", "email_code_locked", "Too many wrong codes. Request a new code.")
	default:
		writeDeletionUnavailable(w)
	}
}

// signInHashes are the keyed hashes a deleted account's sign-ins are
// remembered by during the hold; the sign-ins themselves are not kept. A
// verified address counts as an email sign-in, so that the owner cannot come
// back through another provider. An address that was only typed in proves
// nothing and is left out.
func (s *Server) signInHashes(identities []storage.AccountIdentity) []string {
	if s.cfg.Auth.KeyHashSecret == "" {
		return nil // an unkeyed hash of an address could be guessed
	}
	var out []string
	add := func(provider, id string) {
		mac := hmac.New(sha256.New, []byte(s.cfg.Auth.KeyHashSecret))
		_, _ = mac.Write([]byte("deleted_sign_in\x00" + provider + "\x00" + id))
		if h := hex.EncodeToString(mac.Sum(nil)); !slices.Contains(out, h) {
			out = append(out, h)
		}
	}
	for _, i := range identities {
		if !slices.Contains(recoverableLoginProviders, i.Provider) || i.ProviderUserID == "" {
			continue
		}
		add(i.Provider, i.ProviderUserID)
		if auth.DeliverableEmail(i.Email) && (i.Provider == "google" || i.Provider == "apple" || i.Provider == "email" || (i.Provider == "github" && i.ProviderEmailVerified)) {
			add(emailProviderName, storage.CanonicalEmail(i.Email))
		}
	}
	return out
}

type signInHoldStore interface {
	ApplySignInHold(ctx context.Context, signInHashes []string, accountID string, now time.Time) (bool, error)
	SignInHoldActive(ctx context.Context, accountID string, now time.Time) (bool, error)
	ExpireSignInHolds(ctx context.Context, now time.Time) error
}

// applySignInHold removes the free quota of an account opened with the
// sign-in of a recently deleted one. It runs on every sign-in, before the key
// is handed out.
func (s *Server) applySignInHold(ctx context.Context, accountID, provider, providerUserID, email string) (bool, error) {
	store, ok := s.store.(signInHoldStore)
	if !ok {
		return false, nil
	}
	held, err := store.ApplySignInHold(ctx, s.signInHashes([]storage.AccountIdentity{{Provider: provider, ProviderUserID: providerUserID, Email: email, ProviderEmailVerified: true}}), accountID, s.now())
	if err != nil {
		slog.Error("sign-in hold failed", "error", err)
	}
	if held {
		s.cachePrepaidOnlyQuota(accountID, true, s.now())
	}
	return held, err
}

// signInHeld reports whether promos and referral credit are paused for the
// account.
func (s *Server) signInHeld(ctx context.Context, accountID string) (bool, error) {
	store, ok := s.store.(signInHoldStore)
	if !ok {
		return false, nil
	}
	held, err := store.SignInHoldActive(ctx, accountID, s.now())
	if err != nil {
		slog.Warn("sign-in hold lookup failed", "error", err)
	}
	return held, err
}

func writeSignInHoldUnavailable(w http.ResponseWriter) {
	setNoStoreHeaders(w.Header())
	writeError(w, http.StatusServiceUnavailable, "service_unavailable", "service_unavailable", "Could not check this account. Retry shortly")
}

// promoGate refuses promo codes to accounts without a recoverable sign-in and
// to accounts opened with the sign-in of a recently deleted one.
func (s *Server) promoGate(ctx context.Context, w http.ResponseWriter, accountID string) bool {
	if !s.verifiedSignInGate(ctx, w, accountID, writePromoSignInRequired) {
		return false
	}
	held, err := s.signInHeld(ctx, accountID)
	if err != nil {
		writeSignInHoldUnavailable(w)
		return false
	}
	if held {
		setNoStoreHeaders(w.Header())
		writeError(w, http.StatusForbidden, "permission_error", "promo_sign_in_held", "Promo codes are not available for 30 days after an account with this sign-in was deleted")
		return false
	}
	return true
}
