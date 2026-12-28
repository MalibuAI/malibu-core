package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/config"
	"github.com/augstar/macprovider-coordinator/internal/flop"
	"github.com/rs/zerolog"
)

func TestWithFlopCampaignBridgeTelemetryListenerConfinement(t *testing.T) {
	const secret = "test-internal-listener-proof-secret"
	t.Setenv("MALIBU_FLOP_TELEMETRY_TOKEN", "")
	t.Setenv("MALIBU_FLOP_BRIDGE_PROOF_SECRET", secret)

	svc := flop.NewService(flop.Config{Store: flop.NewMemoryStore(), BridgeProofSecret: secret, Now: func() time.Time { return time.Unix(1800000000, 0).UTC() }})
	tok := flop.DeriveBridgeTelemetryToken(secret)
	cfg := config.Default()
	cfg.Auth.GatewayServiceToken = "gw-svc-tok"
	cfg.Listen.InternalPort, cfg.Listen.InternalBindAddress, cfg.Listen.InternalRoutesOnPublicPorts = 8445, "127.0.0.1", true

	buyerSurface := withFlopCampaign(http.NotFoundHandler(), &cfg, svc, zerolog.Nop())
	internalSurface := newGatewayInternalHandler(buyerSurface, nil)
	mkReq := func() *http.Request {
		r := httptest.NewRequest(http.MethodPost, "/internal/flop/bridge-telemetry", strings.NewReader(`{}`))
		r.RemoteAddr, r.Host = "127.0.0.1:54321", "127.0.0.1:8445"
		r.Header.Set("Authorization", "Bearer "+tok)
		return r
	}

	rec1 := httptest.NewRecorder()
	buyerSurface.ServeHTTP(rec1, mkReq())
	if rec1.Code != http.StatusNotFound {
		t.Fatalf("public surface must return 404 despite Host/RemoteAddr spoofing, got %d", rec1.Code)
	}
	badCfg := cfg
	badCfg.Listen.InternalBindAddress = "0.0.0.0"
	rec2 := httptest.NewRecorder()
	newGatewayInternalHandler(withFlopCampaign(http.NotFoundHandler(), &badCfg, svc, zerolog.Nop()), nil).ServeHTTP(rec2, mkReq())
	if rec2.Code != http.StatusNotFound {
		t.Fatalf("non-loopback InternalBindAddress must return 404, got %d", rec2.Code)
	}
	rec3 := httptest.NewRecorder()
	internalSurface.ServeHTTP(rec3, mkReq())
	if rec3.Code != http.StatusUnauthorized {
		t.Fatalf("expected dedicated internal listener to reach proof validation (401 invalid_proof), got %d", rec3.Code)
	}
}
