package flop

import (
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
)

const (
	// DefaultCatalogURL is the public Firstset FLOP catalog snapshot URL.
	DefaultCatalogURL = "https://flop-catalog.firstset.xyz/v1/snapshot.json"
	// DefaultDirectoryURL is the community FLOP testnet miners directory JSON URL.
	DefaultDirectoryURL = "https://raw.githubusercontent.com/joachimber/flop-testnet-miners/main/miners.json"
	// DefaultFlopMeshMinersURL is the FLOPMesh live fleet API URL.
	DefaultFlopMeshMinersURL = "https://flopmesh.com/api/miners"
	// DefaultFlopMeshNetworkMapURL is the FLOPMesh Sybil and network map API URL.
	DefaultFlopMeshNetworkMapURL = "https://flopmesh.com/api/network-map"
	// CoordinatorUserAgent is sent on outbound public catalog/directory HTTP requests.
	CoordinatorUserAgent = "malibu-coordinator/1.0"
	// MaxFlopLeaderboardLimit caps rows returned on GET /v1/stats/flop-leaderboard.
	MaxFlopLeaderboardLimit = 2500
	// DefaultPolicyVersion identifies the Play 3 scoring & anti-wash policy.
	DefaultPolicyVersion = "flop-pioneer-v2"
	// StrictPolicyVersion identifies the strict non-congestion scoring policy.
	StrictPolicyVersion = "flop-pioneer-v1"
	// DefaultMaxFallbackAge bounds how long a last-good snapshot from a failed catalog/directory/fleet upstream may be reused.
	DefaultMaxFallbackAge = 6 * time.Hour
	// DefaultMaxSybilFallbackAge bounds how long a last-good Sybil/network-map snapshot may be reused.
	DefaultMaxSybilFallbackAge = 1 * time.Hour
	// CampaignName is the public display name for the FLOP Pioneer campaign.
	CampaignName = "FLOP Pioneer Campaign"

	// PointsMicroPerPoint scales 1.0 FLOP Pioneer Point to 1,000,000 integer micro-points.
	PointsMicroPerPoint int64 = 1_000_000

	// DailyPassiveBudgetPoints is the global passive points budget per UTC day.
	DailyPassiveBudgetPoints = 1500.0
	// DailyPassiveBudgetMicro is the global passive budget in micro-points.
	DailyPassiveBudgetMicro int64 = 1500 * PointsMicroPerPoint
	// EstablishedBudgetShare allocates 90% of daily passive budget to established miners.
	EstablishedBudgetShare = 0.90
	// NewcomerBudgetShare allocates 10% of daily passive budget to newcomer miners.
	NewcomerBudgetShare = 0.10

	// MaxMinerDailyMicro caps passive points at 5.0 pts/day per miner.
	MaxMinerDailyMicro int64 = 5 * PointsMicroPerPoint
	// MaxMinerSeasonMicro caps passive points at 150.0 pts/season per miner.
	MaxMinerSeasonMicro int64 = 150 * PointsMicroPerPoint
	// MaxHostDailyMicro caps passive points at 10.0 pts/day per host IP/tailnet.
	MaxHostDailyMicro int64 = 10 * PointsMicroPerPoint
	// MaxClusterDailyPoints caps passive points at min(25.0, 10.0*sqrt(clean_ips)) pts/day.
	MaxClusterDailyPoints = 25.0
	// MaxClusterSeasonMicro caps passive points at 300.0 pts/season per cluster.
	MaxClusterSeasonMicro int64 = 300 * PointsMicroPerPoint

	// MaxClaimsPerGitHubUser bounds active miner claims per GitHub user.
	MaxClaimsPerGitHubUser = 10
	// ChallengeTTL is the validity window for sr25519 claim/opt-out challenges.
	ChallengeTTL = 10 * time.Minute

	ActionClaim    = "flop_miner_claim_v1"
	ActionOptOut   = "flop_miner_opt_out_v1"
	ActionReenroll = "flop_miner_reenroll_v1"

	TrackPassivePioneer     = "passive_pioneer"
	TrackActiveMalibuRouted = "active_malibu_routed"
	TrackActiveVerified022  = "active_verified_spec022"

	StatusUnclaimed = "unclaimed"
	StatusClaimed   = "claimed"
	StatusForfeited = "forfeited"
	StatusOptedOut  = "opted_out"

	WashClean    = "clean"
	WashFlagged  = "flagged"
	WashExcluded = "excluded"

	ActiveTierNone   = "none"
	ActiveTierBridge = "5x_bridge"
	ActiveTierNative = "10x_native"

	// FundingBridgeTelemetry marks proof-verified directory telemetry recorded
	// directly from flop-bridge without a paid prepaid billing hold (0 points).
	FundingBridgeTelemetry = "bridge_telemetry"

	// ActiveBridgeMicroPerCredit awards 5,000 pts per $1.00 USDC (1e6 micro-USDC credits)
	// = 5,000 * 1e6 points_micro / 1e6 credits = 5,000 points_micro per paid credit.
	ActiveBridgeMicroPerCredit int64 = 5_000
	// ActiveNativeMicroPerCredit awards 10,000 pts per $1.00 USDC for claimants holding
	// an active coordinator-enrolled SPEC-022 verified-receipt provider.
	ActiveNativeMicroPerCredit int64 = 10_000
	// MaxSingleBuyerMinerDailyPoints caps active points from any single buyer account
	// to one miner at 2,500 pts/day unless >= 3 distinct paying buyers route to it.
	MaxSingleBuyerMinerDailyPoints = 2500
	// MaxSingleBuyerMinerDailyMicro is MaxSingleBuyerMinerDailyPoints in micro-points.
	MaxSingleBuyerMinerDailyMicro int64 = MaxSingleBuyerMinerDailyPoints * PointsMicroPerPoint
	// ConcentrationBypassMinDistinctBuyers lifts the single-buyer daily cap once >= 3
	// distinct non-self-dealing paying accounts have routed to the miner.
	ConcentrationBypassMinDistinctBuyers = 3

	// BridgeProofHeader carries the HMAC-SHA256 signed FLOP channel settlement proof.
	BridgeProofHeader = "X-Malibu-Flop-Proof"
)

