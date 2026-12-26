package genesis

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/billing"
	"github.com/augstar/macprovider-coordinator/internal/pool"
)

const (
	// SeasonNumber is the active Genesis Nodes competition season.
	SeasonNumber = 1
	// SeasonName is the public display title for Season 1.
	SeasonName = "Season 1: Genesis Nodes"
	// GenesisSlotsTotal is the permanent cap on 2x Genesis nodes in Season 1.
	GenesisSlotsTotal = 100
	// GenesisMultiplierValue is awarded to the first 100 eligible verified nodes.
	GenesisMultiplierValue = 2
	// ReferralBonusRate is the 10% referral bonus earned on a referred node's base points.
	ReferralBonusRate = 0.10
	// DefaultLeaderboardLimit bounds public payload size while preserving full Season 1 ranking.
	DefaultLeaderboardLimit = 200
	// UnifiedLeaderboardLimit bounds combined Apple + NVIDIA + FLOP rows on GET /v1/stats/genesis-leaderboard.
	UnifiedLeaderboardLimit = 2500

	// CreditsPerUSDC matches SPEC-016 §4.3 (1_000_000 credits == 1.00 USDC).
	CreditsPerUSDC = 1_000_000.0
)

// DefaultSeason1StartUTC is the launch cutoff for Season 1 Genesis Points credit scans.
var DefaultSeason1StartUTC = time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC)

// SprintEpochUTC anchors rolling 7-day Season 1 competition sprints.
var SprintEpochUTC = time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC)

// activeSprint computes the rolling 7-day SprintInfo containing now.
func activeSprint(now time.Time) *SprintInfo {
	const week = 7 * 24 * time.Hour
	utc := now.UTC()
	weekIdx := 0
	if !utc.Before(SprintEpochUTC) {
		weekIdx = int(utc.Sub(SprintEpochUTC) / week)
	}
	start := SprintEpochUTC.Add(time.Duration(weekIdx) * week)
	end := start.Add(week)
	return &SprintInfo{
		Name:          fmt.Sprintf("Week %d Sprint", weekIdx+1),
		StartsAt:      start.Format(time.RFC3339),
		EndsAt:        end.Format(time.RFC3339),
		PrizePoolUSDC: 250,
		PrizesUSDC:    []int{125, 75, 50},
	}
}

// PoolSnapshotter is the minimal live pool dependency required by the Genesis service.
type PoolSnapshotter interface {
	Snapshot() []pool.Provider
}

// FlopLeaderboardNode is the sanitized in-memory projection of one eligible FLOP miner
// consumed when assembling the unified Season 1 leaderboard.
type FlopLeaderboardNode struct {
	SS58Address      string
	SS58Short        string
	Handle           string
	DisplayHandle    string
	XHandle          string
	ClaimStatus      string
	Model            string
	CapGflopsPerSec  float64
	SettledCount     int64
	SettledGN        float64
	Ready24h         float64
	Live7d           float64
	SettleRate       float64
	ActivePoints     float64
	TotalPoints      float64
	WeeklyPoints     float64
	ActiveTier       string
	ActiveMultiplier int
	RankDelta24h     int
	EstimatedVRAMGB  int
	EstimatedTokS    float64
	SpeedEstimated   bool
	Online           bool
}

// FlopSnapshotter reads the cached FLOP leaderboard snapshot in-memory (zero DB/network I/O).
type FlopSnapshotter interface {
	UnifiedNodes() []FlopLeaderboardNode
}

// Config configures Season 1 Genesis leaderboard computation and caching.
type Config struct {
	// ReadDB MUST be the read-only SQLite connection pool (billingReadDB) so
	// periodic refreshes never contend with the single-connection writer.
	ReadDB *sql.DB
	// SlotWriteDB is the coordinator writer DB used ONLY when claiming a new
	// permanent Season 1 slot (at most 100 writes across the entire season).
	SlotWriteDB *sql.DB
	// HardwarePG is the stats Postgres pool (statsPools.Rollup) queried for
	// provider_hardware_profiles (chip_normalized, unified_memory_gb, verified)
	// and provider_visibility (provider_id, mode).
	HardwarePG *sql.DB
	// LivePool provides live WebSocket session state and verified admission tuples.
	LivePool PoolSnapshotter
	// FlopSource optionally supplies cached eligible FLOP miners for the unified Season 1 board.
	FlopSource FlopSnapshotter
	// SeasonStart bounds SQLite credit scans to ts_utc >= SeasonStart when non-zero.
	SeasonStart time.Time
	// RefreshInterval controls background snapshot caching (default 20s).
	RefreshInterval time.Duration
	// Now overrides the wall clock in tests.
	Now func() time.Time
	// OnWarning receives non-fatal degraded-dependency errors (e.g. Postgres read failure).
	OnWarning func(msg string, err error)
}

// LeaderboardPayload is the read-only strictly anonymized response for GET /v1/stats/genesis-leaderboard.
type LeaderboardPayload struct {
	Season      int                    `json:"season"`
	SeasonName  string                 `json:"season_name"`
	GeneratedAt string                 `json:"generated_at"`
	StaleAfter  string                 `json:"stale_after"`
	Sprint      *SprintInfo            `json:"sprint,omitempty"`
	Race        *SprintRace            `json:"race,omitempty"`
	Highlights  *LeaderboardHighlights `json:"highlights,omitempty"`
	Summary     LeaderboardSummary     `json:"summary"`
	Nodes       []LeaderboardNode      `json:"nodes"`
	Methodology Methodology            `json:"methodology"`
}

// SprintInfo exposes the active 7-day Season 1 competition sprint window and Base USDC prize table.
type SprintInfo struct {
	Name          string `json:"name"`
	StartsAt      string `json:"starts_at"`
	EndsAt        string `json:"ends_at"`
	PrizePoolUSDC int    `json:"prize_pool_usdc"`
	PrizesUSDC    []int  `json:"prizes_usdc"`
}

// SprintRace exposes the daily cumulative points chart for Top 10 nodes across active sprint days.
type SprintRace struct {
	Days  []string         `json:"days"`
	Lines []SprintRaceLine `json:"lines"`
}

// SprintRaceLine is one Top-10 node's cumulative daily series and sprint rank metrics.
type SprintRaceLine struct {
	Handle        string    `json:"handle"`
	DisplayHandle string    `json:"display_handle,omitempty"`
	XHandle       string    `json:"x_handle,omitempty"`
	Values        []float64 `json:"values"`
	RankNow       int       `json:"rank_now"`
	BestRank      int       `json:"best_rank"`
	DaysAtTop     int       `json:"days_at_top"`
}

// LeaderboardHighlights exposes Top-3 lists for live speed, memory, 24h tokens, and hardware class leaders.
type LeaderboardHighlights struct {
	FastestLive     []HighlightEntry `json:"fastest_live"`
	HeaviestRigs    []HighlightEntry `json:"heaviest_rigs"`
	TopTokens24h    []HighlightEntry `json:"top_tokens_24h"`
	TopAppleSilicon []HighlightEntry `json:"top_apple_silicon"`
	TopNVIDIA       []HighlightEntry `json:"top_nvidia"`
	TopFLOP         []HighlightEntry `json:"top_flop,omitempty"`
}

// HighlightEntry is a compact anonymized projection for highlight cards.
type HighlightEntry struct {
	Handle         string  `json:"handle"`
	DisplayHandle  string  `json:"display_handle,omitempty"`
	XHandle        string  `json:"x_handle,omitempty"`
	ClaimStatus    string  `json:"claim_status,omitempty"`
	GPUTier        string  `json:"gpu_tier"`
	RAMGB          int     `json:"ram_gb"`
	HardwareClass  string  `json:"hardware_class"`
	WarmModel      string  `json:"warm_model,omitempty"`
	LiveTokS       float64 `json:"live_tok_s"`
	SpeedEstimated bool    `json:"speed_estimated,omitempty"`
	Tokens24h      int64   `json:"tokens_24h"`
	SettledGN      float64 `json:"settled_gn,omitempty"`
	GenesisPoints  float64 `json:"genesis_points"`
	WeeklyPoints   float64 `json:"weekly_points"`
	GenesisBadge   string  `json:"genesis_badge,omitempty"`
	Online         bool    `json:"online"`
}

