package flop

import (
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	minCapGflopsPerSec       = 25000.0
	minStakeFLOP             = 1000.0
	maxMinEscrowFLOP         = 25.0
	defaultMinReady24h       = 0.20
	defaultMinLive7d         = 0.20
	defaultMinSettledCount   = 1
	defaultMinSettleRate     = 0.15
	maxForceOpenExpireRate   = 0.70
	minCalibrationJobs       = 8
	neutralExternalTelemetry = 0.80
	congestionPenaltyFactor  = 0.75
	washPaidPerGNThreshold   = 0.008
	washPaidFLOPThreshold    = 2000.0
	newcomerWindowDays       = 14
)

// DailySnapshotMetrics holds aggregated daily delta metrics for burst-wash detection.
type DailySnapshotMetrics struct {
	PubkeyHex         string
	EpochDay          time.Time
	PollCount         int
	ReadyPollCount    int
	CanaryPassedCount int
	SettledDelta      int64
	TimeoutsDelta     int64
	GNDelta           float64
	PaidPlanckDelta   int64
	AnomalyFlags      []string
}

// GateResult summarizes hard-gate eligibility and wash classification for a miner.
type GateResult struct {
	Eligible            bool
	ExternalOnly        bool
	WashFlagged         bool
	InternalWashFlagged bool
	SybilExcluded       bool
	CongestionPenalized bool
	WashStatus          string
	Reasons             []string
	SettleRate          float64
	CapGflopsPerS       float64
	Ready24h            float64
	Live7d              float64
	SettledCount        int64
	StakeFLOP           float64
	GNTotal             float64
	PaidFLOP            float64
	RawMultiplierM      float64
}

func hasValidHTTPSEndpoint(endpoints []SnapshotEndpoint) bool {
	for _, ep := range endpoints {
		if validateExternalURL(ep.Origin) == nil {
			return true
		}
	}
	return false
}

// EvaluateHardGates enforces all anti-fraud, zero-slash, anti-wash, and Sybil hard gates
// using the default congestion-resilient ScoringPolicy.
func EvaluateHardGates(m ParsedMiner, dailySnap *DailySnapshotMetrics, trailingDailySettledAvg float64) GateResult {
	return EvaluateHardGatesWithPolicy(m, dailySnap, trailingDailySettledAvg, DefaultScoringPolicy())
}

