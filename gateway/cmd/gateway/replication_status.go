package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/augstar/macprovider-gateway/internal/replica"
)

type dbReplicaStatus struct {
	Verified   bool
	VerifiedAt time.Time
	// VerifiedPassStart is when the last verified pass started: every
	// primary write committed before it is in the copy.
	VerifiedPassStart time.Time
	LastPassDuration  time.Duration
	Stopped           bool
	Retired           bool
	LastError         string
}

type certReplicaStatus struct {
	Enabled          bool
	Verified         bool
	VerifiedAt       time.Time
	Files            int
	LastPassDuration time.Duration
	LastError        string
}

type standbyStatus struct {
	mu             sync.RWMutex
	version        string
	dbs            map[string]*dbReplicaStatus
	certs          certReplicaStatus
	manifestParity bool
	servingParity  bool
	certsParity    bool
	manifestError  string
	manifestSeen   bool
	// journal is the settlement journal mirror (nil when
	// envJournalReplication is off). Set before the listener starts.
	journal *replica.JournalFollower
}

func newStandbyStatus(dbNames []string, certsEnabled bool, ver string) *standbyStatus {
	dbs := make(map[string]*dbReplicaStatus, len(dbNames))
	for _, name := range dbNames {
		dbs[name] = &dbReplicaStatus{}
	}
	return &standbyStatus{
		version: ver,
		dbs:     dbs,
		certs:   certReplicaStatus{Enabled: certsEnabled},
	}
}

func (s *standbyStatus) recordDBPass(name string, verified bool, dur time.Duration, stopped bool, errCode string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, ok := s.dbs[name]
	if !ok {
		st = &dbReplicaStatus{}
		s.dbs[name] = st
	}
	st.LastPassDuration = dur
	st.Stopped = stopped
	st.Retired = false
	st.LastError = errCode
	if errCode == "" && verified {
		st.Verified = true
		st.VerifiedAt = time.Now().UTC()
	}
}

// recordDBVerifiedPassStart records when a verified pass of name started.
func (s *standbyStatus) recordDBVerifiedPassStart(name string, start time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if st, ok := s.dbs[name]; ok && st.Verified {
		st.VerifiedPassStart = start.UTC()
	}
}

// lastVerifiedPassStart returns when the last verified pass of name started
// (standby clock), so that every primary write committed before then is in
// the copy. ok is false before the first verified pass of this process.
func (s *standbyStatus) lastVerifiedPassStart(name string) (time.Time, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	st, ok := s.dbs[name]
	if !ok || st.VerifiedPassStart.IsZero() {
		return time.Time{}, false
	}
	return st.VerifiedPassStart, true
}

func (s *standbyStatus) recordDBRetired(name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, ok := s.dbs[name]
	if !ok {
		st = &dbReplicaStatus{}
		s.dbs[name] = st
	}
	st.Verified = false
	st.VerifiedAt = time.Time{}
	st.VerifiedPassStart = time.Time{}
	st.LastPassDuration = 0
	st.Stopped = false
	st.Retired = true
	st.LastError = "retired"
}

func (s *standbyStatus) recordCertPass(files int, verified bool, dur time.Duration, errCode string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.certs.LastPassDuration = dur
	s.certs.LastError = errCode
	if errCode == "" && verified {
		s.certs.Verified = true
		s.certs.VerifiedAt = time.Now().UTC()
		s.certs.Files = files
	}
}

func (s *standbyStatus) recordManifest(configParity, servingParity, certsParity bool, errCode string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.manifestSeen = true
	s.manifestParity = configParity
	s.servingParity = servingParity
	s.certsParity = certsParity
	s.manifestError = errCode
}

func (s *standbyStatus) sortedDBNamesLocked() []string {
	names := make([]string, 0, len(s.dbs))
	for k := range s.dbs {
		names = append(names, k)
	}
	sort.Strings(names)
	return names
}

type readyzDBPayload struct {
	Verified             bool     `json:"verified"`
	VerifiedAt           string   `json:"verified_at,omitempty"`
	LagSeconds           *float64 `json:"lag_seconds"`
	LastPassDurationSecs float64  `json:"last_pass_duration_seconds"`
	Stopped              bool     `json:"stopped"`
	Retired              bool     `json:"retired,omitempty"`
	LastError            string   `json:"last_error,omitempty"`
}

type readyzCertsPayload struct {
	Enabled              bool     `json:"enabled"`
	Verified             bool     `json:"verified"`
	VerifiedAt           string   `json:"verified_at,omitempty"`
	LagSeconds           *float64 `json:"lag_seconds"`
	Files                int      `json:"files"`
	LastPassDurationSecs float64  `json:"last_pass_duration_seconds"`
	LastError            string   `json:"last_error,omitempty"`
}

