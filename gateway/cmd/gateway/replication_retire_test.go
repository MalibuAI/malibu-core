package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/replica"
	"github.com/augstar/macprovider-gateway/internal/storage/sqlite"
)

func TestRetireDatabasesParsingAndValidation(t *testing.T) {
	okCases := map[string][]string{
		"":                        nil,
		"   ":                     nil,
		"seller":                  {"seller"},
		" seller , analytics ":    {"analytics", "seller"},
		"seller,seller,analytics": {"analytics", "seller"},
		"db_1,db-2,a0":            {"a0", "db-2", "db_1"},
	}
	for raw, want := range okCases {
		got, err := parseRetireDatabases(raw)
		if err != nil {
			t.Errorf("parseRetireDatabases(%q) unexpected error: %v", raw, err)
			continue
		}
		if !slices.Equal(got, want) {
			t.Errorf("parseRetireDatabases(%q) = %v, want %v", raw, got, want)
		}
	}

	badCases := []string{
		"gateway",
		"seller,gateway",
		"seller,",
		",seller",
		"seller,,analytics",
		",",
		"Seller",
		"seller.db",
		"seller db",
		"-seller",
		"_seller",
		"seller/1",
	}
	for _, raw := range badCases {
		if got, err := parseRetireDatabases(raw); err == nil {
			t.Errorf("parseRetireDatabases(%q) accepted -> %v", raw, got)
		}
	}

	// Rejected when replication role is off.
	if _, err := resolveReplicationOptions(envOf(map[string]string{
		envRetireDatabases: "seller",
	})); err == nil {
		t.Fatal("expected error when retire env set with role off")
	}

	// Populated via resolveReplicationOptions for standby, primary, and auto.
	for _, env := range []map[string]string{
		{
			envReplicationRole: roleStandby,
			envPeerKeySeed:     testSeed,
			envPeerURL:         "https://peer.example:9444",
			envRetireDatabases: "seller, analytics, seller",
		},
		{
			envReplicationRole: rolePrimary,
			envPeerKeySeed:     testSeed,
			envPeerListen:      "127.0.0.1:9444",
			envRetireDatabases: "seller, analytics, seller",
		},
		{
			envReplicationRole: roleAuto,
			envPeerKeySeed:     testSeed,
			envPeerListen:      "127.0.0.1:9444",
			envPeerURL:         "https://peer.example:9444",
			envStandbyListen:   "127.0.0.1:9443",
			envRetireDatabases: "seller, analytics, seller",
		},
	} {
		opts, err := resolveReplicationOptions(envOf(env))
		if err != nil {
			t.Fatalf("resolveReplicationOptions(%s) failed: %v", env[envReplicationRole], err)
		}
		if !slices.Equal(opts.RetireDatabases, []string{"analytics", "seller"}) {
			t.Fatalf("role=%s RetireDatabases = %v", env[envReplicationRole], opts.RetireDatabases)
		}
	}

	// validateRetireDatabases rejects mainDatabase, invalid names, duplicates, and overlap.
	dbs := map[string]string{"gateway": "/d/gateway.db", "seller": "/d/seller.db"}
	for _, bad := range [][]string{
		{"gateway"},
		{"seller"},
		{""},
		{"BAD"},
		{"analytics", "seller"},
		{"analytics", "analytics"},
	} {
		if err := validateRetireDatabases(replicationOptions{RetireDatabases: bad}, dbs); err == nil {
			t.Errorf("validateRetireDatabases(%v) accepted", bad)
		}
	}
	if err := validateRetireDatabases(replicationOptions{RetireDatabases: []string{"seller"}}, map[string]string{"gateway": "/d/gateway.db"}); err != nil {
		t.Fatalf("validateRetireDatabases valid case rejected: %v", err)
	}
}