// CatalogSnapshot models the public CC0 FLOP catalog snapshot payload.
type CatalogSnapshot struct {
	GeneratedAt string          `json:"generatedAt"`
	Miners      []SnapshotMiner `json:"miners"`
}

// DirectorySnapshot models the community flop-testnet-miners miners.json feed.
type DirectorySnapshot struct {
	UpdatedAt string           `json:"updated_at"`
	Count     int              `json:"count"`
	Miners    []DirectoryMiner `json:"miners"`
}

// DirectoryMiner models a single record in the community miners directory.
type DirectoryMiner struct {
	Name                  string        `json:"name"`
	Operator              string        `json:"operator"`
	Miner                 string        `json:"miner"`
	Endpoint              string        `json:"endpoint"`
	Model                 string        `json:"model"`
	MinEscrowFlop         FlexibleFloat `json:"minEscrowFlop"`
	RecommendedEscrowFlop FlexibleFloat `json:"recommendedEscrowFlop"`
}

// FlopMeshMinersSnapshot models GET https://flopmesh.com/api/miners.
type FlopMeshMinersSnapshot struct {
	UpdatedAt  string              `json:"updatedAt"`
	ReadyCount int                 `json:"readyCount"`
	Data       []FlopMeshMinerItem `json:"data"`
}

// FlopMeshMinerItem models a single fleet entry from FLOPMesh.
type FlopMeshMinerItem struct {
	Name          string        `json:"name"`
	Operator      string        `json:"operator"`
	Miner         string        `json:"miner"`
	Endpoint      string        `json:"endpoint"`
	Model         string        `json:"model"`
	Ready         bool          `json:"ready"`
	GasPaused     bool          `json:"gasPaused"`
	CapGflops     FlexibleFloat `json:"cap_gflops"`
	LatencyMs     FlexibleFloat `json:"latencyMs"`
	MinEscrowFlop FlexibleFloat `json:"minEscrowFlop"`
	SignedOffer   bool          `json:"signed_offer"`
}

// FlopMeshNetworkMap models GET https://flopmesh.com/api/network-map.
type FlopMeshNetworkMap struct {
	OK                     bool                         `json:"ok"`
	UpdatedAt              string                       `json:"updatedAt"`
	Operators              []NetworkMapOperator         `json:"operators"`
	ExcludedSybilOperators []NetworkMapExcludedOperator `json:"excludedSybilOperators"`
	ClosedLoopClusters     []NetworkMapCluster          `json:"closedLoopClusters"`
}

