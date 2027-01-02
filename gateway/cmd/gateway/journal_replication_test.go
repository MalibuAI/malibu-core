package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/replica"
	"github.com/augstar/macprovider-gateway/internal/settlement/journal"
)

func TestJournalReplicationEnv(t *testing.T) {
	primary := map[string]string{envReplicationRole: "primary", envPeerKeySeed: testSeed, envPeerListen: "127.0.0.1:9444"}
	withEnv := func(base map[string]string, v string) map[string]string {
		env := map[string]string{}
		for k, val := range base {
			env[k] = val
		}
		env[envJournalReplication] = v
		return env
	}
	for v, want := range map[string]bool{"": false, "off": false, " on ": true, "on": true} {
		o, err := resolveReplicationOptions(envOf(withEnv(primary, v)))
		if err != nil || o.JournalReplication != want {
			t.Errorf("%s=%q: JournalReplication=%v err=%v, want %v", envJournalReplication, v, o.JournalReplication, err, want)
		}
	}
	if o, err := resolveReplicationOptions(envOf(primary)); err != nil || o.JournalReplication {
		t.Fatalf("default = %v, %v; want off", o.JournalReplication, err)
	}
	for _, bad := range []string{"true", "1", "ON", "yes", "enabled", "of"} {
		if _, err := resolveReplicationOptions(envOf(withEnv(primary, bad))); err == nil {
			t.Errorf("%s=%q accepted", envJournalReplication, bad)
		}
	}
	// Without replication, on is refused; the default value is harmless.
	if _, err := resolveReplicationOptions(envOf(map[string]string{envJournalReplication: "on"})); err == nil {
		t.Error("journal replication accepted without a replication role")
	}
	if o, err := resolveReplicationOptions(envOf(map[string]string{envJournalReplication: "off"})); err != nil || o.JournalReplication {
		t.Errorf("explicit off without a replication role = %v, %v", o.JournalReplication, err)
	}
	if _, err := resolveReplicationOptions(envOf(map[string]string{envJournalReplication: "bogus"})); err == nil {
		t.Error("an invalid value was accepted without a replication role")
	}
	standby := map[string]string{envReplicationRole: "standby", envPeerKeySeed: testSeed, envPeerURL: "https://peer.example:9444"}
	if o, err := resolveReplicationOptions(envOf(withEnv(standby, "on"))); err != nil || !o.JournalReplication {
		t.Fatalf("standby with journal replication on = %v, %v", o.JournalReplication, err)
	}
}

// MACPROVIDER_GATEWAY_JOURNAL_ADOPTED_KEEP: 1 to 16, default 2; set
// without a replication role it is refused like the other settings.
func TestJournalAdoptedKeepEnv(t *testing.T) {
	primary := map[string]string{envReplicationRole: "primary", envPeerKeySeed: testSeed, envPeerListen: "127.0.0.1:9444"}
	for v, want := range map[string]int{"": journalAdoptedKeepDefault, "1": 1, " 5 ": 5, "16": 16} {
		env := map[string]string{envJournalAdoptedKeep: v}
		for k, val := range primary {
			env[k] = val
		}
		if o, err := resolveReplicationOptions(envOf(env)); err != nil || o.JournalAdoptedKeep != want {
			t.Errorf("%s=%q: keep %d err %v, want %d", envJournalAdoptedKeep, v, o.JournalAdoptedKeep, err, want)
		}
	}
	for _, bad := range []string{"0", "-1", "17", "two", "1.5"} {
		env := map[string]string{envJournalAdoptedKeep: bad}
		for k, val := range primary {
			env[k] = val
		}
		if _, err := resolveReplicationOptions(envOf(env)); err == nil {
			t.Errorf("%s=%q accepted", envJournalAdoptedKeep, bad)
		}
	}
	if _, err := resolveReplicationOptions(envOf(map[string]string{envJournalAdoptedKeep: "3"})); err == nil {
		t.Error("the adopted-mirror count was accepted without a replication role")
	}
}

// Only a primary with the flag on serves the journal.
func TestPeerJournalSourceOnlyPrimaryWithFlag(t *testing.T) {
	j, err := journal.Open(journal.Options{Dir: filepath.Join(t.TempDir(), "j"), Fsync: true})
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()
	cases := []struct {
		o    replicationOptions
		want bool
	}{
		{replicationOptions{Role: rolePrimary, JournalReplication: true}, true},
		{replicationOptions{Role: rolePrimary, Auto: true, JournalReplication: true}, true},
		{replicationOptions{Role: rolePrimary}, false},
		{replicationOptions{Role: roleStandby, JournalReplication: true}, false},
		{replicationOptions{Role: roleStandby, Auto: true, JournalReplication: true}, false},
		{replicationOptions{Role: roleOff, JournalReplication: true}, false},
	}
	for _, c := range cases {
		if got := peerJournalSource(c.o, j) != nil; got != c.want {
			t.Errorf("peerJournalSource(%+v) served=%v, want %v", c.o, got, c.want)
		}
	}
	if peerJournalSource(replicationOptions{Role: rolePrimary, JournalReplication: true}, nil) != nil {
		t.Error("peerJournalSource with no journal is not nil")
	}
}