func TestEvaluateManifestParity(t *testing.T) {
	tests := []struct {
		name          string
		manifest      replica.DatabasesManifest
		wantDBs       []string
		standbyRetire []string
		wantCerts     bool
		wantConfig    bool
		wantServing   bool
		wantCertMatch bool
		wantErr       string
		wantRetiredDB string
	}{
		{
			name: "standby retiring seller against primary serving gateway+seller",
			manifest: replica.DatabasesManifest{
				Configured: []string{"gateway", "seller"},
				Databases:  []string{"gateway", "seller"},
			},
			wantDBs:       []string{"gateway"},
			standbyRetire: []string{"seller"},
			wantConfig:    true,
			wantServing:   true,
			wantCertMatch: true,
		},
		{
			name: "old standby against new primary with retired seller",
			manifest: replica.DatabasesManifest{
				Configured: []string{"gateway"},
				Databases:  []string{"gateway"},
				Retired:    []string{"seller"},
			},
			wantDBs:       []string{"gateway", "seller"},
			wantConfig:    true,
			wantServing:   true,
			wantCertMatch: true,
			wantRetiredDB: "seller",
		},
		{
			name: "unrelated mismatch without retirement",
			manifest: replica.DatabasesManifest{
				Configured: []string{"gateway", "seller"},
				Databases:  []string{"gateway", "seller"},
			},
			wantDBs:       []string{"gateway"},
			wantConfig:    false,
			wantServing:   false,
			wantCertMatch: false,
			wantErr:       "config_mismatch",
		},
		{
			name: "invalid primary retired contains gateway",
			manifest: replica.DatabasesManifest{
				Configured: []string{"gateway"},
				Databases:  []string{"gateway"},
				Retired:    []string{"gateway"},
			},
			wantDBs:       []string{"gateway"},
			wantConfig:    false,
			wantServing:   false,
			wantCertMatch: false,
			wantErr:       "invalid_retired_manifest",
		},
		{
			name: "invalid primary retired overlaps configured",
			manifest: replica.DatabasesManifest{
				Configured: []string{"gateway", "seller"},
				Databases:  []string{"gateway", "seller"},
				Retired:    []string{"seller"},
			},
			wantDBs:       []string{"gateway"},
			wantConfig:    false,
			wantServing:   false,
			wantCertMatch: false,
			wantErr:       "invalid_retired_manifest",
		},
		{
			name: "invalid primary retired overlaps serving databases",
			manifest: replica.DatabasesManifest{
				Configured: []string{"gateway"},
				Databases:  []string{"gateway", "seller"},
				Retired:    []string{"seller"},
			},
			wantDBs:       []string{"gateway", "seller"},
			wantConfig:    false,
			wantServing:   false,
			wantCertMatch: false,
			wantErr:       "invalid_retired_manifest",
		},
		{
			name: "invalid primary retired blank name",
			manifest: replica.DatabasesManifest{
				Configured: []string{"gateway"},
				Databases:  []string{"gateway"},
				Retired:    []string{""},
			},
			wantDBs:       []string{"gateway"},
			wantConfig:    false,
			wantServing:   false,
			wantCertMatch: false,
			wantErr:       "invalid_retired_manifest",
		},
		{
			name: "invalid standby retire contains gateway",
			manifest: replica.DatabasesManifest{
				Configured: []string{"gateway"},
				Databases:  []string{"gateway"},
			},
			wantDBs:       []string{"gateway"},
			standbyRetire: []string{"gateway"},
			wantConfig:    false,
			wantServing:   false,
			wantCertMatch: false,
			wantErr:       "invalid_retire_config",
		},
		{
			name: "invalid standby retire overlaps wantDBs",
			manifest: replica.DatabasesManifest{
				Configured: []string{"gateway", "seller"},
				Databases:  []string{"gateway", "seller"},
			},
			wantDBs:       []string{"gateway", "seller"},
			standbyRetire: []string{"seller"},
			wantConfig:    false,
			wantServing:   false,
			wantCertMatch: false,
			wantErr:       "invalid_retire_config",
		},
		{
			name: "missing mainDatabase from primary configured",
			manifest: replica.DatabasesManifest{
				Configured: []string{"seller"},
				Databases:  []string{"seller"},
			},
			wantDBs:       []string{"gateway"},
			standbyRetire: []string{"seller"},
			wantConfig:    false,
			wantServing:   false,
			wantCertMatch: false,
			wantErr:       "config_mismatch",
		},
		{
			name: "non-retired db missing from primary serving",
			manifest: replica.DatabasesManifest{
				Configured: []string{"gateway", "seller"},
				Databases:  []string{"gateway"},
			},
			wantDBs:       []string{"gateway", "seller"},
			wantConfig:    true,
			wantServing:   false,
			wantCertMatch: true,
			wantErr:       "source_database_unavailable",
		},
		{
			name: "both primary and standby retire seller",
			manifest: replica.DatabasesManifest{
				Configured: []string{"gateway"},
				Databases:  []string{"gateway"},
				Retired:    []string{"seller"},
			},
			wantDBs:       []string{"gateway"},
			standbyRetire: []string{"seller"},
			wantConfig:    true,
			wantServing:   true,
			wantCertMatch: true,
			wantRetiredDB: "seller",
		},
		{
			name: "certs parity mismatch preserves retired set",
			manifest: replica.DatabasesManifest{
				Configured:   []string{"gateway"},
				Databases:    []string{"gateway"},
				Retired:      []string{"seller"},
				CertsEnabled: true,
			},
			wantDBs:       []string{"gateway", "seller"},
			wantCerts:     false,
			wantConfig:    true,
			wantServing:   true,
			wantCertMatch: false,
			wantErr:       "certs_parity_mismatch",
			wantRetiredDB: "seller",
		},
		{
			name: "duplicate configured entry rejected with active retire list",
			manifest: replica.DatabasesManifest{
				Configured: []string{"gateway", "gateway"},
				Databases:  []string{"gateway"},
				Retired:    []string{"seller"},
			},
			wantDBs:       []string{"gateway", "seller"},
			wantConfig:    false,
			wantServing:   false,
			wantCertMatch: false,
			wantErr:       "config_mismatch",
		},
		{
			name: "duplicate retired entry rejected",
			manifest: replica.DatabasesManifest{
				Configured: []string{"gateway"},
				Databases:  []string{"gateway"},
				Retired:    []string{"seller", "seller"},
			},
			wantDBs:       []string{"gateway", "seller"},
			wantConfig:    false,
			wantServing:   false,
			wantCertMatch: false,
			wantErr:       "invalid_retired_manifest",
		},
		{
			name: "missing mainDatabase from wantDBs",
			manifest: replica.DatabasesManifest{
				Configured: []string{"gateway", "seller"},
				Databases:  []string{"gateway", "seller"},
			},
			wantDBs:       []string{"seller"},
			wantConfig:    false,
			wantServing:   false,
			wantCertMatch: false,
			wantErr:       "config_mismatch",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := evaluateManifestParity(tc.manifest, tc.wantDBs, tc.standbyRetire, tc.wantCerts)
			if got.configMatch != tc.wantConfig || got.servingMatch != tc.wantServing || got.certsMatch != tc.wantCertMatch || got.errCode != tc.wantErr {
				t.Fatalf("got %+v, want config=%t serving=%t certs=%t err=%q",
					got, tc.wantConfig, tc.wantServing, tc.wantCertMatch, tc.wantErr)
			}
			if tc.wantRetiredDB != "" && !got.retired[tc.wantRetiredDB] {
				t.Fatalf("expected %q in retired set, got %v", tc.wantRetiredDB, got.retired)
			}
		})
	}
}

