package dbimport

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/storage"
	"github.com/augstar/macprovider-gateway/internal/storage/sqlite"
)

// ---- fixtures ---------------------------------------------------------

// newSourceDB creates a migrated gateway.db and runs mutate against it with
// a raw connection (rows the store API has no direct writer for).
func newSourceDB(t *testing.T, mutate func(db *sql.DB)) string {
	t.Helper()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "source.db")
	store, err := sqlite.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	// Production may hold an explicitly OPEN runtime kill switch.
	if err := store.SetKillSwitch(ctx, storage.KillSwitchState{UpdatedAt: time.Now().Add(-time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	if mutate != nil {
		db, err := sql.Open("sqlite", path)
		if err != nil {
			t.Fatal(err)
		}
		mutate(db)
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
	}
	return path
}

func insertReplay(t *testing.T, db *sql.DB, req, state string) {
	t.Helper()
	mustExec(t, db, `INSERT INTO wallet_session_replays(session_id, request_id, method, canonical_route, semantic_headers_hash, raw_body_hash, state, created_at, updated_at)
		VALUES('ws9', ?, 'POST', '/v1/chat/completions', x'00', x'00', ?, ?, ?)`, req, state, ts, ts)
}

func mustExec(t *testing.T, db *sql.DB, q string, args ...any) {
	t.Helper()
	if _, err := db.Exec(q, args...); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
}

const ts = "2026-12-01T00:00:00Z"

func insertQuota(t *testing.T, db *sql.DB, req, status string, hold int) {
	mustExec(t, db, `INSERT INTO quota_reservations(account_id, request_id, window_date, reserved_tokens, status, settlement_hold, expires_at, created_at)
		VALUES('acct', ?, '2026-12-01', 10, ?, ?, ?, ?)`, req, status, hold, ts, ts)
}

// fixture is one exported ciphertext served over httptest TLS.
type fixture struct {
	srv    *httptest.Server
	url    string
	key    string
	sha    string
	result ExportResult
}

func exportFixture(t *testing.T, src string) *fixture {
	t.Helper()
	out := filepath.Join(t.TempDir(), "gateway.db.enc")
	res, err := Export(context.Background(), src, out, t.TempDir())
	if err != nil {
		t.Fatalf("export: %v", err)
	}
	ct, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	return serveFixture(t, ct, res)
}

func serveFixture(t *testing.T, ct []byte, res ExportResult) *fixture {
	t.Helper()
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/obj" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(ct)
	}))
	t.Cleanup(srv.Close)
	return &fixture{
		srv:    srv,
		url:    srv.URL + "/obj?X-Signature=presigned-secret",
		key:    base64.StdEncoding.EncodeToString(res.Key),
		sha:    hex.EncodeToString(res.SHA256[:]),
		result: res,
	}
}

// encryptFixture encrypts arbitrary plaintext (e.g. a corrupt database).
func encryptFixture(t *testing.T, plain []byte) *fixture {
	t.Helper()
	key := testKey(t)
	sum := sha256.Sum256(plain)
	var ct bytes.Buffer
	if err := Encrypt(&ct, bytes.NewReader(plain), key, uint64(len(plain)), sum); err != nil {
		t.Fatal(err)
	}
	return serveFixture(t, ct.Bytes(), ExportResult{Key: key, SHA256: sum, PlaintextBytes: uint64(len(plain))})
}

func (f *fixture) env() Env { return Env{URL: f.url, Key: f.key, SHA256: f.sha} }

type fakeEmitter struct {
	mu      sync.Mutex
	events  []string
	payload [][]byte
	err     error
}

func (e *fakeEmitter) Emit(_ context.Context, event string, payload []byte) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.err != nil {
		return e.err
	}
	e.events = append(e.events, event)
	e.payload = append(e.payload, append([]byte(nil), payload...))
	return nil
}

const testBootIDValue = "00000000-0000-4000-8000-000000000001"

func testBootID() (string, error) { return testBootIDValue, nil }

func runImport(t *testing.T, dbPath string, env Env, srv *httptest.Server, emitter EventEmitter) (Outcome, error) {
	t.Helper()
	opts := Options{DBPath: dbPath, Env: env, bootID: testBootID}
	if srv != nil {
		opts.downloader = testDownloader(srv, 0, 30*time.Second)
	}
	if emitter != nil {
		opts.emitter = emitter
	} else if env.allSet() {
		// Measurement is required whenever an import is configured.
		opts.emitter = &fakeEmitter{}
	}
	return Import(context.Background(), opts)
}

