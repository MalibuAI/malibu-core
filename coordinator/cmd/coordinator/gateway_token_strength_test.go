package main

import (
	"bytes"
	"strings"
	"testing"

	"github.com/rs/zerolog"

	"github.com/augstar/macprovider-coordinator/internal/config"
)

func TestWarnGatewayServiceTokenStrength(t *testing.T) {
	const short = "short-gateway-value"
	const long = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	for token, warns := range map[string]bool{short: true, long: false} {
		var out bytes.Buffer
		cfg := config.Default()
		cfg.Auth.GatewayServiceToken = token
		warnGatewayServiceTokenStrength(zerolog.New(&out), cfg)
		if got := strings.Contains(out.String(), "gateway_service_token_strength"); got != warns {
			t.Errorf("warning logged = %v, want %v", got, warns)
		}
		if strings.Contains(out.String(), token) {
			t.Error("log line contains the token")
		}
	}
}

func TestWarnHandshakeTimeouts(t *testing.T) {
	for perMessage, warns := range map[int]bool{10: false, 15: false, 16: true} {
		var out bytes.Buffer
		cfg := config.Default()
		cfg.WS.HandshakeTimeoutS = perMessage
		warnHandshakeTimeouts(zerolog.New(&out), cfg)
		if got := strings.Contains(out.String(), "ws_handshake_timeouts"); got != warns {
			t.Errorf("handshake_timeout_s=%d: warning logged = %v, want %v", perMessage, got, warns)
		}
	}
}
