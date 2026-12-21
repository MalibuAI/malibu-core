package replica

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestPromoteHappyPathAndNextStartGeneration(t *testing.T) {
	h := newHarness(t, 8)
	fill(t, h.src, 200, 300)
	st := h.sync(t)
	if !st.Verified {
		t.Fatalf("initial sync failed: %+v", st)
	}
	res, err := Promote(context.Background(), h.dstPath, PromoteOptions{
		CheckSchema: func(ctx context.Context, db *sql.DB) error { return nil },
	})
	if err != nil {
		t.Fatalf("Promote failed: %v", err)
	}
	if res.DryRun || !res.SchemaChecked || res.Recovered {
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

func TestPromoteDualMarkerCrashRecovery(t *testing.T) {
	h := newHarness(t, 8)
	fill(t, h.src, 50, 100)
	h.sync(t)

	pending := h.sid
	pending.Generation++
	check(t, writeFileAtomicMode(h.dstPath+IdentitySuffix, encodeIdentity(pending, true), 0o600))

	res, err := Promote(context.Background(), h.dstPath, PromoteOptions{})
	if err != nil {
		t.Fatalf("expected crash-recovery completion, got %v", err)
	}
	if !res.Recovered || res.Identity != pending {
		t.Fatalf("unexpected recovery result: %+v", res)
	}
	if _, err := os.Lstat(h.dstPath + MarkerSuffix); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected .replica removed after recovery, got %v", err)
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

	t.Run("mismatched existing source identity", func(t *testing.T) {
		h := newHarness(t, 8)
		fill(t, h.src, 50, 100)
		h.sync(t)
		check(t, writeFileAtomic(h.dstPath+IdentitySuffix, encodeIdentity(h.sid, true)))
		if _, err := Promote(ctx, h.dstPath, PromoteOptions{}); err == nil {
			t.Fatal("expected error when .replica-source generation is not ahead of marker")
		}
	})

	t.Run("generation overflow headroom", func(t *testing.T) {
		h := newHarness(t, 8)
		fill(t, h.src, 50, 100)
		h.sync(t)
		nearMax := h.sid
		nearMax.Generation = math.MaxUint64 - 1
		check(t, writeFileAtomic(h.dstPath+MarkerSuffix, encodeRecord(record{}, nearMax, true)))
		if _, err := Promote(ctx, h.dstPath, PromoteOptions{}); err == nil {
			t.Fatal("expected error when marker generation lacks StartGeneration headroom")
		}
		if _, err := Promote(ctx, h.dstPath, PromoteOptions{MinGeneration: math.MaxUint64}); err == nil {
			t.Fatal("expected error when MinGeneration == math.MaxUint64")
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

	t.Run("negative application_id", func(t *testing.T) {
		h := newHarness(t, 8)
		fill(t, h.src, 50, 100)
		h.sync(t)
		db, err := sql.Open("sqlite", "file:"+h.dstPath+"?mode=rw")
		check(t, err)
		_, err = db.Exec(`PRAGMA application_id = -1`)
		_ = db.Close()
		check(t, err)
		if _, err := Promote(ctx, h.dstPath, PromoteOptions{}); err == nil {
			t.Fatal("expected error on negative application_id")
		}
	})

	t.Run("schema ahead", func(t *testing.T) {
		h := newHarness(t, 8)
		fill(t, h.src, 50, 100)
		h.sync(t)
		_, err := Promote(ctx, h.dstPath, PromoteOptions{
			CheckSchema: func(ctx context.Context, db *sql.DB) error {
				return fmt.Errorf("%w: version 99 > max 20", ErrSchemaAhead)
			},
		})
		if !errors.Is(err, ErrSchemaAhead) {
			t.Fatalf("expected ErrSchemaAhead, got %v", err)
		}
	})

	t.Run("non-schema-ahead error preserved", func(t *testing.T) {
		h := newHarness(t, 8)
		fill(t, h.src, 50, 100)
		h.sync(t)
		sentinel := errors.New("io error")
		_, err := Promote(ctx, h.dstPath, PromoteOptions{
			CheckSchema: func(ctx context.Context, db *sql.DB) error {
				return sentinel
			},
		})
		if errors.Is(err, ErrSchemaAhead) || !errors.Is(err, sentinel) {
			t.Fatalf("expected sentinel without ErrSchemaAhead, got %v", err)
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

	t.Run("symlink db rejected", func(t *testing.T) {
		h := newHarness(t, 8)
		fill(t, h.src, 50, 100)
		h.sync(t)
		realDB := filepath.Join(t.TempDir(), "real.db")
		data, err := os.ReadFile(h.dstPath)
		check(t, err)
		check(t, os.WriteFile(realDB, data, 0o600))
		check(t, os.Remove(h.dstPath))
		check(t, os.Symlink(realDB, h.dstPath))
		if _, err := Promote(ctx, h.dstPath, PromoteOptions{}); err == nil {
			t.Fatal("expected symlink db rejection")
		}
	})
}

func TestReadOnlyDSNEscapesURIChars(t *testing.T) {
	dsn := readOnlyDSN("/tmp/a?mode=rwc#frag%25.db")
	if strings.Contains(dsn, "?mode=rwc") || strings.Contains(dsn, "#frag") {
		t.Fatalf("unescaped URI chars in DSN: %s", dsn)
	}
	if !strings.Contains(dsn, "mode=ro") || !strings.Contains(dsn, "query_only") {
		t.Fatalf("expected mode=ro and query_only(1) in DSN: %s", dsn)
	}
}

func TestPromoteBatchHoldsLocksAndReportsFailure(t *testing.T) {
	h1 := newHarness(t, 8)
	fill(t, h1.src, 50, 100)
	h1.sync(t)
	h2 := newHarness(t, 8)
	fill(t, h2.src, 50, 100)
	h2.sync(t)

	// Hold lock on h2 -> PromoteBatch must fail before promoting h1.
	unlock, err := lockCopy(h2.dstPath)
	check(t, err)
	defer unlock()

	_, report, err := PromoteBatch(context.Background(), []PromoteTarget{
		{Name: "gateway", DBPath: h1.dstPath},
		{Name: "seller", DBPath: h2.dstPath},
	}, false)
	if !errors.Is(err, ErrBusy) || report.Failed != "seller" || len(report.Promoted) != 0 {
		t.Fatalf("unexpected PromoteBatch failure: err=%v report=%+v", err, report)
	}
	if len(report.Untouched) != 1 || report.Untouched[0] != "gateway" {
		t.Fatalf("expected gateway in Untouched, got %+v", report)
	}
	id, known, err := ReadCopyIdentity(h1.dstPath)
	if err != nil || !known || id != h1.sid {
		t.Fatalf("ReadCopyIdentity mismatch: id=%+v known=%v err=%v want=%+v", id, known, err, h1.sid)
	}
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

	if _, err := h.follower.SyncOnce(context.Background()); !errors.Is(err, ErrCoolingDown) {
		t.Fatalf("expected ErrCoolingDown while unfenced, got %v", err)
	}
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

func TestInstallCertBundlePairAtomicSwapLockAndRecovery(t *testing.T) {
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

	// Loose dir mode triggers swap back to 0700.
	issuerDir := filepath.Join(root, "caddy/certificates/acme")
	check(t, os.Chmod(issuerDir, 0o755))
	stMode, err := InstallCertBundle(root, b1)
	if err != nil || !stMode.Verified {
		t.Fatalf("dir mode repair failed: st=%+v err=%v", stMode, err)
	}
	fi, err := os.Lstat(issuerDir)
	check(t, err)
	if fi.Mode().Perm() != 0o700 {
		t.Fatalf("expected repaired dir mode 0700, got %04o", fi.Mode().Perm())
	}

	// Stray non-cert file triggers prune swap.
	stray := filepath.Join(root, "caddy/certificates/acme/stray.txt")
	check(t, os.WriteFile(stray, []byte("junk"), 0o600))
	stStray, err := InstallCertBundle(root, b1)
	if err != nil || !stStray.Verified || stStray.Pruned != 1 {
		t.Fatalf("expected stray pruned: st=%+v err=%v", stStray, err)
	}

	// Rotate to v2 under a different issuer subdir; v1 files pruned atomically.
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

	// Lock contention returns ErrBusy.
	unlock, err := lockCerts(filepath.Join(root, "caddy"), "certificates")
	check(t, err)
	if _, err := InstallCertBundle(root, b2); !errors.Is(err, ErrBusy) {
		unlock()
		t.Fatalf("expected ErrBusy under held certs lock, got %v", err)
	}
	unlock()

	// Multiple timestamped .prev-* dirs: recovery restores newest and deletes older.
	certsDir := filepath.Join(root, "caddy/certificates")
	olderPrev := filepath.Join(root, "caddy/certificates.prev-0000000000000000001-ffff")
	newerPrev := filepath.Join(root, "caddy/certificates.prev-0000000000000000002-0000")
	check(t, os.MkdirAll(filepath.Join(olderPrev, "old"), 0o700))
	check(t, os.WriteFile(filepath.Join(olderPrev, "old/marker"), []byte("old"), 0o600))
	check(t, os.Rename(certsDir, newerPrev))
	_ = os.Chtimes(olderPrev, time.Unix(100, 0), time.Unix(100, 0))
	check(t, RecoverCertsSwap(root))
	got, err = os.ReadFile(filepath.Join(root, "caddy/certificates/acme2/api.test/api.test.crt"))
	if err != nil || !bytes.Equal(got, []byte("crt-v2")) {
		t.Fatalf("expected newest prev restored, got %q err=%v", got, err)
	}
	if _, err := os.Lstat(olderPrev); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected older prev removed, got err=%v", err)
	}

	// RecoverCertsSwap rejects symlinked cleanRoot.
	linkRoot := filepath.Join(t.TempDir(), "link-root")
	check(t, os.Symlink(root, linkRoot))
	if err := RecoverCertsSwap(linkRoot); err == nil {
		t.Fatal("expected symlink rejection on RecoverCertsSwap root")
	}
}
