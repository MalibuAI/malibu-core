package replica

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeJournal is an in-memory JournalSource: segment name -> durable bytes.
type fakeJournal struct {
	mu      sync.Mutex
	segs    map[string][]byte
	changed chan struct{}
	reads   int
	hashes  int
	// afterRead, when set, runs once right after a ReadDurable, outside the
	// lock (bytes becoming durable between a read and the wait).
	afterRead func()
}

func newFakeJournal() *fakeJournal {
	return &fakeJournal{segs: map[string][]byte{}, changed: make(chan struct{})}
}

func (f *fakeJournal) appendDurable(name string, b []byte) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.segs[name] = append(f.segs[name], b...)
	close(f.changed)
	f.changed = make(chan struct{})
}

func (f *fakeJournal) Segments() ([]JournalSegment, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []JournalSegment
	for name, b := range f.segs {
		out = append(out, JournalSegment{Name: name, Size: int64(len(b)), ModTime: time.Unix(1, 0).UTC()})
	}
	return out, nil
}

func (f *fakeJournal) ReadDurable(name string, from, max int64) ([]byte, int64, error) {
	f.mu.Lock()
	hook := f.afterRead
	f.afterRead = nil
	f.mu.Unlock()
	if hook != nil {
		defer hook()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reads++
	b, ok := f.segs[name]
	if !ok {
		return nil, 0, ErrJournalNotFound
	}
	end := int64(len(b))
	if from > end {
		return nil, end, ErrJournalRange
	}
	n := min(max, end-from)
	return append([]byte(nil), b[from:from+n]...), end, nil
}

func (f *fakeJournal) DurablePrefixSHA256(name string, n int64) ([32]byte, int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.hashes++
	b, ok := f.segs[name]
	if !ok {
		return [32]byte{}, 0, ErrJournalNotFound
	}
	if n > int64(len(b)) {
		return [32]byte{}, int64(len(b)), ErrJournalRange
	}
	return sha256.Sum256(b[:n]), int64(len(b)), nil
}

func (f *fakeJournal) DurableChanged() <-chan struct{} {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.changed
}

func journalTestServer(t *testing.T, opt HandlerOptions) (*httptest.Server, *http.Client) {
	t.Helper()
	id, err := NewPeerIdentity(bytes.Repeat([]byte{0x21}, SeedBytes))
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(Handler(map[string]*Source{}, opt))
	srv.TLS = id.ServerTLS()
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return srv, id.Client(10 * time.Second)
}

func get(t *testing.T, c *http.Client, url string) (*http.Response, []byte) {
	t.Helper()
	resp, err := c.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp, body
}

const testSeg = "effects-1000-42.jsonl"

// T-4. Without a journal the routes do not exist and the manifest carries
// no journal key. ProtocolVersion stays 1.
func TestJournalRoutesAbsentWhenJournalNil(t *testing.T) {
	if ProtocolVersion != 1 {
		t.Fatalf("ProtocolVersion = %d: journal serving must not change the replication protocol version", ProtocolVersion)
	}
	srv, c := journalTestServer(t, HandlerOptions{Configured: []string{"gateway"}})
	for _, path := range []string{JournalSegmentsPath, JournalSegmentsPath + "/" + testSeg, JournalSegmentsPath + "/" + testSeg + "?verify_to=0"} {
		if resp, _ := get(t, c, srv.URL+path); resp.StatusCode != http.StatusNotFound {
			t.Fatalf("GET %s = %d without a journal, want 404", path, resp.StatusCode)
		}
	}
	resp, body := get(t, c, srv.URL+"/peer/v1/databases")
	if resp.StatusCode != http.StatusOK || bytes.Contains(body, []byte("journal_enabled")) {
		t.Fatalf("manifest = %d %s, want no journal_enabled key", resp.StatusCode, body)
	}
}

// databasesManifestBeforeJournal is DatabasesManifest as builds before
// journal serving declare it.
type databasesManifestBeforeJournal struct {
	Version        int               `json:"v"`
	Role           string            `json:"role,omitempty"`
	Databases      []string          `json:"databases"`
	Configured     []string          `json:"configured"`
	Retired        []string          `json:"retired,omitempty"`
	CertsEnabled   bool              `json:"certs_enabled"`
	Fenced         bool              `json:"fenced"`
	InFlight       int               `json:"in_flight"`
	JournalPending int64             `json:"journal_pending"`
	Generations    map[string]string `json:"generations,omitempty"`
	Serving        bool              `json:"serving,omitempty"`
	Forwards       bool              `json:"forwards,omitempty"`
	Answers        string            `json:"answers,omitempty"`
}

// T-4. A manifest with journal_enabled decodes, through the decoder
// FetchDatabasesManifest uses, into the struct of an older build.
func TestJournalManifestFlagDecodesInOldStruct(t *testing.T) {
	srv, c := journalTestServer(t, HandlerOptions{Configured: []string{"gateway"}, Journal: newFakeJournal()})
	resp, body := get(t, c, srv.URL+"/peer/v1/databases")
	if resp.StatusCode != http.StatusOK || !bytes.Contains(body, []byte(`"journal_enabled":true`)) {
		t.Fatalf("manifest = %d %s, want journal_enabled true", resp.StatusCode, body)
	}
	var old databasesManifestBeforeJournal
	if err := decodeDatabasesManifest(bytes.NewReader(body), &old); err != nil {
		t.Fatalf("old manifest struct refuses the new manifest: %v", err)
	}
	if old.Version != 1 || len(old.Configured) != 1 || old.Configured[0] != "gateway" {
		t.Fatalf("old decode = %+v", old)
	}
	m, err := FetchDatabasesManifest(context.Background(), c, srv.URL)
	if err != nil || !m.JournalEnabled || m.Version != ProtocolVersion {
		t.Fatalf("FetchDatabasesManifest = %+v, %v", m, err)
	}
}

func TestJournalRoutesRequirePeerCertificate(t *testing.T) {
	// Plain TLS without a client certificate cannot even connect to the
	// peer listener (ServerTLS requires one); the handler also checks.
	h := Handler(nil, HandlerOptions{Journal: newFakeJournal()})
	for _, path := range []string{JournalSegmentsPath, JournalSegmentsPath + "/" + testSeg} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusForbidden {
			t.Fatalf("GET %s without a peer certificate = %d, want 403", path, rec.Code)
		}
	}
}