// LeaderboardSummary aggregates public Season 1 participation without exposing internal IDs
// or exact aggregate USDC that could be differenced to reconstruct hidden bucketed nodes.
type LeaderboardSummary struct {
	GenesisSlotsTotal   int     `json:"genesis_slots_total"`
	GenesisSlotsClaimed int     `json:"genesis_slots_claimed"`
	EligibleNodesTotal  int     `json:"eligible_nodes_total"`
	NodesOnline         int     `json:"nodes_online"`
	AppleNodes          int     `json:"apple_nodes"`
	NVIDIANodes         int     `json:"nvidia_nodes"`
	FlopNodes           int     `json:"flop_nodes,omitempty"`
	FlopClaimedNodes    int     `json:"flop_claimed_nodes,omitempty"`
	FlopUnclaimedNodes  int     `json:"flop_unclaimed_nodes,omitempty"`
	Tokens24h           int64   `json:"tokens_24h"`
	TokensTotal         int64   `json:"tokens_total"`
	USDCEarnedBucket    string  `json:"usdc_earned_bucket"`
	TotalGenesisPoints  float64 `json:"total_genesis_points"`
}

// LeaderboardNode is a single anonymized node entry on the Season 1 leaderboard.
// Per SPEC-017 §6.1, per-node USDC earnings default to a bucketed range (`usdc_bucket`),
// and `usdc_earned` is null unless the provider opted into `provider_visibility.mode = 'exact'`.
type LeaderboardNode struct {
	Rank                int      `json:"rank"`
	Handle              string   `json:"handle"`
	DisplayHandle       string   `json:"display_handle,omitempty"`
	XHandle             string   `json:"x_handle,omitempty"`
	RankDelta24h        *int     `json:"rank_delta_24h,omitempty"`
	Source              string   `json:"source,omitempty"`
	ClaimStatus         string   `json:"claim_status,omitempty"`
	SS58Address         string   `json:"ss58_address,omitempty"`
	SS58Short           string   `json:"ss58_short,omitempty"`
	HardwareClass       string   `json:"hardware_class"`
	GPUTier             string   `json:"gpu_tier"`
	RAMGB               int      `json:"ram_gb"`
	Attested            bool     `json:"attested"`
	GenesisBadge        string   `json:"genesis_badge"`
	GenesisSlot         int      `json:"genesis_slot,omitempty"`
	Multiplier          int      `json:"multiplier"`
	ActiveTier          string   `json:"active_tier,omitempty"`
	CapGflopsPerSec     float64  `json:"cap_gflops_per_sec,omitempty"`
	SettledGN           float64  `json:"settled_gn,omitempty"`
	Tokens24h           int64    `json:"tokens_24h"`
	TokensTotal         int64    `json:"tokens_total"`
	LiveTokS            float64  `json:"live_tok_s"`
	SpeedEstimated      bool     `json:"speed_estimated,omitempty"`
	PrizeEligible       bool     `json:"prize_eligible,omitempty"`
	USDCBucket          string   `json:"usdc_bucket"`
	USDCEarned          *float64 `json:"usdc_earned"`
	ReferralBonusPoints float64  `json:"referral_bonus_points"`
	GenesisPoints       float64  `json:"genesis_points"`
	Online              bool     `json:"online"`
	Status              string   `json:"status"`
	LastActiveBucket    string   `json:"last_active_bucket"`
	WarmModel           string   `json:"warm_model,omitempty"`
	SlotsFree           int      `json:"slots_free,omitempty"`
	SlotsTotal          int      `json:"slots_total,omitempty"`
	Requests24h         int64    `json:"requests_24h"`
	RequestsTotal       int64    `json:"requests_total"`
	ActiveDays          int      `json:"active_days"`
	WeeklyPoints        float64  `json:"weekly_points"`
	MedalTier           string   `json:"medal_tier,omitempty"`
}

// Methodology documents the exact anti-farming rules exposed publicly.
type Methodology struct {
	Version               string `json:"version"`
	TrafficRule           string `json:"traffic_rule"`
	HardwareRequirements  string `json:"hardware_requirements"`
	GenesisMultiplierRule string `json:"genesis_multiplier_rule"`
	ReferralRule          string `json:"referral_rule"`
	AntiSelfDealingRule   string `json:"anti_self_dealing_rule"`
}

type schemaFlags struct {
	providerTokens              bool
	ledgerProviderIdentitySnaps bool
	referralIssuers             bool
	referralRedemptions         bool
	genesisSeason1Slots         bool
	genesisProviderProfiles     bool
	genesisLeaderboardSnapshots bool
}

type providerCandidate struct {
	providerID             string
	createdAt              time.Time
	hasCreatedAt           bool
	hasTokenRow            bool
	hasActiveToken         bool
	admittedChipNormalized string
	admittedMemoryGB       int
	attestationTier        string
	runtimeSource          string
	pgChipNormalized       string
	pgMemoryGB             int
	pgVerified             bool
	pgHasProfile           bool
	visibilityMode         string // "exact" or default "bucketed"
	online                 bool
	liveTokS               float64
	warmModel              string
	slotsFree              int
	slotsTotal             int
	lastHeartbeatAt        time.Time
	lastTokenUsedAt        time.Time

	hwSpec            HardwareSpec
	persistedSlot     *PersistedSlot
	tokens24h         int64
	tokensTotal       int64
	requests24h       int64
	requestsTotal     int64
	effectiveTokens   float64
	usdcCredits       int64
	weeklyCredits     int64
	activeDays        map[string]struct{}
	dailyCredits      map[string]int64
	dailyTokens       map[string]int64
	lastServedAt      time.Time
	genesisSlot       int
	multiplier        int
	readinessPts      float64
	baseMultipliedPts float64
	referralBonusPts  float64
	weeklyPts         float64
	totalPts          float64
}

// Compute builds a fresh anonymized Season 1 Genesis leaderboard snapshot.
func Compute(ctx context.Context, cfg Config) (*LeaderboardPayload, error) {
	payload, _, _, err := computeWithSnapshots(ctx, cfg, nil)
	return payload, err
}