func TestStandbyRetireIntegration(t *testing.T) {
	t.Run("standby retiring seller follows gateway cleanly", func(t *testing.T) {
		ctx := context.Background()
		dir := t.TempDir()
		primaryGW := filepath.Join(dir, "p", "gateway.db")
		primarySeller := filepath.Join(dir, "p", "seller.db")
		standbyGW := filepath.Join(dir, "s", "gateway.db")
		for _, p := range []string{primaryGW, standbyGW} {
			if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
				t.Fatal(err)
			}
		}
		store, err := sqlite.Open(ctx, primaryGW)
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()
		sDB, err := sql.Open("sqlite", "file:"+primarySeller+"?_pragma=journal_mode(WAL)")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := sDB.Exec(`CREATE TABLE s(id INTEGER PRIMARY KEY)`); err != nil {
			_ = sDB.Close()
			t.Fatal(err)
		}
		_ = sDB.Close()

		gwSrc, err := startSource("gateway", primaryGW)
		if err != nil {
			t.Fatal(err)
		}
		sellerSrc, err := startSource("seller", primarySeller)
		if err != nil {
			t.Fatal(err)
		}

		peerAddr := freePort(t)
		statusAddr := freePort(t)
		primary, err := resolveReplicationOptions(envOf(map[string]string{
			envReplicationRole: rolePrimary,
			envPeerKeySeed:     testSeed,
			envPeerListen:      peerAddr,
		}))
		if err != nil {
			t.Fatal(err)
		}
		srv, err := startPeerServer(primary, map[string]*replica.Source{"gateway": gwSrc, "seller": sellerSrc}, "gateway", "seller")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = srv.Close() }()

		standby, err := resolveReplicationOptions(envOf(map[string]string{
			envReplicationRole:     roleStandby,
			envPeerKeySeed:         testSeed,
			envPeerURL:             "https://" + peerAddr,
			envStandbyListen:       statusAddr,
			envReplicationInterval: "5",
			envRetireDatabases:     "seller",
		}))
		if err != nil {
			t.Fatal(err)
		}
		runCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		done := make(chan int, 1)
		go func() { done <- runStandby(runCtx, standby, map[string]string{"gateway": standbyGW}) }()

		var readyz standbyReadyzResponse
		deadline := time.Now().Add(20 * time.Second)
		for {
			resp, err := http.Get("http://" + statusAddr + "/readyz")
			if err == nil {
				_ = json.NewDecoder(resp.Body).Decode(&readyz)
				_ = resp.Body.Close()
				if readyz.ManifestParity != nil && readyz.Databases["gateway"].Verified {
					break
				}
			}
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for standby readyz, last=%+v", readyz)
			}
			time.Sleep(150 * time.Millisecond)
		}
		if !*readyz.ManifestParity || !*readyz.ServingParity || readyz.ManifestError != "" {
			t.Fatalf("unexpected parity: %+v", readyz)
		}
		cancel()
		if code := <-done; code != 0 {
			t.Fatalf("standby exit %d", code)
		}
	})

	t.Run("old standby skips seller retired on primary", func(t *testing.T) {
		ctx := context.Background()
		dir := t.TempDir()
		primaryGW := filepath.Join(dir, "p", "gateway.db")
		standbyGW := filepath.Join(dir, "s", "gateway.db")
		standbySeller := filepath.Join(dir, "s", "seller.db")
		for _, p := range []string{primaryGW, standbyGW} {
			if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
				t.Fatal(err)
			}
		}
		store, err := sqlite.Open(ctx, primaryGW)
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()

		peerAddr := freePort(t)
		statusAddr := freePort(t)
		primary, err := resolveReplicationOptions(envOf(map[string]string{
			envReplicationRole: rolePrimary,
			envPeerKeySeed:     testSeed,
			envPeerListen:      peerAddr,
			envRetireDatabases: "seller",
		}))
		if err != nil {
			t.Fatal(err)
		}
		srv, err := startPeerServer(primary, testSources(t, primaryGW), "gateway")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = srv.Close() }()

		standby, err := resolveReplicationOptions(envOf(map[string]string{
			envReplicationRole:     roleStandby,
			envPeerKeySeed:         testSeed,
			envPeerURL:             "https://" + peerAddr,
			envStandbyListen:       statusAddr,
			envReplicationInterval: "5",
		}))
		if err != nil {
			t.Fatal(err)
		}
		runCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		done := make(chan int, 1)
		go func() {
			done <- runStandby(runCtx, standby, map[string]string{"gateway": standbyGW, "seller": standbySeller})
		}()

		var readyz standbyReadyzResponse
		deadline := time.Now().Add(20 * time.Second)
		for {
			resp, err := http.Get("http://" + statusAddr + "/readyz")
			if err == nil {
				_ = json.NewDecoder(resp.Body).Decode(&readyz)
				_ = resp.Body.Close()
				if readyz.ManifestParity != nil && readyz.Databases["gateway"].Verified && readyz.Databases["seller"].LastError != "" {
					break
				}
			}
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for standby readyz, last=%+v", readyz)
			}
			time.Sleep(150 * time.Millisecond)
		}
		if !*readyz.ManifestParity || !*readyz.ServingParity || readyz.ManifestError != "" {
			t.Fatalf("unexpected parity: %+v", readyz)
		}
		if got := readyz.Databases["seller"].LastError; got != "retired" {
			t.Fatalf("seller last_error = %q, want %q", got, "retired")
		}
		if !readyz.Databases["seller"].Retired || readyz.Databases["seller"].Verified || readyz.Databases["seller"].LagSeconds != nil {
			t.Fatalf("unexpected retired seller status: %+v", readyz.Databases["seller"])
		}
		mResp, err := http.Get("http://" + statusAddr + "/metrics")
		if err != nil {
			t.Fatal(err)
		}
		var mbuf bytes.Buffer
		_, _ = mbuf.ReadFrom(mResp.Body)
		_ = mResp.Body.Close()
		metrics := mbuf.String()
		if !strings.Contains(metrics, `gateway_replication_retired{db="seller"} 1`) {
			t.Fatalf("missing retired metric for seller:\n%s", metrics)
		}
		if strings.Contains(metrics, `gateway_replication_lag_seconds{db="seller"}`) {
			t.Fatalf("retired seller must not emit lag_seconds:\n%s", metrics)
		}
		if _, err := os.Stat(standbySeller); !os.IsNotExist(err) {
			t.Fatalf("expected retired seller copy not created, got err=%v", err)
		}
		cancel()
		if code := <-done; code != 0 {
			t.Fatalf("standby exit %d", code)
		}
	})
}

