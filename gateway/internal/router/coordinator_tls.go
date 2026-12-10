package router

import (
	"log/slog"
)

// applyCoordinatorClientCert gives the routed-billing client (admit/close and
// the FLOP proof worker, both on the coordinator buyer URL) a transport that
// presents the configured coordinator client certificate. The main
// coordinator client gets the same TLS configuration in cmd/gateway
// (newCoordinatorClient). Nothing changes when no certificate is configured.
// Timeouts and redirect policy of the billing client are kept.
func (s *Server) applyCoordinatorClientCert() {
	tlsCfg, err := s.cfg.Coordinator.TLSClientConfig()
	if err != nil {
		// Load/Validate already refuse this configuration.
		slog.Error("coordinator client certificate unusable; routed billing keeps the default transport", "error", err)
		return
	}
	if tlsCfg == nil {
		return
	}
	tr := cloneTransportWithHeaderTimeout(0)
	tr.TLSClientConfig = tlsCfg
	s.coordinatorBillingTransport = tr
	if s.routerBackend != nil && s.routerBackend.billingClient != nil {
		cloned := *s.routerBackend.billingClient
		cloned.Transport = tr
		s.routerBackend.billingClient = &cloned
	}
}
