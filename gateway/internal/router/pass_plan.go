package router

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/augstar/macprovider-gateway/internal/auth"
	"github.com/augstar/macprovider-gateway/internal/storage"
)

const trafficClassPass = "pass"

type passTrafficClassKey struct{}

func withPassTrafficClass(ctx context.Context) context.Context {
	return context.WithValue(ctx, passTrafficClassKey{}, true)
}

func isPassTrafficClass(ctx context.Context) bool {
	v, _ := ctx.Value(passTrafficClassKey{}).(bool)
	return v
}

// passPerReplicaRPMLimit divides the configured tier RPM ceiling across
// gateway replicas so multi-replica deployments never multiply the limit.
func passPerReplicaRPMLimit(rpmLimit, replicaCount int) int {
	if rpmLimit <= 0 {
		return 0
	}
	if replicaCount <= 1 {
		return rpmLimit
	}
	perReplica := rpmLimit / replicaCount
	if perReplica < 1 {
		return 1
	}
	return perReplica
}

type passReputationResponse struct {
	SettledPAYGCredits    int64 `json:"settled_payg_credits"`
	FirstActivityMs       int64 `json:"first_activity_ms"`
	MinGitHubAgeDays      int   `json:"min_github_age_days"`
	MinSettledPAYGCredits int64 `json:"min_settled_payg_credits"`
	MinAccountAgeDays     int   `json:"min_account_age_days"`
	InviteCodesEnabled    bool  `json:"invite_codes_enabled"`
	InviteValid           bool  `json:"invite_valid"`
}

// passReputationGate enforces the Batch 1 Malibu Pass reputation gate before
// forwarding checkout creation to the coordinator. A caller must satisfy at
// least one of:
//  1. GitHub OAuth identity aged >= min_github_age_days with a verified
//     deliverable email.
//  2. Existing account with >= min_settled_payg_credits settled PAYG spend
//     and >= min_account_age_days account age.
//  3. Valid unredeemed single-use invite code when invite codes are enabled.
func (s *Server) passReputationGate(ctx context.Context, w http.ResponseWriter, r *http.Request, accountID string, body []byte) bool {
	var req struct {
		InviteCode string `json:"invite_code"`
	}
	_ = json.Unmarshal(body, &req)
	inviteCode := strings.TrimSpace(req.InviteCode)

	rep, ok := s.fetchPassReputation(ctx, accountID, requestID(r), inviteCode)
	if !ok {
		setNoStoreHeaders(w.Header())
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "plans_unavailable", "Could not verify Pass eligibility; try again shortly")
		return false
	}

	now := s.now().UTC()

	// Path 3: valid single-use invite code.
	if rep.InviteCodesEnabled && rep.InviteValid {
		return true
	}

	// Path 2: existing Malibu account with settled PAYG spend and account age.
	minAge := time.Duration(max(rep.MinAccountAgeDays, 0)) * 24 * time.Hour
	if rep.SettledPAYGCredits >= rep.MinSettledPAYGCredits && rep.MinSettledPAYGCredits > 0 && rep.FirstActivityMs > 0 {
		firstAt := time.UnixMilli(rep.FirstActivityMs).UTC()
		if now.Sub(firstAt) >= minAge {
			return true
		}
	}

	// Path 1: GitHub OAuth identity with provider_created_at_utc age and deliverable verified email.
	lookup, hasLookup := s.store.(accountIdentityLookup)
	if !hasLookup {
		slog.Error("pass reputation gate: store has no identity lookup; failing closed")
		setNoStoreHeaders(w.Header())
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "plans_unavailable", "Could not verify Pass eligibility; try again shortly")
		return false
	}
	ghID, err := lookup.LookupAccountIdentityByProvider(ctx, accountID, "github")
	if err == nil {
		minGHAge := time.Duration(max(rep.MinGitHubAgeDays, 0)) * 24 * time.Hour
		if ghID.ProviderCreatedAt != nil && !ghID.ProviderCreatedAt.IsZero() &&
			now.Sub(ghID.ProviderCreatedAt.UTC()) >= minGHAge &&
			ghID.ProviderEmailVerified &&
			auth.DeliverableEmail(ghID.Email) {
			return true
		}
	} else if !errors.Is(err, storage.ErrNotFound) {
		slog.Warn("pass reputation gate: github identity lookup failed", "error", err)
		setNoStoreHeaders(w.Header())
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "plans_unavailable", "Could not verify Pass eligibility; try again shortly")
		return false
	}

	setNoStoreHeaders(w.Header())
	writeError(w, http.StatusForbidden, "permission_error", "pass_reputation_required",
		"Malibu Pass requires an established GitHub account with a verified email, prior settled PAYG usage, or a valid invite code.")
	return false
}

func (s *Server) fetchPassReputation(ctx context.Context, accountID, reqID, inviteCode string) (passReputationResponse, bool) {
	ctx, cancel := context.WithTimeout(ctx, s.policy().CoordinatorTimeout())
	defer cancel()
	target := strings.TrimRight(s.coordinatorBuyerURL(), "/") + plansUpstreamPrefix + "pass/reputation"
	if inviteCode != "" {
		q := url.Values{}
		q.Set("invite_code", inviteCode)
		target += "?" + q.Encode()
	}
	upReq, err := newInternalUpstreamRequest(ctx, http.MethodGet, target, plansUpstreamPrefix, nil)
	if err != nil {
		return passReputationResponse{}, false
	}
	upReq.Header.Set("Authorization", "Bearer "+s.cfg.Coordinator.UpstreamCoordinatorBearer())
	upReq.Header.Set(affiliateAccountHeader, accountID)
	upReq.Header.Set("X-Request-ID", reqID)
	resp, err := s.client.Do(upReq)
	if err != nil {
		return passReputationResponse{}, false
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return passReputationResponse{}, false
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, stakeProxyMaxResult+1))
	if err != nil || len(raw) > stakeProxyMaxResult {
		return passReputationResponse{}, false
	}
	var out passReputationResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		return passReputationResponse{}, false
	}
	return out, true
}
