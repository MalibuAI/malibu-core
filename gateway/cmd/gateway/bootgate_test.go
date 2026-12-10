package main

import (
	"context"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/dbimport"
	"github.com/augstar/macprovider-gateway/internal/storage/sqlite"
)

type flakyRecordReader struct {
	failures int
	calls    int
	record   sqlite.ImportRecord
	found    bool
}

func (r *flakyRecordReader) ImportRecord(context.Context) (sqlite.ImportRecord, bool, error) {
	r.calls++
	if r.calls <= r.failures {
		return sqlite.ImportRecord{}, false, errors.New("database is locked")
	}
	return r.record, r.found, nil
}

func noSleep(context.Context, time.Duration) error { return nil }

// TestBootGateRetriesRecordLookup: a transient lookup error is retried (3
// attempts); a lookup that keeps failing exits as "cannot determine",
// never as "not measured".
func TestBootGateRetriesRecordLookup(t *testing.T) {
	ctx := context.Background()
	if len(importRecordLookupDelays) != 2 {
		t.Fatalf("want 3 attempts, got %d delays", len(importRecordLookupDelays))
	}
	never := func() (string, error) { return "", errors.New("must not be read") }

	r := &flakyRecordReader{failures: 2}
	gate := retryingImportRecordReader{inner: r, delays: importRecordLookupDelays, sleep: noSleep}
	if err := dbimport.CheckBootProof(ctx, gate, filepath.Join(t.TempDir(), "gateway.db"), never); err != nil || r.calls != 3 {
		t.Fatalf("transient errors: err=%v calls=%d", err, r.calls)
	}

	r = &flakyRecordReader{failures: 99}
	gate = retryingImportRecordReader{inner: r, delays: importRecordLookupDelays, sleep: noSleep}
	err := dbimport.CheckBootProof(ctx, gate, filepath.Join(t.TempDir(), "gateway.db"), never)
	if !errors.Is(err, dbimport.ErrImportUndetermined) || errors.Is(err, dbimport.ErrBootUnproven) || r.calls != 3 {
		t.Fatalf("persistent errors: err=%v calls=%d", err, r.calls)
	}
	if !strings.HasPrefix(err.Error(), "cannot determine whether the database was imported: ") {
		t.Fatalf("message = %q", err.Error())
	}
}

func importedTestDB(t *testing.T) (string, *sqlite.Store) {
	t.Helper()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "data", "gateway.db")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	seed, err := sqlite.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	if err := seed.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := sqlite.LockDownImportedDB(ctx, path, time.Now(), sqlite.ImportRecord{SHA256: strings.Repeat("ab", 32)}); err != nil {
		t.Fatal(err)
	}
	store, err := sqlite.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return path, store
}

// TestImportBootGateKernelBootIDFailureFailsClosed: an imported database
// whose boot id cannot be read does not start; a non-imported one does.
func TestImportBootGateKernelBootIDFailureFailsClosed(t *testing.T) {
	ctx := context.Background()
	failing := func() (string, error) { return "", errors.New("read kernel boot id: no such file") }
	path, store := importedTestDB(t)
	if err := importBootGate(ctx, store, path, failing); !errors.Is(err, dbimport.ErrBootUnproven) {
		t.Fatalf("imported database with unreadable boot id: %v", err)
	}
	plainPath := filepath.Join(t.TempDir(), "gateway.db")
	plain, err := sqlite.Open(ctx, plainPath)
	if err != nil {
		t.Fatal(err)
	}
	defer plain.Close()
	if err := importBootGate(ctx, plain, plainPath, failing); err != nil {
		t.Fatalf("non-imported database refused: %v", err)
	}
}

