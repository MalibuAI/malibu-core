package flop

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/billing"
	"github.com/augstar/macprovider-ss58"
)

const (
	maxProofAge        = 15 * time.Minute
	maxProofFutureSkew = 60 * time.Second
)

// VerifyBridgeProof verifies an X-Malibu-Flop-Proof token (`<base64url(payload)>.<hmac_sha256_hex>`),
// validates its timestamp replay window, and checks SS58 <-> pubkey_hex consistency.
func VerifyBridgeProof(secret, token string, now time.Time) (BridgeProofPayload, error) {
	if strings.TrimSpace(secret) == "" {
		return BridgeProofPayload{}, ErrBridgeProofUnconfigured
	}
	trimmed := strings.TrimSpace(token)
	if trimmed == "" {
		return BridgeProofPayload{}, fmt.Errorf("%w: empty proof", ErrInvalidProof)
	}
	parts := strings.Split(trimmed, ".")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return BridgeProofPayload{}, fmt.Errorf("%w: malformed proof envelope", ErrInvalidProof)
	}
	sigBytes, err := hex.DecodeString(parts[1])
	if err != nil || len(sigBytes) != sha256.Size {
		return BridgeProofPayload{}, fmt.Errorf("%w: invalid proof signature encoding", ErrInvalidProof)
	}
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(parts[0]))
	if !hmac.Equal(mac.Sum(nil), sigBytes) {
		return BridgeProofPayload{}, fmt.Errorf("%w: proof signature mismatch", ErrInvalidProof)
	}

	rawJSON, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return BridgeProofPayload{}, fmt.Errorf("%w: invalid base64url payload", ErrInvalidProof)
	}
	var payload BridgeProofPayload
	if err := json.Unmarshal(rawJSON, &payload); err != nil {
		return BridgeProofPayload{}, fmt.Errorf("%w: invalid proof JSON", ErrInvalidProof)
	}

	payload.MinerSS58 = strings.TrimSpace(payload.MinerSS58)
	payload.PubkeyHex = strings.ToLower(strings.TrimSpace(payload.PubkeyHex))
	payload.ChannelID = strings.TrimSpace(payload.ChannelID)
	payload.SettleTx = strings.TrimSpace(payload.SettleTx)
	payload.Model = strings.TrimSpace(payload.Model)
	if len(payload.Model) > 128 {
		return BridgeProofPayload{}, fmt.Errorf("%w: invalid proof model", ErrInvalidProof)
	}
	_, pub, err := ss58.DecodeSS58(payload.MinerSS58)
	if err != nil {
		return BridgeProofPayload{}, fmt.Errorf("%w: invalid miner_ss58", ErrInvalidProof)
	}
	if ss58.CanonicalPubkeyHex(pub) != payload.PubkeyHex {
		return BridgeProofPayload{}, fmt.Errorf("%w: pubkey_hex does not match miner_ss58", ErrInvalidProof)
	}
	if payload.ChannelID == "" || payload.SettleTx == "" {
		return BridgeProofPayload{}, fmt.Errorf("%w: channel_id and settle_tx are required", ErrInvalidProof)
	}
	if payload.PromptTokens < 0 || payload.CompletionTokens < 0 || math.IsNaN(payload.FlopGN) || math.IsInf(payload.FlopGN, 0) || payload.FlopGN < 0 {
		return BridgeProofPayload{}, fmt.Errorf("%w: negative or invalid usage metrics", ErrInvalidProof)
	}

	nowUnix := now.UTC().Unix()
	if payload.TS <= 0 || payload.TS < nowUnix-int64(maxProofAge.Seconds()) || payload.TS > nowUnix+int64(maxProofFutureSkew.Seconds()) {
		return BridgeProofPayload{}, ErrProofExpired
	}
	return payload, nil
}

func (s *Service) resolveStore(ctx context.Context) Store {
	store, err := s.currentStore(ctx, false)
	if err != nil || store == nil {
		return s.store
	}
	return store
}