type standbyReadyzResponse struct {
	Status         string                     `json:"status"`
	Role           string                     `json:"role"`
	Version        string                     `json:"version"`
	ManifestParity *bool                      `json:"manifest_parity"`
	ServingParity  *bool                      `json:"serving_parity"`
	CertsParity    *bool                      `json:"certs_parity"`
	ManifestError  string                     `json:"manifest_error,omitempty"`
	Databases      map[string]readyzDBPayload `json:"databases"`
	Certs          readyzCertsPayload         `json:"certs"`
	// JournalReplica is the settlement journal mirror, top level: it is
	// never an entry of Databases (gateway-roll.sh requires each of those
	// verified) nor a parity key.
	JournalReplica *journalReplicaPayload `json:"journal_replica"`
}

func (s *standbyStatus) readyzPayload(now time.Time) standbyReadyzResponse {
	s.mu.RLock()
	defer s.mu.RUnlock()
	resp := standbyReadyzResponse{
		Status:    "standby",
		Role:      roleStandby,
		Version:   s.version,
		Databases: make(map[string]readyzDBPayload, len(s.dbs)),
	}
	if s.manifestSeen {
		mp, sp, cp := s.manifestParity, s.servingParity, s.certsParity
		resp.ManifestParity = &mp
		resp.ServingParity = &sp
		resp.CertsParity = &cp
		resp.ManifestError = s.manifestError
	}
	for name, st := range s.dbs {
		item := readyzDBPayload{
			Verified:             st.Verified,
			LastPassDurationSecs: st.LastPassDuration.Seconds(),
			Stopped:              st.Stopped,
			Retired:              st.Retired,
			LastError:            st.LastError,
		}
		if !st.VerifiedAt.IsZero() {
			item.VerifiedAt = st.VerifiedAt.Format(time.RFC3339)
			lag := now.Sub(st.VerifiedAt).Seconds()
			if lag < 0 {
				lag = 0
			}
			item.LagSeconds = &lag
		}
		resp.Databases[name] = item
	}
	resp.Certs = readyzCertsPayload{
		Enabled:              s.certs.Enabled,
		Verified:             s.certs.Verified,
		Files:                s.certs.Files,
		LastPassDurationSecs: s.certs.LastPassDuration.Seconds(),
		LastError:            s.certs.LastError,
	}
	if !s.certs.VerifiedAt.IsZero() {
		resp.Certs.VerifiedAt = s.certs.VerifiedAt.Format(time.RFC3339)
		lag := now.Sub(s.certs.VerifiedAt).Seconds()
		if lag < 0 {
			lag = 0
		}
		resp.Certs.LagSeconds = &lag
	}
	resp.JournalReplica = journalReplicaStatus(s.journal, now)
	return resp
}

func boolGauge(v bool) int {
	if v {
		return 1
	}
	return 0
}

