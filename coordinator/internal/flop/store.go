package flop

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/augstar/macprovider-ss58"
	"github.com/lib/pq"
)

var (
	ErrNotReady                = errors.New("flop leaderboard snapshot not ready")
	ErrChallengeNotFound       = errors.New("challenge not found")
	ErrChallengeExpired        = errors.New("challenge expired")
	ErrChallengeConsumed       = errors.New("challenge already consumed")
	ErrInvalidSignature        = errors.New("invalid sr25519 signature")
	ErrAlreadyClaimed          = errors.New("miner already claimed by another account")
	ErrHandleTaken             = errors.New("display_handle is already taken")
	ErrClaimLimitExceeded      = errors.New("maximum 10 active claims per github user")
	ErrOptedOut                = errors.New("miner has opted out")
	ErrNotClaimed              = errors.New("miner is not claimed")
	ErrForbidden               = errors.New("miner is not owned by this account")
	ErrInvalidInput            = errors.New("invalid request")
	ErrBridgeProofUnconfigured = errors.New("bridge proof verification is not configured")
	ErrInvalidProof            = errors.New("invalid bridge proof")
	ErrProofExpired            = errors.New("bridge proof timestamp outside replay window")
	ErrProofReplayed           = errors.New("bridge proof channel settlement already attributed")
	ErrBillingNotFound         = errors.New("routed billing charge not found")
	ErrBillingMismatch         = errors.New("routed billing charge does not match request")
)

// ChallengeRecord stores a pending sr25519 challenge.
type ChallengeRecord struct {
	NonceHash    string
	Action       string
	PubkeyHex    string
	SS58Address  string
	AccountID    string
	GitHubUserID int64
	Message      string
	ExpiresAt    time.Time
	ConsumedAt   *time.Time
}

// LedgerEntry models an append-only row in flop_points_ledger.
type LedgerEntry struct {
	PubkeyHex      string
	EpochDay       time.Time
	Track          string
	PointsMicro    int64
	IdempotencyKey string
	SourceRef      string
	Status         string
	PolicyVersion  string
}

// MinerUpsert holds current-state persistence data for flop_miners_current.
type MinerUpsert struct {
	PubkeyHex       string
	SS58Address     string
	Handle          string
	Model           string
	IPGroupID       string
	OrgClusterID    string
	BehindCDN       bool
	OptOut          bool
	WashStatus      string
	Ready24h        float64
	Live7d          float64
	SettledCount    int64
	TimeoutsCount   int64
	GNTotal         float64
	PaidFLOP        float64
	CapGflopsPerSec float64
	TotalStakeFLOP  float64
	CanaryStatus    string
	SnapshotJSON    []byte
}

// MinerClusterContext summarizes claim, cluster, opt-out, and wash state for
// active routed attribution and fail-closed self-dealing checks.
type MinerClusterContext struct {
	OrgClusterID  string
	ClusterPubs   []string
	MinerClaim    *MinerClaimRecord
	ClusterClaims []MinerClaimRecord
	OptOut        bool
	WashFlagged   bool
}

const (
	MaxDailyBridgeTelemetryPerMiner   = 5_000
	MaxDailyBridgeTelemetryGNPerMiner = 25_000_000.0
)

// packMinerCommitSeq packs append-only BIGSERIAL id (036, 0 DELETEs) + one-way paid count into uint64.
func packMinerCommitSeq(maxID, paid uint64) uint64 {
	return (min(maxID, (1<<36)-1) << 28) | min(paid, (1<<28)-1)
}

func isPGReqIDConflict(err error) bool {
	var e *pq.Error
	return errors.As(err, &e) && e.Code == "23505" && e.Constraint == "flop_routed_executions_request_id_key"
}

// RoutedExecutionCommitResult reports the atomic outcome of persisting a
// routed execution and any capped active points ledger credit.
type RoutedExecutionCommitResult struct {
	Duplicate          bool
	AwardedPointsMicro int64
	CappedByBuyerLimit bool

	UpgradedFromTelemetry bool
	DailyTelemetryCapped  bool
	MinerRoutedCount      int64
	MinerRoutedGN         float64
	MinerCommitSeq        uint64 // monotonic per-miner commit sequence under flop_pub
}

// Store abstracts durable persistence for the isolated FLOP campaign ledger.
type Store interface {
	SaveChallenge(ctx context.Context, ch ChallengeRecord) error
	ClaimMiner(ctx context.Context, chNonceHash, pubkeyHex, ss58Addr, accountID string, ghID int64, sigHex, displayHandle, xHandle string, now time.Time) (MinerClaimRecord, error)
	OptOutMiner(ctx context.Context, chNonceHash, pubkeyHex, ss58Addr, sigHex string, now time.Time) error
	ReenrollMiner(ctx context.Context, chNonceHash, pubkeyHex, ss58Addr, sigHex string, now time.Time) error
	UpdateProfile(ctx context.Context, pubkeyHex, accountID string, ghID int64, displayHandle, xHandle string, now time.Time) (MinerClaimRecord, error)
	ListMyMiners(ctx context.Context, accountID string, ghID int64) ([]MinerClaimRecord, error)
	DeleteAccountClaims(ctx context.Context, accountID string) error
	LoadCampaignState(ctx context.Context, day time.Time) (claims map[string]MinerClaimRecord, optOuts map[string]bool, daily map[string]DailySnapshotMetrics, historyDays map[string]int, totals SeasonTotals, err error)
	PersistRefresh(ctx context.Context, miners []MinerUpsert, daily []DailySnapshotMetrics, ledger []LedgerEntry, projection *LeaderboardPayload, now time.Time) error
	AppendAuditEvent(ctx context.Context, eventType, pubkeyHex, actor string, detail any) error
	LookupMinerClusterContext(ctx context.Context, pubkeyHex string) (MinerClusterContext, error)
	RecordRoutedExecution(ctx context.Context, rec RoutedExecutionRecord, ledger *LedgerEntry, buyerConcentrationCapMicro int64, minDistinctBuyers int, now time.Time) (RoutedExecutionCommitResult, error)
	UpdateLeaderboardProjection(ctx context.Context, projection *LeaderboardPayload, now time.Time) error
}

// MemoryStore implements Store in memory for unit tests and DSN-less local mode.
type MemoryStore struct {
	mu              sync.RWMutex
	challenges      map[string]ChallengeRecord
	claims          map[string]MinerClaimRecord
	optOuts         map[string]time.Time
	miners          map[string]MinerUpsert
	daily           map[string]DailySnapshotMetrics // key: pubkey|YYYY-MM-DD
	ledger          []LedgerEntry
	idempSeen       map[string]struct{}
	executions      map[string]RoutedExecutionRecord
	execByChannel   map[string]string
	execLedgerAward map[string]int64
	execRowID       map[string]uint64
	nextExecID      uint64
	projection      *LeaderboardPayload
}

// NewMemoryStore constructs an isolated in-memory FLOP campaign store.
func NewMemoryStore() *MemoryStore {
	return &MemoryStore{
		challenges:      make(map[string]ChallengeRecord),
		claims:          make(map[string]MinerClaimRecord),
		optOuts:         make(map[string]time.Time),
		miners:          make(map[string]MinerUpsert),
		daily:           make(map[string]DailySnapshotMetrics),
		idempSeen:       make(map[string]struct{}),
		executions:      make(map[string]RoutedExecutionRecord),
		execByChannel:   make(map[string]string),
		execLedgerAward: make(map[string]int64),
		execRowID:       make(map[string]uint64),
	}
}

func (s *MemoryStore) SaveChallenge(_ context.Context, ch ChallengeRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.challenges[ch.NonceHash] = ch
	return nil
}

func (s *MemoryStore) verifyChallengeLocked(nonceHash, expectedAction, pubkeyHex, accountID string, ghID int64, sigBytes []byte, pub [32]byte, now time.Time) (ChallengeRecord, error) {
	ch, ok := s.challenges[nonceHash]
	if !ok {
		return ChallengeRecord{}, ErrChallengeNotFound
	}
	if ch.ConsumedAt != nil {
		return ChallengeRecord{}, ErrChallengeConsumed
	}
	if !now.Before(ch.ExpiresAt) {
		return ChallengeRecord{}, ErrChallengeExpired
	}
	if ch.Action != expectedAction || ch.PubkeyHex != pubkeyHex {
		return ChallengeRecord{}, ErrChallengeNotFound
	}
	if expectedAction == ActionClaim && (ch.AccountID != accountID || ch.GitHubUserID != ghID) {
		return ChallengeRecord{}, ErrForbidden
	}
	if err := ss58.VerifySR25519(pub, []byte(ch.Message), sigBytes); err != nil {
		return ChallengeRecord{}, ErrInvalidSignature
	}
	return ch, nil
}