// NetworkMapOperator models an operator aggregate in FLOPMesh network-map.
type NetworkMapOperator struct {
	Operator        string            `json:"operator"`
	PrimarySybilCid *string           `json:"primarySybilCid"`
	VOrganic        float64           `json:"vOrganic"`
	VSybilExcluded  float64           `json:"vSybilExcluded"`
	Miners          []NetworkMapMiner `json:"miners"`
}

// NetworkMapExcludedOperator models an entry in excludedSybilOperators.
type NetworkMapExcludedOperator struct {
	Operator        string  `json:"operator"`
	IsNamedOperator bool    `json:"isNamedOperator"`
	IsSybil         bool    `json:"isSybil"`
	SampleSS58      string  `json:"sampleSs58"`
	SybilPctOfFleet float64 `json:"sybilPctOfFleet"`
}

// NetworkMapCluster models an entry in closedLoopClusters.
type NetworkMapCluster struct {
	ClusterID  string            `json:"clusterId"`
	SampleSS58 string            `json:"sampleSs58"`
	TopMiners  []NetworkMapMiner `json:"topMiners"`
}

// NetworkMapMiner models a miner entry within network-map clusters or operators.
type NetworkMapMiner struct {
	Miner          string  `json:"miner"`
	VOrganic       float64 `json:"vOrganic"`
	VSybilExcluded float64 `json:"vSybilExcluded"`
}

// ScoringPolicy parameterizes congestion-resilient vs strict anti-wash reliability floors.
type ScoringPolicy struct {
	Version             string
	MinReady24h         float64
	MinLive7d           float64
	MinSettledCount     int64
	MinSettleRate       float64
	MinCalibrationJobs  int
	CongestionPenalize  bool // true: no_offers/minEscrow>25 apply 0.75x multiplier; false: hard reject
	AllowExternalSigned bool // true: accept FLOPMesh miners with signed_offer, ready, cap>=25k, valid HTTPS
}

// DefaultScoringPolicy returns the congestion-resilient scoring policy (flop-pioneer-v2).
func DefaultScoringPolicy() ScoringPolicy {
	return ScoringPolicy{
		Version:             DefaultPolicyVersion,
		MinReady24h:         defaultMinReady24h,
		MinLive7d:           defaultMinLive7d,
		MinSettledCount:     defaultMinSettledCount,
		MinSettleRate:       defaultMinSettleRate,
		MinCalibrationJobs:  0,
		CongestionPenalize:  true,
		AllowExternalSigned: true,
	}
}

// StrictScoringPolicy returns the strict pre-congestion v1 scoring policy (flop-pioneer-v1).
func StrictScoringPolicy() ScoringPolicy {
	return ScoringPolicy{
		Version:             StrictPolicyVersion,
		MinReady24h:         0.80,
		MinLive7d:           0.70,
		MinSettledCount:     10,
		MinSettleRate:       0.55,
		MinCalibrationJobs:  minCalibrationJobs,
		CongestionPenalize:  false,
		AllowExternalSigned: false,
	}
}

// SybilExclusionSet tracks canonical pubkey hexes flagged for Sybil or closed-loop
// exclusion by FLOPMesh network-map. Matches strictly on decoded SS58 pubkeys
// (never on unauthenticated self-claimed operator name strings).
type SybilExclusionSet struct {
	Pubkeys map[string]string
}

// SourceCoverage exposes non-sensitive upstream ingestion telemetry.
// Count reports miner record count for catalog/directory/fleet feeds and
// excluded Sybil operator count for flopmesh_network_map.
type SourceCoverage struct {
	Name      string `json:"name"`
	OK        bool   `json:"ok"`
	Count     int    `json:"count"`
	UpdatedAt string `json:"updated_at,omitempty"`
	Error     string `json:"error,omitempty"`
	Fallback  bool   `json:"fallback,omitempty"`
}

// MinerEnrichment tracks non-Firstset metadata merged from secondary sources.
type MinerEnrichment struct {
	Operator      string
	Sources       []string
	HasFirstset   bool
	FromFlopMesh  bool
	FromDirectory bool
	Ready         bool
	GasPaused     bool
	CapGflops     float64
	SignedOffer   bool
	LatencyMs     float64
}

