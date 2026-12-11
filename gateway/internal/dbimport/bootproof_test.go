package dbimport

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/augstar/macprovider-gateway/internal/storage/sqlite"
)

func readProof(t *testing.T, dir string) (BootProof, bool) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, BootProofName))
	if os.IsNotExist(err) {
		return BootProof{}, false
	}
	if err != nil {
		t.Fatal(err)
	}
	var p BootProof
	if err := json.Unmarshal(data, &p); err != nil {
		t.Fatal(err)
	}
	return p, true
}

func openStore(t *testing.T, dbPath string) *sqlite.Store {
	t.Helper()
	s, err := sqlite.Open(context.Background(), dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func bootIDs(id string) BootIDFunc { return func() (string, error) { return id, nil } }

// TestImportWritesBootProofOnlyAfterEmission: the first import and every
// later boot of an imported database write the proof for the current boot;
// a failed emission writes none (and leaves an older proof stale), and a
// non-imported database gets none.
func TestImportWritesBootProofOnlyAfterEmission(t *testing.T) {
	f := exportFixture(t, newSourceDB(t, nil))
	dir := filepath.Join(t.TempDir(), "data")
	dbPath := filepath.Join(dir, "gateway.db")
	if out, err := runImport(t, dbPath, f.env(), f.srv, nil); err != nil || out != OutcomeImported {
		t.Fatalf("import: %v %v", out, err)
	}
	p, ok := readProof(t, dir)
	if !ok || p.BootID != testBootIDValue || p.SHA256 != f.sha {
		t.Fatalf("first import proof = %+v (present %v)", p, ok)
	}

	// Next boot: a failed emission writes no new proof.
	nextBoot := "00000000-0000-4000-8000-000000000002"
	failing := &fakeEmitter{err: errors.New("agent down")}
	if _, err := Import(context.Background(), Options{DBPath: dbPath, emitter: failing, bootID: bootIDs(nextBoot)}); err == nil {
		t.Fatal("failed emission accepted")
	}
	if p, _ := readProof(t, dir); p.BootID != testBootIDValue {
		t.Fatalf("proof rewritten after a failed emission: %+v", p)
	}
	// A successful emission on that boot writes it.
	if out, err := Import(context.Background(), Options{DBPath: dbPath, emitter: &fakeEmitter{}, bootID: bootIDs(nextBoot)}); err != nil || out != OutcomeRestart {
		t.Fatalf("reboot: %v %v", out, err)
	}
	if p, _ := readProof(t, dir); p.BootID != nextBoot || p.SHA256 != f.sha {
		t.Fatalf("reboot proof = %+v", p)
	}
	if names, _ := filepath.Glob(filepath.Join(dir, tempPrefix+"*")); len(names) != 0 {
		t.Fatalf("temp files left: %v", names)
	}

	// First import whose emission fails: no proof.
	dir2 := filepath.Join(t.TempDir(), "data")
	if _, err := runImport(t, filepath.Join(dir2, "gateway.db"), f.env(), f.srv, &fakeEmitter{err: errors.New("agent down")}); err == nil {
		t.Fatal("failed emission accepted")
	}
	if _, ok := readProof(t, dir2); ok {
		t.Fatal("proof written without an emission")
	}

	// Non-imported database: nothing written, boot id never read.
	plain := filepath.Join(t.TempDir(), "gateway.db")
	newEmptyGatewayDB(t, plain)
	noBootID := func() (string, error) { return "", errors.New("must not be read") }
	if out, err := Import(context.Background(), Options{DBPath: plain, emitter: &fakeEmitter{}, bootID: noBootID}); err != nil || out != OutcomeRestart {
		t.Fatalf("non-imported: %v %v", out, err)
	}
	if _, ok := readProof(t, filepath.Dir(plain)); ok {
		t.Fatal("proof written for a non-imported database")
	}
}

// TestCheckBootProof is the gateway's startup gate.
func TestCheckBootProof(t *testing.T) {
	ctx := context.Background()
	f := exportFixture(t, newSourceDB(t, nil))
	dir := filepath.Join(t.TempDir(), "data")
	dbPath := filepath.Join(dir, "gateway.db")
	if _, err := runImport(t, dbPath, f.env(), f.srv, nil); err != nil {
		t.Fatal(err)
	}
	store := openStore(t, dbPath)
	proofPath := filepath.Join(dir, BootProofName)
	good, err := os.ReadFile(proofPath)
	if err != nil {
		t.Fatal(err)
	}

	if err := CheckBootProof(ctx, store, dbPath, testBootID); err != nil {
		t.Fatalf("matching proof refused: %v", err)
	}
	if err := CheckBootProof(ctx, store, dbPath, bootIDs("another-boot")); !errors.Is(err, ErrBootUnproven) {
		t.Fatalf("stale boot id: %v", err)
	}
	if err := writeBootProof(dir, BootProof{BootID: testBootIDValue, SHA256: "00" + f.sha[2:]}); err != nil {
		t.Fatal(err)
	}
	if err := CheckBootProof(ctx, store, dbPath, testBootID); !errors.Is(err, ErrBootUnproven) {
		t.Fatalf("sha mismatch: %v", err)
	}
	if err := os.WriteFile(proofPath, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := CheckBootProof(ctx, store, dbPath, testBootID); !errors.Is(err, ErrBootUnproven) {
		t.Fatalf("garbage proof: %v", err)
	}
	if err := os.Remove(proofPath); err != nil {
		t.Fatal(err)
	}
	if err := CheckBootProof(ctx, store, dbPath, testBootID); !errors.Is(err, ErrBootUnproven) {
		t.Fatalf("missing proof: %v", err)
	}
	if err := CheckBootProof(ctx, store, dbPath, func() (string, error) { return "", errors.New("no boot id") }); !errors.Is(err, ErrBootUnproven) {
		t.Fatalf("boot id unreadable: %v", err)
	}
	if err := os.WriteFile(proofPath, good, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := CheckBootProof(ctx, store, dbPath, testBootID); err != nil {
		t.Fatalf("restored proof refused: %v", err)
	}

	// Non-imported database without a proof starts; the boot id is not read.
	plain := filepath.Join(t.TempDir(), "gateway.db")
	if err := CheckBootProof(ctx, openStore(t, plain), plain, func() (string, error) { return "", errors.New("must not be read") }); err != nil {
		t.Fatalf("non-imported database refused: %v", err)
	}

	// Record lookup error (closed store): refused.
	closed, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "gateway.db"))
	if err != nil {
		t.Fatal(err)
	}
	_ = closed.Close()
	if err := CheckBootProof(ctx, closed, plain, testBootID); !errors.Is(err, ErrImportUndetermined) || errors.Is(err, ErrBootUnproven) {
		t.Fatalf("lookup error: %v", err)
	}
}
