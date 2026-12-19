package rollup

import (
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	statsmigrations "github.com/augstar/macprovider-coordinator/internal/stats/migrations"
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
	// Buckets + two partial edges + dirty part + multi-row part.
	if n := strings.Count(q, "UNION ALL"); n != 4 {
		t.Fatalf("UNION ALL count = %d, want 4:\n%s", n, q)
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

// bucketDefinition is everything that decides bucket contents for a source.
func bucketDefinition(src hourlySource) string {
	return strings.Join([]string{src.table, src.tsCol, src.qualify, src.providerCol,
		src.promptExpr, src.complExpr, src.creditsExpr, src.multiTable}, "\n")
}

// TestBucketDefinitionPinned fails when the bucket definition changes without
// a version bump. Changing it means: bump bucketDefinitionVersion, add a
// migration that updates v_version in stats_rollup_install_hourly_buckets()
// (and the trigger WHEN lists if needed) and re-runs it, then update the
// pinned hashes here.
func TestBucketDefinitionPinned(t *testing.T) {
	pinned := map[string]string{
		"lrc":    "7c689b082fa3ffd4a7a864d2d8ea40924929b908837145a76c0f567685750b2c",
		"routed": "b026c9a0e8d497ae61b21a310fd548dbde9874fe853668035167d2532ab717ef",
	}
	for _, src := range []hourlySource{lrcSource, routedSource} {
		sum := sha256.Sum256([]byte(bucketDefinition(src)))
		got := hex.EncodeToString(sum[:])
		if pinned[src.name] != got {
			t.Errorf("%s bucket definition changed (hash %s) at version %d: bump bucketDefinitionVersion and re-install in a new migration", src.name, got, bucketDefinitionVersion)
		}
	}
}

func migration037(t *testing.T) string {
	t.Helper()
	all, err := statsmigrations.All()
	if err != nil {
		t.Fatalf("migrations: %v", err)
	}
	for _, m := range all {
		if m.Version == 37 {
			return m.SQL
		}
	}
	t.Fatal("migration 037 missing")
	return ""
}

// The SQL keeps its own copies of the lrc qualify rule (multi-request list);
// they must match the Go predicate.
func TestMigrationQualifyMatchesGo(t *testing.T) {
	body := migration037(t)
	want := strings.ReplaceAll(lrcSource.qualify, lrcSource.alias+".", "")
	if got := strings.Count(body, want); got < 2 {
		t.Fatalf("migration 037 has %d copies of the lrc qualify rule %q, want 2 (sync function and install)", got, want)
	}
}

// TestTriggersWatchEveryBucketColumn: an update to any column the buckets
// read must mark the hour dirty, so the UPDATE trigger's WHEN clause must
// list it. request_id is read by the request count.
func TestTriggersWatchEveryBucketColumn(t *testing.T) {
	body := migration037(t)
	for _, src := range []hourlySource{lrcSource, routedSource} {
		re := regexp.MustCompile(`\b` + src.alias + `\.([a-z_]+)`)
		cols := map[string]bool{"request_id": true}
		for _, m := range re.FindAllStringSubmatch(bucketDefinition(src), -1) {
			cols[m[1]] = true
		}
		for col := range cols {
			want := "OLD." + col + " IS DISTINCT FROM NEW." + col
			if !strings.Contains(body, want) {
				t.Errorf("%s: trigger WHEN clause does not watch %q (need %q)", src.name, col, want)
			}
		}
		for _, trg := range src.triggers {
			if !strings.Contains(body, "CREATE TRIGGER "+trg) {
				t.Errorf("%s: migration does not create trigger %s", src.name, trg)
			}
		}
	}
	m := regexp.MustCompile(`v_version CONSTANT INTEGER := (\d+);`).FindStringSubmatch(body)
	if m == nil || m[1] != strconv.Itoa(bucketDefinitionVersion) {
		t.Fatalf("migration install version %v != bucketDefinitionVersion %d", m, bucketDefinitionVersion)
	}
}
