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

// Policy defines Tier 1 Confined ZDR OS confinement rules for an inference worker
// or node daemon. Network loopback restriction is enforced separately via
// ValidateLoopbackEndpoint.
type Policy struct {
	Name                 string
	ReadOnlyPaths        []string
	RequireLandlock      bool
	RequireOSConfinement bool
}

// ociSeccompProfile models the subset of the OCI Runtime Spec seccomp profile
// verified by ValidateSeccompProfile.
type ociSeccompProfile struct {
	DefaultAction string   `json:"defaultAction"`
	Architectures []string `json:"architectures"`
	ArchMap       []any    `json:"archMap"`
	Syscalls      []struct {
		Names  []string `json:"names"`
		Action string   `json:"action"`
	} `json:"syscalls"`
}

// BannedSyscallsAlways are syscalls that must never be allowed/logged/traced in
// any Malibu Confined ZDR seccomp profile.
var BannedSyscallsAlways = map[string]struct{}{
	"ptrace":            {},
	"process_vm_readv":  {},
	"process_vm_writev": {},
	"mount":             {},
	"umount2":           {},
	"open_tree":         {},
	"move_mount":        {},
	"fsopen":            {},
	"fsconfig":          {},
	"fsmount":           {},
	"fspick":            {},
	"mount_setattr":     {},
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
	"io_uring_setup":    {},
	"io_uring_enter":    {},
	"io_uring_register": {},
	"userfaultfd":       {},
	"memfd_create":      {},
	"execveat":          {},
}

// BannedSyscallsNoDiskWrite are filesystem mutation syscalls that must never
// be allowed in no-disk-write ZDR worker profiles.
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
	"fchmodat2":         {},
	"chown":             {},
	"lchown":            {},
	"fchown":            {},
	"fchownat":          {},
	"truncate":          {},
	"ftruncate":         {},
	"fallocate":         {},
	"mknod":             {},
	"mknodat":           {},
	"open_by_handle_at": {},
	"openat2":           {},
	"copy_file_range":   {},
}

var explicitDenyActions = map[string]struct{}{
	"SCMP_ACT_ERRNO":        {},
	"SCMP_ACT_KILL":         {},
	"SCMP_ACT_KILL_PROCESS": {},
	"SCMP_ACT_KILL_THREAD":  {},
	"SCMP_ACT_TRAP":         {},
}

// ProfileSHA256 returns the lowercase 64-hex SHA-256 digest of a raw seccomp
// profile file, matching `tee-router --confinement-profile-hash`.
func ProfileSHA256(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// ValidateSeccompProfile validates that an OCI seccomp JSON profile is
// default-deny (`SCMP_ACT_ERRNO` or `SCMP_ACT_KILL*`), declares architectures,
// forbids SCMP_ACT_LOG/TRACE/NOTIFY bypasses, never allows privilege-escalation
// or ptrace syscalls, and (when noDiskWrite is true) never allows filesystem
// mutation syscalls.
func ValidateSeccompProfile(raw []byte, noDiskWrite bool) error {
	if len(raw) == 0 {
		return errors.New("confinement: seccomp profile is empty")
	}
	var prof ociSeccompProfile
	if err := json.Unmarshal(raw, &prof); err != nil {
		return fmt.Errorf("confinement: invalid seccomp JSON: %w", err)
	}
	if _, ok := explicitDenyActions[prof.DefaultAction]; !ok || prof.DefaultAction == "SCMP_ACT_TRAP" {
		return fmt.Errorf("confinement: seccomp defaultAction %q must be default-deny (SCMP_ACT_ERRNO or SCMP_ACT_KILL*)", prof.DefaultAction)
	}
	if len(prof.Architectures) == 0 && len(prof.ArchMap) == 0 {
		return errors.New("confinement: seccomp profile must declare architectures or archMap")
	}
	if len(prof.Syscalls) == 0 {
		return errors.New("confinement: seccomp profile has no syscall rules")
	}
	for _, rule := range prof.Syscalls {
		if _, isDeny := explicitDenyActions[rule.Action]; isDeny {
			continue
		}
		if rule.Action != "SCMP_ACT_ALLOW" {
			return fmt.Errorf("confinement: disallowed seccomp rule action %q (must be SCMP_ACT_ALLOW or explicit deny)", rule.Action)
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

// ValidateLoopbackEndpoint ensures an inference worker endpoint URL uses
// http/https, has no embedded credentials, and binds or connects strictly to
// loopback (127.0.0.1, ::1, or localhost).
func ValidateLoopbackEndpoint(rawURL string) error {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u.Host == "" {
		return fmt.Errorf("confinement: invalid worker endpoint %q", rawURL)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("confinement: worker endpoint scheme %q must be http or https", u.Scheme)
	}
	if u.User != nil {
		return errors.New("confinement: worker endpoint must not embed credentials")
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