func (s *MemoryStore) ClaimMiner(_ context.Context, chNonceHash, pubkeyHex, ss58Addr, accountID string, ghID int64, sigHex, displayHandle, xHandle string, now time.Time) (MinerClaimRecord, error) {
	_, pub, err := ss58.DecodeSS58(ss58Addr)
	if err != nil {
		return MinerClaimRecord{}, fmt.Errorf("%w: %v", ErrInvalidInput, err)
	}
	sigBytes, err := decodeSignatureHex(sigHex)
	if err != nil {
		return MinerClaimRecord{}, ErrInvalidSignature
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if _, opted := s.optOuts[pubkeyHex]; opted {
		return MinerClaimRecord{}, ErrOptedOut
	}
	ch, err := s.verifyChallengeLocked(chNonceHash, ActionClaim, pubkeyHex, accountID, ghID, sigBytes, pub, now)
	if err != nil {
		return MinerClaimRecord{}, err
	}

	if existing, ok := s.claims[pubkeyHex]; ok && existing.Status == "active" {
		if existing.GitHubUserID != ghID || existing.AccountID != accountID {
			return MinerClaimRecord{}, ErrAlreadyClaimed
		}
	}

	activeCount := 0
	for pubKey, c := range s.claims {
		if c.Status == "active" && c.GitHubUserID == ghID && pubKey != pubkeyHex {
			activeCount++
		}
		if displayHandle != "" && c.Status == "active" && pubKey != pubkeyHex && strings.EqualFold(c.DisplayHandle, displayHandle) {
			return MinerClaimRecord{}, ErrHandleTaken
		}
	}
	if activeCount >= MaxClaimsPerGitHubUser {
		return MinerClaimRecord{}, ErrClaimLimitExceeded
	}

	consumed := now.UTC()
	ch.ConsumedAt = &consumed
	s.challenges[chNonceHash] = ch

	claimedAt := consumed.Format(time.RFC3339)
	if prev, ok := s.claims[pubkeyHex]; ok && prev.ClaimedAt != "" {
		claimedAt = prev.ClaimedAt
	}
	rec := MinerClaimRecord{
		PubkeyHex:     pubkeyHex,
		SS58Address:   ss58Addr,
		SS58Short:     ss58.TruncateSS58(ss58Addr),
		AccountID:     accountID,
		GitHubUserID:  ghID,
		ClaimSigHex:   sigHex,
		NonceHash:     chNonceHash,
		DisplayHandle: displayHandle,
		XHandle:       xHandle,
		Status:        "active",
		ClaimedAt:     claimedAt,
		UpdatedAt:     consumed.Format(time.RFC3339),
	}
	s.claims[pubkeyHex] = rec
	return rec, nil
}

func (s *MemoryStore) OptOutMiner(_ context.Context, chNonceHash, pubkeyHex, ss58Addr, sigHex string, now time.Time) error {
	_, pub, err := ss58.DecodeSS58(ss58Addr)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidInput, err)
	}
	sigBytes, err := decodeSignatureHex(sigHex)
	if err != nil {
		return ErrInvalidSignature
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	ch, err := s.verifyChallengeLocked(chNonceHash, ActionOptOut, pubkeyHex, "", 0, sigBytes, pub, now)
	if err != nil {
		return err
	}
	consumed := now.UTC()
	ch.ConsumedAt = &consumed
	s.challenges[chNonceHash] = ch
	s.optOuts[pubkeyHex] = consumed

	if c, ok := s.claims[pubkeyHex]; ok {
		c.Status = StatusOptedOut
		c.UpdatedAt = consumed.Format(time.RFC3339)
		s.claims[pubkeyHex] = c
	}

	// Append-only zeroing of unclaimed balance.
	var unclaimedSum int64
	for _, entry := range s.ledger {
		if entry.PubkeyHex == pubkeyHex && entry.Status == StatusUnclaimed {
			unclaimedSum += entry.PointsMicro
		}
	}
	if unclaimedSum > 0 {
		idemp := fmt.Sprintf("opt_out:%s:%s", pubkeyHex, chNonceHash)
		if _, dup := s.idempSeen[idemp]; !dup {
			s.idempSeen[idemp] = struct{}{}
			s.ledger = append(s.ledger, LedgerEntry{
				PubkeyHex:      pubkeyHex,
				EpochDay:       consumed.Truncate(24 * time.Hour),
				Track:          TrackPassivePioneer,
				PointsMicro:    -unclaimedSum,
				IdempotencyKey: idemp,
				SourceRef:      "opt_out",
				Status:         StatusOptedOut,
				PolicyVersion:  DefaultPolicyVersion,
			})
		}
	}
	return nil
}

func (s *MemoryStore) ReenrollMiner(_ context.Context, chNonceHash, pubkeyHex, ss58Addr, sigHex string, now time.Time) error {
	_, pub, err := ss58.DecodeSS58(ss58Addr)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidInput, err)
	}
	sigBytes, err := decodeSignatureHex(sigHex)
	if err != nil {
		return ErrInvalidSignature
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	ch, err := s.verifyChallengeLocked(chNonceHash, ActionReenroll, pubkeyHex, "", 0, sigBytes, pub, now)
	if err != nil {
		return err
	}
	consumed := now.UTC()
	ch.ConsumedAt = &consumed
	s.challenges[chNonceHash] = ch
	delete(s.optOuts, pubkeyHex)
	if c, ok := s.claims[pubkeyHex]; ok && c.Status == StatusOptedOut {
		c.Status = "revoked"
		c.UpdatedAt = consumed.Format(time.RFC3339)
		s.claims[pubkeyHex] = c
	}
	return nil
}

func (s *MemoryStore) UpdateProfile(_ context.Context, pubkeyHex, accountID string, ghID int64, displayHandle, xHandle string, now time.Time) (MinerClaimRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	c, ok := s.claims[pubkeyHex]
	if !ok || c.Status != "active" {
		return MinerClaimRecord{}, ErrNotClaimed
	}
	if c.GitHubUserID != ghID || c.AccountID != accountID {
		return MinerClaimRecord{}, ErrForbidden
	}
	if displayHandle != "" {
		for pub, other := range s.claims {
			if pub != pubkeyHex && other.Status == "active" && strings.EqualFold(other.DisplayHandle, displayHandle) {
				return MinerClaimRecord{}, ErrHandleTaken
			}
		}
	}
	c.DisplayHandle = displayHandle
	c.XHandle = xHandle
	c.UpdatedAt = now.UTC().Format(time.RFC3339)
	s.claims[pubkeyHex] = c
	return c, nil
}

// DeleteAccountClaims implements Store.
func (s *MemoryStore) DeleteAccountClaims(_ context.Context, accountID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	maps.DeleteFunc(s.challenges, func(_ string, c ChallengeRecord) bool { return c.AccountID == accountID })
	maps.DeleteFunc(s.claims, func(_ string, c MinerClaimRecord) bool { return c.AccountID == accountID })
	return nil
}

func (s *MemoryStore) ListMyMiners(_ context.Context, accountID string, ghID int64) ([]MinerClaimRecord, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]MinerClaimRecord, 0)
	for _, c := range s.claims {
		if c.Status != "active" {
			continue
		}
		if (ghID > 0 && c.GitHubUserID == ghID) || (ghID == 0 && c.AccountID == accountID) {
			out = append(out, c)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].PubkeyHex < out[j].PubkeyHex
	})
	return out, nil
}

func (s *MemoryStore) LoadCampaignState(_ context.Context, day time.Time) (map[string]MinerClaimRecord, map[string]bool, map[string]DailySnapshotMetrics, map[string]int, SeasonTotals, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	claims := make(map[string]MinerClaimRecord, len(s.claims))
	for k, v := range s.claims {
		claims[k] = v
	}
	optOuts := make(map[string]bool, len(s.optOuts))
	for k := range s.optOuts {
		optOuts[k] = true
	}
	dayStr := day.UTC().Format("2006-01-02")
	daily := make(map[string]DailySnapshotMetrics)
	historyDays := make(map[string]int)
	for _, d := range s.daily {
		historyDays[d.PubkeyHex]++
		if d.EpochDay.UTC().Format("2006-01-02") == dayStr {
			daily[d.PubkeyHex] = d
		}
	}

	totals := SeasonTotals{
		PassiveByPubkey:      make(map[string]int64),
		PassiveTodayByPubkey: make(map[string]int64),
		ActiveBridgeByPub:    make(map[string]int64),
		ActiveNativeByPub:    make(map[string]int64),
		RoutedCountByPub:     make(map[string]int64),
		RoutedGNByPub:        make(map[string]float64),
		CommitSeqByPub:       make(map[string]uint64),
		DailyByPubkey:        make(map[string]map[string]int64),
		ClusterPassiveTotal:  make(map[string]int64),
	}
	for _, ex := range s.executions {
		if _, seen := totals.CommitSeqByPub[ex.PubkeyHex]; !seen {
			cnt, gn, seq := s.minerStatsLocked(ex.PubkeyHex, optOuts[ex.PubkeyHex])
			totals.CommitSeqByPub[ex.PubkeyHex] = seq
			if cnt > 0 {
				totals.RoutedCountByPub[ex.PubkeyHex], totals.RoutedGNByPub[ex.PubkeyHex] = cnt, gn
			}
		}
	}
	for _, e := range s.ledger {
		dKey := e.EpochDay.UTC().Format("2006-01-02")
		switch e.Track {
		case TrackPassivePioneer:
			totals.PassiveByPubkey[e.PubkeyHex] += e.PointsMicro
			if dKey == dayStr {
				totals.PassiveTodayByPubkey[e.PubkeyHex] += e.PointsMicro
			}
			if m, ok := s.miners[e.PubkeyHex]; ok && m.OrgClusterID != "" {
				totals.ClusterPassiveTotal[m.OrgClusterID] += e.PointsMicro
			}
		case TrackActiveMalibuRouted:
			totals.ActiveBridgeByPub[e.PubkeyHex] += e.PointsMicro
		case TrackActiveVerified022:
			totals.ActiveNativeByPub[e.PubkeyHex] += e.PointsMicro
		}
		perDay, ok := totals.DailyByPubkey[e.PubkeyHex]
		if !ok {
			perDay = make(map[string]int64)
			totals.DailyByPubkey[e.PubkeyHex] = perDay
		}
		perDay[dKey] += e.PointsMicro
	}
	return claims, optOuts, daily, historyDays, totals, nil
}

func (s *MemoryStore) PersistRefresh(_ context.Context, miners []MinerUpsert, daily []DailySnapshotMetrics, ledger []LedgerEntry, projection *LeaderboardPayload, _ time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, m := range miners {
		s.miners[m.PubkeyHex] = m
	}
	for _, d := range daily {
		key := d.PubkeyHex + "|" + d.EpochDay.UTC().Format("2006-01-02")
		s.daily[key] = d
	}
	for _, e := range ledger {
		if _, dup := s.idempSeen[e.IdempotencyKey]; dup {
			continue
		}
		s.idempSeen[e.IdempotencyKey] = struct{}{}
		s.ledger = append(s.ledger, e)
	}
	s.projection = projection
	return nil
}

func (s *MemoryStore) AppendAuditEvent(_ context.Context, _, _, _ string, _ any) error {
	return nil
}

