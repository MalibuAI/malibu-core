package replica

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	gwsqlite "github.com/augstar/macprovider-gateway/internal/storage/sqlite"
	_ "modernc.org/sqlite"
)

func openSource(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=auto_vacuum(INCREMENTAL)")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS a(id INTEGER PRIMARY KEY, x BLOB)`); err != nil {
		t.Fatal(err)
	}
	return db
}

func fill(t *testing.T, db *sql.DB, n, size int) {
	t.Helper()
	for i := 0; i < n; i++ {
		if _, err := db.Exec(`INSERT INTO a(x) VALUES(randomblob(?))`, size); err != nil {
			t.Fatal(err)
		}
	}
}

// contents returns a digest of every row, read through a fresh connection.
func contents(t *testing.T, path string) (int, [32]byte) {
	t.Helper()
	db, err := sql.Open("sqlite", readOnlyDSN(path))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var ic string
	if err := db.QueryRow(`PRAGMA integrity_check`).Scan(&ic); err != nil || ic != "ok" {
		t.Fatalf("integrity_check on %s: %q %v", filepath.Base(path), ic, err)
	}
	rows, err := db.Query(`SELECT id, x FROM a ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	h := sha256.New()
	n := 0
	for rows.Next() {
		var id int
		var x []byte
		if err := rows.Scan(&id, &x); err != nil {
			t.Fatal(err)
		}
		h.Write([]byte{byte(id), byte(id >> 8), byte(id >> 16)})
		h.Write(x)
		n++
	}
	var out [32]byte
	copy(out[:], h.Sum(nil))
	return n, out
}

type harness struct {
	srcPath, dstPath string
	src              *sql.DB
	sid              Identity
	source           *Source
	handler          atomic.Pointer[http.Handler]
	follower         *Follower
	server           *httptest.Server
}

func TestMain(m *testing.M) {
	HashRest = 0 // tests run passes back to back; TestHashRest covers it
	os.Exit(m.Run())
}

func newHarness(t *testing.T, blockPages int) *harness {
	t.Helper()
	dir := t.TempDir()
	h := &harness{srcPath: filepath.Join(dir, "src.db"), dstPath: filepath.Join(dir, "dst.db")}
	h.src = openSource(t, h.srcPath)
	id, err := NewPeerIdentity(bytes.Repeat([]byte{7}, SeedBytes))
	if err != nil {
		t.Fatal(err)
	}
	if h.sid, _, err = StartGeneration(context.Background(), h.srcPath); err != nil {
		t.Fatal(err)
	}
	h.source = NewSource(h.srcPath, h.sid)
	h.setHandler(Handler(map[string]*Source{"gateway": h.source}))
	h.server = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		(*h.handler.Load()).ServeHTTP(w, r)
	}))
	h.server.TLS = id.ServerTLS()
	h.server.StartTLS()
	t.Cleanup(h.server.Close)
	h.follower = &Follower{Path: h.dstPath, Name: "gateway", BaseURL: h.server.URL, Client: id.Client(10 * time.Minute), BlockPages: blockPages}
	return h
}

func (h *harness) setHandler(x http.Handler) { h.handler.Store(&x) }

func (h *harness) sync(t *testing.T) Stats {
	t.Helper()
	st, err := h.follower.SyncOnce(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return st
}

// endIncrementalRest forgets the rest earned by the previous pass's snapshot,
// for tests about the rest after a full hash.
func (h *harness) endIncrementalRest() {
	h.source.mu.Lock()
	h.source.incrHashTook = 0
	h.source.mu.Unlock()
}

func (h *harness) assertEqual(t *testing.T) {
	t.Helper()
	sn, sd := contents(t, h.srcPath)
	dn, dd := contents(t, h.dstPath)
	if sn != dn || sd != dd {
		t.Fatalf("copy differs: source %d rows, copy %d rows", sn, dn)
	}
}

func TestSeedThenDiffThenShrink(t *testing.T) {
	h := newHarness(t, 8)
	fill(t, h.src, 3000, 400)
	st := h.sync(t)
	if !st.Changed || st.PagesWritten != st.PageCount {
		t.Fatalf("seed: %+v", st)
	}
	h.assertEqual(t)

	if _, err := h.src.Exec(`UPDATE a SET x = randomblob(400) WHERE id = 1500`); err != nil {
		t.Fatal(err)
	}
	st = h.sync(t)
	if !st.Changed || st.PagesWritten == 0 || st.PagesWritten > st.PageCount/4 {
		t.Fatalf("small change should send few pages: %+v", st)
	}
	h.assertEqual(t)

	if _, err := h.src.Exec(`DELETE FROM a WHERE id > 200`); err != nil {
		t.Fatal(err)
	}
	if _, err := h.src.Exec(`VACUUM`); err != nil {
		t.Fatal(err)
	}
	st = h.sync(t)
	if !st.Truncated {
		t.Fatalf("shrunk source should truncate the copy: %+v", st)
	}
	h.assertEqual(t)

	st = h.sync(t)
	if st.Changed || st.PagesWritten != 0 {
		t.Fatalf("unchanged source should write nothing: %+v", st)
	}
}

func TestRefusesToOverwriteANonReplica(t *testing.T) {
	h := newHarness(t, 8)
	fill(t, h.src, 50, 100)
	other := openSource(t, h.dstPath)
	fill(t, other, 3, 10)
	_ = other.Close()
	before, _ := os.ReadFile(h.dstPath)
	if _, err := h.follower.SyncOnce(context.Background()); !errors.Is(err, ErrNotReplica) {
		t.Fatalf("want ErrNotReplica, got %v", err)
	}
	after, _ := os.ReadFile(h.dstPath)
	if !bytes.Equal(before, after) {
		t.Fatal("non-replica database was modified")
	}
	if _, err := os.Stat(h.dstPath + MarkerSuffix); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("marker must not be created next to an existing database")
	}
}

// stream captures one pass from the source for a follower copy with the
// given hashes.
func stream(t *testing.T, h *harness, local Manifest) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := NewSource(h.srcPath, h.sid).Serve(context.Background(), &buf, local.BlockPages, local.Hashes); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func localState(t *testing.T, path string, bp int) (*sql.DB, *sql.Conn, Manifest) {
	t.Helper()
	db, err := sql.Open("sqlite", writableDSN(path))
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	conn, err := db.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	m, err := localManifest(context.Background(), conn, bp)
	if err != nil {
		t.Fatal(err)
	}
	return db, conn, m
}

func TestBadStreamsLeaveTheCopyUnchanged(t *testing.T) {
	h := newHarness(t, 8)
	fill(t, h.src, 1000, 300)
	h.sync(t)
	n0, d0 := contents(t, h.dstPath)
	if _, err := h.src.Exec(`UPDATE a SET x = randomblob(300) WHERE id % 7 = 0`); err != nil {
		t.Fatal(err)
	}
	db, conn, local := localState(t, h.dstPath, 8)
	defer db.Close()
	defer conn.Close()
	good := stream(t, h, local)
	hdrLen := wireHeaderBytes + 32*blocks(local.PageCount, 8)

	cases := map[string][]byte{
		"truncated mid-page": good[:hdrLen+4+100],
		"missing end marker": good[:len(good)-4],
		"flipped page byte":  func() []byte { b := bytes.Clone(good); b[hdrLen+4+50] ^= 0xff; return b }(),
		"bad magic":          func() []byte { b := bytes.Clone(good); b[0] = 'X'; return b }(),
		"page out of range":  func() []byte { b := bytes.Clone(good); b[hdrLen] = 0x7f; return b }(),
	}
	for name, b := range cases {
		t.Run(name, func(t *testing.T) {
			if _, _, err := apply(context.Background(), conn, local, nil, bytes.NewReader(b)); err == nil {
				t.Fatal("bad stream was applied")
			}
			n, d := contents(t, h.dstPath)
			if n != n0 || d != d0 {
				t.Fatal("copy changed after a rejected stream")
			}
		})
	}
	if _, _, err := apply(context.Background(), conn, local, nil, bytes.NewReader(good)); err != nil {
		t.Fatalf("good stream: %v", err)
	}
	h.assertEqual(t)
}

func TestPeerKeyPin(t *testing.T) {
	seed := bytes.Repeat([]byte{7}, SeedBytes)
	a, _ := NewPeerIdentity(seed)
	b, _ := NewPeerIdentity(seed)
	if !bytes.Equal(a.cert.Certificate[0], b.cert.Certificate[0]) {
		t.Fatal("the same seed must give the same certificate")
	}
	if _, err := NewPeerIdentity(make([]byte, SeedBytes)); err == nil {
		t.Fatal("all-zero seed accepted")
	}
	if _, err := NewPeerIdentity(seed[:31]); err == nil {
		t.Fatal("short seed accepted")
	}
	h := newHarness(t, 8)
	fill(t, h.src, 10, 10)

	other, _ := NewPeerIdentity(bytes.Repeat([]byte{8}, SeedBytes))
	f := *h.follower
	f.Client = other.Client(10 * time.Second)
	f.Path = filepath.Join(t.TempDir(), "x.db")
	if _, err := f.SyncOnce(context.Background()); err == nil {
		t.Fatal("follower with another seed was served")
	}
	noCert := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true, MinVersion: tls.VersionTLS13}}} //nolint:gosec // test client
	resp, err := noCert.Post(h.server.URL+"/peer/v1/sync/gateway", "application/json", strings.NewReader(`{}`))
	if err == nil {
		resp.Body.Close()
		t.Fatal("client without a certificate was served")
	}
	// A source served under another seed is refused by our follower.
	srv := httptest.NewUnstartedServer(Handler(map[string]*Source{"gateway": NewSource(h.srcPath, h.sid)}))
	srv.TLS = other.ServerTLS()
	srv.StartTLS()
	defer srv.Close()
	f2 := *h.follower
	f2.BaseURL = srv.URL
	f2.Path = filepath.Join(t.TempDir(), "y.db")
	if _, err := f2.SyncOnce(context.Background()); err == nil {
		t.Fatal("follower accepted a source with another key")
	}
}

func TestRejectsBadRequests(t *testing.T) {
	for name, body := range map[string]string{
		"version":         `{"v":3,"block_pages":8,"hashes":""}`,
		"v1 with base":    `{"v":1,"block_pages":8,"hashes":"","base_seq":1}`,
		"v2 delta hashes": `{"v":2,"block_pages":8,"hashes":"AAAA","base_seq":1,"base_hash":"` + strings.Repeat("a", 64) + `"}`,
		"v2 bad hex":      `{"v":2,"block_pages":8,"base_seq":1,"base_hash":"not-hex"}`,
		"v2 hash no seq":  `{"v":2,"block_pages":8,"hashes":"","base_hash":"` + strings.Repeat("a", 64) + `"}`,
		"block pages":     `{"v":1,"block_pages":0,"hashes":""}`,
		"hash length":     `{"v":1,"block_pages":8,"hashes":"AAAA"}`,
		"unknown key":     `{"v":1,"block_pages":8,"hashes":"","x":1}`,
	} {
		if _, _, err := ParseSyncRequest(strings.NewReader(body)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestSyncWhileTheSourceIsWritten(t *testing.T) {
	h := newHarness(t, 16)
	fill(t, h.src, 500, 300)
	h.sync(t)
	var wg sync.WaitGroup
	stop := make(chan struct{})
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			_, _ = h.src.Exec(`INSERT INTO a(x) VALUES(randomblob(300))`)
			if i%5 == 0 {
				_, _ = h.src.Exec(`DELETE FROM a WHERE id = (SELECT min(id) FROM a)`)
			}
		}
	}()
	for i := 0; i < 5; i++ {
		h.sync(t)              // each pass commits one consistent source snapshot
		contents(t, h.dstPath) // integrity_check passes on every committed copy
	}
	close(stop)
	wg.Wait()
	h.sync(t)
	h.assertEqual(t)
}

func TestUnverifiedFlag(t *testing.T) {
	h := newHarness(t, 8)
	fill(t, h.src, 200, 300)
	flag := h.dstPath + UnverifiedSuffix
	if st := h.sync(t); !st.Verified {
		t.Fatalf("seed pass not verified: %+v", st)
	}
	if _, err := os.Stat(flag); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("flag left after a verified pass")
	}
	// A pass that fails before committing leaves a verified copy verified.
	h.server.Close()
	if _, err := h.follower.SyncOnce(context.Background()); err == nil {
		t.Fatal("pass against a closed source succeeded")
	}
	if _, err := os.Stat(flag); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("failed pass marked a verified copy unverified")
	}
	// A brand-new copy whose first pass fails stays unverified.
	f := *h.follower
	f.Path = filepath.Join(t.TempDir(), "new.db")
	if _, err := f.SyncOnce(context.Background()); err == nil {
		t.Fatal("pass against a closed source succeeded")
	}
	if _, err := os.Stat(f.Path + UnverifiedSuffix); err != nil {
		t.Fatal("new copy is not flagged unverified")
	}
}

func TestReplicatesTheGatewaySchema(t *testing.T) {
	h := newHarness(t, DefaultBlockPages)
	ctx := context.Background()
	_ = h.src.Close()
	store, err := gwsqlite.Open(ctx, h.srcPath)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	h.sync(t)
	copyStore, err := gwsqlite.OpenReadOnly(ctx, h.dstPath)
	if err != nil {
		t.Fatal(err)
	}
	defer copyStore.Close()
	if err := copyStore.Ping(ctx); err != nil {
		t.Fatal(err)
	}
	tables := func(p string) string {
		db, _ := sql.Open("sqlite", readOnlyDSN(p))
		defer db.Close()
		var s string
		if err := db.QueryRow(`SELECT group_concat(name, ',') FROM (SELECT name FROM sqlite_schema ORDER BY name)`).Scan(&s); err != nil {
			t.Fatal(err)
		}
		var ic string
		if err := db.QueryRow(`PRAGMA integrity_check`).Scan(&ic); err != nil || ic != "ok" {
			t.Fatalf("integrity_check: %q %v", ic, err)
		}
		return s
	}
	if a, b := tables(h.srcPath), tables(h.dstPath); a != b || !strings.Contains(a, "api_keys") {
		t.Fatalf("schema differs or is missing:\nsource %s\ncopy   %s", a, b)
	}
}

func TestPage1BookkeepingIsNotContent(t *testing.T) {
	a := make([]byte, 4096)
	for i := range a {
		a[i] = byte(i)
	}
	b := bytes.Clone(a)
	for _, i := range []int{24, 27, 92, 95, 96, 99} {
		b[i] ^= 0xff
	}
	sum := func(p []byte, pgno int) [32]byte {
		h := sha256.New()
		hashPage(h, pgno, p)
		return [32]byte(h.Sum(nil))
	}
	if sum(a, 1) != sum(b, 1) {
		t.Fatal("page 1 bookkeeping bytes change the hash")
	}
	if sum(a, 2) == sum(b, 2) {
		t.Fatal("bytes on other pages must count")
	}
	b = bytes.Clone(a)
	b[100] ^= 0xff
	if sum(a, 1) == sum(b, 1) {
		t.Fatal("page 1 content bytes must count")
	}

	// End to end: a source whose page 1 says another SQLite version wrote it.
	h := newHarness(t, 8)
	fill(t, h.src, 100, 300)
	_ = h.src.Close()
	raw, err := os.ReadFile(h.srcPath)
	if err != nil {
		t.Fatal(err)
	}
	binary.BigEndian.PutUint32(raw[96:100], 3045000)
	if err := os.WriteFile(h.srcPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if st := h.sync(t); !st.Verified {
			t.Fatalf("pass %d not verified: %+v", i, st)
		}
	}
	if st := h.sync(t); st.Changed {
		t.Fatalf("an unchanged source still rewrites the copy: %+v", st)
	}
}

func TestSourceIdentityGuards(t *testing.T) {
	setup := func(t *testing.T) (*harness, int, [32]byte) {
		h := newHarness(t, 8)
		fill(t, h.src, 300, 300)
		h.sync(t)
		if _, err := h.src.Exec(`DELETE FROM a WHERE id > 10`); err != nil {
			t.Fatal(err)
		}
		n, d := contents(t, h.dstPath)
		return h, n, d
	}
	serveAs := func(h *harness, id Identity) {
		h.setHandler(Handler(map[string]*Source{"gateway": NewSource(h.srcPath, id)}))
	}
	refused := func(t *testing.T, h *harness, want error, n0 int, d0 [32]byte) {
		t.Helper()
		if _, err := h.follower.SyncOnce(context.Background()); !errors.Is(err, want) {
			t.Fatalf("got %v, want %v", err, want)
		}
		if n, d := contents(t, h.dstPath); n != n0 || d != d0 {
			t.Fatal("copy changed")
		}
		// The refusal holds, even for the source the copy followed.
		serveAs(h, h.sid)
		if _, err := h.follower.SyncOnce(context.Background()); !errors.Is(err, ErrRefused) {
			t.Fatalf("after a refusal: %v", err)
		}
	}
	t.Run("another ID", func(t *testing.T) {
		h, n0, d0 := setup(t)
		other := h.sid
		other.ID[0] ^= 1
		serveAs(h, other)
		refused(t, h, ErrSourceChanged, n0, d0)
	})
	t.Run("same generation, another epoch", func(t *testing.T) {
		h, n0, d0 := setup(t)
		other := h.sid
		other.Epoch ^= 1
		serveAs(h, other)
		refused(t, h, ErrSourceStale, n0, d0)
	})
	t.Run("older generation", func(t *testing.T) {
		h, _, _ := setup(t)
		newer := h.sid
		newer.Generation, newer.Epoch = newer.Generation+5, newer.Epoch^1
		serveAs(h, newer)
		h.sync(t)
		h.assertEqual(t)
		raw, _ := os.ReadFile(h.dstPath + MarkerSuffix)
		if got, known, err := parseIdentity(raw); err != nil || !known || got != newer {
			t.Fatalf("marker records %v %v %v, want %v", got, known, err, newer)
		}
		n0, d0 := contents(t, h.dstPath)
		back := newer
		back.Generation--
		serveAs(h, back)
		refused(t, h, ErrSourceStale, n0, d0)
	})
}

// TestReplacedPrimaryDatabase: a database replaced, reset or restored next
// to a kept identity file gets a new ID at the next primary start, which
// the standby refuses.
func TestReplacedPrimaryDatabase(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t, 8)
	fill(t, h.src, 300, 300)
	h.sync(t)
	n0, d0 := contents(t, h.dstPath)
	_ = h.src.Close()
	for _, s := range []string{"", "-wal", "-shm"} {
		_ = os.Remove(h.srcPath + s)
	}
	h.src = openSource(t, h.srcPath)
	fill(t, h.src, 1, 10)
	id, renewed, err := StartGeneration(ctx, h.srcPath)
	if err != nil || !renewed || id.ID == h.sid.ID {
		t.Fatalf("replaced database kept its identity: %v %v %v", id, renewed, err)
	}
	h.setHandler(Handler(map[string]*Source{"gateway": NewSource(h.srcPath, id)}))
	if _, err := h.follower.SyncOnce(ctx); !errors.Is(err, ErrSourceChanged) {
		t.Fatalf("replaced database: %v", err)
	}
	if n, d := contents(t, h.dstPath); n != n0 || d != d0 {
		t.Fatal("copy changed")
	}
}

// TestRestoredPrimary: a database and identity file restored together from
// an earlier start reach a generation the copy already followed, with
// another epoch.
func TestRestoredPrimary(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t, 8)
	fill(t, h.src, 100, 300)
	_ = h.src.Close()
	backup := t.TempDir()
	cp := func(from, to string) {
		for _, s := range []string{"", IdentitySuffix} {
			raw, err := os.ReadFile(from + s)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(to+s, raw, 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	cp(h.srcPath, filepath.Join(backup, "b.db")) // generation 1
	id2, renewed, err := StartGeneration(ctx, h.srcPath)
	if err != nil || renewed || id2.Generation != 2 {
		t.Fatalf("%v %v %v", id2, renewed, err)
	}
	h.setHandler(Handler(map[string]*Source{"gateway": NewSource(h.srcPath, id2)}))
	h.sync(t)
	n0, d0 := contents(t, h.dstPath)
	cp(filepath.Join(backup, "b.db"), h.srcPath)
	id3, renewed, err := StartGeneration(ctx, h.srcPath)
	if err != nil || renewed || id3.Generation != 2 || id3.ID != id2.ID {
		t.Fatalf("%v %v %v", id3, renewed, err)
	}
	h.setHandler(Handler(map[string]*Source{"gateway": NewSource(h.srcPath, id3)}))
	if _, err := h.follower.SyncOnce(ctx); !errors.Is(err, ErrSourceStale) {
		t.Fatalf("restored primary: %v", err)
	}
	if n, d := contents(t, h.dstPath); n != n0 || d != d0 {
		t.Fatal("copy changed")
	}
}

func TestStartGeneration(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "gateway.db")
	_ = openSource(t, path).Close()
	a, renewed, err := StartGeneration(ctx, path)
	if err != nil || !renewed || a.Generation != 1 || a.Epoch == 0 {
		t.Fatalf("%v %v %v", a, renewed, err)
	}
	b, renewed, err := StartGeneration(ctx, path)
	if err != nil || renewed || b.ID != a.ID || b.Generation != 2 || b.Epoch == a.Epoch {
		t.Fatalf("%v %v %v", b, renewed, err)
	}
	if err := os.WriteFile(path+IdentitySuffix, []byte("junk"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := StartGeneration(ctx, path); err == nil {
		t.Fatal("unreadable identity record accepted")
	}
}

func TestUnchangedSourceIsNotRehashed(t *testing.T) {
	h := newHarness(t, 8)
	fill(t, h.src, 300, 300)
	h.sync(t)
	h.sync(t)
	h.sync(t)
	if h.source.fullHashes != 1 {
		t.Fatalf("unchanged source hashed %d times", h.source.fullHashes)
	}
	if _, err := h.src.Exec(`UPDATE a SET x = randomblob(300) WHERE id = 5`); err != nil {
		t.Fatal(err)
	}
	if st := h.sync(t); st.PagesWritten == 0 {
		t.Fatal("a write was not served")
	}
	h.assertEqual(t)
	if _, _, incr := h.source.IncrementalStats(); incr == 0 && h.source.fullHashes != 2 {
		t.Fatalf("changed source neither incremented nor full-hashed (full=%d incr=%d)", h.source.fullHashes, incr)
	}
	// Forcing a WAL reset requires a full re-hash.
	if _, err := h.src.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
		t.Fatal(err)
	}
	if _, err := h.src.Exec(`UPDATE a SET x = randomblob(300) WHERE id = 6`); err != nil {
		t.Fatal(err)
	}
	if st := h.sync(t); st.PagesWritten == 0 {
		t.Fatal("post-checkpoint write was not served")
	}
	h.assertEqual(t)
	if h.source.fullHashes != 2 {
		t.Fatalf("expected full re-hash after WAL reset, got %d", h.source.fullHashes)
	}
}

func TestMissingCopyFileIsUnverified(t *testing.T) {
	h := newHarness(t, 8)
	fill(t, h.src, 100, 300)
	h.sync(t)
	for _, s := range []string{"", "-wal", "-shm"} {
		_ = os.Remove(h.dstPath + s)
	}
	h.server.Close()
	if _, err := h.follower.SyncOnce(context.Background()); err == nil {
		t.Fatal("pass against a closed source succeeded")
	}
	if _, err := os.Stat(h.dstPath + UnverifiedSuffix); err != nil {
		t.Fatal("a copy whose file is gone reads as verified")
	}
	if fi, err := os.Stat(h.dstPath); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("copy file mode: %v %v", fi, err)
	}
}

func TestUnknownDatabase(t *testing.T) {
	h := newHarness(t, 8)
	fill(t, h.src, 10, 10)
	f := *h.follower
	f.Name = "seller"
	if _, err := f.SyncOnce(context.Background()); !errors.Is(err, ErrUnknownDatabase) {
		t.Fatalf("unknown database: %v", err)
	}
}

// TestPastTheLockBytePage copies a database larger than 1 GiB, whose lock
// byte page SQLite refuses to write.
func TestPastTheLockBytePage(t *testing.T) {
	if testing.Short() || raceEnabled {
		t.Skip("writes about 2.4 GB; too slow under the race detector")
	}
	h := newHarness(t, DefaultBlockPages)
	if _, err := h.src.Exec(`CREATE TABLE big(x BLOB)`); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 18; i++ {
		if _, err := h.src.Exec(`INSERT INTO big(x) VALUES(zeroblob(64*1024*1024))`); err != nil {
			t.Fatal(err)
		}
	}
	fill(t, h.src, 50, 100)
	if st := h.sync(t); !st.Verified || st.PageCount <= lockBytePage(4096) {
		t.Fatalf("%+v", st)
	}
	if _, err := h.src.Exec(`UPDATE a SET x = randomblob(100)`); err != nil {
		t.Fatal(err)
	}
	if st := h.sync(t); !st.Verified {
		t.Fatalf("%+v", st)
	}
	h.assertEqual(t)
}

func TestOnePassPerCopy(t *testing.T) {
	h := newHarness(t, 8)
	fill(t, h.src, 50, 100)
	unlock, err := lockCopy(h.dstPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.follower.SyncOnce(context.Background()); !errors.Is(err, ErrBusy) {
		t.Fatalf("second pass on a locked copy: %v", err)
	}
	unlock()
	h.sync(t)
}

func TestBusySourceAnswers503(t *testing.T) {
	h := newHarness(t, 8)
	fill(t, h.src, 50, 100)
	h.source.mu.Lock()
	_, err := h.follower.SyncOnce(context.Background())
	h.source.mu.Unlock()
	if !errors.Is(err, ErrSourceBusy) {
		t.Fatalf("busy source: %v", err)
	}
	h.sync(t)
}

// TestStalledFollowerEndsItsPass: a follower that stops reading must not
// hold the source's snapshot or its pass lock.
func TestStalledFollowerEndsItsPass(t *testing.T) {
	prev := StallTimeout
	StallTimeout = 300 * time.Millisecond
	t.Cleanup(func() { StallTimeout = prev })
	h := newHarness(t, DefaultBlockPages)
	fill(t, h.src, 24000, 1000)
	body, _ := json.Marshal(SyncRequest{Version: ProtocolVersion, BlockPages: DefaultBlockPages, Hashes: ""})
	resp, err := h.follower.Client.Post(h.server.URL+"/peer/v1/sync/gateway", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	// Never read. The source must end the pass on its own (how soon
	// depends on the kernel's socket buffers).
	deadline := time.Now().Add(30 * time.Second)
	for !h.source.mu.TryLock() {
		if time.Now().After(deadline) {
			t.Fatal("stalled follower still holds the source's pass")
		}
		time.Sleep(100 * time.Millisecond)
	}
	h.source.mu.Unlock()
	if _, err := h.src.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
		t.Fatal(err)
	}
	var busy, logFrames, done int
	if err := h.src.QueryRow(`PRAGMA wal_checkpoint(TRUNCATE)`).Scan(&busy, &logFrames, &done); err != nil {
		t.Fatal(err)
	}
	if busy != 0 {
		t.Fatal("stalled follower still pins the source snapshot")
	}
	// A slow machine must not cut the healthy pass below. The stalled pass
	// read StallTimeout only while it held h.source.mu, and TryLock above saw
	// it release that lock, so this write does not race with its handler.
	StallTimeout = prev
	h.sync(t)
	h.assertEqual(t)
}

func TestPageSizeChangeNeedsAnOperator(t *testing.T) {
	h := newHarness(t, 8)
	fill(t, h.src, 50, 100)
	h.sync(t)
	other := filepath.Join(t.TempDir(), "big.db")
	db, err := sql.Open("sqlite", "file:"+other)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`PRAGMA page_size = 8192; CREATE TABLE a(id INTEGER PRIMARY KEY, x BLOB)`); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()
	ldb, conn, local := localState(t, h.dstPath, 8)
	defer ldb.Close()
	defer conn.Close()
	var buf bytes.Buffer
	if err := NewSource(other, h.sid).Serve(context.Background(), &buf, 8, local.Hashes); err != nil {
		t.Fatal(err)
	}
	if _, _, err := apply(context.Background(), conn, local, nil, &buf); !errors.Is(err, ErrPageSize) {
		t.Fatalf("page size change: %v", err)
	}
}

// cancelAfter cancels ctx once n bytes have been read.
type cancelAfter struct {
	r      io.Reader
	n      int
	cancel context.CancelFunc
}

func (c *cancelAfter) Read(p []byte) (int, error) {
	if c.n <= 0 {
		c.cancel()
	}
	if len(p) > 4096 {
		p = p[:4096]
	}
	k, err := c.r.Read(p)
	c.n -= k
	return k, err
}

func TestCancelledPassRollsBack(t *testing.T) {
	h := newHarness(t, 8)
	fill(t, h.src, 1000, 300)
	h.sync(t)
	n0, d0 := contents(t, h.dstPath)
	if _, err := h.src.Exec(`UPDATE a SET x = randomblob(300)`); err != nil {
		t.Fatal(err)
	}
	db, conn, local := localState(t, h.dstPath, 8)
	defer db.Close()
	defer conn.Close()
	good := stream(t, h, local)
	ctx, cancel := context.WithCancel(context.Background())
	if _, _, err := apply(ctx, conn, local, nil, &cancelAfter{r: bytes.NewReader(good), n: len(good) / 2, cancel: cancel}); err == nil {
		t.Fatal("cancelled pass committed")
	}
	if n, d := contents(t, h.dstPath); n != n0 || d != d0 {
		t.Fatal("copy changed after a cancelled pass")
	}
}

// TestRejectedStreamOverHTTP: a corrupt stream through SyncOnce leaves a
// verified copy verified and unchanged.
func TestRejectedStreamOverHTTP(t *testing.T) {
	h := newHarness(t, 8)
	fill(t, h.src, 1000, 300)
	h.sync(t)
	n0, d0 := contents(t, h.dstPath)
	if _, err := h.src.Exec(`UPDATE a SET x = randomblob(300) WHERE id % 3 = 0`); err != nil {
		t.Fatal(err)
	}
	h.setHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, theirs, err := ParseSyncRequest(r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		var buf bytes.Buffer
		if err := h.source.Serve(r.Context(), &buf, 8, theirs); err != nil {
			t.Error(err)
			return
		}
		b := buf.Bytes()
		b[len(b)-100] ^= 0xff
		_, _ = w.Write(b)
	}))
	if _, err := h.follower.SyncOnce(context.Background()); err == nil {
		t.Fatal("corrupt stream applied")
	}
	if n, d := contents(t, h.dstPath); n != n0 || d != d0 {
		t.Fatal("copy changed")
	}
	if _, err := os.Stat(h.dstPath + UnverifiedSuffix); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("verified copy marked unverified by a rejected pass")
	}
}

func TestShrunkCopyFileIsCut(t *testing.T) {
	h := newHarness(t, 8)
	fill(t, h.src, 3000, 400)
	h.sync(t)
	if _, err := h.src.Exec(`DELETE FROM a WHERE id > 20; VACUUM`); err != nil {
		t.Fatal(err)
	}
	st := h.sync(t)
	if !st.Truncated || !st.Verified {
		t.Fatalf("%+v", st)
	}
	fi, err := os.Stat(h.dstPath)
	if err != nil {
		t.Fatal(err)
	}
	if want := int64(st.PageCount) * 4096; fi.Size() != want {
		t.Fatalf("copy file is %d bytes, want %d (%d pages)", fi.Size(), want, st.PageCount)
	}
	h.assertEqual(t)
}

func TestCheckPage1(t *testing.T) {
	p := make([]byte, 4096)
	copy(p, "SQLite format 3\x00")
	binary.BigEndian.PutUint16(p[16:18], 4096)
	p[18], p[19] = 2, 2
	if err := checkPage1(p, 4096); err != nil {
		t.Fatal(err)
	}
	for name, mut := range map[string]func([]byte){
		"magic":     func(b []byte) { b[0] = 'X' },
		"page size": func(b []byte) { binary.BigEndian.PutUint16(b[16:18], 8192) },
		"rollback":  func(b []byte) { b[18], b[19] = 1, 1 },
	} {
		b := bytes.Clone(p)
		mut(b)
		if err := checkPage1(b, 4096); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

func TestHashRest(t *testing.T) {
	HashRest = 1 << 20
	t.Cleanup(func() { HashRest = 0 })
	h := newHarness(t, 8)
	fill(t, h.src, 100, 300)
	h.sync(t)
	h.sync(t) // unchanged: served from the cached hashes
	// Reset WAL so the source must fall back to a full hash (subject to HashRest).
	if _, err := h.src.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
		t.Fatal(err)
	}
	if _, err := h.src.Exec(`UPDATE a SET x = randomblob(300) WHERE id = 1`); err != nil {
		t.Fatal(err)
	}
	_, err := h.follower.SyncOnce(context.Background())
	if !errors.Is(err, ErrCoolingDown) {
		t.Fatalf("pass inside the rest: %v", err)
	}
	h.source.mu.Lock()
	h.source.hashEnd = time.Time{}
	h.source.mu.Unlock()
	h.sync(t)
	h.assertEqual(t)
}

func TestIncrementalBypassesFullHashRest(t *testing.T) {
	prevRest := HashRest
	HashRest = 1 << 20
	t.Cleanup(func() { HashRest = prevRest })

	h := newHarness(t, 16)
	if _, err := h.src.Exec(`PRAGMA wal_autocheckpoint = 10000`); err != nil {
		t.Fatal(err)
	}
	fill(t, h.src, 4000, 1000)
	h.sync(t)
	h.endIncrementalRest()

	h.source.mu.Lock()
	if h.source.fullHashes != 1 || h.source.hashTook <= 0 {
		h.source.mu.Unlock()
		t.Fatalf("expected 1 initial full hash with positive duration, got fullHashes=%d hashTook=%v", h.source.fullHashes, h.source.hashTook)
	}
	h.source.mu.Unlock()

	// Modify a row without resetting WAL: incremental pass must succeed despite full-hash cooldown.
	if _, err := h.src.Exec(`UPDATE a SET x = randomblob(1000) WHERE id = 2000`); err != nil {
		t.Fatal(err)
	}
	h.sync(t)
	h.assertEqual(t)

	_, _, incrPasses := h.source.IncrementalStats()
	if incrPasses != 1 {
		t.Fatalf("incremental passes = %d, want 1", incrPasses)
	}
	_, _, fullHashes := h.source.HashStats()
	if fullHashes != 1 {
		t.Fatalf("full hashes = %d, want 1 (must not re-hash full DB)", fullHashes)
	}

	h.endIncrementalRest()
	// Reset WAL so the source must fall back to a full hash: full-hash rest must still apply,
	// and the tracking must be dropped so subsequent polls skip WAL scanning.
	if _, err := h.src.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
		t.Fatal(err)
	}
	if _, err := h.src.Exec(`UPDATE a SET x = randomblob(1000) WHERE id = 2001`); err != nil {
		t.Fatal(err)
	}
	if _, err := h.follower.SyncOnce(context.Background()); !errors.Is(err, ErrCoolingDown) {
		t.Fatalf("full-hash fallback inside full rest: %v, want ErrCoolingDown", err)
	}
	if h.source.wal.tracking() {
		t.Fatal("still tracking after failed tryIncremental during fullResting")
	}
}

// TestWideIncrementalDuringFullRest: a delta that touches many blocks is
// served inside a full hash's rest, and then rests by its own cost only.
func TestWideIncrementalDuringFullRest(t *testing.T) {
	prevRest := HashRest
	HashRest = 1 << 20
	t.Cleanup(func() { HashRest = prevRest })

	h := newHarness(t, 16)
	fill(t, h.src, 4000, 1000)
	h.sync(t)
	h.endIncrementalRest()
	if _, err := h.src.Exec(`UPDATE a SET x = randomblob(1000) WHERE id % 40 = 0`); err != nil {
		t.Fatal(err)
	}
	if st := h.sync(t); !st.Delta {
		t.Fatalf("want a delta pass inside the full rest, got %+v", st)
	}
	h.assertEqual(t)
	_, _, full := h.source.HashStats()
	took, _, incr := h.source.IncrementalStats()
	if full != 1 || incr != 1 {
		t.Fatalf("full=%d incr=%d, want 1 and 1", full, incr)
	}
	h.source.mu.Lock()
	rest := h.source.incrHashTook
	h.source.mu.Unlock()
	if open := h.source.TrackingStats().SnapshotLast; rest < took || rest > open+time.Second {
		t.Fatalf("incremental rest base %v for a hash of %v and a snapshot of %v", rest, took, open)
	}
	if _, err := h.src.Exec(`UPDATE a SET x = randomblob(1000) WHERE id = 1`); err != nil {
		t.Fatal(err)
	}
	if _, err := h.follower.SyncOnce(context.Background()); !errors.Is(err, ErrCoolingDown) {
		t.Fatalf("pass inside the incremental rest: %v, want ErrCoolingDown", err)
	}
}

// TestDeltaAcrossWALRestarts writes steadily and restarts the WAL between
// passes, several times per pass. With tracking sampled in between, every pass
// is a delta and the database is hashed in full only once, although full
// hashes are resting.
func TestDeltaAcrossWALRestarts(t *testing.T) {
	prevRest := HashRest
	t.Cleanup(func() { HashRest = prevRest })
	h := newHarness(t, 16)
	// Only this test restarts the WAL.
	if _, err := h.src.Exec(`PRAGMA wal_autocheckpoint = 0`); err != nil {
		t.Fatal(err)
	}
	fill(t, h.src, 2000, 600)
	h.sync(t)
	update := func(id int) {
		t.Helper()
		if _, err := h.src.Exec(`UPDATE a SET x = randomblob(600) WHERE id = ?`, 1+id%2000); err != nil {
			t.Fatal(err)
		}
	}
	tick := func() {
		t.Helper()
		h.source.wal.mu.Lock()
		defer h.source.wal.mu.Unlock()
		if !h.source.wal.advance() {
			t.Fatal("tracking lost")
		}
	}
	for pass := 0; pass < 6; pass++ {
		for restart := 0; restart < 3; restart++ {
			for i := 0; i < 20; i++ {
				update(pass*577 + restart*191 + i*37)
			}
			tick()
			update(pass*311 + restart*89 + 1000) // in the old WAL, not sampled yet
			restartWAL(t, h.src)
			update(pass*401 + restart*61 + 500)
			fill(t, h.src, 2, 600)
			tick()
		}
		h.source.mu.Lock()
		HashRest = 1 << 20 // a full hash is not available
		h.source.incrHashTook = 0
		h.source.mu.Unlock()
		if st := h.sync(t); !st.Delta || !st.Verified {
			t.Fatalf("pass %d: want a verified delta, got %+v", pass, st)
		}
		h.assertEqual(t)
	}
	if _, _, full := h.source.HashStats(); full != 1 {
		t.Fatalf("full hashes = %d, want 1", full)
	}
}

// TestTrackedManifestEqualsFullHash runs passes against a concurrent writer
// whose WAL restarts all the time, with samples in between. After each round
// the manifest built from tracked pages must equal a fresh hash of everything.
func TestTrackedManifestEqualsFullHash(t *testing.T) {
	h := newHarness(t, 16)
	fill(t, h.src, 1500, 600)
	if _, err := h.src.Exec(`PRAGMA wal_autocheckpoint = 100`); err != nil {
		t.Fatal(err)
	}
	h.sync(t)

	var stop atomic.Bool
	var wg sync.WaitGroup
	var writing sync.Mutex
	defer func() { stop.Store(true); wg.Wait() }()
	restarts := 0 // guarded by the tracker's mutex
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; !stop.Load(); i++ {
			writing.Lock()
			_, _ = h.src.Exec(`UPDATE a SET x = randomblob(600) WHERE id = ?`, 1+i*487%1500)
			if i%7 == 0 {
				_, _ = h.src.Exec(`INSERT INTO a(x) VALUES(randomblob(600))`)
			}
			writing.Unlock()
			time.Sleep(200 * time.Microsecond)
		}
	}()
	go func() {
		defer wg.Done()
		w := &h.source.wal
		for !stop.Load() {
			w.mu.Lock()
			if w.covers {
				salt := w.pos.salt1
				if w.advance() && w.pos.salt1 != salt {
					restarts++
				}
			}
			w.mu.Unlock()
			time.Sleep(time.Millisecond)
		}
	}()
	for round := 0; round < 30; round++ {
		h.sync(t)
		time.Sleep(20 * time.Millisecond)
		writing.Lock()
		h.sync(t)
		full, err := readManifest(context.Background(), h.src, 16)
		h.source.mu.Lock()
		tracked := h.source.cached
		h.source.mu.Unlock()
		writing.Unlock()
		if err != nil {
			t.Fatal(err)
		}
		if manifestDigest(full) != manifestDigest(tracked) {
			t.Fatalf("round %d: tracked manifest differs from a full hash", round)
		}
	}
	_, _, incr := h.source.IncrementalStats()
	h.source.wal.mu.Lock()
	defer h.source.wal.mu.Unlock()
	t.Logf("incremental passes %d, full %d, restarts followed %d", incr, h.source.fullHashes, restarts)
	if incr < 10 || restarts < 5 {
		t.Fatalf("too little exercised: incremental passes %d, restarts followed %d", incr, restarts)
	}
}

// TestSamplerKeepsTracking checks that the background sampler itself follows
// the WAL, and ends with the source.
func TestSamplerKeepsTracking(t *testing.T) {
	h := newHarness(t, 16)
	fill(t, h.src, 200, 600)
	h.sync(t)
	pos := func() walAnchor {
		h.source.wal.mu.Lock()
		defer h.source.wal.mu.Unlock()
		return h.source.wal.pos
	}
	before := pos()
	if !before.valid {
		t.Fatal("not tracking after a pass")
	}
	fill(t, h.src, 3, 600)
	for deadline := time.Now().Add(10 * walSampleInterval); pos() == before; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the sampler did not advance")
		}
	}
	check(t, h.source.Close())
	if h.source.wal.tracking() || pos().valid {
		t.Fatal("still tracking after Close")
	}
}

// damage makes the source's cached manifest and the copy agree on a wrong
// block, as after a change that tracking missed and a pass that verified.
func (h *harness) damage(t *testing.T, row int) {
	t.Helper()
	if _, err := h.src.Exec(`UPDATE a SET x = zeroblob(600) WHERE id = ?`, row); err != nil {
		t.Fatal(err)
	}
	w := &h.source.wal
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.advance() {
		t.Fatal("not tracking")
	}
	w.dirty = make(map[int]struct{}) // forget it
	w.pos = readWALAnchor(w.path, 0)
}

func (h *harness) age() {
	h.source.mu.Lock()
	h.source.fullAt = time.Now().Add(-fullHashInterval)
	h.source.mu.Unlock()
}

// TestPeriodicFullHash: tracking alone is not trusted forever. A full hash that
// confirms it lets deltas go on, one that does not is counted and repairs the
// copy, and both run on an idle database too.
func TestPeriodicFullHash(t *testing.T) {
	h := newHarness(t, 16)
	fill(t, h.src, 2000, 600)
	h.sync(t)

	h.age() // idle: nothing was written since the last pass
	if st := h.sync(t); !st.Delta {
		t.Fatalf("a confirmed full hash must keep the delta history, got %+v", st)
	}
	if _, _, full := h.source.HashStats(); full != 2 || h.source.TrackingStats().Mismatches != 0 {
		t.Fatalf("full hashes %d, mismatches %d; want 2 and 0", full, h.source.TrackingStats().Mismatches)
	}

	h.damage(t, 100)
	h.sync(t) // wrongly verified
	if _, a := contents(t, h.srcPath); true {
		if _, b := contents(t, h.dstPath); a == b {
			t.Fatal("the test did not make a miss")
		}
	}
	h.age()
	h.sync(t)
	if n := h.source.TrackingStats().Mismatches; n != 1 {
		t.Fatalf("mismatches = %d, want 1", n)
	}
	h.assertEqual(t)
}

// TestFullHashBeforeFence: a page missed earlier is found by FullHash before
// the fence, so the fenced final pass cannot certify a wrong copy.
func TestFullHashBeforeFence(t *testing.T) {
	h := newHarness(t, 16)
	fill(t, h.src, 2000, 600)
	h.sync(t)
	h.damage(t, 100)
	h.sync(t)

	ctx := context.Background()
	check(t, h.source.FullHash(ctx, time.Hour)) // recent enough: nothing to do
	if _, _, full := h.source.HashStats(); full != 1 {
		t.Fatalf("full hashes = %d, want 1", full)
	}
	check(t, h.source.FullHash(ctx, 0))
	if n := h.source.TrackingStats().Mismatches; n != 1 {
		t.Fatalf("mismatches = %d, want 1", n)
	}
	h.source.SetFenced(true)
	// The final pass is made by a new follower.
	h.follower = &Follower{Path: h.dstPath, Name: "gateway", BaseURL: h.server.URL, Client: h.follower.Client, BlockPages: 16}
	h.sync(t)
	h.assertEqual(t)
	if _, _, full := h.source.HashStats(); full != 2 {
		t.Fatalf("full hashes = %d, want 2: the fenced pass must not hash everything again", full)
	}

	h.source.wal.closeLost(lossGeometry) // a recent hash is not enough without tracking
	check(t, h.source.FullHash(ctx, time.Hour))
	if _, _, full := h.source.HashStats(); full != 3 || !h.source.wal.tracking() {
		t.Fatalf("full hashes = %d, tracking %v; want 3 and true", full, h.source.wal.tracking())
	}

	h.source.mu.Lock() // a pass is running
	ctx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	if err := h.source.FullHash(ctx, 0); !errors.Is(err, ErrSourceBusy) {
		t.Fatalf("FullHash behind a running pass: %v, want ErrSourceBusy", err)
	}
	h.source.mu.Unlock()
}

// TestSyncFinalLeavesTheDueReadOut: a periodic read of the whole copy that
// just fell due does not hold a handoff up; an old one is made up for.
func TestSyncFinalLeavesTheDueReadOut(t *testing.T) {
	h := newHarness(t, 16)
	fill(t, h.src, 2000, 600)
	h.sync(t)
	for _, tc := range []struct {
		age   time.Duration
		delta bool
	}{{defaultFullVerifyInterval + time.Minute, true}, {2 * defaultFullVerifyInterval, false}} {
		fill(t, h.src, 1, 600)
		h.source.SetFenced(true)
		h.follower.lastFullVerify = time.Now().Add(-tc.age)
		st, err := h.follower.SyncFinal(context.Background())
		if err != nil || !st.Verified || st.Delta != tc.delta {
			t.Fatalf("whole copy read %s ago: %+v, %v; want delta %v", tc.age, st, err, tc.delta)
		}
		h.assertEqual(t)
	}
	h.follower.lastFullVerify = time.Now().Add(-defaultFullVerifyInterval)
	if st := h.sync(t); st.Delta {
		t.Fatalf("an ordinary pass left the due read out: %+v", st)
	}
}

// cancelAtPage returns a context that is canceled while a full hash reads page n.
func cancelAtPage(t *testing.T, n int) context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	testHookPageHashed = func(pgno int) {
		if pgno == n {
			testHookPageHashed = nil
			cancel()
		}
	}
	t.Cleanup(func() { testHookPageHashed = nil; cancel() })
	return ctx
}

// TestCanceledFullHashKeepsTracking: a full hash that is canceled halfway, or
// before it starts, leaves the cached manifest and the tracked pages in use, so
// the next pass is a delta. This holds for the hash before a fence and for the
// periodic one that a follower waits for.
func TestCanceledFullHashKeepsTracking(t *testing.T) {
	h := newHarness(t, 16)
	fill(t, h.src, 2000, 600)
	h.sync(t)
	req := SyncRequest{Version: ProtocolVersionDelta, BlockPages: 16}
	for i := 0; i < 6; i++ {
		if _, err := h.src.Exec(`UPDATE a SET x = randomblob(600) WHERE id = ?`, 10+i*300); err != nil {
			t.Fatal(err)
		}
		var err error
		switch i % 3 {
		case 0:
			err = h.source.FullHash(cancelAtPage(t, 100), 0)
		case 1:
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			err = h.source.FullHash(ctx, 0)
		case 2:
			h.source.mu.Lock()
			h.source.fullAt = time.Time{}
			h.source.mu.Unlock()
			err = h.source.ServeWithRequest(cancelAtPage(t, 100), io.Discard, req, nil)
			h.source.mu.Lock()
			h.source.fullAt = time.Now()
			h.source.mu.Unlock()
		}
		if err == nil {
			t.Fatalf("round %d: the canceled hash succeeded", i)
		}
		if !h.source.TrackingStats().Tracking {
			t.Fatalf("round %d: tracking lost after %v", i, err)
		}
		if i%2 == 1 {
			fill(t, h.src, 200, 600) // long enough that the next commit leaves its end in place
			restartWAL(t, h.src)
		}
		if st := h.sync(t); !st.Delta {
			t.Fatalf("round %d: want a delta pass, got %+v", i, st)
		}
		h.assertEqual(t)
	}
	check(t, h.source.FullHash(context.Background(), 0))
	if _, _, full := h.source.HashStats(); full != 2 || h.source.TrackingStats().Mismatches != 0 {
		t.Fatalf("full hashes %d, mismatches %d; want 2 and 0", full, h.source.TrackingStats().Mismatches)
	}
}

// TestFailedFullHashRests: a follower that goes away during a full hash does not
// get another one at once, and a hash canceled early does not shorten the rest
// of an earlier one.
func TestFailedFullHashRests(t *testing.T) {
	h := newHarness(t, 16)
	fill(t, h.src, 2000, 600)
	HashRest = 1 << 20
	defer func() { HashRest = 0 }()
	req := SyncRequest{Version: ProtocolVersionDelta, BlockPages: 16}
	if err := h.source.ServeWithRequest(cancelAtPage(t, 100), io.Discard, req, nil); err == nil {
		t.Fatal("the canceled hash succeeded")
	}
	if err := h.source.ServeWithRequest(context.Background(), io.Discard, req, nil); !errors.Is(err, ErrCoolingDown) {
		t.Fatalf("pass after a failed full hash: %v, want ErrCoolingDown", err)
	}
	HashRest = 9
	h.source.mu.Lock()
	defer h.source.mu.Unlock()
	h.source.snapshotClosed(10*time.Second, 0, 10*time.Second, true, false, true)
	h.source.snapshotClosed(time.Millisecond, 0, time.Millisecond, true, false, true)
	if h.source.hashTook != 10*time.Second {
		t.Fatalf("rest base %v after a canceled hash, want the earlier 10s", h.source.hashTook)
	}
}

// TestTrackingLossIsCounted checks the counter, the gauge and that a loss
// counts once.
func TestTrackingLossIsCounted(t *testing.T) {
	h := newHarness(t, 16)
	fill(t, h.src, 500, 600)
	h.sync(t)
	if !h.source.TrackingStats().Tracking {
		t.Fatal("not tracking after a pass")
	}
	for i := 0; i < 2; i++ {
		restartWAL(t, h.src)
		fill(t, h.src, 1, 600)
	}
	h.source.SampleWAL()
	h.source.SampleWAL()
	st := h.source.TrackingStats()
	if st.Tracking || st.Losses["restart"] != 1 {
		t.Fatalf("after two restarts: %+v", st)
	}
	h.sync(t)
	h.assertEqual(t)
	if !h.source.TrackingStats().Tracking {
		t.Fatal("not tracking again after a full hash")
	}
}

// TestOverflowKeepsTheMark: page sets that grow too large during a pass give up
// the running delta but not the proven mark, so the full hash that follows is
// the only one.
func TestOverflowKeepsTheMark(t *testing.T) {
	h := newHarness(t, 16)
	fill(t, h.src, 500, 600)
	h.sync(t)
	w := &h.source.wal
	w.mark(0)
	w.mu.Lock()
	for p := 1; p <= maxDeltaPages+1; p++ {
		w.dirty[p] = struct{}{}
	}
	w.mu.Unlock()
	if _, ok := w.changed(); ok {
		t.Fatal("an overflowed page set was used")
	}
	w.commit(4096)
	if st := h.source.TrackingStats(); !st.Tracking || st.Losses["too_large"] != 1 {
		t.Fatalf("after an overflow and a full hash: %+v", st)
	}
	// A loss that is not proven drops the mark too.
	w.mark(0)
	for i := 0; i < 2; i++ {
		restartWAL(t, h.src)
		fill(t, h.src, 1, 600)
	}
	if _, ok := w.changed(); ok {
		t.Fatal("two restarts were followed")
	}
	w.commit(4096)
	if h.source.TrackingStats().Tracking {
		t.Fatal("tracking resumed from an unproven mark")
	}
}

// slowWriter delays every write, like a slow follower.
type slowWriter struct{ d time.Duration }

func (w slowWriter) Write(p []byte) (int, error) { time.Sleep(w.d); return len(p), nil }

// TestRestCountsStreaming: the rest covers the time the snapshot was open, not
// only the hashing, and does not hold up the request after a bare full hash.
func TestRestCountsStreaming(t *testing.T) {
	h := newHarness(t, 16)
	fill(t, h.src, 300, 600)
	HashRest = 9 // the harness turns resting off
	defer func() { HashRest = 0 }()
	req := SyncRequest{Version: ProtocolVersionDelta, BlockPages: 16}
	check(t, h.source.ServeWithRequest(context.Background(), slowWriter{400 * time.Millisecond}, req, nil))
	st := h.source.TrackingStats()
	if st.SnapshotLast < 400*time.Millisecond || st.SnapshotLongest != st.SnapshotLast {
		t.Fatalf("snapshot times %+v", st)
	}
	h.source.mu.Lock()
	full, incr := h.source.hashTook, h.source.incrHashTook
	h.source.mu.Unlock()
	if restFor(full) < 400*time.Millisecond || restFor(incr) < 400*time.Millisecond {
		t.Fatalf("rests full %v, incremental %v; want at least the streaming time in both", restFor(full), restFor(incr))
	}
	h.source.mu.Lock()
	h.source.incrHashTook, h.source.incrHashEnd = 0, time.Time{}
	h.source.snapshotClosed(time.Second, 0, 999*time.Millisecond, true, false, true)
	incr = h.source.incrHashTook
	h.source.snapshotClosed(12*time.Second, 0, 2*time.Second, true, false, true)
	fullRest, fullIncrRest := restFor(h.source.hashTook), restFor(h.source.incrHashTook)
	h.source.incrHashTook, h.source.incrHashEnd = 0, time.Time{}
	h.source.snapshotClosed(12*time.Second, 0, 2*time.Second, false, false, true)
	incrRest := restFor(h.source.incrHashTook)
	h.source.mu.Unlock()
	near := func(got, want time.Duration) bool { return (got - want).Abs() < time.Millisecond }
	if got := incrementalRestFor(time.Minute); got != maxIncrementalRest {
		t.Fatalf("rest after a minute of incremental hashing: %v, want %v", got, maxIncrementalRest)
	}
	if !near(fullRest, 28*time.Second) || !near(fullIncrRest, 10*time.Second) || !near(incrRest, 28*time.Second) {
		t.Fatalf("2 s of hashing and 10 s of streaming rest %v and %v after a full pass, %v after an incremental one; want 28 s, 10 s and 28 s", fullRest, fullIncrRest, incrRest)
	}
	if incr != 0 {
		t.Fatalf("a full hash without streaming rests incremental passes by %v", incr)
	}
}

// TestPassiveCheckpointsFromAnotherConnection: a second connection checkpoints
// all the time while the writer writes. Tracking may be lost, but the tracked
// manifest always equals a full hash.
func TestPassiveCheckpointsFromAnotherConnection(t *testing.T) {
	h := newHarness(t, 16)
	fill(t, h.src, 1500, 600)
	h.sync(t)
	other, err := sql.Open("sqlite", writableDSN(h.srcPath))
	check(t, err)
	defer other.Close()
	other.SetMaxOpenConns(1)

	var stop atomic.Bool
	var wg sync.WaitGroup
	var writing sync.Mutex
	defer func() { stop.Store(true); wg.Wait() }()
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; !stop.Load(); i++ {
			writing.Lock()
			_, _ = h.src.Exec(`UPDATE a SET x = randomblob(600) WHERE id = ?`, 1+i*487%1500)
			writing.Unlock()
			time.Sleep(200 * time.Microsecond)
		}
	}()
	go func() {
		defer wg.Done()
		for !stop.Load() {
			h.source.SampleWAL()
			_, _ = other.Exec(`PRAGMA wal_checkpoint(PASSIVE)`)
			time.Sleep(15 * time.Millisecond)
		}
	}()
	for round := 0; round < 30; round++ {
		h.sync(t)
		time.Sleep(30 * time.Millisecond)
		writing.Lock()
		h.sync(t)
		full, err := readManifest(context.Background(), h.src, 16)
		h.source.mu.Lock()
		tracked := h.source.cached
		h.source.mu.Unlock()
		writing.Unlock()
		check(t, err)
		if manifestDigest(full) != manifestDigest(tracked) {
			t.Fatalf("round %d: tracked manifest differs from a full hash", round)
		}
	}
	_, _, incr := h.source.IncrementalStats()
	_, _, full := h.source.HashStats()
	t.Logf("incremental passes %d, full %d, %+v", incr, full, h.source.TrackingStats())
	if incr == 0 {
		t.Fatal("no incremental pass was exercised")
	}
}

func TestExpensiveIncrementalRestAndFenceBypass(t *testing.T) {
	prevRest := HashRest
	HashRest = 1 << 20
	t.Cleanup(func() { HashRest = prevRest })

	h := newHarness(t, DefaultBlockPages)
	if _, err := h.src.Exec(`PRAGMA wal_autocheckpoint = 10000`); err != nil {
		t.Fatal(err)
	}
	fill(t, h.src, 4000, 1000)
	h.sync(t)

	h.source.mu.Lock()
	h.source.incrHashEnd = time.Now()
	h.source.incrHashTook = time.Second
	h.source.mu.Unlock()

	if _, err := h.src.Exec(`UPDATE a SET x = randomblob(1000) WHERE id = 2000`); err != nil {
		t.Fatal(err)
	}
	if _, err := h.follower.SyncOnce(context.Background()); !errors.Is(err, ErrCoolingDown) {
		t.Fatalf("unfenced incremental pass inside incr rest: %v, want ErrCoolingDown", err)
	}

	h.source.SetFenced(true)
	h.sync(t)
	h.assertEqual(t)
	_, _, incrPasses := h.source.IncrementalStats()
	if incrPasses != 1 {
		t.Fatalf("incremental passes after fence bypass = %d, want 1", incrPasses)
	}
}

// TestLongCopyIsCutLater: a copy left longer than its database (the cut
// skipped because a reader kept the checkpoint busy) is cut by a later pass
// that changes nothing.
func TestLongCopyIsCutLater(t *testing.T) {
	h := newHarness(t, 8)
	fill(t, h.src, 3000, 400)
	h.sync(t)
	if _, err := h.src.Exec(`DELETE FROM a WHERE id > 20; VACUUM`); err != nil {
		t.Fatal(err)
	}
	h.sync(t)
	fi, _ := os.Stat(h.dstPath)
	want := fi.Size()
	// Grow the file past the database end, as a skipped cut leaves it.
	fh, err := os.OpenFile(h.dstPath, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := fh.Truncate(want + 64*4096); err != nil {
		t.Fatal(err)
	}
	_ = fh.Close()
	if st := h.sync(t); st.Changed || !st.Verified {
		t.Fatalf("%+v", st)
	}
	if fi, _ := os.Stat(h.dstPath); fi.Size() != want {
		t.Fatalf("copy file %d bytes, want %d", fi.Size(), want)
	}
	h.assertEqual(t)
}

// TestFlagClearedOnlyWhenHashesMatch: a copy left unverified (a failed
// post-commit check) is declared verified by an unchanged pass only when
// its hashes equal the source's; a copy that differs is rewritten first.
func TestFlagClearedOnlyWhenHashesMatch(t *testing.T) {
	h := newHarness(t, 8)
	fill(t, h.src, 500, 300)
	h.sync(t)
	flag := h.dstPath + UnverifiedSuffix

	// Equal copy, flag left by a failed check: cleared without writes.
	if err := touch(flag); err != nil {
		t.Fatal(err)
	}
	if st := h.sync(t); st.Changed || !st.Verified {
		t.Fatalf("equal copy: %+v", st)
	}
	if _, err := os.Stat(flag); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("flag kept on an equal copy")
	}

	// Copy changed behind the follower's back, flag present: the pass must
	// rewrite the differing blocks and verify before clearing it.
	if err := touch(flag); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", writableDSN(h.dstPath))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE a SET x = randomblob(300) WHERE id = 7`); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()
	st := h.sync(t)
	if !st.Changed || st.PagesWritten == 0 || !st.Verified {
		t.Fatalf("differing copy: %+v", st)
	}
	if _, err := os.Stat(flag); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("flag kept after a verified rewrite")
	}
	h.assertEqual(t)
}