func computeWithSnapshots(ctx context.Context, cfg Config, creditCache *billing.GenesisPaidCreditsCache) (*LeaderboardPayload, []SnapshotEntry, time.Time, error) {
	now := time.Now().UTC()
	if cfg.Now != nil {
		now = cfg.Now().UTC()
	}
	refresh := cfg.RefreshInterval
	if refresh <= 0 {
		refresh = 20 * time.Second
	}

	candidates := make(map[string]*providerCandidate)
	getOrCreate := func(pid string) *providerCandidate {
		pid = strings.TrimSpace(pid)
		if pid == "" {
			return nil
		}
		c, ok := candidates[pid]
		if !ok {
			c = &providerCandidate{
				providerID:   pid,
				activeDays:   make(map[string]struct{}),
				dailyCredits: make(map[string]int64),
				dailyTokens:  make(map[string]int64),
			}
			candidates[pid] = c
		}
		return c
	}

	var flags schemaFlags
	referralEdges := make(map[[2]string]struct{})
	persistedSlots := make(map[string]PersistedSlot)
	profiles := make(map[string]ProviderProfile)
	ranks24h := make(map[string]int)
	var providerOwners map[string]int64
	var providerWallets map[string]map[string]struct{}
	selfDealTablesOK := false

	if cfg.ReadDB != nil {
		var err error
		flags, err = inspectSchema(ctx, cfg.ReadDB)
		if err != nil {
			return nil, nil, now, fmt.Errorf("genesis inspect schema: %w", err)
		}

		if flags.providerTokens {
			if err := loadProviderTokens(ctx, cfg.ReadDB, getOrCreate); err != nil {
				return nil, nil, now, fmt.Errorf("genesis load tokens: %w", err)
			}
		}
		if flags.ledgerProviderIdentitySnaps {
			if err := loadIdentityRuntimeSources(ctx, cfg.ReadDB, candidates); err != nil {
				return nil, nil, now, fmt.Errorf("genesis load runtime sources: %w", err)
			}
		}
		if flags.referralIssuers && flags.referralRedemptions {
			if err := loadReferralEdges(ctx, cfg.ReadDB, referralEdges); err != nil {
				return nil, nil, now, fmt.Errorf("genesis load referral edges: %w", err)
			}
		}
		if flags.genesisSeason1Slots {
			loaded, _, err := loadPersistedSlots(ctx, cfg.ReadDB)
			if err != nil {
				return nil, nil, now, fmt.Errorf("genesis load slots: %w", err)
			}
			persistedSlots = loaded
			for pid, slot := range persistedSlots {
				slotCopy := slot
				c := getOrCreate(pid)
				c.persistedSlot = &slotCopy
			}
		}
		if flags.genesisProviderProfiles {
			loadedProfiles, err := LoadProfiles(ctx, cfg.ReadDB)
			if err != nil {
				return nil, nil, now, fmt.Errorf("genesis load profiles: %w", err)
			}
			profiles = loadedProfiles
		}
		if flags.genesisLeaderboardSnapshots {
			loadedRanks, err := LoadRank24hAgo(ctx, cfg.ReadDB, now)
			if err != nil {
				return nil, nil, now, fmt.Errorf("genesis load 24h ranks: %w", err)
			}
			ranks24h = loadedRanks
		}
		providerOwners, providerWallets, selfDealTablesOK, err = billing.ProvidersShareOwnerOrWallet(ctx, cfg.ReadDB)
		if err != nil {
			return nil, nil, now, fmt.Errorf("genesis load owner/wallet graph: %w", err)
		}
	}

	// Merge persistent hardware profiles and SPEC-017 visibility opt-ins from stats Postgres pool.
	// Fail closed when HardwarePG is configured and unreadable so Service.Refresh preserves
	// the prior healthy snapshot instead of publishing partial data, un-revoking hardware,
	// or misallocating permanent 2x slots.
	if cfg.HardwarePG != nil {
		if err := loadPostgresHardwareProfiles(ctx, cfg.HardwarePG, getOrCreate); err != nil {
			if cfg.OnWarning != nil {
				cfg.OnWarning("genesis postgres hardware profiles read failed", err)
			}
			return nil, nil, now, fmt.Errorf("genesis load postgres hardware profiles: %w", err)
		}
		if err := loadPostgresVisibilityModes(ctx, cfg.HardwarePG, candidates); err != nil {
			if cfg.OnWarning != nil {
				cfg.OnWarning("genesis postgres visibility read failed", err)
			}
			return nil, nil, now, fmt.Errorf("genesis load postgres visibility modes: %w", err)
		}
	}

	// Merge live WebSocket pool sessions using ONLY coordinator-verified
	// admission fields (AdmittedChipNormalized, AdmittedUnifiedMemoryGB,
	// AttestationTier gated by AttestationStatusAttested) plus live speed/online
	// state. Self-reported RAMGB and HardwareCapacity.Chip are NEVER trusted for
	// eligibility or thresholds.
	if cfg.LivePool != nil {
		for _, prov := range cfg.LivePool.Snapshot() {
			p := &prov
			if p.ProviderID == "" {
				continue
			}
			if p.AuthState == pool.AuthBearerlessDuplicate ||
				p.AuthState == pool.AuthSelfMinted ||
				p.AuthState == pool.AuthMintFailed ||
				p.AdmissionSandboxed {
				continue
			}
			c := getOrCreate(p.ProviderID)
			if strings.TrimSpace(p.AdmittedChipNormalized) != "" {
				c.admittedChipNormalized = strings.TrimSpace(p.AdmittedChipNormalized)
			}
			if p.AdmittedUnifiedMemoryGB > 0 {
				c.admittedMemoryGB = p.AdmittedUnifiedMemoryGB
			}
			if strings.TrimSpace(p.RuntimeSource) != "" {
				c.runtimeSource = strings.TrimSpace(p.RuntimeSource)
			}
			if p.AttestationStatus == pool.AttestationStatusAttested && strings.TrimSpace(p.AttestationTier) != "" {
				c.attestationTier = strings.TrimSpace(p.AttestationTier)
			}
			if isSessionOnline(p) {
				c.online = true
				tps := p.ThroughputTPSSinceLast
				if tps <= 0 {
					tps = p.ThroughputTPSEstimate
				}
				if tps > c.liveTokS {
					c.liveTokS = round1(tps)
				}
				if m := strings.TrimSpace(p.ModelID); m != "" {
					c.warmModel = m
				}
				if p.SlotsTotal > c.slotsTotal {
					c.slotsTotal = p.SlotsTotal
				}
				if p.SlotsFree > c.slotsFree {
					c.slotsFree = p.SlotsFree
				}
				if p.LastHeartbeatAt.After(c.lastHeartbeatAt) {
					c.lastHeartbeatAt = p.LastHeartbeatAt
				}
			}
		}
	}

	// Query strictly paid, non-self-dealing, attempt-deduplicated verified credits
	// via canonical billing owner (ADR-002) over the read-only SQLite pool.
	if cfg.ReadDB != nil {
		var rows []billing.GenesisPaidCreditRow
		var err error
		if creditCache != nil {
			rows, err = creditCache.Query(ctx, cfg.ReadDB, cfg.SeasonStart)
		} else {
			rows, err = billing.QueryGenesisPaidCredits(ctx, cfg.ReadDB, cfg.SeasonStart)
		}
		if err != nil {
			return nil, nil, now, fmt.Errorf("genesis query paid credits: %w", err)
		}
		cutoff24h := now.Add(-24 * time.Hour)
		cutoff7d := now.Add(-7 * 24 * time.Hour)
		for _, r := range rows {
			c, ok := candidates[r.ProviderID]
			if !ok {
				continue
			}
			totalTok := r.PromptTokens + r.CompletionTokens
			c.tokensTotal += totalTok
			c.requestsTotal++
			c.effectiveTokens += billing.EffectiveGenesisTokens(r.PromptTokens, r.CompletionTokens)
			c.usdcCredits += r.ProviderCredits

			if ts, ok := parseFlexTime(r.TSUTC); ok {
				day := ts.UTC().Format("2006-01-02")
				if !ts.Before(cutoff24h) {
					c.tokens24h += totalTok
					c.requests24h++
				}
				if !ts.Before(cutoff7d) {
					c.weeklyCredits += r.ProviderCredits
				}
				c.activeDays[day] = struct{}{}
				c.dailyCredits[day] += r.ProviderCredits
				c.dailyTokens[day] += totalTok
				if ts.After(c.lastServedAt) {
					c.lastServedAt = ts
				}
			}
		}
	}

	// Classify hardware strictly from coordinator-verified telemetry, while
	// keeping active (non-revoked) permanent slot holders on the board when offline.
	// Revoked tokens, explicitly revoked slots, or revoked Postgres hardware trust
	// strip eligibility and remove the node from the public board.
	eligible := make([]*providerCandidate, 0, len(candidates))
	for _, c := range candidates {
		revokedToken := flags.providerTokens && c.hasTokenRow && !c.hasActiveToken
		revokedSlot := c.persistedSlot != nil && c.persistedSlot.RevokedAtUTC != ""
		revokedHardware := c.pgHasProfile && !c.pgVerified
		if revokedToken || revokedSlot || revokedHardware {
			continue
		}

		c.hwSpec = NormalizeHardware(VerifiedHardwareInput{
			AdmittedChipNormalized: c.admittedChipNormalized,
			AdmittedMemoryGB:       c.admittedMemoryGB,
			AttestationTier:        c.attestationTier,
			RuntimeSource:          c.runtimeSource,
			PGChipNormalized:       c.pgChipNormalized,
			PGMemoryGB:             c.pgMemoryGB,
			PGVerified:             c.pgVerified,
		})
		if c.persistedSlot != nil {
			if !c.hwSpec.Eligible {
				c.hwSpec = HardwareSpec{
					Class:    c.persistedSlot.HardwareClass,
					GPUTier:  c.persistedSlot.GPUTier,
					MemoryGB: c.persistedSlot.RAMGB,
					Attested: true,
					Eligible: true,
				}
			}
			eligible = append(eligible, c)
			continue
		}
		if !c.hwSpec.Eligible {
			continue
		}
		eligible = append(eligible, c)
	}

	// Order candidates deterministically by registration timestamp for claiming any remaining permanent slots.
	byJoinOrder := make([]*providerCandidate, len(eligible))
	copy(byJoinOrder, eligible)
	sort.Slice(byJoinOrder, func(i, j int) bool {
		ci, cj := byJoinOrder[i], byJoinOrder[j]
		if ci.hasCreatedAt != cj.hasCreatedAt {
			return ci.hasCreatedAt
		}
		if ci.hasCreatedAt && !ci.createdAt.Equal(cj.createdAt) {
			return ci.createdAt.Before(cj.createdAt)
		}
		return ci.providerID < cj.providerID
	})

	if flags.genesisSeason1Slots && cfg.SlotWriteDB != nil {
		if err := claimNewSlots(ctx, cfg.SlotWriteDB, byJoinOrder, persistedSlots, now); err != nil {
			if cfg.OnWarning != nil {
				cfg.OnWarning("genesis slot claim failed", err)
			}
		}
	}

	eligibleByID := make(map[string]*providerCandidate, len(eligible))
	slotsClaimed := 0
	if flags.genesisSeason1Slots {
		// Total allocated slots (including burned/revoked slots) caps total supply at 100.
		slotsClaimed = len(persistedSlots)
		for _, c := range byJoinOrder {
			eligibleByID[c.providerID] = c
			if s, ok := persistedSlots[c.providerID]; ok && s.Slot > 0 && s.Slot <= GenesisSlotsTotal && s.RevokedAtUTC == "" {
				c.genesisSlot = s.Slot
				c.multiplier = GenesisMultiplierValue
			} else {
				c.multiplier = 1
			}
		}
	} else {
		for idx, c := range byJoinOrder {
			eligibleByID[c.providerID] = c
			if idx < GenesisSlotsTotal {
				c.genesisSlot = idx + 1
				c.multiplier = GenesisMultiplierValue
				slotsClaimed++
			} else {
				c.multiplier = 1
			}
		}
	}

	for _, c := range eligible {
		uptimeWeight := 1.0 + math.Min(0.20, float64(len(c.activeDays))*0.02)
		if c.usdcCredits > 0 {
			// USD-denominated scoring: 1,000 pts per $1.00 of verified settled ProviderCredits
			// (eliminates cheap-model wash-trade arbitrage across rate-card tiers).
			baseUSD := float64(c.usdcCredits) / CreditsPerUSDC
			c.baseMultipliedPts = (baseUSD * 1000.0) * uptimeWeight * float64(c.multiplier)
		}
		if c.online {
			// Hardware-weighted 1x online readiness (25–150 pts, never multiplied by 2x Genesis).
			c.readinessPts = computeReadinessPoints(c)
		}
		weeklyBase := (float64(c.weeklyCredits) / CreditsPerUSDC) * 1000.0 * uptimeWeight * float64(c.multiplier)
		c.weeklyPts = round2(weeklyBase + c.readinessPts)
	}

	// 10% Node Referral Bonus: strictly 1st-hop and fail-closed if ownership/wallet tables are absent.
	if selfDealTablesOK {
		for edge := range referralEdges {
			referrerID, referredID := edge[0], edge[1]
			referrer := eligibleByID[referrerID]
			referred := eligibleByID[referredID]
			if referrer == nil || referred == nil || referred.baseMultipliedPts <= 0 {
				continue
			}
			if sharesOwnerOrWallet(referrerID, referredID, providerOwners, providerWallets) {
				continue
			}
			referrer.referralBonusPts += ReferralBonusRate * referred.baseMultipliedPts
		}
	}

	var summary LeaderboardSummary
	summary.GenesisSlotsTotal = GenesisSlotsTotal
	summary.GenesisSlotsClaimed = slotsClaimed
	summary.EligibleNodesTotal = len(eligible)

	var totalUSDCEarned float64
	for _, c := range eligible {
		c.referralBonusPts = round2(c.referralBonusPts)
		c.totalPts = round2(c.readinessPts + c.baseMultipliedPts + c.referralBonusPts)
		c.weeklyPts = round2(c.weeklyPts + c.referralBonusPts)

		if c.online {
			summary.NodesOnline++
		}
		switch c.hwSpec.Class {
		case HardwareClassAppleSilicon:
			summary.AppleNodes++
		case HardwareClassNVIDIA:
			summary.NVIDIANodes++
		}
		summary.Tokens24h += c.tokens24h
		summary.TokensTotal += c.tokensTotal
		totalUSDCEarned += float64(c.usdcCredits) / CreditsPerUSDC
		summary.TotalGenesisPoints += c.totalPts
	}
	summary.USDCEarnedBucket = formatSummaryUSDCBucket(totalUSDCEarned)
	summary.TotalGenesisPoints = round2(summary.TotalGenesisPoints)

	sort.Slice(eligible, func(i, j int) bool {
		a, b := eligible[i], eligible[j]
		if a.totalPts != b.totalPts {
			return a.totalPts > b.totalPts
		}
		if a.online != b.online {
			return a.online
		}
		if a.tokensTotal != b.tokensTotal {
			return a.tokensTotal > b.tokensTotal
		}
		if a.liveTokS != b.liveTokS {
			return a.liveTokS > b.liveTokS
		}
		if a.genesisSlot != b.genesisSlot {
			if a.genesisSlot == 0 {
				return false
			}
			if b.genesisSlot == 0 {
				return true
			}
			return a.genesisSlot < b.genesisSlot
		}
		return PseudonymizeNodeHandle(a.providerID) < PseudonymizeNodeHandle(b.providerID)
	})

	limit := min(len(eligible), DefaultLeaderboardLimit)
	nodes := make([]LeaderboardNode, 0, limit)
	for i := 0; i < limit; i++ {
		c := eligible[i]
		badge := ""
		if c.multiplier == GenesisMultiplierValue {
			badge = "2x_genesis"
		}
		status := "offline"
		if c.online {
			status = "online"
		}
		usdc := round4(float64(c.usdcCredits) / CreditsPerUSDC)
		var exactUSDC *float64
		if c.visibilityMode == "exact" {
			v := usdc
			exactUSDC = &v
		}
		medal := "pioneer"
		switch {
		case i < 3 && c.usdcCredits >= 1_000_000 && c.tokensTotal >= 100_000:
			medal = "grandmaster"
		case i < 10 && c.usdcCredits >= 250_000 && c.tokensTotal >= 25_000:
			medal = "master"
		case c.tokensTotal > 0 || c.online:
			medal = "contributor"
		}
		var displayHandle, xHandle string
		if prof, ok := profiles[c.providerID]; ok {
			displayHandle = prof.DisplayHandle
			xHandle = prof.XHandle
		}
		var rankDelta24h *int
		if prevRank, ok := ranks24h[c.providerID]; ok && prevRank > 0 {
			delta := prevRank - (i + 1)
			rankDelta24h = &delta
		}
		nodes = append(nodes, LeaderboardNode{
			Rank:                i + 1,
			Handle:              PseudonymizeNodeHandle(c.providerID),
			DisplayHandle:       displayHandle,
			XHandle:             xHandle,
			RankDelta24h:        rankDelta24h,
			Source:              "malibu",
			HardwareClass:       c.hwSpec.Class,
			GPUTier:             c.hwSpec.GPUTier,
			RAMGB:               c.hwSpec.MemoryGB,
			Attested:            c.hwSpec.Attested,
			GenesisBadge:        badge,
			GenesisSlot:         c.genesisSlot,
			Multiplier:          c.multiplier,
			Tokens24h:           c.tokens24h,
			TokensTotal:         c.tokensTotal,
			LiveTokS:            c.liveTokS,
			PrizeEligible:       true,
			USDCBucket:          formatUSDCBucket(usdc),
			USDCEarned:          exactUSDC,
			ReferralBonusPoints: c.referralBonusPts,
			GenesisPoints:       c.totalPts,
			Online:              c.online,
			Status:              status,
			LastActiveBucket:    activityBucket(now, c),
			WarmModel:           c.warmModel,
			SlotsFree:           c.slotsFree,
			SlotsTotal:          c.slotsTotal,
			Requests24h:         c.requests24h,
			RequestsTotal:       c.requestsTotal,
			ActiveDays:          len(c.activeDays),
			WeeklyPoints:        c.weeklyPts,
			MedalTier:           medal,
		})
	}

	if cfg.FlopSource != nil {
		flopNodes := cfg.FlopSource.UnifiedNodes()
		if len(flopNodes) > 0 {
			nodes = mergeFlopIntoUnifiedLeaderboard(nodes, flopNodes, &summary)
		}
	}

	sprint := activeSprint(now)

	rankedSnapshots := make([]SnapshotEntry, 0, len(eligible))
	for i, c := range eligible {
		rankedSnapshots = append(rankedSnapshots, SnapshotEntry{
			ProviderID:    c.providerID,
			Rank:          i + 1,
			GenesisPoints: c.totalPts,
			WeeklyPoints:  c.weeklyPts,
		})
	}

	return &LeaderboardPayload{
		Season:      SeasonNumber,
		SeasonName:  SeasonName,
		GeneratedAt: now.Format(time.RFC3339),
		StaleAfter:  now.Add(refresh * 2).Format(time.RFC3339),
		Sprint:      sprint,
		Race:        buildSprintRace(eligible, profiles, sprint, now),
		Highlights:  buildHighlightsFromNodes(nodes),
		Summary:     summary,
		Nodes:       nodes,
		Methodology: Methodology{
			Version:               "genesis-s1-v4",
			TrafficRule:           "Paid inference scores 1,000 pts per $1.00 of verified settled provider credits (multiplied by active-day streak up to 1.2x and 2x Genesis). Online verified nodes also receive a hardware-weighted 1x online readiness score (25-150 pts, scaling with verified RAM/VRAM tier, live tok/s, warm model, and active days). Eligible anti-wash-filtered FLOP miners score on the same unified scale with 25-150 readiness pts from continuous capacity (reported GFLOP/s, active model, and blended 24h/7d uptime, falling back to VRAM and speed when capacity is absent), plus up to 500 log-scaled pts from verified settled GN volume and 5x gateway-routed / 10x native active points once claimed. Demo traffic, free daily allowances, and owner self-tests earn 0 inference points.",
			HardwareRequirements:  "Open to verified Apple Silicon (8 GB+ unified memory; 32 GB+ / 64 GB+ recommended), coordinator-verified NVIDIA nodes (16 GB+ GPU VRAM), and anti-wash-filtered FLOP testnet miners (Top-3 sprint prizes won by unclaimed FLOP miners are held until claimed via sr25519 + Base wallet bind).",
			GenesisMultiplierRule: "The first 100 eligible verified Apple Silicon and NVIDIA (16 GB+) nodes claim permanent Season 1 2x Genesis slots (revocable only if token custody or hardware trust is revoked).",
			ReferralRule:          "Referring another verified Apple Silicon or NVIDIA (16 GB+) node earns +10% bonus Genesis Points on that node's base Season 1 points.",
			AntiSelfDealingRule:   "Requests and referrals between accounts sharing a verified owner identity, payout/deposit wallet, or referral cluster are automatically excluded from points.",
		},
	}, rankedSnapshots, now, nil
}