// newEmptyGatewayDB is what a gateway's normal fresh start leaves: a
// migrated database with no import record.
func newEmptyGatewayDB(t *testing.T, dbPath string) {
	t.Helper()
	store, err := sqlite.Open(context.Background(), dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
}

func dirNames(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

func assertOnlyEntries(t *testing.T, dir string, want ...string) {
	t.Helper()
	got := dirNames(t, dir)
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("dir entries = %v, want %v", got, want)
	}
}

// ---- end to end -------------------------------------------------------

func TestExportImportEndToEnd(t *testing.T) {
	src := newSourceDB(t, func(db *sql.DB) {
		insertQuota(t, db, "settled-1", "settled", 0)
		insertQuota(t, db, "stale-1", "stale_held", 1) // terminal, not in flight
	})
	srcBefore, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	f := exportFixture(t, src)
	if after, _ := os.ReadFile(src); !bytes.Equal(after, srcBefore) {
		t.Fatal("export modified the source database")
	}
	// A stopped gateway's database: the normal read connection may leave
	// empty -wal/-shm, but nothing else, and the database file is unchanged.
	for _, name := range dirNames(t, filepath.Dir(src)) {
		if name != filepath.Base(src) && name != filepath.Base(src)+"-wal" && name != filepath.Base(src)+"-shm" {
			t.Fatalf("export created %s next to the source", name)
		}
	}

	dir := filepath.Join(t.TempDir(), "data")
	dbPath := filepath.Join(dir, "gateway.db")
	emitter := &fakeEmitter{}
	var log bytes.Buffer
	opts := Options{DBPath: dbPath, Env: f.env(), downloader: testDownloader(f.srv, 0, 30*time.Second), emitter: emitter, Log: &log, bootID: testBootID}
	outcome, err := Import(context.Background(), opts)
	if err != nil || outcome != OutcomeImported {
		t.Fatalf("import: %v %v", outcome, err)
	}
	assertOnlyEntries(t, dir, BootProofName, MarkerName, "gateway.db")
	if strings.Contains(log.String(), f.key) || strings.Contains(log.String(), "presigned-secret") {
		t.Fatalf("log leaks a secret: %s", log.String())
	}

	// Marker.
	m, err := ReadMarker(filepath.Join(dir, MarkerName))
	if err != nil {
		t.Fatal(err)
	}
	if m.SHA256 != f.sha || m.PlaintextBytes != f.result.PlaintextBytes || m.SchemaVersion < 1 {
		t.Fatalf("marker = %+v", m)
	}
	if _, err := time.Parse(time.RFC3339, m.ImportedAt); err != nil {
		t.Fatalf("marker time: %v", err)
	}
	raw, _ := os.ReadFile(filepath.Join(dir, MarkerName))
	if strings.Contains(string(raw), f.key) || strings.Contains(string(raw), "https") {
		t.Fatalf("marker holds key or URL: %s", raw)
	}
	if info, _ := os.Stat(dbPath); info.Mode().Perm() != 0o600 {
		t.Fatalf("gateway.db mode %v", info.Mode().Perm())
	}

	// Event: emitted once, payload is the raw digest.
	if len(emitter.events) != 1 || emitter.events[0] != ImportEventName || hex.EncodeToString(emitter.payload[0]) != f.sha {
		t.Fatalf("events = %v", emitter.events)
	}

	// Kill switch locked, with a nonzero updated_at, over the source's open state.
	store, err := sqlite.Open(context.Background(), dbPath)
	if err != nil {
		t.Fatal(err)
	}
	state, err := store.GetKillSwitch(context.Background())
	_ = store.Close()
	if err != nil || !state.AllPublicAPI || !state.DemoOnly || !state.InstantSignupOff || state.UpdatedAt.IsZero() {
		t.Fatalf("kill switch = %+v err=%v", state, err)
	}
	// The import identity lives inside the database.
	rec, found, err := sqlite.ReadImportRecord(context.Background(), dbPath)
	if err != nil || !found || rec.SHA256 != f.sha || rec != sqlite.ImportRecord(m) {
		t.Fatalf("import record = %+v found=%v err=%v (marker %+v)", rec, found, err, m)
	}

	// Rerun with the env still set (a reboot): already imported, and the
	// event is emitted again because RTMR3 starts empty on every boot.
	if outcome, err := Import(context.Background(), opts); err != nil || outcome != OutcomeAlreadyImported {
		t.Fatalf("rerun: %v %v", outcome, err)
	}
	if len(emitter.events) != 2 || hex.EncodeToString(emitter.payload[1]) != f.sha {
		t.Fatalf("reboot did not re-emit: %v", emitter.events)
	}
	// Env cleared, socket still configured: restart, re-emitted again.
	if outcome, err := runImport(t, dbPath, Env{}, nil, emitter); err != nil || outcome != OutcomeRestart {
		t.Fatalf("cleared env: %v %v", outcome, err)
	}
	if len(emitter.events) != 3 {
		t.Fatalf("cleared env with socket did not re-emit: %d", len(emitter.events))
	}
	// Env cleared and no socket: an imported database must not boot
	// unmeasured.
	if _, err := runImport(t, dbPath, Env{}, nil, nil); err == nil || !strings.Contains(err.Error(), "imported database requires the measurement socket") {
		t.Fatalf("imported database booted without the socket: %v", err)
	}
	// A failing re-emission fails closed.
	if _, err := runImport(t, dbPath, Env{}, nil, &fakeEmitter{err: errors.New("agent down")}); err == nil {
		t.Fatal("failed re-emission did not fail the boot")
	}
}

// ---- decision rule ----------------------------------------------------

func TestImportDecisionRule(t *testing.T) {
	f := exportFixture(t, newSourceDB(t, nil))
	full := f.env()

	t.Run("a partial env", func(t *testing.T) {
		for _, env := range []Env{
			{URL: full.URL},
			{Key: full.Key},
			{SHA256: full.SHA256},
			{URL: full.URL, Key: full.Key},
			{Key: full.Key, SHA256: full.SHA256},
		} {
			dbPath := filepath.Join(t.TempDir(), "gateway.db")
			if _, err := runImport(t, dbPath, env, f.srv, nil); err == nil || !strings.Contains(err.Error(), "partial") {
				t.Fatalf("env %+v: got %v", env.redacted(), err)
			}
		}
	})
	t.Run("b exists no env", func(t *testing.T) {
		dir := t.TempDir()
		dbPath := filepath.Join(dir, "gateway.db")
		os.WriteFile(dbPath, []byte("x"), 0o600)
		if out, err := runImport(t, dbPath, Env{}, nil, nil); err != nil || out != OutcomeRestart {
			t.Fatalf("%v %v", out, err)
		}
	})
	t.Run("b exists env no record", func(t *testing.T) {
		dir := t.TempDir()
		dbPath := filepath.Join(dir, "gateway.db")
		newEmptyGatewayDB(t, dbPath)
		_, err := runImport(t, dbPath, full, f.srv, nil)
		if err == nil || !strings.Contains(err.Error(), "volume already has a database; refusing to import over it") {
			t.Fatalf("got %v", err)
		}
	})
	t.Run("b exists env, a matching marker file does not count", func(t *testing.T) {
		dir := t.TempDir()
		dbPath := filepath.Join(dir, "gateway.db")
		newEmptyGatewayDB(t, dbPath)
		writeMarker(filepath.Join(dir, MarkerName), Marker{SHA256: full.SHA256})
		if _, err := runImport(t, dbPath, full, f.srv, nil); err == nil || !strings.Contains(err.Error(), "refusing to import over it") {
			t.Fatalf("got %v", err)
		}
	})
	t.Run("b exists env, unreadable database fails closed", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "gateway.db")
		os.WriteFile(dbPath, []byte("not a database at all, long enough to be read as a header....................................................."), 0o600)
		if _, err := runImport(t, dbPath, full, f.srv, nil); err == nil {
			t.Fatal("garbage database accepted")
		}
	})
	t.Run("socket set, non-imported database", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "gateway.db")
		newEmptyGatewayDB(t, dbPath)
		em := &fakeEmitter{}
		if out, err := runImport(t, dbPath, Env{}, nil, em); err != nil || out != OutcomeRestart || len(em.events) != 0 {
			t.Fatalf("%v %v events=%d", out, err, len(em.events))
		}
	})
	t.Run("measurement required", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "gateway.db")
		_, err := Import(context.Background(), Options{DBPath: dbPath, Env: full, downloader: testDownloader(f.srv, 0, 30*time.Second)})
		if err == nil || !strings.Contains(err.Error(), EnvEventSocket) {
			t.Fatalf("got %v", err)
		}
		if _, err := os.Stat(dbPath); !os.IsNotExist(err) {
			t.Fatal("unmeasured import installed a database")
		}
	})
	t.Run("d allows lost+found", func(t *testing.T) {
		dir := t.TempDir()
		os.Mkdir(filepath.Join(dir, "lost+found"), 0o700)
		if out, err := runImport(t, filepath.Join(dir, "gateway.db"), full, f.srv, nil); err != nil || out != OutcomeImported {
			t.Fatalf("%v %v", out, err)
		}
	})
	t.Run("c fresh", func(t *testing.T) {
		dir := t.TempDir()
		os.MkdirAll(filepath.Join(dir, "settlement-journal"), 0o700) // irrelevant without env
		if out, err := runImport(t, filepath.Join(dir, "gateway.db"), Env{}, nil, nil); err != nil || out != OutcomeFresh {
			t.Fatalf("%v %v", out, err)
		}
		if _, err := os.Stat(filepath.Join(dir, "gateway.db")); !os.IsNotExist(err) {
			t.Fatal("fresh start created a database")
		}
	})
	t.Run("d missing dir is created", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "new", "gateway.db")
		if out, err := runImport(t, dbPath, full, f.srv, nil); err != nil || out != OutcomeImported {
			t.Fatalf("%v %v", out, err)
		}
	})
	for _, foreign := range []string{"settlement-journal", "gateway.db-wal", "gateway.db-shm", ".instance.lock", "notes.txt"} {
		t.Run("d refuses "+foreign, func(t *testing.T) {
			dir := t.TempDir()
			if foreign == "settlement-journal" {
				os.Mkdir(filepath.Join(dir, foreign), 0o700)
			} else {
				os.WriteFile(filepath.Join(dir, foreign), nil, 0o600)
			}
			_, err := runImport(t, filepath.Join(dir, "gateway.db"), full, f.srv, nil)
			if err == nil || !strings.Contains(err.Error(), "not empty") {
				t.Fatalf("got %v", err)
			}
			assertOnlyEntries(t, dir, foreign)
		})
	}
	t.Run("d cleans leftovers", func(t *testing.T) {
		dir := t.TempDir()
		for _, n := range []string{tempPrefix + "dead", tempPrefix + "dead-wal", tempPrefix + "dead-shm"} {
			os.WriteFile(filepath.Join(dir, n), []byte("junk"), 0o600)
		}
		writeMarker(filepath.Join(dir, MarkerName), Marker{SHA256: "stale"})
		if out, err := runImport(t, filepath.Join(dir, "gateway.db"), full, f.srv, nil); err != nil || out != OutcomeImported {
			t.Fatalf("%v %v", out, err)
		}
		assertOnlyEntries(t, dir, BootProofName, MarkerName, "gateway.db")
	})
	t.Run("invalid values", func(t *testing.T) {
		for _, env := range []Env{
			{URL: "http://x.example/obj", Key: full.Key, SHA256: full.SHA256},
			{URL: full.URL, Key: "not-base64!!", SHA256: full.SHA256},
			{URL: full.URL, Key: base64.StdEncoding.EncodeToString(make([]byte, 16)), SHA256: full.SHA256},
			{URL: full.URL, Key: full.Key, SHA256: "abc"},
		} {
			if _, err := runImport(t, filepath.Join(t.TempDir(), "gateway.db"), env, f.srv, nil); err == nil {
				t.Fatalf("env %+v accepted", env.redacted())
			}
		}
	})
}