func TestPeerCertificateMustBeOurs(t *testing.T) {
	p, err := NewPeerIdentity(bytes.Repeat([]byte{7}, SeedBytes))
	if err != nil {
		t.Fatal(err)
	}
	if err := p.verifyPeer(p.cert.Certificate, nil); err != nil {
		t.Fatalf("own certificate refused: %v", err)
	}
	base := x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: PeerServerName},
		DNSNames:     []string{PeerServerName},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
	}
	for name, mut := range map[string]func(*x509.Certificate){
		"other name": func(c *x509.Certificate) { c.Subject.CommonName, c.DNSNames = "other", []string{"other"} },
		"no client":  func(c *x509.Certificate) { c.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth} },
		"expired":    func(c *x509.Certificate) { c.NotAfter = time.Now().Add(-time.Minute) },
	} {
		tmpl := base
		mut(&tmpl)
		der, err := x509.CreateCertificate(nil, &tmpl, &tmpl, p.pub, p.cert.PrivateKey)
		if err != nil {
			t.Fatal(err)
		}
		if err := p.verifyPeer([][]byte{der}, nil); err == nil {
			t.Errorf("%s: certificate with our key accepted", name)
		}
	}
}

func TestClientTLSSendsURLHostAsSNI(t *testing.T) {
	p, err := NewPeerIdentity(bytes.Repeat([]byte{9}, SeedBytes))
	if err != nil {
		t.Fatal(err)
	}
	other, err := NewPeerIdentity(bytes.Repeat([]byte{8}, SeedBytes))
	if err != nil {
		t.Fatal(err)
	}
	if got := p.ClientTLS().ServerName; got != "" {
		t.Fatalf("ClientTLS().ServerName = %q, want empty so URL host is sent as SNI", got)
	}
	const wantSNI = "instance-9444s.example.test"
	var gotSNI atomic.Value
	srvCfg := p.ServerTLS()
	srvCfg.GetConfigForClient = func(chi *tls.ClientHelloInfo) (*tls.Config, error) {
		gotSNI.Store(chi.ServerName)
		return srvCfg, nil
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})}
	go func() { _ = srv.Serve(tls.NewListener(ln, srvCfg)) }()
	defer srv.Close()

	_, port, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	client := p.Client(5 * time.Second)
	client.Transport.(*http.Transport).DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return dialer.DialContext(ctx, network, net.JoinHostPort("127.0.0.1", port))
	}
	resp, err := client.Get("https://" + wantSNI + "/ok")
	if err != nil {
		t.Fatalf("peer mTLS request failed: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want %d", resp.StatusCode, http.StatusOK)
	}
	if sni, _ := gotSNI.Load().(string); sni != wantSNI {
		t.Fatalf("TLS ClientHello SNI = %q, want %q", sni, wantSNI)
	}
	badClient := other.Client(5 * time.Second)
	badClient.Transport.(*http.Transport).DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return dialer.DialContext(ctx, network, net.JoinHostPort("127.0.0.1", port))
	}
	if resp, err := badClient.Get("https://" + wantSNI + "/ok"); err == nil {
		_ = resp.Body.Close()
		t.Fatal("peer with wrong key unexpectedly accepted")
	}
}

