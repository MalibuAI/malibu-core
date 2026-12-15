package router

import (
	"context"
	"math"
	"net/http"
	"sync"
	"time"

	"github.com/augstar/macprovider-gateway/internal/storage"
)

// Sign-up rails as GET /admin/signup-metrics names them.
const (
	signupRailGitHub  = "github"
	signupRailGoogle  = "google"
	signupRailWallet  = "wallet"
	signupRailInstant = "instant_email"
	signupRailPrepaid = "prepaid"
)

var signupRails = []string{signupRailGitHub, signupRailGoogle, signupRailWallet, signupRailInstant, signupRailPrepaid}

// signupDenialCounter counts signup_rate_limited refusals per rail in
// one-minute buckets over the last 24h. It is in memory only: the gateway runs
// RAM-only in the enclave, and a restart resets the counts. The zero value is
// ready to use.
type signupDenialCounter struct {
	mu      sync.Mutex
	buckets map[string]*[signupDenialBuckets]signupDenialBucket
}

const signupDenialBuckets = 24 * 60

type signupDenialBucket struct {
	minute int64
	count  int
}

func (c *signupDenialCounter) record(rail string, now time.Time) {
	minute := now.Unix() / 60
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.buckets == nil {
		c.buckets = map[string]*[signupDenialBuckets]signupDenialBucket{}
	}
	ring := c.buckets[rail]
	if ring == nil {
		ring = &[signupDenialBuckets]signupDenialBucket{}
		c.buckets[rail] = ring
	}
	b := &ring[minute%signupDenialBuckets]
	if b.minute != minute {
		b.minute, b.count = minute, 0
	}
	b.count++
}

// counts returns refusals for rail over the last window, minute-granular.
func (c *signupDenialCounter) counts(rail string, now time.Time, window time.Duration) int {
	nowMinute := now.Unix() / 60
	oldest := nowMinute - int64(window/time.Minute) + 1
	c.mu.Lock()
	defer c.mu.Unlock()
	ring := c.buckets[rail]
	if ring == nil {
		return 0
	}
	total := 0
	for _, b := range ring {
		if b.minute >= oldest && b.minute <= nowMinute {
			total += b.count
		}
	}
	return total
}

type signupMetricsStore interface {
	SignupMetrics(ctx context.Context, now time.Time) (storage.SignupMetrics, error)
}

// handleSignupMetrics serves GET /admin/signup-metrics (operator bearer): sign
// up volume, live per-surface reservation counts, signup_rate_limited refusals
// per rail and the capacity tier. Aggregates only: no IP, email, account id or
// per-client key leaves this handler.
func (s *Server) handleSignupMetrics(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	if !s.operatorAuthorized(w, r) {
		return
	}
	store, ok := s.store.(signupMetricsStore)
	if !ok {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "signup_metrics_unavailable", "Signup metrics are not available on this store")
		return
	}
	now := s.now()
	m, err := store.SignupMetrics(r.Context(), now)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "server_error", "signup_metrics_failed", "Could not load signup metrics")
		return
	}
	tier, err := s.store.GetCapacityTier(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "server_error", "capacity_tier_load_failed", "Could not check capacity state")
		return
	}

	created := func(src map[string]int) map[string]int {
		out := map[string]int{"github": 0, "google": 0, "evm": 0, "solana": 0, instantSignupProvider: 0}
		for provider, n := range src {
			if _, known := out[provider]; known {
				out[provider] = n
			}
		}
		return out
	}
	q := s.policy().Quotas
	perKey := map[string]int{
		storage.SignupSurfaceShared:             q.SignupAccountsPerIPPerDay,
		storage.SignupSurfaceGitHub:             q.GitHubSignupAccountsPerIPPerDay,
		storage.SignupSurfaceGitHubSubnet:       q.GitHubSignupAccountsPerSubnetPerDay,
		storage.SignupSurfaceGoogle:             q.GoogleSignupAccountsPerIPPerDay,
		storage.SignupSurfaceGoogleSubnet:       q.GoogleSignupAccountsPerSubnetPerDay,
		storage.SignupSurfaceWallet:             q.WalletSignupAccountsPerIPPerDay,
		storage.SignupSurfaceWalletSubnet:       q.WalletSignupAccountsPerSubnetPerDay,
		storage.SignupSurfaceInstant:            q.SignupAccountsPerIPPerDay,
		storage.SignupSurfaceInstantSubnet:      q.InstantSignupPerSubnetPerDay,
		storage.SignupSurfaceInstantEmail:       q.InstantSignupPerEmailPerDay,
		storage.SignupSurfaceInstantProbe:       q.SignupAccountsPerIPPerDay,
		storage.SignupSurfaceInstantProbeSubnet: q.InstantSignupPerSubnetPerDay,
	}
	global := map[string]int{
		storage.SignupSurfaceGitHubGlobal:       q.GitHubSignupGlobalPerDay,
		storage.SignupSurfaceGoogleGlobal:       q.GoogleSignupGlobalPerDay,
		storage.SignupSurfaceWalletGlobal:       q.WalletSignupGlobalPerDay,
		storage.SignupSurfaceInstantGlobal:      q.InstantSignupGlobalPerDay,
		storage.SignupSurfaceInstantProbeGlobal: q.InstantSignupGlobalPerDay,
	}
	surfaces := map[string]any{}
	for _, surface := range storage.SignupMetricSurfaces {
		n := m.ActiveBySurface[surface]
		entry := map[string]any{"active_24h": n}
		if limit, ok := global[surface]; ok {
			entry["limit"] = limit
			entry["saturation_pct"] = saturationPct(n, limit)
		} else if limit, ok := perKey[surface]; ok {
			entry["limit_per_key"] = limit
		}
		surfaces[surface] = entry
	}
	denials := map[string]any{}
	for _, rail := range signupRails {
		denials[rail] = map[string]int{
			"15m": s.signupDenials.counts(rail, now, 15*time.Minute),
			"1h":  s.signupDenials.counts(rail, now, time.Hour),
			"24h": s.signupDenials.counts(rail, now, 24*time.Hour),
		}
	}
	setNoStoreHeaders(w.Header())
	writeJSON(w, http.StatusOK, map[string]any{
		"generated_at":        now.UTC().Format(time.RFC3339),
		"signups_created_1h":  created(m.CreatedByProvider1h),
		"signups_created_24h": created(m.CreatedByProvider24h),
		"issuance_surfaces":   surfaces,
		"signup_rate_limited": denials,
		"denials_since":       s.startedAt.UTC().Format(time.RFC3339),
		"capacity_tier":       tier.Tier,
	})
}

func saturationPct(n, limit int) float64 {
	if limit <= 0 {
		return 100
	}
	return math.Round(float64(n)*1000/float64(limit)) / 10
}
