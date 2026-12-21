package replica

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestPromoteHappyPathAndNextStartGeneration(t *testing.T) {
	h := newHarness(t, 8)
	fill(t, h.src, 200, 300)
	st := h.sync(t)
	if !st.Verified {
		t.Fatalf("initial sync failed: %+v", st)
	}
	// Release follower DB handles before promoting.
	res, err := Promote(context.Background(), h.dstPath, PromoteOptions{
		CheckSchema: func(ctx context.Context, db *sql.DB) error { return nil },
	})
	if err != nil {
		t.Fatalf("Promote failed: %v", err)
	}
	if res.DryRun || !res.SchemaChecked {
		t.Fatalf("unexpected Promote result: %+v", res)
	}
	if res.Identity.ID != h.sid.ID || res.Identity.Epoch != h.sid.Epoch {
		t.Fatalf("expected ID/Epoch preserved: got %+v want ID=%x Epoch=%d", res.Identity, h.sid.ID, h.sid.Epoch)
	}
	if res.Identity.Generation != h.sid.Generation+1 || res.PreviousGeneration != h.sid.Generation {
		t.Fatalf("expected generation bump %d -> %d, got %+v", h.sid.Generation, h.sid.Generation+1, res)
	}
	if _, err := os.Lstat(h.dstPath + MarkerSuffix); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected .replica removed, got err=%v", err)
	}
	fi, err := os.Lstat(h.dstPath + IdentitySuffix)
	if err != nil {
		t.Fatalf("expected .replica-source present: %v", err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("expected .replica-source mode 0600, got %04o", fi.Mode().Perm())
	}
	// Next StartGeneration on the promoted copy must preserve ID and bump generation.
	next, renewed, err := StartGeneration(context.Background(), h.dstPath)
	if err != nil {
		t.Fatalf("StartGeneration after Promote failed: %v", err)
	}
	if renewed {
		t.Fatalf("expected renewed=false after Promote, got true (next=%+v)", next)
	}
	if next.ID != h.sid.ID || next.Generation != res.Identity.Generation+1 {
		t.Fatalf("unexpected next identity: got %+v want ID=%x gen=%d", next, h.sid.ID, res.Identity.Generation+1)
	}
}

func TestPromoteDryRunAndMinGeneration(t *testing.T) {
	h := newHarness(t, 8)
	fill(t, h.src, 100, 300)
	h.sync(t)

	res, err := Promote(context.Background(), h.dstPath, PromoteOptions{
		DryRun:        true,
		MinGeneration: 42,
	})
	if err != nil {
		t.Fatalf("dry-run Promote failed: %v", err)
	}
	if !res.DryRun || res.Identity.Generation != 42 {
		t.Fatalf("unexpected dry-run result: %+v", res)
	}
	if _, err := os.Lstat(h.dstPath + MarkerSuffix); err != nil {
		t.Fatalf("dry-run removed .replica: %v", err)
	}
	if _, err := os.Lstat(h.dstPath + IdentitySuffix); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("dry-run created .replica-source: %v", err)
	}
}

