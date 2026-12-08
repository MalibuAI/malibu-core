//go:build linux

package confinement

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"unsafe"
)

const (
	prSetDumpable   = 4
	prGetDumpable   = 3
	prSetNoNewPrivs = 38
	prGetNoNewPrivs = 39

	// Linux Landlock syscall numbers (identical on x86_64 and arm64).
	sysLandlockCreateRuleset = 444
	sysLandlockAddRule       = 445
	sysLandlockRestrictSelf  = 446

	landlockCreateRulesetVersion = 1 << 0
	landlockRulePathBeneath      = 1

	// Landlock ABI v1..v3 filesystem access rights.
	landlockAccessFSExecute    uint64 = 1 << 0
	landlockAccessFSWriteFile  uint64 = 1 << 1
	landlockAccessFSReadFile   uint64 = 1 << 2
	landlockAccessFSReadDir    uint64 = 1 << 3
	landlockAccessFSRemoveDir  uint64 = 1 << 4
	landlockAccessFSRemoveFile uint64 = 1 << 5
	landlockAccessFSMakeChar   uint64 = 1 << 6
	landlockAccessFSMakeDir    uint64 = 1 << 7
	landlockAccessFSMakeReg    uint64 = 1 << 8
	landlockAccessFSMakeSock   uint64 = 1 << 9
	landlockAccessFSMakeFifo   uint64 = 1 << 10
	landlockAccessFSMakeBlock  uint64 = 1 << 11
	landlockAccessFSMakeSym    uint64 = 1 << 12
	landlockAccessFSRefer      uint64 = 1 << 13 // ABI v2
	landlockAccessFSTruncate   uint64 = 1 << 14 // ABI v3

	landlockAccessFSAllV1 = landlockAccessFSExecute |
		landlockAccessFSWriteFile |
		landlockAccessFSReadFile |
		landlockAccessFSReadDir |
		landlockAccessFSRemoveDir |
		landlockAccessFSRemoveFile |
		landlockAccessFSMakeChar |
		landlockAccessFSMakeDir |
		landlockAccessFSMakeReg |
		landlockAccessFSMakeSock |
		landlockAccessFSMakeFifo |
		landlockAccessFSMakeBlock |
		landlockAccessFSMakeSym

	// Read-only access without execute permission.
	landlockAccessFSDirReadOnly  = landlockAccessFSReadFile | landlockAccessFSReadDir
	landlockAccessFSFileReadOnly = landlockAccessFSReadFile
)

type landlockRulesetAttr struct {
	HandledAccessFS uint64
}

type landlockPathBeneathAttr struct {
	AllowedAccess uint64
	ParentFD      int32
	_             int32
}

// allThreadsOrCurrentSyscall invokes syscall.AllThreadsSyscall6 (which applies
// the syscall across every OS thread in CGO_ENABLED=0 production binaries) and
// falls back to syscall.RawSyscall6 on the locked current OS thread only when
// the Go runtime reports ENOTSUP (e.g. under `go test -race` with cgo enabled).
func allThreadsOrCurrentSyscall(trap, a1, a2, a3, a4, a5, a6 uintptr) syscall.Errno {
	_, _, errno := syscall.AllThreadsSyscall6(trap, a1, a2, a3, a4, a5, a6)
	if errors.Is(errno, syscall.ENOTSUP) {
		_, _, errno = syscall.RawSyscall6(trap, a1, a2, a3, a4, a5, a6)
	}
	return errno
}