func computeReadinessPoints(c *providerCandidate) float64 {
	if c == nil || !c.online {
		return 0
	}
	const base = 25.0
	var ramBonus float64
	switch {
	case c.hwSpec.MemoryGB >= 192:
		ramBonus = 60.0
	case c.hwSpec.MemoryGB >= 96:
		ramBonus = 40.0
	case c.hwSpec.MemoryGB >= 48:
		ramBonus = 25.0
	case c.hwSpec.MemoryGB >= 24:
		ramBonus = 12.0
	}
	speedBonus := math.Min(25.0, math.Max(0, c.liveTokS)*0.5)
	modelBonus := 0.0
	if strings.TrimSpace(c.warmModel) != "" {
		modelBonus = 15.0
	}
	streakBonus := math.Min(25.0, float64(len(c.activeDays))*5.0)
	return round2(math.Min(150.0, base+ramBonus+speedBonus+modelBonus+streakBonus))
}

func buildSprintRace(eligible []*providerCandidate, profiles map[string]ProviderProfile, sprint *SprintInfo, now time.Time) *SprintRace {
	today := now.UTC().Format("2006-01-02")
	var days []string
	if sprint != nil {
		sprintStart, okStart := parseFlexTime(sprint.StartsAt)
		sprintEnd, okEnd := parseFlexTime(sprint.EndsAt)
		if okStart && okEnd && sprintEnd.After(sprintStart) {
			startDay := sprintStart.UTC().Truncate(24 * time.Hour)
			lastSprintDay := sprintEnd.Add(-time.Second).UTC().Truncate(24 * time.Hour)
			todayDay := now.UTC().Truncate(24 * time.Hour)
			if todayDay.Before(startDay) {
				days = []string{today}
			} else {
				endDay := todayDay
				if endDay.After(lastSprintDay) {
					endDay = lastSprintDay
				}
				for d := startDay; !d.After(endDay); d = d.Add(24 * time.Hour) {
					days = append(days, d.Format("2006-01-02"))
				}
			}
		}
	}
	if len(days) == 0 {
		days = []string{today}
	}

	sprintStartDay := days[0]

	type raceRankKey struct {
		pts    float64
		total  float64
		tokens int64
		slot   int
		handle string
	}
	raceRankLess := func(a, b raceRankKey) bool {
		if a.pts != b.pts {
			return a.pts > b.pts
		}
		if a.total != b.total {
			return a.total > b.total
		}
		if a.tokens != b.tokens {
			return a.tokens > b.tokens
		}
		if a.slot != b.slot {
			if a.slot == 0 {
				return false
			}
			if b.slot == 0 {
				return true
			}
			return a.slot < b.slot
		}
		return a.handle < b.handle
	}

	ranked := make([]*providerCandidate, len(eligible))
	copy(ranked, eligible)
	sort.Slice(ranked, func(i, j int) bool {
		a, b := ranked[i], ranked[j]
		return raceRankLess(
			raceRankKey{pts: a.weeklyPts, total: a.totalPts, tokens: a.tokensTotal, slot: a.genesisSlot, handle: PseudonymizeNodeHandle(a.providerID)},
			raceRankKey{pts: b.weeklyPts, total: b.totalPts, tokens: b.tokensTotal, slot: b.genesisSlot, handle: PseudonymizeNodeHandle(b.providerID)},
		)
	})

	topN := min(10, len(ranked))
	lines := make([]SprintRaceLine, topN)
	for i := 0; i < topN; i++ {
		c := ranked[i]
		var displayHandle, xHandle string
		if prof, ok := profiles[c.providerID]; ok {
			displayHandle = prof.DisplayHandle
			xHandle = prof.XHandle
		}
		lines[i] = SprintRaceLine{
			Handle:        PseudonymizeNodeHandle(c.providerID),
			DisplayHandle: displayHandle,
			XHandle:       xHandle,
			Values:        make([]float64, len(days)),
			RankNow:       i + 1,
		}
	}
	if topN == 0 {
		return &SprintRace{
			Days:  days,
			Lines: lines,
		}
	}

	type dayScore struct {
		idx int
		key raceRankKey
	}
	topIndexByPID := make(map[string]int, topN)
	for i := 0; i < topN; i++ {
		topIndexByPID[ranked[i].providerID] = i
	}

	scratch := make([]dayScore, len(ranked))
	for di, day := range days {
		if day == today {
			for pos, c := range ranked {
				if lineIdx, ok := topIndexByPID[c.providerID]; ok {
					lines[lineIdx].Values[di] = c.weeklyPts
					r := pos + 1
					if lines[lineIdx].BestRank == 0 || r < lines[lineIdx].BestRank {
						lines[lineIdx].BestRank = r
					}
					if r == 1 {
						lines[lineIdx].DaysAtTop++
					}
				}
			}
			continue
		}

		for idx, c := range ranked {
			var cumCredits, cumTokens int64
			for rowDay, cr := range c.dailyCredits {
				if rowDay >= sprintStartDay && rowDay <= day {
					cumCredits += cr
				}
			}
			for rowDay, tok := range c.dailyTokens {
				if rowDay >= sprintStartDay && rowDay <= day {
					cumTokens += tok
				}
			}
			activeUpTo := 0
			for activeDay := range c.activeDays {
				if activeDay >= sprintStartDay && activeDay <= day {
					activeUpTo++
				}
			}
			pts := 0.0
			if cumCredits > 0 {
				uptimeWeight := 1.0 + math.Min(0.20, float64(activeUpTo)*0.02)
				pts = round2((float64(cumCredits) / CreditsPerUSDC) * 1000.0 * uptimeWeight * float64(c.multiplier))
			}
			scratch[idx] = dayScore{
				idx: idx,
				key: raceRankKey{
					pts:    pts,
					total:  c.totalPts,
					tokens: cumTokens,
					slot:   c.genesisSlot,
					handle: PseudonymizeNodeHandle(c.providerID),
				},
			}
		}
		sort.Slice(scratch, func(i, j int) bool {
			return raceRankLess(scratch[i].key, scratch[j].key)
		})
		for pos, ds := range scratch {
			pid := ranked[ds.idx].providerID
			if lineIdx, ok := topIndexByPID[pid]; ok {
				lines[lineIdx].Values[di] = ds.key.pts
				r := pos + 1
				if lines[lineIdx].BestRank == 0 || r < lines[lineIdx].BestRank {
					lines[lineIdx].BestRank = r
				}
				if r == 1 {
					lines[lineIdx].DaysAtTop++
				}
			}
		}
	}

	return &SprintRace{
		Days:  days,
		Lines: lines,
	}
}

