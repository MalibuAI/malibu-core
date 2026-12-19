package replica

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"database/sql"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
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
	follower         *Follower
	server           *httptest.Server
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
	h.server = httptest.NewUnstartedServer(Handler(map[string]*Source{"gateway": NewSource(h.srcPath)}))
	h.server.TLS = id.ServerTLS()
	h.server.StartTLS()
	t.Cleanup(h.server.Close)
	h.follower = &Follower{Path: h.dstPath, Name: "gateway", BaseURL: h.server.URL, Client: id.Client(time.Minute), BlockPages: blockPages}
	return h
}

func (h *harness) sync(t *testing.T) Stats {
	t.Helper()
	st, err := h.follower.SyncOnce(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return st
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
	if err := NewSource(h.srcPath).Serve(context.Background(), &buf, local.BlockPages, local.Hashes); err != nil {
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
	hdrLen := 22 + 32*blocks(local.PageCount, 8)

	cases := map[string][]byte{
		"truncated mid-page": good[:hdrLen+4+100],
		"missing end marker": good[:len(good)-4],
		"flipped page byte":  func() []byte { b := bytes.Clone(good); b[hdrLen+4+50] ^= 0xff; return b }(),
		"bad magic":          func() []byte { b := bytes.Clone(good); b[0] = 'X'; return b }(),
		"page out of range":  func() []byte { b := bytes.Clone(good); b[hdrLen] = 0x7f; return b }(),
	}
	for name, b := range cases {
		t.Run(name, func(t *testing.T) {
			if _, _, err := apply(context.Background(), conn, local, bytes.NewReader(b)); err == nil {
				t.Fatal("bad stream was applied")
			}
			n, d := contents(t, h.dstPath)
			if n != n0 || d != d0 {
				t.Fatal("copy changed after a rejected stream")
			}
		})
	}
	if _, _, err := apply(context.Background(), conn, local, bytes.NewReader(good)); err != nil {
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
	srv := httptest.NewUnstartedServer(Handler(map[string]*Source{"gateway": NewSource(h.srcPath)}))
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
		"version":     `{"v":2,"block_pages":8,"hashes":""}`,
		"block pages": `{"v":1,"block_pages":0,"hashes":""}`,
		"hash length": `{"v":1,"block_pages":8,"hashes":"AAAA"}`,
		"unknown key": `{"v":1,"block_pages":8,"hashes":"","x":1}`,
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
