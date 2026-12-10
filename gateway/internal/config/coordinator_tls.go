package config

import (
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
)

// TLSClientConfig returns the TLS configuration for coordinator-bound
// requests when a client certificate is configured, and (nil, nil) when it
// is not. The server certificate is verified against the system roots as
// before; the configuration only adds the client certificate and TLS 1.2 as
// the minimum version. Errors name the fields, never their values.
func (c CoordinatorConfig) TLSClientConfig() (*tls.Config, error) {
	certSet := strings.TrimSpace(c.ClientCertPEM) != ""
	keySet := strings.TrimSpace(c.ClientKeyPEM) != ""
	if !certSet && !keySet {
		return nil, nil
	}
	if certSet != keySet {
		return nil, errors.New("coordinator.client_cert_pem and coordinator.client_key_pem must be set together")
	}
	certPEM, err := decodePEMValue(c.ClientCertPEM)
	if err != nil {
		return nil, fmt.Errorf("coordinator.client_cert_pem: %w", err)
	}
	keyPEM, err := decodePEMValue(c.ClientKeyPEM)
	if err != nil {
		return nil, fmt.Errorf("coordinator.client_key_pem: %w", err)
	}
	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return nil, errors.New("coordinator.client_cert_pem / client_key_pem: not a matching PEM certificate and private key")
	}
	return &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{cert}}, nil
}

// decodePEMValue accepts the PEM text itself or its standard base64 encoding
// (single-line, so it survives env transports that drop newlines).
func decodePEMValue(v string) ([]byte, error) {
	v = strings.TrimSpace(v)
	if strings.HasPrefix(v, "-----BEGIN") {
		return []byte(v), nil
	}
	raw, err := base64.StdEncoding.DecodeString(v)
	if err != nil {
		return nil, errors.New("not valid standard base64 of a PEM block")
	}
	return raw, nil
}
