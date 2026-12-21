package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/replica"
	"github.com/augstar/macprovider-gateway/internal/storage/sqlite"
)

type fakeKeyGetter struct {
	key []byte
	err error
}

func (f fakeKeyGetter) GetKey(_ context.Context, path, purpose, algorithm string) ([]byte, error) {
	if f.err != nil {
		return nil, f.err
	}
	if path != "malibu-gateway-peer/v1" || purpose != "peer-mtls" || algorithm != "ed25519" {
		return nil, errors.New("unexpected key params")
	}
	return f.key, nil
}

func TestPeerKeyInitAndSeedFileLoading(t *testing.T) {
	dir := t.TempDir()
	seedPath := filepath.Join(dir, "seed")
	rawSeed := bytes.Repeat([]byte{0x07}, replica.SeedBytes)

	var stdout, stderr bytes.Buffer
	code := runPeerKeyInit(context.Background(), envOf(map[string]string{
		envPeerKeyOut: seedPath,
	}), fakeKeyGetter{key: rawSeed}, &stdout, &stderr)
	if code != exitOK {
		t.Fatalf("runPeerKeyInit exit %d: %s", code, stderr.String())
	}
	if strings.Contains(stdout.String(), testSeed) {
		t.Fatal("stdout leaked raw seed hex")
	}
	fi, err := os.Stat(seedPath)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o400 {
		t.Fatalf("seed mode = %o, want 0400", fi.Mode().Perm())
	}

	// Load via MACPROVIDER_GATEWAY_PEER_KEY_SEED_FILE.
	opts, err := resolveReplicationOptions(envOf(map[string]string{
		envReplicationRole: roleStandby,
		envPeerKeySeedFile: seedPath,
		envPeerURL:         "https://peer.example:9444",
		envStandbyListen:   "127.0.0.1:9443",
		envCaddyDataDir:    filepath.Join(dir, "caddy-data"),
	}))
	if err != nil {
		t.Fatalf("resolveReplicationOptions with seed file failed: %v", err)
	}
	if !bytes.Equal(opts.Seed, rawSeed) {
		t.Fatalf("loaded seed mismatch")
	}

	// Reject both env seed and seed file set together.
	if _, err := resolveReplicationOptions(envOf(map[string]string{
		envReplicationRole: roleStandby,
		envPeerKeySeed:     testSeed,
		envPeerKeySeedFile: seedPath,
		envPeerURL:         "https://peer.example:9444",
	})); err == nil {
		t.Fatal("accepted both seed env and seed file")
	}

	// Reject seed file when role is off.
	if _, err := resolveReplicationOptions(envOf(map[string]string{
		envPeerKeySeedFile: seedPath,
	})); err == nil {
		t.Fatal("accepted seed file with role off")
	}

	// Reject permissive seed file mode.
	badMode := filepath.Join(dir, "seed-badmode")
	if err := os.WriteFile(badMode, []byte(testSeed+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := resolveReplicationOptions(envOf(map[string]string{
		envReplicationRole: roleStandby,
		envPeerKeySeedFile: badMode,
		envPeerURL:         "https://peer.example:9444",
	})); err == nil {
		t.Fatal("accepted group/world-readable seed file")
	}

	// Reject symlink seed file.
	symPath := filepath.Join(dir, "seed-sym")
	if err := os.Symlink(seedPath, symPath); err != nil {
		t.Fatal(err)
	}
	if _, err := resolveReplicationOptions(envOf(map[string]string{
		envReplicationRole: roleStandby,
		envPeerKeySeedFile: symPath,
		envPeerURL:         "https://peer.example:9444",
	})); err == nil {
		t.Fatal("accepted symlink seed file")
	}

	// Reject unspecified and public standby status listeners.
	for _, badAddr := range []string{"0.0.0.0:9443", "[::]:9443", "8.8.8.8:9443"} {
		if _, err := resolveReplicationOptions(envOf(map[string]string{
			envReplicationRole: roleStandby,
			envPeerKeySeedFile: seedPath,
			envPeerURL:         "https://peer.example:9444",
			envStandbyListen:   badAddr,
		})); err == nil {
			t.Errorf("accepted non-loopback/non-private standby listen %q", badAddr)
		}
	}
}

func TestImportDBRefusedForStandby(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := runImportDB(context.Background(), "/nonexistent", envOf(map[string]string{
		envReplicationRole: roleStandby,
	}), 1024, time.Second, &stdout, &stderr)
	if code != exitFailed {
		t.Fatalf("expected import-db failure on standby, got exit %d", code)
	}
	if !strings.Contains(stderr.String(), "standby") {
		t.Fatalf("expected standby refusal message, got %q", stderr.String())
	}
}

func TestStandbyReadyzMetricsAndManifestParityMismatch(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	primaryDB := filepath.Join(dir, "p", "gateway.db")
	standbyDB := filepath.Join(dir, "s", "gateway.db")
	primaryCaddy := filepath.Join(dir, "p-caddy")
	standbyCaddy := filepath.Join(dir, "s-caddy")
	for _, d := range []string{filepath.Dir(primaryDB), filepath.Dir(standbyDB), filepath.Join(primaryCaddy, "caddy", "certificates", "acme")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(primaryCaddy, "caddy", "certificates", "acme", "api.crt"), []byte("cert"), 0o600); err != nil {
		t.Fatal(err)
	}
	store, err := sqlite.Open(ctx, primaryDB)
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
		envCaddyDataDir:    primaryCaddy,
	}))
	if err != nil {
		t.Fatal(err)
	}
	sources := testSources(t, primaryDB)
	// Primary is configured for BOTH gateway and seller, while standby only configures gateway.
	srv, err := startPeerServer(primary, sources, "gateway", "seller")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = srv.Close() }()

	standby, err := resolveReplicationOptions(envOf(map[string]string{
		envReplicationRole:     roleStandby,
		envPeerKeySeed:         testSeed,
		envPeerURL:             "https://" + peerAddr,
		envStandbyListen:       statusAddr,
		envCaddyDataDir:        standbyCaddy,
		envReplicationInterval: "5",
	}))
	if err != nil {
		t.Fatal(err)
	}
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan int, 1)
	go func() {
		done <- runStandby(runCtx, standby, map[string]string{"gateway": standbyDB})
	}()

	var readyz standbyReadyzResponse
	deadline := time.Now().Add(20 * time.Second)
	for {
		resp, err := http.Get("http://" + statusAddr + "/readyz")
		if err == nil {
			if resp.StatusCode != http.StatusServiceUnavailable {
				t.Fatalf("standby /readyz status = %d, want 503", resp.StatusCode)
			}
			_ = json.NewDecoder(resp.Body).Decode(&readyz)
			_ = resp.Body.Close()
			if readyz.Databases["gateway"].Verified && readyz.Certs.Verified && readyz.ManifestParity != nil {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for standby readyz state, last=%+v", readyz)
		}
		time.Sleep(150 * time.Millisecond)
	}
	if readyz.Role != roleStandby || readyz.Status != "standby" {
		t.Fatalf("unexpected readyz role/status: %+v", readyz)
	}
	if *readyz.ManifestParity {
		t.Fatalf("expected manifest_parity=false for mismatched seller config, got %+v", readyz)
	}
	if !strings.Contains(readyz.ManifestError, "seller") {
		t.Fatalf("expected manifest error naming seller, got %q", readyz.ManifestError)
	}
	if readyz.Databases["gateway"].LagSeconds == nil {
		t.Fatal("expected non-nil lag_seconds after verification")
	}

	mResp, err := http.Get("http://" + statusAddr + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	defer mResp.Body.Close()
	var mbuf bytes.Buffer
	_, _ = mbuf.ReadFrom(mResp.Body)
	metrics := mbuf.String()
	for _, want := range []string{
		`gateway_replication_role{role="standby"} 1`,
		`gateway_replication_manifest_parity 0`,
		`gateway_replication_verified{db="gateway"} 1`,
		`gateway_replication_lag_seconds{db="gateway"} `,
		`gateway_replication_certs_verified 1`,
	} {
		if !strings.Contains(metrics, want) {
			t.Errorf("standby /metrics missing %q:\n%s", want, metrics)
		}
	}

	// Primary metrics include source hash duration after a pass.
	pMetrics := primaryReplicationMetrics(sources)
	for _, want := range []string{
		`gateway_replication_role{role="primary"} 1`,
		`gateway_replication_source_serving{db="gateway"} 1`,
		`gateway_replication_source_hash_duration_seconds{db="gateway"} `,
		`gateway_replication_source_full_hashes_total{db="gateway"} 1`,
	} {
		if !strings.Contains(pMetrics, want) {
			t.Errorf("primary metrics missing %q:\n%s", want, pMetrics)
		}
	}
	cancel()
	if code := <-done; code != 0 {
		t.Fatalf("standby exit %d", code)
	}
}