func (e Env) redacted() Env {
	if e.Key != "" {
		e.Key = "<set>"
	}
	return e
}

// ---- refusals ---------------------------------------------------------

func expectRefusal(t *testing.T, f *fixture, env Env, want string) error {
	t.Helper()
	dir := t.TempDir()
	_, err := runImport(t, filepath.Join(dir, "gateway.db"), env, f.srv, nil)
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("got %v, want %q", err, want)
	}
	// Nothing survives a failed import: no temp files, no marker, no DB.
	assertOnlyEntries(t, dir)
	return err
}

func TestImportRefusals(t *testing.T) {
	var errs []error
	var secrets []string
	good := exportFixture(t, newSourceDB(t, nil))
	secrets = append(secrets, good.key)

	t.Run("sha pin mismatch", func(t *testing.T) {
		other := exportFixture(t, newSourceDB(t, func(db *sql.DB) { insertQuota(t, db, "x", "settled", 0) }))
		env := good.env()
		env.SHA256 = other.sha // a valid ciphertext, but not the pinned one
		errs = append(errs, expectRefusal(t, good, env, "does not match DB_IMPORT_SHA256"))
	})
	t.Run("wrong key", func(t *testing.T) {
		env := good.env()
		env.Key = base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{7}, KeySize))
		secrets = append(secrets, env.Key)
		errs = append(errs, expectRefusal(t, good, env, "failed authentication"))
	})
	t.Run("corrupt database", func(t *testing.T) {
		src := newSourceDB(t, func(db *sql.DB) {
			for i := 0; i < 200; i++ {
				insertQuota(t, db, strings.Repeat("r", 200)+string(rune('a'+i%26))+hex.EncodeToString([]byte{byte(i)}), "settled", 0)
			}
		})
		plainPath := filepath.Join(t.TempDir(), "plain.db")
		if err := sqlite.SnapshotInto(context.Background(), src, plainPath); err != nil {
			t.Fatal(err)
		}
		plain, _ := os.ReadFile(plainPath)
		// Smash the middle of the file: page 1 (schema) stays readable.
		for i := len(plain) / 2; i < len(plain)/2+4096 && i < len(plain); i++ {
			plain[i] = 0xff
		}
		f := encryptFixture(t, plain)
		secrets = append(secrets, f.key)
		errs = append(errs, expectRefusal(t, f, f.env(), "integrity"))
	})
	t.Run("not a database", func(t *testing.T) {
		f := encryptFixture(t, []byte("definitely not sqlite"))
		errs = append(errs, expectRefusal(t, f, f.env(), "inspect imported database"))
	})
	t.Run("schema too new", func(t *testing.T) {
		f := exportFixture(t, newSourceDB(t, func(db *sql.DB) {
			mustExec(t, db, `INSERT INTO schema_migrations(version, applied_at) VALUES(9999, ?)`, ts)
		}))
		errs = append(errs, expectRefusal(t, f, f.env(), "exceeds this binary's max-known version"))
	})
	inflight := []struct {
		name   string
		mutate func(db *sql.DB)
		want   string
	}{
		{"active quota reservation", func(db *sql.DB) { insertQuota(t, db, "q1", "active", 0) }, "active quota reservations=1"},
		{"active concurrency reservation", func(db *sql.DB) {
			mustExec(t, db, `INSERT INTO concurrency_reservations(account_id, request_id, status, expires_at, created_at) VALUES('acct','c1','active',?,?)`, ts, ts)
		}, "active concurrency reservations=1"},
		{"active settlement hold", func(db *sql.DB) { insertQuota(t, db, "h1", "active", 1) }, "active settlement holds=1"},
		{"unresolved fallback candidate", func(db *sql.DB) {
			insertQuota(t, db, "f1", "active", 1)
			mustExec(t, db, `INSERT INTO settlement_fallback_candidates(account_id, request_id, required_internal_request_id, reservation_created_at,
				window_date, prompt_tokens, completion_tokens, max_total_tokens, token_source, outcome)
				VALUES('acct','f1','int-1',?,'2026-12-01',1,1,10,'provider_reported','ok')`, ts)
		}, "unresolved settlement fallback candidates=1"},
	}
	for _, status := range []string{"active", "held", "quarantined"} {
		status := status
		inflight = append(inflight, struct {
			name   string
			mutate func(db *sql.DB)
			want   string
		}{"wallet session reservation " + status, func(db *sql.DB) {
			mustExec(t, db, `INSERT INTO wallet_session_reservations(session_id, request_id, account_id, reserved_tokens, status, expires_at, created_at)
				VALUES('ws1','w1','acct',10,?,?,?)`, status, ts, ts)
		}, "open wallet session reservations=1"})
	}
	for _, state := range []string{"claimed", "dispatch_armed", "dispatched"} {
		state := state
		inflight = append(inflight, struct {
			name   string
			mutate func(db *sql.DB)
			want   string
		}{"wallet session replay " + state, func(db *sql.DB) { insertReplay(t, db, "rp1", state) }, "pending wallet session replays=1"})
	}
	for _, tc := range inflight {
		t.Run("in flight "+tc.name, func(t *testing.T) {
			f := exportFixture(t, newSourceDB(t, tc.mutate))
			errs = append(errs, expectRefusal(t, f, f.env(), tc.want))
		})
	}
	t.Run("resolved fallback candidate is not in flight", func(t *testing.T) {
		f := exportFixture(t, newSourceDB(t, func(db *sql.DB) {
			insertQuota(t, db, "f2", "settled", 0)
			mustExec(t, db, `INSERT INTO settlement_fallback_candidates(account_id, request_id, required_internal_request_id, reservation_created_at,
				window_date, prompt_tokens, completion_tokens, max_total_tokens, token_source, outcome)
				VALUES('acct','f2','int-2',?,'2026-12-01',1,1,10,'provider_reported','ok')`, ts)
			mustExec(t, db, `INSERT INTO concurrency_reservations(account_id, request_id, status, expires_at, created_at) VALUES('acct','c2','released',?,?)`, ts, ts)
			for i, status := range []string{"settled", "refunded", "stale_held"} {
				mustExec(t, db, `INSERT INTO wallet_session_reservations(session_id, request_id, account_id, reserved_tokens, status, expires_at, created_at)
					VALUES('ws2',?,'acct',10,?,?,?)`, fmt.Sprint("w", i), status, ts, ts)
			}
			for i, state := range []string{"metadata_only", "finalized", "refunded", "held", "quarantined", "stale_held"} {
				insertReplay(t, db, fmt.Sprint("rpt", i), state)
			}
		}))
		if out, err := runImport(t, filepath.Join(t.TempDir(), "gateway.db"), f.env(), f.srv, nil); err != nil || out != OutcomeImported {
			t.Fatalf("%v %v", out, err)
		}
	})
	t.Run("free space", func(t *testing.T) {
		dir := t.TempDir()
		opts := Options{DBPath: filepath.Join(dir, "gateway.db"), Env: good.env(), downloader: testDownloader(good.srv, 0, 30*time.Second),
			freeBytes: func(string) (uint64, error) { return 1024, nil }, emitter: &fakeEmitter{}}
		_, err := Import(context.Background(), opts)
		if err == nil || !strings.Contains(err.Error(), "free disk space") {
			t.Fatalf("got %v", err)
		}
		assertOnlyEntries(t, dir)
		errs = append(errs, err)
	})
	t.Run("download cap", func(t *testing.T) {
		dir := t.TempDir()
		opts := Options{DBPath: filepath.Join(dir, "gateway.db"), Env: good.env(), downloader: testDownloader(good.srv, 1000, 30*time.Second), emitter: &fakeEmitter{}}
		_, err := Import(context.Background(), opts)
		if err == nil || !strings.Contains(err.Error(), "cap") {
			t.Fatalf("got %v", err)
		}
		assertOnlyEntries(t, dir)
		errs = append(errs, err)
	})
	t.Run("http 404", func(t *testing.T) {
		env := good.env()
		env.URL = good.srv.URL + "/missing?X-Signature=presigned-secret"
		errs = append(errs, expectRefusal(t, good, env, "HTTP 404"))
	})
	t.Run("event emission failure", func(t *testing.T) {
		dir := t.TempDir()
		_, err := runImport(t, filepath.Join(dir, "gateway.db"), good.env(), good.srv, &fakeEmitter{err: errors.New("agent down")})
		if err == nil || !strings.Contains(err.Error(), "agent down") {
			t.Fatalf("got %v", err)
		}
		assertOnlyEntries(t, dir) // the DB must not stay without its event
		errs = append(errs, err)
	})

	t.Run("no secret in any error", func(t *testing.T) {
		if len(errs) == 0 {
			t.Fatal("no errors collected")
		}
		for _, err := range errs {
			msg := err.Error()
			for _, s := range secrets {
				if strings.Contains(msg, s) {
					t.Fatalf("error contains a key: %s", msg)
				}
				raw, _ := base64.StdEncoding.DecodeString(s)
				if strings.Contains(msg, hex.EncodeToString(raw)) {
					t.Fatalf("error contains a hex key: %s", msg)
				}
			}
			if strings.Contains(msg, "presigned-secret") || strings.Contains(msg, "/obj") || strings.Contains(msg, "/missing") {
				t.Fatalf("error contains the URL path or query: %s", msg)
			}
		}
	})
}