// T-5. The chunk headers describe the body, and the body is the source's
// durable bytes exactly.
func TestJournalChunkHeadersAndBody(t *testing.T) {
	fj := newFakeJournal()
	content := []byte(strings.Repeat(`{"v":1,"kind":"effect"}`+"\n", 100))
	fj.appendDurable(testSeg, content)
	srv, c := journalTestServer(t, HandlerOptions{Journal: fj})

	resp, body := get(t, c, srv.URL+JournalSegmentsPath)
	var listing JournalListing
	if err := json.Unmarshal(body, &listing); err != nil || resp.StatusCode != 200 ||
		len(listing.Segments) != 1 || listing.Segments[0].Name != testSeg || listing.Segments[0].Size != int64(len(content)) {
		t.Fatalf("listing = %d %s (%v)", resp.StatusCode, body, err)
	}

	var got []byte
	for from := 0; from < len(content); {
		resp, body := get(t, c, fmt.Sprintf("%s%s/%s?from=%d&max=1000", srv.URL, JournalSegmentsPath, testSeg, from))
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("chunk from %d = %d %s", from, resp.StatusCode, body)
		}
		sum := sha256.Sum256(body)
		if resp.Header.Get(JournalSHA256Header) != hex.EncodeToString(sum[:]) {
			t.Fatalf("SHA header %s does not match the body", resp.Header.Get(JournalSHA256Header))
		}
		if resp.Header.Get(JournalStartHeader) != fmt.Sprint(from) ||
			resp.Header.Get(JournalEndHeader) != fmt.Sprint(from+len(body)) ||
			resp.Header.Get(JournalDurableHeader) != fmt.Sprint(len(content)) {
			t.Fatalf("headers start=%s end=%s durable=%s for from=%d len=%d", resp.Header.Get(JournalStartHeader),
				resp.Header.Get(JournalEndHeader), resp.Header.Get(JournalDurableHeader), from, len(body))
		}
		if len(body) == 0 || len(body) > 1000 {
			t.Fatalf("chunk length %d", len(body))
		}
		got = append(got, body...)
		from += len(body)
	}
	if !bytes.Equal(got, content) {
		t.Fatal("reassembled chunks differ from the durable bytes")
	}

	// verify_to hashes the prefix; past the served end is refused.
	resp, _ = get(t, c, fmt.Sprintf("%s%s/%s?verify_to=%d", srv.URL, JournalSegmentsPath, testSeg, 500))
	want := sha256.Sum256(content[:500])
	if resp.StatusCode != http.StatusNoContent || resp.Header.Get(JournalSHA256Header) != hex.EncodeToString(want[:]) ||
		resp.Header.Get(JournalVerifyToHeader) != "500" {
		t.Fatalf("verify_to = %d sha %s", resp.StatusCode, resp.Header.Get(JournalSHA256Header))
	}
	if resp, _ := get(t, c, fmt.Sprintf("%s%s/%s?verify_to=%d", srv.URL, JournalSegmentsPath, testSeg, len(content)+1)); resp.StatusCode != http.StatusRequestedRangeNotSatisfiable {
		t.Fatalf("verify_to past the end = %d, want 416", resp.StatusCode)
	}
	if resp, _ := get(t, c, fmt.Sprintf("%s%s/%s?from=%d", srv.URL, JournalSegmentsPath, testSeg, len(content)+1)); resp.StatusCode != http.StatusRequestedRangeNotSatisfiable {
		t.Fatalf("from past the end = %d, want 416", resp.StatusCode)
	}
	// max is capped at 1 MiB even when asked for more.
	fj.appendDurable(testSeg, bytes.Repeat([]byte("x\n"), 1<<20))
	resp, body = get(t, c, fmt.Sprintf("%s%s/%s?from=0&max=%d", srv.URL, JournalSegmentsPath, testSeg, 8<<20))
	if resp.StatusCode != 200 || int64(len(body)) != JournalMaxChunk {
		t.Fatalf("max over the cap returned %d bytes, want %d", len(body), JournalMaxChunk)
	}
	for _, q := range []string{"from=-1", "from=x", "max=-5", "wait=-1", "verify_to=-1"} {
		if resp, _ := get(t, c, fmt.Sprintf("%s%s/%s?%s", srv.URL, JournalSegmentsPath, testSeg, q)); resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("?%s = %d, want 400", q, resp.StatusCode)
		}
	}
	if resp, _ := get(t, c, srv.URL+JournalSegmentsPath+"/effects-9-9.jsonl"); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown segment = %d, want 404", resp.StatusCode)
	}
}

