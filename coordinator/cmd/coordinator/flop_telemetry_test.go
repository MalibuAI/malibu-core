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

	call := func(h http.Handler, p, rem, xff, tok string) int {
		if p == "" {
			p = "/internal/flop/bridge-telemetry"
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
		for _, p := range []string{"", "//internal/flop/bridge-telemetry", "/internal/flop/%62ridge-telemetry"} {
			if got := call(h, p, "127.0.0.1:1", "", iTok); got != 404 {
				t.Fatalf("pub %q=%d", p, got)
			}
		}
	}

	for _, tc := range []struct {
		tok, path           string
		c                   *config.Config
		remote, xff, bearer string
		want                int
	}{
		{"", "", &cfg, "127.0.0.1:1", "", "", 404},
		{pKey, "", &cfg, "127.0.0.1:1", "", pKey, 404},
		{gKey, "", &cfg, "127.0.0.1:1", "", gKey, 404},
		{iTok, "//internal/flop/bridge-telemetry", &cfg, "127.0.0.1:1", "", iTok, 404},
		{iTok, "/internal/flop/%62ridge-telemetry", &cfg, "127.0.0.1:1", "", iTok, 404},
		{iTok, "/internal/flop%2Fbridge-telemetry", &cfg, "127.0.0.1:1", "", iTok, 404},
		{iTok, "/internal/flop//bridge-telemetry", &cfg, "127.0.0.1:1", "", iTok, 404},
		{iTok, "", &cfg, "203.0.113.10:1", "", iTok, 404},
		{iTok, "", &cfg, "127.0.0.1:1", "203.0.113.10", iTok, 404},
		{iTok, "", &cfg, "127.0.0.1:1", "", "", 401},
		{iTok, "", &cfg, "127.0.0.1:1", "", iTok, 400},
		{iTok, "", &lhCfg, "127.0.0.1:1", "", iTok, 400},
		{iTok, "", &badCfg, "127.0.0.1:1", "", iTok, 404},
	} {
		t.Setenv("MALIBU_FLOP_TELEMETRY_TOKEN", tc.tok)
		h := newGatewayInternalHandler(withFlopCampaign(http.NotFoundHandler(), tc.c, svc, zerolog.Nop()), nil)
		if got := call(h, tc.path, tc.remote, tc.xff, tc.bearer); got != tc.want {
			t.Fatalf("%q/%q=%d!=%d", tc.tok, tc.path, got, tc.want)
		}
	}
}
