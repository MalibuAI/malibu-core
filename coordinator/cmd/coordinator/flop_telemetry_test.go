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
	pKey, iTok, gKey := randHex16(t), randHex16(t), randHex16(t)
	svc := flop.NewService(flop.Config{Store: flop.NewMemoryStore(), BridgeProofSecret: pKey, Now: func() time.Time { return time.Unix(1800000000, 0).UTC() }})
	cfg := config.Default()
	cfg.Auth.GatewayServiceToken = gKey
	cfg.Listen.InternalPort, cfg.Listen.InternalBindAddress, cfg.Listen.InternalRoutesOnPublicPorts = 8445, "127.0.0.1", true
	lhCfg, badCfg := cfg, cfg
	lhCfg.Listen.InternalBindAddress, badCfg.Listen.InternalBindAddress = "localhost", "0.0.0.0"

	for _, tc := range []struct {
		tok, path           string
		c                   *config.Config
		internal            bool
		remote, xff, bearer string
		want                int
	}{
		{"", "", &cfg, true, "127.0.0.1:1", "", "", 404},
		{"", "/internal/flop//bridge-telemetry", &cfg, true, "127.0.0.1:1", "", "", 404},
		{pKey, "", &cfg, true, "127.0.0.1:1", "", pKey, 404},
		{gKey, "", &cfg, true, "127.0.0.1:1", "", gKey, 404},
		{iTok, "", &cfg, false, "127.0.0.1:1", "", iTok, 404}, // public port + local proxy without XFF -> 404
		{iTok, "/internal/flop%2Fbridge-telemetry", &cfg, true, "127.0.0.1:1", "", iTok, 404},
		{iTok, "", &cfg, true, "203.0.113.10:1", "", iTok, 404},
		{iTok, "", &cfg, true, "127.0.0.1:1", "203.0.113.10", iTok, 404},
		{iTok, "/internal/flop//bridge-telemetry", &cfg, true, "127.0.0.1:1", "", iTok, 404},
		{iTok, "", &cfg, true, "127.0.0.1:1", "", "", 401},
		{iTok, "", &cfg, true, "127.0.0.1:1", "", iTok, 400},
		{iTok, "", &lhCfg, true, "127.0.0.1:1", "", iTok, 400},
		{iTok, "", &badCfg, true, "127.0.0.1:1", "", iTok, 404},
	} {
		t.Setenv("MALIBU_FLOP_TELEMETRY_TOKEN", tc.tok)
		h := withFlopCampaign(http.NotFoundHandler(), tc.c, svc, zerolog.Nop())
		if tc.internal {
			h = newGatewayInternalHandler(h, nil)
		}
		p := tc.path
		if p == "" {
			p = "/internal/flop/bridge-telemetry"
		}
		r := httptest.NewRequest("POST", p, strings.NewReader(`{"unknown":1}`))
		r.RemoteAddr, r.Host = tc.remote, "127.0.0.1:8445"
		r.Header.Set("X-Gateway-Internal-Listener", "1")
		if tc.xff != "" {
			r.Header.Set("X-Forwarded-For", tc.xff)
		}
		if tc.bearer != "" {
			r.Header.Set("Authorization", "Bearer "+tc.bearer)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		if rec.Code != tc.want {
			t.Fatalf("%q/%t/%q/%q=%d!=%d", tc.tok, tc.internal, tc.remote, tc.xff, rec.Code, tc.want)
		}
	}
}