func TestPromoteRefusesUnsafeStates(t *testing.T) {
	ctx := context.Background()

	t.Run("missing marker", func(t *testing.T) {
		h := newHarness(t, 8)
		fill(t, h.src, 50, 100)
		h.sync(t)
		check(t, os.Remove(h.dstPath+MarkerSuffix))
		if _, err := Promote(ctx, h.dstPath, PromoteOptions{}); !errors.Is(err, ErrNotReplica) {
			t.Fatalf("expected ErrNotReplica, got %v", err)
		}
	})

	t.Run("unknown marker", func(t *testing.T) {
		h := newHarness(t, 8)
		fill(t, h.src, 50, 100)
		h.sync(t)
		check(t, writeFileAtomic(h.dstPath+MarkerSuffix, encodeRecord(record{}, Identity{}, false)))
		if _, err := Promote(ctx, h.dstPath, PromoteOptions{}); !errors.Is(err, ErrNotReplica) {
			t.Fatalf("expected ErrNotReplica, got %v", err)
		}
	})

	t.Run("refused marker", func(t *testing.T) {
		h := newHarness(t, 8)
		fill(t, h.src, 50, 100)
		h.sync(t)
		check(t, writeFileAtomic(h.dstPath+MarkerSuffix, encodeRecord(record{Refused: "source changed"}, h.sid, true)))
		if _, err := Promote(ctx, h.dstPath, PromoteOptions{}); !errors.Is(err, ErrRefused) {
			t.Fatalf("expected ErrRefused, got %v", err)
		}
	})

	t.Run("unverified present", func(t *testing.T) {
		h := newHarness(t, 8)
		fill(t, h.src, 50, 100)
		h.sync(t)
		check(t, touch(h.dstPath+UnverifiedSuffix))
		if _, err := Promote(ctx, h.dstPath, PromoteOptions{}); !errors.Is(err, ErrUnverified) {
			t.Fatalf("expected ErrUnverified, got %v", err)
		}
	})

	t.Run("existing source identity", func(t *testing.T) {
		h := newHarness(t, 8)
		fill(t, h.src, 50, 100)
		h.sync(t)
		check(t, writeFileAtomic(h.dstPath+IdentitySuffix, encodeIdentity(h.sid, true)))
		if _, err := Promote(ctx, h.dstPath, PromoteOptions{}); err == nil {
			t.Fatal("expected error when .replica-source already exists")
		}
	})

	t.Run("epoch mismatch", func(t *testing.T) {
		h := newHarness(t, 8)
		fill(t, h.src, 50, 100)
		h.sync(t)
		bad := h.sid
		bad.Epoch++
		check(t, writeFileAtomic(h.dstPath+MarkerSuffix, encodeRecord(record{}, bad, true)))
		if _, err := Promote(ctx, h.dstPath, PromoteOptions{}); err == nil {
			t.Fatal("expected error on epoch mismatch")
		}
	})

	t.Run("schema ahead", func(t *testing.T) {
		h := newHarness(t, 8)
		fill(t, h.src, 50, 100)
		h.sync(t)
		_, err := Promote(ctx, h.dstPath, PromoteOptions{
			CheckSchema: func(ctx context.Context, db *sql.DB) error {
				return errors.New("version 99 > max 20")
			},
		})
		if !errors.Is(err, ErrSchemaAhead) {
			t.Fatalf("expected ErrSchemaAhead, got %v", err)
		}
	})

	t.Run("busy copy lock", func(t *testing.T) {
		h := newHarness(t, 8)
		fill(t, h.src, 50, 100)
		h.sync(t)
		unlock, err := lockCopy(h.dstPath)
		check(t, err)
		defer unlock()
		if _, err := Promote(ctx, h.dstPath, PromoteOptions{}); !errors.Is(err, ErrBusy) {
			t.Fatalf("expected ErrBusy, got %v", err)
		}
	})

	t.Run("symlink marker rejected", func(t *testing.T) {
		h := newHarness(t, 8)
		fill(t, h.src, 50, 100)
		h.sync(t)
		realMarker := filepath.Join(t.TempDir(), "real.replica")
		raw, err := os.ReadFile(h.dstPath + MarkerSuffix)
		check(t, err)
		check(t, os.WriteFile(realMarker, raw, 0o600))
		check(t, os.Remove(h.dstPath+MarkerSuffix))
		check(t, os.Symlink(realMarker, h.dstPath+MarkerSuffix))
		if _, err := Promote(ctx, h.dstPath, PromoteOptions{}); err == nil {
			t.Fatal("expected symlink marker rejection")
		}
	})
}