func (s *MemoryStore) LookupMinerClusterContext(_ context.Context, pubkeyHex string) (MinerClusterContext, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	ctx := MinerClusterContext{
		ClusterPubs: []string{pubkeyHex},
	}
	if _, opted := s.optOuts[pubkeyHex]; opted {
		ctx.OptOut = true
	}
	if m, ok := s.miners[pubkeyHex]; ok {
		ctx.OrgClusterID = m.OrgClusterID
		if m.OptOut {
			ctx.OptOut = true
		}
		if m.WashStatus == WashFlagged || m.WashStatus == WashExcluded {
			ctx.WashFlagged = true
		}
	}
	clusterSet := map[string]struct{}{pubkeyHex: {}}
	if ctx.OrgClusterID != "" {
		for pub, m := range s.miners {
			if m.OrgClusterID == ctx.OrgClusterID {
				if _, seen := clusterSet[pub]; !seen {
					clusterSet[pub] = struct{}{}
					ctx.ClusterPubs = append(ctx.ClusterPubs, pub)
				}
			}
		}
	}
	if c, ok := s.claims[pubkeyHex]; ok && c.Status == "active" {
		cCopy := c
		ctx.MinerClaim = &cCopy
	}
	for pub := range clusterSet {
		if c, ok := s.claims[pub]; ok && c.Status == "active" {
			ctx.ClusterClaims = append(ctx.ClusterClaims, c)
		}
	}
	return ctx, nil
}

func isMinerIneligible(m MinerUpsert, hasMiner, optedOut bool) bool {
	return optedOut || (hasMiner && (m.OptOut || m.WashStatus == WashFlagged || m.WashStatus == WashExcluded))
}

func (s *MemoryStore) minerStatsLocked(pub string, optedOut bool) (cnt int64, gn float64, seq uint64) {
	m, hasM := s.miners[pub]
	inelig := isMinerIneligible(m, hasM, optedOut)
	var maxID, paid uint64
	for k, ex := range s.executions {
		if ex.PubkeyHex != pub {
			continue
		}
		if id := s.execRowID[k]; id > maxID {
			maxID = id
		}
		if ex.Funding != FundingBridgeTelemetry {
			paid++
		}
		if !inelig && ex.BridgeProofVerified {
			cnt++
			gn += ex.FlopGN
		}
	}
	seq = packMinerCommitSeq(maxID, paid)
	return cnt, gn, seq
}

func canUpgradeTelemetryTurn(existingFunding, newFunding, existingPub, newPub, existingCh, newCh, existingTx, newTx string) bool {
	return existingFunding == FundingBridgeTelemetry && newFunding != FundingBridgeTelemetry &&
		existingPub == newPub && newCh != "" && newTx != "" && existingCh == newCh && existingTx == newTx
}

func isPostUpgradeTelemetryRetry(existingFunding, newFunding, existingPub, newPub, existingCh, newCh, existingTx, newTx, newReqID string) bool {
	return newFunding == FundingBridgeTelemetry && existingFunding != FundingBridgeTelemetry &&
		existingPub == newPub && existingCh == newCh && existingTx == newTx &&
		newReqID == DeterministicBridgeTelemetryID(newCh, newTx)
}

func (s *MemoryStore) RecordRoutedExecution(_ context.Context, rec RoutedExecutionRecord, ledger *LedgerEntry, buyerConcentrationCapMicro int64, minDistinctBuyers int, _ time.Time) (RoutedExecutionCommitResult, error) {
	if rec.Funding == FundingBridgeTelemetry && ledger != nil {
		return RoutedExecutionCommitResult{}, fmt.Errorf("%w: bridge_telemetry must not award ledger points", ErrInvalidInput)
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	var upgradedReqID string
	if existing, dup := s.executions[rec.RequestID]; dup {
		if canUpgradeTelemetryTurn(existing.Funding, rec.Funding, existing.PubkeyHex, rec.PubkeyHex, existing.FlopChannelID, rec.FlopChannelID, existing.FlopSettleTx, rec.FlopSettleTx) {
			upgradedReqID = rec.RequestID
		} else {
			return RoutedExecutionCommitResult{Duplicate: true}, nil
		}
	}
	chKey := ""
	if rec.FlopChannelID != "" && rec.FlopSettleTx != "" {
		chKey = rec.FlopChannelID + "\x00" + rec.FlopSettleTx
		if existingReq, exists := s.execByChannel[chKey]; exists && existingReq != rec.RequestID {
			existing, ok := s.executions[existingReq]
			if ok && isPostUpgradeTelemetryRetry(existing.Funding, rec.Funding, existing.PubkeyHex, rec.PubkeyHex, existing.FlopChannelID, rec.FlopChannelID, existing.FlopSettleTx, rec.FlopSettleTx, rec.RequestID) {
				return RoutedExecutionCommitResult{Duplicate: true}, nil
			}
			if ok && upgradedReqID == "" && canUpgradeTelemetryTurn(existing.Funding, rec.Funding, existing.PubkeyHex, rec.PubkeyHex, existing.FlopChannelID, rec.FlopChannelID, existing.FlopSettleTx, rec.FlopSettleTx) {
				upgradedReqID = existingReq
			} else {
				return RoutedExecutionCommitResult{}, ErrProofReplayed
			}
		}
	}

	if rec.Funding == FundingBridgeTelemetry && upgradedReqID == "" {
		d0 := rec.ExecutedAt.UTC().Truncate(24 * time.Hour)
		var n int
		var gn float64
		for _, ex := range s.executions {
			if ex.PubkeyHex == rec.PubkeyHex && !ex.ExecutedAt.Before(d0) && ex.ExecutedAt.Before(d0.Add(24*time.Hour)) {
				n++
				gn += ex.FlopGN
			}
		}
		if n >= MaxDailyBridgeTelemetryPerMiner || gn+rec.FlopGN > MaxDailyBridgeTelemetryGNPerMiner {
			return RoutedExecutionCommitResult{DailyTelemetryCapped: true}, nil
		}
	}

	var awarded int64
	var capped bool
	if ledger != nil && ledger.PointsMicro > 0 {
		awarded = ledger.PointsMicro
		distinctBuyers := make(map[string]struct{})
		for reqID, ex := range s.executions {
			if ex.PubkeyHex == rec.PubkeyHex && ex.PaidUSDCCredits > 0 && s.execLedgerAward[reqID] > 0 && ex.BuyerAccountIDHash != "" {
				distinctBuyers[ex.BuyerAccountIDHash] = struct{}{}
			}
		}
		if rec.PaidUSDCCredits > 0 && rec.BuyerAccountIDHash != "" {
			distinctBuyers[rec.BuyerAccountIDHash] = struct{}{}
		}
		if len(distinctBuyers) < minDistinctBuyers && buyerConcentrationCapMicro > 0 {
			targetDay := ledger.EpochDay.UTC().Format("2006-01-02")
			var buyerToday int64
			for _, e := range s.ledger {
				if e.PubkeyHex != rec.PubkeyHex || e.EpochDay.UTC().Format("2006-01-02") != targetDay {
					continue
				}
				if e.Track != TrackActiveMalibuRouted && e.Track != TrackActiveVerified022 {
					continue
				}
				reqID := strings.TrimPrefix(e.SourceRef, "routed:")
				if ex, ok := s.executions[reqID]; ok && ex.BuyerAccountIDHash == rec.BuyerAccountIDHash {
					buyerToday += e.PointsMicro
				}
			}
			rem := buyerConcentrationCapMicro - buyerToday
			if rem <= 0 {
				awarded = 0
				capped = true
			} else if awarded > rem {
				awarded = rem
				capped = true
			}
		}
	}

	mCur, hasM := s.miners[rec.PubkeyHex]
	_, isOpted := s.optOuts[rec.PubkeyHex]
	ineligible := isMinerIneligible(mCur, hasM, isOpted)
	var rowID uint64
	if upgradedReqID != "" {
		if s.execLedgerAward[upgradedReqID] > 0 {
			return RoutedExecutionCommitResult{}, ErrProofReplayed
		}
		rowID = s.execRowID[upgradedReqID]
		if p, ok := s.executions[upgradedReqID]; ok {
			if !p.ExecutedAt.IsZero() {
				rec.ExecutedAt = p.ExecutedAt
			}
			if p.FlopGN > 0 {
				rec.FlopGN = p.FlopGN
			}
			rec.BridgeProofVerified = !ineligible && p.BridgeProofVerified && rec.BridgeProofVerified
			if p.FlopChannelID != "" && p.FlopSettleTx != "" {
				delete(s.execByChannel, p.FlopChannelID+"\x00"+p.FlopSettleTx)
			}
		}
		if upgradedReqID != rec.RequestID {
			delete(s.executions, upgradedReqID)
			delete(s.execLedgerAward, upgradedReqID)
			delete(s.execRowID, upgradedReqID)
		}
	} else if ineligible {
		rec.BridgeProofVerified = false
	}
	if rowID == 0 {
		s.nextExecID++
		rowID = s.nextExecID
	}
	s.executions[rec.RequestID] = rec
	s.execRowID[rec.RequestID] = rowID
	if chKey != "" {
		s.execByChannel[chKey] = rec.RequestID
	}
	if ledger != nil && awarded > 0 {
		entry := *ledger
		entry.PointsMicro = awarded
		if _, dup := s.idempSeen[entry.IdempotencyKey]; !dup {
			s.idempSeen[entry.IdempotencyKey] = struct{}{}
			s.ledger = append(s.ledger, entry)
			s.execLedgerAward[rec.RequestID] = awarded
		}
	}
	minerCount, minerGN, minerSeq := s.minerStatsLocked(rec.PubkeyHex, isOpted)
	return RoutedExecutionCommitResult{
		UpgradedFromTelemetry: upgradedReqID != "",
		AwardedPointsMicro:    awarded,
		CappedByBuyerLimit:    capped,
		MinerRoutedCount:      minerCount,
		MinerRoutedGN:         minerGN,
		MinerCommitSeq:        minerSeq,
	}, nil
}

func (s *MemoryStore) UpdateLeaderboardProjection(_ context.Context, projection *LeaderboardPayload, _ time.Time) error {
	if projection == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.projection = projection
	return nil
}

// AppendLedgerEntryForTest inserts a ledger row into MemoryStore for unit testing
// active tiers and season caps.
func (s *MemoryStore) AppendLedgerEntryForTest(e LedgerEntry) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, dup := s.idempSeen[e.IdempotencyKey]; dup {
		return
	}
	s.idempSeen[e.IdempotencyKey] = struct{}{}
	s.ledger = append(s.ledger, e)
}