// T-5. The long-poll returns as soon as new durable bytes arrive, and
// returns empty once the wait runs out.
func TestJournalLongPoll(t *testing.T) {
	fj := newFakeJournal()
	fj.appendDurable(testSeg, []byte("a\n"))
	srv, c := journalTestServer(t, HandlerOptions{Journal: fj})
	url := fmt.Sprintf("%s%s/%s?from=2&wait=1000", srv.URL, JournalSegmentsPath, testSeg)

	// Nothing new: empty after about the wait, never much longer.
	began := time.Now()
	resp, body := get(t, c, url)
	if el := time.Since(began); resp.StatusCode != 200 || len(body) != 0 || el < 900*time.Millisecond || el > 3*time.Second {
		t.Fatalf("idle long-poll = %d, %d bytes after %v; want empty after ~1s", resp.StatusCode, len(body), el)
	}
	if resp.Header.Get(JournalEndHeader) != "2" || resp.Header.Get(JournalDurableHeader) != "2" {
		t.Fatalf("idle headers end=%s durable=%s", resp.Header.Get(JournalEndHeader), resp.Header.Get(JournalDurableHeader))
	}

	// A wait above the cap is clamped to 1 s.
	began = time.Now()
	if resp, _ := get(t, c, fmt.Sprintf("%s%s/%s?from=2&wait=60000", srv.URL, JournalSegmentsPath, testSeg)); resp.StatusCode != 200 || time.Since(began) > 3*time.Second {
		t.Fatalf("wait=60000 took %v, want clamped to ~1s", time.Since(began))
	}

	// New bytes during the wait: answered promptly with exactly them.
	go func() {
		time.Sleep(150 * time.Millisecond)
		fj.appendDurable(testSeg, []byte("bb\n"))
	}()
	began = time.Now()
	resp, body = get(t, c, url)
	el := time.Since(began)
	sum := sha256.Sum256(body)
	if resp.StatusCode != 200 || string(body) != "bb\n" || el > 800*time.Millisecond {
		t.Fatalf("long-poll with new bytes = %d %q after %v; want \"bb\\n\" well before the wait ends", resp.StatusCode, body, el)
	}
	if resp.Header.Get(JournalSHA256Header) != hex.EncodeToString(sum[:]) || resp.Header.Get(JournalStartHeader) != "2" || resp.Header.Get(JournalEndHeader) != "5" {
		t.Fatalf("headers sha=%s start=%s end=%s", resp.Header.Get(JournalSHA256Header), resp.Header.Get(JournalStartHeader), resp.Header.Get(JournalEndHeader))
	}

	// Bytes already there: no wait at all.
	began = time.Now()
	resp, body = get(t, c, fmt.Sprintf("%s%s/%s?from=0&wait=1000", srv.URL, JournalSegmentsPath, testSeg))
	if string(body) != "a\nbb\n" || time.Since(began) > 500*time.Millisecond {
		t.Fatalf("long-poll with bytes present = %q after %v", body, time.Since(began))
	}
}

