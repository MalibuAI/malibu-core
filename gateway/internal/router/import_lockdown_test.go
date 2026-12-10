package router

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/storage"
	"github.com/augstar/macprovider-gateway/internal/storage/sqlite"
)

// TestImportLockdownOverridesOpenConfig: a database seeded by -import-db
// (sqlite.LockDownImportedDB) must close the gateway even when the measured
// config has every switch open and the imported database had its own open
// kill switch, because loadRuntimeKillSwitch lets the stored state win.
func TestImportLockdownOverridesOpenConfig(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "gateway.db")
	seed, err := sqlite.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	// Production-like: an explicitly open runtime kill switch.
	if err := seed.SetKillSwitch(ctx, storage.KillSwitchState{UpdatedAt: time.Now().Add(-time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if err := seed.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := sqlite.LockDownImportedDB(ctx, path, time.Now()); err != nil {
		t.Fatal(err)
	}

	store, err := sqlite.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	cfg := config.Default()
	cfg.KillSwitch = config.KillSwitchConfig{}
	srv := New(cfg, store, nil)
	srv.mu.Lock()
	got := srv.cfg.KillSwitch
	srv.mu.Unlock()
	if !got.AllPublicAPI || !got.DemoOnly || !got.InstantSignupOff {
		t.Fatalf("imported lockdown not applied: %+v", got)
	}
}