// PGStore persists FLOP campaign state in Postgres under the isolated
// `flop_campaign_writer` role (migration 036).
type PGStore struct {
	db *sql.DB
}

// NewPGStore wraps a Postgres *sql.DB pool (authenticated as flop_campaign_writer).
func NewPGStore(db *sql.DB) *PGStore {
	return &PGStore{db: db}
}

func (s *PGStore) SaveChallenge(ctx context.Context, ch ChallengeRecord) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO flop_claim_challenges (
			nonce_hash, action, pubkey_hex, ss58_address, account_id, github_user_id, message, expires_at
		) VALUES ($1, $2, $3, $4, $5, NULLIF($6, 0), $7, $8)`,
		ch.NonceHash, ch.Action, ch.PubkeyHex, ch.SS58Address, ch.AccountID, ch.GitHubUserID, ch.Message, ch.ExpiresAt.UTC(),
	)
	return err
}

func (s *PGStore) verifyAndConsumeChallengeTx(ctx context.Context, tx *sql.Tx, chNonceHash, expectedAction, pubkeyHex, accountID string, ghID int64, sigBytes []byte, pub [32]byte, now time.Time) (ChallengeRecord, error) {
	var ch ChallengeRecord
	var acct string
	var ghNull sql.NullInt64
	var consumedNull sql.NullTime
	err := tx.QueryRowContext(ctx, `
		SELECT nonce_hash, action, pubkey_hex, ss58_address, account_id, github_user_id, message, expires_at, consumed_at
		FROM flop_claim_challenges
		WHERE nonce_hash = $1
		FOR UPDATE`, chNonceHash,
	).Scan(&ch.NonceHash, &ch.Action, &ch.PubkeyHex, &ch.SS58Address, &acct, &ghNull, &ch.Message, &ch.ExpiresAt, &consumedNull)
	if errors.Is(err, sql.ErrNoRows) {
		return ChallengeRecord{}, ErrChallengeNotFound
	}
	if err != nil {
		return ChallengeRecord{}, err
	}
	ch.AccountID = acct
	if ghNull.Valid {
		ch.GitHubUserID = ghNull.Int64
	}
	if consumedNull.Valid {
		return ChallengeRecord{}, ErrChallengeConsumed
	}
	if !now.Before(ch.ExpiresAt) {
		return ChallengeRecord{}, ErrChallengeExpired
	}
	if ch.Action != expectedAction || ch.PubkeyHex != pubkeyHex {
		return ChallengeRecord{}, ErrChallengeNotFound
	}
	if expectedAction == ActionClaim && (ch.AccountID != accountID || ch.GitHubUserID != ghID) {
		return ChallengeRecord{}, ErrForbidden
	}
	if err := ss58.VerifySR25519(pub, []byte(ch.Message), sigBytes); err != nil {
		return ChallengeRecord{}, ErrInvalidSignature
	}
	if _, err := tx.ExecContext(ctx, `UPDATE flop_claim_challenges SET consumed_at = $1 WHERE nonce_hash = $2`, now.UTC(), chNonceHash); err != nil {
		return ChallengeRecord{}, err
	}
	return ch, nil
}

func (s *PGStore) ClaimMiner(ctx context.Context, chNonceHash, pubkeyHex, ss58Addr, accountID string, ghID int64, sigHex, displayHandle, xHandle string, now time.Time) (MinerClaimRecord, error) {
	_, pub, err := ss58.DecodeSS58(ss58Addr)
	if err != nil {
		return MinerClaimRecord{}, fmt.Errorf("%w: %v", ErrInvalidInput, err)
	}
	sigBytes, err := decodeSignatureHex(sigHex)
	if err != nil {
		return MinerClaimRecord{}, ErrInvalidSignature
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return MinerClaimRecord{}, err
	}
	defer func() { _ = tx.Rollback() }()

	var opted int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM flop_miner_opt_outs WHERE pubkey_hex = $1`, pubkeyHex).Scan(&opted); err != nil {
		return MinerClaimRecord{}, err
	}
	if opted > 0 {
		return MinerClaimRecord{}, ErrOptedOut
	}

	if _, err := s.verifyAndConsumeChallengeTx(ctx, tx, chNonceHash, ActionClaim, pubkeyHex, accountID, ghID, sigBytes, pub, now); err != nil {
		return MinerClaimRecord{}, err
	}

	var existingGH int64
	var existingAcct, existingStatus string
	err = tx.QueryRowContext(ctx, `SELECT account_id, github_user_id, status FROM flop_miner_claims WHERE pubkey_hex = $1 FOR UPDATE`, pubkeyHex).Scan(&existingAcct, &existingGH, &existingStatus)
	if err == nil && existingStatus == "active" && (existingGH != ghID || existingAcct != accountID) {
		return MinerClaimRecord{}, ErrAlreadyClaimed
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return MinerClaimRecord{}, err
	}

	var activeCount int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM flop_miner_claims WHERE github_user_id = $1 AND status = 'active' AND pubkey_hex != $2`, ghID, pubkeyHex).Scan(&activeCount); err != nil {
		return MinerClaimRecord{}, err
	}
	if activeCount >= MaxClaimsPerGitHubUser {
		return MinerClaimRecord{}, ErrClaimLimitExceeded
	}

	if displayHandle != "" {
		var taken int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM flop_miner_claims WHERE LOWER(display_handle) = LOWER($1) AND pubkey_hex != $2`, displayHandle, pubkeyHex).Scan(&taken); err != nil {
			return MinerClaimRecord{}, err
		}
		if taken > 0 {
			return MinerClaimRecord{}, ErrHandleTaken
		}
	}

	nowUTC := now.UTC()
	var claimedAt, updatedAt time.Time
	err = tx.QueryRowContext(ctx, `
		INSERT INTO flop_miner_claims (
			pubkey_hex, ss58_address, account_id, github_user_id, claim_sig_hex,
			challenge_nonce_hash, display_handle, x_handle, status, claimed_at, updated_at
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, 'active', $9, $9)
		ON CONFLICT (pubkey_hex) DO UPDATE SET
			ss58_address = EXCLUDED.ss58_address,
			account_id = EXCLUDED.account_id,
			github_user_id = EXCLUDED.github_user_id,
			claim_sig_hex = EXCLUDED.claim_sig_hex,
			challenge_nonce_hash = EXCLUDED.challenge_nonce_hash,
			display_handle = EXCLUDED.display_handle,
			x_handle = EXCLUDED.x_handle,
			status = 'active',
			updated_at = EXCLUDED.updated_at
		RETURNING claimed_at, updated_at`,
		pubkeyHex, ss58Addr, accountID, ghID, sigHex, chNonceHash, displayHandle, xHandle, nowUTC,
	).Scan(&claimedAt, &updatedAt)
	if err != nil {
		return MinerClaimRecord{}, err
	}

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO flop_campaign_audit_events (event_type, pubkey_hex, actor, detail_json)
		VALUES ('miner_claimed', $1, $2, '{}'::jsonb)`,
		pubkeyHex, accountID,
	); err != nil {
		return MinerClaimRecord{}, err
	}

	if err := tx.Commit(); err != nil {
		return MinerClaimRecord{}, err
	}

	return MinerClaimRecord{
		PubkeyHex:     pubkeyHex,
		SS58Address:   ss58Addr,
		SS58Short:     ss58.TruncateSS58(ss58Addr),
		AccountID:     accountID,
		GitHubUserID:  ghID,
		DisplayHandle: displayHandle,
		XHandle:       xHandle,
		Status:        "active",
		ClaimedAt:     claimedAt.UTC().Format(time.RFC3339),
		UpdatedAt:     updatedAt.UTC().Format(time.RFC3339),
	}, nil
}

func (s *PGStore) OptOutMiner(ctx context.Context, chNonceHash, pubkeyHex, ss58Addr, sigHex string, now time.Time) error {
	_, pub, err := ss58.DecodeSS58(ss58Addr)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidInput, err)
	}
	sigBytes, err := decodeSignatureHex(sigHex)
	if err != nil {
		return ErrInvalidSignature
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := s.verifyAndConsumeChallengeTx(ctx, tx, chNonceHash, ActionOptOut, pubkeyHex, "", 0, sigBytes, pub, now); err != nil {
		return err
	}
	nowUTC := now.UTC()
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO flop_miner_opt_outs (pubkey_hex, ss58_address, sig_hex, challenge_nonce_hash, opted_out_at)
		VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT (pubkey_hex) DO UPDATE SET
			sig_hex = EXCLUDED.sig_hex,
			challenge_nonce_hash = EXCLUDED.challenge_nonce_hash,
			opted_out_at = EXCLUDED.opted_out_at`,
		pubkeyHex, ss58Addr, sigHex, chNonceHash, nowUTC,
	); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE flop_miner_claims SET status = 'opted_out', updated_at = $1 WHERE pubkey_hex = $2`, nowUTC, pubkeyHex); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE flop_miners_current SET opt_out = TRUE, updated_at = $1 WHERE pubkey_hex = $2`, nowUTC, pubkeyHex); err != nil {
		return err
	}

	// Append-only reversal row zeroing unclaimed points for this pubkey.
	var unclaimedSum sql.NullInt64
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(SUM(points_micro), 0) FROM flop_points_ledger WHERE pubkey_hex = $1 AND status = 'unclaimed'`, pubkeyHex).Scan(&unclaimedSum); err != nil {
		return err
	}
	if unclaimedSum.Int64 > 0 {
		idemp := fmt.Sprintf("opt_out:%s:%s", pubkeyHex, chNonceHash)
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO flop_points_ledger (
				pubkey_hex, epoch_day, track, points_micro, idempotency_key, source_ref, status, policy_version
			) VALUES ($1, $2::date, 'passive_pioneer', $3, $4, 'opt_out', 'opted_out', $5)
			ON CONFLICT (idempotency_key) DO NOTHING`,
			pubkeyHex, nowUTC.Format("2006-01-02"), -unclaimedSum.Int64, idemp, DefaultPolicyVersion,
		); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO flop_campaign_audit_events (event_type, pubkey_hex, actor, detail_json)
		VALUES ('miner_opted_out', $1, $2, '{}'::jsonb)`, pubkeyHex, ss58Addr,
	); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *PGStore) ReenrollMiner(ctx context.Context, chNonceHash, pubkeyHex, ss58Addr, sigHex string, now time.Time) error {
	_, pub, err := ss58.DecodeSS58(ss58Addr)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidInput, err)
	}
	sigBytes, err := decodeSignatureHex(sigHex)
	if err != nil {
		return ErrInvalidSignature
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := s.verifyAndConsumeChallengeTx(ctx, tx, chNonceHash, ActionReenroll, pubkeyHex, "", 0, sigBytes, pub, now); err != nil {
		return err
	}
	nowUTC := now.UTC()
	if _, err := tx.ExecContext(ctx, `DELETE FROM flop_miner_opt_outs WHERE pubkey_hex = $1`, pubkeyHex); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE flop_miners_current SET opt_out = FALSE, updated_at = $1 WHERE pubkey_hex = $2`, nowUTC, pubkeyHex); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE flop_miner_claims SET status = 'revoked', updated_at = $1 WHERE pubkey_hex = $2 AND status = 'opted_out'`, nowUTC, pubkeyHex); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO flop_campaign_audit_events (event_type, pubkey_hex, actor, detail_json)
		VALUES ('miner_reenrolled', $1, $2, '{}'::jsonb)`, pubkeyHex, ss58Addr,
	); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *PGStore) UpdateProfile(ctx context.Context, pubkeyHex, accountID string, ghID int64, displayHandle, xHandle string, now time.Time) (MinerClaimRecord, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return MinerClaimRecord{}, err
	}
	defer func() { _ = tx.Rollback() }()

	var ss58Addr, acct, status string
	var ownerGH int64
	var claimedAt time.Time
	err = tx.QueryRowContext(ctx, `
		SELECT ss58_address, account_id, github_user_id, status, claimed_at
		FROM flop_miner_claims
		WHERE pubkey_hex = $1
		FOR UPDATE`, pubkeyHex,
	).Scan(&ss58Addr, &acct, &ownerGH, &status, &claimedAt)
	if errors.Is(err, sql.ErrNoRows) || status != "active" {
		return MinerClaimRecord{}, ErrNotClaimed
	}
	if err != nil {
		return MinerClaimRecord{}, err
	}
	if ownerGH != ghID || acct != accountID {
		return MinerClaimRecord{}, ErrForbidden
	}
	if displayHandle != "" {
		var taken int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM flop_miner_claims WHERE LOWER(display_handle) = LOWER($1) AND pubkey_hex != $2`, displayHandle, pubkeyHex).Scan(&taken); err != nil {
			return MinerClaimRecord{}, err
		}
		if taken > 0 {
			return MinerClaimRecord{}, ErrHandleTaken
		}
	}
	nowUTC := now.UTC()
	if _, err := tx.ExecContext(ctx, `
		UPDATE flop_miner_claims SET display_handle = $1, x_handle = $2, updated_at = $3
		WHERE pubkey_hex = $4`, displayHandle, xHandle, nowUTC, pubkeyHex,
	); err != nil {
		return MinerClaimRecord{}, err
	}
	if err := tx.Commit(); err != nil {
		return MinerClaimRecord{}, err
	}
	return MinerClaimRecord{
		PubkeyHex:     pubkeyHex,
		SS58Address:   ss58Addr,
		SS58Short:     ss58.TruncateSS58(ss58Addr),
		AccountID:     acct,
		GitHubUserID:  ownerGH,
		DisplayHandle: displayHandle,
		XHandle:       xHandle,
		Status:        "active",
		ClaimedAt:     claimedAt.UTC().Format(time.RFC3339),
		UpdatedAt:     nowUTC.Format(time.RFC3339),
	}, nil
}

// DeleteAccountClaims removes the account's challenges, then its claims with
// their handles. A claim in flight needs its challenge row, so it either
// commits before the second statement reads or finds no challenge.
func (s *PGStore) DeleteAccountClaims(ctx context.Context, accountID string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for _, q := range []string{
		`DELETE FROM flop_claim_challenges WHERE account_id = $1`,
		`DELETE FROM flop_miner_claims WHERE account_id = $1`,
	} {
		if _, err := tx.ExecContext(ctx, q, accountID); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *PGStore) ListMyMiners(ctx context.Context, accountID string, ghID int64) ([]MinerClaimRecord, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT pubkey_hex, ss58_address, account_id, github_user_id, display_handle, x_handle, status, claimed_at, updated_at
		FROM flop_miner_claims
		WHERE status = 'active' AND ((github_user_id = $1 AND $1 > 0) OR (account_id = $2 AND $1 <= 0))
		ORDER BY pubkey_hex ASC`, ghID, accountID,
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	out := make([]MinerClaimRecord, 0)
	for rows.Next() {
		var rec MinerClaimRecord
		var claimedAt, updatedAt time.Time
		if err := rows.Scan(&rec.PubkeyHex, &rec.SS58Address, &rec.AccountID, &rec.GitHubUserID, &rec.DisplayHandle, &rec.XHandle, &rec.Status, &claimedAt, &updatedAt); err != nil {
			return nil, err
		}
		rec.SS58Short = ss58.TruncateSS58(rec.SS58Address)
		rec.ClaimedAt = claimedAt.UTC().Format(time.RFC3339)
		rec.UpdatedAt = updatedAt.UTC().Format(time.RFC3339)
		out = append(out, rec)
	}
	return out, rows.Err()
}