// EvaluateHardGatesWithPolicy enforces anti-fraud, zero-slash, anti-wash, and Sybil hard
// gates parameterized by policy so congestion-resilient floors remain reversible to strict mode.
func EvaluateHardGatesWithPolicy(m ParsedMiner, dailySnap *DailySnapshotMetrics, trailingDailySettledAvg float64, policy ScoringPolicy) GateResult {
	res := GateResult{
		WashStatus: WashClean,
	}
	raw := m.Raw

	if m.OptOut {
		res.Reasons = append(res.Reasons, "opted_out")
		return res
	}
	if m.SybilFlagged {
		res.SybilExcluded = true
		res.WashFlagged = true
		res.WashStatus = WashExcluded
		reason := "sybil_excluded"
		if m.SybilReason != "" {
			reason = m.SybilReason
		}
		res.Reasons = append(res.Reasons, reason)
		// Still evaluate internal wash gates (outlier & daily burst-wash) so an
		// external Sybil listing can never mask an internal wash flag from routing weights.
		evaluateInternalReliabilityWash(raw.Reliability, &res)
		evaluateDailyWashGates(dailySnap, trailingDailySettledAvg, &res)
		return res
	}
	if m.EphemeralHost {
		res.Reasons = append(res.Reasons, "ephemeral_tunnel_rejected")
	}

	// External-only path: restrict strictly to FLOPMesh miners carrying a signed_offer
	// proof, ready=true, cap_gflops>=25000, valid HTTPS endpoint, and non-Sybil status.
	// Directory-only miners (unauthenticated community JSON) are never scored here.
	if !m.HasFirstset && (m.FromFlopMesh || m.FromDirectory) {
		if !policy.AllowExternalSigned {
			res.Reasons = append(res.Reasons, "missing_firstset_telemetry")
			return res
		}
		if !m.FromFlopMesh {
			res.Reasons = append(res.Reasons, "directory_only_unverified")
			return res
		}
		if !m.ExternalSignedOffer {
			res.Reasons = append(res.Reasons, "missing_signed_offer")
		}
		if !hasValidHTTPSEndpoint(raw.Endpoints) {
			res.Reasons = append(res.Reasons, "invalid_https_endpoint")
		}
		capGflops := m.ExternalCapGflops
		if capGflops <= 0 {
			capGflops = raw.EffectiveCapGflops()
		}
		res.CapGflopsPerS = capGflops
		if capGflops < minCapGflopsPerSec {
			res.Reasons = append(res.Reasons, "cap_gflops_below_25000")
		}
		if !m.ExternalReady {
			res.Reasons = append(res.Reasons, "external_not_ready")
		}
		if raw.MinEscrow != "" {
			if escrowFLOP, err := ParseMinEscrowFLOP(raw.MinEscrow); err != nil || escrowFLOP > maxMinEscrowFLOP {
				if policy.CongestionPenalize {
					res.CongestionPenalized = true
				} else {
					res.Reasons = append(res.Reasons, "min_escrow_exceeds_25_flop")
				}
			}
		}
		res.Ready24h = neutralExternalTelemetry
		res.Live7d = neutralExternalTelemetry
		res.SettleRate = neutralExternalTelemetry
		res.ExternalOnly = true
		evaluateDailyWashGates(dailySnap, trailingDailySettledAvg, &res)
		if len(res.Reasons) == 0 {
			res.Eligible = true
			// External-only rows from third-party feeds are displayed with neutral 0.80
			// defaults, but earn 0 passive ledger points until verified by Firstset
			// telemetry (preventing unauthenticated feed spoofing from farming the budget).
			res.RawMultiplierM = 0
		}
		return res
	}

	if !strings.EqualFold(strings.TrimSpace(raw.KeyBinding.Status), "bound") {
		res.Reasons = append(res.Reasons, "key_not_bound")
	}
	if !strings.EqualFold(strings.TrimSpace(raw.Status), "ok") {
		res.Reasons = append(res.Reasons, "status_not_ok")
	}
	if !raw.Active {
		res.Reasons = append(res.Reasons, "inactive")
	}
	if len(raw.Endpoints) == 0 || !strings.EqualFold(strings.TrimSpace(raw.Endpoints[0].Status), "ok") {
		res.Reasons = append(res.Reasons, "primary_endpoint_not_ok")
	}
	// Under 100x chain fee congestion, missing offers and elevated minEscrow apply a
	// 0.75x scoring multiplier instead of hard-rejecting otherwise healthy miners.
	// In strict mode they remain hard rejects.
	if raw.EffectiveOffers() < 1 {
		if policy.CongestionPenalize {
			res.CongestionPenalized = true
		} else {
			res.Reasons = append(res.Reasons, "no_offers")
		}
	}
	if escrowFLOP, err := ParseMinEscrowFLOP(raw.MinEscrow); err != nil || escrowFLOP > maxMinEscrowFLOP {
		if policy.CongestionPenalize {
			res.CongestionPenalized = true
		} else {
			res.Reasons = append(res.Reasons, "min_escrow_exceeds_25_flop")
		}
	}

	res.StakeFLOP = raw.EffectiveStakeFLOP()
	if res.StakeFLOP < minStakeFLOP {
		res.Reasons = append(res.Reasons, "stake_below_1000_flop")
	}

	capGflops := raw.EffectiveCapGflops()
	if raw.Calibration == nil || !raw.Calibration.LeaseActive || raw.Calibration.VerifiedJobs < policy.MinCalibrationJobs || capGflops < minCapGflopsPerSec {
		res.Reasons = append(res.Reasons, "calibration_gate_failed")
	}
	res.CapGflopsPerS = capGflops

	if raw.Uptime == nil || raw.Uptime.Ready24h < policy.MinReady24h || raw.Uptime.Live7d < policy.MinLive7d {
		res.Reasons = append(res.Reasons, "uptime_gate_failed")
	}
	if raw.Uptime != nil {
		res.Ready24h = raw.Uptime.Ready24h
		res.Live7d = raw.Uptime.Live7d
	}

	if raw.Reliability == nil {
		res.Reasons = append(res.Reasons, "missing_reliability")
	} else {
		rel := raw.Reliability
		res.SettledCount = rel.Settled
		res.PaidFLOP = rel.EffectivePaidFLOP()
		res.GNTotal = rel.EffectiveGNTotal()

		if rel.Slashes > 0 || rel.EffectiveDisputes() > 0 || rel.EffectiveFraud() > 0 || rel.Degraded > 0 || rel.Voided > 0 {
			res.Reasons = append(res.Reasons, "penalty_or_fraud_nonzero")
		}
		if rel.Settled < policy.MinSettledCount {
			res.Reasons = append(res.Reasons, "settled_below_min")
		}
		attempts := rel.Settled + rel.Timeouts + rel.ForceOpenExpired + rel.OfferOpenFailed
		if attempts > 0 {
			res.SettleRate = float64(rel.Settled) / float64(attempts)
		}
		if res.SettleRate < policy.MinSettleRate {
			res.Reasons = append(res.Reasons, "settle_rate_below_min")
		}
		if rel.ChannelsOpened > 0 {
			if float64(rel.ForceOpenExpired)/float64(rel.ChannelsOpened) >= maxForceOpenExpireRate {
				res.Reasons = append(res.Reasons, "force_open_expired_rate_high")
			}
		} else if rel.ForceOpenExpired > 0 {
			res.Reasons = append(res.Reasons, "force_open_expired_without_channels")
		}

		// #2457 / #2560 wash-outlier exclusion: paid_per_gn > 0.008 && paid_flop > 2000
		if (res.GNTotal > 0 && (res.PaidFLOP/res.GNTotal) > washPaidPerGNThreshold && res.PaidFLOP > washPaidFLOPThreshold) ||
			(res.GNTotal <= 0 && res.PaidFLOP > washPaidFLOPThreshold) {
			res.WashFlagged = true
			res.InternalWashFlagged = true
			res.WashStatus = WashFlagged
			res.Reasons = append(res.Reasons, "wash_paid_per_gn_outlier")
		}
	}

	evaluateDailyWashGates(dailySnap, trailingDailySettledAvg, &res)

	if len(res.Reasons) == 0 {
		res.Eligible = true
		res.RawMultiplierM = computeRawM(m, res)
	}
	return res
}

