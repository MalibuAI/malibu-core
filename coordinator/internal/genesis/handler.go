package genesis

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/billing"
)

const (
	defaultRefreshInterval = 20 * time.Second
	// Service.Start runs refreshes sequentially on a single goroutine (never
	// overlapping), so a 60s timeout safely bounds cold/multi-hour bootstraps
	// without causing concurrent refreshes; warm ticks complete in ~10-50ms.
	defaultRefreshTimeout = 60 * time.Second
)

// ErrNotReady is returned before the first background refresh completes.
var ErrNotReady = errors.New("genesis leaderboard snapshot not ready")

// Service refreshes the Season 1 Genesis leaderboard strictly on a background
// timer and serves HTTP requests exclusively from the cached in-memory snapshot
// (zero DB reads or slot writes on the HTTP GET path, honoring SPEC-017 C3 / §7.2.5
// and preventing caller request cancellations from truncating cached results).
type Service struct {
	cfg         Config
	creditCache *billing.GenesisPaidCreditsCache

	mu       sync.RWMutex
	cached   *LeaderboardPayload
	cachedAt time.Time
}

// NewService constructs a background-refreshed Season 1 Genesis leaderboard service.
func NewService(cfg Config) *Service {
	if cfg.RefreshInterval <= 0 {
		cfg.RefreshInterval = defaultRefreshInterval
	}
	if cfg.Now == nil {
		cfg.Now = func() time.Time { return time.Now().UTC() }
	}
	return &Service{
		cfg:         cfg,
		creditCache: billing.NewGenesisPaidCreditsCache(),
	}
}

// Start launches the background refresher, running an immediate initial refresh
// asynchronously so coordinator startup is never blocked by slow DBs, then
// refreshing on a background ticker until ctx is cancelled.
func (s *Service) Start(ctx context.Context) {
	go func() {
		if err := s.Refresh(ctx); err != nil && s.cfg.OnWarning != nil {
			s.cfg.OnWarning("genesis initial background refresh failed", err)
		}
		ticker := time.NewTicker(s.cfg.RefreshInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if err := s.Refresh(ctx); err != nil && s.cfg.OnWarning != nil {
					s.cfg.OnWarning("genesis background refresh failed", err)
				}
			}
		}
	}()
}

// Refresh computes a fresh snapshot under a bounded background timeout and
// atomically publishes it. Failed or cancelled refreshes preserve the prior
// snapshot without publishing partial data.
func (s *Service) Refresh(parent context.Context) error {
	refreshCtx, cancel := context.WithTimeout(parent, defaultRefreshTimeout)
	defer cancel()

	fresh, ranked, now, err := computeWithSnapshots(refreshCtx, s.cfg, s.creditCache)
	if err != nil {
		return err
	}
	if s.cfg.SlotWriteDB != nil {
		if err := RecordHourlySnapshot(refreshCtx, s.cfg.SlotWriteDB, now, ranked); err != nil && s.cfg.OnWarning != nil {
			s.cfg.OnWarning("genesis hourly snapshot record failed", err)
		}
	}
	s.mu.Lock()
	s.cached = fresh
	s.cachedAt = now
	s.mu.Unlock()
	return nil
}

// Snapshot returns the latest background-computed LeaderboardPayload without
// touching any database on the caller's request path.
func (s *Service) Snapshot() (*LeaderboardPayload, error) {
	s.mu.RLock()
	out := s.cached
	s.mu.RUnlock()
	if out == nil {
		return nil, ErrNotReady
	}
	return out, nil
}

// SnapshotForStats adapts Snapshot for stats.Mux.WithGenesisLeaderboard.
// Strictly reads the in-memory cached snapshot (zero DB I/O on HTTP GET).
func (s *Service) SnapshotForStats(_ context.Context) (any, time.Time, error) {
	payload, err := s.Snapshot()
	if err != nil {
		return nil, time.Time{}, err
	}
	genAt, ok := parseFlexTime(payload.GeneratedAt)
	if !ok {
		genAt = s.cfg.Now()
	}
	return payload, genAt, nil
}
