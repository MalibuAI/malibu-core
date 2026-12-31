package router

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/augstar/macprovider-gateway/internal/storage"
)

// Subscription bans (SPEC-005 §2.1k). The coordinator refuses plans to an
// account with the sign-in of a banned one. Only the gateway knows the sign-ins,
// so it sends keyed hashes of them: with each request that starts or extends a
// plan, and for the banned accounts the coordinator asks about. It sends none
// unless features.subscription_ban_matching_enabled is true.

const (
	signInHashesHeader         = "X-MacProvider-Sign-In-Hashes"
	maxSignInHashes            = 32 // billing.SubscriptionBanMaxSignInHashes
	subscriptionBanSignInsPath = "/internal/plans/subscription-bans/sign-ins"
	subscriptionBanSignInsPoll = 5 * time.Minute
)

// signInCheckedPlanRoutes start or extend a plan, or show whether one can be
// bought. A cancel is not here: it must work whatever fails.
var signInCheckedPlanRoutes = []string{
	"me", "pass/status",
	"subscribe", "unlimited/checkout", "unlimited/activate", "unlimited/resume", "unlimited/seats", "pass/checkout",
}

type accountIdentityLister interface {
	ListAccountIdentities(ctx context.Context, accountID string) ([]storage.AccountIdentity, error)
}

// accountSignInHashes returns the header value for the account's sign-ins, ""
// when it has none.
func (s *Server) accountSignInHashes(ctx context.Context, accountID string) (string, error) {
	store, ok := s.store.(accountIdentityLister)
	if !ok {
		return "", nil
	}
	identities, err := store.ListAccountIdentities(ctx, accountID)
	if err != nil {
		return "", err
	}
	hashes := s.signInHashes(identities)
	return strings.Join(hashes[:min(len(hashes), maxSignInHashes)], ","), nil
}

// planSignInHashes is accountSignInHashes for one plan route, "" while matching
// is off. When the sign-ins
// cannot be read it refuses a route that would start or extend a plan, writes
// the response and returns false.
func (s *Server) planSignInHashes(ctx context.Context, w http.ResponseWriter, accountID, method, route string) (string, bool) {
	if !s.cfg.Features.SubscriptionBanMatchingEnabled || !slices.Contains(signInCheckedPlanRoutes, route) {
		return "", true
	}
	hashes, err := s.accountSignInHashes(ctx, accountID)
	if err == nil {
		return hashes, true
	}
	slog.Warn("plan request: sign-ins not read", "route", route, "error", err)
	if method == http.MethodGet {
		return "", true
	}
	setNoStoreHeaders(w.Header())
	writeError(w, http.StatusServiceUnavailable, "service_unavailable", "plans_unavailable", "Could not check the account's sign-in; try again shortly")
	return "", false
}

// RunSubscriptionBanSignIns sends the coordinator the sign-in hashes of newly
// banned accounts until ctx ends. It returns at once while matching is off.
func (s *Server) RunSubscriptionBanSignIns(ctx context.Context) {
	if !s.cfg.Features.SubscriptionBanMatchingEnabled || strings.TrimSpace(s.coordinatorBuyerURL()) == "" || s.cfg.Coordinator.UpstreamCoordinatorBearer() == "" {
		return
	}
	tick := time.NewTicker(subscriptionBanSignInsPoll)
	defer tick.Stop()
	for {
		if err := s.sendSubscriptionBanSignIns(ctx); err != nil && ctx.Err() == nil {
			slog.Warn("sign-ins of banned accounts not sent; retrying", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

func (s *Server) sendSubscriptionBanSignIns(ctx context.Context) error {
	var list struct {
		AccountIDs []string `json:"account_ids"`
	}
	if err := s.fetchUnlimitedMailPage(ctx, subscriptionBanSignInsPath, url.Values{}, 0, 500, &list); err != nil {
		return err
	}
	var failed error
	for _, accountID := range list.AccountIDs {
		hashes, err := s.accountSignInHashes(ctx, accountID)
		if err == nil && hashes != "" {
			err = s.postSubscriptionBanSignIns(ctx, accountID, hashes)
		}
		failed = errors.Join(failed, err)
	}
	return failed
}

func (s *Server) postSubscriptionBanSignIns(ctx context.Context, accountID, hashes string) error {
	reqCtx, cancel := context.WithTimeout(ctx, s.policy().CoordinatorTimeout())
	defer cancel()
	req, err := newInternalUpstreamRequest(reqCtx, http.MethodPost, strings.TrimRight(s.coordinatorBuyerURL(), "/")+subscriptionBanSignInsPath, subscriptionBanSignInsPath, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+s.cfg.Coordinator.UpstreamCoordinatorBearer())
	req.Header.Set(affiliateAccountHeader, accountID)
	req.Header.Set(signInHashesHeader, hashes)
	resp, err := s.client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
	if resp.StatusCode != http.StatusOK {
		return errors.New("coordinator " + subscriptionBanSignInsPath + " status " + resp.Status)
	}
	return nil
}

// planPaymentRequested reports a card or wallet checkout body that names a plan.
func planPaymentRequested(body []byte) bool {
	var peek struct {
		Plan string `json:"plan"`
	}
	_ = json.Unmarshal(body, &peek)
	return peek.Plan != ""
}
