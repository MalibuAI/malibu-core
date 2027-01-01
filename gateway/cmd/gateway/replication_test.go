package main

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/replica"
	"github.com/augstar/macprovider-gateway/internal/storage/sqlite"
)

const testSeed = "0707070707070707070707070707070707070707070707070707070707070707"

func testSources(t *testing.T, gatewayDB string) map[string]*replica.Source {
	t.Helper()
	src, err := startSource("gateway", gatewayDB)
	if err != nil {
		t.Fatal(err)
	}
	return map[string]*replica.Source{"gateway": src}
}

func envOf(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func TestResolveReplicationOptions(t *testing.T) {
	ok := []map[string]string{
		{},
		{envReplicationRole: "primary", envPeerKeySeed: testSeed, envPeerListen: "0.0.0.0:9444"},
		{envReplicationRole: "standby", envPeerKeySeed: testSeed, envPeerURL: "https://peer.example:9444"},
		{envReplicationRole: "standby", envPeerKeySeed: testSeed, envPeerURL: "https://peer.example:9444/", envReplicationInterval: "5"},
		{envReplicationRole: "standby", envPeerKeySeed: testSeed, envPeerKeySeedPrevious: strings.Repeat("08", 32), envPeerURL: "https://peer.example:9444"},
	}
	for i, env := range ok {
		if _, err := resolveReplicationOptions(envOf(env)); err != nil {
			t.Errorf("ok[%d]: %v", i, err)
		}
	}
	bad := map[string]map[string]string{
		"seed without role":     {envPeerKeySeed: testSeed},
		"bad previous seed":     {envReplicationRole: "primary", envPeerKeySeed: testSeed, envPeerKeySeedPrevious: "zz", envPeerListen: "0.0.0.0:9444"},
		"unknown role":          {envReplicationRole: "leader", envPeerKeySeed: testSeed},
		"short seed":            {envReplicationRole: "primary", envPeerKeySeed: testSeed[:62], envPeerListen: "0.0.0.0:9444"},
		"no seed":               {envReplicationRole: "primary", envPeerListen: "0.0.0.0:9444"},
		"primary without addr":  {envReplicationRole: "primary", envPeerKeySeed: testSeed},
		"primary hostname":      {envReplicationRole: "primary", envPeerKeySeed: testSeed, envPeerListen: "peer:9444"},
		"primary with peer url": {envReplicationRole: "primary", envPeerKeySeed: testSeed, envPeerListen: "0.0.0.0:9444", envPeerURL: "https://x"},
		"standby http":          {envReplicationRole: "standby", envPeerKeySeed: testSeed, envPeerURL: "http://peer:9444"},
		"standby path":          {envReplicationRole: "standby", envPeerKeySeed: testSeed, envPeerURL: "https://peer:9444/x"},
		"standby userinfo":      {envReplicationRole: "standby", envPeerKeySeed: testSeed, envPeerURL: "https://u:p@peer:9444"},
		"standby with listen":   {envReplicationRole: "standby", envPeerKeySeed: testSeed, envPeerURL: "https://peer:9444", envPeerListen: "0.0.0.0:9444"},
		"interval too short":    {envReplicationRole: "standby", envPeerKeySeed: testSeed, envPeerURL: "https://peer:9444", envReplicationInterval: "1"},
	}
	for name, env := range bad {
		if _, err := resolveReplicationOptions(envOf(env)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestReplicaDatabases(t *testing.T) {
	cfg := config.Config{}
	cfg.Storage.Driver, cfg.Storage.DBPath = "sqlite", "/d/gateway.db"
	dbs, err := replicaDatabases(&cfg)
	if err != nil || len(dbs) != 1 || dbs["gateway"] != "/d/gateway.db" {
		t.Fatalf("%v %v", dbs, err)
	}
	cfg.SellerMarketplace.Enabled, cfg.SellerMarketplace.DBPath = true, "/d/gateway.db"
	if _, err := replicaDatabases(&cfg); err == nil {
		t.Fatal("seller DB sharing the gateway path accepted")
	}
	cfg.SellerMarketplace.DBPath = "/d/seller.db"
	if dbs, err = replicaDatabases(&cfg); err != nil || dbs["seller"] != "/d/seller.db" {
		t.Fatalf("%v %v", dbs, err)
	}
}

func freePort(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().String()
}

// TestPrimaryToStandby runs the real wiring: a migrated gateway.db served by
// startPeerServer, followed by runStandby until the copy holds a row written
// on the primary after the standby started.
func TestPrimaryToStandby(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	primaryDB := filepath.Join(dir, "primary", "gateway.db")
	standbyDB := filepath.Join(dir, "standby", "gateway.db")
	for _, p := range []string{primaryDB, standbyDB} {
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	store, err := sqlite.Open(ctx, primaryDB)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	addr := freePort(t)
	primary, err := resolveReplicationOptions(envOf(map[string]string{envReplicationRole: "primary", envPeerKeySeed: testSeed, envPeerListen: addr}))
	if err != nil {
		t.Fatal(err)
	}
	sources := testSources(t, primaryDB)
	srv, err := startPeerServer(primary, sources)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = srv.Close() }()

	standby, err := resolveReplicationOptions(envOf(map[string]string{envReplicationRole: "standby", envPeerKeySeed: testSeed, envPeerURL: "https://" + addr, envReplicationInterval: "5"}))
	if err != nil {
		t.Fatal(err)
	}
	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan int, 1)
	go func() { done <- runStandby(runCtx, standby, map[string]string{"gateway": standbyDB}) }()

	raw, err := sql.Open("sqlite", "file:"+primaryDB+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	writeAndWait := func(marker string) {
		t.Helper()
		if _, err := raw.Exec(`INSERT OR REPLACE INTO runtime_config(key, value, updated_at) VALUES('replica_test', ?, '2026-12-19T00:00:00Z')`, marker); err != nil {
			t.Fatal(err)
		}
		deadline := time.Now().Add(30 * time.Second)
		for {
			var got string
			ro, _ := sql.Open("sqlite", "file:"+standbyDB+"?mode=ro")
			_ = ro.QueryRow(`SELECT value FROM runtime_config WHERE key = 'replica_test'`).Scan(&got)
			_ = ro.Close()
			if got == marker {
				return
			}
			select {
			case code := <-done:
				t.Fatalf("standby stopped (exit %d) before %s arrived", code, marker)
			default:
			}
			if time.Now().After(deadline) {
				t.Fatalf("standby copy never received %s", marker)
			}
			time.Sleep(200 * time.Millisecond)
		}
	}
	writeAndWait("first")

	// A routine primary restart: the listener and sources close (closing a
	// source twice is harmless), the next start bumps the generation, and
	// the standby keeps following.
	if err := srv.Close(); err != nil {
		t.Fatal(err)
	}
	for _, s := range sources {
		if err := s.Close(); err != nil {
			t.Fatalf("second close: %v", err)
		}
	}
	if srv, err = startPeerServer(primary, testSources(t, primaryDB)); err != nil {
		t.Fatal(err)
	}
	writeAndWait("after restart")
	cancel()
	if code := <-done; code != 0 {
		t.Fatalf("runStandby exit %d", code)
	}
	if _, err := os.Stat(standbyDB + replica.MarkerSuffix); err != nil {
		t.Fatal("standby copy has no replica marker")
	}
}

// TestStandbyRefusesAPrimaryDatabase: pointing a standby at a database that
// was not seeded as a replica stops it without touching the file.
func TestStandbyRefusesAPrimaryDatabase(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "gateway.db")
	store, err := sqlite.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	_ = store.Close()
	before, _ := os.ReadFile(path)
	o, err := resolveReplicationOptions(envOf(map[string]string{envReplicationRole: "standby", envPeerKeySeed: testSeed, envPeerURL: "https://" + freePort(t)}))
	if err != nil {
		t.Fatal(err)
	}
	if code := runStandby(ctx, o, map[string]string{"gateway": path}); code != 1 {
		t.Fatalf("runStandby exit %d, want 1", code)
	}
	after, _ := os.ReadFile(path)
	if _, err := os.Stat(path + replica.MarkerSuffix); err == nil {
		t.Fatal("marker created next to a primary database")
	}
	if string(before) != string(after) {
		t.Fatal("primary database changed")
	}
}

func TestNonStandbyRefusesACopy(t *testing.T) {
	dir := t.TempDir()
	db := filepath.Join(dir, "gateway.db")
	if err := refuseStandbyCopies([]string{db}); err != nil {
		t.Fatal(err)
	}
	for _, suffix := range []string{replica.MarkerSuffix, replica.UnverifiedSuffix} {
		if err := os.WriteFile(db+suffix, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := refuseStandbyCopies([]string{filepath.Join(dir, "seller.db"), db}); err == nil {
			t.Fatalf("database with %s opened", suffix)
		}
		_ = os.Remove(db + suffix)
	}
}

func TestReplicationRoleChecks(t *testing.T) {
	if err := validateReplicationRole(replicationOptions{Role: rolePrimary}, "blue"); err == nil {
		t.Fatal("primary as a blue/green color accepted")
	}
	if err := validateReplicationRole(replicationOptions{Role: roleStandby}, "green"); err == nil {
		t.Fatal("standby as a blue/green color accepted")
	}
	if err := validateReplicationRole(replicationOptions{}, "blue"); err != nil {
		t.Fatal(err)
	}
	cfg := config.Config{}
	cfg.Storage.Driver = "sqlite"
	for _, p := range []string{"gateway.db", "/d/a?mode=rw", "/d/a#x", "/d/a%20"} {
		cfg.Storage.DBPath = p
		if _, err := replicaDatabases(&cfg); err == nil {
			t.Errorf("path %q accepted", p)
		}
	}
}

func TestPrimaryBumpsTheGeneration(t *testing.T) {
	db := filepath.Join(t.TempDir(), "gateway.db")
	store, err := sqlite.Open(context.Background(), db)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	o, err := resolveReplicationOptions(envOf(map[string]string{envReplicationRole: "primary", envPeerKeySeed: testSeed, envPeerListen: freePort(t)}))
	if err != nil {
		t.Fatal(err)
	}
	for want := uint64(1); want <= 2; want++ {
		o.PeerListen = freePort(t)
		srv, err := startPeerServer(o, testSources(t, db))
		if err != nil {
			t.Fatal(err)
		}
		_ = srv.Close()
		raw, _ := os.ReadFile(db + replica.IdentitySuffix)
		if !strings.Contains(string(raw), fmt.Sprintf(`"generation":%d`, want)) {
			t.Fatalf("start %d: identity %s", want, raw)
		}
	}
}

// TestSellerCopyDoesNotStopTheGatewayCopy: the primary serves the gateway
// DB only (its seller market did not start), then the seller copy needs an
// operator; neither stops the gateway copy from being followed.
func TestSellerCopyDoesNotStopTheGatewayCopy(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	primaryDB := filepath.Join(dir, "p", "gateway.db")
	standbyDB := filepath.Join(dir, "s", "gateway.db")
	sellerCopy := filepath.Join(dir, "s", "seller.db")
	for _, p := range []string{primaryDB, standbyDB} {
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	store, err := sqlite.Open(ctx, primaryDB)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	addr := freePort(t)
	primary, err := resolveReplicationOptions(envOf(map[string]string{envReplicationRole: "primary", envPeerKeySeed: testSeed, envPeerListen: addr}))
	if err != nil {
		t.Fatal(err)
	}
	srv, err := startPeerServer(primary, testSources(t, primaryDB)) // no seller source: 404
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = srv.Close() }()
	standby, err := resolveReplicationOptions(envOf(map[string]string{envReplicationRole: "standby", envPeerKeySeed: testSeed, envPeerURL: "https://" + addr, envReplicationInterval: "5"}))
	if err != nil {
		t.Fatal(err)
	}
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan int, 1)
	go func() {
		done <- runStandby(runCtx, standby, map[string]string{"gateway": standbyDB, "seller": sellerCopy})
	}()
	waitFor := func(what string, ok func() bool) {
		t.Helper()
		for deadline := time.Now().Add(30 * time.Second); !ok(); time.Sleep(100 * time.Millisecond) {
			select {
			case code := <-done:
				t.Fatalf("standby stopped (exit %d) waiting for %s", code, what)
			default:
			}
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for %s", what)
			}
		}
	}
	verified := func() bool {
		_, err := os.Stat(standbyDB + replica.UnverifiedSuffix)
		_, mErr := os.Stat(standbyDB + replica.MarkerSuffix)
		return errors.Is(err, os.ErrNotExist) && mErr == nil
	}
	waitFor("the gateway copy", verified)
	// The seller copy turns into a refused one: a database that was never
	// a replica now sits where the copy goes.
	_ = os.Remove(sellerCopy + replica.MarkerSuffix)
	_ = os.Remove(sellerCopy + replica.UnverifiedSuffix)
	if err := os.WriteFile(sellerCopy, []byte("not a copy"), 0o600); err != nil {
		t.Fatal(err)
	}
	// The gateway copy keeps following: a later primary write arrives.
	raw, err := sql.Open("sqlite", "file:"+primaryDB+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	if _, err := raw.Exec(`INSERT INTO runtime_config(key, value, updated_at) VALUES('replica_test', 'later', '2026-12-19T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	waitFor("the later write", func() bool {
		var got string
		ro, _ := sql.Open("sqlite", "file:"+standbyDB+"?mode=ro")
		_ = ro.QueryRow(`SELECT value FROM runtime_config WHERE key = 'replica_test'`).Scan(&got)
		_ = ro.Close()
		return got == "later"
	})
	if string(must(os.ReadFile(sellerCopy))) != "not a copy" {
		t.Fatal("the refused seller file was changed")
	}
	select {
	case code := <-done:
		t.Fatalf("standby stopped (exit %d)", code)
	default:
	}
}

func must(b []byte, err error) []byte {
	if err != nil {
		panic(err)
	}
	return b
}

// A shutdown whose drain used up its time closes the peer listener at once.
func TestPeerServerCloseStaysInTheDrainTime(t *testing.T) {
	started := make(chan struct{})
	o := replicationOptions{Seed: bytes.Repeat([]byte{7}, replica.SeedBytes), PeerListen: freePort(t)}
	srv, err := startPeerServerWithStatus(o, nil, nil, http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		close(started)
		<-r.Context().Done()
	}), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	id, err := o.peerIdentity()
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		if resp, err := (&http.Client{Transport: id.ForwardTransport()}).Get("https://" + o.PeerListen + replica.ForwardPrefix + "/v1/x"); err == nil {
			_ = resp.Body.Close()
		}
	}()
	<-started
	drain, cancel := context.WithTimeout(context.Background(), time.Millisecond)
	defer cancel()
	<-drain.Done()
	start := time.Now()
	_ = srv.closeWithin(peerGraceLeft(drain))
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("closed after %s", d)
	}
	long, cancel2 := context.WithTimeout(context.Background(), time.Hour)
	defer cancel2()
	if got := peerGraceLeft(long); got != peerCloseGrace {
		t.Fatalf("grace %s", got)
	}
}
