package main

import (
	"crypto/rand"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/config"
	"github.com/augstar/macprovider-coordinator/internal/flop"
	"github.com/rs/zerolog"
)

func randTelemetryTestHex(t *testing.T) string {
	t.Helper()
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(b[:])
}

func TestWithFlopCampaignBridgeTelemetryListenerConfinement(t *testing.T) {
	proofKey, indepTok, gwKey := randTelemetryTestHex(t), randTelemetryTestHex(t), randTelemetryTestHex(t)
	svc := flop.NewService(flop.Config{Store: flop.NewMemoryStore(), BridgeProofSecret: proofKey, Now: func() time.Time { return time.Unix(1800000000, 0).UTC() }})
	cfg := config.Default()
	cfg.Auth.GatewayServiceToken = gwKey
	cfg.Listen.InternalPort, cfg.Listen.InternalBindAddress, cfg.Listen.InternalRoutesOnPublicPorts = 8445, "127.0.0.1", true

	call := func(c *config.Config, internal bool, bearer string) int {
		h := withFlopCampaign(http.NotFoundHandler(), c, svc, zerolog.Nop())
		if internal {
			h = newGatewayInternalHandler(h, nil)
		}
		r := httptest.NewRequest(http.MethodPost, "/internal/flop/bridge-telemetry", strings.NewReader(`{}`))
		r.RemoteAddr, r.Host = "127.0.0.1:54321", "127.0.0.1:8445"
		if bearer != "" {
			r.Header.Set("Authorization", "Bearer "+bearer)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		return rec.Code
	}

	t.Setenv("MALIBU_FLOP_BRIDGE_PROOF_SECRET", proofKey)
	t.Setenv("MALIBU_FLOP_TELEMETRY_TOKEN", "")
	t.Setenv("MALIBU_FLOP_TELEMETRY_ALLOW_LOOPBACK", "")
	if got := call(&cfg, true, ""); got != http.StatusNotFound {
		t.Fatalf("expected default fail-closed 404, got %d", got)
	}
	t.Setenv("MALIBU_FLOP_TELEMETRY_TOKEN", proofKey)
	if got := call(&cfg, true, proofKey); got != http.StatusNotFound {
		t.Fatalf("expected 404 when telemetry token reuses proof secret, got %d", got)
	}
	t.Setenv("MALIBU_FLOP_TELEMETRY_TOKEN", indepTok)
	if got := call(&cfg, true, indepTok); got != http.StatusBadRequest {
		t.Fatalf("expected independent token to reach proof validation (400), got %d", got)
	}
	t.Setenv("MALIBU_FLOP_TELEMETRY_TOKEN", "")
	t.Setenv("MALIBU_FLOP_TELEMETRY_ALLOW_LOOPBACK", "true")
	if got := call(&cfg, false, ""); got != http.StatusNotFound {
		t.Fatalf("public surface must return 404 despite Host/RemoteAddr spoofing, got %d", got)
	}
	badCfg := cfg
	badCfg.Listen.InternalBindAddress = "0.0.0.0"
	if got := call(&badCfg, true, ""); got != http.StatusNotFound {
		t.Fatalf("non-loopback InternalBindAddress must return 404, got %d", got)
	}
	if got := call(&cfg, true, ""); got != http.StatusUnauthorized {
		t.Fatalf("expected dedicated internal listener opt-in to reach proof check (401), got %d", got)
	}
}
