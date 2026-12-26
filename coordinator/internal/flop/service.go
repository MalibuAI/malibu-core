package flop

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"
)

const (
	defaultRefreshInterval = 60 * time.Second
	defaultRefreshTimeout  = 15 * time.Second
)

// Config configures the FLOP Pioneer leaderboard poller, scorer, and store.
type Config struct {
	CatalogURL      string
	HTTPClient      *http.Client
	Resolver        HostResolver
	ResolveDNS      bool
	RefreshInterval time.Duration
	RefreshTimeout  time.Duration
	Store           Store
	// StoreUnavailable: Store stands in for a campaign database that is
	// configured but could not be reached at start. Account deletion fails
	// closed while unavailable so handles in Postgres are never reported deleted
	// against an empty in-memory fallback.
	StoreUnavailable bool
	// ReconnectStore optionally retries connecting to the campaign database
	// when StoreUnavailable is true so runtime recovery works without restart.
	ReconnectStore       func(ctx context.Context) (Store, error)
	BridgeProofSecret    string
	BillingReadDB        *sql.DB
	LiveSPEC022Providers func() map[string]bool
	Now                  func() time.Time
	OnWarning            func(msg string, err error)
}

// Service refreshes the FLOP Pioneer leaderboard strictly on a background timer
// and serves HTTP GET requests exclusively from the cached in-memory snapshot.
type Service struct {
	cfg   Config
	store Store
	now   func() time.Time

	storeMu          sync.RWMutex
	storeUnavailable bool

	mu       sync.RWMutex
	cached   *LeaderboardPayload
	cachedAt time.Time
	weights  []RoutingWeightEntry
}

// NewService constructs a FLOP Pioneer leaderboard and claim service.
func NewService(cfg Config) *Service {
	if strings.TrimSpace(cfg.CatalogURL) == "" {
		cfg.CatalogURL = DefaultCatalogURL
	}
	if cfg.RefreshInterval <= 0 {
		cfg.RefreshInterval = defaultRefreshInterval
	}
	if cfg.RefreshTimeout <= 0 {
		cfg.RefreshTimeout = defaultRefreshTimeout
	}
	if cfg.Store == nil {
		cfg.Store = NewMemoryStore()
	}
	if cfg.Now == nil {
		cfg.Now = func() time.Time { return time.Now().UTC() }
	}
	return &Service{
		cfg:              cfg,
		store:            cfg.Store,
		storeUnavailable: cfg.StoreUnavailable,
		now:              cfg.Now,
	}
}

func (s *Service) currentStore(ctx context.Context, requirePersistent bool) (Store, error) {
	s.storeMu.RLock()
	store := s.store
	unavailable := s.storeUnavailable
	s.storeMu.RUnlock()
	if !unavailable {
		return store, nil
	}
	if s.cfg.ReconnectStore != nil {
		s.storeMu.Lock()
		if !s.storeUnavailable {
			store = s.store
			s.storeMu.Unlock()
			return store, nil
		}
		reconnected, err := s.cfg.ReconnectStore(ctx)
		if err == nil && reconnected != nil {
			s.store = reconnected
			s.storeUnavailable = false
			store = reconnected
			s.storeMu.Unlock()
			return store, nil
		}
		if err != nil && s.cfg.OnWarning != nil {
			s.cfg.OnWarning("flop campaign postgres reconnect failed; keeping fail-closed fallback", err)
		}
		s.storeMu.Unlock()
	}
	if requirePersistent {
		return nil, fmt.Errorf("flop: campaign store unavailable")
	}
	return store, nil
}

// Start launches the background refresher, running an immediate initial refresh
// asynchronously so coordinator startup is never blocked by remote catalog latency.
func (s *Service) Start(ctx context.Context) {
	go func() {
		if err := s.Refresh(ctx); err != nil && s.cfg.OnWarning != nil {
			s.cfg.OnWarning("flop initial background refresh failed", err)
		}
		ticker := time.NewTicker(s.cfg.RefreshInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if err := s.Refresh(ctx); err != nil && s.cfg.OnWarning != nil {
					s.cfg.OnWarning("flop background refresh failed", err)
				}
			}
		}
	}()
}

