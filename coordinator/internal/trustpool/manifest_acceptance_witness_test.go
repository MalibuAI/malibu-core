package trustpool_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/trustpool"
)

func TestBootstrapManifestAcceptanceWitness_EmptyDB(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := openTrustPoolDB(t)
	if _, err := trustpool.NewStore(db); err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	witnessPath := filepath.Join(t.TempDir(), "witness.json")
	pools, err := trustpool.BootstrapManifestAcceptanceWitness(ctx, db, witnessPath)
	if err != nil {
		t.Fatalf("BootstrapManifestAcceptanceWitness: %v", err)
	}
	if len(pools) != 0 {
		t.Fatalf("pools=%d, want 0", len(pools))
	}
	info, err := os.Stat(witnessPath)
	if err != nil {
		t.Fatalf("stat witness: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("witness mode=%v, want 0600", info.Mode().Perm())
	}
	if _, err := trustpool.NewStore(db, trustpool.WithManifestAcceptanceWitnessPath(witnessPath)); err != nil {
		t.Fatalf("NewStore with bootstrapped witness: %v", err)
	}
}

func TestBootstrapManifestAcceptanceWitness_ExistingHighWaterLetsStoreStart(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := openTrustPoolDB(t)
	store, err := trustpool.NewStore(db)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	ts := time.Unix(1800000700, 0).UTC()
	root := newRootFixture(t)
	manifest := signedManifest(t, "op-manifest", ts.Add(2*time.Second), root.poolID, 1, root)
	appendTrustPoolEvents(t, ctx, store,
		ev("op-create", ts, trustpool.EventPoolCreated, root.poolID, func(e *trustpool.DurableEvent) {
			e.CreatorAccountID = "creator-a"
			e.ApprovalRecordID = "approval-v1"
		}),
		signedRootRegistrationForIssue(t, "op-root", ts.Add(time.Second), root.poolID, "creator-a", "approval-v1", issueRootNonce(t, store, "creator-a", "approval-v1", ts.Add(time.Hour)), root),
		manifest,
	)
	witnessPath := filepath.Join(t.TempDir(), "witness.json")
	if _, err := trustpool.NewStore(db, trustpool.WithManifestAcceptanceWitnessPath(witnessPath)); err == nil {
		t.Fatalf("NewStore without bootstrap succeeded; want missing-witness failure")
	}
	pools, err := trustpool.BootstrapManifestAcceptanceWitness(ctx, db, witnessPath)
	if err != nil {
		t.Fatalf("BootstrapManifestAcceptanceWitness: %v", err)
	}
	if len(pools) != 1 || pools[0].PoolID != root.poolID || pools[0].ManifestVersion != 1 || pools[0].ManifestCoreDigest != manifest.ManifestCoreDigest {
		t.Fatalf("pools=%+v, want %s v1", pools, root.poolID)
	}
	if _, err := trustpool.NewStore(db, trustpool.WithManifestAcceptanceWitnessPath(witnessPath)); err != nil {
		t.Fatalf("NewStore with bootstrapped witness: %v", err)
	}
}

func TestBootstrapManifestAcceptanceWitness_RefusesExistingFile(t *testing.T) {
	t.Parallel()
	db := openTrustPoolDB(t)
	if _, err := trustpool.NewStore(db); err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	witnessPath := filepath.Join(t.TempDir(), "witness.json")
	if err := os.WriteFile(witnessPath, []byte("keep"), 0o600); err != nil {
		t.Fatalf("write existing: %v", err)
	}
	if _, err := trustpool.BootstrapManifestAcceptanceWitness(context.Background(), db, witnessPath); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("err=%v, want already exists", err)
	}
	raw, err := os.ReadFile(witnessPath)
	if err != nil || string(raw) != "keep" {
		t.Fatalf("existing witness changed: %q err=%v", raw, err)
	}
}

func TestBootstrapManifestAcceptanceWitness_RefusesRelativePath(t *testing.T) {
	t.Parallel()
	db := openTrustPoolDB(t)
	if _, err := trustpool.NewStore(db); err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	if _, err := trustpool.BootstrapManifestAcceptanceWitness(context.Background(), db, "witness.json"); err == nil || !strings.Contains(err.Error(), "must be absolute") {
		t.Fatalf("err=%v, want must be absolute", err)
	}
	if _, err := os.Stat("witness.json"); !os.IsNotExist(err) {
		t.Fatalf("relative witness written: %v", err)
	}
}

func TestCheckManifestAcceptanceWitnessAccess(t *testing.T) {
	t.Parallel()
	if os.Geteuid() == 0 {
		t.Skip("root ignores file modes")
	}
	for _, tc := range []struct {
		name    string
		prepare func(t *testing.T, dir string) string
		wantErr string
	}{
		{"readable", func(t *testing.T, dir string) string { return writeWitnessFile(t, dir, 0o600) }, ""},
		{"missing file", func(_ *testing.T, dir string) string { return filepath.Join(dir, "witness.json") }, ""},
		{"missing directory", func(_ *testing.T, dir string) string { return filepath.Join(dir, "a", "b", "witness.json") }, ""},
		{"unreadable", func(t *testing.T, dir string) string { return writeWitnessFile(t, dir, 0) }, "permission denied"},
		{"read-only directory", func(t *testing.T, dir string) string {
			path := writeWitnessFile(t, dir, 0o600)
			chmodForTest(t, dir, 0o500)
			return path
		}, "cannot create files in"},
		{"missing directory under a read-only one", func(t *testing.T, dir string) string {
			chmodForTest(t, dir, 0o500)
			return filepath.Join(dir, "a", "witness.json")
		}, "cannot create files in"},
		{"dangling symlink as directory", func(t *testing.T, dir string) string {
			link := filepath.Join(dir, "link")
			if err := os.Symlink(filepath.Join(dir, "gone"), link); err != nil {
				t.Fatal(err)
			}
			return filepath.Join(link, "witness.json")
		}, "dangling symlink"},
		{"symlink into a closed directory", func(t *testing.T, dir string) string {
			closed := filepath.Join(dir, "closed")
			if err := os.Mkdir(closed, 0o700); err != nil {
				t.Fatal(err)
			}
			target := writeWitnessFile(t, closed, 0o600)
			chmodForTest(t, closed, 0)
			link := filepath.Join(dir, "link.json")
			if err := os.Symlink(target, link); err != nil {
				t.Fatal(err)
			}
			return link
		}, "permission denied"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			path := tc.prepare(t, dir)
			before := dirNames(t, dir)
			err := trustpool.CheckManifestAcceptanceWitnessAccess(path)
			if tc.wantErr == "" && err != nil {
				t.Fatalf("got %v, want nil", err)
			}
			if tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
				t.Fatalf("got %v, want %q", err, tc.wantErr)
			}
			if after := dirNames(t, dir); after != before {
				t.Fatalf("check changed the directory: %q -> %q", before, after)
			}
		})
	}
}

func writeWitnessFile(t *testing.T, dir string, mode os.FileMode) string {
	t.Helper()
	path := filepath.Join(dir, "witness.json")
	if err := os.WriteFile(path, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
	return path
}

func chmodForTest(t *testing.T, dir string, mode os.FileMode) {
	t.Helper()
	if err := os.Chmod(dir, mode); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
}

func dirNames(t *testing.T, dir string) string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return strings.Join(names, ",")
}
