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
	for _, tc := range []struct {
		tok, optIn string
		c          *config.Config
		internal   bool
		bearer     string
		want       int
	}{
		{"", "", &cfg, true, "", http.StatusNotFound},
		{proofKey, "", &cfg, true, proofKey, http.StatusNotFound},
		{indepTok, "", &cfg, false, indepTok, http.StatusNotFound},
		{indepTok, "", &cfg, true, indepTok, http.StatusBadRequest},
		{"", "true", &cfg, false, "", http.StatusNotFound},
		{"", "true", &cfg, true, "", http.StatusUnauthorized},
	} {
		t.Setenv("MALIBU_FLOP_TELEMETRY_TOKEN", tc.tok)
		t.Setenv("MALIBU_FLOP_TELEMETRY_ALLOW_LOOPBACK", tc.optIn)
		if got := call(tc.c, tc.internal, tc.bearer); got != tc.want {
			t.Fatalf("tok=%q optIn=%q internal=%t: got %d, want %d", tc.tok, tc.optIn, tc.internal, got, tc.want)
		}
	}
	badCfg := cfg
	badCfg.Listen.InternalBindAddress = "0.0.0.0"
	if got := call(&badCfg, true, ""); got != http.StatusNotFound {
		t.Fatalf("non-loopback bind must return 404, got %d", got)
	}
}