// SnapshotMiner models a single miner record in the CC0 catalog snapshot.
type SnapshotMiner struct {
	Account         string               `json:"account"`
	Handle          string               `json:"handle,omitempty"`
	Moniker         string               `json:"moniker,omitempty"`
	Status          string               `json:"status"`
	Active          bool                 `json:"active"`
	Model           string               `json:"model"`
	MinEscrow       string               `json:"minEscrow,omitempty"`
	Offers          FlexibleInt          `json:"offers,omitempty"`
	OffersCount     int                  `json:"offersCount,omitempty"`
	CapGflopsPerSec float64              `json:"capGflopsPerSec,omitempty"`
	TotalStake      FlexibleFloat        `json:"totalStake,omitempty"`
	TotalStakeS     FlexibleFloat        `json:"total_stake,omitempty"`
	FirstSeenAt     string               `json:"firstSeenAt,omitempty"`
	KeyBinding      SnapshotKeyBinding   `json:"keyBinding"`
	Uptime          *SnapshotUptime      `json:"uptime,omitempty"`
	Reliability     *SnapshotReliability `json:"reliability,omitempty"`
	Calibration     *SnapshotCalibration `json:"calibration,omitempty"`
	Stake           *SnapshotStake       `json:"stake,omitempty"`
	Canary          *SnapshotCanary      `json:"canary,omitempty"`
	Endpoints       []SnapshotEndpoint   `json:"endpoints"`
}

// EffectiveOffers returns the offer count advertised in the snapshot.
func (m SnapshotMiner) EffectiveOffers() int {
	if int(m.Offers) > m.OffersCount {
		return int(m.Offers)
	}
	return m.OffersCount
}

func planckToFLOP(v float64) float64 {
	if v >= 1e12 {
		return v / 1e18
	}
	return v
}

// EffectiveStakeFLOP returns the total stake in FLOP across snapshot field variants.
func (m SnapshotMiner) EffectiveStakeFLOP() float64 {
	if float64(m.TotalStake) > 0 {
		return planckToFLOP(float64(m.TotalStake))
	}
	if float64(m.TotalStakeS) > 0 {
		return planckToFLOP(float64(m.TotalStakeS))
	}
	if m.Stake != nil {
		if float64(m.Stake.TotalFLOP) > 0 {
			return planckToFLOP(float64(m.Stake.TotalFLOP))
		}
		if float64(m.Stake.Total) > 0 {
			return planckToFLOP(float64(m.Stake.Total))
		}
		self := planckToFLOP(float64(m.Stake.Self))
		ext := math.Max(planckToFLOP(float64(m.Stake.Delegated)), planckToFLOP(float64(m.Stake.Sponsored)))
		if self+ext > 0 {
			return self + ext
		}
	}
	return 0
}

// EffectiveCapGflops returns the verified GFLOPS benchmark from calibration or top-level fallback.
func (m SnapshotMiner) EffectiveCapGflops() float64 {
	if m.Calibration != nil && m.Calibration.CapGflopsPerSec > 0 {
		return m.Calibration.CapGflopsPerSec
	}
	return m.CapGflopsPerSec
}

// SnapshotKeyBinding carries key binding state from the snapshot.
type SnapshotKeyBinding struct {
	Status string `json:"status"`
}

// SnapshotUptime carries 24h and 7d uptime fractions.
type SnapshotUptime struct {
	Ready24h float64 `json:"ready24h"`
	Live7d   float64 `json:"live7d"`
}

// SnapshotReliability carries channel settlement, failure, and penalty metrics.
type SnapshotReliability struct {
	Settled          int64         `json:"settled"`
	Timeouts         int64         `json:"timeouts"`
	ForceOpenExpired int64         `json:"forceOpenExpired"`
	OfferOpenFailed  int64         `json:"offerOpenFailed"`
	ChannelsOpened   int64         `json:"channelsOpened"`
	Slashes          int64         `json:"slashes"`
	Disputes         int64         `json:"disputes"`
	DisputesOpened   int64         `json:"disputesOpened"`
	Fraud            int64         `json:"fraud"`
	FraudUpheld      int64         `json:"fraudUpheld"`
	Degraded         int64         `json:"degraded"`
	Voided           int64         `json:"voided"`
	GNTotal          float64       `json:"gnTotal"`
	GN               float64       `json:"gn"`
	SettledGN        FlexibleFloat `json:"settledGn"`
	PaidFLOP         float64       `json:"paidFlop"`
	SettledMinerPaid FlexibleFloat `json:"settledMinerPaid"`
}

// EffectiveGNTotal returns total settled GN volume across schema variants.
func (r SnapshotReliability) EffectiveGNTotal() float64 {
	if r.GNTotal > 0 {
		return r.GNTotal
	}
	if r.GN > 0 {
		return r.GN
	}
	if float64(r.SettledGN) > 0 {
		return float64(r.SettledGN)
	}
	return 0
}

