package main

import (
	"context"
	"net/http"
	"path/filepath"
	"testing"

	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/storage/sqlite"
)

// The routed and media billing clients must go through the coordinator retry
// transport on every router built the way main() builds it. A dropped
// WithCoordinatorBillingTransportWrapper option turns this red.
func TestGatewayRouterBillingClientUsesCoordinatorRetryTransport(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Default()
	cfg.Auth.KeyHashSecret = "test-key-hash-secret"
	cfg.Coordinator.ServiceToken = "service-token"
	cfg.Coordinator.BuyerURL = "https://coordinator.example.test"
	cfg.Storage.DBPath = filepath.Join(dir, "gateway.db")
	cfg.RouterBackend = config.RouterBackendConfig{Enabled: true, BaseURL: "http://127.0.0.1:1", TimeoutSeconds: 5, MaxConcurrency: 1, PerModelConcurrency: 1}

	store, err := sqlite.Open(context.Background(), cfg.Storage.DBPath)
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	defer store.Close()

	gatewayRouter := newGatewayRouter(cfg, store, store, nil, http.DefaultClient, nil)
	tr, ok := gatewayRouter.CoordinatorBillingTransport().(*coordinatorRetryTransport)
	if !ok {
		t.Fatalf("billing transport = %T, want *coordinatorRetryTransport", gatewayRouter.CoordinatorBillingTransport())
	}
	if !tr.hosts["coordinator.example.test"] {
		t.Fatalf("retry hosts = %v, want the coordinator buyer host", tr.hosts)
	}
}