func evaluateInternalReliabilityWash(rel *SnapshotReliability, res *GateResult) {
	if rel == nil || res == nil {
		return
	}
	paid := rel.EffectivePaidFLOP()
	gn := rel.EffectiveGNTotal()
	if (gn > 0 && (paid/gn) > washPaidPerGNThreshold && paid > washPaidFLOPThreshold) ||
		(gn <= 0 && paid > washPaidFLOPThreshold) {
		res.WashFlagged = true
		res.InternalWashFlagged = true
		res.Reasons = append(res.Reasons, "wash_paid_per_gn_outlier")
	}
}

func evaluateDailyWashGates(dailySnap *DailySnapshotMetrics, trailingDailySettledAvg float64, res *GateResult) {
	if dailySnap == nil || res == nil {
		return
	}
	paidDeltaFLOP := float64(dailySnap.PaidPlanckDelta) / 1e18
	if dailySnap.GNDelta > 0 && (paidDeltaFLOP/dailySnap.GNDelta) > washPaidPerGNThreshold && paidDeltaFLOP > 500.0 {
		res.WashFlagged = true
		res.InternalWashFlagged = true
		res.WashStatus = WashFlagged
		res.Reasons = append(res.Reasons, "wash_daily_paid_per_gn_spike")
	}
	if trailingDailySettledAvg >= 5.0 && dailySnap.SettledDelta >= 50 && float64(dailySnap.SettledDelta) > 10.0*trailingDailySettledAvg {
		res.WashFlagged = true
		res.InternalWashFlagged = true
		res.WashStatus = WashFlagged
		res.Reasons = append(res.Reasons, "wash_burst_settled_spike")
	}
	for _, flag := range dailySnap.AnomalyFlags {
		if strings.Contains(strings.ToLower(flag), "wash") {
			res.WashFlagged = true
			res.InternalWashFlagged = true
			res.WashStatus = WashFlagged
			res.Reasons = append(res.Reasons, "wash_anomaly_flag")
			break
		}
	}
}

func computeRawM(m ParsedMiner, g GateResult) float64 {
	u := clamp01(0.5*g.Ready24h + 0.5*g.Live7d)
	c := clampRange(g.CapGflopsPerS/100000.0, 0.25, 1.50)
	r := clamp01(g.SettleRate)
	l := clampRange(0.5+0.5*math.Min(1.0, g.StakeFLOP/10000.0), 0.50, 1.0)
	o := 1.0
	if m.Raw.Canary != nil {
		if (m.Raw.Canary.Passed != nil && !*m.Raw.Canary.Passed) || strings.EqualFold(m.Raw.Canary.Status, "failed") {
			o = 0.50
		} else if (m.Raw.Canary.Passed != nil && *m.Raw.Canary.Passed) || strings.EqualFold(m.Raw.Canary.Status, "ok") {
			o = 1.05
		}
	}
	if m.Claimed && o >= 1.0 {
		o = 1.10
	}
	f := 1.0
	if g.CongestionPenalized {
		f = congestionPenaltyFactor
	}
	return 5.0 * u * c * r * l * o * f
}

func clamp01(v float64) float64 {
	return clampRange(v, 0, 1)
}

