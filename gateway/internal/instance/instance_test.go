package instance

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestValidateAndPeers(t *testing.T) {
	for _, ok := range []string{"", "blue", "green"} {
		if err := Validate(ok); err != nil {
			t.Fatalf("Validate(%q): %v", ok, err)
		}
	}
	for _, bad := range []string{"Blue", "red", "../blue", "blue ", "-"} {
		if err := Validate(bad); err == nil {
			t.Fatalf("Validate(%q) accepted", bad)
		}
	}
	if got := Peers("blue"); len(got) != 2 || got[0] != "" || got[1] != "green" {
		t.Fatalf("Peers(blue)=%q", got)
	}
}

func TestJournalDir(t *testing.T) {
	base := filepath.Join("var", "settlement-journal")
	if got := JournalDir(base, ""); got != base {
		t.Fatalf("legacy dir=%q", got)
	}
	if got := JournalDir(base+"/", "green"); got != base+"-green" {
		t.Fatalf("green dir=%q", got)
	}
}

func TestLockIsExclusiveAndReleasable(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "journal-blue")
	first, err := TryLock(dir)
	if err != nil {
		t.Fatalf("first TryLock: %v", err)
	}
	if info, err := os.Stat(dir); err != nil || info.Mode().Perm() != 0o700 {
		t.Fatalf("dir mode: %v %v", info, err)
	}
	if _, err := TryLock(dir); !errors.Is(err, ErrHeld) {
		t.Fatalf("second TryLock err=%v, want ErrHeld", err)
	}
	if _, err := LockWithin(dir, 50*time.Millisecond, 10*time.Millisecond); !errors.Is(err, ErrHeld) {
		t.Fatalf("LockWithin while held err=%v, want ErrHeld", err)
	}
	go func() {
		time.Sleep(30 * time.Millisecond)
		_ = first.Unlock()
	}()
	second, err := LockWithin(dir, 2*time.Second, 10*time.Millisecond)
	if err != nil {
		t.Fatalf("LockWithin after release: %v", err)
	}
	if err := second.Unlock(); err != nil {
		t.Fatalf("Unlock: %v", err)
	}
	if err := second.Unlock(); err != nil {
		t.Fatalf("double Unlock: %v", err)
	}
}

func TestRetiredMarker(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "settlement-journal")
	if Retired(dir) {
		t.Fatal("fresh dir reported retired")
	}
	if err := MarkRetired(dir); err != nil {
		t.Fatalf("MarkRetired: %v", err)
	}
	if !Retired(dir) {
		t.Fatal("marker not visible")
	}
	if err := ClearRetired(dir); err != nil || Retired(dir) {
		t.Fatalf("ClearRetired err=%v retired=%v", err, Retired(dir))
	}
	if err := ClearRetired(dir); err != nil {
		t.Fatalf("ClearRetired on missing marker: %v", err)
	}
}

func TestLegacyAdoptableRefusesAJournalWrittenAfterTheMarker(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "settlement-journal")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	segment := filepath.Join(dir, "segment-1-1.jsonl")
	if err := os.WriteFile(segment, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	past := time.Now().Add(-time.Hour)
	if err := os.Chtimes(segment, past, past); err != nil {
		t.Fatal(err)
	}
	if LegacyAdoptable(dir) {
		t.Fatal("adoptable without a marker")
	}
	if err := MarkRetired(dir); err != nil {
		t.Fatal(err)
	}
	if !LegacyAdoptable(dir) {
		t.Fatal("a retired legacy instance with an older journal must be adoptable")
	}
	// A pre-lock legacy binary started after retirement writes its journal.
	future := time.Now().Add(time.Minute)
	if err := os.Chtimes(segment, future, future); err != nil {
		t.Fatal(err)
	}
	if LegacyAdoptable(dir) {
		t.Fatal("a journal written after the marker means a live legacy writer; must not adopt")
	}
}
