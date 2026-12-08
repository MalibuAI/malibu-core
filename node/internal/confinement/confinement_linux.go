//go:build linux

package confinement

import (
	"errors"
	"fmt"
	"os"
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

	landlockRulePathBeneath = 1

	// Landlock ABI v1 filesystem access rights.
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

	landlockAccessFSReadOnly = landlockAccessFSReadFile | landlockAccessFSReadDir | landlockAccessFSExecute
)

type landlockRulesetAttr struct {
	HandledAccessFS uint64
}

type landlockPathBeneathAttr struct {
	AllowedAccess uint64
	ParentFD      int32
	_             int32
}

// Enforce applies Linux Confined ZDR hardening to the current process:
//  1. PR_SET_DUMPABLE = 0 (blocks ptrace attach and core dumps of RAM plaintext)
//  2. PR_SET_NO_NEW_PRIVS = 1 (required for unprivileged Landlock & seccomp)
//  3. Landlock LSM ABI v1 ruleset granting ONLY read-only access to policy.ReadOnlyPaths
//     and denying all persistent filesystem writes/creates/deletes.
func Enforce(policy Policy) error {
	if _, _, errno := syscall.RawSyscall6(syscall.SYS_PRCTL, prSetDumpable, 0, 0, 0, 0, 0); errno != 0 {
		return fmt.Errorf("confinement: prctl(PR_SET_DUMPABLE, 0): %w", errno)
	}
	if _, _, errno := syscall.RawSyscall6(syscall.SYS_PRCTL, prSetNoNewPrivs, 1, 0, 0, 0, 0); errno != 0 {
		return fmt.Errorf("confinement: prctl(PR_SET_NO_NEW_PRIVS, 1): %w", errno)
	}

	attr := landlockRulesetAttr{HandledAccessFS: landlockAccessFSAllV1}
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
		f, err := os.OpenFile(p, syscall.O_RDONLY|syscall.O_CLOEXEC, 0)
		if err != nil {
			return fmt.Errorf("confinement: open read-only path %q: %w", p, err)
		}
		info, statErr := f.Stat()
		if statErr != nil {
			_ = f.Close()
			return fmt.Errorf("confinement: stat read-only path %q: %w", p, statErr)
		}
		allowed := landlockAccessFSReadFile | landlockAccessFSExecute
		if info.IsDir() {
			allowed = landlockAccessFSReadOnly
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
			return fmt.Errorf("confinement: landlock_add_rule(%q): %w", p, addErr)
		}
	}

	if _, _, restrictErr := syscall.Syscall(sysLandlockRestrictSelf, rulesetFD, 0, 0); restrictErr != 0 {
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
