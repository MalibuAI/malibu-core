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

func randHex16() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func TestWithFlopCampaignBridgeTelemetryListenerConfinement(t *testing.T) {
	pKey, iTok, gKey := randHex16(), randHex16(), randHex16()
	svc := flop.NewService(flop.Config{Store: flop.NewMemoryStore(), BridgeProofSecret: pKey, Now: func() time.Time { return time.Unix(1800000000, 0).UTC() }})
	cfg := config.Default()
	cfg.Auth.GatewayServiceToken = gKey
	cfg.Listen.InternalPort, cfg.Listen.InternalBindAddress, cfg.Listen.InternalRoutesOnPublicPorts = 8445, "127.0.0.1", true
	lhCfg, badCfg := cfg, cfg
	lhCfg.Listen.InternalBindAddress, badCfg.Listen.InternalBindAddress = "localhost", "0.0.0.0"
	const lb, tp = "127.0.0.1:1", "/internal/flop/bridge-telemetry"

	call := func(h http.Handler, p, rem, xff, tok string) int {
		if p == "" {
			p = tp
		}
		r := httptest.NewRequest("POST", p, strings.NewReader(`{"unknown":1}`))
		r.RemoteAddr, r.Host = rem, "127.0.0.1:8445"
		if xff != "" {
			r.Header.Set("X-Forwarded-For", xff)
		}
		if tok != "" {
			r.Header.Set("Authorization", "Bearer "+tok)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		return rec.Code
	}

	t.Setenv("MALIBU_FLOP_TELEMETRY_TOKEN", iTok)
	base := withFlopCampaign(http.NotFoundHandler(), &cfg, svc, zerolog.Nop())
	_, pubOn := publicListenerHandlers(cfg.Listen, http.NotFoundHandler(), base, nil)
	for _, h := range []http.Handler{withoutGatewayInternalRoutes(base, false), pubOn} {
		for _, p := range []string{"", "/" + tp, "/internal/flop/%62ridge-telemetry"} {
			if got := call(h, p, lb, "", iTok); got != 404 {
				t.Fatalf("pub %q=%d", p, got)
			}
		}
	}

	for _, tc := range []struct {
		tok, path       string
		c               *config.Config
		rem, xff, token string
		want            int
	}{
		{"", "", &cfg, lb, "", "", 404},
		{pKey, "", &cfg, lb, "", pKey, 404},
		{gKey, "", &cfg, lb, "", gKey, 404},
		{iTok, "/" + tp, &cfg, lb, "", iTok, 404},
		{iTok, "/internal/flop/%62ridge-telemetry", &cfg, lb, "", iTok, 404},
		{iTok, "/internal/flop%2Fbridge-telemetry", &cfg, lb, "", iTok, 404},
		{iTok, "/internal/flop//bridge-telemetry", &cfg, lb, "", iTok, 404},
		{iTok, "", &cfg, "203.0.113.10:1", "", iTok, 404},
		{iTok, "", &cfg, lb, "203.0.113.10", iTok, 404},
		{iTok, "", &cfg, lb, "", "", 401},
		{iTok, "", &cfg, lb, "", iTok, 400},
		{iTok, "", &lhCfg, lb, "", iTok, 400},
		{iTok, "", &badCfg, lb, "", iTok, 404},
	} {
		t.Setenv("MALIBU_FLOP_TELEMETRY_TOKEN", tc.tok)
		h := newGatewayInternalHandler(withFlopCampaign(http.NotFoundHandler(), tc.c, svc, zerolog.Nop()), nil)
		if got := call(h, tc.path, tc.rem, tc.xff, tc.token); got != tc.want {
			t.Fatalf("%q=%d!=%d", tc.path, got, tc.want)
		}
	}
}
