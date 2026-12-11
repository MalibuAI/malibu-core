package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/settlement/journal"
)

func snapshotTree(t *testing.T, dir string) map[string]int64 {
	t.Helper()
	out := map[string]int64{}
	_ = filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
		if err == nil {
			out[path] = info.Size()
			out[path+"#mode"] = int64(info.Mode())
		}
		return nil
	})
	return out
}

func TestJournalStatusMode(t *testing.T) {
	key := func(id string) journal.Key {
		return journal.Key{AccountID: "a", RequestID: id, Effect: journal.EffectSettle}
	}
	cases := []struct {
		name  string
		setup func(t *testing.T, dir string)
		code  int
		want  string
	}{
		{"absent dir", nil, exitOK, "absent unsealed=0 quarantined=0"},
		{"empty dir", func(t *testing.T, dir string) { os.MkdirAll(dir, 0o755) }, exitOK, "unsealed=0 quarantined=0"},
		{"sealed only", func(t *testing.T, dir string) {
			j := openTestJournal(t, dir)
			j.WriteEffect(journal.Record{AccountID: "a", RequestID: "r1", TotalTokens: 1, PromptTokens: 1})
			j.WriteSeal(key("r1"), journal.SealSettled)
		}, exitOK, "unsealed=0 quarantined=0"},
		{"unsealed", func(t *testing.T, dir string) {
			j := openTestJournal(t, dir)
			j.WriteEffect(journal.Record{AccountID: "a", RequestID: "r1"})
			j.WriteEffect(journal.Record{AccountID: "a", RequestID: "r2"})
			j.WriteSeal(key("r2"), journal.SealSettled)
		}, exitJournalPending, "unsealed=1 quarantined=0"},
		{"quarantined", func(t *testing.T, dir string) {
			j := openTestJournal(t, dir)
			j.WriteEffect(journal.Record{AccountID: "a", RequestID: "r1"})
			j.WriteQuarantine(key("r1"), "conflict", 3)
		}, exitJournalPending, "unsealed=0 quarantined=1"},
		{"malformed line", func(t *testing.T, dir string) {
			os.MkdirAll(dir, 0o700)
			os.WriteFile(filepath.Join(dir, "effects-1-1.jsonl"), []byte("{not json}\n"), 0o600)
		}, exitJournalPending, "malformed=1"},
		{"torn tail", func(t *testing.T, dir string) {
			j := openTestJournal(t, dir)
			j.WriteEffect(journal.Record{AccountID: "a", RequestID: "r1"})
			j.WriteSeal(key("r1"), journal.SealSettled)
			j.Close()
			entries, _ := os.ReadDir(dir)
			for _, e := range entries {
				if strings.HasPrefix(e.Name(), "effects-") {
					f, _ := os.OpenFile(filepath.Join(dir, e.Name()), os.O_APPEND|os.O_WRONLY, 0)
					f.WriteString(`{"v":1,"kind":"eff`)
					f.Close()
				}
			}
		}, exitJournalPending, "torn_tails=1"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "settlement-journal")
			if tc.setup != nil {
				tc.setup(t, dir)
			}
			before := snapshotTree(t, filepath.Dir(dir))
			var stdout, stderr bytes.Buffer
			code := runJournalStatus(dir, &stdout, &stderr)
			if code != tc.code || !strings.Contains(stdout.String(), tc.want) {
				t.Fatalf("code=%d stdout=%q stderr=%q, want code %d and %q", code, stdout.String(), stderr.String(), tc.code, tc.want)
			}
			// Read-only: nothing created (no lock, no probe, no segment), no chmod.
			after := snapshotTree(t, filepath.Dir(dir))
			if len(before) != len(after) {
				t.Fatalf("journal-status changed the tree: %v -> %v", before, after)
			}
			for k, v := range before {
				if after[k] != v {
					t.Fatalf("journal-status changed %s", k)
				}
			}
		})
	}
}

func openTestJournal(t *testing.T, dir string) *journal.Journal {
	t.Helper()
	j, err := journal.Open(journal.Options{Dir: dir, Fsync: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = j.Close() })
	return j
}

func TestExportModeRequiresBothPaths(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if code := runExportDB(context.Background(), "", filepath.Join(t.TempDir(), "x"), "", &stdout, &stderr); code != exitFailed {
		t.Fatalf("code=%d", code)
	}
	if stdout.Len() != 0 {
		t.Fatalf("failure printed to stdout: %q", stdout.String())
	}
}

// TestImportDBModeNeedsNoGatewaySecrets: -import-db reads storage.db_path
// without resolving the config's env: secrets, so it runs with none of
// them set.
func TestImportDBModeNeedsNoGatewaySecrets(t *testing.T) {
	const unset = "MP_TEST_IMPORTDB_UNSET_SECRET"
	t.Setenv(unset, "")
	dir := filepath.Join(t.TempDir(), "data")
	cfgPath := filepath.Join(t.TempDir(), "gateway.yaml")
	body := "coordinator:\n  operator_key: \"env:" + unset + "\"\n  service_token: \"env:" + unset + "\"\n" +
		"auth:\n  key_hash_secret: \"env:" + unset + "\"\n" +
		"storage:\n  driver: sqlite\n  db_path: " + filepath.Join(dir, "gateway.db") + "\n"
	if err := os.WriteFile(cfgPath, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	getenv := func(string) string { return "" }
	code := runImportDB(context.Background(), cfgPath, getenv, 1<<20, time.Second, &stdout, &stderr)
	if code != exitOK || !strings.Contains(stdout.String(), "import-db: fresh-start") {
		t.Fatalf("code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
}
