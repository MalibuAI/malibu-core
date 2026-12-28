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
	CatalogURL            string
	DirectoryURL          string
	FlopMeshMinersURL     string
	FlopMeshNetworkMapURL string
	HTTPClient            *http.Client
	Resolver              HostResolver
	ResolveDNS            bool
	RefreshInterval       time.Duration
	RefreshTimeout        time.Duration
	MaxFallbackAge        time.Duration
	MaxSybilFallbackAge   time.Duration
	ScoringPolicy         *ScoringPolicy
	Store                 Store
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

	// Lock order: refreshMu -> projMu -> mu.
	mu                       sync.RWMutex
	refreshMu                sync.Mutex
	projMu                   sync.Mutex
	cached                   *LeaderboardPayload
	cachedAt                 time.Time
	writeGen                 uint64
	lastMinerCommitSeq       map[string]uint64
	weights                  []RoutingWeightEntry
	lastGoodFirstset         *CatalogSnapshot
	lastGoodFirstsetAt       time.Time
	lastGoodDirectory        *DirectorySnapshot
	lastGoodDirectoryAt      time.Time
	lastGoodFlopMesh         *FlopMeshMinersSnapshot
	lastGoodFlopMeshAt       time.Time
	lastGoodNetworkMap       *FlopMeshNetworkMap
	lastGoodNetworkMapAt     time.Time
	lastSybilExclusions      SybilExclusionSet
	skipURLValidationForTest bool
}

