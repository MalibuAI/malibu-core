package router

import (
	"context"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/storage"
	"github.com/augstar/macprovider-gateway/internal/storage/sqlite"
)

// capacityTierCountingStore counts capacity tier reads on a handle.
type capacityTierCountingStore struct {
	*sqlite.Store
	tierReads atomic.Int64
}

func (c *capacityTierCountingStore) GetCapacityTier(ctx context.Context) (storage.CapacityTier, error) {
	c.tierReads.Add(1)
	return c.Store.GetCapacityTier(ctx)
}

// The daily token limit reads the capacity tier through the read-only
// handle, never through the single writer connection, and still sees a
// tier the writer just set.
func TestEffectiveAccountDailyQuotaReadsCapacityTierFromReadOnlyHandle(t *testing.T) {
	ctx := context.Background()
	cfg := config.Default()
	cfg.Storage.DBPath = filepath.Join(t.TempDir(), "gateway.db")
	writer, err := sqlite.Open(ctx, cfg.Storage.DBPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = writer.Close() })
	readOnly, err := sqlite.OpenReadOnly(ctx, cfg.Storage.DBPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = readOnly.Close() })

	w := &capacityTierCountingStore{Store: writer}
	ro := &capacityTierCountingStore{Store: readOnly}
	s := New(cfg, w, fakeOAuth{}, WithNow(fixedNow), WithReadStore(ro))
	w.tierReads.Store(0)
	ro.tierReads.Store(0)

	base := s.policy().Quotas.AccountDailyTokens
	if base < 2 {
		t.Fatalf("default account daily quota %d too small for this test", base)
	}
	if got := s.effectiveAccountDailyQuota(ctx); got != base {
		t.Fatalf("tier 0 quota = %d, want %d", got, base)
	}
	if err := writer.SetCapacityTier(ctx, storage.CapacityTier{Tier: 2, Signals: "test", UpdatedAt: fixedNow()}); err != nil {
		t.Fatal(err)
	}
	if got := s.effectiveAccountDailyQuota(ctx); got != base/2 {
		t.Fatalf("tier 2 quota = %d, want %d", got, base/2)
	}
	if n := ro.tierReads.Load(); n != 2 {
		t.Fatalf("read-only handle served %d capacity tier reads, want 2", n)
	}
	if n := w.tierReads.Load(); n != 0 {
		t.Fatalf("writer connection served %d capacity tier reads, want 0", n)
	}
}