func (s *PGStore) LoadCampaignState(ctx context.Context, day time.Time) (map[string]MinerClaimRecord, map[string]bool, map[string]DailySnapshotMetrics, map[string]int, SeasonTotals, error) {
	claims := make(map[string]MinerClaimRecord)
	cRows, err := s.db.QueryContext(ctx, `
		SELECT pubkey_hex, ss58_address, account_id, github_user_id, display_handle, x_handle, status, claimed_at, updated_at
		FROM flop_miner_claims WHERE status = 'active'`)
	if err != nil {
		return nil, nil, nil, nil, SeasonTotals{}, err
	}
	defer func() { _ = cRows.Close() }()
	for cRows.Next() {
		var rec MinerClaimRecord
		var claimedAt, updatedAt time.Time
		if err := cRows.Scan(&rec.PubkeyHex, &rec.SS58Address, &rec.AccountID, &rec.GitHubUserID, &rec.DisplayHandle, &rec.XHandle, &rec.Status, &claimedAt, &updatedAt); err != nil {
			return nil, nil, nil, nil, SeasonTotals{}, err
		}
		rec.SS58Short = ss58.TruncateSS58(rec.SS58Address)
		rec.ClaimedAt = claimedAt.UTC().Format(time.RFC3339)
		rec.UpdatedAt = updatedAt.UTC().Format(time.RFC3339)
		claims[rec.PubkeyHex] = rec
	}
	if err := cRows.Err(); err != nil {
		return nil, nil, nil, nil, SeasonTotals{}, err
	}

	optOuts := make(map[string]bool)
	oRows, err := s.db.QueryContext(ctx, `SELECT pubkey_hex FROM flop_miner_opt_outs`)
	if err != nil {
		return nil, nil, nil, nil, SeasonTotals{}, err
	}
	defer func() { _ = oRows.Close() }()
	for oRows.Next() {
		var pub string
		if err := oRows.Scan(&pub); err != nil {
			return nil, nil, nil, nil, SeasonTotals{}, err
		}
		optOuts[pub] = true
	}
	if err := oRows.Err(); err != nil {
		return nil, nil, nil, nil, SeasonTotals{}, err
	}

	daily := make(map[string]DailySnapshotMetrics)
	dRows, err := s.db.QueryContext(ctx, `
		SELECT pubkey_hex, epoch_day, poll_count, ready_poll_count, canary_passed_count,
		       settled_delta, timeouts_delta, gn_delta, paid_planck_delta, anomaly_flags
		FROM flop_miner_daily_snapshots WHERE epoch_day = $1::date`, day.UTC().Format("2006-01-02"))
	if err != nil {
		return nil, nil, nil, nil, SeasonTotals{}, err
	}
	defer func() { _ = dRows.Close() }()
	for dRows.Next() {
		var m DailySnapshotMetrics
		var flagsRaw []byte
		if err := dRows.Scan(&m.PubkeyHex, &m.EpochDay, &m.PollCount, &m.ReadyPollCount, &m.CanaryPassedCount,
			&m.SettledDelta, &m.TimeoutsDelta, &m.GNDelta, &m.PaidPlanckDelta, &flagsRaw); err != nil {
			return nil, nil, nil, nil, SeasonTotals{}, err
		}
		_ = json.Unmarshal(flagsRaw, &m.AnomalyFlags)
		daily[m.PubkeyHex] = m
	}
	if err := dRows.Err(); err != nil {
		return nil, nil, nil, nil, SeasonTotals{}, err
	}

	historyDays := make(map[string]int)
	hRows, err := s.db.QueryContext(ctx, `SELECT pubkey_hex, COUNT(*) FROM flop_miner_daily_snapshots GROUP BY pubkey_hex`)
	if err != nil {
		return nil, nil, nil, nil, SeasonTotals{}, err
	}
	defer func() { _ = hRows.Close() }()
	for hRows.Next() {
		var pub string
		var cnt int
		if err := hRows.Scan(&pub, &cnt); err != nil {
			return nil, nil, nil, nil, SeasonTotals{}, err
		}
		historyDays[pub] = cnt
	}
	if err := hRows.Err(); err != nil {
		return nil, nil, nil, nil, SeasonTotals{}, err
	}

	dayStr := day.UTC().Format("2006-01-02")
	totals := SeasonTotals{
		PassiveByPubkey:      make(map[string]int64),
		PassiveTodayByPubkey: make(map[string]int64),
		ActiveBridgeByPub:    make(map[string]int64),
		ActiveNativeByPub:    make(map[string]int64),
		RoutedCountByPub:     make(map[string]int64),
		RoutedGNByPub:        make(map[string]float64),
		CommitSeqByPub:       make(map[string]uint64),
		DailyByPubkey:        make(map[string]map[string]int64),
		ClusterPassiveTotal:  make(map[string]int64),
	}
	lRows, err := s.db.QueryContext(ctx, `
		SELECT l.pubkey_hex, l.epoch_day, l.track, SUM(l.points_micro), COALESCE(m.org_cluster_id, '')
		FROM flop_points_ledger l
		LEFT JOIN flop_miners_current m ON m.pubkey_hex = l.pubkey_hex
		GROUP BY l.pubkey_hex, l.epoch_day, l.track, m.org_cluster_id`)
	if err != nil {
		return nil, nil, nil, nil, SeasonTotals{}, err
	}
	defer func() { _ = lRows.Close() }()
	for lRows.Next() {
		var pub, track, cid string
		var eDay time.Time
		var pts int64
		if err := lRows.Scan(&pub, &eDay, &track, &pts, &cid); err != nil {
			return nil, nil, nil, nil, SeasonTotals{}, err
		}
		dKey := eDay.UTC().Format("2006-01-02")
		switch track {
		case TrackPassivePioneer:
			totals.PassiveByPubkey[pub] += pts
			if dKey == dayStr {
				totals.PassiveTodayByPubkey[pub] += pts
			}
			if cid != "" {
				totals.ClusterPassiveTotal[cid] += pts
			}
		case TrackActiveMalibuRouted:
			totals.ActiveBridgeByPub[pub] += pts
		case TrackActiveVerified022:
			totals.ActiveNativeByPub[pub] += pts
		}
		perDay, ok := totals.DailyByPubkey[pub]
		if !ok {
			perDay = make(map[string]int64)
			totals.DailyByPubkey[pub] = perDay
		}
		perDay[dKey] += pts
	}
	if err := lRows.Err(); err != nil {
		return nil, nil, nil, nil, SeasonTotals{}, err
	}

	eRows, err := s.db.QueryContext(ctx, `SELECT e.pubkey_hex,COALESCE(MAX(e.id),0),COUNT(*) FILTER (WHERE e.funding!='bridge_telemetry'),COUNT(*) FILTER (WHERE e.bridge_proof_verified),COALESCE(SUM(e.flop_gn) FILTER (WHERE e.bridge_proof_verified),0) FROM flop_routed_executions e LEFT JOIN flop_miners_current m ON m.pubkey_hex=e.pubkey_hex WHERE COALESCE(m.opt_out,FALSE)=FALSE AND COALESCE(m.wash_status,'') NOT IN ('flagged','excluded') GROUP BY e.pubkey_hex`)
	if err != nil {
		return nil, nil, nil, nil, SeasonTotals{}, err
	}
	defer func() { _ = eRows.Close() }()
	for eRows.Next() {
		var pub string
		var maxID, paid, cnt int64
		var gn float64
		if err := eRows.Scan(&pub, &maxID, &paid, &cnt, &gn); err != nil {
			return nil, nil, nil, nil, SeasonTotals{}, err
		}
		if seq := packMinerCommitSeq(uint64(max(0, maxID)), uint64(max(0, paid))); seq > 0 {
			totals.CommitSeqByPub[pub] = seq
		}
		if !optOuts[pub] && cnt > 0 {
			totals.RoutedCountByPub[pub], totals.RoutedGNByPub[pub] = cnt, gn
		}
	}
	return claims, optOuts, daily, historyDays, totals, eRows.Err()
}

