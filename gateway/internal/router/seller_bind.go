package router

import (
	"context"
	"errors"
	"fmt"
	"html"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/augstar/macprovider-gateway/internal/auth"
	"github.com/augstar/macprovider-gateway/internal/notifications"
	"github.com/augstar/macprovider-gateway/internal/sellermarket"
	"github.com/augstar/macprovider-gateway/internal/storage"
)

// SPEC-056 fresh GitHub sign-in for a console seller's first payout wallet
// bind, and the notice sent when a payout wallet is bound.

const (
	oauthActionSellerBind = "seller_bind"
	// SellerBindTicketHeader carries the ticket from the seller_bind OAuth
	// callback on POST /v1/seller/payout-wallet.
	SellerBindTicketHeader  = "X-Malibu-Seller-Bind-Ticket"
	sellerBindNoticeTimeout = 15 * time.Second
)

// issueSellerBindTicket mints a seller bind ticket at the OAuth callback. It
// returns the console error code on failure.
func (s *Server) issueSellerBindTicket(r *http.Request, accountID string) (string, string) {
	sm := s.sellerMarket.Load()
	if sm == nil {
		return "", "seller_marketplace_unavailable"
	}
	ticket, err := sm.Store.IssueBindTicket(r.Context(), accountID, s.now().UTC())
	if err != nil {
		slog.Error("seller bind ticket issue failed", "request_id", requestID(r), "error", err)
		return "", "seller_bind_ticket_failed"
	}
	return ticket, ""
}

// optionalSellerBindTimeout bounds the ticket write on the sign-in path.
const optionalSellerBindTimeout = time.Second

// optionalSellerBindFragment returns #seller_bind=<ticket> for a Console
// sign-in that issues a key (action=mint or a new account), so a new seller
// is not asked for a second GitHub sign-in at the payout step. Best effort:
// with the marketplace off or paused, a ticket store failure, or a return_to
// that has its own fragment (hash routing), it returns nil and the sign-in
// completes unchanged (also when the write takes longer than
// optionalSellerBindTimeout).
func (s *Server) optionalSellerBindFragment(r *http.Request, returnTo, accountID string) url.Values {
	if s.sellerMarket.Load() == nil || s.sellerMarketplacePaused() {
		return nil
	}
	target, _, err := returnTarget(returnTo)
	if err != nil || target.Fragment != "" || target.RawFragment != "" {
		return nil
	}
	if scheme := strings.ToLower(target.Scheme); scheme != "http" && scheme != "https" {
		// Never attach seller_bind tickets onto custom native app callback schemes.
		return nil
	}
	// A slow or locked seller store must never hold up the sign-in.
	ctx, cancel := context.WithTimeout(r.Context(), optionalSellerBindTimeout)
	defer cancel()
	ticket, code := s.issueSellerBindTicket(r.WithContext(ctx), accountID)
	if code != "" {
		slog.Warn("optional seller bind ticket skipped", "request_id", requestID(r), "code", code)
		return nil
	}
	return url.Values{"seller_bind": {ticket}}
}

// writeBindTicketError: a bad ticket needs a new GitHub sign-in; a store
// failure is retryable.
func writeBindTicketError(w http.ResponseWriter, err error) {
	if !errors.Is(err, sellermarket.ErrBindTicketInvalid) {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "seller_auth_unavailable", "Could not verify your console sign-in; try again")
		return
	}
	writeError(w, http.StatusUnauthorized, "authentication_error", "seller_fresh_signin_required",
		"Sign in with GitHub or Google again to bind a payout wallet")
}

// sellerWalletBound records a new payout wallet binding and, for an account
// with a deliverable GitHub or Google email, sends a notice in the background.
// It never fails the bind.
func (s *Server) sellerWalletBound(r *http.Request, accountID, wallet, via string) {
	_ = s.store.InsertAuditEvent(r.Context(), storage.AuditEvent{
		EventID: mustID("audit"), RequestID: requestID(r), Actor: "seller", Type: "seller_payout_wallet_bound",
		Payload:   fmt.Sprintf(`{"seller_account_id":%q,"payout_address":%q,"via":%q}`, accountID, wallet, via),
		CreatedAt: s.now(),
	})
	cfg := s.cfg.Notifications
	idStore, ok := s.store.(identityByProviderStore)
	if !cfg.Enabled || cfg.APIKey == "" || !ok {
		return
	}
	at := s.now().UTC()
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), sellerBindNoticeTimeout)
		defer cancel()
		var email string
		for _, provider := range []string{"github", "google", "apple", "email"} {
			identity, err := idStore.LookupAccountIdentityByProvider(ctx, accountID, provider)
			if err == nil && auth.DeliverableEmail(identity.Email) {
				email = identity.Email
				break
			}
		}
		if email == "" {
			return
		}
		sender := notifications.ResendClient{APIURL: cfg.APIURL, APIKey: cfg.APIKey, From: cfg.From, ReplyTo: cfg.ReplyTo, DryRun: cfg.DryRun}
		if _, err := sender.Send(ctx, sellerWalletBoundMessage(email, wallet, at)); err != nil {
			slog.Warn("seller wallet bound notice failed", "error", err)
		}
	}()
}

func sellerWalletBoundMessage(to, wallet string, at time.Time) notifications.Message {
	when := at.Format("2006-01-02 15:04 UTC")
	text := fmt.Sprintf("A payout wallet was bound to your Malibu seller account on %s:\n\n%s\n\n"+
		"Seller earnings are paid in USDC on Base to this wallet, and it cannot be changed from the console. "+
		"If you did not do this, reply to this email right away.\n", when, wallet)
	body := fmt.Sprintf("<p>A payout wallet was bound to your Malibu seller account on %s:</p><p><code>%s</code></p>"+
		"<p>Seller earnings are paid in USDC on Base to this wallet, and it cannot be changed from the console. "+
		"If you did not do this, reply to this email right away.</p>", html.EscapeString(when), html.EscapeString(wallet))
	return notifications.Message{To: to, Subject: "Your Malibu seller payout wallet was bound", HTML: body, Text: text}
}