// T-5. Names other than a bare segment name never reach the source.
func TestJournalRejectsTraversalNames(t *testing.T) {
	fj := newFakeJournal()
	fj.appendDurable(testSeg, []byte("a\n"))
	srv, c := journalTestServer(t, HandlerOptions{Journal: fj})
	for _, name := range []string{
		"..%2Fgateway.db", "..%2F..%2Fetc%2Fpasswd", "%2Fetc%2Fpasswd", "effects-1-1.jsonl%00",
		"effects-1-1.jsonl%2F..%2F..%2Fsecret", "gateway.db", ".writable-1", "effects-1-1.json",
		"effects-1-1.jsonl.bak", "effects-a-1.jsonl", "%2E%2E", "effects-1-1.jsonl%5C..%5Csecret",
	} {
		for _, q := range []string{"", "?from=0", "?verify_to=0"} {
			fj.mu.Lock()
			before := fj.reads + fj.hashes
			fj.mu.Unlock()
			resp, _ := get(t, c, srv.URL+JournalSegmentsPath+"/"+name+q)
			if resp.StatusCode != http.StatusBadRequest && resp.StatusCode != http.StatusNotFound {
				t.Fatalf("GET segment %q%s = %d, want 400 or 404", name, q, resp.StatusCode)
			}
			fj.mu.Lock()
			after := fj.reads + fj.hashes
			fj.mu.Unlock()
			if after != before {
				t.Fatalf("GET segment %q%s reached the journal source", name, q)
			}
		}
	}
	// A raw "../" path is cleaned by the mux (a redirect, never followed by
	// the peer client) and never reaches the source.
	fj.mu.Lock()
	before := fj.reads + fj.hashes
	fj.mu.Unlock()
	resp, _ := get(t, c, srv.URL+JournalSegmentsPath+"/../../databases/x")
	if resp.StatusCode == http.StatusOK || resp.Header.Get(JournalSHA256Header) != "" {
		t.Fatalf("a ../ path answered %d with journal headers", resp.StatusCode)
	}
	fj.mu.Lock()
	after := fj.reads + fj.hashes
	fj.mu.Unlock()
	if after != before {
		t.Fatal("a ../ path reached the journal source")
	}
}

// T-5. Bytes that become durable right after the handler's read (before it
// starts waiting) still wake the long-poll at once: the handler takes the
// change channel before reading.
func TestJournalLongPollNoMissedWakeup(t *testing.T) {
	fj := newFakeJournal()
	fj.appendDurable(testSeg, []byte("a\n"))
	srv, c := journalTestServer(t, HandlerOptions{Journal: fj})
	fj.mu.Lock()
	fj.afterRead = func() { fj.appendDurable(testSeg, []byte("raced\n")) }
	fj.mu.Unlock()
	began := time.Now()
	resp, body := get(t, c, fmt.Sprintf("%s%s/%s?from=2&wait=1000", srv.URL, JournalSegmentsPath, testSeg))
	if el := time.Since(began); resp.StatusCode != 200 || string(body) != "raced\n" || el > 500*time.Millisecond {
		t.Fatalf("long-poll = %d %q after %v; want \"raced\\n\" at once (a missed wakeup waits the full second)", resp.StatusCode, body, el)
	}
}