// ZDR and wiring: through the real journal, adapter and peer handler, the
// bytes a peer receives are exactly the journal's file bytes, and source
// errors map to their statuses.
func TestJournalReplicationServesExactFileBytes(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "j")
	j, err := journal.Open(journal.Options{Dir: dir, Fsync: true})
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()
	for i := 0; i < 5; i++ {
		if err := j.WriteEffect(journal.Record{AccountID: "acct", RequestID: fmt.Sprintf("r-%d", i), PromptTokens: 1, CompletionTokens: 2, TotalTokens: 3}); err != nil {
			t.Fatal(err)
		}
	}
	src := peerJournalSource(replicationOptions{Role: rolePrimary, JournalReplication: true}, j)
	id, err := replica.NewPeerIdentity(bytes.Repeat([]byte{7}, replica.SeedBytes))
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(replica.Handler(nil, replica.HandlerOptions{Journal: src}))
	srv.TLS = id.ServerTLS()
	srv.StartTLS()
	defer srv.Close()
	c := id.Client(10 * time.Second)
	fetch := func(path string) (*http.Response, []byte) {
		t.Helper()
		resp, err := c.Get(srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp, b
	}

	resp, body := fetch(replica.JournalSegmentsPath)
	var listing replica.JournalListing
	if err := json.Unmarshal(body, &listing); err != nil || resp.StatusCode != 200 || len(listing.Segments) != 1 {
		t.Fatalf("listing = %d %s %v", resp.StatusCode, body, err)
	}
	seg := listing.Segments[0]
	onDisk, err := os.ReadFile(filepath.Join(dir, seg.Name))
	if err != nil {
		t.Fatal(err)
	}
	if seg.Size != int64(len(onDisk)) {
		t.Fatalf("listed size %d, file %d", seg.Size, len(onDisk))
	}
	var got []byte
	for int64(len(got)) < seg.Size {
		resp, b := fetch(fmt.Sprintf("%s/%s?from=%d&max=200", replica.JournalSegmentsPath, seg.Name, len(got)))
		if resp.StatusCode != 200 || len(b) == 0 {
			t.Fatalf("chunk = %d, %d bytes", resp.StatusCode, len(b))
		}
		got = append(got, b...)
	}
	if !bytes.Equal(got, onDisk) {
		t.Fatal("bytes served to the peer are not the journal file's bytes")
	}
	for path, want := range map[string]int{
		replica.JournalSegmentsPath + "/effects-1-1.jsonl":                                   http.StatusNotFound,
		fmt.Sprintf("%s/%s?from=%d", replica.JournalSegmentsPath, seg.Name, seg.Size+1):      http.StatusRequestedRangeNotSatisfiable,
		fmt.Sprintf("%s/%s?verify_to=%d", replica.JournalSegmentsPath, seg.Name, seg.Size+1): http.StatusRequestedRangeNotSatisfiable,
		replica.JournalSegmentsPath + "/..%2Fj%2F" + seg.Name:                                http.StatusBadRequest,
	} {
		if resp, _ := fetch(path); resp.StatusCode != want {
			t.Errorf("GET %s = %d, want %d", path, resp.StatusCode, want)
		}
	}
	// Every name shape the journal writes passes the handler's check and
	// reaches the journal (404 segment-gone, not 400): the two name checks
	// must not drift apart.
	for _, name := range []string{"effects-1798800000000-4242.jsonl", "effects-1798800000000-4242-r7.jsonl",
		"effects-1798800000000-4242-adopt.jsonl", "effects-1798800000000-4242-r100-adopt.jsonl"} {
		if !journal.ValidSegmentName(name) {
			t.Fatalf("journal.ValidSegmentName(%q) = false", name)
		}
		resp, _ := fetch(replica.JournalSegmentsPath + "/" + name)
		if resp.StatusCode != http.StatusNotFound || resp.Header.Get(replica.StatusHeader) != replica.JournalSegmentGone {
			t.Errorf("GET segment %q = %d (%s), want 404 %s from the journal", name, resp.StatusCode, resp.Header.Get(replica.StatusHeader), replica.JournalSegmentGone)
		}
	}
}
