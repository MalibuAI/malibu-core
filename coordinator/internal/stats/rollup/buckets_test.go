package rollup

import (
	"strings"
	"testing"
	"time"
)

func TestHourEdges(t *testing.T) {
	h := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	if got := ceilHour(h); !got.Equal(h) {
		t.Fatalf("ceilHour(exact) = %v", got)
	}
	if got := ceilHour(h.Add(time.Microsecond)); !got.Equal(h.Add(time.Hour)) {
		t.Fatalf("ceilHour(+1us) = %v", got)
	}
	if got := floorHour(h.Add(59 * time.Minute)); !got.Equal(h) {
		t.Fatalf("floorHour = %v", got)
	}
}

func TestUnixLowerBound(t *testing.T) {
	if b := unixLowerBound(0); b.ok {
		t.Fatal("0 must mean unbounded")
	}
	b := unixLowerBound(1_700_000_000)
	if !b.ok || b.t.Unix() != 1_700_000_000 || b.t.Location() != time.UTC {
		t.Fatalf("bound = %+v", b)
	}
}

func TestBuildWindowQueryShapes(t *testing.T) {
	lo := at(time.Date(2026, 12, 1, 10, 15, 0, 0, time.UTC))
	hi := at(time.Date(2026, 12, 2, 10, 45, 0, 0, time.UTC))

	raw, args := buildWindowQuery(lrcSource, groupProvider, lo, hi, "", false)
	if strings.Contains(raw, "stats_lrc_hourly") || len(args) != 2 {
		t.Fatalf("raw query uses buckets or wrong args (%d): %s", len(args), raw)
	}
	if strings.Contains(raw, "EXTRACT(EPOCH") {
		t.Fatal("raw query must use sargable time predicates")
	}

	q, _ := buildWindowQuery(lrcSource, groupProvider, lo, hi, "", true)
	for _, want := range []string{"stats_lrc_hourly h", "stats_rollup_hourly_dirty", "UNION ALL", authenticatedProvidersRelation} {
		if !strings.Contains(q, want) {
			t.Fatalf("bucket query missing %q:\n%s", want, q)
		}
	}
	// Two partial edges + buckets + dirty part.
	if n := strings.Count(q, "UNION ALL"); n != 3 {
		t.Fatalf("UNION ALL count = %d, want 3:\n%s", n, q)
	}

	// Window inside one hour: raw only.
	in, _ := buildWindowQuery(lrcSource, groupTotal, lo, at(lo.t.Add(10*time.Minute)), "", true)
	if strings.Contains(in, "stats_lrc_hourly") {
		t.Fatalf("sub-hour window must not read buckets:\n%s", in)
	}

	// Unbounded window: no edges.
	all, _ := buildWindowQuery(routedSource, groupTotal, timeBound{}, timeBound{}, "", true)
	if n := strings.Count(all, "UNION ALL"); n != 1 {
		t.Fatalf("unbounded UNION ALL count = %d, want 1:\n%s", n, all)
	}
	if strings.Contains(all, authenticatedProvidersRelation) {
		t.Fatal("routed source has no provider auth join")
	}
}