func TestFetchAndVerifyFencedManifestRetire(t *testing.T) {
	seed := bytes.Repeat([]byte{0x13}, replica.SeedBytes)
	peerID, err := replica.NewPeerIdentity(seed)
	if err != nil {
		t.Fatal(err)
	}

	makeServer := func(m replica.DatabasesManifest) *httptest.Server {
		m.Version = replica.ProtocolVersion
		m.Fenced = true
		m.InFlight = 0
		m.JournalPending = 0
		srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(m)
		}))
		srv.TLS = peerID.ServerTLS()
		srv.StartTLS()
		t.Cleanup(srv.Close)
		return srv
	}

	cases := []struct {
		name          string
		manifest      replica.DatabasesManifest
		names         []string
		standbyRetire []string
		wantOK        bool
	}{
		{
			name: "standby retiring seller allowed over fenced primary serving gateway+seller",
			manifest: replica.DatabasesManifest{
				Configured:  []string{"gateway", "seller"},
				Databases:   []string{"gateway", "seller"},
				Generations: map[string]string{"gateway": "aaaa/1", "seller": "bbbb/1"},
			},
			names:         []string{"gateway"},
			standbyRetire: []string{"seller"},
			wantOK:        true,
		},
		{
			name: "standby with gateway+seller refused over primary with retired seller",
			manifest: replica.DatabasesManifest{
				Configured:  []string{"gateway"},
				Databases:   []string{"gateway"},
				Retired:     []string{"seller"},
				Generations: map[string]string{"gateway": "aaaa/1"},
			},
			names:  []string{"gateway", "seller"},
			wantOK: false,
		},
		{
			name: "standby with empty standbyRetire refused over primary serving gateway+seller",
			manifest: replica.DatabasesManifest{
				Configured:  []string{"gateway", "seller"},
				Databases:   []string{"gateway", "seller"},
				Generations: map[string]string{"gateway": "aaaa/1", "seller": "bbbb/1"},
			},
			names:  []string{"gateway"},
			wantOK: false,
		},
		{
			name: "standby with gateway in standbyRetire refused",
			manifest: replica.DatabasesManifest{
				Configured:  []string{"gateway"},
				Databases:   []string{"gateway"},
				Generations: map[string]string{"gateway": "aaaa/1"},
			},
			names:         []string{"gateway"},
			standbyRetire: []string{"gateway"},
			wantOK:        false,
		},
		{
			name: "standby retiring active db refused",
			manifest: replica.DatabasesManifest{
				Configured:  []string{"gateway", "seller"},
				Databases:   []string{"gateway", "seller"},
				Generations: map[string]string{"gateway": "aaaa/1", "seller": "bbbb/1"},
			},
			names:         []string{"gateway", "seller"},
			standbyRetire: []string{"seller"},
			wantOK:        false,
		},
		{
			name: "primary manifest with gateway in retired refused",
			manifest: replica.DatabasesManifest{
				Configured:  []string{"gateway"},
				Databases:   []string{"gateway"},
				Retired:     []string{"gateway"},
				Generations: map[string]string{"gateway": "aaaa/1"},
			},
			names:  []string{"gateway"},
			wantOK: false,
		},
		{
			name: "primary manifest with retired db still served refused",
			manifest: replica.DatabasesManifest{
				Configured:  []string{"gateway"},
				Databases:   []string{"gateway", "seller"},
				Retired:     []string{"seller"},
				Generations: map[string]string{"gateway": "aaaa/1"},
			},
			names:  []string{"gateway"},
			wantOK: false,
		},
		{
			name: "standby retiring seller allowed when fenced primary already retired seller",
			manifest: replica.DatabasesManifest{
				Configured:  []string{"gateway"},
				Databases:   []string{"gateway"},
				Retired:     []string{"seller"},
				Generations: map[string]string{"gateway": "aaaa/1"},
			},
			names:         []string{"gateway"},
			standbyRetire: []string{"seller"},
			wantOK:        true,
		},
		{
			name: "empty names rejected even with standbyRetire",
			manifest: replica.DatabasesManifest{
				Configured:  []string{},
				Databases:   []string{},
				Generations: map[string]string{},
			},
			names:         nil,
			standbyRetire: []string{"seller"},
			wantOK:        false,
		},
		{
			name: "duplicate configured entry rejected with standbyRetire",
			manifest: replica.DatabasesManifest{
				Configured:  []string{"gateway", "gateway", "seller"},
				Databases:   []string{"gateway", "seller"},
				Generations: map[string]string{"gateway": "aaaa/1", "seller": "bbbb/1"},
			},
			names:         []string{"gateway"},
			standbyRetire: []string{"seller"},
			wantOK:        false,
		},
	}

	client := peerID.Client(0)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := makeServer(tc.manifest)
			var errBuf bytes.Buffer
			_, ok := fetchAndVerifyFencedManifest(context.Background(), client, srv.URL, tc.names, tc.standbyRetire, false, nil, "pre-sync", &errBuf)
			if ok != tc.wantOK {
				t.Fatalf("ok = %t, want %t (stderr=%q)", ok, tc.wantOK, errBuf.String())
			}
		})
	}
}

