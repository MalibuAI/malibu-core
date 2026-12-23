package config

import (
	"strings"
	"testing"
)

func TestHandshakeTotalTimeoutMustBePositive(t *testing.T) {
	for _, seconds := range []int{0, -1} {
		cfg := Default()
		cfg.Auth.OperatorKey = "operator"
		cfg.Auth.GatewayServiceToken = "gateway"
		cfg.WS.HandshakeTotalTimeoutS = seconds
		if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "ws.handshake_total_timeout_s") {
			t.Errorf("handshake_total_timeout_s=%d: err = %v", seconds, err)
		}
	}
}

func TestGatewayServiceTokenMeetsStrength(t *testing.T) {
	for token, want := range map[string]bool{
		"changeme":              false,
		"short-token":           false,
		strings.Repeat("a", 64): false,
		"0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef": true,
	} {
		cfg := Default()
		cfg.Auth.GatewayServiceToken = token
		if got := cfg.GatewayServiceTokenMeetsStrength(); got != want {
			t.Errorf("token %q: meets strength = %v, want %v", token, got, want)
		}
	}
}