// RecordRoutedExecution verifies a bridge settlement proof, cross-checks billingReadDB
// (routed_billing_charges + promo_credit_charges), runs fail-closed self-dealing checks,
// enforces single-buyer concentration caps, persists into flop_routed_executions and
// append-only flop_points_ledger, and updates the live leaderboard projection.
func (s *Service) RecordRoutedExecution(ctx context.Context, req RoutedExecutionRequest) (RoutedExecutionResponse, error) {
	req.RequestID = strings.TrimSpace(req.RequestID)
	req.HoldID = strings.TrimSpace(req.HoldID)
	req.Model = strings.TrimSpace(req.Model)
	if req.RequestID == "" || len(req.RequestID) > 256 {
		return RoutedExecutionResponse{}, fmt.Errorf("%w: valid request_id is required", ErrInvalidInput)
	}
	if strings.TrimSpace(req.Proof) == "" {
		return RoutedExecutionResponse{}, fmt.Errorf("%w: proof is required", ErrInvalidInput)
	}

	now := s.now().UTC()
	proof, err := VerifyBridgeProof(s.cfg.BridgeProofSecret, req.Proof, now)
	if err != nil {
		return RoutedExecutionResponse{}, err
	}

	charge, err := lookupVerifiedRoutedCharge(ctx, s.cfg.BillingReadDB, req.RequestID, req.HoldID, req.Model)
	if err != nil {
		return RoutedExecutionResponse{}, err
	}

	store := s.resolveStore(ctx)
	clusterCtx, err := store.LookupMinerClusterContext(ctx, proof.PubkeyHex)
	if err != nil {
		return RoutedExecutionResponse{}, fmt.Errorf("lookup flop cluster context: %w", err)
	}

	modelDisplay := req.Model
	if modelDisplay == "" {
		modelDisplay = charge.Model
	}
	normModel := billing.NormalizeModelKey(charge.NormalizedModel)
	if normModel == "" {
		normModel = billing.NormalizeModelKey(modelDisplay)
	}
	if proof.Model != "" {
		proofNorm := billing.NormalizeModelKey(proof.Model)
		if proofNorm != "" && normModel != "" && proofNorm != normModel {
			return RoutedExecutionResponse{}, fmt.Errorf("%w: proof model does not match billing charge", ErrBillingMismatch)
		}
	}

	epochDay := now.Truncate(24 * time.Hour)
	if parsedDay, pErr := time.Parse("2006-01-02", charge.Day); pErr == nil {
		epochDay = parsedDay.UTC()
	}

	buyerHash := hashBuyerAccountID(charge.AccountID)
	zeroReason := ""
	var rawPointsMicro int64
	track := ""
	tier := ActiveTierNone

	switch {
	case clusterCtx.OptOut:
		zeroReason = "miner_opted_out"
	case clusterCtx.WashFlagged:
		zeroReason = "miner_wash_flagged"
	case charge.Funding != billing.RoutedFundingPrepaid:
		zeroReason = "non_prepaid_funding"
	case charge.SettleReason != "completed":
		zeroReason = "settlement_not_completed"
	case strings.HasPrefix(strings.ToLower(charge.AccountID), "demo:"):
		zeroReason = "demo_account"
	case charge.PaidUSDCCredits <= 0:
		zeroReason = "zero_paid_usdc_credits"
	default:
		selfDealt, sdErr := isActiveBuyerSelfDealing(ctx, s.cfg.BillingReadDB, charge.AccountID, clusterCtx.ClusterClaims)
		if sdErr != nil || selfDealt {
			zeroReason = "self_dealing"
		}
	}

	if zeroReason == "" {
		ratePerCredit := ActiveBridgeMicroPerCredit
		track = TrackActiveMalibuRouted
		tier = ActiveTierBridge
		if clusterCtx.MinerClaim != nil {
			isNative, nErr := claimantHasActiveSPEC022Provider(
				ctx,
				s.cfg.BillingReadDB,
				s.cfg.LiveSPEC022Providers,
				clusterCtx.MinerClaim.AccountID,
				clusterCtx.MinerClaim.GitHubUserID,
				now,
			)
			if nErr == nil && isNative {
				ratePerCredit = ActiveNativeMicroPerCredit
				track = TrackActiveVerified022
				tier = ActiveTierNative
			}
		}
		rawPointsMicro = multiplyCreditsSafe(charge.PaidUSDCCredits, ratePerCredit)
	}

	var ledgerPtr *LedgerEntry
	if rawPointsMicro > 0 {
		status := StatusUnclaimed
		if clusterCtx.MinerClaim != nil {
			status = StatusClaimed
		}
		ledgerPtr = &LedgerEntry{
			PubkeyHex:      proof.PubkeyHex,
			EpochDay:       epochDay,
			Track:          track,
			PointsMicro:    rawPointsMicro,
			IdempotencyKey: "active:" + req.RequestID,
			SourceRef:      "routed:" + req.RequestID,
			Status:         status,
			PolicyVersion:  DefaultPolicyVersion,
		}
	}

	// VerifyBridgeProof succeeded above, so BridgeProofVerified is true for all clean,
	// non-opted-out miners (including zero-award/unsettled upgrades), and false if the
	// miner is opted-out or wash-flagged so LoadCampaignState and the snapshot never diverge.
	verifiedForDirectory := !clusterCtx.OptOut && !clusterCtx.WashFlagged
	execRec := RoutedExecutionRecord{
		RequestID:           req.RequestID,
		HoldID:              charge.HoldID,
		PubkeyHex:           proof.PubkeyHex,
		MinerSS58:           proof.MinerSS58,
		Model:               modelDisplay,
		NormalizedModel:     normModel,
		Funding:             charge.Funding,
		BuyerAccountIDHash:  buyerHash,
		PaidUSDCCredits:     charge.PaidUSDCCredits,
		FlopGN:              proof.FlopGN,
		FlopChannelID:       proof.ChannelID,
		FlopSettleTx:        proof.SettleTx,
		BridgeProofVerified: verifiedForDirectory,
		ExecutedAt:          now,
	}

	commitRes, err := store.RecordRoutedExecution(
		ctx,
		execRec,
		ledgerPtr,
		MaxSingleBuyerMinerDailyMicro,
		ConcentrationBypassMinDistinctBuyers,
		now,
	)
	if err != nil {
		return RoutedExecutionResponse{}, err
	}
	if commitRes.Duplicate {
		return RoutedExecutionResponse{
			RequestID:       req.RequestID,
			PubkeyHex:       proof.PubkeyHex,
			MinerSS58:       proof.MinerSS58,
			ActiveTier:      ActiveTierNone,
			PaidUSDCCredits: charge.PaidUSDCCredits,
			Duplicate:       true,
		}, nil
	}

	if commitRes.CappedByBuyerLimit && commitRes.AwardedPointsMicro == 0 && zeroReason == "" {
		zeroReason = "single_buyer_daily_cap"
	}
	if !commitRes.Duplicate && commitRes.AwardedPointsMicro > 0 {
		s.applyActiveAwardToSnapshot(ctx, proof.PubkeyHex, proof.MinerSS58, track, commitRes.AwardedPointsMicro, commitRes.MinerRoutedCount, commitRes.MinerRoutedGN, epochDay, now)
	} else {
		tier = ActiveTierNone
		track = ""
		// Project the authoritative persisted (MinerRoutedCount, MinerRoutedGN) onto the
		// in-memory snapshot for clean eligible miners — even on zero-award upgrades — so
		// cross-replica upgrades or upgrades after a Refresh/cold boot stay 100% synced.
		if !commitRes.Duplicate && !clusterCtx.OptOut && !clusterCtx.WashFlagged {
			_, _ = s.applyBridgeTelemetryToSnapshot(ctx, proof.PubkeyHex, proof.MinerSS58, commitRes.MinerRoutedCount, commitRes.MinerRoutedGN, now)
		}
	}

	return RoutedExecutionResponse{
		RequestID:          req.RequestID,
		PubkeyHex:          proof.PubkeyHex,
		MinerSS58:          proof.MinerSS58,
		Track:              track,
		ActiveTier:         tier,
		PaidUSDCCredits:    charge.PaidUSDCCredits,
		AwardedPointsMicro: commitRes.AwardedPointsMicro,
		CappedByBuyerLimit: commitRes.CappedByBuyerLimit,
		ZeroReason:         zeroReason,
	}, nil
}

