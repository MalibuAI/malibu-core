package router

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/outbound"
	"github.com/augstar/macprovider-gateway/internal/storage/sqlite"
	"github.com/augstar/macprovider-gateway/internal/testcerts"
)

func newCoordinatorTLSServer(t *testing.T, mutate func(*config.Config)) *Server {
	t.Helper()
	cfg := config.Default()
	cfg.Auth.KeyHashSecret = "test-key-hash-secret"
	cfg.Coordinator.ServiceToken = "service-token"
	cfg.Storage.DBPath = filepath.Join(t.TempDir(), "gateway.db")
	cfg.RouterBackend = config.RouterBackendConfig{Enabled: true, BaseURL: "http://127.0.0.1:1", TimeoutSeconds: 5, MaxConcurrency: 1, PerModelConcurrency: 1}
	mutate(&cfg)
	store, err := sqlite.Open(context.Background(), cfg.Storage.DBPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return New(cfg, store, fakeOAuth{}, WithNow(fixedNow))
}

func TestRoutedBillingPresentsCoordinatorClientCertificate(t *testing.T) {
	cert := testcerts.NewClient(t)
	var admits int
	srv := testcerts.NewMTLSServer(t, cert.CAPool, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != routedBillingAdmitPath || r.TLS == nil || len(r.TLS.PeerCertificates) != 1 {
			http.Error(w, "unexpected", http.StatusBadRequest)
			return
		}
		admits++
		_ = json.NewEncoder(w).Encode(routedBillingAdmitResponse{HoldID: "rh_mtls", AccountID: "acct", RequestID: "r1"})
	}))
	s := newCoordinatorTLSServer(t, func(c *config.Config) {
		c.Coordinator.BuyerURL = srv.URL
		c.Coordinator.ClientCertPEM = cert.CertBase64()
		c.Coordinator.ClientKeyPEM = cert.KeyBase64()
	})
	tr, ok := s.routerBackend.billingClient.Transport.(*http.Transport)
	if !ok || tr != s.coordinatorBillingTransport || tr.TLSClientConfig == nil || len(tr.TLSClientConfig.Certificates) != 1 {
		t.Fatalf("billing transport does not carry the client certificate: %T", s.routerBackend.billingClient.Transport)
	}
	if s.routerBackend.billingClient.Timeout != routedBillingTimeout || s.routerBackend.billingClient.CheckRedirect == nil {
		t.Fatal("billing client timeout or redirect policy changed")
	}
	// The test server's own certificate is not in the system roots.
	tr.TLSClientConfig.RootCAs = testcerts.ServerPool(srv)

	out, herr := s.admitRoutedBilling(context.Background(), routedBillingAdmitRequest{RequestID: "r1"})
	if herr != nil {
		t.Fatalf("admit over mTLS failed: %+v", herr)
	}
	if out.HoldID != "rh_mtls" || admits != 1 {
		t.Fatalf("hold=%q admits=%d", out.HoldID, admits)
	}
}

func TestRoutedBillingFallbackClientPresentsCertificate(t *testing.T) {
	cert := testcerts.NewClient(t)
	srv := testcerts.NewMTLSServer(t, cert.CAPool, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(routedBillingAdmitResponse{HoldID: "rh_fallback"})
	}))
	s := newCoordinatorTLSServer(t, func(c *config.Config) {
		c.RouterBackend.Enabled = false
		c.Coordinator.BuyerURL = srv.URL
		c.Coordinator.ClientCertPEM = cert.CertBase64()
		c.Coordinator.ClientKeyPEM = cert.KeyBase64()
	})
	if s.routerBackend != nil {
		t.Fatal("router backend should be disabled here")
	}
	s.coordinatorBillingTransport.(*http.Transport).TLSClientConfig.RootCAs = testcerts.ServerPool(srv)
	if out, herr := s.admitRoutedBilling(context.Background(), routedBillingAdmitRequest{RequestID: "r1"}); herr != nil || out.HoldID != "rh_fallback" {
		t.Fatalf("fallback admit over mTLS: hold=%q err=%+v", out.HoldID, herr)
	}
}