// TestImportBootGateRunsBeforeJournalRouterListener: in main, the gate
// call comes after sqlite.Open and before the settlement journal, the
// read-only handle, the -check return, the router and the listener.
func TestImportBootGateRunsBeforeJournalRouterListener(t *testing.T) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "main.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	first := map[string]token.Pos{}
	var mainFn *ast.FuncDecl
	for _, d := range file.Decls {
		if fn, ok := d.(*ast.FuncDecl); ok && fn.Name.Name == "main" {
			mainFn = fn
		}
	}
	if mainFn == nil {
		t.Fatal("main not found")
	}
	ast.Inspect(mainFn, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		var name string
		switch fn := call.Fun.(type) {
		case *ast.Ident:
			name = fn.Name
		case *ast.SelectorExpr:
			name = fn.Sel.Name
			if x, ok := fn.X.(*ast.Ident); ok {
				name = x.Name + "." + name
			}
		}
		if _, seen := first[name]; !seen && name != "" {
			first[name] = call.Pos()
		}
		return true
	})
	gate, ok := first["importBootGate"]
	if !ok {
		t.Fatal("main does not call importBootGate")
	}
	if open := first["sqlite.Open"]; open == 0 || open > gate {
		t.Fatal("importBootGate must run after sqlite.Open")
	}
	for _, later := range []string{"openSettlementJournalAt", "sqlite.OpenReadOnly", "newGatewayRouter", "newHTTPServer", "httpServer.ListenAndServe"} {
		pos, ok := first[later]
		if !ok {
			t.Fatalf("main no longer calls %s; update this test", later)
		}
		if pos < gate {
			t.Fatalf("%s runs before importBootGate", later)
		}
	}
	// The -check return also comes after the gate.
	var checkReturn token.Pos
	ast.Inspect(mainFn, func(n ast.Node) bool {
		if ifs, ok := n.(*ast.IfStmt); ok {
			if star, ok := ifs.Cond.(*ast.StarExpr); ok {
				if id, ok := star.X.(*ast.Ident); ok && id.Name == "checkOnly" && checkReturn == 0 && ifs.Pos() > first["sqlite.Open"] {
					checkReturn = ifs.Pos()
				}
			}
		}
		return true
	})
	if checkReturn == 0 || checkReturn < gate {
		t.Fatal("the -check return must come after importBootGate")
	}
}

const gatewayMainEnv = "MALIBU_TEST_RUN_GATEWAY_MAIN"

// TestImportBootGateMainCheckRefuses runs the real main with -check on an
// imported database that has no proof for this boot: it exits 4 before the
// settlement journal is opened. On a host without /proc the boot id read
// fails; on Linux the proof is missing; both fail closed.
func TestImportBootGateMainCheckRefuses(t *testing.T) {
	if os.Getenv(gatewayMainEnv) == "1" {
		os.Args = append([]string{"gateway"}, strings.Fields(os.Getenv(gatewayMainEnv+"_ARGS"))...)
		main()
		os.Exit(0)
	}
	path, store := importedTestDB(t)
	_ = store.Close()
	dir := filepath.Dir(path)
	cfgPath := filepath.Join(t.TempDir(), "gateway.yaml")
	cfg := `
listen:
  bind_address: 127.0.0.1
  port: 9443
public:
  base_url: https://api.malibu.tech
coordinator:
  buyer_url: http://127.0.0.1:8443
  operator_url: http://127.0.0.1:8444
  operator_key: operator-key
  service_token: service-token
storage:
  driver: sqlite
  db_path: ` + path + `
auth:
  key_hash_secret: secret
  github_oauth_enabled: false
  demo:
    signing_secret: demo-secret
`
	if err := os.WriteFile(cfgPath, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestImportBootGateMainCheckRefuses$")
	cmd.Env = append(os.Environ(), gatewayMainEnv+"=1", gatewayMainEnv+"_ARGS=-config "+cfgPath+" -check")
	out, err := cmd.CombinedOutput()
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != exitImportBootUnproven {
		t.Fatalf("exit = %v, want %d; output:\n%s", err, exitImportBootUnproven, out)
	}
	if !strings.Contains(string(out), "not measured on this boot") {
		t.Fatalf("output lacks the refusal reason:\n%s", out)
	}
	if _, err := os.Stat(filepath.Join(dir, "settlement-journal")); !os.IsNotExist(err) {
		t.Fatalf("settlement journal opened before the gate refused: %v", err)
	}

	// Control: the same run on a non-imported database passes the gate and
	// opens the journal, so the assertion above is meaningful.
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	cmd = exec.Command(os.Args[0], "-test.run=^TestImportBootGateMainCheckRefuses$")
	cmd.Env = append(os.Environ(), gatewayMainEnv+"=1", gatewayMainEnv+"_ARGS=-config "+cfgPath+" -check")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("non-imported -check: %v\n%s", err, out)
	}
	if _, err := os.Stat(filepath.Join(dir, "settlement-journal")); err != nil {
		t.Fatalf("control run did not open the journal: %v", err)
	}
}