// ---- crash recovery ---------------------------------------------------

// A crash after the marker was written but before install leaves marker +
// temp file and no gateway.db. If the operator then clears the env, that run
// must remove both, the gateway's normal fresh start creates an EMPTY
// gateway.db, and setting the env again must NOT report "already imported":
// identity comes from the record inside the database, which an empty
// database lacks.
func TestImportCrashAfterMarkerThenEnvClearedThenSet(t *testing.T) {
	f := exportFixture(t, newSourceDB(t, nil))
	dir := filepath.Join(t.TempDir(), "data")
	dbPath := filepath.Join(dir, "gateway.db")
	if _, err := runImport(t, dbPath, f.env(), f.srv, nil); err != nil {
		t.Fatal(err)
	}
	// Reconstruct the crash: the database is still under its temp name,
	// the marker is already durable.
	if err := os.Rename(dbPath, filepath.Join(dir, tempPrefix+"crashed")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(dir, BootProofName)); err != nil { // written only after install
		t.Fatal(err)
	}
	assertOnlyEntries(t, dir, MarkerName, tempPrefix+"crashed")

	// Env cleared: fresh start, and the leftovers are gone.
	if out, err := runImport(t, dbPath, Env{}, nil, nil); err != nil || out != OutcomeFresh {
		t.Fatalf("cleared env: %v %v", out, err)
	}
	assertOnlyEntries(t, dir)
	newEmptyGatewayDB(t, dbPath) // the gateway's own fresh start

	// Env set again: refused, never "already imported".
	out, err := runImport(t, dbPath, f.env(), f.srv, nil)
	if out == OutcomeAlreadyImported || err == nil || !strings.Contains(err.Error(), "refusing to import over it") {
		t.Fatalf("empty database reported as imported: %v %v", out, err)
	}
}