func TestRoutedBillingWithoutCertificateUsesPooledTransport(t *testing.T) {
	cert := testcerts.NewClient(t)
	srv := testcerts.NewMTLSServer(t, cert.CAPool, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	s := newCoordinatorTLSServer(t, func(c *config.Config) { c.Coordinator.BuyerURL = srv.URL })
	tr, ok := s.coordinatorBillingTransport.(*http.Transport)
	if !ok || s.routerBackend.billingClient.Transport != tr {
		t.Fatalf("billing transport = %T, want one pooled *http.Transport shared with the routed billing client", s.coordinatorBillingTransport)
	}
	if tr.TLSClientConfig != nil && (len(tr.TLSClientConfig.Certificates) != 0 || tr.TLSClientConfig.GetClientCertificate != nil) {
		t.Fatal("billing transport carries a client certificate without one configured")
	}
	if tr.MaxIdleConnsPerHost != outbound.MaxIdleConnsPerHost || tr.MaxIdleConns != outbound.MaxIdleConns || tr.IdleConnTimeout != outbound.IdleConnTimeout {
		t.Fatalf("billing transport pool = %d/%d/%s, want the outbound pool settings", tr.MaxIdleConnsPerHost, tr.MaxIdleConns, tr.IdleConnTimeout)
	}
	// Trust the test server, so the admit below fails only for the missing
	// client certificate.
	tr.TLSClientConfig = &tls.Config{RootCAs: testcerts.ServerPool(srv)}
	if _, herr := s.admitRoutedBilling(context.Background(), routedBillingAdmitRequest{RequestID: "r1"}); herr == nil {
		t.Fatal("admit succeeded against an mTLS server without a client certificate")
	}
}

func TestFlopProofWorkerPresentsCoordinatorClientCertificate(t *testing.T) {
	cert := testcerts.NewClient(t)
	got := make(chan bool, 1)
	srv := testcerts.NewMTLSServer(t, cert.CAPool, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case got <- r.TLS != nil && len(r.TLS.PeerCertificates) == 1:
		default:
		}
		w.WriteHeader(http.StatusOK)
	}))
	s := newCoordinatorTLSServer(t, func(c *config.Config) {
		c.Coordinator.BuyerURL = srv.URL
		c.Coordinator.ClientCertPEM = cert.CertBase64()
		c.Coordinator.ClientKeyPEM = cert.KeyBase64()
	})
	// The billing transport holds its own copy of the TLS config; trust the
	// test server there before the first request.
	s.coordinatorBillingTransport.(*http.Transport).TLSClientConfig.RootCAs = testcerts.ServerPool(srv)
	s.routerBackend.enqueueFlopProof(flopProofSubmission{
		submitURL: srv.URL + "/internal/flop/routed-execution",
		bearer:    "service-token",
		requestID: "r1",
		holdID:    "rh_1",
		proof:     "p",
		model:     "m",
	})
	select {
	case ok := <-got:
		if !ok {
			t.Fatal("flop proof request reached the coordinator without a client certificate")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("flop proof request never reached the mTLS coordinator")
	}
}

func TestNewFailsClosedOnUnusableCoordinatorCertificate(t *testing.T) {
	defer func() {
		p := recover()
		if p == nil {
			t.Fatal("New started with an unusable coordinator client certificate")
		}
		if msg := fmt.Sprint(p); !strings.Contains(msg, "client_cert_pem and coordinator.client_key_pem must be set together") {
			t.Fatalf("panic=%q", msg)
		}
	}()
	newCoordinatorTLSServer(t, func(c *config.Config) {
		c.Coordinator.BuyerURL = "https://127.0.0.1:1"
		c.Coordinator.ClientCertPEM = testcerts.NewClient(t).CertBase64()
	})
}

func TestNewUsesTheParsedCoordinatorTLSConfig(t *testing.T) {
	cert := testcerts.NewClient(t)
	c := config.CoordinatorConfig{ClientCertPEM: cert.CertBase64(), ClientKeyPEM: cert.KeyBase64()}
	parsed, err := c.TLSClientConfig()
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	cfg.Auth.KeyHashSecret = "test-key-hash-secret"
	cfg.Coordinator.ServiceToken = "service-token"
	cfg.Storage.DBPath = filepath.Join(t.TempDir(), "gateway.db")
	cfg.Coordinator.ClientCertPEM = c.ClientCertPEM
	cfg.Coordinator.ClientKeyPEM = c.ClientKeyPEM
	store, err := sqlite.Open(context.Background(), cfg.Storage.DBPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	s := New(cfg, store, fakeOAuth{}, WithNow(fixedNow), WithCoordinatorTLSConfig(parsed))
	tr, ok := s.coordinatorBillingTransport.(*http.Transport)
	if !ok || tr.TLSClientConfig == nil {
		t.Fatal("routed-billing transport has no TLS config")
	}
	// A per-transport copy (net/http writes NextProtos into it) of the config
	// handed to New: same certificate, not the same struct.
	if tr.TLSClientConfig == parsed {
		t.Fatal("routed-billing transport shares the TLS config struct handed to New")
	}
	if len(tr.TLSClientConfig.Certificates) != 1 || !bytes.Equal(tr.TLSClientConfig.Certificates[0].Certificate[0], parsed.Certificates[0].Certificate[0]) {
		t.Fatal("routed-billing transport does not carry the certificate handed to New")
	}
}