// Refresh fetches the CC0 catalog snapshot, runs anti-wash clustering and gates,
// awards bounded daily passive Pioneer points, persists isolated campaign tables,
// and atomically publishes the new in-memory leaderboard projection.
func (s *Service) Refresh(parent context.Context) error {
	ctx, cancel := context.WithTimeout(parent, s.cfg.RefreshTimeout)
	defer cancel()

	snap, err := FetchSnapshot(ctx, s.cfg.HTTPClient, s.cfg.CatalogURL)
	if err != nil {
		return err
	}

	now := s.now().UTC()
	epochDay := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	epochDayStr := epochDay.Format("2006-01-02")

	store, _ := s.currentStore(ctx, false)
	claims, optOuts, existingDaily, historyDays, totals, err := store.LoadCampaignState(ctx, epochDay)
	if err != nil {
		return fmt.Errorf("load flop campaign state: %w", err)
	}

	miners := ParseAndClusterMiners(ctx, snap, claims, optOuts, s.cfg.Resolver, s.cfg.ResolveDNS)

	gates := make(map[string]GateResult, len(miners))
	upserts := make([]MinerUpsert, 0, len(miners))
	dailyUpdates := make([]DailySnapshotMetrics, 0, len(miners))

	for _, m := range miners {
		var dSnap *DailySnapshotMetrics
		if d, ok := existingDaily[m.PubkeyHex]; ok {
			dCopy := d
			dSnap = &dCopy
		}
		// Compute trailing daily settled average from history days when available.
		trailingAvg := 0.0
		if hDays := historyDays[m.PubkeyHex]; hDays > 0 && m.Raw.Reliability != nil {
			trailingAvg = float64(m.Raw.Reliability.Settled) / float64(hDays)
		}
		g := EvaluateHardGates(m, dSnap, trailingAvg)
		gates[m.PubkeyHex] = g

		canaryStatus := "unknown"
		canaryPassed := false
		if m.Raw.Canary != nil {
			if st := strings.TrimSpace(m.Raw.Canary.Status); st != "" {
				canaryStatus = strings.ToLower(st)
			}
			if (m.Raw.Canary.Passed != nil && *m.Raw.Canary.Passed) || canaryStatus == "ok" || canaryStatus == "passed" {
				canaryPassed = true
			}
		}

		rawJSON, _ := json.Marshal(m.Raw)
		var timeouts int64
		if m.Raw.Reliability != nil {
			timeouts = m.Raw.Reliability.Timeouts
		}
		upserts = append(upserts, MinerUpsert{
			PubkeyHex:       m.PubkeyHex,
			SS58Address:     m.SS58Address,
			Handle:          m.Handle,
			Model:           m.Model,
			IPGroupID:       m.IPGroupID,
			OrgClusterID:    m.OrgClusterID,
			BehindCDN:       m.BehindCDN,
			OptOut:          m.OptOut,
			WashStatus:      g.WashStatus,
			Ready24h:        g.Ready24h,
			Live7d:          g.Live7d,
			SettledCount:    g.SettledCount,
			TimeoutsCount:   timeouts,
			GNTotal:         g.GNTotal,
			PaidFLOP:        g.PaidFLOP,
			CapGflopsPerSec: g.CapGflopsPerS,
			TotalStakeFLOP:  g.StakeFLOP,
			CanaryStatus:    canaryStatus,
			SnapshotJSON:    rawJSON,
		})

		curDaily := existingDaily[m.PubkeyHex]
		curDaily.PubkeyHex = m.PubkeyHex
		curDaily.EpochDay = epochDay
		curDaily.PollCount++
		if g.Ready24h >= minReady24h {
			curDaily.ReadyPollCount++
		}
		if canaryPassed {
			curDaily.CanaryPassedCount++
		}
		if g.WashFlagged {
			curDaily.AnomalyFlags = appendUniqueFlag(curDaily.AnomalyFlags, "wash_flagged")
		}
		dailyUpdates = append(dailyUpdates, curDaily)
	}

	dailyPassive := AllocateDailyPassiveMicro(miners, gates, historyDays, totals, now)
	var newLedger []LedgerEntry
	for _, m := range miners {
		award := dailyPassive[m.PubkeyHex]
		if award <= 0 {
			continue
		}
		if totals.PassiveTodayByPubkey[m.PubkeyHex] > 0 {
			// Daily passive entry already recorded for today's epoch_day.
			continue
		}
		status := StatusUnclaimed
		if m.Claimed {
			status = StatusClaimed
		}
		idempKey := fmt.Sprintf("passive:%s:%s", epochDayStr, m.PubkeyHex)
		newLedger = append(newLedger, LedgerEntry{
			PubkeyHex:      m.PubkeyHex,
			EpochDay:       epochDay,
			Track:          TrackPassivePioneer,
			PointsMicro:    award,
			IdempotencyKey: idempKey,
			SourceRef:      "snapshot:" + epochDayStr,
			Status:         status,
			PolicyVersion:  DefaultPolicyVersion,
		})
		totals.PassiveByPubkey[m.PubkeyHex] += award
		if totals.DailyByPubkey[m.PubkeyHex] == nil {
			totals.DailyByPubkey[m.PubkeyHex] = make(map[string]int64)
		}
		totals.DailyByPubkey[m.PubkeyHex][epochDayStr] += award
	}

	prevRanks := s.previousRankMap()
	staleAfter := now.Add(s.cfg.RefreshInterval)
	payload := BuildLeaderboardPayload(miners, gates, totals, prevRanks, now, staleAfter)

	weights := make([]RoutingWeightEntry, 0, len(miners))
	for _, m := range miners {
		g := gates[m.PubkeyHex]
		switch {
		case m.OptOut:
			weights = append(weights, RoutingWeightEntry{
				SS58Address: m.SS58Address,
				PubkeyHex:   m.PubkeyHex,
				Weight:      0.0,
				Excluded:    true,
				Reason:      "opted_out",
				Claimed:     m.Claimed,
				WashStatus:  g.WashStatus,
				OptOut:      true,
			})
		case g.WashFlagged:
			weights = append(weights, RoutingWeightEntry{
				SS58Address: m.SS58Address,
				PubkeyHex:   m.PubkeyHex,
				Weight:      0.0,
				Excluded:    true,
				Reason:      "wash_flagged",
				Claimed:     m.Claimed,
				WashStatus:  g.WashStatus,
			})
		case !g.Eligible:
			weights = append(weights, RoutingWeightEntry{
				SS58Address: m.SS58Address,
				PubkeyHex:   m.PubkeyHex,
				Weight:      0.0,
				Excluded:    true,
				Reason:      strings.Join(g.Reasons, ","),
				Claimed:     m.Claimed,
				WashStatus:  g.WashStatus,
			})
		case m.Claimed && m.ClusterSize <= 1 && !m.BehindCDN:
			weights = append(weights, RoutingWeightEntry{
				SS58Address: m.SS58Address,
				PubkeyHex:   m.PubkeyHex,
				Weight:      2.0,
				Excluded:    false,
				Claimed:     true,
				WashStatus:  WashClean,
			})
		default:
			weights = append(weights, RoutingWeightEntry{
				SS58Address: m.SS58Address,
				PubkeyHex:   m.PubkeyHex,
				Weight:      1.0,
				Excluded:    false,
				Claimed:     m.Claimed,
				WashStatus:  WashClean,
			})
		}
	}

	if err := store.PersistRefresh(ctx, upserts, dailyUpdates, newLedger, payload, now); err != nil {
		return fmt.Errorf("persist flop refresh: %w", err)
	}

	s.mu.Lock()
	s.cached = payload
	s.cachedAt = now
	s.weights = weights
	s.mu.Unlock()
	return nil
}