// RecordBridgeTelemetry verifies an HMAC-signed FLOP bridge settlement proof
// (VerifyBridgeProof cryptographically verifies HMAC-SHA256, 15m replay window, and
// ss58.DecodeSS58(MinerSS58) == PubkeyHex) and records directory liveness and routed
// volume (`ActiveBridge`, `RoutedCount`, `RoutedGN`) with zero Pioneer/Sprint points awarded.
func (s *Service) RecordBridgeTelemetry(ctx context.Context, req BridgeTelemetryRequest) (BridgeTelemetryResponse, error) {
	now := s.now().UTC()
	proof, err := VerifyBridgeProof(s.cfg.BridgeProofSecret, req.Proof, now)
	if err != nil {
		return BridgeTelemetryResponse{}, err
	}

	reqID := strings.TrimSpace(req.RequestID)
	if len(reqID) > 256 {
		return BridgeTelemetryResponse{}, fmt.Errorf("%w: request_id exceeds 256 characters", ErrInvalidInput)
	}
	if reqID == "" {
		reqID = DeterministicBridgeTelemetryID(proof.ChannelID, proof.SettleTx)
	}

	reqModel := strings.TrimSpace(req.Model)
	if len(reqModel) > 128 {
		return BridgeTelemetryResponse{}, fmt.Errorf("%w: model exceeds 128 characters", ErrInvalidInput)
	}
	// Prefer the HMAC-authenticated proof.Model when signed by flop-bridge; reject any
	// conflicting caller-supplied req.Model, and avoid fabricating an unsigned default model.
	modelDisplay := proof.Model
	if modelDisplay != "" && reqModel != "" && billing.NormalizeModelKey(modelDisplay) != billing.NormalizeModelKey(reqModel) {
		return BridgeTelemetryResponse{}, fmt.Errorf("%w: model does not match signed proof", ErrInvalidInput)
	}
	if modelDisplay == "" {
		modelDisplay = reqModel
	}
	normModel := billing.NormalizeModelKey(modelDisplay)

	executedAt := time.Unix(proof.TS, 0).UTC()
	if rawExecAt := strings.TrimSpace(req.ExecutedAt); rawExecAt != "" {
		parsed, pErr := time.Parse(time.RFC3339Nano, rawExecAt)
		if pErr != nil {
			parsed, pErr = time.Parse(time.RFC3339, rawExecAt)
		}
		if pErr != nil {
			return BridgeTelemetryResponse{}, fmt.Errorf("%w: invalid executed_at", ErrInvalidInput)
		}
		// Bind executed_at tightly to the HMAC-authenticated proof.TS (within maxProofFutureSkew = 60s)
		// and within the VerifyBridgeProof replay window so callers cannot skew timestamps.
		skewFromProof := parsed.Sub(time.Unix(proof.TS, 0).UTC())
		if skewFromProof < 0 {
			skewFromProof = -skewFromProof
		}
		if skewFromProof > maxProofFutureSkew || parsed.After(now.Add(maxProofFutureSkew)) || parsed.Before(now.Add(-maxProofAge)) {
			return BridgeTelemetryResponse{}, fmt.Errorf("%w: invalid executed_at", ErrInvalidInput)
		}
		executedAt = parsed.UTC()
	}

	store := s.resolveStore(ctx)
	clusterCtx, err := store.LookupMinerClusterContext(ctx, proof.PubkeyHex)
	if err != nil {
		return BridgeTelemetryResponse{}, fmt.Errorf("lookup flop cluster context: %w", err)
	}
	if clusterCtx.OptOut {
		return BridgeTelemetryResponse{
			RequestID:    reqID,
			PubkeyHex:    proof.PubkeyHex,
			MinerSS58:    proof.MinerSS58,
			ActiveBridge: false,
			FlopGN:       proof.FlopGN,
			Ignored:      "miner_opted_out",
		}, nil
	}
	if clusterCtx.WashFlagged {
		return BridgeTelemetryResponse{
			RequestID:    reqID,
			PubkeyHex:    proof.PubkeyHex,
			MinerSS58:    proof.MinerSS58,
			ActiveBridge: false,
			FlopGN:       proof.FlopGN,
			Ignored:      "miner_wash_flagged",
		}, nil
	}

	execRec := RoutedExecutionRecord{
		RequestID:           reqID,
		HoldID:              "",
		PubkeyHex:           proof.PubkeyHex,
		MinerSS58:           proof.MinerSS58,
		Model:               modelDisplay,
		NormalizedModel:     normModel,
		Funding:             FundingBridgeTelemetry,
		BuyerAccountIDHash:  "",
		PaidUSDCCredits:     0,
		FlopGN:              proof.FlopGN,
		FlopChannelID:       proof.ChannelID,
		FlopSettleTx:        proof.SettleTx,
		BridgeProofVerified: true,
		ExecutedAt:          executedAt,
	}

	commitRes, err := store.RecordRoutedExecution(ctx, execRec, nil, 0, 0, now)
	if err != nil {
		return BridgeTelemetryResponse{}, err
	}
	if commitRes.Duplicate {
		return BridgeTelemetryResponse{
			RequestID:    reqID,
			PubkeyHex:    proof.PubkeyHex,
			MinerSS58:    proof.MinerSS58,
			ActiveBridge: true,
			FlopGN:       proof.FlopGN,
			Duplicate:    true,
		}, nil
	}

	routedCount, activeInSnap := s.applyBridgeTelemetryToSnapshot(ctx, proof.PubkeyHex, proof.MinerSS58, commitRes.MinerRoutedCount, commitRes.MinerRoutedGN, now)
	return BridgeTelemetryResponse{
		RequestID:    reqID,
		PubkeyHex:    proof.PubkeyHex,
		MinerSS58:    proof.MinerSS58,
		ActiveBridge: activeInSnap,
		RoutedCount:  routedCount,
		FlopGN:       proof.FlopGN,
	}, nil
}