func (s *standbyStatus) prometheus(now time.Time) string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var b strings.Builder
	b.WriteString("# HELP gateway_replication_role Current replication role (1 = active role).\n")
	b.WriteString("# TYPE gateway_replication_role gauge\n")
	b.WriteString("gateway_replication_role{role=\"standby\"} 1\n")

	b.WriteString("# HELP gateway_replication_manifest_parity Whether standby and primary configured database lists match (1 = match, 0 = mismatch).\n")
	b.WriteString("# TYPE gateway_replication_manifest_parity gauge\n")
	b.WriteString("# HELP gateway_replication_serving_parity Whether all standby-configured databases are currently served by primary (1 = yes, 0 = no).\n")
	b.WriteString("# TYPE gateway_replication_serving_parity gauge\n")
	b.WriteString("# HELP gateway_replication_certs_parity Whether primary and standby cert replication settings match (1 = match, 0 = mismatch).\n")
	b.WriteString("# TYPE gateway_replication_certs_parity gauge\n")
	if s.manifestSeen {
		fmt.Fprintf(&b, "gateway_replication_manifest_parity %d\n", boolGauge(s.manifestParity))
		fmt.Fprintf(&b, "gateway_replication_serving_parity %d\n", boolGauge(s.servingParity))
		fmt.Fprintf(&b, "gateway_replication_certs_parity %d\n", boolGauge(s.certsParity))
	}

	b.WriteString("# HELP gateway_replication_verified Whether the standby copy has verified against a primary snapshot (1 = yes, 0 = no).\n")
	b.WriteString("# TYPE gateway_replication_verified gauge\n")
	b.WriteString("# HELP gateway_replication_lag_seconds Seconds since the last verified replication pass.\n")
	b.WriteString("# TYPE gateway_replication_lag_seconds gauge\n")
	b.WriteString("# HELP gateway_replication_last_pass_duration_seconds Duration of the most recent replication pass.\n")
	b.WriteString("# TYPE gateway_replication_last_pass_duration_seconds gauge\n")
	b.WriteString("# HELP gateway_replication_stopped Whether following this database stopped awaiting operator action (1 = stopped).\n")
	b.WriteString("# TYPE gateway_replication_stopped gauge\n")
	b.WriteString("# HELP gateway_replication_retired Whether this database is explicitly retired on the primary (1 = retired).\n")
	b.WriteString("# TYPE gateway_replication_retired gauge\n")
	for _, name := range s.sortedDBNamesLocked() {
		st := s.dbs[name]
		fmt.Fprintf(&b, "gateway_replication_verified{db=%q} %d\n", name, boolGauge(st.Verified))
		if !st.VerifiedAt.IsZero() {
			lag := now.Sub(st.VerifiedAt).Seconds()
			if lag < 0 {
				lag = 0
			}
			fmt.Fprintf(&b, "gateway_replication_lag_seconds{db=%q} %.3f\n", name, lag)
		}
		fmt.Fprintf(&b, "gateway_replication_last_pass_duration_seconds{db=%q} %.3f\n", name, st.LastPassDuration.Seconds())
		fmt.Fprintf(&b, "gateway_replication_stopped{db=%q} %d\n", name, boolGauge(st.Stopped))
		fmt.Fprintf(&b, "gateway_replication_retired{db=%q} %d\n", name, boolGauge(st.Retired))
	}
	if s.certs.Enabled {
		b.WriteString("# HELP gateway_replication_certs_verified Whether replicated TLS certificates verified against the primary bundle (1 = yes, 0 = no).\n")
		b.WriteString("# TYPE gateway_replication_certs_verified gauge\n")
		fmt.Fprintf(&b, "gateway_replication_certs_verified %d\n", boolGauge(s.certs.Verified))
		b.WriteString("# HELP gateway_replication_certs_files Number of verified replicated TLS certificate files.\n")
		b.WriteString("# TYPE gateway_replication_certs_files gauge\n")
		fmt.Fprintf(&b, "gateway_replication_certs_files %d\n", s.certs.Files)
		b.WriteString("# HELP gateway_replication_certs_last_pass_duration_seconds Duration of the most recent certificate replication pass.\n")
		b.WriteString("# TYPE gateway_replication_certs_last_pass_duration_seconds gauge\n")
		fmt.Fprintf(&b, "gateway_replication_certs_last_pass_duration_seconds %.3f\n", s.certs.LastPassDuration.Seconds())
		if !s.certs.VerifiedAt.IsZero() {
			lag := now.Sub(s.certs.VerifiedAt).Seconds()
			if lag < 0 {
				lag = 0
			}
			b.WriteString("# HELP gateway_replication_certs_lag_seconds Seconds since the last verified certificate replication pass.\n")
			b.WriteString("# TYPE gateway_replication_certs_lag_seconds gauge\n")
			fmt.Fprintf(&b, "gateway_replication_certs_lag_seconds %.3f\n", lag)
		}
	}
	journalReplicaMetrics(&b, s.journal, now)
	return b.String()
}

func (s *standbyStatus) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/readyz", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Cache-Control", "no-store")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		// Standby MUST always answer 503 on /readyz so Caddy never binds :443.
		w.WriteHeader(http.StatusServiceUnavailable)
		if r.Method == http.MethodHead {
			return
		}
		_ = json.NewEncoder(w).Encode(s.readyzPayload(time.Now().UTC()))
	})
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Cache-Control", "no-store")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusOK)
		if r.Method == http.MethodHead {
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"status": "ok", "role": roleStandby, "version": s.version})
	})
	mux.HandleFunc("/metrics", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write([]byte(s.prometheus(time.Now().UTC())))
	})
	return mux
}

