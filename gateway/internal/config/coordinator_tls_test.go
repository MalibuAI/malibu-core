package config

import (
	"crypto/tls"
	"strings"
	"testing"

	"github.com/augstar/macprovider-gateway/internal/testcerts"
)

func coordinatorTLSYAML(extra string) string {
	return `
listen:
  bind_address: 127.0.0.1
  port: 9443
public:
  base_url: https://api.malibu.tech
coordinator:
  buyer_url: https://127.0.0.1:8443
  operator_url: https://127.0.0.1:8444
  operator_key: operator-key
  service_token: service-token
` + extra + `storage:
  driver: sqlite
  db_path: /var/lib/macprovider/gateway.db
auth:
  key_hash_secret: secret
  github_oauth_enabled: false
  demo:
    signing_secret: demo-secret
`
}

func TestCoordinatorClientCertLoadsFromEnv(t *testing.T) {
	c := testcerts.NewClient(t)
	t.Setenv("TEST_COORD_CLIENT_CERT", c.CertBase64())
	t.Setenv("TEST_COORD_CLIENT_KEY", c.KeyBase64())
	cfg, err := Load(writeTempConfig(t, coordinatorTLSYAML(
		"  client_cert_pem: env:TEST_COORD_CLIENT_CERT\n  client_key_pem: env:TEST_COORD_CLIENT_KEY\n")))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	tlsCfg, err := cfg.Coordinator.TLSClientConfig()
	if err != nil || tlsCfg == nil {
		t.Fatalf("TLSClientConfig = %v, %v", tlsCfg, err)
	}
	if tlsCfg.MinVersion != tls.VersionTLS12 || len(tlsCfg.Certificates) != 1 || tlsCfg.RootCAs != nil || tlsCfg.InsecureSkipVerify {
		t.Fatalf("unexpected TLS config: min=%x certs=%d roots=%v insecure=%v",
			tlsCfg.MinVersion, len(tlsCfg.Certificates), tlsCfg.RootCAs, tlsCfg.InsecureSkipVerify)
	}
}

func TestCoordinatorClientCertUnsetIsNil(t *testing.T) {
	cfg, err := Load(writeTempConfig(t, coordinatorTLSYAML("")))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if tlsCfg, err := cfg.Coordinator.TLSClientConfig(); tlsCfg != nil || err != nil {
		t.Fatalf("TLSClientConfig = %v, %v; want nil, nil", tlsCfg, err)
	}
}

func TestCoordinatorClientCertAcceptsRawPEM(t *testing.T) {
	c := testcerts.NewClient(t)
	cc := CoordinatorConfig{ClientCertPEM: string(c.CertPEM), ClientKeyPEM: string(c.KeyPEM)}
	if tlsCfg, err := cc.TLSClientConfig(); err != nil || tlsCfg == nil {
		t.Fatalf("TLSClientConfig = %v, %v", tlsCfg, err)
	}
}

func TestCoordinatorClientCertRejectsBadConfig(t *testing.T) {
	c := testcerts.NewClient(t)
	other := testcerts.NewClient(t)
	cases := map[string]struct {
		cert, key string
		want      string
	}{
		"cert without key":     {c.CertBase64(), "", "must be set together"},
		"key without cert":     {"", c.KeyBase64(), "must be set together"},
		"cert not base64":      {"%%%not-base64%%%", c.KeyBase64(), "client_cert_pem: not valid standard base64"},
		"key not base64":       {c.CertBase64(), "%%%not-base64%%%", "client_key_pem: not valid standard base64"},
		"mismatched pair":      {c.CertBase64(), other.KeyBase64(), "not a matching PEM certificate and private key"},
		"base64 of non-PEM":    {"aGVsbG8=", "aGVsbG8=", "not a matching PEM certificate and private key"},
		"cert and key swapped": {c.KeyBase64(), c.CertBase64(), "not a matching PEM certificate and private key"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Setenv("TEST_COORD_CLIENT_CERT", tc.cert)
			t.Setenv("TEST_COORD_CLIENT_KEY", tc.key)
			var extra string
			if tc.cert != "" {
				extra += "  client_cert_pem: env:TEST_COORD_CLIENT_CERT\n"
			}
			if tc.key != "" {
				extra += "  client_key_pem: env:TEST_COORD_CLIENT_KEY\n"
			}
			_, err := Load(writeTempConfig(t, coordinatorTLSYAML(extra)))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Load error = %v, want %q", err, tc.want)
			}
			for _, secret := range []string{tc.cert, tc.key, string(c.KeyPEM), string(other.KeyPEM)} {
				if len(secret) > 16 && strings.Contains(err.Error(), secret) {
					t.Fatal("error message contains the configured value")
				}
			}
		})
	}
}

func TestCoordinatorClientCertUnsetEnvFails(t *testing.T) {
	t.Setenv("TEST_COORD_CLIENT_CERT_UNSET", "")
	t.Setenv("TEST_COORD_CLIENT_KEY_UNSET", "")
	_, err := Load(writeTempConfig(t, coordinatorTLSYAML(
		"  client_cert_pem: env:TEST_COORD_CLIENT_CERT_UNSET\n  client_key_pem: env:TEST_COORD_CLIENT_KEY_UNSET\n")))
	if err == nil || !strings.Contains(err.Error(), "coordinator.client_cert_pem references env:TEST_COORD_CLIENT_CERT_UNSET") {
		t.Fatalf("Load error = %v", err)
	}
}