// EffectivePaidFLOP returns total miner payout in FLOP across schema variants.
func (r SnapshotReliability) EffectivePaidFLOP() float64 {
	if r.PaidFLOP > 0 {
		return r.PaidFLOP
	}
	if float64(r.SettledMinerPaid) > 0 {
		return planckToFLOP(float64(r.SettledMinerPaid))
	}
	return 0
}

// EffectiveDisputes returns total disputes count across schema variants.
func (r SnapshotReliability) EffectiveDisputes() int64 {
	return r.Disputes + r.DisputesOpened
}

// EffectiveFraud returns total fraud count across schema variants.
func (r SnapshotReliability) EffectiveFraud() int64 {
	return r.Fraud + r.FraudUpheld
}

// SnapshotCalibration carries hardware lease and verified GFLOPS benchmark state.
type SnapshotCalibration struct {
	LeaseActive     bool    `json:"leaseActive"`
	VerifiedJobs    int     `json:"verifiedJobs"`
	CapGflopsPerSec float64 `json:"capGflopsPerSec"`
}

// SnapshotStake carries stake totals when nested under `stake`.
type SnapshotStake struct {
	Total     FlexibleFloat `json:"total"`
	TotalFLOP FlexibleFloat `json:"totalFlop"`
	Self      FlexibleFloat `json:"self"`
	Delegated FlexibleFloat `json:"delegated"`
	Sponsored FlexibleFloat `json:"sponsored"`
}

// SnapshotCanary carries optional canary probe status.
type SnapshotCanary struct {
	Status string `json:"status"`
	Passed *bool  `json:"passed,omitempty"`
}

// SnapshotEndpoint carries an advertised miner origin URL and status.
type SnapshotEndpoint struct {
	Origin    string  `json:"origin"`
	Status    string  `json:"status"`
	LatencyMs float64 `json:"latencyMs,omitempty"`
}

// FlexibleInt unmarshals either a JSON integer, numeric string, or JSON array (taking len).
type FlexibleInt int

// UnmarshalJSON parses FlexibleInt from int, string, or array length.
func (f *FlexibleInt) UnmarshalJSON(data []byte) error {
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "" || trimmed == "null" {
		*f = 0
		return nil
	}
	if strings.HasPrefix(trimmed, "[") {
		var arr []json.RawMessage
		if err := json.Unmarshal(data, &arr); err != nil {
			return err
		}
		*f = FlexibleInt(len(arr))
		return nil
	}
	if strings.HasPrefix(trimmed, "\"") {
		var s string
		if err := json.Unmarshal(data, &s); err != nil {
			return err
		}
		if strings.TrimSpace(s) == "" {
			*f = 0
			return nil
		}
		n, err := strconv.Atoi(strings.TrimSpace(s))
		if err != nil {
			return err
		}
		*f = FlexibleInt(n)
		return nil
	}
	var n int
	if err := json.Unmarshal(data, &n); err != nil {
		return err
	}
	*f = FlexibleInt(n)
	return nil
}

// FlexibleFloat unmarshals a float64 from either a JSON number or numeric string.
type FlexibleFloat float64

// UnmarshalJSON parses FlexibleFloat from number or string.
func (f *FlexibleFloat) UnmarshalJSON(data []byte) error {
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "" || trimmed == "null" {
		*f = 0
		return nil
	}
	if strings.HasPrefix(trimmed, "\"") {
		var s string
		if err := json.Unmarshal(data, &s); err != nil {
			return err
		}
		s = strings.TrimSpace(s)
		if s == "" {
			*f = 0
			return nil
		}
		v, err := strconv.ParseFloat(s, 64)
		if err != nil {
			return err
		}
		*f = FlexibleFloat(v)
		return nil
	}
	var v float64
	if err := json.Unmarshal(data, &v); err != nil {
		return err
	}
	*f = FlexibleFloat(v)
	return nil
}

// LeaderboardPayload is the strictly public read-only response for GET /v1/stats/flop-leaderboard.
// It never contains raw IP addresses, endpoint URLs, or GitHub user IDs.
type LeaderboardPayload struct {
	Campaign          string                `json:"campaign"`
	GeneratedAt       string                `json:"generated_at"`
	StaleAfter        string                `json:"stale_after"`
	Summary           LeaderboardSummary    `json:"summary"`
	Miners            []LeaderboardMiner    `json:"miners"`
	Highlights        LeaderboardHighlights `json:"highlights"`
	Race              SprintRace            `json:"race"`
	Methodology       Methodology           `json:"methodology"`
	Sources           []SourceCoverage      `json:"sources,omitempty"`
	TotalIndexed      int                   `json:"total_indexed"`
	SybilFiltered     int                   `json:"sybil_filtered"`
	EligibleCount     int                   `json:"eligible_count"`
	ActiveBridgeCount int                   `json:"active_bridge_count"`
}