// The same crash, rerun with the env still set, imports again and emits a
// second identical event.
func TestImportCrashAfterMarkerRerun(t *testing.T) {
	f := exportFixture(t, newSourceDB(t, nil))
	dir := filepath.Join(t.TempDir(), "data")
	dbPath := filepath.Join(dir, "gateway.db")
	emitter := &fakeEmitter{}
	if _, err := runImport(t, dbPath, f.env(), f.srv, emitter); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(dbPath, filepath.Join(dir, tempPrefix+"crashed")); err != nil {
		t.Fatal(err)
	}
	out, err := runImport(t, dbPath, f.env(), f.srv, emitter)
	if err != nil || out != OutcomeImported {
		t.Fatalf("rerun: %v %v", out, err)
	}
	assertOnlyEntries(t, dir, BootProofName, MarkerName, "gateway.db")
	if len(emitter.events) != 2 {
		t.Fatalf("events = %d, want a second identical event", len(emitter.events))
	}
}

// A crash between link and unlink leaves gateway.db plus a second name for
// it; the next run keeps the database and drops the temp name.
func TestImportCrashBetweenLinkAndUnlink(t *testing.T) {
	f := exportFixture(t, newSourceDB(t, nil))
	dir := filepath.Join(t.TempDir(), "data")
	dbPath := filepath.Join(dir, "gateway.db")
	if _, err := runImport(t, dbPath, f.env(), f.srv, nil); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(dbPath, filepath.Join(dir, tempPrefix+"linked")); err != nil {
		t.Fatal(err)
	}
	if out, err := runImport(t, dbPath, f.env(), f.srv, nil); err != nil || out != OutcomeAlreadyImported {
		t.Fatalf("%v %v", out, err)
	}
	// Reading the import record through the normal read-only connection may
	// leave the WAL index files the gateway then uses; the temp name is gone.
	for _, name := range dirNames(t, dir) {
		if strings.HasPrefix(name, tempPrefix) {
			t.Fatalf("temp name survived: %s", name)
		}
	}
	if _, err := os.Stat(dbPath); err != nil {
		t.Fatal(err)
	}
}

func TestInstallNeverReplaces(t *testing.T) {
	for _, existing := range []string{"gateway.db", "gateway.db-wal", "gateway.db-shm"} {
		dir := t.TempDir()
		tmp := filepath.Join(dir, tempPrefix+"x")
		os.WriteFile(tmp, []byte("imported"), 0o600)
		os.WriteFile(filepath.Join(dir, existing), []byte("theirs"), 0o600)
		if err := install(tmp, filepath.Join(dir, "gateway.db")); err == nil {
			t.Fatalf("%s: install replaced or ignored it", existing)
		}
		if existing == "gateway.db" {
			if b, _ := os.ReadFile(filepath.Join(dir, "gateway.db")); string(b) != "theirs" {
				t.Fatal("existing gateway.db was replaced")
			}
		}
	}
	// link(2) itself refuses an existing target, even past the pre-check.
	dir := t.TempDir()
	tmp := filepath.Join(dir, tempPrefix+"x")
	os.WriteFile(tmp, []byte("imported"), 0o600)
	os.WriteFile(filepath.Join(dir, "gateway.db"), []byte("theirs"), 0o600)
	if err := os.Link(tmp, filepath.Join(dir, "gateway.db")); err == nil {
		t.Fatal("link replaced an existing file")
	}
}

func TestImportRejectsHugeHeaderLength(t *testing.T) {
	key := testKey(t)
	// A header claiming 2^64-1 bytes, then one sealed chunk.
	hdr := Header{ChunkSize: ChunkSize, PlaintextBytes: ^uint64(0)}.encode()
	gcm, _ := newGCM(key)
	ct := gcm.Seal(append([]byte(nil), hdr...), chunkNonce(0), []byte("x"), chunkAAD(hdr, 0, true))
	f := serveFixture(t, ct, ExportResult{Key: key})
	dir := t.TempDir()
	_, err := runImport(t, filepath.Join(dir, "gateway.db"), f.env(), f.srv, nil)
	if err == nil || !strings.Contains(err.Error(), "exceeds the download cap") {
		t.Fatalf("got %v", err)
	}
	assertOnlyEntries(t, dir)
}

// ---- dstack emitter ---------------------------------------------------

func TestDstackEmitter(t *testing.T) {
	sock := filepath.Join(shortTempDir(t), "d.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		path string
		body map[string]string
	}
	fail := false
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got.path = r.URL.Path
		_ = json.NewDecoder(r.Body).Decode(&got.body)
		if fail {
			_, _ = w.Write([]byte(`{"error":"rtmr busy"}`))
			return
		}
		_, _ = w.Write([]byte(`{}`))
	})}
	go srv.Serve(ln)
	t.Cleanup(func() { _ = srv.Close() })

	digest := sha256.Sum256([]byte("db"))
	em := NewDstackEmitter(sock)
	if err := em.Emit(context.Background(), ImportEventName, digest[:]); err != nil {
		t.Fatal(err)
	}
	if got.path != "/EmitEvent" || got.body["event"] != ImportEventName || got.body["payload"] != hex.EncodeToString(digest[:]) {
		t.Fatalf("request = %+v", got)
	}
	fail = true
	if err := em.Emit(context.Background(), ImportEventName, digest[:]); err == nil || !strings.Contains(err.Error(), "rtmr busy") {
		t.Fatalf("rpc error not surfaced: %v", err)
	}
	if err := NewDstackEmitter(filepath.Join(shortTempDir(t), "missing.sock")).Emit(context.Background(), ImportEventName, digest[:]); err == nil {
		t.Fatal("missing socket succeeded")
	}
}

