#!/usr/bin/env python3
"""Is a coordinator release already installed and running on this host?

This is the single owner of the no-op decision in deploy-pearl-coordinator.sh.
The deploy runs it twice as root: once while inspecting the host (advisory,
with --probe-lock so a deploy still in flight is never reported as done), and
again inside the rollout after both deploy locks are held (authoritative).

`check` prints one JSON object: {"live": bool, "reasons": [...], "held_timers": [...]}.
"live" is true only when every installed artifact, the running process, its
listeners and the durable release record match the release. /healthz and the
billing.routed_rate_card rows are checked by the caller.

`sha256 PATH` prints the SHA-256 of PATH if it is a safely installed file
(see safe_sha256), or an empty line.
"""

from __future__ import annotations

import argparse
import fcntl
import hashlib
import json
import os
import re
import stat
import subprocess
import sys

UNIT = "macprovider-coordinator.service"
PORTS = (8443, 8444)
SIDECAR_RE = re.compile(r"^stats-[a-z0-9-]+$")
SHA_RE = re.compile(r"^[0-9a-f]{64}$")
OPEN_FLAGS = os.O_RDONLY | os.O_NONBLOCK | getattr(os, "O_NOCTTY", 0)


def _hash_fd(fd: int) -> str:
    h = hashlib.sha256()
    while True:
        chunk = os.read(fd, 8 << 20)
        if not chunk:
            break
        h.update(chunk)
    return h.hexdigest()


def safe_dir(path: str, owner_uid: int) -> bool:
    """A real directory (not a symlink) owned by owner_uid, not group/other writable."""
    try:
        meta = os.lstat(path)
    except OSError:
        return False
    return stat.S_ISDIR(meta.st_mode) and meta.st_uid == owner_uid and not meta.st_mode & 0o022


def safe_sha256(path: str, owner_uid: int) -> str | None:
    """SHA-256 of a regular, single-link file owned by owner_uid that only its
    owner can write, opened without following a symlink and without blocking
    on a FIFO or device. None for anything else, so it never matches."""
    try:
        fd = os.open(path, OPEN_FLAGS | os.O_NOFOLLOW)
    except OSError:
        return None
    try:
        meta = os.fstat(fd)
        if (
            not stat.S_ISREG(meta.st_mode)
            or meta.st_uid != owner_uid
            or meta.st_mode & 0o022
            or meta.st_nlink != 1
        ):
            return None
        return _hash_fd(fd)
    finally:
        os.close(fd)


def systemctl_show(prop: str) -> str:
    try:
        proc = subprocess.run(
            ["systemctl", "show", "-p", prop, "--value", UNIT],
            capture_output=True,
            text=True,
            timeout=15,
            check=False,
        )
    except (OSError, subprocess.SubprocessError):
        return ""
    return proc.stdout.strip() if proc.returncode == 0 else ""


def running_exe_reason(proc_root: str, pid: int, install_path: str, want_sha: str) -> str | None:
    exe = os.path.join(proc_root, str(pid), "exe")
    try:
        target = os.readlink(exe)
    except OSError as exc:
        return f"cannot read the running coordinator executable: {exc.strerror}"
    if target != install_path:
        # A replaced binary reads as "<path> (deleted)".
        return f"running coordinator executable is {target!r}, not {install_path}"
    try:
        fd = os.open(exe, OPEN_FLAGS)
    except OSError as exc:
        return f"cannot open the running coordinator executable: {exc.strerror}"
    try:
        if not stat.S_ISREG(os.fstat(fd).st_mode):
            return "running coordinator executable is not a regular file"
        if _hash_fd(fd) != want_sha:
            return "running coordinator process is not the release binary"
    finally:
        os.close(fd)
    return None


def listener_reasons(pid: int) -> list[str]:
    try:
        proc = subprocess.run(
            ["ss", "-Htlnp"], capture_output=True, text=True, timeout=15, check=False
        )
    except (OSError, subprocess.SubprocessError) as exc:
        return [f"cannot list listening sockets: {exc}"]
    if proc.returncode != 0:
        return ["cannot list listening sockets"]
    owners: dict[int, set[str]] = {port: set() for port in PORTS}
    for line in proc.stdout.splitlines():
        fields = line.split()
        # With -H every line is one socket. Anything else (for example a
        # process name containing a newline) makes the output untrustworthy.
        if len(fields) < 4 or ":" not in fields[3]:
            return ["cannot parse the listening socket list"]
        port_text = fields[3].rsplit(":", 1)[1]
        if not port_text.isdigit() or int(port_text) not in owners:
            continue
        pids = re.findall(r"pid=(\d+)", line)
        owners[int(port_text)].update(pids or ["unknown"])
    reasons = []
    for port in PORTS:
        if owners[port] != {str(pid)}:
            found = ", ".join(sorted(owners[port])) or "nothing"
            reasons.append(f"port {port} is served by {found}, not coordinator pid {pid}")
    return reasons