func TestStandbyStatusRetiredTransitions(t *testing.T) {
	st := newStandbyStatus([]string{"gateway", "seller"}, false, "test")
	st.recordDBPass("seller", true, time.Second, false, "")
	p := st.readyzPayload(time.Now().UTC())
	if !p.Databases["seller"].Verified || p.Databases["seller"].LagSeconds == nil {
		t.Fatalf("expected verified seller before retirement: %+v", p.Databases["seller"])
	}
	st.recordDBRetired("seller")
	p = st.readyzPayload(time.Now().UTC())
	s := p.Databases["seller"]
	if !s.Retired || s.Verified || s.Stopped || s.LagSeconds != nil || s.LastError != "retired" {
		t.Fatalf("expected clean retired state: %+v", s)
	}
	// Transition from stopped -> retired clears stopped.
	st.recordDBPass("seller", false, time.Second, true, "operator_action_required")
	st.recordDBRetired("seller")
	p = st.readyzPayload(time.Now().UTC())
	s = p.Databases["seller"]
	if !s.Retired || s.Stopped || s.Verified || s.LastError != "retired" {
		t.Fatalf("expected stopped->retired transition: %+v", s)
	}
	// Rollback from retired -> active clears retired.
	st.recordDBPass("seller", true, time.Second, false, "")
	p = st.readyzPayload(time.Now().UTC())
	s = p.Databases["seller"]
	if s.Retired || !s.Verified || s.LastError != "" {
		t.Fatalf("expected retired->active rollback transition: %+v", s)
	}
}