// DeterministicBridgeTelemetryID derives the canonical idempotency key for an
// unbilled flop-bridge settlement turn from its on-chain (channel_id, settle_tx).
func DeterministicBridgeTelemetryID(channelID, settleTx string) string {
	return "bridge:" + sha256Hex(strings.TrimSpace(channelID) + "\x00" + strings.TrimSpace(settleTx))[:32]
}

func sha256Hex(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

func (s *Service) applyBridgeTelemetryToSnapshot(ctx context.Context, pubkeyHex, ss58Addr string, totalRoutedCount int64, totalRoutedGN float64, now time.Time) (int64, bool) {
	s.mu.Lock()
	if s.cached == nil {
		s.mu.Unlock()
		return 0, false
	}
	prev := s.cached
	idx := -1
	for i := range prev.Miners {
		if _, mPub, err := decodeSS58Cached(prev.Miners[i].SS58Address); err == nil && mPub == pubkeyHex {
			idx = i
			break
		}
		if prev.Miners[i].SS58Address == ss58Addr {
			idx = i
			break
		}
	}
	if idx < 0 {
		s.mu.Unlock()
		return 0, false
	}

	miners := make([]LeaderboardMiner, len(prev.Miners))
	copy(miners, prev.Miners)
	row := &miners[idx]
	wasCounted := row.ActiveBridge || row.ActiveTier == ActiveTierBridge || row.ActiveTier == ActiveTierNative
	row.ActiveBridge = true
	row.RoutedCount = totalRoutedCount
	row.RoutedGN = math.Round(totalRoutedGN)
	routedCount := row.RoutedCount

	summary := prev.Summary
	if !wasCounted {
		summary.ActiveBridgeMiners++
	}

	updated := *prev
	updated.GeneratedAt = now.UTC().Format(time.RFC3339)
	updated.Miners = miners
	updated.Summary = summary
	updated.ActiveBridgeCount = summary.ActiveBridgeMiners

	s.cached = &updated
	s.cachedAt = now.UTC()
	s.mu.Unlock()

	store := s.resolveStore(ctx)
	if err := store.UpdateLeaderboardProjection(ctx, &updated, now); err != nil && s.cfg.OnWarning != nil {
		s.cfg.OnWarning("flop bridge telemetry leaderboard projection update failed", err)
	}
	return routedCount, true
}

func (s *Service) applyActiveAwardToSnapshot(ctx context.Context, pubkeyHex, ss58Addr, track string, awardedMicro int64, totalRoutedCount int64, totalRoutedGN float64, epochDay, now time.Time) {
	if awardedMicro <= 0 {
		return
	}
	dayStr := epochDay.UTC().Format("2006-01-02")

	s.mu.Lock()
	if s.cached == nil {
		s.mu.Unlock()
		return
	}
	prev := s.cached
	miners := make([]LeaderboardMiner, len(prev.Miners))
	copy(miners, prev.Miners)

	idx := -1
	for i := range miners {
		if _, mPub, err := decodeSS58Cached(miners[i].SS58Address); err == nil && mPub == pubkeyHex {
			idx = i
			break
		}
		if miners[i].SS58Address == ss58Addr {
			idx = i
			break
		}
	}
	if idx < 0 {
		s.mu.Unlock()
		return
	}

	prevRanks := make(map[string]int, len(miners))
	for _, r := range miners {
		prevRanks[r.SS58Address] = r.Rank
	}

	row := &miners[idx]
	targetSS58 := row.SS58Address
	wasNative := row.ActiveTier == ActiveTierNative
	wasBridgeCounted := !wasNative && (row.ActiveTier == ActiveTierBridge || row.ActiveBridge)
	row.ActiveBridge = true
	row.RoutedCount = totalRoutedCount
	row.RoutedGN = math.Round(totalRoutedGN)
	row.ActiveMicro += awardedMicro
	row.TotalMicro = row.PassiveMicro + row.ActiveMicro
	row.ActivePoints = microToPoints(row.ActiveMicro)
	row.TotalPoints = microToPoints(row.TotalMicro)
	newTotalPoints := row.TotalPoints

	summary := prev.Summary
	if track == TrackActiveVerified022 {
		row.ActiveTier = ActiveTierNative
		row.ActiveMultiplier = 10
		if !wasNative {
			summary.ActiveNativeMiners++
			if wasBridgeCounted && summary.ActiveBridgeMiners > 0 {
				summary.ActiveBridgeMiners--
			}
		}
	} else if !wasNative {
		row.ActiveTier = ActiveTierBridge
		row.ActiveMultiplier = 5
		if !wasBridgeCounted {
			summary.ActiveBridgeMiners++
		}
	}

	sort.Slice(miners, func(i, j int) bool {
		if miners[i].TotalMicro != miners[j].TotalMicro {
			return miners[i].TotalMicro > miners[j].TotalMicro
		}
		if miners[i].CapGflopsPerSec != miners[j].CapGflopsPerSec {
			return miners[i].CapGflopsPerSec > miners[j].CapGflopsPerSec
		}
		return miners[i].SS58Address < miners[j].SS58Address
	})

	var sumPassive, sumActive, sumTotal float64
	for i := range miners {
		miners[i].Rank = i + 1
		if pr, ok := prevRanks[miners[i].SS58Address]; ok && pr > 0 {
			miners[i].RankDelta24h = pr - miners[i].Rank
		}
		sumPassive += miners[i].PassivePoints
		sumActive += miners[i].ActivePoints
		sumTotal += miners[i].TotalPoints
	}
	summary.TotalPassivePoints = round6(sumPassive)
	summary.TotalActivePoints = round6(sumActive)
	summary.TotalPoints = round6(sumTotal)

	raceDays := append([]string(nil), prev.Race.Days...)
	raceLines := make([]SprintRaceLine, len(prev.Race.Lines))
	for i, line := range prev.Race.Lines {
		series := append([]float64(nil), line.Series...)
		if line.SS58Address == targetSS58 || (ss58Addr != "" && line.SS58Address == ss58Addr) {
			for dIdx, d := range raceDays {
				if d >= dayStr && dIdx < len(series) {
					series[dIdx] = round6(series[dIdx] + microToPoints(awardedMicro))
				}
			}
			line.TotalPoints = newTotalPoints
		}
		line.Series = series
		raceLines[i] = line
	}
	race := SprintRace{Days: raceDays, Lines: raceLines}

	updated := *prev
	updated.GeneratedAt = now.UTC().Format(time.RFC3339)
	updated.Summary = summary
	updated.Miners = miners
	updated.Highlights = buildHighlights(miners)
	updated.Race = race
	updated.ActiveBridgeCount = summary.ActiveBridgeMiners

	s.cached = &updated
	s.cachedAt = now.UTC()
	s.mu.Unlock()

	store := s.resolveStore(ctx)
	if err := store.UpdateLeaderboardProjection(ctx, &updated, now); err != nil && s.cfg.OnWarning != nil {
		s.cfg.OnWarning("flop active leaderboard projection update failed", err)
	}
}

type routedBillingFact struct {
	HoldID          string
	AccountID       string
	Model           string
	NormalizedModel string
	Funding         string
	Day             string
	GrossCredits    int64
	PaidUSDCCredits int64
	SettleReason    string
}

func lookupVerifiedRoutedCharge(ctx context.Context, db *sql.DB, requestID, expectedHoldID, expectedModel string) (routedBillingFact, error) {
	if db == nil {
		return routedBillingFact{}, fmt.Errorf("%w: billing read DB is unavailable", ErrBillingNotFound)
	}
	tables, err := inspectBillingTables(ctx, db)
	if err != nil {
		return routedBillingFact{}, err
	}
	if !tables["routed_billing_charges"] || !tables["promo_credit_charges"] {
		return routedBillingFact{}, fmt.Errorf("%w: routed billing tables unavailable", ErrBillingNotFound)
	}

	var fact routedBillingFact
	err = db.QueryRowContext(ctx, `
		SELECT hold_id, account_id, model, normalized_model, funding, day, gross_credits, settle_reason
		  FROM routed_billing_charges
		 WHERE request_id = ?`, requestID,
	).Scan(&fact.HoldID, &fact.AccountID, &fact.Model, &fact.NormalizedModel, &fact.Funding, &fact.Day, &fact.GrossCredits, &fact.SettleReason)
	if errors.Is(err, sql.ErrNoRows) {
		return routedBillingFact{}, ErrBillingNotFound
	}
	if err != nil {
		return routedBillingFact{}, fmt.Errorf("lookup routed_billing_charges: %w", err)
	}

	fact.HoldID = strings.TrimSpace(fact.HoldID)
	fact.AccountID = strings.TrimSpace(fact.AccountID)
	fact.Model = strings.TrimSpace(fact.Model)
	fact.NormalizedModel = strings.TrimSpace(fact.NormalizedModel)
	fact.Funding = strings.TrimSpace(fact.Funding)
	fact.Day = strings.TrimSpace(fact.Day)
	fact.SettleReason = strings.TrimSpace(fact.SettleReason)

	if expectedHoldID != "" && fact.HoldID != expectedHoldID {
		return routedBillingFact{}, fmt.Errorf("%w: hold_id mismatch", ErrBillingMismatch)
	}
	if expectedModel != "" {
		wantNorm := billing.NormalizeModelKey(expectedModel)
		factNorm := billing.NormalizeModelKey(fact.NormalizedModel)
		if factNorm == "" {
			factNorm = billing.NormalizeModelKey(fact.Model)
		}
		if factNorm != "" && wantNorm != "" && factNorm != wantNorm {
			return routedBillingFact{}, fmt.Errorf("%w: model mismatch", ErrBillingMismatch)
		}
	}

	var promoCharged int64
	if err := db.QueryRowContext(ctx, `
		SELECT COALESCE(SUM(promo_credits), 0)
		  FROM promo_credit_charges
		 WHERE account_id = ? AND request_id = ? AND source_type = 'routed'`,
		fact.AccountID, requestID,
	).Scan(&promoCharged); err != nil {
		return routedBillingFact{}, fmt.Errorf("lookup promo_credit_charges: %w", err)
	}

	if fact.Funding == billing.RoutedFundingPrepaid &&
		fact.SettleReason == "completed" &&
		fact.AccountID != "" &&
		!strings.HasPrefix(strings.ToLower(fact.AccountID), "demo:") {
		paid := fact.GrossCredits - promoCharged
		if paid > 0 {
			fact.PaidUSDCCredits = paid
		}
	}
	return fact, nil
}

// isActiveBuyerSelfDealing enforces fail-closed self-dealing prevention across
// billing.ProvidersShareOwnerOrWallet, referral clusters, GitHub links, linked
// wallets, affiliate attributions, and the miner's org_cluster claim graph.
func isActiveBuyerSelfDealing(ctx context.Context, billingReadDB *sql.DB, buyerAccountID string, clusterClaims []MinerClaimRecord) (bool, error) {
	if billingReadDB == nil || strings.TrimSpace(buyerAccountID) == "" {
		return true, nil
	}
	providerOwners, providerWallets, ok, err := billing.ProvidersShareOwnerOrWallet(ctx, billingReadDB)
	if err != nil || !ok {
		return true, nil
	}
	tables, err := inspectBillingTables(ctx, billingReadDB)
	if err != nil {
		return true, nil
	}
	if !tables["referral_issuers"] || !tables["referral_redemptions"] {
		return true, nil
	}

	// The links of a closed account are erased, so nothing can be ruled out.
	if tables["account_closures"] {
		var closed bool
		if err := billingReadDB.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM account_closures WHERE account_id = ?)`, buyerAccountID).Scan(&closed); err != nil || closed {
			return true, nil
		}
	}

	claimantAccounts := make(map[string]bool)
	claimantGHIDs := make(map[int64]bool)
	for _, c := range clusterClaims {
		if acct := strings.TrimSpace(c.AccountID); acct != "" {
			claimantAccounts[acct] = true
		}
		if c.GitHubUserID > 0 {
			claimantGHIDs[c.GitHubUserID] = true
		}
	}
	if len(claimantAccounts) == 0 && len(claimantGHIDs) == 0 {
		return false, nil
	}
	if claimantAccounts[buyerAccountID] {
		return true, nil
	}

	for acct := range claimantAccounts {
		if err := loadGitHubIDsForAccount(ctx, billingReadDB, tables, acct, claimantGHIDs); err != nil {
			return true, nil
		}
	}
	buyerGHIDs := make(map[int64]bool)
	if err := loadGitHubIDsForAccount(ctx, billingReadDB, tables, buyerAccountID, buyerGHIDs); err != nil {
		return true, nil
	}
	for gid := range buyerGHIDs {
		if claimantGHIDs[gid] {
			return true, nil
		}
	}

	buyerVerified := make(map[string]bool)
	buyerBaseHD := make(map[string]bool)
	if err := loadWalletsForAccountSplit(ctx, billingReadDB, tables, buyerAccountID, buyerVerified, buyerBaseHD); err != nil {
		return true, nil
	}
	claimantVerified := make(map[string]bool)
	claimantBaseHD := make(map[string]bool)
	for acct := range claimantAccounts {
		if err := loadWalletsForAccountSplit(ctx, billingReadDB, tables, acct, claimantVerified, claimantBaseHD); err != nil {
			return true, nil
		}
	}

	// Include provider payout wallets owned by buyer or claimant GitHub identities.
	buyerProviders := make(map[string]bool)
	claimantProviders := make(map[string]bool)
	for pid, gid := range providerOwners {
		if buyerGHIDs[gid] {
			buyerProviders[pid] = true
			for w := range providerWallets[pid] {
				buyerVerified[w] = true
			}
		}
		if claimantGHIDs[gid] {
			claimantProviders[pid] = true
			for w := range providerWallets[pid] {
				claimantVerified[w] = true
			}
		}
	}
	for pid, wallets := range providerWallets {
		for w := range wallets {
			if buyerVerified[w] || buyerBaseHD[w] {
				buyerProviders[pid] = true
			}
			if claimantVerified[w] || claimantBaseHD[w] {
				claimantProviders[pid] = true
			}
		}
	}

	// Asymmetric wallet intersection: never intersect tx:base_hd:% payers of buyer vs claimant directly
	// (shared exchange omnibus hot wallets), while still matching any verified wallet against base_hd payers.
	if flopWalletsOverlap(buyerVerified, claimantVerified) ||
		flopWalletsOverlap(buyerVerified, claimantBaseHD) ||
		flopWalletsOverlap(buyerBaseHD, claimantVerified) {
		return true, nil
	}
	for pid := range buyerProviders {
		if claimantProviders[pid] {
			return true, nil
		}
	}

	if tables["affiliate_attributions"] && len(claimantAccounts) > 0 {
		var attrCount int
		rows, qErr := billingReadDB.QueryContext(ctx, `
			SELECT referrer_account_id, referred_account_id
			  FROM affiliate_attributions
			 WHERE referred_account_id = ? OR referrer_account_id = ?`,
			buyerAccountID, buyerAccountID,
		)
		if qErr != nil {
			return true, nil
		}
		for rows.Next() {
			var ref, red string
			if sErr := rows.Scan(&ref, &red); sErr != nil {
				_ = rows.Close()
				return true, nil
			}
			if claimantAccounts[strings.TrimSpace(ref)] || claimantAccounts[strings.TrimSpace(red)] {
				attrCount++
			}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return true, nil
		}
		_ = rows.Close()
		if attrCount > 0 {
			return true, nil
		}
	}

	if len(buyerProviders) > 0 && len(claimantProviders) > 0 {
		for pid := range buyerProviders {
			touched, rErr := billing.ProvidersInSameReferralCluster(ctx, billingReadDB, pid, claimantProviders)
			if rErr != nil || touched {
				return true, nil
			}
		}
	}

	return false, nil
}

func claimantHasActiveSPEC022Provider(ctx context.Context, db *sql.DB, liveFn func() map[string]bool, accountID string, ghID int64, now time.Time) (bool, error) {
	if db == nil {
		return false, nil
	}
	tables, err := inspectBillingTables(ctx, db)
	if err != nil {
		return false, err
	}
	if !tables["provider_ownership"] {
		return false, nil
	}
	ghIDs := make(map[int64]bool)
	if ghID > 0 {
		ghIDs[ghID] = true
	}
	if accountID != "" {
		if err := loadGitHubIDsForAccount(ctx, db, tables, accountID, ghIDs); err != nil {
			return false, err
		}
	}
	if len(ghIDs) == 0 {
		return false, nil
	}

	ownedPIDs := make([]string, 0)
	for gid := range ghIDs {
		rows, err := db.QueryContext(ctx, `SELECT provider_id FROM provider_ownership WHERE github_user_id = ?`, gid)
		if err != nil {
			return false, err
		}
		for rows.Next() {
			var pid string
			if err := rows.Scan(&pid); err != nil {
				_ = rows.Close()
				return false, err
			}
			if pid = strings.TrimSpace(pid); pid != "" {
				ownedPIDs = append(ownedPIDs, pid)
			}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return false, err
		}
		_ = rows.Close()
	}
	if len(ownedPIDs) == 0 {
		return false, nil
	}

	var liveSet map[string]bool
	if liveFn != nil {
		liveSet = liveFn()
	}

	nowStr := now.UTC().Format(time.RFC3339)
	for _, pid := range ownedPIDs {
		revokedByOperator := false
		confirmedEnrolled := false
		if tables["provider_bootstrap_identities"] {
			var keyLen int
			var confirmedAt, revokedAt, expiresAt sql.NullString
			err := db.QueryRowContext(ctx, `
				SELECT length(receipt_pubkey), confirmed_at, operator_revoked_at, expires_at
				  FROM provider_bootstrap_identities
				 WHERE provider_id = ?`, pid,
			).Scan(&keyLen, &confirmedAt, &revokedAt, &expiresAt)
			if err == nil {
				if strings.TrimSpace(revokedAt.String) != "" {
					revokedByOperator = true
				} else if keyLen == 32 && strings.TrimSpace(confirmedAt.String) != "" &&
					(strings.TrimSpace(expiresAt.String) == "" || strings.TrimSpace(expiresAt.String) > nowStr) {
					confirmedEnrolled = true
				}
			} else if !errors.Is(err, sql.ErrNoRows) {
				return false, err
			}
		}
		if revokedByOperator {
			continue
		}
		if tables["provider_tokens"] {
			var totalTokens, activeTokens int
			if err := db.QueryRowContext(ctx, `
				SELECT COUNT(*), COALESCE(SUM(CASE WHEN revoked_at IS NULL OR revoked_at = '' THEN 1 ELSE 0 END), 0)
				  FROM provider_tokens
				 WHERE provider_id = ?`, pid,
			).Scan(&totalTokens, &activeTokens); err != nil {
				return false, err
			}
			if totalTokens > 0 && activeTokens == 0 {
				continue
			}
		}
		if liveSet[pid] || confirmedEnrolled {
			return true, nil
		}
	}
	return false, nil
}

func inspectBillingTables(ctx context.Context, db *sql.DB) (map[string]bool, error) {
	rows, err := db.QueryContext(ctx, `SELECT name FROM sqlite_master WHERE type IN ('table', 'view')`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	present := make(map[string]bool)
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		present[strings.ToLower(strings.TrimSpace(name))] = true
	}
	return present, rows.Err()
}

func loadGitHubIDsForAccount(ctx context.Context, db *sql.DB, tables map[string]bool, accountID string, out map[int64]bool) error {
	if tables["account_github_links"] {
		rows, err := db.QueryContext(ctx, `SELECT github_user_id FROM account_github_links WHERE account_id = ? AND github_user_id > 0`, accountID)
		if err != nil {
			return err
		}
		for rows.Next() {
			var gid int64
			if err := rows.Scan(&gid); err != nil {
				_ = rows.Close()
				return err
			}
			if gid > 0 {
				out[gid] = true
			}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return err
		}
		_ = rows.Close()
	}
	if tables["allowance_grants"] {
		rows, err := db.QueryContext(ctx, `SELECT DISTINCT github_user_id FROM allowance_grants WHERE account_id = ? AND github_user_id > 0`, accountID)
		if err != nil {
			return err
		}
		for rows.Next() {
			var gid int64
			if err := rows.Scan(&gid); err != nil {
				_ = rows.Close()
				return err
			}
			if gid > 0 {
				out[gid] = true
			}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return err
		}
		_ = rows.Close()
	}
	return nil
}

func flopWalletsOverlap(a, b map[string]bool) bool {
	if len(a) == 0 || len(b) == 0 {
		return false
	}
	for w := range a {
		if b[w] {
			return true
		}
	}
	return false
}

func loadWalletsForAccountSplit(ctx context.Context, db *sql.DB, tables map[string]bool, accountID string, verifiedOut, baseHDOut map[string]bool) error {
	queries := []struct {
		enabled bool
		sql     string
		target  map[string]bool
	}{
		{tables["prepaid_payments"], `SELECT DISTINCT lower(payer) FROM prepaid_payments WHERE account_id = ? AND COALESCE(payer, '') != '' AND lower(payer) <> 'stripe' AND COALESCE(nonce, '') NOT LIKE 'tx:base_hd:%' AND COALESCE(nonce, '') NOT LIKE 'stripe:%' AND COALESCE(nonce, '') NOT LIKE 'tx:stripe:%'`, verifiedOut},
		{tables["prepaid_payments"], `SELECT DISTINCT lower(payer) FROM prepaid_payments WHERE account_id = ? AND COALESCE(payer, '') != '' AND COALESCE(nonce, '') LIKE 'tx:base_hd:%'`, baseHDOut},
		{tables["account_payout_wallets"], `SELECT DISTINCT lower(wallet_address) FROM account_payout_wallets WHERE account_id = ? AND COALESCE(wallet_address, '') != ''`, verifiedOut},
		{tables["account_wallet_links"], `SELECT DISTINCT lower(wallet_address) FROM account_wallet_links WHERE account_id = ? AND COALESCE(wallet_address, '') != ''`, verifiedOut},
	}
	for _, q := range queries {
		if !q.enabled || q.target == nil {
			continue
		}
		rows, err := db.QueryContext(ctx, q.sql, accountID)
		if err != nil {
			return err
		}
		for rows.Next() {
			var addr string
			if err := rows.Scan(&addr); err != nil {
				_ = rows.Close()
				return err
			}
			if addr = strings.TrimSpace(addr); addr != "" {
				q.target[addr] = true
			}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return err
		}
		_ = rows.Close()
	}
	return nil
}

func hashBuyerAccountID(accountID string) string {
	sum := sha256.Sum256([]byte("flop-buyer-v1:" + strings.TrimSpace(accountID)))
	return hex.EncodeToString(sum[:])
}

func multiplyCreditsSafe(credits, perCredit int64) int64 {
	if credits <= 0 || perCredit <= 0 {
		return 0
	}
	if credits > math.MaxInt64/perCredit {
		return math.MaxInt64
	}
	return credits * perCredit
}