def record_reason(state_dir: str, owner_uid: int, args: argparse.Namespace) -> str | None:
    # The rollout records a release only where the state directory exists.
    if not os.path.lexists(state_dir):
        return None
    path = os.path.join(state_dir, "coordinator-only-release.json")
    try:
        fd = os.open(path, OPEN_FLAGS | os.O_NOFOLLOW)
    except OSError:
        return "no coordinator-only release record"
    try:
        meta = os.fstat(fd)
        if not stat.S_ISREG(meta.st_mode) or meta.st_uid != owner_uid or meta.st_mode & 0o022:
            return "unsafe coordinator-only release record"
        raw = b""
        while True:
            chunk = os.read(fd, 1 << 16)
            if not chunk or len(raw) > 1 << 20:
                break
            raw += chunk
    finally:
        os.close(fd)
    try:
        doc = json.loads(raw.decode("utf-8"))
    except (UnicodeDecodeError, json.JSONDecodeError):
        return "unreadable coordinator-only release record"
    want = {
        "tag": args.tag,
        "commit": args.commit,
        "coordinator_sha256": args.coordinator_sha256,
        "coordinator_cli_sha256": args.cli_sha256,
    }
    if not isinstance(doc, dict) or any(doc.get(k) != v for k, v in want.items()):
        return "coordinator-only release record names a different release"
    return None


def lock_busy(path: str) -> bool:
    try:
        fd = os.open(path, OPEN_FLAGS | os.O_NOFOLLOW)
    except FileNotFoundError:
        return False
    except OSError:
        return True
    try:
        fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
    except OSError:
        return True
    else:
        fcntl.flock(fd, fcntl.LOCK_UN)
        return False
    finally:
        os.close(fd)


def cmd_check(args: argparse.Namespace) -> int:
    uid = args.owner_uid
    reasons: list[str] = []

    for path in args.probe_lock:
        if lock_busy(path):
            reasons.append(f"deploy lock {path} is held by another run")

    install_dir = args.install_dir
    coord_path = os.path.join(install_dir, "coordinator")
    if not safe_dir(install_dir, uid):
        reasons.append(f"{install_dir} is not a safe directory")
    if safe_sha256(coord_path, uid) != args.coordinator_sha256:
        reasons.append("installed coordinator differs from the release")
    if safe_sha256(os.path.join(install_dir, "coordinator-cli"), uid) != args.cli_sha256:
        reasons.append("installed coordinator-cli differs from the release")

    # The rollout installs sidecars only where the stats directory exists.
    held_timers = []
    sidecars = [spec.split(":", 1) for spec in args.sidecar]
    if os.path.lexists(args.stats_dir):
        if not safe_dir(args.stats_dir, uid):
            reasons.append(f"{args.stats_dir} is not a safe directory")
        else:
            for name, want in sidecars:
                if safe_sha256(os.path.join(args.stats_dir, name), uid) != want:
                    reasons.append(f"installed {name} differs from the release")
    for name, _ in sidecars:
        try:
            enabled = subprocess.run(
                ["systemctl", "is-enabled", f"{name}.timer"],
                capture_output=True, text=True, timeout=15, check=False,
            ).stdout.strip()
        except (OSError, subprocess.SubprocessError):
            enabled = ""
        if enabled == "disabled":
            held_timers.append(f"{name}.timer")

    active, sub, main_pid = (systemctl_show(p) for p in ("ActiveState", "SubState", "MainPID"))
    if active != "active" or sub != "running" or not re.fullmatch(r"[1-9][0-9]*", main_pid):
        reasons.append(f"{UNIT} is {active or 'unknown'}/{sub or 'unknown'} (MainPID {main_pid or 'unknown'})")
    else:
        pid = int(main_pid)
        reason = running_exe_reason(args.proc_root, pid, coord_path, args.coordinator_sha256)
        if reason:
            reasons.append(reason)
        reasons.extend(listener_reasons(pid))

    reason = record_reason(args.state_dir, uid, args)
    if reason:
        reasons.append(reason)

    print(json.dumps({"live": not reasons, "reasons": reasons, "held_timers": held_timers}, sort_keys=True))
    return 0


def cmd_sha256(args: argparse.Namespace) -> int:
    print(safe_sha256(args.path, args.owner_uid) or "")
    return 0


def _sha(value: str) -> str:
    if not SHA_RE.fullmatch(value):
        raise argparse.ArgumentTypeError("expected a lowercase 64-hex SHA-256")
    return value


def _sidecar(value: str) -> str:
    name, _, sha = value.partition(":")
    if not SIDECAR_RE.fullmatch(name) or not SHA_RE.fullmatch(sha):
        raise argparse.ArgumentTypeError("expected stats-NAME:SHA256")
    return value


def main(argv: list[str]) -> int:
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    sub = parser.add_subparsers(dest="cmd", required=True)

    check = sub.add_parser("check")
    check.add_argument("--install-dir", required=True)
    check.add_argument("--stats-dir", required=True)
    check.add_argument("--state-dir", required=True)
    check.add_argument("--proc-root", required=True)
    check.add_argument("--owner-uid", type=int, required=True)
    check.add_argument("--tag", required=True)
    check.add_argument("--commit", required=True)
    check.add_argument("--coordinator-sha256", type=_sha, required=True)
    check.add_argument("--cli-sha256", type=_sha, required=True)
    check.add_argument("--sidecar", type=_sidecar, action="append", default=[])
    check.add_argument("--probe-lock", action="append", default=[])
    check.set_defaults(func=cmd_check)

    sha = sub.add_parser("sha256")
    sha.add_argument("--owner-uid", type=int, required=True)
    sha.add_argument("path")
    sha.set_defaults(func=cmd_sha256)

    args = parser.parse_args(argv)
    return args.func(args)


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
