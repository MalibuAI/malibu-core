package buyer

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"

	"github.com/augstar/macprovider-coordinator/internal/billing"
	"github.com/augstar/macprovider-coordinator/internal/config"
)

// economicsSnapshot is the immutable pricing input of one request attempt,
// resolved in one economicsMu read hold.
type economicsSnapshot struct {
	rateEntry        billing.RateCardEntry
	multiplierPPM    int64
	providerShareBps int64
	snapshotID       int64
}

// economicsResolveHookForTest, when set, runs inside the economicsMu read
// hold between capturing the table and resolving the model. Production
// leaves it nil.
var economicsResolveHookForTest func()

// economicsSnapshotForModel resolves the pricing of model against the table
// in force: row, multiplier, share and the snapshot id that committed the
// table, all from one economicsMu read hold (SPEC-005-R013 I2). The recorder
// calls it before its write deadline starts, so waiting for a publication
// never eats the billing insert's budget. It takes only economicsMu and
// billingMu; callers must not hold the ws release read lock.
func (s *Server) economicsSnapshotForModel(model string) economicsSnapshot {
	return s.economicsSnapshotForArtifactModel("", model)
}

func (s *Server) economicsSnapshotForArtifactModel(verifiedArtifactModelKey, model string) economicsSnapshot {
	s.economicsMu.RLock()
	defer s.economicsMu.RUnlock()
	snap := s.gatewayPolicy.Load()
	_, cfg, routed, snapshotID := s.billingStateWithRoutedSnap(snap)
	if hook := economicsResolveHookForTest; hook != nil {
		hook()
	}
	// Native/static rate-card rows always take precedence over dynamic
	// gateway_policy public_model_ids aliases (e.g. if a SIGHUP adds a native
	// row colliding with an already-active dynamic overlay).
	resolvedArtifact := verifiedArtifactModelKey
	if _, isNative := cfg.RateCard[strings.ToLower(strings.TrimSpace(verifiedArtifactModelKey))]; !isNative {
		if canon := gatewayPolicyPublicModelAliasFrom(snap, verifiedArtifactModelKey); canon != "" {
			resolvedArtifact = canon
		}
	}
	resolved := model
	if _, isNative := cfg.RateCard[strings.ToLower(strings.TrimSpace(model))]; !isNative {
		if canon := gatewayPolicyPublicModelAliasFrom(snap, model); canon != "" {
			resolved = canon
		}
	}
	return economicsSnapshot{
		rateEntry:        billing.RateForArtifactWithRouted(cfg.RateCard, routed, resolvedArtifact, resolved),
		multiplierPPM:    billing.ParseMultiplierPPM(cfg.GlobalMultiplier),
		providerShareBps: billing.ParseShareBps(cfg.ProviderShare),
		snapshotID:       snapshotID,
	}
}

// CurrentRewardsConfig returns the active live rewards configuration snapshot
// merged with billing.routed_rate_card and any active gateway_policy
// public_model_ids aliases for routed-only models.
func (s *Server) CurrentRewardsConfig() config.RewardsConfig {
	s.economicsMu.RLock()
	defer s.economicsMu.RUnlock()
	snap := s.gatewayPolicy.Load()
	_, cfg, routed, _ := s.billingStateWithRoutedSnap(snap)
	eff := billing.EffectiveRewardsConfig(cfg, routed)
	if snap != nil && len(snap.PublicModelIDs) > 0 {
		copied := make(map[string]config.RateCardEntry, len(eff.RateCard)+len(snap.PublicModelIDs))
		for k, v := range eff.RateCard {
			copied[k] = v
		}
		for pub, canon := range snap.PublicModelIDs {
			if _, exists := copied[pub]; exists {
				continue
			}
			if entry, ok := copied[canon]; ok {
				copied[pub] = entry
			}
		}
		eff.RateCard = copied
	}
	return eff
}

// rateCardServeState is what /v1/rate-card(.sig) serve: the signed feed pair
// and, for the unsigned fallback, the table it is derived from.
type rateCardServeState struct {
	feeds         AutotuneFeeds
	rewards       config.RewardsConfig
	routed        config.RoutedRateCard
	usdPerM       float64
	gatewayPolicy *GatewayPolicySnapshot
}

// rateCardServeSnapshot captures the served card in one economicsMu read
// hold (then the feed and billing locks) and releases every lock before the
// caller rate-limits or writes the response, so a slow client can never delay
// a publication. The captured byte slices are never mutated after a publish
// swaps them in.
func (s *Server) rateCardServeSnapshot() rateCardServeState {
	s.economicsMu.RLock()
	defer s.economicsMu.RUnlock()
	snap := s.gatewayPolicy.Load()
	feeds := s.autotuneFeedsSnapshot()
	rewards, routed, usdPerM := s.recommendationRateCardStateSnap(snap)
	return rateCardServeState{feeds: feeds, rewards: rewards, routed: routed, usdPerM: usdPerM, gatewayPolicy: snap}
}

// PublishEconomics publishes a reload's committed pricing table (cfg +
// snapshotID + usd peg) and, when feeds is non-nil, the served signed feeds
// in ONE economicsMu write hold, inside the SPEC-047 release publication the
// feeds observer runs. Preserves any installed routedRateCard.
func (s *Server) PublishEconomics(cfg config.RewardsConfig, snapshotID int64, usdPerMillionCredits float64, feeds *AutotuneFeeds) {
	if feeds == nil {
		s.SetBillingConfig(cfg, snapshotID, usdPerMillionCredits)
		return
	}
	s.publishAutotuneFeeds(*feeds, func() {
		s.setBillingConfigLocked(cfg, snapshotID, usdPerMillionCredits)
	})
}

// PublishEconomicsWithRouted publishes rewards, routed_rate_card, snapshotID,
// usd peg, and optional feeds in ONE economicsMu write hold.
func (s *Server) PublishEconomicsWithRouted(cfg config.RewardsConfig, routed config.RoutedRateCard, snapshotID int64, usdPerMillionCredits float64, feeds *AutotuneFeeds) {
	if feeds == nil {
		s.SetBillingConfigWithRouted(cfg, routed, snapshotID, usdPerMillionCredits)
		return
	}
	s.publishAutotuneFeeds(*feeds, func() {
		s.setBillingConfigWithRoutedLocked(cfg, routed, snapshotID, usdPerMillionCredits)
	})
}

// AppliedEconomics is the pricing state a boot or reload left in force, as
// the applied-config record reports it.
type AppliedEconomics struct {
	RateTableSHA256      string
	SignedRateCardSHA256 string
	AutotuneReleaseID    string
	BillingSnapshotID    int64
}

// AppliedEconomics reads the table and served card in force through the same
// economicsMu read hold the request and rate-card paths use.
func (s *Server) AppliedEconomics() AppliedEconomics {
	s.economicsMu.RLock()
	defer s.economicsMu.RUnlock()
	_, cfg, routed, snapshotID := s.billingStateWithRouted()
	feeds := s.autotuneFeedsSnapshot()
	out := AppliedEconomics{BillingSnapshotID: snapshotID}
	if digest, err := billing.RateTableDigest(billing.EffectiveRewardsConfig(cfg, routed)); err == nil {
		out.RateTableSHA256 = digest
	}
	if feeds.rateCardEnabled() {
		sum := sha256.Sum256(feeds.RateCardJSON)
		out.SignedRateCardSHA256 = hex.EncodeToString(sum[:])
	}
	if feeds.autotuneCandidatesEnabled() {
		out.AutotuneReleaseID = feeds.AutotuneCandidatesVerification.Version
	}
	return out
}
