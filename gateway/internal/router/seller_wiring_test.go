package router

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/storage"
	"github.com/augstar/macprovider-gateway/internal/storage/sqlite"
)

func sellerMetricsBody(t *testing.T, h http.Handler) string {
	t.Helper()
	anon := httptest.NewRecorder()
	h.ServeHTTP(anon, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if strings.Contains(anon.Body.String(), "gateway_seller_") {
		t.Fatal("seller metrics must need the operator key or loopback")
	}
	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	req.Header.Set("Authorization", "Bearer operator-key")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("metrics status=%d", rec.Code)
	}
	return rec.Body.String()
}

func TestSellerMarketplaceRuntimeKillSwitch(t *testing.T) {
	e := newSellerAPIEnv(t, true)
	if code, _ := e.do(t, http.MethodGet, "/v1/seller/offers", e.console, nil); code != http.StatusOK {
		t.Fatalf("offers before kill switch = %d", code)
	}
	if body := sellerMetricsBody(t, e.h); !strings.Contains(body, "\ngateway_seller_marketplace_enabled 1\n") || !strings.Contains(body, "gateway_seller_book_active_offers ") {
		t.Fatalf("metrics before kill switch:\n%s", body)
	}
	postAdminJSON(t, e.h, "/admin/kill-switch", `{"seller_marketplace_off":true,"version":0}`)
	code, out := e.do(t, http.MethodGet, "/v1/seller/offers", e.console, nil)
	if code != http.StatusServiceUnavailable || errCode(out) != "seller_marketplace_unavailable" {
		t.Fatalf("offers with kill switch = %d %v", code, out)
	}
	if body := sellerMetricsBody(t, e.h); !strings.Contains(body, "\ngateway_seller_marketplace_enabled 0\n") {
		t.Fatalf("metrics with kill switch:\n%s", body)
	}
	postAdminJSON(t, e.h, "/admin/kill-switch", `{"seller_marketplace_off":false,"version":1}`)
	if code, _ := e.do(t, http.MethodGet, "/v1/seller/offers", e.console, nil); code != http.StatusOK {
		t.Fatalf("offers after kill switch cleared = %d", code)
	}
}

func TestSellerRoutingPausedByKillSwitch(t *testing.T) {
	e := newSellerAPIEnv(t, true)
	s := e.srv
	if s.activeSellerRouting() == nil {
		t.Fatal("seller routing should be active")
	}
	s.mu.Lock()
	s.cfg.KillSwitch.SellerMarketplaceOff = true
	s.mu.Unlock()
	if s.activeSellerRouting() != nil {
		t.Fatal("kill switch must stop seller routing")
	}
}

func TestCapacityPauseKeepsSellerMarketplaceOff(t *testing.T) {
	_, store, _, _ := newTestHarnessConfig(t, nil, nil)
	srv := New(config.Default(), store, nil)
	srv.mu.Lock()
	srv.cfg.KillSwitch.SellerMarketplaceOff = true
	srv.mu.Unlock()
	if err := srv.setAllPublicPaused(context.Background(), true, "test"); err != nil {
		t.Fatal(err)
	}
	state, err := store.GetKillSwitch(context.Background())
	if err != nil || !state.SellerMarketplaceOff || !state.AllPublicAPI {
		t.Fatalf("persisted state=%+v err=%v", state, err)
	}
	reloaded := New(config.Default(), store, nil)
	reloaded.loadRuntimeKillSwitch(context.Background())
	if !reloaded.sellerMarketplacePaused() {
		t.Fatal("stored seller_marketplace_off must load at startup")
	}
}

func TestSellerRoutingSwapStopsOldWorker(t *testing.T) {
	e := newSellerAPIEnv(t, true)
	m := e.srv.routerBackend
	old := m.sellerMarketplace()
	ran := make(chan struct{}, 1)
	old.enqueue(func() { ran <- struct{}{} })
	<-ran
	m.SetSellerMarketplace(e.sm.Book, e.sm.Client)
	if m.sellerMarketplace() == old {
		t.Fatal("swap kept the old runtime")
	}
	old.mu.Lock()
	stopped := old.stopped
	old.mu.Unlock()
	if !stopped {
		t.Fatal("swap must stop the old write worker")
	}
	late := false
	old.enqueue(func() { late = true })
	if !late {
		t.Fatal("a write from a request that began before the swap must still run")
	}
	m.SetSellerMarketplace(nil, nil)
	if m.sellerMarketplace() != nil {
		t.Fatal("nil must turn seller routing off")
	}
}

func TestCapacityPauseKeepsSellerSwitchSetByAnotherColour(t *testing.T) {
	_, store, _, _ := newTestHarnessConfig(t, nil, nil)
	colourA := New(config.Default(), store, nil)
	colourB := New(config.Default(), store, nil) // loaded before A set the switch
	colourA.mu.Lock()
	colourA.cfg.KillSwitch.SellerMarketplaceOff = true
	colourA.mu.Unlock()
	if err := colourA.setAllPublicPaused(context.Background(), true, "test"); err != nil {
		t.Fatal(err)
	}
	if err := colourB.setAllPublicPaused(context.Background(), true, "test"); err != nil {
		t.Fatal(err)
	}
	if err := colourB.setAllPublicPaused(context.Background(), false, "test"); err != nil {
		t.Fatal(err)
	}
	state, err := store.GetKillSwitch(context.Background())
	if err != nil || !state.SellerMarketplaceOff {
		t.Fatalf("colour B cleared the seller switch: %+v err=%v", state, err)
	}
}

func TestConfigSellerSwitchSurvivesOlderStoredRow(t *testing.T) {
	_, store, _, _ := newTestHarnessConfig(t, nil, nil)
	if err := New(config.Default(), store, nil).setAllPublicPaused(context.Background(), true, "test"); err != nil {
		t.Fatal(err) // stores a row with seller_marketplace_off=false
	}
	cfg := config.Default()
	cfg.KillSwitch.SellerMarketplaceOff = true
	srv := New(cfg, store, nil)
	srv.loadRuntimeKillSwitch(context.Background())
	if !srv.sellerMarketplacePaused() {
		t.Fatal("a stored row must not clear the config seller switch")
	}
}

// racingKillSwitchStore sets seller_marketplace_off (as another colour
// would) between the capacity pause's read and its first write.
type racingKillSwitchStore struct {
	*sqlite.Store
	raced bool
}

func (r *racingKillSwitchStore) CompareAndSwapKillSwitch(ctx context.Context, v int64, st storage.KillSwitchState) (bool, error) {
	if !r.raced {
		r.raced = true
		cur, _ := r.Store.GetKillSwitch(ctx)
		cur.SellerMarketplaceOff, cur.UpdatedAt = true, time.Now()
		if ok, err := r.Store.CompareAndSwapKillSwitch(ctx, cur.Version, cur); !ok || err != nil {
			panic("race setup failed")
		}
	}
	return r.Store.CompareAndSwapKillSwitch(ctx, v, st)
}

func TestCapacityPauseKeepsSellerSwitchSetMidWrite(t *testing.T) {
	_, base, _, _ := newTestHarnessConfig(t, nil, nil)
	store := &racingKillSwitchStore{Store: base}
	if err := New(config.Default(), store, nil).setAllPublicPaused(context.Background(), true, "test"); err != nil {
		t.Fatal(err)
	}
	state, err := base.GetKillSwitch(context.Background())
	if err != nil || !store.raced || !state.SellerMarketplaceOff || !state.AllPublicAPI {
		t.Fatalf("state=%+v raced=%v err=%v", state, store.raced, err)
	}
}