// LeaderboardSummary aggregates public FLOP Pioneer campaign metrics.
type LeaderboardSummary struct {
	TotalMiners        int     `json:"total_miners"`
	EligibleMiners     int     `json:"eligible_miners"`
	ClaimedMiners      int     `json:"claimed_miners"`
	ActiveBridgeMiners int     `json:"active_bridge_miners"`
	ActiveNativeMiners int     `json:"active_native_miners"`
	WashExcludedMiners int     `json:"wash_excluded_miners"`
	SybilExcludedCount int     `json:"sybil_excluded_count"`
	OptedOutMiners     int     `json:"opted_out_miners"`
	TotalPassivePoints float64 `json:"total_passive_points"`
	TotalActivePoints  float64 `json:"total_active_points"`
	TotalPoints        float64 `json:"total_points"`
	DailyPassiveBudget float64 `json:"daily_passive_budget"`
}

// LeaderboardMiner is a single miner row on the public FLOP Pioneer leaderboard.
type LeaderboardMiner struct {
	Rank               int     `json:"rank"`
	SS58Address        string  `json:"ss58_address"`
	SS58Short          string  `json:"ss58_short"`
	Handle             string  `json:"handle"`
	DisplayHandle      string  `json:"display_handle"`
	XHandle            string  `json:"x_handle"`
	ClaimStatus        string  `json:"claim_status"`
	Model              string  `json:"model"`
	CapGflopsPerSec    float64 `json:"cap_gflops_per_sec"`
	Ready24h           float64 `json:"ready_24h"`
	Live7d             float64 `json:"live_7d"`
	SettleRate         float64 `json:"settle_rate,omitempty"`
	SettledCount       int64   `json:"settled_count"`
	TotalStakeFLOP     float64 `json:"total_stake_flop"`
	PassivePoints      float64 `json:"passive_points"`
	ActivePoints       float64 `json:"active_points"`
	TotalPoints        float64 `json:"total_points"`
	PassiveMicro       int64   `json:"passive_points_micro"`
	ActiveMicro        int64   `json:"active_points_micro"`
	TotalMicro         int64   `json:"total_points_micro"`
	ActiveTier         string  `json:"active_tier"`
	ActiveMultiplier   int     `json:"active_multiplier"`
	ActiveBridge       bool    `json:"active_bridge,omitempty"`
	RoutedCount        int64   `json:"routed_count,omitempty"`
	RoutedGN           float64 `json:"routed_gn,omitempty"`
	RankDelta24h       int     `json:"rank_delta_24h"`
	WashStatus         string  `json:"wash_status"`
	BehindCDN          bool    `json:"behind_cdn"`
	ClusterSize        int     `json:"cluster_size"`
	LatencyMs          float64 `json:"latency_ms,omitempty"`
	SettledGN          float64 `json:"settled_gn,omitempty"`
	EstimatedVRAMGB    int     `json:"estimated_vram_gb,omitempty"`
	EstimatedTokS      float64 `json:"estimated_tok_s,omitempty"`
	SpeedEstimated     bool    `json:"speed_estimated,omitempty"`
	ExternalUnverified bool    `json:"external_unverified,omitempty"`
}

// LeaderboardHighlights exposes Top-3 featured cohorts.
type LeaderboardHighlights struct {
	FastestRigs  []HighlightMiner `json:"fastest_rigs"`
	TopClaimed   []HighlightMiner `json:"top_claimed"`
	TopUnclaimed []HighlightMiner `json:"top_unclaimed"`
}

// HighlightMiner is a compact summary entry inside LeaderboardHighlights.
type HighlightMiner struct {
	Rank            int     `json:"rank"`
	SS58Address     string  `json:"ss58_address"`
	SS58Short       string  `json:"ss58_short"`
	Handle          string  `json:"handle"`
	DisplayHandle   string  `json:"display_handle,omitempty"`
	XHandle         string  `json:"x_handle,omitempty"`
	ClaimStatus     string  `json:"claim_status"`
	Model           string  `json:"model"`
	CapGflopsPerSec float64 `json:"cap_gflops_per_sec"`
	TotalPoints     float64 `json:"total_points"`
	ActiveTier      string  `json:"active_tier"`
}

