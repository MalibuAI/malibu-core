package main

import (
	"bytes"
	"strings"
	"testing"
)

func noEnv(string) string { return "" }

func TestRunVersionMatchesReceiptCLI(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if code := run([]string{"--version"}, &stdout, &stderr, noEnv); code != 0 {
		t.Fatalf("run(--version) exit code = %d, want 0; stderr=%q", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "verifies up to SPEC-015") {
		t.Fatalf("run(--version) stdout = %q, want the receipt CLI version line", stdout.String())
	}
}

func TestRunDispatchesTEESubcommand(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if code := run([]string{"tee", "--help"}, &stdout, &stderr, noEnv); code != 0 {
		t.Fatalf("run(tee --help) exit code = %d, want 0; stderr=%q", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), "-url") {
		t.Fatalf("tee --help did not print the tee flags:\n%s", stderr.String())
	}
	stdout.Reset()
	stderr.Reset()
	if code := run([]string{"tee"}, &stdout, &stderr, noEnv); code != 64 {
		t.Fatalf("run(tee) without --url exit code = %d, want 64 (usage)", code)
	}
}
