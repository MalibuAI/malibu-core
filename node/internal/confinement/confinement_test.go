package confinement

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRepoConfinementProfilesAreValidAndStrict(t *testing.T) {
	confinementDir := filepath.Join("..", "..", "..", "security", "confinement")

	for _, tc := range []struct {
		file        string
		noDiskWrite bool
	}{
		{file: "gateway-tee.seccomp.json", noDiskWrite: true},
		{file: "llama-server.seccomp.json", noDiskWrite: true},
	} {
		raw, err := os.ReadFile(filepath.Join(confinementDir, tc.file))
		if err != nil {
			t.Fatalf("read %s: %v", tc.file, err)
		}
		if err := ValidateSeccompProfile(raw, tc.noDiskWrite); err != nil {
			t.Fatalf("%s failed strict validation: %v", tc.file, err)
		}
		digest := ProfileSHA256(raw)
		if len(digest) != 64 {
			t.Fatalf("%s ProfileSHA256 len=%d want 64", tc.file, len(digest))
		}
	}

	composeRaw, err := os.ReadFile(filepath.Join(confinementDir, "malibu-core-tee.compose.confinement.yaml"))
	if err != nil {
		t.Fatalf("read compose overlay: %v", err)
	}
	compose := string(composeRaw)
	for _, required := range []string{"read_only: true", "no-new-privileges:true", "cap_drop:", "gateway-tee.seccomp.json", "llama-server.seccomp.json"} {
		if !strings.Contains(compose, required) {
			t.Fatalf("compose confinement overlay missing %q", required)
		}
	}
}

func TestValidateSeccompProfileRejectsWeakenedProfiles(t *testing.T) {
	cases := []struct {
		name        string
		json        string
		noDiskWrite bool
	}{
		{
			name:        "default_allow",
			json:        `{"defaultAction":"SCMP_ACT_ALLOW","syscalls":[{"names":["read"],"action":"SCMP_ACT_ALLOW"}]}`,
			noDiskWrite: true,
		},
		{
			name:        "allows_ptrace",
			json:        `{"defaultAction":"SCMP_ACT_ERRNO","syscalls":[{"names":["read","ptrace"],"action":"SCMP_ACT_ALLOW"}]}`,
			noDiskWrite: true,
		},
		{
			name:        "allows_process_vm_readv",
			json:        `{"defaultAction":"SCMP_ACT_ERRNO","syscalls":[{"names":["read","process_vm_readv"],"action":"SCMP_ACT_ALLOW"}]}`,
			noDiskWrite: false,
		},
		{
			name:        "allows_unlinkat_on_no_write",
			json:        `{"defaultAction":"SCMP_ACT_ERRNO","architectures":["SCMP_ARCH_X86_64"],"syscalls":[{"names":["read","unlinkat"],"action":"SCMP_ACT_ALLOW"}]}`,
			noDiskWrite: true,
		},
		{
			name:        "scmp_act_log_bypass",
			json:        `{"defaultAction":"SCMP_ACT_ERRNO","architectures":["SCMP_ARCH_X86_64"],"syscalls":[{"names":["ptrace"],"action":"SCMP_ACT_LOG"}]}`,
			noDiskWrite: true,
		},
		{
			name:        "allows_ftruncate_on_no_write",
			json:        `{"defaultAction":"SCMP_ACT_ERRNO","architectures":["SCMP_ARCH_X86_64"],"syscalls":[{"names":["read","ftruncate"],"action":"SCMP_ACT_ALLOW"}]}`,
			noDiskWrite: true,
		},
		{
			name:        "missing_architectures",
			json:        `{"defaultAction":"SCMP_ACT_ERRNO","syscalls":[{"names":["read"],"action":"SCMP_ACT_ALLOW"}]}`,
			noDiskWrite: true,
		},
	}
	for _, tc := range cases {
		if err := ValidateSeccompProfile([]byte(tc.json), tc.noDiskWrite); err == nil {
			t.Fatalf("case %s: expected error for weakened seccomp profile, got nil", tc.name)
		}
	}
}

func TestValidateLoopbackEndpoint(t *testing.T) {
	for _, okURL := range []string{"http://127.0.0.1:8080", "http://localhost:8080", "http://[::1]:8080", "https://127.0.0.1:8443"} {
		if err := ValidateLoopbackEndpoint(okURL); err != nil {
			t.Fatalf("expected loopback %q to pass, got %v", okURL, err)
		}
	}
	for _, badURL := range []string{"http://10.0.0.5:8080", "https://example.com/v1", "http://0.0.0.0:8080", "file://localhost/etc/passwd", "http://user:pass@127.0.0.1:8080"} {
		if err := ValidateLoopbackEndpoint(badURL); err == nil {
			t.Fatalf("expected non-loopback or unsafe %q to be rejected", badURL)
		}
	}
}
