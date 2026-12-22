package router

import (
	"crypto/tls"
	"fmt"
	"net/http"
)

// WithCoordinatorTLSConfig hands New the coordinator TLS client configuration
// that cmd/gateway already parsed from coordinator.client_cert_pem /
// client_key_pem (config.CoordinatorConfig.TLSClientConfig), so the key pair
// is parsed once. nil means "parse it from the config".
func WithCoordinatorTLSConfig(cfg *tls.Config) Option {
	return func(s *Server) {
		s.coordinatorTLS = cfg
	}
}

// WithCoordinatorBillingTransportWrapper wraps the transport of the
// routed-billing client (admit, close, FLOP proofs) and of the longer-timeout
// billing calls. cmd/gateway uses it to put them behind the same
// coordinator retry transport as the main coordinator client, so a
// coordinator restart of a few seconds does not fail routed and TEE
// requests. The wrapper must only retry what is safe to re-send.
func WithCoordinatorBillingTransportWrapper(wrap func(http.RoundTripper) http.RoundTripper) Option {
	return func(s *Server) {
		s.coordinatorBillingWrap = wrap
	}
}

// wrapCoordinatorBillingTransport applies the billing transport wrapper, if
// any, to the pooled billing transport applyCoordinatorClientCert installed
// (the default transport only for a Server built without New) and hands the
// result to the routed-billing client.
func (s *Server) wrapCoordinatorBillingTransport() {
	if s.coordinatorBillingWrap == nil {
		return
	}
	base := s.coordinatorBillingTransport
	if base == nil {
		base = http.DefaultTransport
	}
	wrapped := s.coordinatorBillingWrap(base)
	if wrapped == nil {
		return
	}
	s.coordinatorBillingTransport = wrapped
	if s.routerBackend != nil && s.routerBackend.billingClient != nil {
		cloned := *s.routerBackend.billingClient
		cloned.Transport = wrapped
		s.routerBackend.billingClient = &cloned
	}
}

// applyCoordinatorClientCert gives the routed-billing client (admit/close and
// the FLOP proof worker, both on the coordinator buyer URL) a transport that
// presents the configured coordinator client certificate. The main
// coordinator client gets the same TLS configuration in cmd/gateway
// (newCoordinatorClient). With no certificate configured the billing
// transport is the same pooled transport without a client certificate.
// Timeouts and redirect policy of the billing client are kept.
//
// It fails closed: a configured but unusable certificate panics, so the
// gateway does not start with coordinator calls that would go out without
// it. config.Load and cmd/gateway reject such a configuration first, with an
// error, so this is reached only by a caller that skipped them.
func (s *Server) applyCoordinatorClientCert() {
	tlsCfg := s.coordinatorTLS
	if tlsCfg == nil {
		var err error
		tlsCfg, err = s.cfg.Coordinator.TLSClientConfig()
		if err != nil {
			panic(fmt.Sprintf("router.New: %v", err))
		}
	}
	// The billing transport is always a pooled clone (outbound.NewTransport):
	// admit/close calls all go to one coordinator host, and the default
	// transport keeps only 2 idle connections per host.
	tr := cloneTransportWithHeaderTimeout(0)
	if tlsCfg != nil {
		s.coordinatorTLS = tlsCfg
		// A copy per transport: net/http (HTTP/2 setup) writes NextProtos
		// into the transport's TLS config, so it must not be shared.
		tr.TLSClientConfig = tlsCfg.Clone()
	}
	s.coordinatorBillingTransport = tr
	if s.routerBackend != nil && s.routerBackend.billingClient != nil {
		cloned := *s.routerBackend.billingClient
		cloned.Transport = tr
		s.routerBackend.billingClient = &cloned
	}
}

// CoordinatorBillingTransport returns the transport the routed and media
// billing clients use for coordinator calls, so wiring tests can check that
// the billing transport wrapper was applied.
func (s *Server) CoordinatorBillingTransport() http.RoundTripper {
	if s.routerBackend != nil && s.routerBackend.billingClient != nil && s.routerBackend.billingClient.Transport != nil {
		return s.routerBackend.billingClient.Transport
	}
	return s.coordinatorBillingTransport
}
