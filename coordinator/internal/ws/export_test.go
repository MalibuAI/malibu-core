package ws

import (
	"net/http"
	"time"

	"github.com/augstar/macprovider/verify/tdxdcap"
)

// RemoteIPForUnauthSemaphoreExport exposes remoteIPForUnauthSemaphore for
// external _test packages. M1-4 follow-up regression coverage.
func RemoteIPForUnauthSemaphoreExport(remoteAddr string, header http.Header) string {
	return remoteIPForUnauthSemaphore(remoteAddr, header)
}

// WithBeforeHandshakeAckSendForTest runs fn just before the handshake ack is
// enqueued, so ordering tests can widen the ack-build window.
func WithBeforeHandshakeAckSendForTest(fn func()) Option {
	return func(s *Server) { s.beforeHandshakeAckSend = fn }
}

// WithPrivacyPostureChallengeSentForTest runs fn after each posture
// challenge is enqueued on a provider session.
func WithPrivacyPostureChallengeSentForTest(fn func()) Option {
	return func(s *Server) { s.privacyPostureChallengeSent = fn }
}

// RunProviderTokenCustodySweepForTest runs one SPEC-003 FR-C9.4(f) sweep
// without waiting for the ticker.
func (s *Server) RunProviderTokenCustodySweepForTest() {
	s.runProviderTokenCustodySweep()
}

// WithTEEQuoteVerifierForTest replaces the DCAP quote verifier used by TEE
// admission (malibu-core#40) so handshake tests can drive a bound quote.
func WithTEEQuoteVerifierForTest(fn func(raw []byte, now time.Time) (*tdxdcap.Result, error)) Option {
	return func(s *Server) { s.teeVerifier = fn }
}
