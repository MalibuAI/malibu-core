package router

import (
	"context"
	"database/sql"
	"errors"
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
	if !got.AllPublicAPI || !got.DemoOnly || !got.InstantSignupOff || !got.SellerMarketplaceOff {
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

// killSwitchLoadStore injects GetKillSwitch and HasImportRecord results.
type killSwitchLoadStore struct {
	*sqlite.Store
	state    storage.KillSwitchState
	ksErr    error
	imported bool
	recErr   error
	recCalls int
}

func (s *killSwitchLoadStore) GetKillSwitch(context.Context) (storage.KillSwitchState, error) {
	return s.state, s.ksErr
}

func (s *killSwitchLoadStore) HasImportRecord(context.Context) (bool, error) {
	s.recCalls++
	return s.imported, s.recErr
}

func openKillSwitchTestStore(t *testing.T) *sqlite.Store {
	t.Helper()
	store, err := sqlite.Open(context.Background(), filepath.Join(t.TempDir(), "gateway.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func loadedKillSwitch(t *testing.T, store Store, cfgKS config.KillSwitchConfig) config.KillSwitchConfig {
	t.Helper()
	cfg := config.Default()
	cfg.KillSwitch = cfgKS
	srv := New(cfg, store, nil)
	srv.mu.Lock()
	defer srv.mu.Unlock()
	return srv.cfg.KillSwitch
}

// TestLoadRuntimeKillSwitchFailClosedOnImportedDB: an unreadable runtime
// kill switch locks every switch when the database carries the -import-db
// record or the record lookup fails, and keeps the config otherwise.
func TestLoadRuntimeKillSwitchFailClosedOnImportedDB(t *testing.T) {
	readErr := errors.New("kill switch unreadable")
	open := config.KillSwitchConfig{}
	locked := config.KillSwitchConfig{DemoOnly: true, AllPublicAPI: true, InstantSignupOff: true, SellerMarketplaceOff: true}
	stored := storage.KillSwitchState{DemoOnly: true, InstantSignupOff: false, AllPublicAPI: false, UpdatedAt: time.Now()}
	cases := []struct {
		name         string
		store        killSwitchLoadStore
		cfg          config.KillSwitchConfig
		want         config.KillSwitchConfig
		wantRecCalls int
	}{
		{"read error with import record locks", killSwitchLoadStore{ksErr: readErr, imported: true}, open, locked, 1},
		{"read error and record lookup error locks", killSwitchLoadStore{ksErr: readErr, recErr: errors.New("lookup failed")}, open, locked, 1},
		{"read error without record keeps config", killSwitchLoadStore{ksErr: readErr}, config.KillSwitchConfig{InstantSignupOff: true}, config.KillSwitchConfig{InstantSignupOff: true}, 1},
		{"no error applies stored state", killSwitchLoadStore{state: stored, imported: true}, locked, config.KillSwitchConfig{DemoOnly: true, SellerMarketplaceOff: true}, 0},
		{"no stored state without record keeps config", killSwitchLoadStore{}, config.KillSwitchConfig{AllPublicAPI: true}, config.KillSwitchConfig{AllPublicAPI: true}, 1},
		{"no stored state with import record locks", killSwitchLoadStore{imported: true}, open, locked, 1},
		{"no stored state and record lookup error locks", killSwitchLoadStore{recErr: errors.New("lookup failed")}, open, locked, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := tc.store
			store.Store = openKillSwitchTestStore(t)
			got := loadedKillSwitch(t, &store, tc.cfg)
			if got != tc.want {
				t.Fatalf("kill switch = %+v, want %+v", got, tc.want)
			}
			if store.recCalls != tc.wantRecCalls {
				t.Fatalf("HasImportRecord calls = %d, want %d", store.recCalls, tc.wantRecCalls)
			}
		})
	}
}

// TestLoadRuntimeKillSwitchCorruptImportedDBFailsClosed: the same rule
// against real databases whose stored kill switch is unusable (bad JSON, a
// deleted row, an unparseable updated_at). An imported database locks; a
// non-imported one keeps its open config.
func TestLoadRuntimeKillSwitchCorruptImportedDBFailsClosed(t *testing.T) {
	ctx := context.Background()
	corruptions := map[string]string{
		"bad json":           `UPDATE runtime_config SET value = '{not json' WHERE key = 'kill_switch'`,
		"row deleted":        `DELETE FROM runtime_config WHERE key = 'kill_switch'`,
		"garbage updated_at": `UPDATE runtime_config SET updated_at = 'garbage' WHERE key = 'kill_switch'`,
	}
	for name, corrupt := range corruptions {
		for _, imported := range []bool{true, false} {
			path := filepath.Join(t.TempDir(), "gateway.db")
			seed, err := sqlite.Open(ctx, path)
			if err != nil {
				t.Fatal(err)
			}
			if err := seed.SetKillSwitch(ctx, storage.KillSwitchState{UpdatedAt: time.Now()}); err != nil {
				t.Fatal(err)
			}
			if err := seed.Close(); err != nil {
				t.Fatal(err)
			}
			if imported {
				if _, err := sqlite.LockDownImportedDB(ctx, path, time.Now(), sqlite.ImportRecord{SHA256: strings.Repeat("cd", 32)}); err != nil {
					t.Fatal(err)
				}
			}
			raw, err := sql.Open("sqlite", path)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := raw.ExecContext(ctx, corrupt); err != nil {
				t.Fatal(err)
			}
			if err := raw.Close(); err != nil {
				t.Fatal(err)
			}
			store, err := sqlite.Open(ctx, path)
			if err != nil {
				t.Fatal(err)
			}
			if state, err := store.GetKillSwitch(ctx); err == nil && !state.UpdatedAt.IsZero() {
				t.Fatalf("%s: kill switch still usable: %+v", name, state)
			}
			has, err := store.HasImportRecord(ctx)
			if err != nil || has != imported {
				t.Fatalf("%s: HasImportRecord = %v, %v; want %v", name, has, err, imported)
			}
			got := loadedKillSwitch(t, store, config.KillSwitchConfig{})
			_ = store.Close()
			if got.DemoOnly != imported || got.AllPublicAPI != imported || got.InstantSignupOff != imported || got.SellerMarketplaceOff != imported {
				t.Fatalf("%s, imported=%v: kill switch = %+v", name, imported, got)
			}
		}
	}
}

// TestLoadRuntimeKillSwitchNoRowNonImportedKeepsConfig: a fresh,
// non-imported database that never wrote a kill switch keeps the config.
func TestLoadRuntimeKillSwitchNoRowNonImportedKeepsConfig(t *testing.T) {
	cfgKS := config.KillSwitchConfig{DemoOnly: true, InstantSignupOff: true}
	got := loadedKillSwitch(t, openKillSwitchTestStore(t), cfgKS)
	if got.DemoOnly != cfgKS.DemoOnly || got.AllPublicAPI != cfgKS.AllPublicAPI || got.InstantSignupOff != cfgKS.InstantSignupOff {
		t.Fatalf("kill switch = %+v, want %+v", got, cfgKS)
	}
}