// TestCacheSeesEveryCommit: after a cached pass, a change that keeps the
// page count (an update, or a VACUUM from another connection) is hashed
// and served, never answered from the cache.
func TestCacheSeesEveryCommit(t *testing.T) {
	h := newHarness(t, 8)
	fill(t, h.src, 400, 300)
	h.sync(t)
	base := h.sync(t)
	for name, q := range map[string]string{
		"update": `UPDATE a SET x = randomblob(300) WHERE id = 3`,
		"vacuum": `UPDATE a SET x = randomblob(300) WHERE id = 4; VACUUM`,
	} {
		other, err := sql.Open("sqlite", writableDSN(h.srcPath))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := other.Exec(q); err != nil {
			t.Fatal(err)
		}
		_ = other.Close()
		st := h.sync(t)
		if st.PageCount != base.PageCount && name == "update" {
			t.Fatalf("%s: page count changed (%d -> %d); the test needs it unchanged", name, base.PageCount, st.PageCount)
		}
		if st.PagesWritten == 0 || !st.Verified {
			t.Fatalf("%s: change not served after a cached pass: %+v", name, st)
		}
		h.assertEqual(t)
	}
}

func TestSeedRotation(t *testing.T) {
	h := newHarness(t, 8) // source runs seed 7s
	fill(t, h.src, 50, 100)
	newSeed := bytes.Repeat([]byte{9}, SeedBytes)
	nu, err := NewPeerIdentity(newSeed)
	if err != nil {
		t.Fatal(err)
	}
	f := *h.follower
	f.Client = nu.Client(time.Minute)
	if _, err := f.SyncOnce(context.Background()); err == nil {
		t.Fatal("new seed served before the source accepts it")
	}
	// The follower moved first and accepts the old key from the source;
	// the source accepts the new one.
	check(t, nu.AcceptAlso(bytes.Repeat([]byte{7}, SeedBytes)))
	old, _ := NewPeerIdentity(bytes.Repeat([]byte{7}, SeedBytes))
	check(t, old.AcceptAlso(newSeed))
	srv := httptest.NewUnstartedServer(Handler(map[string]*Source{"gateway": h.source}))
	srv.TLS = old.ServerTLS()
	srv.StartTLS()
	defer srv.Close()
	f.BaseURL, f.Client = srv.URL, nu.Client(time.Minute)
	if _, err := f.SyncOnce(context.Background()); err != nil {
		t.Fatalf("rotation overlap: %v", err)
	}
}