func clampRange(v, lo, hi float64) float64 {
	if math.IsNaN(v) || v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

// SeasonTotals holds accumulated ledger micro-points per pubkey and per track.
type SeasonTotals struct {
	PassiveByPubkey      map[string]int64
	PassiveTodayByPubkey map[string]int64
	ActiveBridgeByPub    map[string]int64
	ActiveNativeByPub    map[string]int64
	RoutedCountByPub     map[string]int64
	RoutedGNByPub        map[string]float64
	DailyByPubkey        map[string]map[string]int64 // pubkey -> YYYY-MM-DD -> total points_micro
	ClusterPassiveTotal  map[string]int64
}

// AllocateDailyPassiveMicro computes bounded daily passive Pioneer points in integer
// micro-points (1 pt = 1,000,000) honoring the 1,500 pts/day budget (90/10 established/newcomer
// split), 5.0 pts/day & 150 pts/season miner caps, 10.0 pts/day host IP/tailnet cap,
// min(25.0, 10.0*sqrt(clean_ips)) cluster daily cap, and 300 pts/season cluster cap.
func AllocateDailyPassiveMicro(
	miners []ParsedMiner,
	gates map[string]GateResult,
	minerHistoryDays map[string]int,
	prior SeasonTotals,
	now time.Time,
) map[string]int64 {
	out := make(map[string]int64)

	type candidate struct {
		miner        ParsedMiner
		rawM         float64
		isNewcomer   bool
		desiredMicro int64
	}
	var established, newcomers []candidate
	for _, m := range miners {
		g := gates[m.PubkeyHex]
		if !g.Eligible || g.WashFlagged || m.OptOut || g.ExternalOnly || prior.PassiveTodayByPubkey[m.PubkeyHex] > 0 {
			continue
		}
		isNew := isNewcomerMiner(m, minerHistoryDays[m.PubkeyHex], now)
		c := candidate{miner: m, rawM: g.RawMultiplierM, isNewcomer: isNew}
		if isNew {
			newcomers = append(newcomers, c)
		} else {
			established = append(established, c)
		}
	}

	estBudget := int64(math.Round(float64(DailyPassiveBudgetMicro) * EstablishedBudgetShare))
	newBudget := DailyPassiveBudgetMicro - estBudget

	allocateCohort := func(cohort []candidate, budgetMicro int64) int64 {
		if len(cohort) == 0 || budgetMicro <= 0 {
			return 0
		}
		sort.Slice(cohort, func(i, j int) bool {
			return cohort[i].miner.PubkeyHex < cohort[j].miner.PubkeyHex
		})
		totalRaw := 0.0
		for _, c := range cohort {
			totalRaw += c.rawM
		}
		if totalRaw <= 0 {
			return 0
		}
		// Each miner's pre-budget raw award is min(MaxMinerDailyMicro, round(rawM * 1e6)).
		rawSumMicro := int64(0)
		for i := range cohort {
			mMicro := int64(math.Round(cohort[i].rawM * float64(PointsMicroPerPoint)))
			if mMicro > MaxMinerDailyMicro {
				mMicro = MaxMinerDailyMicro
			}
			if mMicro < 0 {
				mMicro = 0
			}
			cohort[i].desiredMicro = mMicro
			rawSumMicro += mMicro
		}
		scale := 1.0
		if rawSumMicro > budgetMicro && rawSumMicro > 0 {
			scale = float64(budgetMicro) / float64(rawSumMicro)
		}
		var allocated int64
		for _, c := range cohort {
			award := int64(math.Floor(float64(c.desiredMicro) * scale))
			if award > MaxMinerDailyMicro {
				award = MaxMinerDailyMicro
			}
			if award > 0 {
				out[c.miner.PubkeyHex] = award
				allocated += award
			}
		}
		return allocated
	}

	usedEst := allocateCohort(established, estBudget)
	// If established uses less than its 90% share, keep newcomer strictly capped at its 10% share?
	// No: prompt says "1,500 pts/day global passive budget (90/10 established/newcomer split)",
	// so keep each cohort bounded by its 90%/10% budget slice!
	_ = usedEst
	_ = allocateCohort(newcomers, newBudget)

	// Enforce per-miner season cap, per-host IP/tailnet daily cap, per-cluster daily & season caps
	// in deterministic pubkeyHex order.
	sortedMiners := make([]ParsedMiner, 0, len(out))
	byPub := make(map[string]ParsedMiner, len(miners))
	for _, m := range miners {
		byPub[m.PubkeyHex] = m
		if out[m.PubkeyHex] > 0 {
			sortedMiners = append(sortedMiners, m)
		}
	}
	sort.Slice(sortedMiners, func(i, j int) bool {
		return sortedMiners[i].PubkeyHex < sortedMiners[j].PubkeyHex
	})

	hostDailyUsed := make(map[string]int64)
	clusterDailyUsed := make(map[string]int64)
	clusterSeasonUsed := make(map[string]int64)
	for cid, v := range prior.ClusterPassiveTotal {
		clusterSeasonUsed[cid] = v
	}

	globalUsed := int64(0)
	for pub, spent := range prior.PassiveTodayByPubkey {
		if spent <= 0 {
			continue
		}
		globalUsed += spent
		if m, ok := byPub[pub]; ok {
			if m.IPGroupID != "" {
				hostDailyUsed[m.IPGroupID] += spent
			}
			if m.OrgClusterID != "" {
				clusterDailyUsed[m.OrgClusterID] += spent
			}
		}
	}
	for _, m := range sortedMiners {
		pub := m.PubkeyHex
		award := out[pub]
		if award <= 0 {
			continue
		}

		// 1. Miner daily cap
		if award > MaxMinerDailyMicro {
			award = MaxMinerDailyMicro
		}
		// 2. Miner season cap
		remMinerSeason := MaxMinerSeasonMicro - prior.PassiveByPubkey[pub]
		if remMinerSeason <= 0 {
			award = 0
		} else if award > remMinerSeason {
			award = remMinerSeason
		}
		// 3. Host IP / tailnet daily cap (10.0 pts/day)
		if m.IPGroupID != "" {
			remHost := MaxHostDailyMicro - hostDailyUsed[m.IPGroupID]
			if remHost <= 0 {
				award = 0
			} else if award > remHost {
				award = remHost
			}
		}
		// 4. Cluster daily cap: min(25.0, 10.0 * sqrt(clean_ips))
		if m.OrgClusterID != "" {
			cleanIPs := m.ClusterCleanIPs
			if cleanIPs < 1 {
				cleanIPs = 1
			}
			clusterDailyCapPts := math.Min(MaxClusterDailyPoints, 10.0*math.Sqrt(float64(cleanIPs)))
			clusterDailyCapMicro := int64(math.Round(clusterDailyCapPts * float64(PointsMicroPerPoint)))
			remClusterDaily := clusterDailyCapMicro - clusterDailyUsed[m.OrgClusterID]
			if remClusterDaily <= 0 {
				award = 0
			} else if award > remClusterDaily {
				award = remClusterDaily
			}
			// 5. Cluster season cap (300 pts/season)
			remClusterSeason := MaxClusterSeasonMicro - clusterSeasonUsed[m.OrgClusterID]
			if remClusterSeason <= 0 {
				award = 0
			} else if award > remClusterSeason {
				award = remClusterSeason
			}
		}
		// 6. Global daily budget safety guard
		remGlobal := DailyPassiveBudgetMicro - globalUsed
		if remGlobal <= 0 {
			award = 0
		} else if award > remGlobal {
			award = remGlobal
		}

		out[pub] = award
		if award > 0 {
			globalUsed += award
			if m.IPGroupID != "" {
				hostDailyUsed[m.IPGroupID] += award
			}
			if m.OrgClusterID != "" {
				clusterDailyUsed[m.OrgClusterID] += award
				clusterSeasonUsed[m.OrgClusterID] += award
			}
		}
	}
	_ = byPub
	return out
}

func isNewcomerMiner(m ParsedMiner, historyDays int, now time.Time) bool {
	if s := strings.TrimSpace(m.Raw.FirstSeenAt); s != "" {
		if ts, err := time.Parse(time.RFC3339, s); err == nil {
			return now.UTC().Sub(ts.UTC()) <= time.Duration(newcomerWindowDays)*24*time.Hour
		}
	}
	if historyDays > 0 {
		return historyDays <= newcomerWindowDays
	}
	if m.Raw.Reliability != nil && m.Raw.Reliability.Settled < 100 {
		return true
	}
	return false
}

// BuildLeaderboardPayload assembles the strictly public anonymized LeaderboardPayload
// using DefaultScoringPolicy.
func BuildLeaderboardPayload(
	miners []ParsedMiner,
	gates map[string]GateResult,
	totals SeasonTotals,
	prevRanks map[string]int,
	now time.Time,
	staleAfter time.Time,
) *LeaderboardPayload {
	return BuildLeaderboardPayloadWithPolicy(miners, gates, totals, prevRanks, now, staleAfter, DefaultScoringPolicy())
}

// BuildLeaderboardPayloadWithPolicy assembles the strictly public anonymized
// LeaderboardPayload with Methodology accurately reflecting the active ScoringPolicy.
func BuildLeaderboardPayloadWithPolicy(
	miners []ParsedMiner,
	gates map[string]GateResult,
	totals SeasonTotals,
	prevRanks map[string]int,
	now time.Time,
	staleAfter time.Time,
	policy ScoringPolicy,
) *LeaderboardPayload {
	now = now.UTC()
	staleAfter = staleAfter.UTC()

	summary := LeaderboardSummary{
		TotalMiners:        len(miners),
		DailyPassiveBudget: DailyPassiveBudgetPoints,
	}

	rows := make([]LeaderboardMiner, 0, len(miners))
	for _, m := range miners {
		g := gates[m.PubkeyHex]
		if m.OptOut {
			summary.OptedOutMiners++
			continue
		}
		if g.WashFlagged {
			if g.SybilExcluded {
				summary.SybilExcludedCount++
			}
			summary.WashExcludedMiners++
			continue
		}
		if !g.Eligible {
			continue
		}
		summary.EligibleMiners++

		passiveMicro := totals.PassiveByPubkey[m.PubkeyHex]
		bridgeMicro := totals.ActiveBridgeByPub[m.PubkeyHex]
		nativeMicro := totals.ActiveNativeByPub[m.PubkeyHex]
		activeMicro := bridgeMicro + nativeMicro
		totalMicro := passiveMicro + activeMicro

		routedCount := totals.RoutedCountByPub[m.PubkeyHex]
		routedGN := math.Round(totals.RoutedGNByPub[m.PubkeyHex])
		activeBridge := nativeMicro > 0 || bridgeMicro > 0 || routedCount > 0

		tier := ActiveTierNone
		mult := 0
		if nativeMicro > 0 {
			tier = ActiveTierNative
			mult = 10
			summary.ActiveNativeMiners++
		} else if bridgeMicro > 0 {
			tier = ActiveTierBridge
			mult = 5
			summary.ActiveBridgeMiners++
		} else if routedCount > 0 {
			summary.ActiveBridgeMiners++
		}

		claimStatus := StatusUnclaimed
		displayHandle := ""
		xHandle := ""
		if m.Claimed && m.ClaimInfo != nil {
			claimStatus = StatusClaimed
			displayHandle = m.ClaimInfo.DisplayHandle
			xHandle = m.ClaimInfo.XHandle
			summary.ClaimedMiners++
		}

		passivePts := microToPoints(passiveMicro)
		activePts := microToPoints(activeMicro)
		totalPts := microToPoints(totalMicro)
		summary.TotalPassivePoints = round6(summary.TotalPassivePoints + passivePts)
		summary.TotalActivePoints = round6(summary.TotalActivePoints + activePts)
		summary.TotalPoints = round6(summary.TotalPoints + totalPts)

		var latencyMs float64
		if len(m.Raw.Endpoints) > 0 && m.Raw.Endpoints[0].LatencyMs > 0 {
			latencyMs = math.Round(m.Raw.Endpoints[0].LatencyMs*10) / 10
		}
		estVRAM := EstimateFlopVRAMGB(m.Model, g.CapGflopsPerS)
		estTokS := EstimateFlopTokS(m.Model, g.CapGflopsPerS)

		rows = append(rows, LeaderboardMiner{
			SS58Address:        m.SS58Address,
			SS58Short:          m.SS58Short,
			Handle:             m.Handle,
			DisplayHandle:      displayHandle,
			XHandle:            xHandle,
			ClaimStatus:        claimStatus,
			Model:              m.Model,
			CapGflopsPerSec:    round2(g.CapGflopsPerS),
			Ready24h:           round4(g.Ready24h),
			Live7d:             round4(g.Live7d),
			SettleRate:         round4(g.SettleRate),
			SettledCount:       g.SettledCount,
			TotalStakeFLOP:     round2(g.StakeFLOP),
			PassivePoints:      passivePts,
			ActivePoints:       activePts,
			TotalPoints:        totalPts,
			PassiveMicro:       passiveMicro,
			ActiveMicro:        activeMicro,
			TotalMicro:         totalMicro,
			ActiveTier:         tier,
			ActiveMultiplier:   mult,
			ActiveBridge:       activeBridge,
			RoutedCount:        routedCount,
			RoutedGN:           routedGN,
			WashStatus:         g.WashStatus,
			BehindCDN:          m.BehindCDN,
			ClusterSize:        m.ClusterSize,
			LatencyMs:          latencyMs,
			SettledGN:          math.Round(g.GNTotal),
			EstimatedVRAMGB:    estVRAM,
			EstimatedTokS:      estTokS,
			SpeedEstimated:     estTokS > 0,
			ExternalUnverified: g.ExternalOnly,
		})
	}

	sort.Slice(rows, func(i, j int) bool {
		if rows[i].TotalMicro != rows[j].TotalMicro {
			return rows[i].TotalMicro > rows[j].TotalMicro
		}
		if rows[i].CapGflopsPerSec != rows[j].CapGflopsPerSec {
			return rows[i].CapGflopsPerSec > rows[j].CapGflopsPerSec
		}
		return rows[i].SS58Address < rows[j].SS58Address
	})

	pubBySS58 := make(map[string]string, len(miners))
	for _, m := range miners {
		pubBySS58[m.SS58Address] = m.PubkeyHex
	}

	if len(rows) > MaxFlopLeaderboardLimit {
		rows = rows[:MaxFlopLeaderboardLimit]
	}

	for i := range rows {
		rows[i].Rank = i + 1
		if prev, ok := prevRanks[pubBySS58[rows[i].SS58Address]]; ok && prev > 0 {
			rows[i].RankDelta24h = prev - rows[i].Rank
		}
	}

	highlights := buildHighlights(rows)
	race := buildSprintRace(rows, pubBySS58, totals.DailyByPubkey, now)

	policyVer := policy.Version
	if policyVer == "" {
		policyVer = DefaultPolicyVersion
	}
	calClause := "calibration leaseActive & >=25,000 GFLOPS"
	if policy.MinCalibrationJobs > 0 {
		calClause = "calibration leaseActive & >=" + strconv.Itoa(policy.MinCalibrationJobs) + " jobs & >=25,000 GFLOPS"
	}
	antiWashDesc := "Requires 0 slashes/disputes/fraud/degraded/voided, Sybil/closed-loop exclusion (FLOPMesh network-map), no ephemeral tunnels, #2457/#2560 paid-per-GN outlier exclusion; Firstset requires keyBinding=bound, status=ok, active=true, " + calClause + ", stake>=1,000 FLOP, ready24h>=0.20, live7d>=0.20, settled>=1, settle_rate>=0.15, forceOpenExpired/channelsOpened<0.70 (no_offers or minEscrow>25 apply 0.75x multiplier); FLOPMesh-only miners with signed_offer=true, cap_gflops>=25,000, ready=true, valid public HTTPS endpoint are displayed as external_unverified with neutral 0.80 defaults and earn 0 passive ledger points (directory-only miners are never eligible)"
	if !policy.CongestionPenalize && !policy.AllowExternalSigned {
		antiWashDesc = "Strict mode (" + policyVer + "): requires keyBinding=bound, status=ok, active=true, offers>=1, minEscrow<=25 FLOP, 0 slashes/disputes/fraud/degraded/voided, " + calClause + ", stake>=1,000 FLOP, ready24h>=0.80, live7d>=0.70, settled>=10, settle_rate>=0.55, forceOpenExpired/channelsOpened<0.70, no ephemeral tunnels, #2457/#2560 paid-per-GN outlier exclusion"
	}

	return &LeaderboardPayload{
		Campaign:          CampaignName,
		GeneratedAt:       now.Format(time.RFC3339),
		StaleAfter:        staleAfter.Format(time.RFC3339),
		Summary:           summary,
		Miners:            rows,
		Highlights:        highlights,
		Race:              race,
		TotalIndexed:      summary.TotalMiners,
		SybilFiltered:     summary.SybilExcludedCount,
		EligibleCount:     summary.EligibleMiners,
		ActiveBridgeCount: summary.ActiveBridgeMiners,
		Methodology: Methodology{
			Version:            policyVer,
			DailyPassiveBudget: "1,500.000000 pts/day (1 pt = 1,000,000 points_micro)",
			EstablishedSplit:   "90% established miners (>14d) / 10% newcomers (<=14d)",
			MinerCaps:          "5.0 pts/day and 150.0 pts/season per miner",
			ClusterCaps:        "10.0 pts/day per host IP/tailnet; min(25.0, 10.0*sqrt(clean_ips)) pts/day and 300.0 pts/season per org_cluster",
			ActiveTiers:        "0x passive only; 5x Play 1 FLOP bridge routed executions; 10x native malibu-node SPEC-022 verified executions",
			AntiWashGates:      antiWashDesc,
			PrivacyBoundary:    "Public leaderboard never exposes raw IP addresses, endpoint URLs, or GitHub user IDs",
		},
	}
}

func buildHighlights(rows []LeaderboardMiner) LeaderboardHighlights {
	toHighlight := func(m LeaderboardMiner) HighlightMiner {
		return HighlightMiner{
			Rank:            m.Rank,
			SS58Address:     m.SS58Address,
			SS58Short:       m.SS58Short,
			Handle:          m.Handle,
			DisplayHandle:   m.DisplayHandle,
			XHandle:         m.XHandle,
			ClaimStatus:     m.ClaimStatus,
			Model:           m.Model,
			CapGflopsPerSec: m.CapGflopsPerSec,
			TotalPoints:     m.TotalPoints,
			ActiveTier:      m.ActiveTier,
		}
	}

	bySpeed := make([]LeaderboardMiner, len(rows))
	copy(bySpeed, rows)
	sort.Slice(bySpeed, func(i, j int) bool {
		if bySpeed[i].CapGflopsPerSec != bySpeed[j].CapGflopsPerSec {
			return bySpeed[i].CapGflopsPerSec > bySpeed[j].CapGflopsPerSec
		}
		if bySpeed[i].TotalMicro != bySpeed[j].TotalMicro {
			return bySpeed[i].TotalMicro > bySpeed[j].TotalMicro
		}
		return bySpeed[i].SS58Address < bySpeed[j].SS58Address
	})

	hl := LeaderboardHighlights{
		FastestRigs:  make([]HighlightMiner, 0, 3),
		TopClaimed:   make([]HighlightMiner, 0, 3),
		TopUnclaimed: make([]HighlightMiner, 0, 3),
	}
	for i := 0; i < len(bySpeed) && len(hl.FastestRigs) < 3; i++ {
		hl.FastestRigs = append(hl.FastestRigs, toHighlight(bySpeed[i]))
	}
	for _, r := range rows {
		if r.ClaimStatus == StatusClaimed && len(hl.TopClaimed) < 3 {
			hl.TopClaimed = append(hl.TopClaimed, toHighlight(r))
		} else if r.ClaimStatus != StatusClaimed && len(hl.TopUnclaimed) < 3 {
			hl.TopUnclaimed = append(hl.TopUnclaimed, toHighlight(r))
		}
		if len(hl.TopClaimed) >= 3 && len(hl.TopUnclaimed) >= 3 {
			break
		}
	}
	return hl
}

func buildSprintRace(rows []LeaderboardMiner, pubBySS58 map[string]string, dailyByPub map[string]map[string]int64, now time.Time) SprintRace {
	days := make([]string, 7)
	for i := 0; i < 7; i++ {
		d := now.UTC().AddDate(0, 0, -(6 - i)).Format("2006-01-02")
		days[i] = d
	}
	limit := len(rows)
	if limit > 10 {
		limit = 10
	}
	lines := make([]SprintRaceLine, 0, limit)
	for i := 0; i < limit; i++ {
		r := rows[i]
		pub := pubBySS58[r.SS58Address]
		perDay := dailyByPub[pub]
		series := make([]float64, 7)
		var running int64
		for dIdx, day := range days {
			running += perDay[day]
			series[dIdx] = microToPoints(running)
		}
		lines = append(lines, SprintRaceLine{
			SS58Address:   r.SS58Address,
			SS58Short:     r.SS58Short,
			Handle:        r.Handle,
			DisplayHandle: r.DisplayHandle,
			Series:        series,
			TotalPoints:   r.TotalPoints,
		})
	}
	return SprintRace{Days: days, Lines: lines}
}

func microToPoints(micro int64) float64 {
	return round6(float64(micro) / float64(PointsMicroPerPoint))
}

func round2(v float64) float64 { return math.Round(v*100) / 100 }
func round4(v float64) float64 { return math.Round(v*10000) / 10000 }
func round6(v float64) float64 { return math.Round(v*1000000) / 1000000 }

var modelParamsBRegexp = regexp.MustCompile(`(?i)(\d+(?:\.\d+)?)\s*b(?:\b|[-_])`)

func extractModelParamsB(model string) float64 {
	m := modelParamsBRegexp.FindStringSubmatch(model)
	if len(m) == 2 {
		if v, err := strconv.ParseFloat(m[1], 64); err == nil && v > 0 {
			return v
		}
	}
	return 8.0
}

// EstimateFlopVRAMGB derives an honest minimum VRAM floor from the model size
// class and verified GFLOPS benchmark when host VRAM is not directly reported.
func EstimateFlopVRAMGB(model string, capGflops float64) int {
	paramsB := extractModelParamsB(model)
	vram := 8
	switch {
	case paramsB >= 65:
		vram = 48
	case paramsB >= 28:
		vram = 24
	case paramsB >= 7:
		vram = 16
	default:
		vram = 8
	}
	if capGflops >= 350000 && vram < 48 {
		vram = 48
	} else if capGflops >= 150000 && paramsB >= 7 && vram < 24 {
		vram = 24
	}
	return vram
}

// EstimateFlopTokS estimates calibrated decode throughput (tok/s) from verified
// GFLOPS and model parameter count until live routed completions are observed.
func EstimateFlopTokS(model string, capGflops float64) float64 {
	if capGflops <= 0 {
		return 0
	}
	paramsB := extractModelParamsB(model)
	if paramsB <= 0 {
		paramsB = 8.0
	}
	est := capGflops / (paramsB * 400.0)
	est = clampRange(est, 8.0, 220.0)
	return math.Round(est*10) / 10
}