func (s *Service) previousRankMap() map[string]int {
	s.mu.RLock()
	prev := s.cached
	s.mu.RUnlock()
	out := make(map[string]int)
	if prev == nil {
		return out
	}
	// Map by ss58_address decoded or lookup; BuildLeaderboardPayload maps pubkeyHex via ss58.
	// Store by pubkeyHex using ss58.DecodeSS58? Better: keep a helper or decode.
	for _, r := range prev.Miners {
		if r.SS58Address != "" {
			if _, pub, err := decodeSS58Cached(r.SS58Address); err == nil {
				out[pub] = r.Rank
			}
		}
	}
	return out
}

// Snapshot returns the latest background-computed LeaderboardPayload without
// touching any database on the HTTP GET request path.
func (s *Service) Snapshot() (*LeaderboardPayload, error) {
	s.mu.RLock()
	out := s.cached
	s.mu.RUnlock()
	if out == nil {
		return nil, ErrNotReady
	}
	return out, nil
}

// SnapshotForStats adapts Snapshot for stats.Mux.WithFlopLeaderboard.
// Strictly reads the in-memory cached snapshot (zero DB I/O on HTTP GET).
func (s *Service) SnapshotForStats(_ context.Context) (any, time.Time, error) {
	payload, err := s.Snapshot()
	if err != nil {
		return nil, time.Time{}, err
	}
	genAt, err := time.Parse(time.RFC3339, payload.GeneratedAt)
	if err != nil {
		genAt = s.now().UTC()
	}
	return payload, genAt, nil
}

// RoutingWeights returns the cached per-miner routing weight table.
func (s *Service) RoutingWeights() RoutingWeightsResponse {
	s.mu.RLock()
	defer s.mu.RUnlock()
	weights := make([]RoutingWeightEntry, len(s.weights))
	copy(weights, s.weights)
	genAt := s.cachedAt
	if genAt.IsZero() {
		genAt = s.now().UTC()
	}
	return RoutingWeightsResponse{
		GeneratedAt: genAt.Format(time.RFC3339),
		Weights:     weights,
	}
}

func appendUniqueFlag(flags []string, flag string) []string {
	for _, f := range flags {
		if f == flag {
			return flags
		}
	}
	return append(flags, flag)
}
