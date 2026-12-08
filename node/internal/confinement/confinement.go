package confinement

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strings"
)

var (
	// ErrUnsupportedPlatform is returned when strict OS confinement is required
	// on a platform without Linux Landlock/prctl support.
	ErrUnsupportedPlatform = errors.New("confinement: OS confinement requires Linux")
	// ErrLandlockUnavailable is returned when RequireLandlock is true on a
	// Linux kernel that does not support Landlock LSM.
	ErrLandlockUnavailable = errors.New("confinement: Linux Landlock LSM is unavailable")
)

// Policy defines Bastion-style OS confinement rules for an inference worker or gateway.
type Policy struct {
	Name                 string
	ReadOnlyPaths        []string
	AllowLoopbackOnly    bool
	RequireLandlock      bool
	RequireOSConfinement bool
}

// ociSeccompProfile models the subset of the OCI Runtime Spec seccomp profile
// verified by ValidateSeccompProfile.
type ociSeccompProfile struct {
	DefaultAction string `json:"defaultAction"`
	Syscalls      []struct {
		Names  []string `json:"names"`
		Action string   `json:"action"`
	} `json:"syscalls"`
}

// BannedSyscallsAlways are syscalls that must never be allowlisted in any
// Malibu Confined ZDR seccomp profile.
var BannedSyscallsAlways = map[string]struct{}{
	"ptrace":            {},
	"process_vm_readv":  {},
	"process_vm_writev": {},
	"mount":             {},
	"umount2":           {},
	"kexec_load":        {},
	"kexec_file_load":   {},
	"init_module":       {},
	"finit_module":      {},
	"bpf":               {},
	"perf_event_open":   {},
	"unshare":           {},
	"setns":             {},
	"chroot":            {},
	"pivot_root":        {},
	"reboot":            {},
	"keyctl":            {},
	"add_key":           {},
	"request_key":       {},
}

// BannedSyscallsNoDiskWrite are filesystem mutation syscalls that must never
// be allowlisted in no-disk-write ZDR worker profiles.
var BannedSyscallsNoDiskWrite = map[string]struct{}{
	"creat":             {},
	"unlink":            {},
	"unlinkat":          {},
	"rename":            {},
	"renameat":          {},
	"renameat2":         {},
	"mkdir":             {},
	"mkdirat":           {},
	"rmdir":             {},
	"symlink":           {},
	"symlinkat":         {},
	"link":              {},
	"linkat":            {},
	"chmod":             {},
	"fchmod":            {},
	"fchmodat":          {},
	"chown":             {},
	"fchown":            {},
	"fchownat":          {},
	"truncate":          {},
	"mknod":             {},
	"mknodat":           {},
	"open_by_handle_at": {},
}

// ProfileSHA256 returns the lowercase 64-hex SHA-256 digest of a raw seccomp
// profile file, matching `tee-router --confinement-profile-hash`.
func ProfileSHA256(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// ValidateSeccompProfile validates that an OCI seccomp JSON profile is
// default-deny (`SCMP_ACT_ERRNO`), never allows privilege-escalation/ptrace
// syscalls, and (when noDiskWrite is true) never allows filesystem mutation syscalls.
func ValidateSeccompProfile(raw []byte, noDiskWrite bool) error {
	if len(raw) == 0 {
		return errors.New("confinement: seccomp profile is empty")
	}
	var prof ociSeccompProfile
	if err := json.Unmarshal(raw, &prof); err != nil {
		return fmt.Errorf("confinement: invalid seccomp JSON: %w", err)
	}
	if prof.DefaultAction != "SCMP_ACT_ERRNO" && prof.DefaultAction != "SCMP_ACT_KILL" && prof.DefaultAction != "SCMP_ACT_KILL_PROCESS" {
		return fmt.Errorf("confinement: seccomp defaultAction %q must be default-deny (SCMP_ACT_ERRNO or SCMP_ACT_KILL)", prof.DefaultAction)
	}
	if len(prof.Syscalls) == 0 {
		return errors.New("confinement: seccomp profile has no syscall rules")
	}
	for _, rule := range prof.Syscalls {
		if rule.Action != "SCMP_ACT_ALLOW" {
			continue
		}
		for _, name := range rule.Names {
			if _, banned := BannedSyscallsAlways[name]; banned {
				return fmt.Errorf("confinement: seccomp profile must not allow banned syscall %q", name)
			}
			if noDiskWrite {
				if _, banned := BannedSyscallsNoDiskWrite[name]; banned {
					return fmt.Errorf("confinement: no-disk-write seccomp profile must not allow %q", name)
				}
			}
		}
	}
	return nil
}

// ValidateLoopbackEndpoint ensures an inference worker endpoint URL binds or
// connects strictly to loopback (127.0.0.1, ::1, or localhost), enforcing
// pipe/loopback-only IPC for confined inference workers.
func ValidateLoopbackEndpoint(rawURL string) error {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u.Host == "" {
		return fmt.Errorf("confinement: invalid worker endpoint %q", rawURL)
	}
	host := u.Hostname()
	if strings.EqualFold(host, "localhost") {
		return nil
	}
	ip := net.ParseIP(host)
	if ip == nil || !ip.IsLoopback() {
		return fmt.Errorf("confinement: worker endpoint host %q must be loopback", host)
	}
	return nil
}
