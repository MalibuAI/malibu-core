package router

import (
	"crypto/tls"
	"fmt"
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

// applyCoordinatorClientCert gives the routed-billing client (admit/close and
// the FLOP proof worker, both on the coordinator buyer URL) a transport that
// presents the configured coordinator client certificate. The main
// coordinator client gets the same TLS configuration in cmd/gateway
// (newCoordinatorClient). Nothing changes when no certificate is configured.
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
	if tlsCfg == nil {
		return
	}
	s.coordinatorTLS = tlsCfg
	tr := cloneTransportWithHeaderTimeout(0)
	// A copy per transport: net/http (HTTP/2 setup) writes NextProtos into
	// the transport's TLS config, so it must not be shared.
	tr.TLSClientConfig = tlsCfg.Clone()
	s.coordinatorBillingTransport = tr
	if s.routerBackend != nil && s.routerBackend.billingClient != nil {
		cloned := *s.routerBackend.billingClient
		cloned.Transport = tr
		s.routerBackend.billingClient = &cloned
	}
}