func formatFlopGPUTier(capGflops float64, vramGB int) string {
	hasTflops := capGflops >= 1000
	hasVRAM := vramGB > 0
	switch {
	case hasTflops && hasVRAM:
		return fmt.Sprintf("FLOP %.0f TF/s · %d GB+", capGflops/1000.0, vramGB)
	case hasTflops:
		return fmt.Sprintf("FLOP %.0f TF/s", capGflops/1000.0)
	case hasVRAM:
		return fmt.Sprintf("FLOP GPU · %d GB+", vramGB)
	default:
		return "FLOP GPU"
	}
}

func computeFlopUnifiedPoints(fn FlopLeaderboardNode) float64 {
	isFinitePos := func(v float64) bool {
		return v > 0 && !math.IsNaN(v) && !math.IsInf(v, 0)
	}
	if fn.SettledGN == 0 && !isFinitePos(fn.CapGflopsPerSec) && fn.EstimatedVRAMGB == 0 && fn.EstimatedTokS == 0 && isFinitePos(fn.TotalPoints) {
		return round2(fn.TotalPoints)
	}
	var capBonus float64
	if isFinitePos(fn.CapGflopsPerSec) {
		capBonus = math.Min(85.0, 45.0*math.Log10(1.0+fn.CapGflopsPerSec/25000.0))
	} else {
		var ramBonus float64
		switch {
		case fn.EstimatedVRAMGB >= 192:
			ramBonus = 60.0
		case fn.EstimatedVRAMGB >= 96:
			ramBonus = 40.0
		case fn.EstimatedVRAMGB >= 48:
			ramBonus = 25.0
		case fn.EstimatedVRAMGB >= 24:
			ramBonus = 12.0
		case fn.EstimatedVRAMGB >= 16:
			ramBonus = 6.0
		}
		tokS := fn.EstimatedTokS
		if math.IsNaN(tokS) || math.IsInf(tokS, 0) || tokS < 0 {
			tokS = 0
		}
		speedBonus := math.Min(25.0, tokS*0.5)
		capBonus = ramBonus + speedBonus
	}
	modelBonus := 0.0
	if strings.TrimSpace(fn.Model) != "" {
		modelBonus = 15.0
	}
	live7d := fn.Live7d
	if math.IsNaN(live7d) || math.IsInf(live7d, 0) {
		live7d = 0
	}
	var uptimeFrac float64
	if isFinitePos(fn.Ready24h) {
		uptimeFrac = math.Max(0, math.Min(1.0, 0.5*fn.Ready24h+0.5*live7d))
	} else {
		uptimeFrac = math.Max(0, math.Min(1.0, live7d))
	}
	uptimeBonus := math.Min(25.0, uptimeFrac*25.0)
	readinessPts := math.Min(150.0, 25.0+capBonus+modelBonus+uptimeBonus)

	effSettleRate := fn.SettleRate
	if math.IsNaN(effSettleRate) || effSettleRate <= 0 {
		effSettleRate = 1.0
	} else if effSettleRate > 1.0 {
		effSettleRate = 1.0
	}
	volumePts := 0.0
	if isFinitePos(fn.SettledGN) {
		volumePts = math.Min(500.0, 80.0*math.Log10(1.0+fn.SettledGN/1_000_000.0)*effSettleRate)
	}
	activePts := fn.ActivePoints
	if math.IsNaN(activePts) || math.IsInf(activePts, 0) || activePts < 0 {
		activePts = 0
	}
	return round2(readinessPts + volumePts + activePts)
}