func (s *PGStore) PersistRefresh(ctx context.Context, miners []MinerUpsert, daily []DailySnapshotMetrics, ledger []LedgerEntry, projection *LeaderboardPayload, now time.Time) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	nowUTC := now.UTC()

	// Rows are written as chunked multi-row upserts (one round trip per
	// persistBatchSize rows) instead of one statement per row, so a refresh with
	// thousands of miners fits inside the refresh timeout. Keys are deduplicated first
	// so ON CONFLICT DO UPDATE never touches a row twice in one statement; the
	// surviving values match the old row-by-row loop (last write wins for
	// upserts, first write wins for DO NOTHING).
	miners = dedupeKeepLast(miners, func(m MinerUpsert) string { return m.PubkeyHex })
	if err := execBatchedInsert(ctx, tx, `
			INSERT INTO flop_miners_current (
				pubkey_hex, ss58_address, handle, model, ip_group_id, org_cluster_id,
				behind_cdn, opt_out, wash_status, ready_24h, live_7d, settled_count,
				timeouts_count, gn_total, paid_flop, cap_gflops_per_sec, total_stake_flop,
				canary_status, snapshot_json, updated_at
			) VALUES `, minerInsertCasts, `
			ON CONFLICT (pubkey_hex) DO UPDATE SET
				ss58_address = EXCLUDED.ss58_address,
				handle = EXCLUDED.handle,
				model = EXCLUDED.model,
				ip_group_id = EXCLUDED.ip_group_id,
				org_cluster_id = EXCLUDED.org_cluster_id,
				behind_cdn = EXCLUDED.behind_cdn,
				opt_out = EXCLUDED.opt_out,
				wash_status = EXCLUDED.wash_status,
				ready_24h = EXCLUDED.ready_24h,
				live_7d = EXCLUDED.live_7d,
				settled_count = EXCLUDED.settled_count,
				timeouts_count = EXCLUDED.timeouts_count,
				gn_total = EXCLUDED.gn_total,
				paid_flop = EXCLUDED.paid_flop,
				cap_gflops_per_sec = EXCLUDED.cap_gflops_per_sec,
				total_stake_flop = EXCLUDED.total_stake_flop,
				canary_status = EXCLUDED.canary_status,
				snapshot_json = EXCLUDED.snapshot_json,
				updated_at = EXCLUDED.updated_at`, len(miners), func(i int) []any {
		m := miners[i]
		snapshot := m.SnapshotJSON
		if len(snapshot) == 0 {
			snapshot = []byte("{}")
		}
		return []any{
			m.PubkeyHex, m.SS58Address, m.Handle, m.Model, m.IPGroupID, m.OrgClusterID,
			m.BehindCDN, m.OptOut, m.WashStatus, m.Ready24h, m.Live7d, m.SettledCount,
			m.TimeoutsCount, m.GNTotal, m.PaidFLOP, m.CapGflopsPerSec, m.TotalStakeFLOP,
			m.CanaryStatus, string(snapshot), nowUTC,
		}
	}); err != nil {
		return err
	}

	daily = dedupeKeepLast(daily, func(d DailySnapshotMetrics) string {
		return d.PubkeyHex + "\x00" + d.EpochDay.UTC().Format("2006-01-02")
	})
	if err := execBatchedInsert(ctx, tx, `
			INSERT INTO flop_miner_daily_snapshots (
				pubkey_hex, epoch_day, poll_count, ready_poll_count, canary_passed_count,
				settled_delta, timeouts_delta, gn_delta, paid_planck_delta, anomaly_flags, updated_at
			) VALUES `, dailyInsertCasts, `
			ON CONFLICT (pubkey_hex, epoch_day) DO UPDATE SET
				poll_count = EXCLUDED.poll_count,
				ready_poll_count = EXCLUDED.ready_poll_count,
				canary_passed_count = EXCLUDED.canary_passed_count,
				settled_delta = EXCLUDED.settled_delta,
				timeouts_delta = EXCLUDED.timeouts_delta,
				gn_delta = EXCLUDED.gn_delta,
				paid_planck_delta = EXCLUDED.paid_planck_delta,
				anomaly_flags = EXCLUDED.anomaly_flags,
				updated_at = EXCLUDED.updated_at`, len(daily), func(i int) []any {
		d := daily[i]
		flagsJSON, _ := json.Marshal(d.AnomalyFlags)
		if len(d.AnomalyFlags) == 0 {
			flagsJSON = []byte("[]")
		}
		return []any{
			d.PubkeyHex, d.EpochDay.UTC().Format("2006-01-02"), d.PollCount, d.ReadyPollCount, d.CanaryPassedCount,
			d.SettledDelta, d.TimeoutsDelta, d.GNDelta, d.PaidPlanckDelta, string(flagsJSON), nowUTC,
		}
	}); err != nil {
		return err
	}

	ledger = dedupeKeepFirst(ledger, func(e LedgerEntry) string { return e.IdempotencyKey })
	if err := execBatchedInsert(ctx, tx, `
			INSERT INTO flop_points_ledger (
				pubkey_hex, epoch_day, track, points_micro, idempotency_key, source_ref, status, policy_version
			) VALUES `, ledgerInsertCasts, `
			ON CONFLICT (idempotency_key) DO NOTHING`, len(ledger), func(i int) []any {
		e := ledger[i]
		return []any{
			e.PubkeyHex, e.EpochDay.UTC().Format("2006-01-02"), e.Track, e.PointsMicro,
			e.IdempotencyKey, e.SourceRef, e.Status, e.PolicyVersion,
		}
	}); err != nil {
		return err
	}

	if projection != nil {
		payloadJSON, err := json.Marshal(projection)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO flop_leaderboard_current (id, generated_at, payload)
			VALUES (1, $1, $2::jsonb)
			ON CONFLICT (id) DO UPDATE SET
				generated_at = EXCLUDED.generated_at,
				payload = EXCLUDED.payload`,
			nowUTC, string(payloadJSON),
		); err != nil {
			return err
		}
	}

	return tx.Commit()
}

func (s *PGStore) AppendAuditEvent(ctx context.Context, eventType, pubkeyHex, actor string, detail any) error {
	raw, err := json.Marshal(detail)
	if err != nil {
		raw = []byte("{}")
	}
	_, err = s.db.ExecContext(ctx, `
		INSERT INTO flop_campaign_audit_events (event_type, pubkey_hex, actor, detail_json)
		VALUES ($1, $2, $3, $4::jsonb)`,
		eventType, pubkeyHex, actor, string(raw),
	)
	return err
}

func (s *PGStore) LookupMinerClusterContext(ctx context.Context, pubkeyHex string) (MinerClusterContext, error) {
	out := MinerClusterContext{
		ClusterPubs: []string{pubkeyHex},
	}

	var orgClusterID, washStatus string
	var minerOptOut bool
	err := s.db.QueryRowContext(ctx, `
		SELECT org_cluster_id, opt_out, wash_status
		  FROM flop_miners_current
		 WHERE pubkey_hex = $1`, pubkeyHex,
	).Scan(&orgClusterID, &minerOptOut, &washStatus)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return MinerClusterContext{}, err
	}
	if err == nil {
		out.OrgClusterID = orgClusterID
		out.OptOut = minerOptOut
		if washStatus == WashFlagged || washStatus == WashExcluded {
			out.WashFlagged = true
		}
	}

	var optCount int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM flop_miner_opt_outs WHERE pubkey_hex = $1`, pubkeyHex).Scan(&optCount); err != nil {
		return MinerClusterContext{}, err
	}
	if optCount > 0 {
		out.OptOut = true
	}

	clusterSet := map[string]struct{}{pubkeyHex: {}}
	if out.OrgClusterID != "" {
		rows, err := s.db.QueryContext(ctx, `SELECT pubkey_hex FROM flop_miners_current WHERE org_cluster_id = $1`, out.OrgClusterID)
		if err != nil {
			return MinerClusterContext{}, err
		}
		for rows.Next() {
			var pub string
			if err := rows.Scan(&pub); err != nil {
				_ = rows.Close()
				return MinerClusterContext{}, err
			}
			if _, seen := clusterSet[pub]; !seen {
				clusterSet[pub] = struct{}{}
				out.ClusterPubs = append(out.ClusterPubs, pub)
			}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return MinerClusterContext{}, err
		}
		_ = rows.Close()
	}

	cRows, err := s.db.QueryContext(ctx, `
		SELECT pubkey_hex, ss58_address, account_id, github_user_id, display_handle, x_handle, status, claimed_at, updated_at
		  FROM flop_miner_claims
		 WHERE status = 'active'`)
	if err != nil {
		return MinerClusterContext{}, err
	}
	defer func() { _ = cRows.Close() }()
	for cRows.Next() {
		var rec MinerClaimRecord
		var claimedAt, updatedAt time.Time
		if err := cRows.Scan(&rec.PubkeyHex, &rec.SS58Address, &rec.AccountID, &rec.GitHubUserID, &rec.DisplayHandle, &rec.XHandle, &rec.Status, &claimedAt, &updatedAt); err != nil {
			return MinerClusterContext{}, err
		}
		if _, inCluster := clusterSet[rec.PubkeyHex]; !inCluster {
			continue
		}
		rec.SS58Short = ss58.TruncateSS58(rec.SS58Address)
		rec.ClaimedAt = claimedAt.UTC().Format(time.RFC3339)
		rec.UpdatedAt = updatedAt.UTC().Format(time.RFC3339)
		if rec.PubkeyHex == pubkeyHex {
			recCopy := rec
			out.MinerClaim = &recCopy
		}
		out.ClusterClaims = append(out.ClusterClaims, rec)
	}
	if err := cRows.Err(); err != nil {
		return MinerClusterContext{}, err
	}
	return out, nil
}

