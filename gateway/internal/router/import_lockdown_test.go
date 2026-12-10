package router

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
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
	// Production-like: an explicitly open runtime kill switch, and a
	// capacity tier of 3 whose cooldown has long passed (the state from
	// which /admin/capacity-tier/evaluate would lift all_public_api).
	if err := seed.SetKillSwitch(ctx, storage.KillSwitchState{UpdatedAt: time.Now().Add(-time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if err := seed.SetCapacityTier(ctx, storage.CapacityTier{Tier: 3, Signals: "monthly_cost", UpdatedAt: time.Now().Add(-30 * 24 * time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if err := seed.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := sqlite.LockDownImportedDB(ctx, path, time.Now().Add(-30*24*time.Hour), sqlite.ImportRecord{SHA256: strings.Repeat("ab", 32)}); err != nil {
		t.Fatal(err)
	}

	store, err := sqlite.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	cfg := config.Default()
	cfg.KillSwitch = config.KillSwitchConfig{}
	cfg.Coordinator.OperatorKey = "operator-key"
	srv := New(cfg, store, nil)
	srv.mu.Lock()
	got := srv.cfg.KillSwitch
	srv.mu.Unlock()
	if !got.AllPublicAPI || !got.DemoOnly || !got.InstantSignupOff {
		t.Fatalf("imported lockdown not applied: %+v", got)
	}

	// The automatic lift path (tier-3 de-escalation) is neutralised: the
	// import capped production's tier 3 at 2, and evaluate de-escalating
	// from 2 (cooldown long passed, no signal firing) does not lift it.
	req := httptest.NewRequest(http.MethodPost, "/admin/capacity-tier/evaluate", nil)
	req.Header.Set("Authorization", "Bearer operator-key")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"new_tier":1,"previous_tier":2`) {
		t.Fatalf("evaluate status=%d body=%s", rec.Code, rec.Body.String())
	}
	srv.mu.Lock()
	got = srv.cfg.KillSwitch
	srv.mu.Unlock()
	state, err := store.GetKillSwitch(ctx)
	if err != nil || !got.AllPublicAPI || !state.AllPublicAPI || !state.DemoOnly || !state.InstantSignupOff {
		t.Fatalf("evaluate lifted the lockdown: runtime=%+v stored=%+v err=%v", got, state, err)
	}
}