func TestFencedSourceBypassesHashRest(t *testing.T) {
	prevRest := HashRest
	HashRest = 1 << 20
	t.Cleanup(func() { HashRest = prevRest })

	h := newHarness(t, 8)
	fill(t, h.src, 100, 300)
	h.sync(t)
	_, err := h.src.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`)
	check(t, err)
	_, err = h.src.Exec(`UPDATE a SET x = randomblob(300) WHERE id = 1`)
	check(t, err)

	// Unfenced: rejected by HashRest cooldown.
	if _, err := h.follower.SyncOnce(context.Background()); !errors.Is(err, ErrCoolingDown) {
		t.Fatalf("expected ErrCoolingDown while unfenced, got %v", err)
	}

	// Fenced: bypasses HashRest immediately and completes cleanly.
	h.source.SetFenced(true)
	if !h.source.IsFenced() {
		t.Fatal("expected IsFenced=true")
	}
	st := h.sync(t)
	if !st.Verified {
		t.Fatalf("expected verified pass while fenced, got %+v", st)
	}
	h.assertEqual(t)
}

func TestInstallCertBundlePairAtomicSwapAndRecovery(t *testing.T) {
	root := t.TempDir()
	makeFile := func(rel string, content []byte) CertFile {
		sum := sha256.Sum256(content)
		return CertFile{
			Path:       rel,
			ContentB64: base64.StdEncoding.EncodeToString(content),
			SHA256:     hex.EncodeToString(sum[:]),
		}
	}
	b1 := CertBundle{
		Version: ProtocolVersion,
		Files: []CertFile{
			makeFile("caddy/certificates/acme/api.test/api.test.crt", []byte("crt-v1")),
			makeFile("caddy/certificates/acme/api.test/api.test.key", []byte("key-v1")),
			makeFile("caddy/certificates/acme/api.test/api.test.json", []byte(`{"v":1}`)),
		},
	}
	st1, err := InstallCertBundle(root, b1)
	if err != nil || !st1.Verified || st1.Updated != 3 || st1.Files != 3 {
		t.Fatalf("initial install failed: st=%+v err=%v", st1, err)
	}
	// Identical re-install takes fast no-op path.
	stSame, err := InstallCertBundle(root, b1)
	if err != nil || !stSame.Verified || stSame.Updated != 0 || stSame.Pruned != 0 {
		t.Fatalf("no-op reinstall unexpected: st=%+v err=%v", stSame, err)
	}
	// Rotate to v2 under a different issuer subdir; v1 files must be pruned atomically.
	b2 := CertBundle{
		Version: ProtocolVersion,
		Files: []CertFile{
			makeFile("caddy/certificates/acme2/api.test/api.test.crt", []byte("crt-v2")),
			makeFile("caddy/certificates/acme2/api.test/api.test.key", []byte("key-v2")),
			makeFile("caddy/certificates/acme2/api.test/api.test.json", []byte(`{"v":2}`)),
		},
	}
	st2, err := InstallCertBundle(root, b2)
	if err != nil || !st2.Verified || st2.Updated != 3 || st2.Pruned != 3 {
		t.Fatalf("rotation swap failed: st=%+v err=%v", st2, err)
	}
	got, err := os.ReadFile(filepath.Join(root, "caddy/certificates/acme2/api.test/api.test.crt"))
	if err != nil || !bytes.Equal(got, []byte("crt-v2")) {
		t.Fatalf("expected v2 cert, got %q err=%v", got, err)
	}
	if _, err := os.Lstat(filepath.Join(root, "caddy/certificates/acme/api.test/api.test.crt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected v1 cert pruned, got err=%v", err)
	}
	// Crash recovery: move certificates -> certificates.prev-crash and verify next install recovers.
	certsDir := filepath.Join(root, "caddy/certificates")
	prevDir := filepath.Join(root, "caddy/certificates.prev-crash")
	check(t, os.Rename(certsDir, prevDir))
	stRec, err := InstallCertBundle(root, b2)
	if err != nil || !stRec.Verified || stRec.Updated != 0 {
		t.Fatalf("crash recovery failed: st=%+v err=%v", stRec, err)
	}
	if _, err := os.Lstat(prevDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected leftover prev dir removed, got err=%v", err)
	}
}