func mergeFlopIntoUnifiedLeaderboard(native []LeaderboardNode, flopMiners []FlopLeaderboardNode, summary *LeaderboardSummary) []LeaderboardNode {
	merged := make([]LeaderboardNode, 0, len(native)+len(flopMiners))
	merged = append(merged, native...)

	seenSS58 := make(map[string]struct{}, len(flopMiners))
	for _, fn := range flopMiners {
		if fn.SS58Address != "" {
			if _, dup := seenSS58[fn.SS58Address]; dup {
				continue
			}
			seenSS58[fn.SS58Address] = struct{}{}
		}
		handle := strings.TrimSpace(fn.Handle)
		if handle == "" {
			handle = strings.TrimSpace(fn.SS58Short)
		}
		if handle == "" {
			continue
		}
		claimStatus := strings.ToLower(strings.TrimSpace(fn.ClaimStatus))
		if claimStatus != "claimed" {
			claimStatus = "unclaimed"
		}
		totalPts := computeFlopUnifiedPoints(fn)
		weeklyPts := totalPts
		mult := max(1, fn.ActiveMultiplier)
		status := "offline"
		lastActive := "<24h"
		if fn.Online {
			status = "online"
			lastActive = "live"
		}
		var delta *int
		if fn.RankDelta24h != 0 {
			d := fn.RankDelta24h
			delta = &d
		}
		summary.EligibleNodesTotal++
		summary.FlopNodes++
		if claimStatus == "claimed" {
			summary.FlopClaimedNodes++
		} else {
			summary.FlopUnclaimedNodes++
		}
		if fn.Online {
			summary.NodesOnline++
		}
		summary.TotalGenesisPoints = round2(summary.TotalGenesisPoints + totalPts)

		merged = append(merged, LeaderboardNode{
			Handle:           handle,
			DisplayHandle:    strings.TrimSpace(fn.DisplayHandle),
			XHandle:          strings.TrimSpace(fn.XHandle),
			RankDelta24h:     delta,
			Source:           "flop",
			ClaimStatus:      claimStatus,
			SS58Address:      fn.SS58Address,
			SS58Short:        fn.SS58Short,
			HardwareClass:    HardwareClassFLOP,
			GPUTier:          formatFlopGPUTier(fn.CapGflopsPerSec, fn.EstimatedVRAMGB),
			RAMGB:            fn.EstimatedVRAMGB,
			Attested:         false,
			Multiplier:       mult,
			ActiveTier:       fn.ActiveTier,
			CapGflopsPerSec:  round1(fn.CapGflopsPerSec),
			SettledGN:        math.Round(fn.SettledGN),
			LiveTokS:         round1(fn.EstimatedTokS),
			SpeedEstimated:   fn.SpeedEstimated,
			PrizeEligible:    true,
			USDCBucket:       "$0",
			GenesisPoints:    totalPts,
			WeeklyPoints:     weeklyPts,
			Online:           fn.Online,
			Status:           status,
			LastActiveBucket: lastActive,
			WarmModel:        strings.TrimSpace(fn.Model),
			RequestsTotal:    fn.SettledCount,
			MedalTier:        "contributor",
		})
	}

	sort.Slice(merged, func(i, j int) bool {
		a, b := merged[i], merged[j]
		if a.GenesisPoints != b.GenesisPoints {
			return a.GenesisPoints > b.GenesisPoints
		}
		if a.Online != b.Online {
			return a.Online
		}
		if a.TokensTotal != b.TokensTotal {
			return a.TokensTotal > b.TokensTotal
		}
		if a.SettledGN != b.SettledGN {
			return a.SettledGN > b.SettledGN
		}
		if a.LiveTokS != b.LiveTokS {
			return a.LiveTokS > b.LiveTokS
		}
		return a.Handle < b.Handle
	})

	if len(merged) > UnifiedLeaderboardLimit {
		// Always retain all native Malibu nodes plus the highest-ranked FLOP miners up to the limit.
		kept := make([]LeaderboardNode, 0, UnifiedLeaderboardLimit)
		flopSlots := max(0, UnifiedLeaderboardLimit-len(native))
		for _, n := range merged {
			if n.Source != "flop" {
				kept = append(kept, n)
			} else if flopSlots > 0 {
				kept = append(kept, n)
				flopSlots--
			}
		}
		merged = kept
	}

	for i := range merged {
		merged[i].Rank = i + 1
	}
	return merged
}

