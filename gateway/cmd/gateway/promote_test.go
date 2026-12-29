package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/augstar/macprovider-gateway/internal/replica"
	_ "modernc.org/sqlite"
)

func seedReplicatedDBForCLI(t *testing.T, srcPath, dstPath string) replica.Identity {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+srcPath+"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(`CREATE TABLE a(id INTEGER PRIMARY KEY, x BLOB); INSERT INTO a(x) VALUES(randomblob(256));`); err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	_ = db.Close()

	sid, _, err := replica.StartGeneration(context.Background(), srcPath)
	if err != nil {
		t.Fatal(err)
	}
	seed := bytes.Repeat([]byte{7}, replica.SeedBytes)
	peerID, err := replica.NewPeerIdentity(seed)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(replica.Handler(map[string]*replica.Source{"db": replica.NewSource(srcPath, sid)}))
	srv.TLS = peerID.ServerTLS()
	srv.StartTLS()
	defer srv.Close()

	f := &replica.Follower{
		Path:    dstPath,
		Name:    "db",
		BaseURL: srv.URL,
		Client:  peerID.Client(0),
	}
	if _, err := f.SyncOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	return sid
}

func TestRunPromoteRefusesPrimaryRole(t *testing.T) {
	for _, val := range []string{rolePrimary, " primary ", "PRIMARY"} {
		var out, errBuf bytes.Buffer
		code := runPromote(context.Background(), "unused.yaml", func(k string) string {
			if k == envReplicationRole {
				return val
			}
			return ""
		}, false, 0, &out, &errBuf)
		if code == 0 || !strings.Contains(errBuf.String(), "cannot promote a primary") {
			t.Fatalf("expected refusal on primary (%q), code=%d stderr=%q", val, code, errBuf.String())
		}
	}
}

func TestRunPromoteDBsPreflightsAllBeforeMutating(t *testing.T) {
	dir := t.TempDir()
	gwSrc, gwDst := filepath.Join(dir, "gw-src.db"), filepath.Join(dir, "gw.db")
	slSrc, slDst := filepath.Join(dir, "sl-src.db"), filepath.Join(dir, "seller.db")
	seedReplicatedDBForCLI(t, gwSrc, gwDst)
	seedReplicatedDBForCLI(t, slSrc, slDst)

	// Mark seller DB ahead of max known user_version (999) so preflight must fail.
	sdb, err := sql.Open("sqlite", "file:"+slDst+"?mode=rw")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sdb.Exec(`PRAGMA user_version = 999`); err != nil {
		_ = sdb.Close()
		t.Fatal(err)
	}
	_ = sdb.Close()

	var out, errBuf bytes.Buffer
	code := runPromoteDBs(context.Background(), map[string]string{
		"gateway": gwDst,
		"seller":  slDst,
	}, false, 0, &out, &errBuf)
	if code == 0 {
		t.Fatalf("expected promote failure when seller schema is ahead; stdout=%s", out.String())
	}
	// Crucial invariant: gateway.db must NOT have been promoted when seller failed preflight.
	if _, err := os.Lstat(gwDst + replica.MarkerSuffix); err != nil {
		t.Fatalf("gateway .replica marker was mutated despite seller preflight failure: %v", err)
	}
	if _, err := os.Lstat(gwDst + replica.IdentitySuffix); !os.IsNotExist(err) {
		t.Fatalf("gateway .replica-source was created despite seller preflight failure: %v", err)
	}
}

