# shellcheck shell=bash
# Malibu TEE staging pre-launch script (deploy/tee/README.md).
#
# Deployed with `phala deploy --pre-launch-script pre-launch.sh`; the text is
# stored as app-compose.json `pre_launch_script`, so it is part of the measured
# compose_hash. dstack sources it with bash in /dstack before
# `docker compose up`; `exit 1` here stops the launch.
#
# It installs security/confinement/gateway-tee.seccomp.json, embedded below
# byte for byte, at the fixed path that docker-compose.staging.yaml references
# with `security_opt: seccomp:...`, and fails closed at every step unless the
# installed file hashes to the repo profile's sha256 (also
# TEE_ROUTER_CONFINEMENT_HASH). scripts/check_tee_compose.py requires this
# file to equal its canonical text with the profile and hash derived from the
# repo profile.
#
# This replaces the Phala Cloud default pre-launch script (registry login and
# cleanup helpers). The images are public on GHCR except the prod attested
# tee-router image (deploy/tee/README.md "Attested upstream"); the block
# before the final unset logs in to ghcr.io for it.
malibu_fail() {
  echo "malibu pre-launch: FAILED: $*; refusing to start containers" >&2
  exit 1
}
malibu_dir=/dstack/malibu-confinement
malibu_profile="$malibu_dir/gateway-tee.seccomp.json"
malibu_want=c01ac14c46d0058f8e4dfedd410f307f70db977216c51ec5fd372205103648ce
mkdir -p "$malibu_dir" || malibu_fail "mkdir $malibu_dir"
malibu_tmp="$(mktemp "$malibu_dir/.gateway-tee.seccomp.json.XXXXXX")" || malibu_fail "mktemp in $malibu_dir"
cat >"$malibu_tmp" <<'MALIBU_SECCOMP_PROFILE_EOF' || malibu_fail "write $malibu_tmp"
{
  "defaultAction": "SCMP_ACT_ERRNO",
  "defaultErrnoRet": 1,
  "archMap": [
    {
      "architecture": "SCMP_ARCH_X86_64",
      "subArchitectures": ["SCMP_ARCH_X86", "SCMP_ARCH_X32"]
    },
    {
      "architecture": "SCMP_ARCH_AARCH64",
      "subArchitectures": ["SCMP_ARCH_ARM"]
    }
  ],
  "syscalls": [
    {
      "names": [
        "accept",
        "accept4",
        "access",
        "arch_prctl",
        "bind",
        "brk",
        "clock_getres",
        "clock_gettime",
        "clock_nanosleep",
        "close",
        "close_range",
        "connect",
        "dup",
        "dup2",
        "dup3",
        "epoll_create",
        "epoll_create1",
        "epoll_ctl",
        "epoll_pwait",
        "epoll_pwait2",
        "epoll_wait",
        "eventfd",
        "eventfd2",
        "execve",
        "exit",
        "exit_group",
        "faccessat",
        "faccessat2",
        "fadvise64",
        "fchdir",
        "fcntl",
        "flock",
        "fstat",
        "fstatfs",
        "futex",
        "getdents",
        "getdents64",
        "getegid",
        "geteuid",
        "getgid",
        "getgroups",
        "getpeername",
        "getpgid",
        "getpgrp",
        "getpid",
        "getppid",
        "getrandom",
        "getrlimit",
        "getsockname",
        "getsockopt",
        "gettid",
        "gettimeofday",
        "getuid",
        "ioctl",
        "landlock_add_rule",
        "landlock_create_ruleset",
        "landlock_restrict_self",
        "listen",
        "lseek",
        "madvise",
        "membarrier",
        "mincore",
        "mlock",
        "mmap",
        "mprotect",
        "munlock",
        "munmap",
        "nanosleep",
        "newfstatat",
        "openat",
        "pipe",
        "pipe2",
        "poll",
        "ppoll",
        "prctl",
        "pread64",
        "preadv",
        "prlimit64",
        "pselect6",
        "read",
        "readlink",
        "readlinkat",
        "readv",
        "recvfrom",
        "recvmmsg",
        "recvmsg",
        "restart_syscall",
        "rseq",
        "rt_sigaction",
        "rt_sigprocmask",
        "rt_sigreturn",
        "rt_sigsuspend",
        "sched_getaffinity",
        "sched_yield",
        "seccomp",
        "select",
        "sendmmsg",
        "sendmsg",
        "sendto",
        "set_robust_list",
        "set_tid_address",
        "setsockopt",
        "shutdown",
        "sigaltstack",
        "socket",
        "socketpair",
        "stat",
        "statfs",
        "statx",
        "sysinfo",
        "tgkill",
        "time",
        "tkill",
        "uname",
        "wait4",
        "waitid",
        "write",
        "writev"
      ],
      "action": "SCMP_ACT_ALLOW"
    },
    {
      "names": ["clone"],
      "action": "SCMP_ACT_ALLOW",
      "comment": "Threads only: deny CLONE_NEWNS|NEWUTS|NEWIPC|NEWUSER|NEWPID|NEWNET|NEWCGROUP (mask 0x7E020000), as Docker's default profile does. Go creates threads with CLONE_VM|FS|FILES|SIGHAND|SYSVSEM|THREAD.",
      "args": [
        {
          "index": 0,
          "value": 2114060288,
          "valueTwo": 0,
          "op": "SCMP_CMP_MASKED_EQ"
        }
      ]
    },
    {
      "names": ["clone3"],
      "action": "SCMP_ACT_ERRNO",
      "errnoRet": 38,
      "comment": "ENOSYS: clone3 flags live in a struct seccomp cannot inspect; callers fall back to clone."
    }
  ]
}
MALIBU_SECCOMP_PROFILE_EOF
malibu_sum="$(sha256sum "$malibu_tmp")" || malibu_fail "sha256sum $malibu_tmp"
if [ "${malibu_sum%% *}" != "$malibu_want" ]; then
  rm -f "$malibu_tmp"
  malibu_fail "written profile sha256 ${malibu_sum%% *} != $malibu_want"
