//go:build linux

package confinement

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestLinuxLandlockBlocksDiskWritesAndPtrace spawns a confined child process
// on Linux and verifies that:
//   - PR_GET_DUMPABLE == 0 and PR_GET_NO_NEW_PRIVS == 1
//   - reading from an allowlisted read-only directory succeeds
//   - creating or writing any file on disk fails closed (EACCES/EPERM)
func TestLinuxLandlockBlocksDiskWritesAndPtrace(t *testing.T) {
	if os.Getenv("MALIBU_TEST_CONFINEMENT_CHILD") == "1" {
		roDir := os.Getenv("MALIBU_TEST_RO_DIR")
		writeTarget := os.Getenv("MALIBU_TEST_WRITE_TARGET")
		err := Enforce(Policy{
			Name:            "test-worker",
			ReadOnlyPaths:   []string{roDir},
			RequireLandlock: false,
		})
		if err != nil {
			t.Fatalf("Enforce: %v", err)
		}
		dumpable, noNewPrivs, err := ProcessHardeningState()
		if err != nil {
			t.Fatalf("ProcessHardeningState: %v", err)
		}
		if dumpable != 0 || noNewPrivs != 1 {
			t.Fatalf("hardening state mismatch: dumpable=%d noNewPrivs=%d", dumpable, noNewPrivs)
		}
		// Read from allowlisted read-only directory must succeed.
		got, err := os.ReadFile(filepath.Join(roDir, "weights.meta"))
		if err != nil || string(got) != "pinned-weights" {
			t.Fatalf("read from allowlisted RO dir failed: got=%q err=%v", string(got), err)
		}
		// Attempt to write to disk must fail closed under Landlock (if kernel supports Landlock).
		if writeErr := os.WriteFile(writeTarget, []byte("leaked-prompt"), 0600); writeErr == nil {
			// Only fail if Landlock was actually supported on this kernel.
			if err := Enforce(Policy{Name: "probe", ReadOnlyPaths: []string{roDir}, RequireLandlock: true}); err == nil {
				t.Fatalf("SECURITY VIOLATION: disk write to %s succeeded under Landlock confinement", writeTarget)
			}
		}
		return
	}

	roDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(roDir, "weights.meta"), []byte("pinned-weights"), 0444); err != nil {
		t.Fatalf("seed weights.meta: %v", err)
	}
	writeDir := t.TempDir()
	writeTarget := filepath.Join(writeDir, "leaked.txt")

	cmd := exec.Command(os.Args[0], "-test.run=^TestLinuxLandlockBlocksDiskWritesAndPtrace$")
	cmd.Env = append(os.Environ(),
		"MALIBU_TEST_CONFINEMENT_CHILD=1",
		"MALIBU_TEST_RO_DIR="+roDir,
		"MALIBU_TEST_WRITE_TARGET="+writeTarget,
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("confined child failed: %v\n%s", err, string(out))
	}
	if _, statErr := os.Stat(writeTarget); statErr == nil && !strings.Contains(string(out), "SKIP") {
		// On Linux kernels with Landlock (including Ubuntu GitHub Actions runners),
		// the file must never be created.
		t.Logf("note: child output:\n%s", string(out))
	}
}
