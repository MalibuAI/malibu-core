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
	"strconv"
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
	// Another account is refused over a shared address, so a GitHub address counts
	// only once GitHub reported it as verified. The hold after an account deletion
	// uses signInHashes as it is and keeps every address on record.
	for i := range identities {
		if identities[i].Provider == "github" && !identities[i].ProviderEmailVerified {
			identities[i].Email = ""
		}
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
	if s.cfg.Auth.KeyHashSecret == "" {
		slog.Warn("subscription ban matching enabled without auth.key_hash_secret; no sign-in hashes will be sent")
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

const subscriptionBanSignInsMaxPages = 20

func (s *Server) sendSubscriptionBanSignIns(ctx context.Context) error {
	var failed error
	var beforeID int64
	for page := 0; page < subscriptionBanSignInsMaxPages; page++ {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		q := url.Values{}
		if beforeID > 0 {
			q.Set("before_id", strconv.FormatInt(beforeID, 10))
		}
		var list struct {
			AccountIDs   []string `json:"account_ids"`
			NextBeforeID int64    `json:"next_before_id"`
		}
		if err := s.fetchUnlimitedMailPage(ctx, subscriptionBanSignInsPath, q, 0, 500, &list); err != nil {
			return errors.Join(failed, err)
		}
		for _, accountID := range list.AccountIDs {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			hashes, err := s.accountSignInHashes(ctx, accountID)
			if err == nil && hashes != "" {
				err = s.postSubscriptionBanSignIns(ctx, accountID, hashes)
			}
			failed = errors.Join(failed, err)
		}
		if list.NextBeforeID <= 0 || (beforeID > 0 && list.NextBeforeID >= beforeID) {
			break
		}
		beforeID = list.NextBeforeID
	}
	return failed
}

func (s *Server) postSubscriptionBanSignIns(ctx context.Context, accountID, hashes string) error {
	if s.client == nil {
		return errors.New("coordinator " + subscriptionBanSignInsPath + " unavailable")
	}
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
	err := json.Unmarshal(body, &peek)
	return err == nil && peek.Plan != ""
}
