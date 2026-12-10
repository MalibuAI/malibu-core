package main

import (
	"crypto/tls"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/testcerts"
)

func coordinatorBaseTransport(t *testing.T, client *http.Client) *http.Transport {
	t.Helper()
	retrying, ok := client.Transport.(*coordinatorRetryTransport)
	if !ok {
		t.Fatalf("coordinator transport is %T", client.Transport)
	}
	tr, ok := retrying.base.(*http.Transport)
	if !ok {
		t.Fatalf("coordinator base transport is %T", retrying.base)
	}
	return tr
}

func TestCoordinatorClientPresentsClientCertificate(t *testing.T) {
	cert := testcerts.NewClient(t)
	var sawPeerCert atomic.Bool
	srv := testcerts.NewMTLSServer(t, cert.CAPool, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawPeerCert.Store(r.TLS != nil && len(r.TLS.PeerCertificates) == 1)
		w.WriteHeader(http.StatusOK)
	}))

	cfg := config.Default()
	cfg.Coordinator.BuyerURL = srv.URL
	cfg.Coordinator.OperatorURL = srv.URL
	cfg.Coordinator.ClientCertPEM = cert.CertBase64()
	cfg.Coordinator.ClientKeyPEM = cert.KeyBase64()
	client, err := newCoordinatorClient(cfg)
	if err != nil {
		t.Fatal(err)
	}
	tr := coordinatorBaseTransport(t, client)
	if tr.TLSClientConfig == nil || len(tr.TLSClientConfig.Certificates) != 1 || tr.TLSClientConfig.MinVersion != tls.VersionTLS12 {
		t.Fatalf("TLSClientConfig=%+v", tr.TLSClientConfig)
	}
	// The test server's own certificate is not in the system roots.
	tr.TLSClientConfig.RootCAs = testcerts.ServerPool(srv)
	resp, err := client.Get(srv.URL + "/v1/models")
	if err != nil {
		t.Fatalf("GET with client certificate: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !sawPeerCert.Load() {
		t.Fatalf("status=%d sawPeerCert=%v", resp.StatusCode, sawPeerCert.Load())
	}
}

func TestCoordinatorClientWithoutCertificateIsUnchangedAndRefused(t *testing.T) {
	cert := testcerts.NewClient(t)
	srv := testcerts.NewMTLSServer(t, cert.CAPool, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	cfg := config.Default()
	cfg.Coordinator.BuyerURL = srv.URL
	cfg.Coordinator.OperatorURL = srv.URL
	client, err := newCoordinatorClient(cfg)
	if err != nil {
		t.Fatal(err)
	}
	tr := coordinatorBaseTransport(t, client)
	// Unset: the default transport's TLS settings (net/http may have filled
	// in its own config on DefaultTransport), with no client certificate.
	if c := tr.TLSClientConfig; c != nil && (len(c.Certificates) != 0 || c.GetClientCertificate != nil || c.MinVersion != 0) {
		t.Fatalf("TLSClientConfig changed without a configured certificate: certs=%d min=%x", len(c.Certificates), c.MinVersion)
	}
	tr.TLSClientConfig = &tls.Config{RootCAs: testcerts.ServerPool(srv)}
	resp, err := client.Get(srv.URL + "/v1/models")
	if err == nil {
		_ = resp.Body.Close()
		t.Fatalf("an mTLS server accepted a client without a certificate: status=%d", resp.StatusCode)
	}
}

func TestCoordinatorClientRejectsBadCertificateConfig(t *testing.T) {
	cfg := config.Default()
	cfg.Coordinator.ClientCertPEM = testcerts.NewClient(t).CertBase64()
	if _, err := newCoordinatorClient(cfg); err == nil {
		t.Fatal("a certificate without a key was accepted")
	}
}