// SprintRace holds the 7-day point progression for the Top 10 miners.
type SprintRace struct {
	Days  []string         `json:"days"`
	Lines []SprintRaceLine `json:"lines"`
}

// SprintRaceLine is one miner's 7-day series in SprintRace.
type SprintRaceLine struct {
	SS58Address   string    `json:"ss58_address"`
	SS58Short     string    `json:"ss58_short"`
	Handle        string    `json:"handle"`
	DisplayHandle string    `json:"display_handle,omitempty"`
	Series        []float64 `json:"series"`
	TotalPoints   float64   `json:"total_points"`
}

// Methodology documents the public FLOP Pioneer scoring and anti-wash rules.
type Methodology struct {
	Version            string `json:"version"`
	DailyPassiveBudget string `json:"daily_passive_budget"`
	EstablishedSplit   string `json:"established_split"`
	MinerCaps          string `json:"miner_caps"`
	ClusterCaps        string `json:"cluster_caps"`
	ActiveTiers        string `json:"active_tiers"`
	AntiWashGates      string `json:"anti_wash_gates"`
	PrivacyBoundary    string `json:"privacy_boundary"`
}

// ChallengeRequest requests an sr25519 challenge message for claim/opt-out/reenroll.
type ChallengeRequest struct {
	SS58Address string `json:"ss58_address"`
	Action      string `json:"action"`
}

// ChallengeResponse returns the signed challenge nonce and exact message to sign.
type ChallengeResponse struct {
	Nonce       string `json:"nonce"`
	Action      string `json:"action"`
	SS58Address string `json:"ss58_address"`
	PubkeyHex   string `json:"pubkey_hex"`
	Message     string `json:"message"`
	ExpiresAt   string `json:"expires_at"`
}

// ClaimRequest binds an sr25519 miner keypair to a Malibu account and GitHub user.
type ClaimRequest struct {
	SS58Address   string `json:"ss58_address"`
	Nonce         string `json:"nonce"`
	Signature     string `json:"signature"`
	DisplayHandle string `json:"display_handle,omitempty"`
	XHandle       string `json:"x_handle,omitempty"`
}

// OptOutRequest proves sr25519 ownership to opt out or re-enroll a miner.
type OptOutRequest struct {
	SS58Address string `json:"ss58_address"`
	Nonce       string `json:"nonce"`
	Signature   string `json:"signature"`
	Action      string `json:"action,omitempty"`
}

// ProfileUpdateRequest updates a claimed miner's public display_handle and x_handle.
type ProfileUpdateRequest struct {
	SS58Address   string `json:"ss58_address"`
	DisplayHandle string `json:"display_handle"`
	XHandle       string `json:"x_handle"`
}

// MinerClaimRecord represents an active or updated miner claim.
type MinerClaimRecord struct {
	PubkeyHex     string `json:"pubkey_hex"`
	SS58Address   string `json:"ss58_address"`
	SS58Short     string `json:"ss58_short"`
	AccountID     string `json:"account_id,omitempty"`
	GitHubUserID  int64  `json:"-"`
	ClaimSigHex   string `json:"-"`
	NonceHash     string `json:"-"`
	DisplayHandle string `json:"display_handle"`
	XHandle       string `json:"x_handle"`
	Status        string `json:"status"`
	ClaimedAt     string `json:"claimed_at"`
	UpdatedAt     string `json:"updated_at"`
}

// MyMinersResponse returns all active claims owned by the authenticated GitHub user.
type MyMinersResponse struct {
	Miners    []MinerClaimRecord `json:"miners"`
	MaxClaims int                `json:"max_claims"`
}

// RoutingWeightEntry gives gateway/flopbridge routing preference weights per miner.
type RoutingWeightEntry struct {
	SS58Address string  `json:"ss58_address"`
	PubkeyHex   string  `json:"pubkey_hex"`
	Weight      float64 `json:"weight"`
	Excluded    bool    `json:"excluded"`
	Reason      string  `json:"reason,omitempty"`
	Claimed     bool    `json:"claimed"`
	WashStatus  string  `json:"wash_status"`
	OptOut      bool    `json:"opt_out"`
}