func TestPeerServerHelpersValidateRetireDatabases(t *testing.T) {
	o := replicationOptions{
		Seed:            bytes.Repeat([]byte{0x17}, replica.SeedBytes),
		PeerListen:      freePort(t),
		RetireDatabases: []string{"seller"},
	}
	if _, err := startPeerServerWithStatus(o, nil, nil, nil, nil, nil, "gateway", "seller"); err == nil || !strings.Contains(err.Error(), envRetireDatabases) {
		t.Fatalf("startPeerServerWithStatus accepted overlapping retire list: %v", err)
	}
	if _, err := startStatusOnlyPeerServer(o, map[string]string{"gateway": "/d/gw.db", "seller": "/d/sl.db"}, func() replica.PeerStatus { return replica.PeerStatus{} }); err == nil || !strings.Contains(err.Error(), envRetireDatabases) {
		t.Fatalf("startStatusOnlyPeerServer accepted overlapping retire list: %v", err)
	}
}

func TestRunPromoteAndSyncFinalValidateRetireDatabases(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "gateway.yaml")
	cfgYAML := strings.Join([]string{
		"storage:",
		"  driver: sqlite",
		"  db_path: " + filepath.Join(dir, "gateway.db"),
		"coordinator:",
		"  operator_key: test-operator-key-1234",
		"  service_token: test-service-token-5678",
		"auth:",
		"  key_hash_secret: test-key-hash-secret-9999",
		"  github_oauth_enabled: false",
		"  google_oauth_enabled: false",
		"  demo:",
		"    signing_secret: test-demo-signing-secret-0000",
		"seller_marketplace:",
		"  enabled: true",
		"  allow_shared_egress: true",
		"  db_path: " + filepath.Join(dir, "seller.db"),
		"",
	}, "\n")
	if err := os.WriteFile(cfgPath, []byte(cfgYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := config.Load(cfgPath); err != nil {
		t.Fatalf("test fixture config.Load failed: %v", err)
	}

	for _, tc := range []struct {
		val  string
		want string
	}{
		{"gateway", "cannot retire main database"},
		{"seller", "both active and retired"},
		{"seller,", "empty database name"},
	} {
		var out, errBuf bytes.Buffer
		code := runPromote(context.Background(), cfgPath, envOf(map[string]string{
			envReplicationRole: roleStandby,
			envRetireDatabases: tc.val,
		}), true, 0, &out, &errBuf)
		if code == 0 {
			t.Errorf("runPromote accepted retire=%q", tc.val)
		}
		if !strings.Contains(errBuf.String(), envRetireDatabases) || !strings.Contains(errBuf.String(), tc.want) {
			t.Errorf("runPromote(retire=%q) stderr = %q, want %q and %q", tc.val, errBuf.String(), envRetireDatabases, tc.want)
		}
	}

	var errBuf bytes.Buffer
	_, err := runSyncFinalCore(context.Background(), replicationOptions{
		Role:            roleStandby,
		PeerURL:         "https://127.0.0.1:1",
		Seed:            bytes.Repeat([]byte{0x15}, replica.SeedBytes),
		RetireDatabases: []string{"seller"},
	}, map[string]string{
		"gateway": filepath.Join(dir, "gateway.db"),
		"seller":  filepath.Join(dir, "seller.db"),
	}, nil, &errBuf)
	if err == nil || !strings.Contains(err.Error(), "both active and retired") {
		t.Fatalf("expected overlap error from runSyncFinalCore, got %v (stderr=%q)", err, errBuf.String())
	}
}