// Enforce applies Linux Confined ZDR hardening synchronously across ALL OS
// threads in the Go process via syscall.AllThreadsSyscall6 (with locked-thread
// fallback when cgo is enabled such as `go test -race`):
//  1. PR_SET_DUMPABLE = 0 (blocks ptrace attach and core dumps of RAM plaintext)
//  2. PR_SET_NO_NEW_PRIVS = 1 on every OS thread (required for unprivileged Landlock)
//  3. Landlock LSM ABI v1..v3 ruleset (including REFER + TRUNCATE when supported)
//     applied to every OS thread via AllThreadsSyscall6, granting ONLY read-only
//     non-exec access to policy.ReadOnlyPaths and denying all filesystem mutations.
func Enforce(policy Policy) error {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	if _, _, errno := syscall.RawSyscall6(syscall.SYS_PRCTL, prSetDumpable, 0, 0, 0, 0, 0); errno != 0 {
		return fmt.Errorf("confinement: prctl(PR_SET_DUMPABLE, 0): %w", errno)
	}
	if errno := allThreadsOrCurrentSyscall(syscall.SYS_PRCTL, prSetNoNewPrivs, 1, 0, 0, 0, 0); errno != 0 {
		return fmt.Errorf("confinement: prctl(PR_SET_NO_NEW_PRIVS, 1): %w", errno)
	}

	abiVer, _, abiErr := syscall.Syscall(sysLandlockCreateRuleset, 0, 0, landlockCreateRulesetVersion)
	if abiErr != 0 {
		if errors.Is(abiErr, syscall.ENOSYS) || errors.Is(abiErr, syscall.EOPNOTSUPP) {
			if policy.RequireLandlock {
				return fmt.Errorf("%w: %v", ErrLandlockUnavailable, abiErr)
			}
			return nil
		}
		return fmt.Errorf("confinement: landlock ABI probe: %w", abiErr)
	}

	handledFS := landlockAccessFSAllV1
	if abiVer >= 2 {
		handledFS |= landlockAccessFSRefer
	}
	if abiVer >= 3 {
		handledFS |= landlockAccessFSTruncate
	}

	attr := landlockRulesetAttr{HandledAccessFS: handledFS}
	rulesetFD, _, errno := syscall.Syscall(
		sysLandlockCreateRuleset,
		uintptr(unsafe.Pointer(&attr)),
		unsafe.Sizeof(attr),
		0,
	)
	if errno != 0 {
		if errors.Is(errno, syscall.ENOSYS) || errors.Is(errno, syscall.EOPNOTSUPP) {
			if policy.RequireLandlock {
				return fmt.Errorf("%w: %v", ErrLandlockUnavailable, errno)
			}
			return nil
		}
		return fmt.Errorf("confinement: landlock_create_ruleset: %w", errno)
	}
	defer syscall.Close(int(rulesetFD))

	for _, p := range policy.ReadOnlyPaths {
		cleaned := filepath.Clean(p)
		if cleaned == "/" || cleaned == "." || !filepath.IsAbs(cleaned) {
			return fmt.Errorf("confinement: invalid read-only path %q", p)
		}
		f, err := os.OpenFile(cleaned, syscall.O_RDONLY|syscall.O_CLOEXEC, 0)
		if err != nil {
			return fmt.Errorf("confinement: open read-only path %q: %w", cleaned, err)
		}
		info, statErr := f.Stat()
		if statErr != nil {
			_ = f.Close()
			return fmt.Errorf("confinement: stat read-only path %q: %w", cleaned, statErr)
		}
		allowed := landlockAccessFSFileReadOnly
		if info.IsDir() {
			allowed = landlockAccessFSDirReadOnly
		}
		rule := landlockPathBeneathAttr{
			AllowedAccess: allowed,
			ParentFD:      int32(f.Fd()),
		}
		_, _, addErr := syscall.Syscall6(
			sysLandlockAddRule,
			rulesetFD,
			landlockRulePathBeneath,
			uintptr(unsafe.Pointer(&rule)),
			0, 0, 0,
		)
		_ = f.Close()
		if addErr != 0 {
			return fmt.Errorf("confinement: landlock_add_rule(%q): %w", cleaned, addErr)
		}
	}

	if restrictErr := allThreadsOrCurrentSyscall(sysLandlockRestrictSelf, rulesetFD, 0, 0, 0, 0, 0); restrictErr != 0 {
		return fmt.Errorf("confinement: landlock_restrict_self: %w", restrictErr)
	}
	return nil
}

// ProcessHardeningState returns (dumpable, noNewPrivs) for verification in tests.
func ProcessHardeningState() (int, int, error) {
	d, _, errno := syscall.RawSyscall6(syscall.SYS_PRCTL, prGetDumpable, 0, 0, 0, 0, 0)
	if errno != 0 {
		return 0, 0, errno
	}
	n, _, errno := syscall.RawSyscall6(syscall.SYS_PRCTL, prGetNoNewPrivs, 0, 0, 0, 0, 0)
	if errno != 0 {
		return 0, 0, errno
	}
	return int(d), int(n), nil
}