// NewService constructs a FLOP Pioneer leaderboard and claim service.
func NewService(cfg Config) *Service {
	rawCatalog := strings.TrimSpace(cfg.CatalogURL)
	if rawCatalog == "" {
		cfg.CatalogURL = DefaultCatalogURL
	}
	// When all secondary URLs are unset and CatalogURL is empty or the default Firstset URL,
	// enable all 4 public feeds. Custom test CatalogURLs stay isolated unless secondary URLs
	// are explicitly provided.
	if rawCatalog == "" || rawCatalog == DefaultCatalogURL {
		if strings.TrimSpace(cfg.DirectoryURL) == "" {
			cfg.DirectoryURL = DefaultDirectoryURL
		}
		if strings.TrimSpace(cfg.FlopMeshMinersURL) == "" {
			cfg.FlopMeshMinersURL = DefaultFlopMeshMinersURL
		}
		if strings.TrimSpace(cfg.FlopMeshNetworkMapURL) == "" {
			cfg.FlopMeshNetworkMapURL = DefaultFlopMeshNetworkMapURL
		}
	}
	if cfg.RefreshInterval <= 0 {
		cfg.RefreshInterval = defaultRefreshInterval
	}
	if cfg.RefreshTimeout <= 0 {
		cfg.RefreshTimeout = defaultRefreshTimeout
	}
	if cfg.MaxFallbackAge <= 0 {
		cfg.MaxFallbackAge = DefaultMaxFallbackAge
	}
	if cfg.MaxSybilFallbackAge <= 0 {
		cfg.MaxSybilFallbackAge = DefaultMaxSybilFallbackAge
	}
	if cfg.ScoringPolicy == nil {
		p := DefaultScoringPolicy()
		cfg.ScoringPolicy = &p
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

		lastMinerCommitSeq: make(map[string]uint64),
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

func (s *Service) fetchAllSources(ctx context.Context, now time.Time) (CatalogSnapshot, map[string]MinerEnrichment, SybilExclusionSet, bool, []SourceCoverage, error) {
	s.mu.RLock()
	prevFS, prevFSAt := s.lastGoodFirstset, s.lastGoodFirstsetAt
	prevDir, prevDirAt := s.lastGoodDirectory, s.lastGoodDirectoryAt
	prevMesh, prevMeshAt := s.lastGoodFlopMesh, s.lastGoodFlopMeshAt
	prevNet, prevNetAt := s.lastGoodNetworkMap, s.lastGoodNetworkMapAt
	prevSybil := s.lastSybilExclusions
	s.mu.RUnlock()

	maxAge := s.cfg.MaxFallbackAge
	maxSybilAge := s.cfg.MaxSybilFallbackAge
	fallbackValid := func(ts time.Time, limit time.Duration) bool {
		if ts.IsZero() {
			return false
		}
		age := now.Sub(ts)
		return age >= 0 && age <= limit
	}

	var (
		wg       sync.WaitGroup
		fsSnap   *CatalogSnapshot
		dirSnap  *DirectorySnapshot
		meshSnap *FlopMeshMinersSnapshot
		netSnap  *FlopMeshNetworkMap

		fsCov, dirCov, meshCov, netCov SourceCoverage
		fsErr, dirErr, meshErr, netErr error
		configuredCount, failedCount   int
		fsConfigured, netMapConfigured bool
	)

	enforcePublic := !s.skipURLValidationForTest

	if url := strings.TrimSpace(s.cfg.CatalogURL); url != "" {
		configuredCount++
		fsConfigured = true
		wg.Add(1)
		go func() {
			defer wg.Done()
			var fetched CatalogSnapshot
			err := fetchJSON(ctx, s.cfg.HTTPClient, url, &fetched, enforcePublic)
			if err != nil {
				fsErr = err
				fsCov = SourceCoverage{Name: "firstset", OK: false, Error: sanitizeSourceErr(err)}
				if prevFS != nil {
					if fallbackValid(prevFSAt, maxAge) {
						fsSnap = prevFS
						fsCov.Fallback = true
						fsCov.Count = len(prevFS.Miners)
						fsCov.UpdatedAt = prevFS.GeneratedAt
					} else {
						fsCov.Error = "fallback_expired"
					}
				}
				return
			}
			cp := fetched
			fsSnap = &cp
			fsCov = SourceCoverage{Name: "firstset", OK: true, Count: len(cp.Miners), UpdatedAt: cp.GeneratedAt}
		}()
	}

	if url := strings.TrimSpace(s.cfg.DirectoryURL); url != "" {
		configuredCount++
		wg.Add(1)
		go func() {
			defer wg.Done()
			var fetched DirectorySnapshot
			err := fetchJSON(ctx, s.cfg.HTTPClient, url, &fetched, enforcePublic)
			if err != nil {
				dirErr = err
				dirCov = SourceCoverage{Name: "directory", OK: false, Error: sanitizeSourceErr(err)}
				if prevDir != nil {
					if fallbackValid(prevDirAt, maxAge) {
						dirSnap = prevDir
						dirCov.Fallback = true
						dirCov.Count = len(prevDir.Miners)
						dirCov.UpdatedAt = prevDir.UpdatedAt
					} else {
						dirCov.Error = "fallback_expired"
					}
				}
				return
			}
			cp := fetched
			dirSnap = &cp
			dirCov = SourceCoverage{Name: "directory", OK: true, Count: len(cp.Miners), UpdatedAt: cp.UpdatedAt}
		}()
	}

	if url := strings.TrimSpace(s.cfg.FlopMeshMinersURL); url != "" {
		configuredCount++
		wg.Add(1)
		go func() {
			defer wg.Done()
			var fetched FlopMeshMinersSnapshot
			err := fetchJSON(ctx, s.cfg.HTTPClient, url, &fetched, enforcePublic)
			if err != nil {
				meshErr = err
				meshCov = SourceCoverage{Name: "flopmesh_miners", OK: false, Error: sanitizeSourceErr(err)}
				if prevMesh != nil {
					if fallbackValid(prevMeshAt, maxAge) {
						meshSnap = prevMesh
						meshCov.Fallback = true
						meshCov.Count = len(prevMesh.Data)
						meshCov.UpdatedAt = prevMesh.UpdatedAt
					} else {
						meshCov.Error = "fallback_expired"
					}
				}
				return
			}
			cp := fetched
			meshSnap = &cp
			meshCov = SourceCoverage{Name: "flopmesh_miners", OK: true, Count: len(cp.Data), UpdatedAt: cp.UpdatedAt}
		}()
	}

	if url := strings.TrimSpace(s.cfg.FlopMeshNetworkMapURL); url != "" {
		configuredCount++
		netMapConfigured = true
		wg.Add(1)
		go func() {
			defer wg.Done()
			var fetched FlopMeshNetworkMap
			err := fetchJSON(ctx, s.cfg.HTTPClient, url, &fetched, enforcePublic)
			if err == nil {
				err = validateNetworkMapPayload(fetched)
			}
			if err != nil {
				netErr = err
				netCov = SourceCoverage{Name: "flopmesh_network_map", OK: false, Error: sanitizeSourceErr(err)}
				if prevNet != nil {
					if fallbackValid(prevNetAt, maxSybilAge) {
						netSnap = prevNet
						netCov.Fallback = true
						netCov.Count = len(prevNet.ExcludedSybilOperators)
						netCov.UpdatedAt = prevNet.UpdatedAt
					} else {
						netCov.Error = "fallback_expired"
					}
				}
				return
			}
			cp := fetched
			netSnap = &cp
			netCov = SourceCoverage{Name: "flopmesh_network_map", OK: true, Count: len(cp.ExcludedSybilOperators), UpdatedAt: cp.UpdatedAt}
		}()
	}

	wg.Wait()

	var sources []SourceCoverage
	if fsCov.Name != "" {
		sources = append(sources, fsCov)
		if fsErr != nil {
			failedCount++
		}
	}
	if dirCov.Name != "" {
		sources = append(sources, dirCov)
		if dirErr != nil {
			failedCount++
		}
	}
	if meshCov.Name != "" {
		sources = append(sources, meshCov)
		if meshErr != nil {
			failedCount++
		}
	}
	if netCov.Name != "" {
		sources = append(sources, netCov)
		if netErr != nil {
			failedCount++
		}
	}

	s.mu.Lock()
	if fsErr == nil && fsSnap != nil {
		s.lastGoodFirstset = fsSnap
		s.lastGoodFirstsetAt = now
	}
	if dirErr == nil && dirSnap != nil {
		s.lastGoodDirectory = dirSnap
		s.lastGoodDirectoryAt = now
	}
	if meshErr == nil && meshSnap != nil {
		s.lastGoodFlopMesh = meshSnap
		s.lastGoodFlopMeshAt = now
	}
	if netErr == nil && netSnap != nil {
		s.lastGoodNetworkMap = netSnap
		s.lastGoodNetworkMapAt = now
	}
	sybilUnavailable := netMapConfigured && netSnap == nil
	fsStaleOrMissing := fsConfigured && (fsSnap == nil || fsErr != nil)
	pausePassiveAccrual := sybilUnavailable || fsStaleOrMissing
	var sybil SybilExclusionSet
	if sybilUnavailable {
		// Retain prior exclusions during an outage so previously flagged Sybils are
		// never un-flagged on the display board, while callers pause passive awards.
		if len(prevSybil.Pubkeys) > 0 {
			sybil = prevSybil
		} else {
			sybil = SybilExclusionSet{Pubkeys: make(map[string]string)}
		}
	} else {
		sybil = BuildSybilExclusionSet(netSnap)
		if netErr == nil && netSnap != nil {
			s.lastSybilExclusions = sybil
		}
	}
	s.mu.Unlock()

	if s.cfg.OnWarning != nil {
		for _, pair := range []struct {
			name string
			err  error
		}{
			{"firstset", fsErr},
			{"directory", dirErr},
			{"flopmesh_miners", meshErr},
			{"flopmesh_network_map", netErr},
		} {
			if pair.err != nil {
				s.cfg.OnWarning("flop source fetch failed: "+pair.name, pair.err)
			}
		}
		if pausePassiveAccrual {
			s.cfg.OnWarning("flop passive accrual paused: primary firstset or sybil feed unavailable/stale", nil)
		}
	}

	// If the primary Firstset source is configured and has neither a fresh fetch nor
	// a non-expired fallback, fail Refresh so we never overwrite a healthy cached
	// leaderboard (or persist degraded daily rows) from secondary feeds alone.
	if fsConfigured && fsSnap == nil {
		return CatalogSnapshot{}, nil, sybil, pausePassiveAccrual, sources, fmt.Errorf("primary firstset catalog unavailable with no valid fallback")
	}
	merged, enrichment := MergeCatalogSources(fsSnap, dirSnap, meshSnap)
	if configuredCount > 0 && failedCount == configuredCount && len(merged.Miners) == 0 {
		return CatalogSnapshot{}, nil, sybil, pausePassiveAccrual, sources, fmt.Errorf("all %d flop sources failed with no fallback snapshot", configuredCount)
	}
	return merged, enrichment, sybil, pausePassiveAccrual, sources, nil
}

func sanitizeSourceErr(err error) string {
	if err == nil {
		return ""
	}
	msg := err.Error()
	switch {
	case strings.Contains(msg, "HTTP "):
		return msg
	case strings.Contains(msg, "exceeds "):
		return "response_too_large"
	case strings.Contains(msg, "decode JSON"):
		return "decode_failed"
	case strings.Contains(msg, "network-map ok=false") || strings.Contains(msg, "network-map empty"):
		return "invalid_sybil_feed"
	case strings.Contains(msg, "invalid URL"):
		return "invalid_url"
	default:
		return "fetch_failed"
	}
}

// Refresh fetches all configured FLOP catalog/directory/fleet/Sybil sources with graceful
// per-source fallback, runs anti-wash clustering and gates, awards bounded daily passive
// Pioneer points, persists isolated campaign tables, and atomically publishes the new
// in-memory leaderboard projection.
func (s *Service) Refresh(parent context.Context) error {
	s.refreshMu.Lock()
	defer s.refreshMu.Unlock()

	ctx, cancel := context.WithTimeout(parent, s.cfg.RefreshTimeout)
	defer cancel()

	now := s.now().UTC()
	snap, enrichment, sybil, pausePassiveAccrual, sources, err := s.fetchAllSources(ctx, now)
	if err != nil {
		return err
	}

	epochDay := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	epochDayStr := epochDay.Format("2006-01-02")

	s.mu.RLock()
	genBefore := s.writeGen
	s.mu.RUnlock()

	store, _ := s.currentStore(ctx, false)
	claims, optOuts, existingDaily, historyDays, totals, err := store.LoadCampaignState(ctx, epochDay)
	if err != nil {
		return fmt.Errorf("load flop campaign state: %w", err)
	}

	miners := ParseAndClusterMiners(ctx, snap, claims, optOuts, s.cfg.Resolver, s.cfg.ResolveDNS)
	ApplyEnrichmentAndSybil(miners, enrichment, sybil)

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
		g := EvaluateHardGatesWithPolicy(m, dSnap, trailingAvg, *s.cfg.ScoringPolicy)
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
		if g.Ready24h >= s.cfg.ScoringPolicy.MinReady24h {
			curDaily.ReadyPollCount++
		}
		if canaryPassed {
			curDaily.CanaryPassedCount++
		}
		if g.InternalWashFlagged {
			// Persist only internal wash anomalies so an unauthenticated external Sybil
			// listing cannot poison daily AnomalyFlags into an internal routing blackhole.
			curDaily.AnomalyFlags = appendUniqueFlag(curDaily.AnomalyFlags, "wash_flagged")
		}
		dailyUpdates = append(dailyUpdates, curDaily)
	}

	var newLedger []LedgerEntry
	// Pause passive point accrual whenever the configured Sybil feed or primary Firstset
	// feed is unavailable (no fresh fetch and no non-expired fallback), while keeping the
	// display board live and avoiding budget skew across partial cohorts.
	if !pausePassiveAccrual {
		dailyPassive := AllocateDailyPassiveMicro(miners, gates, historyDays, totals, now)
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
			policyVer := DefaultPolicyVersion
			if s.cfg.ScoringPolicy != nil && s.cfg.ScoringPolicy.Version != "" {
				policyVer = s.cfg.ScoringPolicy.Version
			}
			newLedger = append(newLedger, LedgerEntry{
				PubkeyHex:      m.PubkeyHex,
				EpochDay:       epochDay,
				Track:          TrackPassivePioneer,
				PointsMicro:    award,
				IdempotencyKey: idempKey,
				SourceRef:      "snapshot:" + epochDayStr,
				Status:         status,
				PolicyVersion:  policyVer,
			})
			totals.PassiveByPubkey[m.PubkeyHex] += award
			if totals.DailyByPubkey[m.PubkeyHex] == nil {
				totals.DailyByPubkey[m.PubkeyHex] = make(map[string]int64)
			}
			totals.DailyByPubkey[m.PubkeyHex][epochDayStr] += award
		}
	}

	prevRanks := s.previousRankMap()
	staleAfter := now.Add(s.cfg.RefreshInterval)
	payload := BuildLeaderboardPayloadWithPolicy(miners, gates, totals, prevRanks, now, staleAfter, *s.cfg.ScoringPolicy)
	payload.Sources = sources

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
		case g.InternalWashFlagged:
			// Internal Firstset/burst-wash flags always hard-exclude from routing, even if
			// also listed by the external Sybil feed.
			weights = append(weights, RoutingWeightEntry{
				SS58Address: m.SS58Address,
				PubkeyHex:   m.PubkeyHex,
				Weight:      0.0,
				Excluded:    true,
				Reason:      "wash_flagged",
				Claimed:     m.Claimed,
				WashStatus:  g.WashStatus,
			})
		case g.SybilExcluded:
			// Unauthenticated third-party Sybil feed hits exclude from leaderboard and
			// passive points, but keep default 1.0 weight (never the 2.0 claimed boost) so
			// an external feed cannot unilaterally blackhole internal routing.
			weights = append(weights, RoutingWeightEntry{
				SS58Address: m.SS58Address,
				PubkeyHex:   m.PubkeyHex,
				Weight:      1.0,
				Excluded:    false,
				Reason:      "external_sybil_uncorroborated",
				Claimed:     m.Claimed,
				WashStatus:  g.WashStatus,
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

	s.projMu.Lock()
	s.mu.Lock()
	for addr := range s.lastMinerCommitSeq {
		if _, mPub, err := decodeSS58Cached(addr); err == nil && optOuts[mPub] {
			delete(s.lastMinerCommitSeq, addr)
		}
	}
	var prevBySS58 map[string]LeaderboardMiner
	if s.cached != nil && s.writeGen > genBefore {
		prevBySS58 = make(map[string]LeaderboardMiner, len(s.cached.Miners))
		for _, pm := range s.cached.Miners {
			prevBySS58[pm.SS58Address] = pm
		}
	}
	carried, ptsCarried := false, false
	for i := range payload.Miners {
		row := &payload.Miners[i]
		_, mPub, decErr := decodeSS58Cached(row.SS58Address)
		if decErr == nil && optOuts[mPub] {
			continue
		}
		seq := totals.CommitSeqByPub[mPub]
		pm, ok := prevBySS58[row.SS58Address]
		if ok && s.lastMinerCommitSeq[row.SS58Address] > seq {
			row.ActiveBridge = pm.ActiveBridge || row.ActiveMicro > 0
			row.RoutedCount, row.RoutedGN, carried = pm.RoutedCount, pm.RoutedGN, true
		} else {
			s.lastMinerCommitSeq[row.SS58Address] = seq
		}
		if ok && pm.ActiveMicro > row.ActiveMicro {
			row.ActiveMicro, row.ActivePoints = pm.ActiveMicro, pm.ActivePoints
			row.TotalMicro = row.PassiveMicro + row.ActiveMicro
			row.TotalPoints = microToPoints(row.TotalMicro)
			row.ActiveTier, row.ActiveMultiplier, row.ActiveBridge = pm.ActiveTier, pm.ActiveMultiplier, true
			carried, ptsCarried = true, true
		}
	}
	if ptsCarried {
		var sA, sT float64
		for _, m := range payload.Miners {
			sA, sT = sA+m.ActivePoints, sT+m.TotalPoints
		}
		payload.Summary.TotalActivePoints, payload.Summary.TotalPoints = round6(sA), round6(sT)
	}
	if carried {
		payload.Summary.ActiveNativeMiners, payload.Summary.ActiveBridgeMiners = recountActiveMiners(payload.Miners)
		payload.ActiveBridgeCount = payload.Summary.ActiveBridgeMiners
	}
	s.cached = payload
	s.cachedAt = now
	s.weights = weights
	s.mu.Unlock()
	if carried {
		if err := store.UpdateLeaderboardProjection(ctx, payload, now); err != nil && s.cfg.OnWarning != nil {
			s.cfg.OnWarning("flop refresh leaderboard projection update failed", err)
		}
	}
	s.projMu.Unlock()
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