func buildHighlightsFromNodes(nodes []LeaderboardNode) *LeaderboardHighlights {
	toEntry := func(n LeaderboardNode) HighlightEntry {
		return HighlightEntry{
			Handle:         n.Handle,
			DisplayHandle:  n.DisplayHandle,
			XHandle:        n.XHandle,
			ClaimStatus:    n.ClaimStatus,
			GPUTier:        n.GPUTier,
			RAMGB:          n.RAMGB,
			HardwareClass:  n.HardwareClass,
			WarmModel:      n.WarmModel,
			LiveTokS:       n.LiveTokS,
			SpeedEstimated: n.SpeedEstimated,
			Tokens24h:      n.Tokens24h,
			SettledGN:      n.SettledGN,
			GenesisPoints:  n.GenesisPoints,
			WeeklyPoints:   n.WeeklyPoints,
			GenesisBadge:   n.GenesisBadge,
			Online:         n.Online,
		}
	}

	top3 := func(filter func(LeaderboardNode) bool, less func(a, b LeaderboardNode) bool) []HighlightEntry {
		filtered := make([]LeaderboardNode, 0)
		for _, n := range nodes {
			if filter(n) {
				filtered = append(filtered, n)
			}
		}
		sort.SliceStable(filtered, func(i, j int) bool {
			return less(filtered[i], filtered[j])
		})
		n := min(3, len(filtered))
		out := make([]HighlightEntry, 0, n)
		for i := 0; i < n; i++ {
			out = append(out, toEntry(filtered[i]))
		}
		return out
	}

	return &LeaderboardHighlights{
		FastestLive: top3(
			func(n LeaderboardNode) bool { return n.Online && n.LiveTokS > 0 },
			func(a, b LeaderboardNode) bool {
				if a.LiveTokS != b.LiveTokS {
					return a.LiveTokS > b.LiveTokS
				}
				return a.GenesisPoints > b.GenesisPoints
			},
		),
		HeaviestRigs: top3(
			func(n LeaderboardNode) bool { return n.Online && n.RAMGB > 0 },
			func(a, b LeaderboardNode) bool {
				if a.RAMGB != b.RAMGB {
					return a.RAMGB > b.RAMGB
				}
				if a.LiveTokS != b.LiveTokS {
					return a.LiveTokS > b.LiveTokS
				}
				return a.GenesisPoints > b.GenesisPoints
			},
		),
		TopTokens24h: top3(
			func(n LeaderboardNode) bool { return n.Tokens24h > 0 },
			func(a, b LeaderboardNode) bool {
				if a.Tokens24h != b.Tokens24h {
					return a.Tokens24h > b.Tokens24h
				}
				return a.GenesisPoints > b.GenesisPoints
			},
		),
		TopAppleSilicon: top3(
			func(n LeaderboardNode) bool { return n.HardwareClass == HardwareClassAppleSilicon },
			func(a, b LeaderboardNode) bool {
				if a.WeeklyPoints != b.WeeklyPoints {
					return a.WeeklyPoints > b.WeeklyPoints
				}
				return a.GenesisPoints > b.GenesisPoints
			},
		),
		TopNVIDIA: top3(
			func(n LeaderboardNode) bool { return n.HardwareClass == HardwareClassNVIDIA },
			func(a, b LeaderboardNode) bool {
				if a.WeeklyPoints != b.WeeklyPoints {
					return a.WeeklyPoints > b.WeeklyPoints
				}
				return a.GenesisPoints > b.GenesisPoints
			},
		),
		TopFLOP: top3(
			func(n LeaderboardNode) bool { return n.HardwareClass == HardwareClassFLOP },
			func(a, b LeaderboardNode) bool {
				if a.WeeklyPoints != b.WeeklyPoints {
					return a.WeeklyPoints > b.WeeklyPoints
				}
				return a.GenesisPoints > b.GenesisPoints
			},
		),
	}
}

func formatUSDCBucket(usd float64) string {
	switch {
	case usd <= 0:
		return "$0"
	case usd < 1:
		return "<$1"
	case usd < 10:
		return "$1-$10"
	case usd < 100:
		return "$10-$100"
	case usd < 1000:
		return "$100-$1K"
	default:
		return "$1K+"
	}
}

func formatSummaryUSDCBucket(usd float64) string {
	switch {
	case usd <= 0:
		return "$0"
	case usd < 10:
		return "<$10"
	case usd < 100:
		return "$10-$100"
	case usd < 1000:
		return "$100-$1K"
	case usd < 10000:
		return "$1K-$10K"
	default:
		return "$10K+"
	}
}

func isSessionOnline(p *pool.Provider) bool {
	if p == nil {
		return false
	}
	return p.State == pool.StateReady || p.State == pool.StateBusy || p.State == pool.StateDegraded
}