// RoutingWeightsResponse is served on GET /internal/flop/routing-weights.
type RoutingWeightsResponse struct {
	GeneratedAt string               `json:"generated_at"`
	Weights     []RoutingWeightEntry `json:"weights"`
}

// BridgeProofPayload is the signed settlement proof emitted by flop-bridge.
type BridgeProofPayload struct {
	PubkeyHex        string  `json:"pubkey_hex"`
	MinerSS58        string  `json:"miner_ss58"`
	ChannelID        string  `json:"channel_id"`
	SettleTx         string  `json:"settle_tx"`
	Model            string  `json:"model,omitempty"`
	FlopGN           float64 `json:"flop_gn"`
	PromptTokens     int     `json:"prompt_tokens"`
	CompletionTokens int     `json:"completion_tokens"`
	TS               int64   `json:"ts"`
}

// RoutedExecutionRequest is submitted by gateway POST /internal/flop/routed-execution
// after a routed_billing_charges settlement completes with settle_reason='completed'.
type RoutedExecutionRequest struct {
	RequestID string `json:"request_id"`
	HoldID    string `json:"hold_id"`
	Proof     string `json:"proof"`
	Model     string `json:"model"`
}

// RoutedExecutionResponse summarizes active FLOP Pioneer attribution for a routed turn.
type RoutedExecutionResponse struct {
	RequestID          string `json:"request_id"`
	PubkeyHex          string `json:"pubkey_hex"`
	MinerSS58          string `json:"miner_ss58"`
	Track              string `json:"track,omitempty"`
	ActiveTier         string `json:"active_tier"`
	PaidUSDCCredits    int64  `json:"paid_usdc_credits"`
	AwardedPointsMicro int64  `json:"awarded_points_micro"`
	CappedByBuyerLimit bool   `json:"capped_by_buyer_limit,omitempty"`
	ZeroReason         string `json:"zero_reason,omitempty"`
	Duplicate          bool   `json:"duplicate,omitempty"`
}

// BridgeTelemetryRequest is submitted by flop-bridge POST /internal/flop/bridge-telemetry
// after a FLOP channel turn settles on-chain with a valid HMAC settlement proof.
type BridgeTelemetryRequest struct {
	RequestID  string `json:"request_id"`
	Proof      string `json:"proof"`
	Model      string `json:"model"`
	ExecutedAt string `json:"executed_at,omitempty"`
}

// BridgeTelemetryResponse summarizes proof-verified FLOP directory telemetry recording.
type BridgeTelemetryResponse struct {
	RequestID    string  `json:"request_id"`
	PubkeyHex    string  `json:"pubkey_hex"`
	MinerSS58    string  `json:"miner_ss58"`
	ActiveBridge bool    `json:"active_bridge"`
	RoutedCount  int64   `json:"routed_count,omitempty"`
	FlopGN       float64 `json:"flop_gn"`
	Duplicate    bool    `json:"duplicate,omitempty"`
	Ignored      string  `json:"ignored,omitempty"`
}

// RoutedExecutionRecord persists one verified bridge execution in flop_routed_executions.
type RoutedExecutionRecord struct {
	RequestID           string
	HoldID              string
	PubkeyHex           string
	MinerSS58           string
	Model               string
	NormalizedModel     string
	Funding             string
	BuyerAccountIDHash  string
	PaidUSDCCredits     int64
	FlopGN              float64
	FlopChannelID       string
	FlopSettleTx        string
	BridgeProofVerified bool
	ExecutedAt          time.Time
}

// ParseMinEscrowFLOP parses minEscrow as either a decimal FLOP string (when containing '.')
// or a base-unit 1e18 wei/planck integer string.
func ParseMinEscrowFLOP(raw string) (float64, error) {
	s := strings.TrimSpace(raw)
	if s == "" || strings.EqualFold(s, "null") {
		return 0, nil
	}
	if strings.Contains(s, ".") {
		v, err := strconv.ParseFloat(s, 64)
		if err != nil || v < 0 {
			return 0, fmt.Errorf("invalid decimal minEscrow %q", s)
		}
		return v, nil
	}
	// Try parsing as 1e18 wei integer string when large (>= 1e12), else plain FLOP integer.
	if len(s) >= 12 {
		v, err := strconv.ParseFloat(s, 64)
		if err != nil || v < 0 {
			return 0, fmt.Errorf("invalid wei minEscrow %q", s)
		}
		return v / 1e18, nil
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil || v < 0 {
		return 0, fmt.Errorf("invalid minEscrow %q", s)
	}
	return v, nil
}