func TestTooSlowReaderIsCut(t *testing.T) {
	prevS, prevR := StallTimeout, MinPassRate
	StallTimeout, MinPassRate = 200*time.Millisecond, 1<<40
	t.Cleanup(func() { StallTimeout, MinPassRate = prevS, prevR })
	h := newHarness(t, DefaultBlockPages)
	fill(t, h.src, 24000, 1000)
	body, _ := json.Marshal(SyncRequest{Version: ProtocolVersion, BlockPages: DefaultBlockPages, Hashes: ""})
	resp, err := h.follower.Client.Post(h.server.URL+"/peer/v1/sync/gateway", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	// Read slowly (well below the minimum) until the stream ends; a cut
	// stream ends without its end marker, so it is shorter than the
	// database.
	chunk := make([]byte, 64<<10)
	var got int64
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		n, err := resp.Body.Read(chunk)
		got += int64(n)
		if err != nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if want := int64(24000 * 1000); got >= want {
		t.Fatalf("a reader far below the minimum rate got the whole pass (%d bytes)", got)
	}
}

func TestV2DeltaSingleRowUpdateWritesMinimalPages(t *testing.T) {
	h := newHarness(t, DefaultBlockPages)
	// Raise wal_autocheckpoint so WAL frames stay intact across the delta.
	_, err := h.src.Exec(`PRAGMA wal_autocheckpoint = 10000`)
	check(t, err)
	fill(t, h.src, 4000, 1000) // ~1000+ pages across ~16+ blocks
	st0 := h.sync(t)
	if !st0.Verified || st0.Delta {
		t.Fatalf("expected initial full v2 sync, got %+v", st0)
	}
	h.assertEqual(t)
	_, _, fullBefore := h.source.HashStats()
	_, _, incrBefore := h.source.IncrementalStats()

	_, err = h.src.Exec(`UPDATE a SET x = randomblob(1000) WHERE id = 2000`)
	check(t, err)
	st1 := h.sync(t)
	if !st1.Verified || !st1.Delta {
		t.Fatalf("expected verified v2 delta sync, got %+v", st1)
	}
	if st1.PagesWritten == 0 || st1.PagesWritten > 6 {
		t.Fatalf("expected minimal page write (1..6, not 64-page block), got %d", st1.PagesWritten)
	}
	_, _, fullAfter := h.source.HashStats()
	_, _, incrAfter := h.source.IncrementalStats()
	if fullAfter != fullBefore {
		t.Fatalf("expected no extra full hash (before=%d after=%d)", fullBefore, fullAfter)
	}
	if incrAfter <= incrBefore {
		t.Fatalf("expected incremental pass counter to advance (before=%d after=%d)", incrBefore, incrAfter)
	}
	h.assertEqual(t)

	// No-op delta returns Verified=true, Delta=true, PagesWritten=0.
	st2 := h.sync(t)
	if !st2.Verified || !st2.Delta || st2.PagesWritten != 0 {
		t.Fatalf("expected empty verified delta, got %+v", st2)
	}
}

func TestV2DeltaMultiPassAccumulation(t *testing.T) {
	h := newHarness(t, DefaultBlockPages)
	_, err := h.src.Exec(`PRAGMA wal_autocheckpoint = 10000`)
	check(t, err)
	fill(t, h.src, 4000, 1000)
	st0 := h.sync(t)
	if !st0.Verified {
		t.Fatalf("initial sync failed: %+v", st0)
	}
	// Advance the source twice without syncing the follower.
	var sink bytes.Buffer
	_, err = h.src.Exec(`UPDATE a SET x = randomblob(1000) WHERE id = 100`)
	check(t, err)
	check(t, h.source.ServeWithRequest(context.Background(), &sink, SyncRequest{Version: ProtocolVersionDelta, BlockPages: DefaultBlockPages}, nil))
	sink.Reset()
	_, err = h.src.Exec(`UPDATE a SET x = randomblob(1000) WHERE id = 3900`)
	check(t, err)
	check(t, h.source.ServeWithRequest(context.Background(), &sink, SyncRequest{Version: ProtocolVersionDelta, BlockPages: DefaultBlockPages}, nil))

	st1 := h.sync(t)
	if !st1.Verified || !st1.Delta {
		t.Fatalf("expected multi-pass accumulated delta, got %+v", st1)
	}
	if st1.PagesWritten > 12 {
		t.Fatalf("expected minimal accumulated pages, got %d", st1.PagesWritten)
	}
	h.assertEqual(t)
}

func TestV2FallbacksAndPeriodicScrub(t *testing.T) {
	h := newHarness(t, DefaultBlockPages)
	_, err := h.src.Exec(`PRAGMA wal_autocheckpoint = 10000`)
	check(t, err)
	fill(t, h.src, 4000, 1000)
	st0 := h.sync(t)
	if !st0.Verified || st0.Delta {
		t.Fatalf("expected initial full sync, got %+v", st0)
	}
	// 1. WAL TRUNCATE checkpoint triggers fallback full hash (no ErrCoolingDown when cooldown=0).
	prevRest := HashRest
	HashRest = 0
	t.Cleanup(func() { HashRest = prevRest })
	_, err = h.src.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`)
	check(t, err)
	_, err = h.src.Exec(`UPDATE a SET x = randomblob(1000) WHERE id = 500`)
	check(t, err)
	_, _, fullBefore := h.source.HashStats()
	st1 := h.sync(t)
	_, _, fullAfter := h.source.HashStats()
	if !st1.Verified || fullAfter <= fullBefore {
		t.Fatalf("expected full re-hash after TRUNCATE checkpoint: st=%+v full=%d->%d", st1, fullBefore, fullAfter)
	}
	h.assertEqual(t)

	// 2. DB shrink (DELETE + VACUUM) falls back cleanly and matches.
	_, err = h.src.Exec(`DELETE FROM a WHERE id > 200; VACUUM`)
	check(t, err)
	st2 := h.sync(t)
	if !st2.Verified {
		t.Fatalf("expected verified sync after shrink: %+v", st2)
	}
	h.assertEqual(t)

	// 3. External fingerprint change forces full sync.
	fill(t, h.src, 1000, 500)
	st3 := h.sync(t)
	if !st3.Verified {
		t.Fatalf("resync failed: %+v", st3)
	}
	now := time.Now().Add(2 * time.Second)
	check(t, os.Chtimes(h.follower.Path, now, now))
	st4 := h.sync(t)
	if !st4.Verified || st4.Delta {
		t.Fatalf("expected full sync after fingerprint mismatch, got %+v", st4)
	}
	h.assertEqual(t)

	// 4. Periodic FullVerifyInterval forces full scrub.
	h.follower.FullVerifyInterval = 1 * time.Nanosecond
	time.Sleep(time.Millisecond)
	st5 := h.sync(t)
	if !st5.Verified || st5.Delta {
		t.Fatalf("expected full scrub after FullVerifyInterval, got %+v", st5)
	}
	h.follower.FullVerifyInterval = 0

	// 5. v1-only primary (returns HTTP 400 on v2) triggers expiring forceV1Until fallback.
	allowV2 := false
	v1Srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req SyncRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if !allowV2 && req.Version != ProtocolVersion {
			http.Error(w, "protocol version 2 not supported", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		_ = h.source.ServeWithRequest(r.Context(), w, req, mustDecodeHashes(t, req.Hashes))
	}))
	defer v1Srv.Close()
	fV1 := Follower{
		Path:    filepath.Join(t.TempDir(), "v1.db"),
		Name:    "gateway",
		BaseURL: v1Srv.URL,
		Client:  v1Srv.Client(),
	}
	stV1, err := fV1.SyncOnce(context.Background())
	if err != nil || !stV1.Verified || fV1.forceV1Until.IsZero() || stV1.Delta {
		t.Fatalf("expected v1 fallback success: st=%+v forceV1Until=%v err=%v", stV1, fV1.forceV1Until, err)
	}
	// Once forceV1Until expires and the primary supports v2 again, the follower re-probes v2 and clears it.
	allowV2 = true
	fV1.forceV1Until = time.Now().Add(-time.Second)
	stReprobe, err := fV1.SyncOnce(context.Background())
	if err != nil || !stReprobe.Verified || !fV1.forceV1Until.IsZero() {
		t.Fatalf("expected v2 re-probe success after fallback expiry: st=%+v forceV1Until=%v err=%v", stReprobe, fV1.forceV1Until, err)
	}
}

func mustDecodeHashes(t *testing.T, s string) [][sha256.Size]byte {
	t.Helper()
	h, err := decodeHashes(s)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func TestV2DeltaTamperDetectionAndRecovery(t *testing.T) {
	h := newHarness(t, DefaultBlockPages)
	_, err := h.src.Exec(`PRAGMA wal_autocheckpoint = 10000`)
	check(t, err)
	prevRest := HashRest
	HashRest = 0
	t.Cleanup(func() { HashRest = prevRest })
	fill(t, h.src, 2000, 1000)
	check(t, func() error { _, err := h.follower.SyncOnce(context.Background()); return err }())
	n0, d0 := contents(t, h.dstPath)

	_, err = h.src.Exec(`UPDATE a SET x = randomblob(1000) WHERE id = 1000`)
	check(t, err)

	// Intercept the v2 delta response and flip one byte in the first page frame payload.
	tamper := true
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var buf bytes.Buffer
		req, theirs, err := ParseSyncRequest(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if err := h.source.ServeWithRequest(r.Context(), &buf, req, theirs); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		b := buf.Bytes()
		if tamper && req.isDelta() && len(b) > 20 {
			// Flip a byte inside the trailing page payload (just before the 4-byte zero end marker).
			b[len(b)-8] ^= 0xFF
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write(b)
	}))
	defer srv.Close()

	h.follower.BaseURL = srv.URL
	h.follower.Client = srv.Client()
	if _, err := h.follower.SyncOnce(context.Background()); err == nil {
		t.Fatal("expected tampered v2 delta to fail pre-commit verification")
	}
	if n, d := contents(t, h.dstPath); n != n0 || d != d0 {
		t.Fatal("copy changed after tampered v2 delta (expected pre-commit rollback)")
	}
	if _, err := os.Stat(h.follower.Path + UnverifiedSuffix); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected verified flag restored after rolled-back tampered delta, got %v", err)
	}
	// Once tampering stops, the next pass must recover cleanly via full sync.
	tamper = false
	st, err := h.follower.SyncOnce(context.Background())
	if err != nil || !st.Verified || st.Delta {
		t.Fatalf("expected full recovery pass after tamper: st=%+v err=%v", st, err)
	}
	if _, err := os.Stat(h.follower.Path + UnverifiedSuffix); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected .unverified cleared after recovery, got %v", err)
	}
	h.assertEqual(t)
}

func TestApplyRejectsV2PageDeltaOnFullSync(t *testing.T) {
	h := newHarness(t, 8)
	fill(t, h.src, 500, 300)
	h.sync(t)
	n0, d0 := contents(t, h.dstPath)

	db, conn, local := localState(t, h.dstPath, 8)
	defer db.Close()
	defer conn.Close()

	hdr := make([]byte, 0, wireV2HeaderBytes)
	hdr = append(hdr, wireMagic[:]...)
	hdr = binary.BigEndian.AppendUint16(hdr, ProtocolVersionDelta)
	hdr = append(hdr, h.sid.ID[:]...)
	hdr = binary.BigEndian.AppendUint64(hdr, h.sid.Generation)
	hdr = binary.BigEndian.AppendUint32(hdr, h.sid.Epoch)
	hdr = binary.BigEndian.AppendUint32(hdr, uint32(local.PageSize))
	hdr = binary.BigEndian.AppendUint32(hdr, uint32(local.PageCount))
	hdr = binary.BigEndian.AppendUint32(hdr, uint32(local.BlockPages))
	hdr = append(hdr, wireModePageDelta)
	hdr = binary.BigEndian.AppendUint64(hdr, 1)
	var digest [sha256.Size]byte
	hdr = append(hdr, digest[:]...)
	hdr = binary.BigEndian.AppendUint32(hdr, 0) // 0 block updates
	hdr = binary.BigEndian.AppendUint32(hdr, 0) // 0 pages
	hdr = binary.BigEndian.AppendUint32(hdr, 0) // end marker

	if _, _, err := apply(context.Background(), conn, local, nil, bytes.NewReader(hdr)); err == nil {
		t.Fatal("apply accepted v2 page-delta mode on full sync")
	}
	if n, d := contents(t, h.dstPath); n != n0 || d != d0 {
		t.Fatal("copy modified after rejected v2 page-delta full sync")
	}
}

func TestGrowthDeltaRejectsMissingBlocks(t *testing.T) {
	buildGrowthDelta := func(t *testing.T, id Identity, oldM Manifest, newPages int, include []blockUpdate) []byte {
		t.Helper()
		cand := Manifest{
			PageSize:   oldM.PageSize,
			PageCount:  newPages,
			BlockPages: oldM.BlockPages,
			Hashes:     make([][sha256.Size]byte, blocks(newPages, oldM.BlockPages)),
		}
		copy(cand.Hashes, oldM.Hashes)
		for _, u := range include {
			cand.Hashes[u.blockIdx] = u.hash
		}
		digest := manifestDigest(cand)
		var b []byte
		b = append(b, wireMagic[:]...)
		b = binary.BigEndian.AppendUint16(b, ProtocolVersionDelta)
		b = append(b, id.ID[:]...)
		b = binary.BigEndian.AppendUint64(b, id.Generation)
		b = binary.BigEndian.AppendUint32(b, id.Epoch)
		b = binary.BigEndian.AppendUint32(b, uint32(oldM.PageSize))
		b = binary.BigEndian.AppendUint32(b, uint32(newPages))
		b = binary.BigEndian.AppendUint32(b, uint32(oldM.BlockPages))
		b = append(b, wireModePageDelta)
		b = binary.BigEndian.AppendUint64(b, 99)
		b = append(b, digest[:]...)
		b = binary.BigEndian.AppendUint32(b, uint32(len(include)))
		for _, u := range include {
			b = binary.BigEndian.AppendUint32(b, uint32(u.blockIdx))
			b = append(b, u.hash[:]...)
		}
		b = binary.BigEndian.AppendUint32(b, 0) // 0 pages
		b = binary.BigEndian.AppendUint32(b, 0) // end marker
		return b
	}

	h := newHarness(t, 8)
	_, err := h.src.Exec(`PRAGMA wal_autocheckpoint = 10000`)
	check(t, err)
	fill(t, h.src, 500, 300)
	h.sync(t)

	// Ensure old manifest has a partial last block for the partial-last test.
	oldM := h.follower.cachedManifest
	if oldM.PageCount%oldM.BlockPages == 0 {
		_, err = h.src.Exec(`INSERT INTO a(x) VALUES(randomblob(300))`)
		check(t, err)
		h.sync(t)
		oldM = h.follower.cachedManifest
	}
	if oldM.PageCount%oldM.BlockPages == 0 {
		// Force non-multiple page count by adding a few rows.
		fill(t, h.src, 5, 1000)
		h.sync(t)
		oldM = h.follower.cachedManifest
	}
	lastOld := (oldM.PageCount - 1) / oldM.BlockPages
	newPages := oldM.PageCount + oldM.BlockPages
	newBlockIdx := len(oldM.Hashes)

	cases := []struct {
		name    string
		include []blockUpdate
		wantErr string
	}{
		{
			name:    "omits partial last block",
			include: []blockUpdate{{blockIdx: newBlockIdx, hash: [sha256.Size]byte{1}}},
			wantErr: "omitted partial last block",
		},
		{
			name:    "omits new block",
			include: []blockUpdate{{blockIdx: lastOld, hash: [sha256.Size]byte{2}}},
			wantErr: "omitted new block",
		},
	}
	origURL, origClient := h.follower.BaseURL, h.follower.Client
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Restore valid cache before each case.
			h.follower.BaseURL, h.follower.Client = origURL, origClient
			st := h.sync(t)
			if !st.Verified {
				t.Fatalf("resync failed: %+v", st)
			}
			oldM = h.follower.cachedManifest
			payload := buildGrowthDelta(t, h.sid, oldM, newPages, tc.include)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/octet-stream")
				_, _ = w.Write(payload)
			}))
			defer srv.Close()
			h.follower.BaseURL = srv.URL
			h.follower.Client = srv.Client()
			_, err := h.follower.syncOnceV2Delta(context.Background(), marker{known: true, follows: h.sid}, oldM.BlockPages, time.Now())
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected error containing %q, got %v", tc.wantErr, err)
			}
		})
	}
	h.follower.BaseURL, h.follower.Client = origURL, origClient
}

func TestStaleBaseSeqReturns409WithoutHashOrCooldown(t *testing.T) {
	prevRest := HashRest
	HashRest = 1 << 20
	t.Cleanup(func() { HashRest = prevRest })

	h := newHarness(t, 8)
	_, err := h.src.Exec(`PRAGMA wal_autocheckpoint = 10000`)
	check(t, err)
	fill(t, h.src, 500, 300)
	h.sync(t)

	// Clear any cooldown from the initial sync and record hash counters.
	h.source.mu.Lock()
	h.source.hashEnd = time.Time{}
	h.source.hashTook = 0
	h.source.mu.Unlock()
	_, _, fullBefore := h.source.HashStats()
	_, _, incrBefore := h.source.IncrementalStats()

	// Modify DB so serving a full pass would hash and trigger cooldown.
	_, err = h.src.Exec(`UPDATE a SET x = randomblob(300) WHERE id = 1`)
	check(t, err)

	reqBody, _ := json.Marshal(SyncRequest{
		Version:    ProtocolVersionDelta,
		BlockPages: 8,
		BaseSeq:    999999,
		BaseHash:   hex.EncodeToString(bytes.Repeat([]byte{0xaa}, sha256.Size)),
	})
	resp, err := h.follower.Client.Post(h.server.URL+"/peer/v1/sync/gateway", "application/json", bytes.NewReader(reqBody))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusConflict || resp.Header.Get(StatusHeader) != statusCode(ErrNeedFullSync) {
		t.Fatalf("expected 409 %s, got %d %q", statusCode(ErrNeedFullSync), resp.StatusCode, resp.Header.Get(StatusHeader))
	}
	_, _, fullAfter := h.source.HashStats()
	_, _, incrAfter := h.source.IncrementalStats()
	if fullAfter != fullBefore || incrAfter != incrBefore {
		t.Fatalf("stale base_seq should not hash: full %d->%d incr %d->%d", fullBefore, fullAfter, incrBefore, incrAfter)
	}
	h.source.mu.Lock()
	hashTook := h.source.hashTook
	h.source.mu.Unlock()
	if hashTook != 0 {
		t.Fatalf("stale base_seq triggered cooldown (hashTook=%v)", hashTook)
	}
}

func TestDeltaGenerationBumpRefreshesMarkerAndRejectsSeqRegression(t *testing.T) {
	h := newHarness(t, 8)
	_, err := h.src.Exec(`PRAGMA wal_autocheckpoint = 10000`)
	check(t, err)
	fill(t, h.src, 500, 300)
	st0 := h.sync(t)
	if !st0.Verified {
		t.Fatalf("initial sync failed: %+v", st0)
	}

	// 1. Regression h.seq < f.cachedSeq must return ErrNeedFullSync.
	savedSeq := h.follower.cachedSeq
	var regressHdr bytes.Buffer
	regressHdr.Write(wireMagic[:])
	_ = binary.Write(&regressHdr, binary.BigEndian, uint16(ProtocolVersionDelta))
	regressHdr.Write(h.sid.ID[:])
	_ = binary.Write(&regressHdr, binary.BigEndian, h.sid.Generation)
	_ = binary.Write(&regressHdr, binary.BigEndian, h.sid.Epoch)
	_ = binary.Write(&regressHdr, binary.BigEndian, uint32(h.follower.cachedManifest.PageSize))
	_ = binary.Write(&regressHdr, binary.BigEndian, uint32(h.follower.cachedManifest.PageCount))
	_ = binary.Write(&regressHdr, binary.BigEndian, uint32(h.follower.cachedManifest.BlockPages))
	regressHdr.WriteByte(wireModePageDelta)
	_ = binary.Write(&regressHdr, binary.BigEndian, savedSeq)
	regressHdr.Write(h.follower.cachedHash[:])
	regSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write(regressHdr.Bytes())
	}))
	defer regSrv.Close()
	if savedSeq == 0 {
		t.Fatal("expected non-zero cachedSeq after initial sync")
	}
	origURL, origClient := h.follower.BaseURL, h.follower.Client
	h.follower.BaseURL = regSrv.URL
	h.follower.Client = regSrv.Client()
	h.follower.cachedSeq = savedSeq + 1
	_, err = h.follower.syncOnceV2Delta(context.Background(), marker{known: true, follows: h.sid}, h.follower.cachedManifest.BlockPages, time.Now())
	if !errors.Is(err, ErrNeedFullSync) {
		t.Fatalf("expected ErrNeedFullSync on seq regression, got %v", err)
	}
	h.follower.BaseURL, h.follower.Client = origURL, origClient
	h.follower.cachedSeq = savedSeq
	// Re-prime the follower's cache after step 1 invalidated it so step 2 enters the delta path.
	if stPrime := h.sync(t); !stPrime.Verified {
		t.Fatalf("re-prime sync failed: %+v", stPrime)
	}

	// 2. Source Generation bump during delta returns ErrNeedFullSync, refreshes marker, and completes full sync.
	nextID, _, err := StartGeneration(context.Background(), h.srcPath)
	check(t, err)
	if nextID.Generation <= h.sid.Generation {
		t.Fatalf("expected bumped generation, got %d <= %d", nextID.Generation, h.sid.Generation)
	}
	nextSrc := NewSource(h.srcPath, nextID)
	var firstDeltaCall atomic.Bool
	h.setHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		req, theirs, err := ParseSyncRequest(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if req.isDelta() && firstDeltaCall.CompareAndSwap(false, true) {
			// Emit a v2 delta header carrying the bumped Generation so acceptSource persists it
			// before syncOnceV2Delta returns ErrNeedFullSync.
			var buf bytes.Buffer
			buf.Write(wireMagic[:])
			_ = binary.Write(&buf, binary.BigEndian, uint16(ProtocolVersionDelta))
			buf.Write(nextID.ID[:])
			_ = binary.Write(&buf, binary.BigEndian, nextID.Generation)
			_ = binary.Write(&buf, binary.BigEndian, nextID.Epoch)
			_ = binary.Write(&buf, binary.BigEndian, uint32(h.follower.cachedManifest.PageSize))
			_ = binary.Write(&buf, binary.BigEndian, uint32(h.follower.cachedManifest.PageCount))
			_ = binary.Write(&buf, binary.BigEndian, uint32(h.follower.cachedManifest.BlockPages))
			buf.WriteByte(wireModePageDelta)
			_ = binary.Write(&buf, binary.BigEndian, uint64(1))
			buf.Write(h.follower.cachedHash[:])
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = w.Write(buf.Bytes())
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		if err := nextSrc.ServeWithRequest(r.Context(), w, req, theirs); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
		}
	}))
	st1 := h.sync(t)
	if !st1.Verified || st1.Delta {
		t.Fatalf("expected full sync after generation bump, got %+v", st1)
	}
	if h.follower.cachedSource != nextID {
		t.Fatalf("expected cachedSource updated to %+v, got %+v", nextID, h.follower.cachedSource)
	}
	// Ensure we actually exercised the delta header path before falling back.
	if !firstDeltaCall.Load() {
		t.Fatal("expected initial delta request carrying bumped generation")
	}
}

func TestConcurrentWritesIncrementalAndFullSync(t *testing.T) {
	h := newHarness(t, 16)
	// Keep WAL frames retained across passes so tryIncremental runs under concurrent writes.
	_, err := h.src.Exec(`PRAGMA wal_autocheckpoint = 10000`)
	check(t, err)
	fill(t, h.src, 2000, 600)
	st0 := h.sync(t)
	if !st0.Verified {
		t.Fatalf("initial sync failed: %+v", st0)
	}
	var stop atomic.Bool
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; !stop.Load(); i++ {
			_, _ = h.src.Exec(`INSERT INTO a(x) VALUES(randomblob(300))`)
			if i%5 == 0 {
				_, _ = h.src.Exec(`DELETE FROM a WHERE id = (SELECT min(id) FROM a)`)
			}
		}
	}()
	for i := 0; i < 25; i++ {
		if i%4 == 3 {
			// Exercise full block-diff apply() against a warm incremental source.
			h.follower.invalidateCache()
		}
		h.sync(t)
		contents(t, h.dstPath)
	}
	stop.Store(true)
	wg.Wait()
	_, _, incr := h.source.IncrementalStats()
	if incr == 0 {
		t.Fatal("expected incremental passes to run under concurrent writes")
	}
	h.sync(t)
	h.assertEqual(t)
}

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