func (s *PGStore) RecordRoutedExecution(ctx context.Context, rec RoutedExecutionRecord, ledger *LedgerEntry, buyerConcentrationCapMicro int64, minDistinctBuyers int, now time.Time) (RoutedExecutionCommitResult, error) {
	if rec.Funding == FundingBridgeTelemetry && ledger != nil {
		return RoutedExecutionCommitResult{}, fmt.Errorf("%w: bridge_telemetry must not award ledger points", ErrInvalidInput)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return RoutedExecutionCommitResult{}, err
	}
	defer func() { _ = tx.Rollback() }()

	// Lock order: L1 flop_ch -> L2 sorted(flop_req) -> L3 flop_pub -> L4 legacy hashtext(pubkey) for rolling-deploy compatibility.
	var locks []string
	reqKeys := []string{rec.RequestID}
	if rec.FlopChannelID != "" && rec.FlopSettleTx != "" {
		locks = append(locks, "flop_ch:"+rec.FlopChannelID+":"+rec.FlopSettleTx)
		if det := DeterministicBridgeTelemetryID(rec.FlopChannelID, rec.FlopSettleTx); det != rec.RequestID {
			reqKeys = append(reqKeys, det)
			sort.Strings(reqKeys)
		}
	}
	for _, rk := range reqKeys {
		locks = append(locks, "flop_req:"+rk)
	}
	for _, lk := range append(locks, "flop_pub:"+rec.PubkeyHex) {
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, lk); err != nil {
			return RoutedExecutionCommitResult{}, err
		}
	}
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtext($1))`, rec.PubkeyHex); err != nil {
		return RoutedExecutionCommitResult{}, err
	}

	var upgradeRowID, exID int64
	var exFund, exPub, exCh, exTx string
	err = tx.QueryRowContext(ctx, `SELECT id, funding, pubkey_hex, flop_channel_id, flop_settle_tx FROM flop_routed_executions WHERE request_id = $1 FOR UPDATE`, rec.RequestID).
		Scan(&exID, &exFund, &exPub, &exCh, &exTx)
	if err == nil {
		if canUpgradeTelemetryTurn(exFund, rec.Funding, exPub, rec.PubkeyHex, exCh, rec.FlopChannelID, exTx, rec.FlopSettleTx) {
			upgradeRowID = exID
		} else {
			return RoutedExecutionCommitResult{Duplicate: true}, nil
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return RoutedExecutionCommitResult{}, err
	}

	if upgradeRowID == 0 && rec.FlopChannelID != "" && rec.FlopSettleTx != "" {
		err = tx.QueryRowContext(ctx, `SELECT id, funding, pubkey_hex, flop_channel_id, flop_settle_tx FROM flop_routed_executions WHERE flop_channel_id = $1 AND flop_settle_tx = $2 AND request_id != $3 ORDER BY id ASC LIMIT 1 FOR UPDATE`,
			rec.FlopChannelID, rec.FlopSettleTx, rec.RequestID).Scan(&exID, &exFund, &exPub, &exCh, &exTx)
		if err == nil {
			if isPostUpgradeTelemetryRetry(exFund, rec.Funding, exPub, rec.PubkeyHex, exCh, rec.FlopChannelID, exTx, rec.FlopSettleTx, rec.RequestID) {
				return RoutedExecutionCommitResult{Duplicate: true}, nil
			}
			if canUpgradeTelemetryTurn(exFund, rec.Funding, exPub, rec.PubkeyHex, exCh, rec.FlopChannelID, exTx, rec.FlopSettleTx) {
				upgradeRowID = exID
			} else {
				return RoutedExecutionCommitResult{}, ErrProofReplayed
			}
		} else if !errors.Is(err, sql.ErrNoRows) {
			return RoutedExecutionCommitResult{}, err
		}
	}

	if rec.Funding == FundingBridgeTelemetry && upgradeRowID == 0 {
		d0 := rec.ExecutedAt
		if d0.IsZero() {
			d0 = now
		}
		d0 = d0.UTC().Truncate(24 * time.Hour)
		var n int
		var gn float64
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(SUM(flop_gn), 0) FROM flop_routed_executions WHERE pubkey_hex = $1 AND executed_at >= $2 AND executed_at < $3`,
			rec.PubkeyHex, d0, d0.Add(24*time.Hour)).Scan(&n, &gn); err != nil {
			return RoutedExecutionCommitResult{}, err
		}
		if n >= MaxDailyBridgeTelemetryPerMiner || gn+rec.FlopGN > MaxDailyBridgeTelemetryGNPerMiner {
			return RoutedExecutionCommitResult{DailyTelemetryCapped: true}, nil
		}
	}

	var awarded int64
	var capped bool
	if ledger != nil && ledger.PointsMicro > 0 {
		awarded = ledger.PointsMicro
		var distinctBuyers int
		if err := tx.QueryRowContext(ctx, `
			SELECT COUNT(DISTINCT e.buyer_account_id_hash)
			  FROM flop_routed_executions e
			  JOIN flop_points_ledger l ON l.source_ref = 'routed:' || e.request_id
			 WHERE e.pubkey_hex = $1
			   AND e.paid_usdc_credits > 0
			   AND e.buyer_account_id_hash != ''
			   AND l.points_micro > 0`, rec.PubkeyHex,
		).Scan(&distinctBuyers); err != nil {
			return RoutedExecutionCommitResult{}, err
		}
		if rec.PaidUSDCCredits > 0 && rec.BuyerAccountIDHash != "" {
			var buyerAlreadyCounted bool
			if err := tx.QueryRowContext(ctx, `
				SELECT EXISTS(
					SELECT 1
					  FROM flop_routed_executions e
					  JOIN flop_points_ledger l ON l.source_ref = 'routed:' || e.request_id
					 WHERE e.pubkey_hex = $1
					   AND e.buyer_account_id_hash = $2
					   AND e.paid_usdc_credits > 0
					   AND l.points_micro > 0
				)`, rec.PubkeyHex, rec.BuyerAccountIDHash,
			).Scan(&buyerAlreadyCounted); err != nil {
				return RoutedExecutionCommitResult{}, err
			}
			if !buyerAlreadyCounted {
				distinctBuyers++
			}
		}

		if distinctBuyers < minDistinctBuyers && buyerConcentrationCapMicro > 0 {
			var buyerToday int64
			if err := tx.QueryRowContext(ctx, `
				SELECT COALESCE(SUM(l.points_micro), 0)
				  FROM flop_points_ledger l
				  JOIN flop_routed_executions e ON l.source_ref = 'routed:' || e.request_id
				 WHERE l.pubkey_hex = $1
				   AND l.epoch_day = $2::date
				   AND l.track IN ('active_malibu_routed', 'active_verified_spec022')
				   AND e.buyer_account_id_hash = $3`,
				rec.PubkeyHex, ledger.EpochDay.UTC().Format("2006-01-02"), rec.BuyerAccountIDHash,
			).Scan(&buyerToday); err != nil {
				return RoutedExecutionCommitResult{}, err
			}
			rem := buyerConcentrationCapMicro - buyerToday
			if rem <= 0 {
				awarded = 0
				capped = true
			} else if awarded > rem {
				awarded = rem
				capped = true
			}
		}
	}

	executedAt := rec.ExecutedAt
	if executedAt.IsZero() {
		executedAt = now.UTC()
	}
	var inelig bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM flop_miner_opt_outs WHERE pubkey_hex=$1) OR EXISTS(SELECT 1 FROM flop_miners_current WHERE pubkey_hex=$1 AND (opt_out OR wash_status IN ('flagged','excluded')))`, rec.PubkeyHex).Scan(&inelig); err != nil {
		return RoutedExecutionCommitResult{}, err
	}
	ver := rec.BridgeProofVerified && !inelig
	// Upgrade keeps telemetry executed_at (daily cap day) and ANDs bridge_proof_verified; ledger uses charge.Day.
	if upgradeRowID > 0 {
		res, err := tx.ExecContext(ctx, `UPDATE flop_routed_executions SET request_id=$1,hold_id=$2,miner_ss58=$3,model=$4,normalized_model=$5,funding=$6,buyer_account_id_hash=$7,paid_usdc_credits=$8,flop_gn=CASE WHEN flop_routed_executions.flop_gn>0 THEN flop_routed_executions.flop_gn ELSE $9 END,bridge_proof_verified=CASE WHEN $16 THEN FALSE ELSE (flop_routed_executions.bridge_proof_verified AND $10) END WHERE id=$11 AND funding=$12 AND pubkey_hex=$13 AND flop_channel_id=$14 AND flop_settle_tx=$15 AND NOT EXISTS (SELECT 1 FROM flop_routed_executions x WHERE x.request_id=$1 AND x.id!=$11)`,
			rec.RequestID, rec.HoldID, rec.MinerSS58, rec.Model, rec.NormalizedModel, rec.Funding, rec.BuyerAccountIDHash, rec.PaidUSDCCredits, rec.FlopGN, ver, upgradeRowID, FundingBridgeTelemetry, rec.PubkeyHex, rec.FlopChannelID, rec.FlopSettleTx, inelig)
		if isPGReqIDConflict(err) {
			return RoutedExecutionCommitResult{Duplicate: true}, nil
		}
		if err != nil {
			return RoutedExecutionCommitResult{}, err
		}
		if n, err := res.RowsAffected(); err != nil || n != 1 {
			var dup bool
			if err == nil {
				err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM flop_routed_executions WHERE request_id=$1)`, rec.RequestID).Scan(&dup)
			}
			if err != nil {
				return RoutedExecutionCommitResult{}, err
			}
			if dup {
				return RoutedExecutionCommitResult{Duplicate: true}, nil
			}
			return RoutedExecutionCommitResult{}, ErrProofReplayed
		}
	} else {
		res, err := tx.ExecContext(ctx, `INSERT INTO flop_routed_executions (request_id,hold_id,pubkey_hex,miner_ss58,model,normalized_model,funding,buyer_account_id_hash,paid_usdc_credits,flop_gn,flop_channel_id,flop_settle_tx,bridge_proof_verified,executed_at) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14) ON CONFLICT (request_id) DO NOTHING`,
			rec.RequestID, rec.HoldID, rec.PubkeyHex, rec.MinerSS58, rec.Model, rec.NormalizedModel, rec.Funding, rec.BuyerAccountIDHash, rec.PaidUSDCCredits, rec.FlopGN, rec.FlopChannelID, rec.FlopSettleTx, ver, executedAt.UTC())
		if err != nil {
			return RoutedExecutionCommitResult{}, err
		}
		if n, err := res.RowsAffected(); err != nil || n == 0 {
			if err != nil {
				return RoutedExecutionCommitResult{}, err
			}
			return RoutedExecutionCommitResult{Duplicate: true}, nil
		}
	}

	if ledger != nil && awarded > 0 {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO flop_points_ledger (
				pubkey_hex, epoch_day, track, points_micro, idempotency_key, source_ref, status, policy_version
			) VALUES ($1,$2::date,$3,$4,$5,$6,$7,$8)
			ON CONFLICT (idempotency_key) DO NOTHING`,
			ledger.PubkeyHex, ledger.EpochDay.UTC().Format("2006-01-02"), ledger.Track, awarded,
			ledger.IdempotencyKey, ledger.SourceRef, ledger.Status, ledger.PolicyVersion,
		); err != nil {
			return RoutedExecutionCommitResult{}, err
		}
	}

	var maxID, paid, cnt int64
	var gn float64
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(id),0),COUNT(*) FILTER (WHERE funding!='bridge_telemetry'),COUNT(*) FILTER (WHERE bridge_proof_verified),COALESCE(SUM(flop_gn) FILTER (WHERE bridge_proof_verified),0) FROM flop_routed_executions WHERE pubkey_hex=$1`, rec.PubkeyHex).Scan(&maxID, &paid, &cnt, &gn); err != nil {
		return RoutedExecutionCommitResult{}, err
	}
	if inelig {
		cnt, gn = 0, 0
	}
	if err := tx.Commit(); err != nil {
		return RoutedExecutionCommitResult{}, err
	}
	return RoutedExecutionCommitResult{
		AwardedPointsMicro: awarded,
		CappedByBuyerLimit: capped,

		UpgradedFromTelemetry: upgradeRowID > 0,
		MinerRoutedCount:      cnt,
		MinerRoutedGN:         gn,
		MinerCommitSeq:        packMinerCommitSeq(uint64(max(0, maxID)), uint64(max(0, paid))),
	}, nil
}