func inspectSchema(ctx context.Context, db *sql.DB) (schemaFlags, error) {
	rows, err := db.QueryContext(ctx, `SELECT name FROM sqlite_master WHERE type IN ('table', 'view')`)
	if err != nil {
		return schemaFlags{}, err
	}
	defer rows.Close()

	present := make(map[string]bool)
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return schemaFlags{}, err
		}
		present[strings.ToLower(strings.TrimSpace(name))] = true
	}
	if err := rows.Err(); err != nil {
		return schemaFlags{}, err
	}

	return schemaFlags{
		providerTokens:              present["provider_tokens"],
		ledgerProviderIdentitySnaps: present["ledger_provider_identity_snapshots"],
		referralIssuers:             present["referral_issuers"],
		referralRedemptions:         present["referral_redemptions"],
		genesisSeason1Slots:         present["genesis_season1_slots"],
		genesisProviderProfiles:     present["genesis_provider_profiles"],
		genesisLeaderboardSnapshots: present["genesis_leaderboard_snapshots"],
	}, nil
}

func loadProviderTokens(ctx context.Context, db *sql.DB, getOrCreate func(string) *providerCandidate) error {
	rows, err := db.QueryContext(ctx, `
SELECT provider_id,
       MIN(created_at) AS first_created,
       MAX(CASE WHEN revoked_at IS NULL THEN 1 ELSE 0 END) AS has_active,
       MAX(COALESCE(last_used_at, '')) AS last_used
  FROM provider_tokens
 GROUP BY provider_id`)
	if err != nil {
		return err
	}
	defer rows.Close()

	for rows.Next() {
		var pid, firstCreated, lastUsed string
		var hasActive int
		if err := rows.Scan(&pid, &firstCreated, &hasActive, &lastUsed); err != nil {
			return err
		}
		c := getOrCreate(pid)
		if c == nil {
			continue
		}
		if t, ok := parseFlexTime(firstCreated); ok {
			c.createdAt = t
			c.hasCreatedAt = true
		}
		if t, ok := parseFlexTime(lastUsed); ok && t.After(c.lastTokenUsedAt) {
			c.lastTokenUsedAt = t
		}
		c.hasTokenRow = true
		c.hasActiveToken = hasActive == 1
	}
	return rows.Err()
}

// identityRuntimeSourceSQL reads a provider's newest recorded runtime_source.
// Its COALESCE term matches the WHERE of the billing schema's partial index
// idx_lpis_provider_runtime_source, so SQLite answers it with one seek
// instead of sorting every identity row of the provider (pinned by
// TestIdentityRuntimeSourceQueryUsesPartialIndex).
const identityRuntimeSourceSQL = `
SELECT runtime_source
  FROM ledger_provider_identity_snapshots
 WHERE provider_id = ?
   AND COALESCE(runtime_source, '') != ''
 ORDER BY id DESC
 LIMIT 1`

func loadIdentityRuntimeSources(ctx context.Context, db *sql.DB, candidates map[string]*providerCandidate) error {
	// One compiled statement for every candidate of this refresh, prepared
	// only once a candidate needs it.
	var stmt *sql.Stmt
	defer func() {
		if stmt != nil {
			_ = stmt.Close()
		}
	}()
	for pid, c := range candidates {
		if strings.TrimSpace(c.runtimeSource) != "" {
			continue
		}
		if stmt == nil {
			var err error
			if stmt, err = db.PrepareContext(ctx, identityRuntimeSourceSQL); err != nil {
				return err
			}
		}
		var rs string
		err := stmt.QueryRowContext(ctx, pid).Scan(&rs)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return err
		}
		c.runtimeSource = strings.TrimSpace(rs)
	}
	return nil
}

func loadReferralEdges(ctx context.Context, db *sql.DB, edges map[[2]string]struct{}) error {
	rows, err := db.QueryContext(ctx, `
SELECT ri.provider_id, rr.provider_id
  FROM referral_redemptions rr
  JOIN referral_issuers ri ON ri.issuer_id = rr.issuer_id
 WHERE ri.code_type = 'P'
   AND ri.revoked_at IS NULL
   AND COALESCE(ri.provider_id, '') != ''
   AND ri.provider_id != rr.provider_id`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var referrerID, referredID string
		if err := rows.Scan(&referrerID, &referredID); err != nil {
			return err
		}
		referrerID = strings.TrimSpace(referrerID)
		referredID = strings.TrimSpace(referredID)
		if referrerID != "" && referredID != "" && referrerID != referredID {
			edges[[2]string{referrerID, referredID}] = struct{}{}
		}
	}
	return rows.Err()
}

// loadPostgresHardwareProfiles reads ONLY the columns granted to both
// stats_rollup and provider_onboarding (never the ungranted raw `chip` column).
// Both verified and explicitly unverified rows are observed so a revoked profile
// (verified = FALSE) strips Genesis eligibility.
func loadPostgresHardwareProfiles(ctx context.Context, pgDB *sql.DB, getOrCreate func(string) *providerCandidate) error {
	rows, err := pgDB.QueryContext(ctx, `
SELECT provider_id, chip_normalized, unified_memory_gb, verified
  FROM provider_hardware_profiles`)
	if err != nil {
		return err
	}
	defer rows.Close()

	for rows.Next() {
		var pid, chipNorm string
		var memGB int
		var verified bool
		if err := rows.Scan(&pid, &chipNorm, &memGB, &verified); err != nil {
			return err
		}
		c := getOrCreate(pid)
		if c == nil {
			continue
		}
		c.pgHasProfile = true
		c.pgVerified = verified
		if verified {
			if strings.TrimSpace(chipNorm) != "" {
				c.pgChipNormalized = strings.TrimSpace(chipNorm)
			}
			if memGB > 0 {
				c.pgMemoryGB = memGB
			}
		}
	}
	return rows.Err()
}

// loadPostgresVisibilityModes reads SPEC-017 §6.1 provider_visibility opt-ins
// (granted to stats_rollup). Missing rows default to "bucketed".
func loadPostgresVisibilityModes(ctx context.Context, pgDB *sql.DB, candidates map[string]*providerCandidate) error {
	rows, err := pgDB.QueryContext(ctx, `SELECT provider_id, mode FROM provider_visibility WHERE mode = 'exact'`)
	if err != nil {
		return err
	}
	defer rows.Close()

	for rows.Next() {
		var pid, mode string
		if err := rows.Scan(&pid, &mode); err != nil {
			return err
		}
		if c, ok := candidates[strings.TrimSpace(pid)]; ok {
			c.visibilityMode = strings.TrimSpace(mode)
		}
	}
	return rows.Err()
}

func sharesOwnerOrWallet(
	pidA, pidB string,
	owners map[string]int64,
	wallets map[string]map[string]struct{},
) bool {
	if ga, okA := owners[pidA]; okA && ga > 0 {
		if gb, okB := owners[pidB]; okB && ga == gb {
			return true
		}
	}
	wa := wallets[pidA]
	wb := wallets[pidB]
	if len(wa) > 0 && len(wb) > 0 {
		for addr := range wa {
			if _, match := wb[addr]; match {
				return true
			}
		}
	}
	return false
}

func activityBucket(now time.Time, c *providerCandidate) string {
	if c.online {
		return "live"
	}
	latest := c.lastHeartbeatAt
	if c.lastServedAt.After(latest) {
		latest = c.lastServedAt
	}
	if c.lastTokenUsedAt.After(latest) {
		latest = c.lastTokenUsedAt
	}
	if latest.IsZero() {
		return "registered"
	}
	age := now.Sub(latest)
	switch {
	case age <= time.Hour:
		return "<1h"
	case age <= 24*time.Hour:
		return "<24h"
	default:
		return ">24h"
	}
}

func parseFlexTime(raw string) (time.Time, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return time.Time{}, false
	}
	layouts := []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02 15:04:05.999999999Z07:00",
		"2006-01-02 15:04:05.999999999",
		"2006-01-02 15:04:05",
		"2006-01-02T15:04:05.999999999",
		"2006-01-02T15:04:05",
	}
	for _, layout := range layouts {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC(), true
		}
	}
	return time.Time{}, false
}

func round1(v float64) float64 { return math.Round(v*10) / 10 }
func round2(v float64) float64 { return math.Round(v*100) / 100 }
func round4(v float64) float64 { return math.Round(v*10000) / 10000 }
