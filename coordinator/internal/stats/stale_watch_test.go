package stats

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"
)

func TestStaleWatchAlertsOnlyOnSustainedStale(t *testing.T) {
	var buf bytes.Buffer
	logger := zerolog.New(&buf)
	var w staleWatch
	start := time.Unix(10_000, 0)
	gen := start.Add(-2 * time.Minute)

	// A short flap that recovers inside two minutes stays silent.
	w.observe(logger, "overview", true, start, gen)
	w.observe(logger, "overview", true, start.Add(90*time.Second), gen)
	w.observe(logger, "overview", false, start.Add(100*time.Second), start.Add(100*time.Second))
	if buf.Len() != 0 {
		t.Fatalf("short flap logged: %s", buf.String())
	}

	// Sustained: stale from t0, still stale past two minutes.
	t0 := start.Add(200 * time.Second)
	w.observe(logger, "overview", true, t0, gen)
	w.observe(logger, "overview", true, t0.Add(2*time.Minute), gen)
	if buf.Len() != 0 {
		t.Fatalf("logged at exactly two minutes: %s", buf.String())
	}
	w.observe(logger, "overview", true, t0.Add(2*time.Minute+time.Second), gen)
	if n := strings.Count(buf.String(), "stats_stale_sustained"); n != 1 {
		t.Fatalf("sustained alerts = %d, want 1: %s", n, buf.String())
	}
	if !strings.Contains(buf.String(), `"level":"error"`) || !strings.Contains(buf.String(), `"endpoint":"overview"`) {
		t.Fatalf("alert missing level/endpoint: %s", buf.String())
	}
	// Repeats are spaced one minute apart.
	w.observe(logger, "overview", true, t0.Add(2*time.Minute+30*time.Second), gen)
	if n := strings.Count(buf.String(), "stats_stale_sustained"); n != 1 {
		t.Fatalf("repeat inside a minute: %d alerts", n)
	}
	w.observe(logger, "overview", true, t0.Add(3*time.Minute+2*time.Second), gen)
	if n := strings.Count(buf.String(), "stats_stale_sustained"); n != 2 {
		t.Fatalf("repeat after a minute: %d alerts, want 2", n)
	}
	// An out-of-order fresh probe from an older request does not reset it.
	w.observe(logger, "overview", false, t0.Add(time.Minute), t0.Add(time.Minute))
	if strings.Contains(buf.String(), "stats_stale_recovered") {
		t.Fatalf("out-of-order probe reset the outage: %s", buf.String())
	}
	// Recovery after an alert is logged once.
	w.observe(logger, "overview", false, t0.Add(4*time.Minute), t0.Add(4*time.Minute))
	w.observe(logger, "overview", false, t0.Add(5*time.Minute), t0.Add(5*time.Minute))
	if n := strings.Count(buf.String(), "stats_stale_recovered"); n != 1 {
		t.Fatalf("recovered logs = %d, want 1: %s", n, buf.String())
	}
}
