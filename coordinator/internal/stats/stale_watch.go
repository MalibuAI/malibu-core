package stats

import (
	"sync"
	"time"

	"github.com/rs/zerolog"
)

// staleSustainedAfter is how long an endpoint must keep serving
// stats_stale 503s before staleWatch logs an error.
const staleSustainedAfter = 2 * time.Minute

// staleSustainedRepeat spaces repeated error logs while the outage lasts.
const staleSustainedRepeat = time.Minute

// staleWatch turns per-request stale probes into one alertable signal:
// event "stats_stale_sustained" at error level once an endpoint has been
// stale for longer than staleSustainedAfter, repeated every
// staleSustainedRepeat while it stays stale, and "stats_stale_recovered"
// when the first fresh probe follows a sustained outage. Short flaps stay
// silent. The zero value is ready to use.
type staleWatch struct {
	mu         sync.Mutex
	staleSince time.Time
	lastAlert  time.Time
	latest     time.Time
}

// observe records one probe result for endpoint at now.
func (w *staleWatch) observe(logger zerolog.Logger, endpoint string, stale bool, now, snapshotGen time.Time) {
	w.mu.Lock()
	defer w.mu.Unlock()
	// Concurrent requests can arrive out of order; a probe older than one
	// already seen carries no new information.
	if now.Before(w.latest) {
		return
	}
	w.latest = now
	if !stale {
		if !w.staleSince.IsZero() && !w.lastAlert.IsZero() {
			logger.Info().
				Str("event", "stats_stale_recovered").
				Str("endpoint", endpoint).
				Int64("stale_for_ms", now.Sub(w.staleSince).Milliseconds()).
				Msg("stats endpoint serving fresh data again")
		}
		w.staleSince, w.lastAlert = time.Time{}, time.Time{}
		return
	}
	if w.staleSince.IsZero() {
		w.staleSince = now
		return
	}
	staleFor := now.Sub(w.staleSince)
	if staleFor <= staleSustainedAfter {
		return
	}
	if !w.lastAlert.IsZero() && now.Sub(w.lastAlert) < staleSustainedRepeat {
		return
	}
	w.lastAlert = now
	ev := logger.Error().
		Str("event", "stats_stale_sustained").
		Str("endpoint", endpoint).
		Int64("stale_for_ms", staleFor.Milliseconds())
	if !snapshotGen.IsZero() {
		ev = ev.Int64("generated_at_age_ms", now.Sub(snapshotGen).Milliseconds())
	}
	ev.Msg("stats endpoint has served stats_stale 503 for over 2 minutes")
}