// primaryReplicationMetrics formats Prometheus gauges for a replication primary
// (exposed only on operator-authorized /admin/metrics or loopback /metrics).
func primaryReplicationMetrics(sources map[string]*replica.Source, adopter *journalAdopter, now time.Time) string {
	names := make([]string, 0, len(sources))
	for name := range sources {
		names = append(names, name)
	}
	sort.Strings(names)
	var b strings.Builder
	b.WriteString("# HELP gateway_replication_role Current replication role (1 = active role).\n")
	b.WriteString("# TYPE gateway_replication_role gauge\n")
	b.WriteString("gateway_replication_role{role=\"primary\"} 1\n")
	b.WriteString("# HELP gateway_replication_source_serving Whether this primary database is currently served over the peer channel.\n")
	b.WriteString("# TYPE gateway_replication_source_serving gauge\n")
	b.WriteString("# HELP gateway_replication_source_hash_duration_seconds Duration of the most recent full-database hash pass on the primary.\n")
	b.WriteString("# TYPE gateway_replication_source_hash_duration_seconds gauge\n")
	b.WriteString("# HELP gateway_replication_source_full_hashes_total Total full-database hash passes computed by the primary since start.\n")
	b.WriteString("# TYPE gateway_replication_source_full_hashes_total counter\n")
	b.WriteString("# HELP gateway_replication_source_last_hash_timestamp_seconds Unix timestamp when the most recent full-database hash finished.\n")
	b.WriteString("# TYPE gateway_replication_source_last_hash_timestamp_seconds gauge\n")
	b.WriteString("# HELP gateway_replication_source_incremental_passes_total Total WAL-tracked incremental hash passes computed by the primary since start.\n")
	b.WriteString("# TYPE gateway_replication_source_incremental_passes_total counter\n")
	b.WriteString("# HELP gateway_replication_source_incremental_duration_seconds Duration of the most recent WAL-tracked incremental hash pass on the primary.\n")
	b.WriteString("# TYPE gateway_replication_source_incremental_duration_seconds gauge\n")
	b.WriteString("# HELP gateway_replication_source_tracking Whether the primary knows every page changed since its last pass (1), or must hash the whole database (0).\n")
	b.WriteString("# TYPE gateway_replication_source_tracking gauge\n")
	b.WriteString("# HELP gateway_replication_source_tracking_lost_total Times page tracking was lost since start, by reason.\n")
	b.WriteString("# TYPE gateway_replication_source_tracking_lost_total counter\n")
	b.WriteString("# HELP gateway_replication_source_hash_mismatches_total Full hashes that disagreed with the tracked pages: a change was missed.\n")
	b.WriteString("# TYPE gateway_replication_source_hash_mismatches_total counter\n")
	b.WriteString("# HELP gateway_replication_source_snapshot_open_seconds How long the most recent pass held its read snapshot, streaming included.\n")
	b.WriteString("# TYPE gateway_replication_source_snapshot_open_seconds gauge\n")
	b.WriteString("# HELP gateway_replication_source_snapshot_open_max_seconds Longest time a pass held its read snapshot since start.\n")
	b.WriteString("# TYPE gateway_replication_source_snapshot_open_max_seconds gauge\n")
	for _, name := range names {
		src := sources[name]
		if src == nil {
			continue
		}
		dur, end, count := src.HashStats()
		incrDur, _, incrCount := src.IncrementalStats()
		fmt.Fprintf(&b, "gateway_replication_source_serving{db=%q} 1\n", name)
		fmt.Fprintf(&b, "gateway_replication_source_hash_duration_seconds{db=%q} %.3f\n", name, dur.Seconds())
		fmt.Fprintf(&b, "gateway_replication_source_full_hashes_total{db=%q} %d\n", name, count)
		if !end.IsZero() {
			fmt.Fprintf(&b, "gateway_replication_source_last_hash_timestamp_seconds{db=%q} %.3f\n", name, float64(end.UnixNano())/1e9)
		}
		fmt.Fprintf(&b, "gateway_replication_source_incremental_passes_total{db=%q} %d\n", name, incrCount)
		fmt.Fprintf(&b, "gateway_replication_source_incremental_duration_seconds{db=%q} %.3f\n", name, incrDur.Seconds())
		ts := src.TrackingStats()
		tracking := 0
		if ts.Tracking {
			tracking = 1
		}
		fmt.Fprintf(&b, "gateway_replication_source_tracking{db=%q} %d\n", name, tracking)
		reasons := make([]string, 0, len(ts.Losses))
		for why := range ts.Losses {
			reasons = append(reasons, why)
		}
		sort.Strings(reasons)
		for _, why := range reasons {
			fmt.Fprintf(&b, "gateway_replication_source_tracking_lost_total{db=%q,reason=%q} %d\n", name, why, ts.Losses[why])
		}
		fmt.Fprintf(&b, "gateway_replication_source_hash_mismatches_total{db=%q} %d\n", name, ts.Mismatches)
		fmt.Fprintf(&b, "gateway_replication_source_snapshot_open_seconds{db=%q} %.3f\n", name, ts.SnapshotLast.Seconds())
		fmt.Fprintf(&b, "gateway_replication_source_snapshot_open_max_seconds{db=%q} %.3f\n", name, ts.SnapshotLongest.Seconds())
	}
	adopter.metrics(&b, now)
	return b.String()
}