func (s *PGStore) UpdateLeaderboardProjection(ctx context.Context, projection *LeaderboardPayload, now time.Time) error {
	if projection == nil {
		return nil
	}
	payloadJSON, err := json.Marshal(projection)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `
		INSERT INTO flop_leaderboard_current (id, generated_at, payload)
		VALUES (1, $1, $2::jsonb)
		ON CONFLICT (id) DO UPDATE SET
			generated_at = EXCLUDED.generated_at,
			payload = EXCLUDED.payload`,
		now.UTC(), string(payloadJSON),
	)
	return err
}

// persistBatchSize bounds rows per multi-row INSERT in PersistRefresh. At 20
// columns (flop_miners_current) this is 4,000 bind parameters, far below
// Postgres's 65,535 limit.
const persistBatchSize = 200

// Per-column placeholder casts ("" for none) for the batched PersistRefresh
// inserts; len() is the column count.
var (
	minerInsertCasts  = []string{"", "", "", "", "", "", "", "", "", "", "", "", "", "", "", "", "", "", "::jsonb", ""}
	dailyInsertCasts  = []string{"", "::date", "", "", "", "", "", "", "", "::jsonb", ""}
	ledgerInsertCasts = []string{"", "::date", "", "", "", "", "", ""}
)

type execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// buildBatchValues returns "($1,$2::date,...),($n+1,...)" for rows rows of
// len(casts) columns each.
func buildBatchValues(casts []string, rows int) string {
	var b strings.Builder
	n := 1
	for r := 0; r < rows; r++ {
		if r > 0 {
			b.WriteByte(',')
		}
		b.WriteByte('(')
		for c, cast := range casts {
			if c > 0 {
				b.WriteByte(',')
			}
			b.WriteByte('$')
			b.WriteString(strconv.Itoa(n))
			b.WriteString(cast)
			n++
		}
		b.WriteByte(')')
	}
	return b.String()
}

// execBatchedInsert runs prefix+VALUES+suffix once per persistBatchSize rows.
// rowArgs(i) must return len(casts) values for row i.
func execBatchedInsert(ctx context.Context, ex execer, prefix string, casts []string, suffix string, total int, rowArgs func(i int) []any) error {
	for start := 0; start < total; start += persistBatchSize {
		end := min(start+persistBatchSize, total)
		args := make([]any, 0, (end-start)*len(casts))
		for i := start; i < end; i++ {
			row := rowArgs(i)
			if len(row) != len(casts) {
				return fmt.Errorf("flop: batched insert row %d has %d values, want %d", i, len(row), len(casts))
			}
			args = append(args, row...)
		}
		if _, err := ex.ExecContext(ctx, prefix+buildBatchValues(casts, end-start)+suffix, args...); err != nil {
			return err
		}
	}
	return nil
}

// dedupeKeepLast drops repeated keys, keeping the last value for each key at
// the position of its first occurrence.
func dedupeKeepLast[T any](rows []T, key func(T) string) []T {
	if len(rows) < 2 {
		return rows
	}
	idx := make(map[string]int, len(rows))
	out := make([]T, 0, len(rows))
	for _, r := range rows {
		k := key(r)
		if i, ok := idx[k]; ok {
			out[i] = r
			continue
		}
		idx[k] = len(out)
		out = append(out, r)
	}
	return out
}

// dedupeKeepFirst drops repeated keys, keeping the first occurrence.
func dedupeKeepFirst[T any](rows []T, key func(T) string) []T {
	if len(rows) < 2 {
		return rows
	}
	seen := make(map[string]struct{}, len(rows))
	out := make([]T, 0, len(rows))
	for _, r := range rows {
		k := key(r)
		if _, ok := seen[k]; ok {
			continue
		}
		seen[k] = struct{}{}
		out = append(out, r)
	}
	return out
}
