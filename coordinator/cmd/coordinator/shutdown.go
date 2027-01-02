package main

import (
	"context"
	"errors"
	"net"
	"net/http"
	"time"

	"github.com/rs/zerolog"
)

const postHTTPShutdownTimeout = 5 * time.Second

// httpDrainGrace returns the quiet window before shutdown cancels remaining
// in-flight HTTP request contexts. Quick requests and billing writes finish
// undisturbed during the grace window; long-lived streaming requests then
// observe r.Context().Done(), cancel upstream relays, persist billing, and
// exit cleanly before the hard shutdown deadline.
func httpDrainGrace(timeout time.Duration) time.Duration {
	if timeout <= 0 {
		return 0
	}
	grace := timeout / 6
	if grace > 5*time.Second {
		grace = 5 * time.Second
	}
	return grace
}

// setServerBaseContext binds an HTTP server's per-request context root to ctx
// so shutdown can signal long-lived handlers after the grace window expires.
func setServerBaseContext(server *http.Server, ctx context.Context) {
	if server == nil || ctx == nil {
		return
	}
	server.BaseContext = func(net.Listener) context.Context { return ctx }
}

// waitChanOrContext reports whether done closed before ctx expired, checking
// done first so an already-closed channel never loses a select race to an
// already-expired context.
func waitChanOrContext(done <-chan struct{}, ctx context.Context) bool {
	select {
	case <-done:
		return true
	default:
	}
	select {
	case <-done:
		return true
	case <-ctx.Done():
		return false
	}
}

// shutdownHTTPServer retains a failed drain's status while forcing remaining
// HTTP connections closed. Hijacked provider sessions are closed separately by
// the caller, which must continue teardown even when the shared deadline expires.
func shutdownHTTPServer(ctx context.Context, server *http.Server, name string, logger zerolog.Logger) error {
	if err := server.Shutdown(ctx); err != nil {
		logger.Error().Err(err).Str("server", name).Msg("http shutdown failed; forcing connections closed")
		closeErr := server.Close()
		if closeErr != nil {
			logger.Error().Err(closeErr).Str("server", name).Msg("http force close failed")
		}
		return errors.Join(err, closeErr)
	}
	return nil
}
