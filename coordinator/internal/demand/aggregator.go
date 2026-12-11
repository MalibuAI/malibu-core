// Package demand implements the anti-gamed live buyer demand and
// supply-deficit aggregator for demand-rank.json.
//
// It consumes settled, deduplicated paid demand events, enforces owner-cluster
// self-dealing exclusion, per-principal whale caps, k-anonymity floors, and
// multi-day EMA + step-delta + min_dwell_hours hysteresis smoothing, and emits
// a deterministic Feed matching the existing SPEC-023 demand-rank.json schema
// (validated by coordinator/internal/buyer/autotune_feeds.go::validateDemandRankFeed
// with source = "macprovider_buyer_supply_deficit_v1").
package demand

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strings"
	"time"
)

const (
	// PolicyVersion is the normative autotune policy version emitted in demand-rank.json.
	PolicyVersion = "autotune-policy-v1"
	// SourceID is the demand-rank.json source identifier accepted by coordinator's autotune_feeds.go.
	SourceID = "macprovider_buyer_supply_deficit_v1"
	// ColdStartFloor is the locked SPEC-023 cold-start floor.
	ColdStartFloor = 0.15
	// DiversificationBand is the locked SPEC-023 schema constant (retained in
	// demand-rank.json for forward compatibility; not a cap on demand_weight).
	DiversificationBand = 0.85

	// MaxMinDwellHours is the upper bound enforced by validateDemandRankFeed.
	MaxMinDwellHours = 720
	// MinSupplyDeficitMultiplier is the lower bound enforced by validateDemandRankFeed.
	MinSupplyDeficitMultiplier = 0.5
	// MaxSupplyDeficitMultiplier is the upper bound enforced by validateDemandRankFeed.
	MaxSupplyDeficitMultiplier = 2.0

	// DefaultWindowDuration bounds the lookback window for demand events.
	DefaultWindowDuration = 7 * 24 * time.Hour
	// DefaultKAnonymityMin is the minimum number of distinct paid owner-clusters
	// above MinPrincipalSpendUSD required before lifting demand_weight above ColdStartFloor
	// or supply_deficit_multiplier above 1.0. With MaxPrincipalShare = 0.15, at least
	// ceil(1 / 0.15) = 7 distinct principals are required so no single principal can
	// exceed 15% of a qualifying model's demand.
	DefaultKAnonymityMin = 7
	// DefaultMinPrincipalSpendUSD is the minimum settled USD spend for a principal
	// to count toward k-anonymity.
	DefaultMinPrincipalSpendUSD = 0.10
	// DefaultMaxPrincipalShare is the maximum fraction (15%) of a model's capped
	// demand that any single buyer/owner-cluster may contribute.
	DefaultMaxPrincipalShare = 0.15
	// DefaultEMAHalfLifeHours is the multi-day EMA half-life (72h = 3 days).
	DefaultEMAHalfLifeHours = 72.0
	// DefaultMaxWeightStepDelta caps per-refresh demand_weight change.
	DefaultMaxWeightStepDelta = 0.10
	// DefaultMaxMultiplierStepDelta caps per-refresh supply_deficit_multiplier change.
	DefaultMaxMultiplierStepDelta = 0.20
	// DefaultMinDwellHours is the default hysteresis dwell window.
	DefaultMinDwellHours = 24
	// DefaultHysteresisDeadband prevents rank churn from tiny score differences
	// during the min_dwell_hours window.
	DefaultHysteresisDeadband = 0.02
)

var modelKeyPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._/-]{0,127}$`)

// Params configures the anti-gaming and smoothing bounds of the aggregator.
type Params struct {
	WindowDuration          time.Duration
	KAnonymityMin           int
	MinPrincipalSpendUSD    float64
	MaxPrincipalShare       float64
	EMAHalfLifeHours        float64
	MaxWeightStepDelta      float64
	MaxMultiplierStepDelta  float64
	MinDwellHours           int
	HysteresisDeadband      float64
	FeedTTL                 time.Duration
	RequireOwnerAttribution bool
}

// DefaultParams returns production-safe anti-gaming defaults.
func DefaultParams() Params {
	return Params{
		WindowDuration:          DefaultWindowDuration,
		KAnonymityMin:           DefaultKAnonymityMin,
		MinPrincipalSpendUSD:    DefaultMinPrincipalSpendUSD,
		MaxPrincipalShare:       DefaultMaxPrincipalShare,
		EMAHalfLifeHours:        DefaultEMAHalfLifeHours,
		MaxWeightStepDelta:      DefaultMaxWeightStepDelta,
		MaxMultiplierStepDelta:  DefaultMaxMultiplierStepDelta,
		MinDwellHours:           DefaultMinDwellHours,
		HysteresisDeadband:      DefaultHysteresisDeadband,
		FeedTTL:                 24 * time.Hour,
		RequireOwnerAttribution: true,
	}
}

// Validate enforces strong anti-gaming bounds on Params.
func (p Params) Validate() error {
	if p.WindowDuration <= 0 || p.WindowDuration > 30*24*time.Hour {
		return errors.New("demand: window_duration must be in (0, 720h]")
	}
	if !isFiniteNonNeg(p.MaxPrincipalShare) || p.MaxPrincipalShare <= 0 || p.MaxPrincipalShare > DefaultMaxPrincipalShare {
		return fmt.Errorf("demand: max_principal_share must be finite and in (0, %.2f]", DefaultMaxPrincipalShare)
	}
	minK := int(math.Ceil(1.0 / p.MaxPrincipalShare))
	if minK < DefaultKAnonymityMin {
		minK = DefaultKAnonymityMin
	}
	if p.KAnonymityMin < minK {
		return fmt.Errorf("demand: k_anonymity_min must be >= %d to enforce max_principal_share=%.2f", minK, p.MaxPrincipalShare)
	}
	if !isFiniteNonNeg(p.MinPrincipalSpendUSD) || p.MinPrincipalSpendUSD <= 0 {
		return errors.New("demand: min_principal_spend_usd must be finite and > 0")
	}
	if !isFiniteNonNeg(p.EMAHalfLifeHours) || p.EMAHalfLifeHours <= 0 {
		return errors.New("demand: ema_half_life_hours must be finite and > 0")
	}
	if !isFiniteNonNeg(p.MaxWeightStepDelta) || p.MaxWeightStepDelta <= 0 || p.MaxWeightStepDelta > 1.0 {
		return errors.New("demand: max_weight_step_delta must be finite and in (0, 1.0]")
	}
	if !isFiniteNonNeg(p.MaxMultiplierStepDelta) || p.MaxMultiplierStepDelta <= 0 || p.MaxMultiplierStepDelta > 1.5 {
		return errors.New("demand: max_multiplier_step_delta must be finite and in (0, 1.5]")
	}
	if p.MinDwellHours < 0 || p.MinDwellHours > MaxMinDwellHours {
		return fmt.Errorf("demand: min_dwell_hours must be in [0, %d]", MaxMinDwellHours)
	}
	if !isFiniteNonNeg(p.HysteresisDeadband) || p.HysteresisDeadband > 0.5 {
		return errors.New("demand: hysteresis_deadband must be finite and in [0, 0.5]")
	}
	if p.FeedTTL <= 0 {
		return errors.New("demand: feed_ttl must be > 0")
	}
	return nil
}

// SignalEvent represents a single request/settlement telemetry event.
//
// Trust boundary: BuyerHash, OwnerClusterID, ProviderOwnerClusterID, TrafficClass,
// Settled, and SettledUSD MUST be populated from authoritative server-side
// settlement and ownership records (never from unverified client headers).
type SignalEvent struct {
	RequestID              string    `json:"request_id"`
	Timestamp              time.Time `json:"timestamp"`
	BuyerHash              string    `json:"buyer_hash"`
	OwnerClusterID         string    `json:"owner_cluster_id"`
	ProviderOwnerClusterID string    `json:"provider_owner_cluster_id"`
	TrafficClass           string    `json:"traffic_class"`
	RequestedModel         string    `json:"requested_model"`
	TerminalResult         string    `json:"terminal_result"`
	FailureReason          string    `json:"failure_reason,omitempty"`
	Settled                bool      `json:"settled"`
	SettledUSD             float64   `json:"settled_usd"`
	OwnerSelfTest          bool      `json:"owner_self_test,omitempty"`
	SelfDealing            bool      `json:"self_dealing,omitempty"`
}

// ModelSpec describes a catalog model's supply target and current ready supply.
type ModelSpec struct {
	Recommendable      bool `json:"recommendable"`
	MinProviderTarget  int  `json:"min_provider_target"`
	ReadyProviderCount int  `json:"ready_provider_count"`
}

// PreviousRowState captures prior smoothed state for EMA, step-delta, and dwell hysteresis.
type PreviousRowState struct {
	DemandWeight            float64   `json:"demand_weight"`
	SupplyDeficitMultiplier float64   `json:"supply_deficit_multiplier"`
	Rank                    *int      `json:"rank"`
	LastRankChangedAt       time.Time `json:"last_rank_changed_at"`
}

// PreviousState holds the prior refresh timestamp and per-model state.
type PreviousState struct {
	GeneratedAt time.Time                   `json:"generated_at"`
	Sequence    int64                       `json:"sequence"`
	Rows        map[string]PreviousRowState `json:"rows"`
}

// Feed is the deterministic demand-rank.json wire schema.
type Feed struct {
	Version             string         `json:"version"`
	PolicyVersion       string         `json:"policy_version"`
	GeneratedAt         string         `json:"generated_at"`
	ExpiresAt           string         `json:"expires_at,omitempty"`
	Sequence            *int64         `json:"sequence,omitempty"`
	Source              string         `json:"source"`
	ColdStartFloor      float64        `json:"cold_start_floor"`
	DiversificationBand float64        `json:"diversification_band"`
	Rows                map[string]Row `json:"rows"`
}

// Row is a single model entry in demand-rank.json.
type Row struct {
	DemandWeight            float64  `json:"demand_weight"`
	Rank                    *int     `json:"rank"`
	Recommendable           bool     `json:"recommendable"`
	MinProviderTarget       int      `json:"min_provider_target"`
	ReadyProviderCount      *int     `json:"ready_provider_count,omitempty"`
	SupplyDeficitMultiplier *float64 `json:"supply_deficit_multiplier,omitempty"`
	MinDwellHours           *int     `json:"min_dwell_hours,omitempty"`
}

// AggregateResult contains the emitted Feed, updated state for the next refresh,
// and diagnostic counters for observability/testing.
type AggregateResult struct {
	Feed                        Feed
	NextState                   PreviousState
	AcceptedEvents              int
	RejectedFreeOrDemo          int
	RejectedUnknownTrafficClass int
	RejectedUnsettled           int
	RejectedFailure             int
	RejectedSelfTest            int
	RejectedSelfDealing         int
	RejectedDuplicate           int
	RejectedConflictingDup      int
	RejectedOutOfWindow         int
	RejectedUnknownModel        int
	RejectedMalformedIdentity   int
	RejectedMissingAttribution  int
	RejectedInvalidAmounts      int
}

// Aggregate computes an anti-gamed demand-rank.json Feed from raw telemetry events,
// catalog model specs, and optional previous state.
func Aggregate(
	now time.Time,
	params Params,
	models map[string]ModelSpec,
	events []SignalEvent,
	prev *PreviousState,
) (AggregateResult, error) {
	if err := params.Validate(); err != nil {
		return AggregateResult{}, err
	}
	if len(models) == 0 {
		return AggregateResult{}, errors.New("demand: models must not be empty")
	}
	nowUTC := now.UTC()
	if nowUTC.IsZero() {
		return AggregateResult{}, errors.New("demand: now must be non-zero")
	}
	if prev != nil {
		if prev.Sequence < 0 {
			return AggregateResult{}, errors.New("demand: previous state sequence must be >= 0")
		}
		if !prev.GeneratedAt.IsZero() && !nowUTC.After(prev.GeneratedAt.UTC()) {
			return AggregateResult{}, errors.New("demand: now must be strictly after previous generated_at")
		}
	}

	modelKeys := make([]string, 0, len(models))
	for k, spec := range models {
		if !modelKeyPattern.MatchString(k) {
			return AggregateResult{}, fmt.Errorf("demand: invalid model key %q", k)
		}
		if spec.MinProviderTarget < 0 {
			return AggregateResult{}, fmt.Errorf("demand: model %q min_provider_target must be >= 0", k)
		}
		if spec.ReadyProviderCount < 0 {
			return AggregateResult{}, fmt.Errorf("demand: model %q ready_provider_count must be >= 0", k)
		}
		modelKeys = append(modelKeys, k)
	}
	sort.Strings(modelKeys)

	windowStart := nowUTC.Add(-params.WindowDuration)

	// model -> principal -> summed settled USD
	modelPrincipalSpend := make(map[string]map[string]float64, len(models))
	for _, k := range modelKeys {
		modelPrincipalSpend[k] = make(map[string]float64)
	}

	type acceptedEvent struct {
		reqID     string
		modelKey  string
		principal string
		usd       float64
	}
	candidates := make([]acceptedEvent, 0, len(events))

	var res AggregateResult
	for _, ev := range events {
		reqID := strings.TrimSpace(ev.RequestID)
		if reqID == "" {
			res.RejectedMalformedIdentity++
			continue
		}

		evTime := ev.Timestamp.UTC()
		if evTime.IsZero() || evTime.Before(windowStart) || evTime.After(nowUTC) {
			res.RejectedOutOfWindow++
			continue
		}

		if ev.OwnerSelfTest {
			res.RejectedSelfTest++
			continue
		}

		tc := strings.ToLower(strings.TrimSpace(ev.TrafficClass))
		switch tc {
		case "paid":
		case "free", "demo":
			res.RejectedFreeOrDemo++
			continue
		default:
			res.RejectedUnknownTrafficClass++
			continue
		}

		if strings.ToLower(strings.TrimSpace(ev.TerminalResult)) != "success" || strings.TrimSpace(ev.FailureReason) != "" {
			res.RejectedFailure++
			continue
		}

		if !ev.Settled {
			res.RejectedUnsettled++
			continue
		}

		buyer := strings.TrimSpace(ev.BuyerHash)
		if buyer == "" {
			res.RejectedMalformedIdentity++
			continue
		}
		principal := strings.TrimSpace(ev.OwnerClusterID)
		provOwner := strings.TrimSpace(ev.ProviderOwnerClusterID)
		if params.RequireOwnerAttribution && (principal == "" || provOwner == "") {
			res.RejectedMissingAttribution++
			continue
		}
		if principal == "" {
			principal = buyer
		}
		if ev.SelfDealing || (provOwner != "" && (provOwner == principal || provOwner == buyer)) {
			res.RejectedSelfDealing++
			continue
		}

		modelKey := strings.TrimSpace(ev.RequestedModel)
		if _, ok := models[modelKey]; !ok {
			res.RejectedUnknownModel++
			continue
		}

		if !isFiniteNonNeg(ev.SettledUSD) || ev.SettledUSD <= 0 {
			res.RejectedInvalidAmounts++
			continue
		}

		candidates = append(candidates, acceptedEvent{
			reqID:     reqID,
			modelKey:  modelKey,
			principal: principal,
			usd:       ev.SettledUSD,
		})
	}

	// Group by RequestID deterministically: exact duplicates are deduplicated;
	// conflicting duplicates (same RequestID with different model/principal/usd)
	// are rejected entirely so an attacker cannot inject a conflicting replay.
	byReqID := make(map[string][]acceptedEvent, len(candidates))
	reqIDs := make([]string, 0, len(candidates))
	for _, ae := range candidates {
		if _, exists := byReqID[ae.reqID]; !exists {
			reqIDs = append(reqIDs, ae.reqID)
		}
		byReqID[ae.reqID] = append(byReqID[ae.reqID], ae)
	}
	sort.Strings(reqIDs)
	for _, reqID := range reqIDs {
		group := byReqID[reqID]
		first := group[0]
		conflict := false
		for _, other := range group[1:] {
			if other.modelKey != first.modelKey || other.principal != first.principal || other.usd != first.usd {
				conflict = true
				break
			}
		}
		if conflict {
			res.RejectedConflictingDup += len(group)
			continue
		}
		res.RejectedDuplicate += len(group) - 1
		modelPrincipalSpend[first.modelKey][first.principal] += first.usd
		res.AcceptedEvents++
	}

	// Compute whale-capped spend and k-anonymity qualification per recommendable model.
	cappedSpend := make(map[string]float64, len(models))
	qualifiesK := make(map[string]bool, len(models))
	maxCappedSpend := 0.0

	for _, k := range modelKeys {
		if !models[k].Recommendable {
			qualifiesK[k] = false
			cappedSpend[k] = 0
			continue
		}
		spends := modelPrincipalSpend[k]
		qualifyingSpends := make(map[string]float64, len(spends))
		for pID, amt := range spends {
			if isFiniteNonNeg(amt) && amt >= params.MinPrincipalSpendUSD {
				qualifyingSpends[pID] = amt
			}
		}
		if len(qualifyingSpends) < params.KAnonymityMin {
			qualifiesK[k] = false
			cappedSpend[k] = 0
			continue
		}
		qualifiesK[k] = true
		total := computeWhaleCappedSpend(qualifyingSpends, params.MaxPrincipalShare)
		if !isFiniteNonNeg(total) {
			qualifiesK[k] = false
			cappedSpend[k] = 0
			continue
		}
		cappedSpend[k] = total
		if total > maxCappedSpend {
			maxCappedSpend = total
		}
	}

	// Compute EMA alpha from elapsed time since previous refresh.
	alpha := 1.0
	var dtHours float64
	if prev != nil && !prev.GeneratedAt.IsZero() {
		dtHours = nowUTC.Sub(prev.GeneratedAt.UTC()).Hours()
		if dtHours <= 0 {
			alpha = 0.0
		} else {
			alpha = 1.0 - math.Exp(-math.Ln2*dtHours/params.EMAHalfLifeHours)
		}
	}

	rows := make(map[string]Row, len(models))
	nextRows := make(map[string]PreviousRowState, len(models))
	computedWeights := make(map[string]float64, len(models))

	for _, k := range modelKeys {
		spec := models[k]
		var targetWeight float64
		var targetMult float64

		if spec.Recommendable && qualifiesK[k] && isFiniteNonNeg(maxCappedSpend) && maxCappedSpend > 0 {
			targetWeight = cappedSpend[k] / maxCappedSpend
			if !isFiniteNonNeg(targetWeight) {
				targetWeight = 0.0
			} else if targetWeight > 1.0 {
				targetWeight = 1.0
			}
			targetMult = computeSupplyDeficitMultiplier(spec, true)
		} else {
			// Non-recommendable or sub-k-anonymous models cannot lift above ColdStartFloor / neutral 1.0.
			if spec.Recommendable {
				targetWeight = ColdStartFloor
			} else {
				targetWeight = 0.0
			}
			targetMult = 1.0
		}

		// Apply EMA + bounded step deltas when previous state exists.
		// If prev exists but omits this model (newly added model), start from
		// cold-start baseline so a single refresh cannot jump 0 -> 1.0.
		newWeight := targetWeight
		newMult := targetMult
		var prevRow *PreviousRowState
		if prev != nil {
			pr, ok := prev.Rows[k]
			if !ok {
				baselineWeight := 0.0
				if spec.Recommendable {
					baselineWeight = ColdStartFloor
				}
				pr = PreviousRowState{
					DemandWeight:            baselineWeight,
					SupplyDeficitMultiplier: 1.0,
				}
			}
			prevRow = &pr
			emaWeight := alpha*targetWeight + (1.0-alpha)*pr.DemandWeight
			newWeight = clampDelta(emaWeight, pr.DemandWeight, params.MaxWeightStepDelta)

			prevMult := pr.SupplyDeficitMultiplier
			if prevMult < MinSupplyDeficitMultiplier || prevMult > MaxSupplyDeficitMultiplier {
				prevMult = 1.0
			}
			emaMult := alpha*targetMult + (1.0-alpha)*prevMult
			newMult = clampDelta(emaMult, prevMult, params.MaxMultiplierStepDelta)
		}

		// Hard security invariant: non-recommendable models stay at 0 / 1.0;
		// sub-k-anonymous models never lift above ColdStartFloor / 1.0.
		if !spec.Recommendable {
			newWeight = 0.0
			newMult = 1.0
		} else if !qualifiesK[k] {
			if newWeight > ColdStartFloor {
				newWeight = ColdStartFloor
			}
			if newMult > 1.0 {
				newMult = 1.0
			}
		}

		newWeight = clamp(round6(newWeight), 0.0, 1.0)
		newMult = clamp(round6(newMult), MinSupplyDeficitMultiplier, MaxSupplyDeficitMultiplier)
		computedWeights[k] = newWeight

		ready := spec.ReadyProviderCount
		dwell := params.MinDwellHours
		multCopy := newMult
		rows[k] = Row{
			DemandWeight:            newWeight,
			Rank:                    nil,
			Recommendable:           spec.Recommendable,
			MinProviderTarget:       spec.MinProviderTarget,
			ReadyProviderCount:      &ready,
			SupplyDeficitMultiplier: &multCopy,
			MinDwellHours:           &dwell,
		}
		var lastChanged time.Time
		if prevRow != nil {
			lastChanged = prevRow.LastRankChangedAt
		}
		nextRows[k] = PreviousRowState{
			DemandWeight:            newWeight,
			SupplyDeficitMultiplier: newMult,
			LastRankChangedAt:       lastChanged,
		}
	}

	// Deterministic ranking with min_dwell_hours hysteresis for recommendable k-anonymous models.
	rankCandidates := make([]string, 0, len(models))
	for _, k := range modelKeys {
		if models[k].Recommendable && qualifiesK[k] && computedWeights[k] > 0 {
			rankCandidates = append(rankCandidates, k)
		}
	}

	// Sort by demand_weight descending, then model key ascending.
	sort.Slice(rankCandidates, func(i, j int) bool {
		ki, kj := rankCandidates[i], rankCandidates[j]
		wi, wj := computedWeights[ki], computedWeights[kj]
		if wi != wj {
			return wi > wj
		}
		return ki < kj
	})

	// Apply min_dwell_hours hysteresis: start from previous rank order for
	// previously ranked models, then promote a challenger ahead of an incumbent
	// only when its weight exceeds the incumbent by > HysteresisDeadband or
	// the incumbent's min_dwell_hours window has elapsed.
	if prev != nil && params.MinDwellHours > 0 && params.HysteresisDeadband > 0 {
		dwellDur := time.Duration(params.MinDwellHours) * time.Hour
		sort.SliceStable(rankCandidates, func(i, j int) bool {
			ki, kj := rankCandidates[i], rankCandidates[j]
			pi, okI := prev.Rows[ki]
			pj, okJ := prev.Rows[kj]
			if okI && pi.Rank != nil && okJ && pj.Rank != nil {
				if *pi.Rank != *pj.Rank {
					return *pi.Rank < *pj.Rank
				}
			} else if okI && pi.Rank != nil {
				return true
			} else if okJ && pj.Rank != nil {
				return false
			}
			wi, wj := computedWeights[ki], computedWeights[kj]
			if wi != wj {
				return wi > wj
			}
			return ki < kj
		})
		for i := 1; i < len(rankCandidates); i++ {
			for j := i; j > 0; j-- {
				challenger, incumbent := rankCandidates[j], rankCandidates[j-1]
				wc, wi := computedWeights[challenger], computedWeights[incumbent]
				if wc <= wi {
					break
				}
				pi, okI := prev.Rows[incumbent]
				incumbentInDwell := okI && pi.Rank != nil && !pi.LastRankChangedAt.IsZero() && nowUTC.Sub(pi.LastRankChangedAt.UTC()) < dwellDur
				if !incumbentInDwell || wc-wi > params.HysteresisDeadband {
					rankCandidates[j], rankCandidates[j-1] = incumbent, challenger
				} else {
					break
				}
			}
		}
	}

	for idx, k := range rankCandidates {
		r := idx + 1
		row := rows[k]
		row.Rank = &r
		rows[k] = row

		ns := nextRows[k]
		rankCopy := r
		ns.Rank = &rankCopy
		if prev == nil {
			ns.LastRankChangedAt = nowUTC
		} else if pr, ok := prev.Rows[k]; !ok || pr.Rank == nil || *pr.Rank != r {
			ns.LastRankChangedAt = nowUTC
		}
		nextRows[k] = ns
	}

	var seq int64 = 1
	if prev != nil && prev.Sequence >= 0 {
		seq = prev.Sequence + 1
	}

	feed := Feed{
		PolicyVersion:       PolicyVersion,
		GeneratedAt:         nowUTC.Format(time.RFC3339),
		ExpiresAt:           nowUTC.Add(params.FeedTTL).Format(time.RFC3339),
		Sequence:            &seq,
		Source:              SourceID,
		ColdStartFloor:      ColdStartFloor,
		DiversificationBand: DiversificationBand,
		Rows:                rows,
	}
	feed.Version = computeFeedVersion(nowUTC, seq, rows)

	res.Feed = feed
	res.NextState = PreviousState{
		GeneratedAt: nowUTC,
		Sequence:    seq,
		Rows:        nextRows,
	}
	return res, nil
}

// MarshalDeterministicJSON serializes Feed deterministically with Go's sorted map keys.
func (f Feed) MarshalDeterministicJSON() ([]byte, error) {
	return json.Marshal(f)
}

// computeWhaleCappedSpend caps every principal via strict water-filling so no
// single principal can ever contribute more than maxShare (15%) of a model's
// qualifying demand (requires len(spends) >= ceil(1/maxShare)).
func computeWhaleCappedSpend(spends map[string]float64, maxShare float64) float64 {
	if len(spends) == 0 {
		return 0
	}
	vals := make([]float64, 0, len(spends))
	for _, v := range spends {
		if v > 0 && isFiniteNonNeg(v) {
			vals = append(vals, v)
		}
	}
	n := len(vals)
	if n == 0 {
		return 0
	}
	sort.Float64s(vals)

	p := math.Max(maxShare, 1.0/float64(n))
	prefixSum := make([]float64, n+1)
	for i, v := range vals {
		prefixSum[i+1] = prefixSum[i] + v
	}

	bestTotal := prefixSum[n]
	found := false
	for m := 1; m < n; m++ {
		if float64(m)*p >= 1.0-1e-12 {
			break
		}
		u := prefixSum[n-m]
		capVal := (p / (1.0 - float64(m)*p)) * u
		if vals[n-m] > capVal && vals[n-m-1] <= capVal+1e-12 {
			bestTotal = u + float64(m)*capVal
			found = true
			break
		}
	}
	if !found && vals[n-1] > p*bestTotal+1e-12 {
		// Fixed-point fallback if numerical edge case missed the breakpoint.
		total := bestTotal
		for iter := 0; iter < 64; iter++ {
			capVal := p * total
			nextTotal := 0.0
			for _, v := range vals {
				if v > capVal {
					nextTotal += capVal
				} else {
					nextTotal += v
				}
			}
			if math.Abs(nextTotal-total) <= 1e-12 {
				total = nextTotal
				break
			}
			total = nextTotal
		}
		bestTotal = total
	}
	return bestTotal
}

func computeSupplyDeficitMultiplier(spec ModelSpec, recommendableAndQualifies bool) float64 {
	if !recommendableAndQualifies || spec.MinProviderTarget <= 0 {
		return 1.0
	}
	ratio := float64(spec.ReadyProviderCount) / float64(spec.MinProviderTarget)
	if ratio < 1.0 {
		// Deficit: linearly scales from 1.0 (at target) to 2.0 (at 0 ready providers).
		return clamp(1.0+(1.0-ratio), 1.0, MaxSupplyDeficitMultiplier)
	}
	// Surplus: linearly scales from 1.0 (at target) down to 0.5 (at >= 2x target).
	return clamp(1.0-0.5*math.Min(1.0, ratio-1.0), MinSupplyDeficitMultiplier, 1.0)
}

func computeFeedVersion(nowUTC time.Time, seq int64, rows map[string]Row) string {
	raw, _ := json.Marshal(rows)
	sum := sha256.Sum256(raw)
	return fmt.Sprintf("demand-%s-s%d-%s", nowUTC.Format("2006-01-02T15-04-05Z"), seq, hex.EncodeToString(sum[:6]))
}

func clampDelta(target, prev, maxDelta float64) float64 {
	if target > prev+maxDelta {
		return prev + maxDelta
	}
	if target < prev-maxDelta {
		return prev - maxDelta
	}
	return target
}

func clamp(v, lo, hi float64) float64 {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

func round6(v float64) float64 {
	return math.Round(v*1e6) / 1e6
}

func isFiniteNonNeg(v float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0) && v >= 0
}