fi
chmod 0444 "$malibu_tmp" || malibu_fail "chmod $malibu_tmp"
mv -f "$malibu_tmp" "$malibu_profile" || malibu_fail "mv to $malibu_profile"
malibu_sum="$(sha256sum "$malibu_profile")" || malibu_fail "sha256sum $malibu_profile"
if [ "${malibu_sum%% *}" != "$malibu_want" ]; then
  malibu_fail "installed profile sha256 ${malibu_sum%% *} != $malibu_want"
fi
echo "malibu pre-launch: installed $malibu_profile ($malibu_want)"
set +x
if [ -n "${DSTACK_DOCKER_REGISTRY:-}${DSTACK_DOCKER_USERNAME:-}${DSTACK_DOCKER_PASSWORD:-}" ]; then
  if [ "${DSTACK_DOCKER_REGISTRY:-}" != ghcr.io ] || [ -z "${DSTACK_DOCKER_USERNAME:-}" ] || [ -z "${DSTACK_DOCKER_PASSWORD:-}" ]; then
    malibu_fail "registry login needs DSTACK_DOCKER_REGISTRY=ghcr.io, DSTACK_DOCKER_USERNAME and DSTACK_DOCKER_PASSWORD"
  fi
  # The dstack 0.6 rootfs is read-only, so docker login cannot create
  # /root/.docker; keep its config on tmpfs, use it for the pull below, then
  # remove it so the token is not left behind for the containers.
  malibu_docker_config=/tmp/.malibu-docker
  mkdir -p "$malibu_docker_config" || malibu_fail "mkdir $malibu_docker_config"
  chmod 0700 "$malibu_docker_config" || malibu_fail "chmod $malibu_docker_config"
  if printf '%s' "$DSTACK_DOCKER_PASSWORD" | DOCKER_CONFIG="$malibu_docker_config" docker login --username "$DSTACK_DOCKER_USERNAME" --password-stdin ghcr.io >/dev/null; then
    echo "malibu pre-launch: logged in to ghcr.io"
    if DOCKER_CONFIG="$malibu_docker_config" docker compose -f /dstack/docker-compose.yaml pull --quiet; then
      echo "malibu pre-launch: pulled the compose images"
    else
      echo "malibu pre-launch: WARNING: docker compose pull failed; only an image already on this CVM can start" >&2
    fi
  else
    echo "malibu pre-launch: WARNING: docker login ghcr.io failed; only an image already on this CVM can start" >&2
  fi
  DOCKER_CONFIG="$malibu_docker_config" docker logout ghcr.io >/dev/null 2>&1 || true
  rm -rf "$malibu_docker_config"
fi
unset DSTACK_DOCKER_REGISTRY DSTACK_DOCKER_USERNAME DSTACK_DOCKER_PASSWORD malibu_docker_config
unset -f malibu_fail
unset malibu_dir malibu_profile malibu_want malibu_tmp malibu_sum
