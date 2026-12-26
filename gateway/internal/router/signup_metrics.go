package router

import (
	"context"
	"math"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/augstar/macprovider-gateway/internal/storage"
)

// Sign-up rails as GET /admin/signup-metrics names them.
const (
	signupRailGitHub  = "github"
	signupRailGoogle  = "google"
	signupRailApple   = "apple"
	signupRailEmail   = "email"
	signupRailWallet  = "wallet"
	signupRailInstant = "instant_email"
	signupRailPrepaid = "prepaid"
)

var signupRails = []string{signupRailGitHub, signupRailGoogle, signupRailApple, signupRailEmail, signupRailWallet, signupRailInstant, signupRailPrepaid}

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
	if !s.adminReadAuthorized(w, r) {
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
		out := map[string]int{"github": 0, "google": 0, "apple": 0, "email": 0, "evm": 0, "solana": 0, instantSignupProvider: 0}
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
		storage.SignupSurfaceApple:              q.AppleSignupAccountsPerIPPerDay,
		storage.SignupSurfaceAppleSubnet:        q.AppleSignupAccountsPerSubnetPerDay,
		storage.SignupSurfaceEmail:              q.EmailSignupAccountsPerIPPerDay,
		storage.SignupSurfaceEmailSubnet:        q.EmailSignupAccountsPerSubnetPerDay,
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
		storage.SignupSurfaceAppleGlobal:        q.AppleSignupGlobalPerDay,
		storage.SignupSurfaceEmailGlobal:        q.EmailSignupGlobalPerDay,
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

// Signup sources as GET /admin/signups/summary groups signup_events
// providers.
const (
	signupSourceInstant = "instant"
	signupSourceOAuth   = "oauth"
	signupSourceWallet  = "wallet"
	signupSourceOther   = "other"
)

var signupSources = []string{signupSourceInstant, signupSourceOAuth, signupSourceWallet, signupSourceOther}

const (
	signupsSummaryDefaultDays = 30
	signupsSummaryMaxDays     = 366
)

func signupSourceForProvider(provider string) string {
	switch provider {
	case instantSignupProvider:
		return signupSourceInstant
	case "github", "google", "apple":
		return signupSourceOAuth
	case "email":
		return signupSourceOAuth
	case "evm", "solana":
		return signupSourceWallet
	default:
		return signupSourceOther
	}
}

type signupSummaryStore interface {
	SignupSummary(ctx context.Context, since time.Time) (storage.SignupSummary, error)
}

type signupSourceCounts struct {
	Total    int            `json:"total"`
	BySource map[string]int `json:"by_source"`
}

type signupDayCounts struct {
	Date string `json:"date"`
	signupSourceCounts
}

func newSignupSourceCounts(byProvider map[string]int) signupSourceCounts {
	out := signupSourceCounts{BySource: make(map[string]int, len(signupSources))}
	for _, source := range signupSources {
		out.BySource[source] = 0
	}
	for provider, n := range byProvider {
		out.BySource[signupSourceForProvider(provider)] += n
		out.Total += n
	}
	return out
}

// handleSignupsSummary serves GET /admin/signups/summary?days=N (operator
// bearer): accounts created per signup source, all-time and per UTC day for
// the last N days (default 30, at most 366), oldest first and zero-filled so
// operator reporting can upsert every day it reads. Aggregates only: no
// account id, identity, email or IP leaves this handler. Keyless prepaid
// accounts (POST /v1/balance/account) write no signup_events row and are not
// counted.
func (s *Server) handleSignupsSummary(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	if !s.adminReadAuthorized(w, r) {
		return
	}
	days := signupsSummaryDefaultDays
	if raw := r.URL.Query().Get("days"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > signupsSummaryMaxDays {
			writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_days", "days must be an integer from 1 to 366")
			return
		}
		days = n
	}
	// The read-only pool keeps these full scans off the single writer
	// connection.
	store, ok := s.readStore().(signupSummaryStore)
	if !ok {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "signup_summary_unavailable", "Signup summary is not available on this store")
		return
	}
	now := s.now().UTC()
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	start := today.AddDate(0, 0, -(days - 1))
	summary, err := store.SignupSummary(r.Context(), start)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "server_error", "signup_summary_failed", "Could not load signup summary")
		return
	}
	daily := make([]signupDayCounts, 0, days)
	for d := start; !d.After(today); d = d.AddDate(0, 0, 1) {
		date := d.Format(time.DateOnly)
		daily = append(daily, signupDayCounts{Date: date, signupSourceCounts: newSignupSourceCounts(summary.DailyByProvider[date])})
	}
	setNoStoreHeaders(w.Header())
	writeJSON(w, http.StatusOK, map[string]any{
		"generated_at": now.Format(time.RFC3339),
		"days":         days,
		"sources":      signupSources,
		"all_time":     newSignupSourceCounts(summary.AllTimeByProvider),
		"daily":        daily,
	})
}
