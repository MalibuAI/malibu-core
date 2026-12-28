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

func randHex16(t *testing.T) string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(b[:])
}

func TestWithFlopCampaignBridgeTelemetryListenerConfinement(t *testing.T) {
	proofKey, indepTok, gwKey := randHex16(t), randHex16(t), randHex16(t)
	svc := flop.NewService(flop.Config{Store: flop.NewMemoryStore(), BridgeProofSecret: proofKey, Now: func() time.Time { return time.Unix(1800000000, 0).UTC() }})
	cfg := config.Default()
	cfg.Auth.GatewayServiceToken = gwKey
	cfg.Listen.InternalPort, cfg.Listen.InternalBindAddress, cfg.Listen.InternalRoutesOnPublicPorts = 8445, "127.0.0.1", true
	lhCfg := cfg
	lhCfg.Listen.InternalBindAddress = "localhost"
	badCfg := cfg
	badCfg.Listen.InternalBindAddress = "0.0.0.0"

	for _, tc := range []struct {
		tok                 string
		c                   *config.Config
		internal            bool
		remote, xff, bearer string
		want                int
	}{
		{"", &cfg, true, "127.0.0.1:1", "", "", http.StatusNotFound},
		{proofKey, &cfg, true, "127.0.0.1:1", "", proofKey, http.StatusNotFound},
		{gwKey, &cfg, true, "127.0.0.1:1", "", gwKey, http.StatusNotFound},
		{indepTok, &cfg, false, "127.0.0.1:1", "", indepTok, http.StatusNotFound}, // public port + loopback peer -> 404
		{indepTok, &cfg, true, "203.0.113.10:1", "", indepTok, http.StatusNotFound},
		{indepTok, &cfg, true, "127.0.0.1:1", "203.0.113.10", indepTok, http.StatusNotFound},
		{indepTok, &cfg, true, "127.0.0.1:1", "", "", http.StatusUnauthorized},
		{indepTok, &cfg, true, "127.0.0.1:1", "", indepTok, http.StatusBadRequest},
		{indepTok, &lhCfg, true, "127.0.0.1:1", "", indepTok, http.StatusBadRequest},
		{indepTok, &badCfg, true, "127.0.0.1:1", "", indepTok, http.StatusNotFound},
	} {
		t.Setenv("MALIBU_FLOP_TELEMETRY_TOKEN", tc.tok)
		h := withFlopCampaign(http.NotFoundHandler(), tc.c, svc, zerolog.Nop())
		if tc.internal {
			h = newGatewayInternalHandler(h, nil)
		}
		r := httptest.NewRequest(http.MethodPost, "/internal/flop/bridge-telemetry", strings.NewReader(`{}`))
		r.RemoteAddr, r.Host = tc.remote, "127.0.0.1:8445"
		if tc.xff != "" {
			r.Header.Set("X-Forwarded-For", tc.xff)
		}
		if tc.bearer != "" {
			r.Header.Set("Authorization", "Bearer "+tc.bearer)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		if rec.Code != tc.want {
			t.Fatalf("tok=%q internal=%t remote=%q xff=%q: got %d, want %d", tc.tok, tc.internal, tc.remote, tc.xff, rec.Code, tc.want)
		}
	}
}