func TestRunSyncFinalRequiresFencedAndDrained(t *testing.T) {
	dir := t.TempDir()
	srcPath := filepath.Join(dir, "src.db")
	dstPath := filepath.Join(dir, "dst.db")
	caddySrc := filepath.Join(dir, "caddy-src")
	caddyDst := filepath.Join(dir, "caddy-dst")
	certDir := filepath.Join(caddySrc, "caddy/certificates/acme/api.test")
	if err := os.MkdirAll(certDir, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{
		"api.test.crt":  "cert",
		"api.test.key":  "key",
		"api.test.json": "{}",
	} {
		if err := os.WriteFile(filepath.Join(certDir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	db, err := sql.Open("sqlite", "file:"+srcPath+"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(`CREATE TABLE a(id INTEGER PRIMARY KEY, x BLOB); INSERT INTO a(x) VALUES(randomblob(256));`); err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	_ = db.Close()
	sid, _, err := replica.StartGeneration(context.Background(), srcPath)
	if err != nil {
		t.Fatal(err)
	}
	seed := bytes.Repeat([]byte{9}, replica.SeedBytes)
	peerID, err := replica.NewPeerIdentity(seed)
	if err != nil {
		t.Fatal(err)
	}

	var fenced atomic.Bool
	var inFlight atomic.Int32
	var pending atomic.Int64
	var genOverride atomic.Value
	genOverride.Store(sid.String())
	srv := httptest.NewUnstartedServer(replica.Handler(
		map[string]*replica.Source{"gateway": replica.NewSource(srcPath, sid)},
		replica.HandlerOptions{
			Configured:   []string{"gateway"},
			CaddyDataDir: caddySrc,
			StatusFunc: func() replica.PeerStatus {
				return replica.PeerStatus{
					Fenced:         fenced.Load(),
					InFlight:       int(inFlight.Load()),
					JournalPending: pending.Load(),
					Generations:    map[string]string{"gateway": genOverride.Load().(string)},
				}
			},
		},
	))
	srv.TLS = peerID.ServerTLS()
	srv.StartTLS()
	defer srv.Close()

	opts := replicationOptions{
		Role:         roleStandby,
		PeerURL:      srv.URL,
		CaddyDataDir: caddyDst,
		Seed:         seed,
	}
	dbs := map[string]string{"gateway": dstPath}

	// 1. Not fenced -> refused.
	var out, errBuf bytes.Buffer
	if code := runSyncFinalWithOpts(context.Background(), opts, dbs, &out, &errBuf); code == 0 || !strings.Contains(errBuf.String(), "not fenced") {
		t.Fatalf("expected refusal when not fenced: code=%d err=%q", code, errBuf.String())
	}
	// 2. Fenced, in_flight > 0 -> refused.
	fenced.Store(true)
	inFlight.Store(1)
	errBuf.Reset()
	if code := runSyncFinalWithOpts(context.Background(), opts, dbs, &out, &errBuf); code == 0 || !strings.Contains(errBuf.String(), "in-flight") {
		t.Fatalf("expected refusal when in_flight > 0: code=%d err=%q", code, errBuf.String())
	}
	// 3. Fenced, in_flight == 0, journal_pending > 0 -> refused.
	inFlight.Store(0)
	pending.Store(2)
	errBuf.Reset()
	if code := runSyncFinalWithOpts(context.Background(), opts, dbs, &out, &errBuf); code == 0 || !strings.Contains(errBuf.String(), "pending/unhealthy settlement journal") {
		t.Fatalf("expected refusal when journal_pending > 0: code=%d err=%q", code, errBuf.String())
	}
	// 4. Symmetric certs parity mismatch -> refused.
	pending.Store(0)
	noCertsOpts := opts
	noCertsOpts.CaddyDataDir = ""
	errBuf.Reset()
	if code := runSyncFinalWithOpts(context.Background(), noCertsOpts, dbs, &out, &errBuf); code == 0 || !strings.Contains(errBuf.String(), "certs parity mismatch") {
		t.Fatalf("expected refusal on certs parity mismatch: code=%d err=%q", code, errBuf.String())
	}
	// 5. Fenced + drained -> succeeds, DB + certs verified, .unverified absent.
	out.Reset()
	errBuf.Reset()
	if code := runSyncFinalWithOpts(context.Background(), opts, dbs, &out, &errBuf); code != 0 {
		t.Fatalf("expected sync-final success: code=%d err=%q", code, errBuf.String())
	}
	var sum syncFinalSummary
	if err := json.Unmarshal(out.Bytes(), &sum); err != nil {
		t.Fatalf("decode summary: %v (%s)", err, out.String())
	}
	if !sum.OK || !sum.Databases["gateway"].Verified || sum.Certs == nil || !sum.Certs.Verified {
		t.Fatalf("unexpected sync-final summary: %+v", sum)
	}
	if _, err := os.Lstat(dstPath + replica.UnverifiedSuffix); !os.IsNotExist(err) {
		t.Fatalf("expected .unverified absent, got err=%v", err)
	}
	// 6. Generation change between pre-sync and post-sync must be caught if primary restarted.
	genOverride.Store("deadbeef/99")
	_, ok := fetchAndVerifyFencedManifest(context.Background(), peerID.Client(0), srv.URL, []string{"gateway"}, nil, true, map[string]string{"gateway": sid.String()}, "post-gateway", &errBuf)
	if ok {
		t.Fatal("expected refusal when primary generation changed mid-sync")
	}
	// 7. Empty generation identity must be refused even on pre-sync.
	genOverride.Store("")
	if _, ok := fetchAndVerifyFencedManifest(context.Background(), peerID.Client(0), srv.URL, []string{"gateway"}, nil, true, nil, "pre-sync", &errBuf); ok {
		t.Fatal("expected refusal when primary omits generation identity")
	}
}