// shortTempDir keeps unix socket paths under the 104-byte macOS limit.
func shortTempDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "dbi")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return dir
}

// ---- export -----------------------------------------------------------

func TestExportCleansPlaintextAndRefusesOverwrite(t *testing.T) {
	src := newSourceDB(t, nil)
	tmp := t.TempDir()
	out := filepath.Join(t.TempDir(), "o.enc")
	if _, err := Export(context.Background(), src, out, tmp); err != nil {
		t.Fatal(err)
	}
	if names := dirNames(t, tmp); len(names) != 0 {
		t.Fatalf("plaintext temp left behind: %v", names)
	}
	if _, err := Export(context.Background(), src, out, tmp); err == nil {
		t.Fatal("overwrote an existing output")
	}
	if names := dirNames(t, tmp); len(names) != 0 {
		t.Fatalf("plaintext temp left behind after failure: %v", names)
	}
	if _, err := Export(context.Background(), filepath.Join(tmp, "nope.db"), filepath.Join(tmp, "x.enc"), tmp); err == nil {
		t.Fatal("missing source accepted")
	}
	if names := dirNames(t, tmp); len(names) != 0 {
		t.Fatalf("export of a missing source left files: %v", names)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := Export(ctx, src, filepath.Join(t.TempDir(), "c.enc"), tmp); err == nil {
		t.Fatal("cancelled export succeeded")
	}
	if names := dirNames(t, tmp); len(names) != 0 {
		t.Fatalf("cancelled export left plaintext: %v", names)
	}

	var buf bytes.Buffer
	res, _ := Export(context.Background(), src, filepath.Join(t.TempDir(), "p.enc"), tmp)
	PrintExport(&buf, res, "p.enc")
	for _, want := range []string{"DB_IMPORT_KEY=" + base64.StdEncoding.EncodeToString(res.Key), "DB_IMPORT_SHA256=" + hex.EncodeToString(res.SHA256[:]), "plaintext_bytes="} {
		if !strings.Contains(buf.String(), want) {
			t.Fatalf("output missing %q", want)
		}
	}
}

// Two exports of the same database use different keys.
func TestExportFreshKeyPerRun(t *testing.T) {
	src := newSourceDB(t, nil)
	a, err := Export(context.Background(), src, filepath.Join(t.TempDir(), "a.enc"), "")
	if err != nil {
		t.Fatal(err)
	}
	b, err := Export(context.Background(), src, filepath.Join(t.TempDir(), "b.enc"), "")
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(a.Key, b.Key) {
		t.Fatal("key reused across exports")
	}
}

// The rehearsal path: an online snapshot while a gateway holds the database
// open in WAL mode with uncheckpointed writes.
func TestExportOnlineWhileWriterIsLive(t *testing.T) {
	ctx := context.Background()
	src := newSourceDB(t, nil)
	live, err := sqlite.Open(ctx, src)
	if err != nil {
		t.Fatal(err)
	}
	defer live.Close()
	if err := live.SetKillSwitch(ctx, storage.KillSwitchState{DemoOnly: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(src + "-wal"); err != nil {
		t.Fatalf("expected a live WAL: %v", err)
	}
	before := dirNames(t, filepath.Dir(src))
	out := filepath.Join(t.TempDir(), "live.enc")
	res, err := Export(ctx, src, out, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	assertOnlyEntries(t, filepath.Dir(src), before...)
	ct, _ := os.ReadFile(out)
	var plain bytes.Buffer
	if _, err := Decrypt(&plain, bytes.NewReader(ct), res.Key, DecryptOptions{}); err != nil {
		t.Fatal(err)
	}
	snap := filepath.Join(t.TempDir(), "snap.db")
	if err := os.WriteFile(snap, plain.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	// The uncheckpointed write is in the snapshot.
	store, err := sqlite.OpenReadOnly(ctx, snap)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	state, err := store.GetKillSwitch(ctx)
	if err != nil || !state.DemoOnly {
		t.Fatalf("snapshot missed the WAL write: %+v %v", state, err)
	}
}

// Rehearsal: export a live database while a writer commits continuously.
// Each writer transaction inserts one row AND sets a counter to the row
// count, so a torn (non point-in-time) snapshot would disagree with itself.
func TestExportWithConcurrentWriter(t *testing.T) {
	ctx := context.Background()
	src := newSourceDB(t, nil)
	writer, err := sql.Open("sqlite", src+"?_pragma=busy_timeout%3d5000&_pragma=journal_mode(WAL)")
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	writer.SetMaxOpenConns(1)
	pad := strings.Repeat("p", 2000) // grow the file so the copy takes a while

	stop := make(chan struct{})
	wrote := make(chan int, 1)
	writeErr := make(chan error, 1)
	go func() {
		n := 0
		defer func() { wrote <- n }()
		for {
			select {
			case <-stop:
				return
			default:
			}
			tx, err := writer.Begin()
			if err != nil {
				writeErr <- err
				return
			}
			if _, err := tx.Exec(`INSERT INTO runtime_config(key, value, updated_at) VALUES(?, ?, ?)`,
				fmt.Sprintf("probe-%06d", n+1), pad, ts); err != nil {
				_ = tx.Rollback()
				writeErr <- err
				return
			}
			if _, err := tx.Exec(`INSERT INTO runtime_config(key, value, updated_at) VALUES('probe-counter', ?, ?)
				ON CONFLICT(key) DO UPDATE SET value = excluded.value`, fmt.Sprint(n+1), ts); err != nil {
				_ = tx.Rollback()
				writeErr <- err
				return
			}
			if err := tx.Commit(); err != nil {
				writeErr <- err
				return
			}
			n++
		}
	}()
	// Let the writer get going so the WAL is live and non-empty.
	deadline := time.Now().Add(10 * time.Second)
	for {
		var c int
		_ = writer.QueryRow(`SELECT COUNT(*) FROM runtime_config WHERE key LIKE 'probe-0%'`).Scan(&c)
		if c >= 200 || time.Now().After(deadline) {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if _, err := os.Stat(src + "-wal"); err != nil {
		t.Fatalf("writer has no live WAL: %v", err)
	}

	out := filepath.Join(t.TempDir(), "live.enc")
	res, exportErr := Export(ctx, src, out, t.TempDir())
	close(stop)
	total := <-wrote
	select {
	case err := <-writeErr:
		t.Fatalf("writer failed during export: %v", err)
	default:
	}
	if exportErr != nil {
		t.Fatal(exportErr)
	}

	ct, _ := os.ReadFile(out)
	var plain bytes.Buffer
	if _, err := Decrypt(&plain, bytes.NewReader(ct), res.Key, DecryptOptions{}); err != nil {
		t.Fatal(err)
	}
	snap := filepath.Join(t.TempDir(), "snap.db")
	if err := os.WriteFile(snap, plain.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	// integrity_check = ok (and no in-flight state) through the importer's own check.
	if _, err := sqlite.InspectImportSnapshot(ctx, snap); err != nil {
		t.Fatalf("snapshot rejected: %v", err)
	}
	db, err := sql.Open("sqlite", "file:"+snap+"?mode=ro&immutable=1")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var rows int
	var counter string
	if err := db.QueryRow(`SELECT COUNT(*) FROM runtime_config WHERE key LIKE 'probe-0%'`).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT value FROM runtime_config WHERE key = 'probe-counter'`).Scan(&counter); err != nil {
		t.Fatal(err)
	}
	if counter != fmt.Sprint(rows) {
		t.Fatalf("snapshot is not point-in-time: %d rows, counter %s", rows, counter)
	}
	var maxKey string
	_ = db.QueryRow(`SELECT MAX(key) FROM runtime_config WHERE key LIKE 'probe-0%'`).Scan(&maxKey)
	if maxKey != fmt.Sprintf("probe-%06d", rows) {
		t.Fatalf("snapshot rows are not a prefix: %d rows, max %s", rows, maxKey)
	}
	if rows < 200 || rows > total {
		t.Fatalf("snapshot has %d rows, writer committed %d", rows, total)
	}
	t.Logf("writer committed %d transactions; snapshot holds %d", total, rows)

	// The source survived the concurrent export intact.
	var check string
	if err := writer.QueryRow(`PRAGMA integrity_check`).Scan(&check); err != nil || check != "ok" {
		t.Fatalf("source integrity_check = %q %v", check, err)
	}
	var srcRows int
	_ = writer.QueryRow(`SELECT COUNT(*) FROM runtime_config WHERE key LIKE 'probe-0%'`).Scan(&srcRows)
	if srcRows != total {
		t.Fatalf("source has %d rows, writer committed %d", srcRows, total)
	}
}

func TestExportTmpDir(t *testing.T) {
	src := newSourceDB(t, nil)
	if _, err := Export(context.Background(), src, filepath.Join(t.TempDir(), "a.enc"), os.TempDir()); err == nil || !strings.Contains(err.Error(), "shared temp directory") {
		t.Fatalf("system temp dir accepted: %v", err)
	}
	ww := filepath.Join(t.TempDir(), "ww")
	os.Mkdir(ww, 0o777)
	os.Chmod(ww, 0o777)
	if _, err := Export(context.Background(), src, filepath.Join(t.TempDir(), "b.enc"), ww); err == nil || !strings.Contains(err.Error(), "world-writable") {
		t.Fatalf("world-writable dir accepted: %v", err)
	}
	gw := filepath.Join(t.TempDir(), "gw")
	os.Mkdir(gw, 0o770)
	os.Chmod(gw, 0o770)
	if _, err := Export(context.Background(), src, filepath.Join(t.TempDir(), "g.enc"), gw); err == nil || !strings.Contains(err.Error(), "group- or world-writable") {
		t.Fatalf("group-writable dir accepted: %v", err)
	}
	t.Cleanup(func() { exportFreeBytes, exportFSID = freeDiskBytes, fsID })
	// Not enough free space: refused before VACUUM INTO writes anything.
	exportFreeBytes = func(string) (uint64, error) { return 1, nil }
	small := t.TempDir()
	_, err := Export(context.Background(), src, filepath.Join(t.TempDir(), "s.enc"), small)
	exportFreeBytes = freeDiskBytes
	if err == nil || !strings.Contains(err.Error(), "not enough free disk space") {
		t.Fatalf("free-space check: %v", err)
	}
	// Same filesystem: room for the snapshot alone is not enough, the
	// ciphertext must fit too. Separate filesystems: each needs its own.
	info, _ := os.Stat(src)
	snap := uint64(info.Size())
	if wal, err := os.Stat(src + "-wal"); err == nil {
		snap += uint64(wal.Size())
	}
	oneCopy := snap + snap/10 + 1
	outDir := t.TempDir()
	exportFreeBytes = func(string) (uint64, error) { return oneCopy, nil }
	exportFSID = func(string) (uint64, error) { return 7, nil }
	_, err = Export(context.Background(), src, filepath.Join(outDir, "same.enc"), small)
	if err == nil || !strings.Contains(err.Error(), "the snapshot and the ciphertext") {
		t.Fatalf("same filesystem with room for one copy: %v", err)
	}
	exportFSID = func(dir string) (uint64, error) {
		if dir == outDir {
			return 2, nil
		}
		return 1, nil
	}
	exportFreeBytes = func(dir string) (uint64, error) {
		if dir == outDir {
			return 0, nil
		}
		return oneCopy, nil
	}
	_, err = Export(context.Background(), src, filepath.Join(outDir, "sep.enc"), small)
	if err == nil || !strings.Contains(err.Error(), "for the ciphertext") {
		t.Fatalf("separate filesystems, full output: %v", err)
	}
	exportFreeBytes = func(dir string) (uint64, error) {
		if dir == outDir {
			return 2 * oneCopy, nil // ciphertext = snapshot + AEAD overhead
		}
		return oneCopy, nil
	}
	if _, err := Export(context.Background(), src, filepath.Join(outDir, "ok.enc"), small); err != nil {
		t.Fatalf("separate filesystems with room on each: %v", err)
	}
	exportFreeBytes, exportFSID = freeDiskBytes, fsID
	if names := dirNames(t, small); len(names) != 0 {
		t.Fatalf("export left files: %v", names)
	}
	if names := dirNames(t, small); len(names) != 0 {
		t.Fatalf("free-space refusal left files: %v", names)
	}
	// Default: the source's own directory, cleaned afterwards.
	if _, err := Export(context.Background(), src, filepath.Join(t.TempDir(), "c.enc"), ""); err != nil {
		t.Fatal(err)
	}
	for _, name := range dirNames(t, filepath.Dir(src)) {
		if strings.HasPrefix(name, "malibu-db-export-") {
			t.Fatalf("plaintext dir left next to the source: %s", name)
		}
	}
}

func TestLinkErrorMapping(t *testing.T) {
	for _, errno := range []syscall.Errno{syscall.EPERM, syscall.ENOTSUP, syscall.EOPNOTSUPP, syscall.EXDEV} {
		err := linkError(&os.LinkError{Op: "link", Old: "a", New: "b", Err: errno})
		if !strings.Contains(err.Error(), "does not support hard links") {
			t.Fatalf("%v: %v", errno, err)
		}
	}
	if err := linkError(&os.LinkError{Op: "link", Old: "a", New: "b", Err: syscall.ENOSPC}); strings.Contains(err.Error(), "does not support") {
		t.Fatalf("ENOSPC mapped to no-hard-links: %v", err)
	}
	// The probe leaves nothing behind on a filesystem that supports links.
	dir := t.TempDir()
	if err := probeHardLinks(dir); err != nil {
		t.Fatal(err)
	}
	assertOnlyEntries(t, dir)
}

// The production path: the emitter is built from DB_IMPORT_EVENT_SOCKET by
// Import itself (no test seam), against a fake guest agent on a unix socket.
func TestImportUsesEventSocketFromEnv(t *testing.T) {
	sock := filepath.Join(shortTempDir(t), "d.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var payloads []string
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		if r.URL.Path == "/EmitEvent" && body["event"] == ImportEventName {
			payloads = append(payloads, body["payload"])
		}
		mu.Unlock()
		_, _ = w.Write([]byte(`{}`))
	})}
	go srv.Serve(ln)
	t.Cleanup(func() { _ = srv.Close() })

	f := exportFixture(t, newSourceDB(t, nil))
	dbPath := filepath.Join(t.TempDir(), "data", "gateway.db")
	env := f.env()
	env.EventSocket = sock
	opts := Options{DBPath: dbPath, Env: env, downloader: testDownloader(f.srv, 0, 30*time.Second), bootID: testBootID}
	if out, err := Import(context.Background(), opts); err != nil || out != OutcomeImported {
		t.Fatalf("import: %v %v", out, err)
	}
	// Next boot, env cleared, socket still set: re-emitted.
	if out, err := Import(context.Background(), Options{DBPath: dbPath, Env: Env{EventSocket: sock}, bootID: testBootID}); err != nil || out != OutcomeRestart {
		t.Fatalf("reboot: %v %v", out, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(payloads) != 2 || payloads[0] != f.sha || payloads[1] != f.sha {
		t.Fatalf("guest agent saw %v, want the sha twice", payloads)
	}
}

// A real migrated gateway database (opened through the store, WAL, with
// rows) that was never imported boots normally with or without the socket,
// and nothing is emitted.
func TestNonImportedDatabaseRestarts(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "gateway.db")
	store, err := sqlite.Open(context.Background(), dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SetKillSwitch(context.Background(), storage.KillSwitchState{DemoOnly: true}); err != nil {
		t.Fatal(err)
	}
	if err := store.SetCapacityTier(context.Background(), storage.CapacityTier{Tier: 1}); err != nil {
		t.Fatal(err)
	}
	// Keep the store open: a live WAL with uncheckpointed rows.
	defer store.Close()
	if _, err := os.Stat(dbPath + "-wal"); err != nil {
		t.Fatalf("expected a live WAL: %v", err)
	}
	if out, err := Import(context.Background(), Options{DBPath: dbPath}); err != nil || out != OutcomeRestart {
		t.Fatalf("no socket: %v %v", out, err)
	}
	em := &fakeEmitter{}
	if out, err := Import(context.Background(), Options{DBPath: dbPath, emitter: em}); err != nil || out != OutcomeRestart || len(em.events) != 0 {
		t.Fatalf("socket set: %v %v events=%d", out, err, len(em.events))
	}
	sock := filepath.Join(shortTempDir(t), "absent.sock") // never contacted
	if out, err := Import(context.Background(), Options{DBPath: dbPath, Env: Env{EventSocket: sock}}); err != nil || out != OutcomeRestart {
		t.Fatalf("real socket env: %v %v", out, err)
	}
}

// TestImportedDatabaseUnreadableKillSwitchFailsBoot: on a boot of an
// imported database, -import-db reads the runtime kill switch with the
// gateway's own reader and fails the boot if it errors, is missing, or has
// an unparseable updated_at. Nothing is emitted. A lifted (open) but valid
// kill switch boots: the values are not checked.
func TestImportedDatabaseUnreadableKillSwitchFailsBoot(t *testing.T) {
	f := exportFixture(t, newSourceDB(t, nil))
	corruptions := map[string]string{
		"bad json":           `UPDATE runtime_config SET value = '{not json' WHERE key = 'kill_switch'`,
		"row deleted":        `DELETE FROM runtime_config WHERE key = 'kill_switch'`,
		"garbage updated_at": `UPDATE runtime_config SET updated_at = 'garbage' WHERE key = 'kill_switch'`,
	}
	for name, corrupt := range corruptions {
		t.Run(name, func(t *testing.T) {
			dbPath := filepath.Join(t.TempDir(), "gateway.db")
			if out, err := runImport(t, dbPath, f.env(), f.srv, nil); err != nil || out != OutcomeImported {
				t.Fatalf("import: %v %v", out, err)
			}
			if out, err := runImport(t, dbPath, Env{}, nil, &fakeEmitter{}); err != nil || out != OutcomeRestart {
				t.Fatalf("readable kill switch: %v %v", out, err)
			}

			db, err := sql.Open("sqlite", dbPath)
			if err != nil {
				t.Fatal(err)
			}
			mustExec(t, db, corrupt)
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}

			for envName, env := range map[string]Env{"restart": {}, "already imported": f.env()} {
				em := &fakeEmitter{}
				out, err := runImport(t, dbPath, env, nil, em)
				if err == nil || !strings.Contains(err.Error(), "read runtime kill switch") {
					t.Fatalf("%s: got %v %v", envName, out, err)
				}
				if len(em.events) != 0 {
					t.Fatalf("%s: emitted %d event(s) for a failed boot", envName, len(em.events))
				}
			}
		})
	}

	t.Run("lifted kill switch boots", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "gateway.db")
		if out, err := runImport(t, dbPath, f.env(), f.srv, nil); err != nil || out != OutcomeImported {
			t.Fatalf("import: %v %v", out, err)
		}
		store, err := sqlite.Open(context.Background(), dbPath)
		if err != nil {
			t.Fatal(err)
		}
		if err := store.SetKillSwitch(context.Background(), storage.KillSwitchState{UpdatedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
		if err := store.Close(); err != nil {
			t.Fatal(err)
		}
		if out, err := runImport(t, dbPath, Env{}, nil, &fakeEmitter{}); err != nil || out != OutcomeRestart {
			t.Fatalf("lifted kill switch: %v %v", out, err)
		}
	})
}
