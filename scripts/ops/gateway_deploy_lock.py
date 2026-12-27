#!/usr/bin/env python3
"""Machine-wide lock helper for scripts/ops/gateway-roll.sh (stdlib-only).

Provides a two-layer lock using only Python's standard library (macOS + Linux,
without relying on /usr/bin/flock):
  1. Session lease (<lock_file>.lease.json): advisory multi-step ownership
     across separate gateway-roll.sh invocations with a bounded TTL.
  2. Active process lock (fcntl.flock LOCK_EX on <lock_file>): prevents
     concurrent mutating gateway-roll.sh processes even for the same owner.

Timeouts or operator kills should signal the entire process group rather than
only the wrapper PID. Never prints secrets, tokens, environment values, or
internal lock nonces.
"""
from __future__ import annotations

import argparse
import datetime as dt
import errno
import fcntl
import hmac
import json
import os
import re
import secrets
import signal
import socket
import stat
import subprocess
import sys
from typing import Any, Dict, List, Optional, Tuple

DEFAULT_TTL = 1800
MIN_TTL = 60
MAX_TTL = 7200
MAX_OWNER_LEN = 128
MAX_REASON_LEN = 256
MAX_MODE_LEN = 64
MAX_FILE_BYTES = 65536
LEASE_VERSION = 1

LOCK_ENV_VAR = "MALIBU_GATEWAY_DEPLOY_LOCK"
OWNER_ENV_VAR = "MALIBU_GATEWAY_LOCK_OWNER"
CONV_ENV_VAR = "ANTIGRAVITY_CONVERSATION_ID"
NONCE_ENV_VAR = "_MALIBU_LOCK_NONCE"

_SECRET_ENV_VARS = (
    "GATEWAY_OPERATOR_KEY",
    "GATEWAY_REPLICATION_KEY",
    "GATEWAY_ADMIN_READ_KEY",
    "GATEWAY_ADMIN_KEY",
    "COORDINATOR_OPERATOR_KEY",
    "PHALA_CLOUD_API_KEY",
)

_PUBLIC_PROC_FIELDS = (
    "wrapper_pid",
    "child_pid",
    "owner",
    "mode",
    "host",
    "started_at",
)

_OWNER_RE = re.compile(r"\A[!-~]{1,128}\Z")
_MODE_RE = re.compile(r"\A[A-Za-z0-9._-]{1,64}\Z")
_TTL_RE = re.compile(r"\A[0-9]{1,5}\Z")

_FORWARDED_SIGNALS = tuple(
    sig
    for sig in (
        signal.SIGINT,
        signal.SIGTERM,
        signal.SIGHUP,
        getattr(signal, "SIGQUIT", None),
        getattr(signal, "SIGUSR1", None),
        getattr(signal, "SIGUSR2", None),
        getattr(signal, "SIGXCPU", None),
        getattr(signal, "SIGXFSZ", None),
    )
    if sig is not None
)

_EXEC_WAIT_SCRIPT = (
    "import os, sys\n"
    "fd = int(sys.argv[1])\n"
    "try:\n"
    "    data = os.read(fd, 1)\n"
    "finally:\n"
    "    os.close(fd)\n"
    "if data != b'1':\n"
    "    sys.exit(1)\n"
    "cmd = sys.argv[2:]\n"
    "try:\n"
    "    os.execvp(cmd[0], cmd)\n"
    "except OSError as exc:\n"
    "    sys.stderr.write(f'[gateway-lock] ERROR: failed to execute {cmd[0]}: {exc.strerror or type(exc).__name__}\\n')\n"
    "    sys.exit(127 if exc.errno == 2 else 126)\n"
)


class LockError(Exception):
    """Fail-closed error reported cleanly to stderr."""


def _utc_now() -> dt.datetime:
    return dt.datetime.now(dt.timezone.utc).replace(microsecond=0)


def _format_iso_utc(ts: dt.datetime) -> str:
    return ts.astimezone(dt.timezone.utc).isoformat(timespec="seconds").replace("+00:00", "Z")


def _parse_iso_utc(raw: Any) -> Optional[dt.datetime]:
    if not isinstance(raw, str) or not raw:
        return None
    text = raw[:-1] + "+00:00" if raw.endswith("Z") else raw
    try:
        parsed = dt.datetime.fromisoformat(text)
        if parsed.tzinfo is None:
            return None
        return parsed.astimezone(dt.timezone.utc)
    except (ValueError, OverflowError):
        return None


def _hostname() -> str:
    raw = socket.gethostname() or "unknown"
    cleaned = "".join(ch if 0x21 <= ord(ch) <= 0x7E else "_" for ch in raw)
    return cleaned[:64] or "unknown"


def _has_control_chars(value: str) -> bool:
    return any(ord(ch) < 0x20 or ord(ch) == 0x7F for ch in value)


def _sanitize_text(raw: Any, max_len: int = 128) -> str:
    text = str(raw)
    cleaned = "".join(ch if ch.isprintable() else "?" for ch in text)
    return cleaned[:max_len]


def _validate_path(raw: str, label: str = "lock file path") -> str:
    if not raw:
        raise LockError(f"{label} must not be empty")
    if _has_control_chars(raw) or "\x00" in raw:
        raise LockError(f"{label} must not contain control or NUL characters")
    if raw.startswith("-"):
        raise LockError(f"{label} must not start with '-'")
    if not os.path.isabs(raw):
        raise LockError(f"{label} must be an absolute path")
    if raw.endswith(os.sep):
        raise LockError(f"{label} must not be a directory path")
    base = os.path.basename(raw)
    if base in ("", ".", ".."):
        raise LockError(f"{label} must name a regular file")
    return os.path.normpath(raw)


def resolve_lock_path(arg_path: Optional[str]) -> str:
    if arg_path is not None:
        return _validate_path(arg_path, "--lock-file")
    env_path = os.environ.get(LOCK_ENV_VAR)
    if env_path is not None:
        return _validate_path(env_path, LOCK_ENV_VAR)
    xdg = os.environ.get("XDG_STATE_HOME", "")
    # Per XDG Base Directory spec, relative XDG_STATE_HOME values must be ignored.
    if xdg and os.path.isabs(xdg) and not _has_control_chars(xdg) and "\x00" not in xdg and not xdg.startswith("-"):
        trimmed = xdg.rstrip(os.sep)
        if trimmed:
            state_root = os.path.normpath(trimmed)
        else:
            raise LockError("XDG_STATE_HOME must not be the filesystem root")
    else:
        home = os.environ.get("HOME", "")
        if not home:
            raise LockError("cannot determine default lock path: neither absolute XDG_STATE_HOME nor HOME is set")
        if _has_control_chars(home) or "\x00" in home or home.startswith("-") or not os.path.isabs(home):
            raise LockError("HOME must be an absolute path without disallowed characters")
        state_root = os.path.join(os.path.normpath(home), ".local", "state")
    return _validate_path(os.path.join(state_root, "malibu", "gateway-deploy.lock"), "default lock file path")


def lease_path_for(lock_path: str) -> str:
    return f"{lock_path}.lease.json"


def resolve_owner(arg_owner: Optional[str]) -> str:
    if arg_owner is not None:
        if not _OWNER_RE.fullmatch(arg_owner):
            raise LockError("--lock-owner must be 1..128 printable ASCII characters without whitespace or control characters")
        return arg_owner
    env_owner = os.environ.get(OWNER_ENV_VAR, "")
    if env_owner:
        if not _OWNER_RE.fullmatch(env_owner):
            raise LockError(f"{OWNER_ENV_VAR} must be 1..128 printable ASCII characters without whitespace or control characters")
        return env_owner
    conv_id = os.environ.get(CONV_ENV_VAR, "")
    if conv_id:
        if not _OWNER_RE.fullmatch(conv_id):
            raise LockError(f"{CONV_ENV_VAR} must be 1..128 printable ASCII characters without whitespace or control characters")
        return conv_id
    user = os.environ.get("USER") or "unknown"
    candidate = f"{user}@{_hostname()}"
    cleaned = "".join(ch if 0x21 <= ord(ch) <= 0x7E else "_" for ch in candidate)[:MAX_OWNER_LEN]
    return cleaned or "unknown@unknown"


def validate_ttl(raw: Any) -> int:
    if isinstance(raw, bool):
        raise LockError(f"--lock-ttl must be an integer between {MIN_TTL} and {MAX_TTL}")
    if isinstance(raw, str):
        if not _TTL_RE.fullmatch(raw):
            raise LockError(f"--lock-ttl must be an integer between {MIN_TTL} and {MAX_TTL}")
        val = int(raw)
    elif isinstance(raw, int):
        val = raw
    else:
        raise LockError(f"--lock-ttl must be an integer between {MIN_TTL} and {MAX_TTL}")
    if val < MIN_TTL or val > MAX_TTL:
        raise LockError(f"--lock-ttl must be an integer between {MIN_TTL} and {MAX_TTL}")
    return val


def validate_reason(raw: Optional[str]) -> str:
    if raw is None:
        return ""
    if len(raw) > MAX_REASON_LEN:
        raise LockError(f"--lock-reason must be at most {MAX_REASON_LEN} characters")
    if any(not ch.isprintable() for ch in raw):
        raise LockError("--lock-reason must contain only printable characters (no control characters)")
    return raw


def validate_mode(raw: Optional[str]) -> str:
    if raw is None:
        return "unknown"
    if not _MODE_RE.fullmatch(raw):
        raise LockError("--mode must be 1..64 characters matching [A-Za-z0-9._-]")
    return raw


def _verify_parent_dir_stat(st: os.stat_result, parent: str) -> None:
    if stat.S_ISLNK(st.st_mode):
        raise LockError(f"refusing lock directory symlink: {parent}")
    if not stat.S_ISDIR(st.st_mode):
        raise LockError(f"lock parent path is not a directory: {parent}")
    if st.st_uid != os.getuid():
        raise LockError(f"refusing lock directory not owned by current user: {parent}")
    if (st.st_mode & 0o077) != 0:
        raise LockError(
            f"refusing lock directory with unsafe permissions {oct(stat.S_IMODE(st.st_mode))} (must be 0700): {parent}"
        )


def _open_parent_dir_if_exists(parent: str) -> int:
    """Open parent directory anchored via O_DIRECTORY | O_NOFOLLOW, or return -1 if missing."""
    flags = os.O_RDONLY | getattr(os, "O_DIRECTORY", 0) | getattr(os, "O_NOFOLLOW", 0)
    try:
        dir_fd = os.open(parent, flags)
    except FileNotFoundError:
        return -1
    except OSError as exc:
        if exc.errno == errno.ELOOP:
            raise LockError(f"refusing lock directory symlink: {parent}")
        if exc.errno == errno.ENOTDIR:
            raise LockError(f"lock parent path is not a directory: {parent}")
        raise LockError(f"cannot open lock directory {parent}: {exc.strerror or type(exc).__name__}")
    try:
        _verify_parent_dir_stat(os.fstat(dir_fd), parent)
    except Exception:
        os.close(dir_fd)
        raise
    return dir_fd


def _ensure_parent_dir_fd(lock_path: str) -> int:
    """Ensure lock parent directory exists (0700, owned by uid, non-symlink) and return dir_fd."""
    parent = os.path.dirname(lock_path)
    missing: List[str] = []
    cur = parent
    while True:
        try:
            # Reject symlinks on parent itself; allow pre-existing ancestor symlinks
            # (such as /tmp -> /private/tmp and /var -> /private/var on macOS).
            # Every newly created component and final parent are still checked with O_NOFOLLOW.
            st = os.lstat(cur) if cur == parent else os.stat(cur)
        except FileNotFoundError:
            missing.append(cur)
            nxt = os.path.dirname(cur)
            if nxt == cur:
                raise LockError(f"cannot create lock parent directory: {parent}")
            cur = nxt
            continue
        except OSError as exc:
            raise LockError(f"cannot inspect lock directory {cur}: {exc.strerror or type(exc).__name__}")
        if cur == parent and stat.S_ISLNK(st.st_mode):
            raise LockError(f"refusing lock directory symlink: {parent}")
        if not stat.S_ISDIR(st.st_mode):
            raise LockError(f"lock parent path is not a directory: {cur}")
        break

    dir_flags = os.O_RDONLY | getattr(os, "O_DIRECTORY", 0) | getattr(os, "O_NOFOLLOW", 0)
    for path in reversed(missing):
        created = False
        try:
            os.mkdir(path, 0o700)
            created = True
        except FileExistsError:
            pass
        except OSError as exc:
            raise LockError(f"cannot create lock directory {path}: {exc.strerror or type(exc).__name__}")
        try:
            dfd = os.open(path, dir_flags)
        except OSError as exc:
            if exc.errno == errno.ELOOP:
                raise LockError(f"refusing lock directory symlink: {path}")
            raise LockError(f"cannot open lock directory {path}: {exc.strerror or type(exc).__name__}")
        try:
            st = os.fstat(dfd)
            if not stat.S_ISDIR(st.st_mode):
                raise LockError(f"refusing unsafe lock directory: {path}")
            if st.st_uid != os.getuid():
                raise LockError(f"lock directory not owned by current user: {path}")
            if (st.st_mode & 0o077) != 0:
                if created:
                    os.fchmod(dfd, 0o700)
                else:
                    raise LockError(
                        f"refusing lock directory with unsafe permissions {oct(stat.S_IMODE(st.st_mode))} (must be 0700): {path}"
                    )
        except OSError as exc:
            os.close(dfd)
            raise LockError(f"cannot secure lock directory {path}: {exc.strerror or type(exc).__name__}")
        except Exception:
            os.close(dfd)
            raise
        os.close(dfd)

    dir_fd = _open_parent_dir_if_exists(parent)
    if dir_fd < 0:
        raise LockError(f"lock parent directory disappeared: {parent}")
    return dir_fd


def _fsync_dir_fd(dir_fd: int) -> None:
    try:
        os.fsync(dir_fd)
    except OSError as exc:
        if exc.errno not in (errno.EINVAL, errno.EBADF, errno.EROFS):
            raise LockError(f"cannot sync lock directory: {exc.strerror or type(exc).__name__}")


def _verify_regular_file_stat(st: os.stat_result, path: str, label: str) -> None:
    if not stat.S_ISREG(st.st_mode):
        raise LockError(f"refusing non-regular {label}: {path}")
    if st.st_nlink != 1:
        raise LockError(f"refusing {label} with hardlink count {st.st_nlink}: {path}")
    if st.st_uid != os.getuid():
        raise LockError(f"refusing {label} not owned by current user: {path}")
    if (st.st_mode & 0o077) != 0:
        raise LockError(f"refusing {label} with unsafe permissions {oct(stat.S_IMODE(st.st_mode))} (must be 0600): {path}")


def _open_safe_file(dir_fd: int, name: str, display_path: str, flags: int, label: str, mode: int = 0o600) -> int:
    open_flags = flags | getattr(os, "O_NOFOLLOW", 0) | getattr(os, "O_NONBLOCK", 0)
    try:
        fd = os.open(name, open_flags, mode, dir_fd=dir_fd)
    except OSError as exc:
        if exc.errno == errno.ELOOP:
            raise LockError(f"refusing symlink {label}: {display_path}")
        if exc.errno == errno.ENOENT:
            raise
        raise LockError(f"cannot open {label} {display_path}: {exc.strerror or type(exc).__name__}")
    try:
        st = os.fstat(fd)
        _verify_regular_file_stat(st, display_path, label)
    except OSError as exc:
        os.close(fd)
        raise LockError(f"cannot stat {label} {display_path}: {exc.strerror or type(exc).__name__}")
    except Exception:
        os.close(fd)
        raise
    return fd


def _check_fd_matches_path(fd: int, dir_fd: int, name: str, display_path: str, label: str) -> None:
    try:
        path_st = os.lstat(name, dir_fd=dir_fd)
        fd_st = os.fstat(fd)
    except OSError as exc:
        raise LockError(f"cannot verify {label} path {display_path}: {exc.strerror or type(exc).__name__}")
    if stat.S_ISLNK(path_st.st_mode):
        raise LockError(f"refusing symlink {label}: {display_path}")
    if path_st.st_dev != fd_st.st_dev or path_st.st_ino != fd_st.st_ino:
        raise LockError(f"{label} was replaced concurrently: {display_path}")


def _read_bounded_fd(fd: int, label: str) -> bytes:
    try:
        os.lseek(fd, 0, os.SEEK_SET)
        chunks: List[bytes] = []
        total = 0
        while True:
            chunk = os.read(fd, 8192)
            if not chunk:
                break
            total += len(chunk)
            if total > MAX_FILE_BYTES:
                raise LockError(f"{label} exceeds maximum size of {MAX_FILE_BYTES} bytes")
            chunks.append(chunk)
        return b"".join(chunks)
    except OSError as exc:
        raise LockError(f"cannot read {label}: {exc.strerror or type(exc).__name__}")


def _read_safe_json_file(dir_fd: int, name: str, display_path: str, label: str) -> Tuple[bool, Optional[Dict[str, Any]], Optional[str]]:
    """Read and parse a JSON object from a safe regular 0600 file.

    Returns (exists, data, parse_or_size_error). Raises LockError on fs safety violations.
    """
    try:
        fd = _open_safe_file(dir_fd, name, display_path, os.O_RDONLY, label)
    except FileNotFoundError:
        return False, None, None
    try:
        try:
            raw = _read_bounded_fd(fd, label)
        except LockError as exc:
            return True, None, str(exc)
    finally:
        os.close(fd)
    if not raw.strip():
        return True, None, f"{label} is empty"
    try:
        parsed = json.loads(raw.decode("utf-8"))
    except (UnicodeDecodeError, ValueError) as exc:
        return True, None, f"invalid JSON in {label}: {exc}"
    if not isinstance(parsed, dict):
        return True, None, f"{label} must contain a JSON object"
    return True, parsed, None


def _read_json_from_open_fd(fd: int, label: str) -> Tuple[Optional[Dict[str, Any]], Optional[str]]:
    try:
        raw = _read_bounded_fd(fd, label)
    except LockError as exc:
        return None, str(exc)
    if not raw.strip():
        return None, None
    try:
        parsed = json.loads(raw.decode("utf-8"))
    except (UnicodeDecodeError, ValueError):
        return None, f"invalid JSON in {label}"
    if not isinstance(parsed, dict):
        return None, f"{label} must contain a JSON object"
    return parsed, None


def _write_json_to_locked_fd(fd: int, payload: Dict[str, Any]) -> None:
    raw = (json.dumps(payload, sort_keys=True) + "\n").encode("utf-8")
    if len(raw) > MAX_FILE_BYTES:
        raise LockError("lock metadata exceeds maximum size")
    try:
        os.lseek(fd, 0, os.SEEK_SET)
        os.ftruncate(fd, 0)
        view = memoryview(raw)
        written = 0
        while written < len(raw):
            n = os.write(fd, view[written:])
            if n <= 0:
                raise LockError("short write updating lock metadata")
            written += n
        os.fsync(fd)
    except OSError as exc:
        raise LockError(f"cannot write lock metadata: {exc.strerror or type(exc).__name__}")


def _truncate_locked_fd(fd: int) -> None:
    try:
        os.lseek(fd, 0, os.SEEK_SET)
        os.ftruncate(fd, 0)
        os.fsync(fd)
    except OSError as exc:
        raise LockError(f"cannot truncate lock metadata: {exc.strerror or type(exc).__name__}")


def _atomic_write_lease(dir_fd: int, lease_name: str, display_path: str, payload: Dict[str, Any]) -> None:
    # Refuse to overwrite an existing unsafe target (symlink, hardlink, wrong mode/owner).
    try:
        existing_st = os.lstat(lease_name, dir_fd=dir_fd)
    except FileNotFoundError:
        existing_st = None
    except OSError as exc:
        raise LockError(f"cannot inspect lease file {display_path}: {exc.strerror or type(exc).__name__}")
    if existing_st is not None:
        _verify_regular_file_stat(existing_st, display_path, "lease file")

    raw = (json.dumps(payload, indent=2, sort_keys=True) + "\n").encode("utf-8")
    if len(raw) > MAX_FILE_BYTES:
        raise LockError("lease metadata exceeds maximum size")

    tmp_name = ""
    tmp_fd = -1
    open_flags = os.O_CREAT | os.O_EXCL | os.O_RDWR | getattr(os, "O_NOFOLLOW", 0)
    try:
        for _ in range(16):
            candidate = f".gateway-deploy-lease.{secrets.token_hex(8)}.tmp"
            try:
                tmp_fd = os.open(candidate, open_flags, 0o600, dir_fd=dir_fd)
                tmp_name = candidate
                break
            except FileExistsError:
                continue
        if tmp_fd < 0:
            raise LockError("could not allocate temporary lease file")

        os.fchmod(tmp_fd, 0o600)
        view = memoryview(raw)
        written = 0
        while written < len(raw):
            n = os.write(tmp_fd, view[written:])
            if n <= 0:
                raise LockError("short write creating lease file")
            written += n
        os.fsync(tmp_fd)
        os.close(tmp_fd)
        tmp_fd = -1
        os.replace(tmp_name, lease_name, src_dir_fd=dir_fd, dst_dir_fd=dir_fd)
        tmp_name = ""
        _fsync_dir_fd(dir_fd)
    except OSError as exc:
        raise LockError(f"cannot write lease file {display_path}: {exc.strerror or type(exc).__name__}")
    finally:
        if tmp_fd >= 0:
            os.close(tmp_fd)
        if tmp_name:
            try:
                os.unlink(tmp_name, dir_fd=dir_fd)
            except OSError:
                pass


def _safe_unlink_lease(dir_fd: int, lease_name: str, display_path: str) -> bool:
    try:
        st = os.lstat(lease_name, dir_fd=dir_fd)
    except FileNotFoundError:
        return False
    except OSError as exc:
        raise LockError(f"cannot inspect lease file {display_path}: {exc.strerror or type(exc).__name__}")
    _verify_regular_file_stat(st, display_path, "lease file")
    try:
        os.unlink(lease_name, dir_fd=dir_fd)
    except FileNotFoundError:
        return False
    except OSError as exc:
        raise LockError(f"cannot remove lease file {display_path}: {exc.strerror or type(exc).__name__}")
    _fsync_dir_fd(dir_fd)
    return True


def _strip_nonce(proc_meta: Optional[Dict[str, Any]]) -> Optional[Dict[str, Any]]:
    if proc_meta is None:
        return None
    return {k: proc_meta[k] for k in _PUBLIC_PROC_FIELDS if k in proc_meta}


def _evaluate_lease(data: Dict[str, Any], now: dt.datetime) -> Dict[str, Any]:
    owner = data.get("owner")
    reason = data.get("reason", "")
    acquired_at = data.get("acquired_at")
    expires_at = data.get("expires_at")
    ttl_seconds = data.get("ttl_seconds")
    host = data.get("host")
    pid = data.get("pid")

    exp_dt = _parse_iso_utc(expires_at)
    if not isinstance(owner, str) or not _OWNER_RE.fullmatch(owner) or exp_dt is None:
        return {
            "valid": False,
            "error": "lease file is missing required fields (owner/expires_at)",
            "active": True,
            "expired": False,
            "remaining_seconds": None,
        }

    remaining = int((exp_dt - now).total_seconds())
    active = remaining > 0
    return {
        "valid": True,
        "version": data.get("version"),
        "owner": owner,
        "reason": _sanitize_text(reason, MAX_REASON_LEN) if isinstance(reason, str) else "",
        "host": _sanitize_text(host, 64) if isinstance(host, str) else "",
        "pid": pid if isinstance(pid, int) and not isinstance(pid, bool) else None,
        "acquired_at": _sanitize_text(acquired_at, 64) if isinstance(acquired_at, str) else "",
        "expires_at": _format_iso_utc(exp_dt),
        "ttl_seconds": ttl_seconds if isinstance(ttl_seconds, int) and not isinstance(ttl_seconds, bool) else None,
        "active": active,
        "expired": not active,
        "remaining_seconds": max(remaining, 0),
    }


def _format_holder_details(info: Dict[str, Any]) -> str:
    parts = [f"owner={_sanitize_text(info.get('owner', '<unknown>'))!r}"]
    if info.get("reason"):
        parts.append(f"reason={_sanitize_text(info['reason'], MAX_REASON_LEN)!r}")
    if info.get("acquired_at"):
        parts.append(f"acquired_at={_sanitize_text(info['acquired_at'], 64)!r}")
    if info.get("expires_at"):
        parts.append(f"expires_at={_sanitize_text(info['expires_at'], 64)!r}")
    if info.get("remaining_seconds") is not None:
        parts.append(f"remaining_seconds={info['remaining_seconds']}")
    return ", ".join(parts)


def _format_proc_details(proc_meta: Optional[Dict[str, Any]]) -> str:
    if not proc_meta:
        return "active holder metadata unavailable"
    clean = _strip_nonce(proc_meta) or {}
    parts: List[str] = []
    for key in _PUBLIC_PROC_FIELDS:
        val = clean.get(key)
        if val is not None and val != "":
            if isinstance(val, int) and not isinstance(val, bool):
                parts.append(f"{key}={val}")
            else:
                parts.append(f"{key}={_sanitize_text(val)!r}")
    return ", ".join(parts) if parts else "active holder metadata unavailable"


def _is_blocking_error(exc: OSError) -> bool:
    return isinstance(exc, BlockingIOError) or exc.errno in (errno.EAGAIN, errno.EWOULDBLOCK)


def _try_flock_ex(fd: int) -> bool:
    try:
        fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
        return True
    except OSError as exc:
        if _is_blocking_error(exc):
            return False
        raise LockError(f"flock failed: {exc.strerror or type(exc).__name__}")


def _try_flock_sh(fd: int) -> bool:
    try:
        fcntl.flock(fd, fcntl.LOCK_SH | fcntl.LOCK_NB)
        return True
    except OSError as exc:
        if _is_blocking_error(exc):
            return False
        raise LockError(f"flock probe failed: {exc.strerror or type(exc).__name__}")


def _scrub_wrapper_secret_env() -> None:
    for name in _SECRET_ENV_VARS:
        os.environ.pop(name, None)


def _check_lease_for_owner(
    dir_fd: int,
    lease_name: str,
    lease_path: str,
    owner: str,
    force_break: bool,
    action: str,
) -> Tuple[bool, Optional[Dict[str, Any]]]:
    """Check existing lease ownership under the held lock.

    When no lease file exists, returns (False, None) so single mutating runs
    without an advisory session lease still proceed under the exclusive flock.
    Malformed/invalid lease files always fail closed unless force_break=True;
    during cmd_run, force_break warns and leaves the lease file untouched so
    repair/removal remains explicit via lock-acquire or lock-release.

    Returns (existed, evaluated_info). Raises LockError if blocked.
    """
    exists, data, parse_err = _read_safe_json_file(dir_fd, lease_name, lease_path, "lease file")
    if not exists:
        return False, None
    leave_note = (
        " (lease file left unchanged; clear or replace it with lock-release/lock-acquire --force-break-lock)"
        if action.startswith("run ")
        else ""
    )
    if parse_err or data is None:
        safe_err = _sanitize_text(parse_err or "invalid lease file", 256)
        if not force_break:
            raise LockError(
                f"gateway deploy lease file is malformed ({safe_err}); "
                "inspect it before overriding or pass --force-break-lock"
            )
        sys.stderr.write(
            f"[gateway-lock] WARNING: --force-break-lock overriding malformed lease file ({safe_err}) during {action}{leave_note}\n"
        )
        return True, None

    info = _evaluate_lease(data, _utc_now())
    if not info["valid"]:
        safe_err = _sanitize_text(info["error"], 256)
        if not force_break:
            raise LockError(
                f"gateway deploy lease file is invalid ({safe_err}); "
                "inspect it before overriding or pass --force-break-lock"
            )
        sys.stderr.write(
            f"[gateway-lock] WARNING: --force-break-lock overriding invalid lease file ({safe_err}) during {action}{leave_note}\n"
        )
        return True, info

    if info["active"] and info["owner"] != owner:
        if not force_break:
            raise LockError(
                f"gateway deploy lease is held by another owner ({_format_holder_details(info)}); "
                f"refusing {action}"
            )
        sys.stderr.write(
            f"[gateway-lock] WARNING: --force-break-lock breaking active gateway deploy lease held by "
            f"{_format_holder_details(info)} (new owner={owner}, action={action})\n"
        )
    return True, info


def _split_names(lock_path: str) -> Tuple[str, str, str]:
    lease_path = lease_path_for(lock_path)
    lock_name = os.path.basename(lock_path)
    lease_name = f"{lock_name}.lease.json"
    return lease_path, lock_name, lease_name


def cmd_acquire(args: argparse.Namespace) -> int:
    lock_path = resolve_lock_path(args.lock_file)
    lease_path, lock_name, lease_name = _split_names(lock_path)
    owner = resolve_owner(args.owner)
    ttl = validate_ttl(args.ttl)
    reason = validate_reason(args.reason)
    dir_fd = _ensure_parent_dir_fd(lock_path)
    fd = -1
    try:
        fd = _open_safe_file(dir_fd, lock_name, lock_path, os.O_CREAT | os.O_RDWR, "lock file", 0o600)
        if not _try_flock_ex(fd):
            meta, _ = _read_json_from_open_fd(fd, "lock file")
            raise LockError(f"gateway deploy lock is busy ({_format_proc_details(meta)})")
        _check_fd_matches_path(fd, dir_fd, lock_name, lock_path, "lock file")

        existed, prev_info = _check_lease_for_owner(dir_fd, lease_name, lease_path, owner, args.force_break_lock, "acquire")
        now = _utc_now()
        exp = now + dt.timedelta(seconds=ttl)
        payload = {
            "version": LEASE_VERSION,
            "owner": owner,
            "reason": reason,
            "host": _hostname(),
            "pid": os.getpid(),
            "acquired_at": _format_iso_utc(now),
            "expires_at": _format_iso_utc(exp),
            "ttl_seconds": ttl,
        }
        _atomic_write_lease(dir_fd, lease_name, lease_path, payload)
        renewed = bool(existed and prev_info and prev_info.get("valid") and prev_info.get("active") and prev_info.get("owner") == owner)
        verb = "renewed" if renewed else "acquired"
        print(
            f"[gateway-lock] {verb} lease: owner={owner}, expires_at={payload['expires_at']}, ttl_seconds={ttl}"
            + (f", reason={reason!r}" if reason else "")
        )
        return 0
    finally:
        if fd >= 0:
            try:
                fcntl.flock(fd, fcntl.LOCK_UN)
            except OSError:
                pass
            os.close(fd)
        os.close(dir_fd)


def cmd_release(args: argparse.Namespace) -> int:
    lock_path = resolve_lock_path(args.lock_file)
    lease_path, lock_name, lease_name = _split_names(lock_path)
    owner = resolve_owner(args.owner)
    parent = os.path.dirname(lock_path)

    dir_fd = _open_parent_dir_if_exists(parent)
    if dir_fd < 0:
        print("[gateway-lock] no active gateway deploy lease")
        return 0

    fd = -1
    try:
        try:
            fd = _open_safe_file(dir_fd, lock_name, lock_path, os.O_RDWR, "lock file")
        except FileNotFoundError:
            # Avoid creating lock_file if no lease exists either; if an orphaned
            # lease exists, create & lock lock_file first to prevent TOCTOU races.
            try:
                os.lstat(lease_name, dir_fd=dir_fd)
            except FileNotFoundError:
                print("[gateway-lock] no active gateway deploy lease")
                return 0
            except OSError as exc:
                raise LockError(f"cannot inspect lease file {lease_path}: {exc.strerror or type(exc).__name__}")
            fd = _open_safe_file(dir_fd, lock_name, lock_path, os.O_CREAT | os.O_RDWR, "lock file", 0o600)

        if not _try_flock_ex(fd):
            meta, _ = _read_json_from_open_fd(fd, "lock file")
            raise LockError(f"gateway deploy lock is busy ({_format_proc_details(meta)}); refusing release")
        _check_fd_matches_path(fd, dir_fd, lock_name, lock_path, "lock file")

        existed, _ = _check_lease_for_owner(dir_fd, lease_name, lease_path, owner, args.force_break_lock, "release")
        if not existed:
            print("[gateway-lock] no active gateway deploy lease")
            return 0
        _safe_unlink_lease(dir_fd, lease_name, lease_path)
        print(f"[gateway-lock] released lease (owner={owner})")
        return 0
    finally:
        if fd >= 0:
            try:
                fcntl.flock(fd, fcntl.LOCK_UN)
            except OSError:
                pass
            os.close(fd)
        os.close(dir_fd)


def cmd_status(args: argparse.Namespace) -> int:
    lock_path = resolve_lock_path(args.lock_file)
    lease_path, lock_name, lease_name = _split_names(lock_path)
    parent = os.path.dirname(lock_path)

    result: Dict[str, Any] = {
        "lock_file": lock_path,
        "lease_file": lease_path,
        "process_locked": False,
        "process": None,
        "process_error": None,
        "lease_active": False,
        "lease": None,
        "lease_error": None,
    }

    dir_fd = _open_parent_dir_if_exists(parent)
    if dir_fd < 0:
        print(json.dumps(result, indent=2, sort_keys=True))
        return 0

    try:
        try:
            fd = _open_safe_file(dir_fd, lock_name, lock_path, os.O_RDONLY, "lock file")
        except FileNotFoundError:
            fd = -1

        if fd >= 0:
            try:
                if _try_flock_sh(fd):
                    result["process_locked"] = False
                    fcntl.flock(fd, fcntl.LOCK_UN)
                else:
                    result["process_locked"] = True
                    meta, err = _read_json_from_open_fd(fd, "lock file")
                    result["process"] = _strip_nonce(meta)
                    result["process_error"] = err
            finally:
                os.close(fd)

        exists, data, parse_err = _read_safe_json_file(dir_fd, lease_name, lease_path, "lease file")
        if exists:
            if parse_err or data is None:
                result["lease_error"] = parse_err or "invalid lease file"
            else:
                info = _evaluate_lease(data, _utc_now())
                if not info["valid"]:
                    result["lease_error"] = info["error"]
                else:
                    info.pop("valid", None)
                    result["lease_active"] = bool(info["active"])
                    result["lease"] = info
    finally:
        os.close(dir_fd)

    print(json.dumps(result, indent=2, sort_keys=True))
    return 0


def cmd_verify(args: argparse.Namespace) -> int:
    """Verify active lock ownership from inside a locked child.

    Threat model: advisory single-UID protection. Same-UID callers are trusted
    (they can already read the 0600 lock file); verify defends against
    accidental bypass, unheld locks, and cross-process nonce replay by checking
    (1) LOCK_EX | LOCK_NB raises BlockingIOError (an active holder exists),
    (2) hmac.compare_digest on the 256-bit nonce, and (3) os.getppid() matches
    wrapper_pid (direct child) or child_pid (exec'd gateway-roll.sh child).
    """
    lock_path = resolve_lock_path(args.lock_file)
    _, lock_name, _ = _split_names(lock_path)
    parent = os.path.dirname(lock_path)
    env_nonce = os.environ.get(NONCE_ENV_VAR, "")
    if not isinstance(env_nonce, str) or not env_nonce:
        raise LockError("missing lock verification nonce")

    dir_fd = _open_parent_dir_if_exists(parent)
    if dir_fd < 0:
        raise LockError("lock directory does not exist during verification")

    fd = -1
    try:
        try:
            fd = _open_safe_file(dir_fd, lock_name, lock_path, os.O_RDONLY, "lock file")
        except FileNotFoundError:
            raise LockError("lock file does not exist during verification")

        _check_fd_matches_path(fd, dir_fd, lock_name, lock_path, "lock file")
        if _try_flock_ex(fd):
            fcntl.flock(fd, fcntl.LOCK_UN)
            raise LockError("lock verification failed: lock is not actively held")

        meta, err = _read_json_from_open_fd(fd, "lock file")
        if err or meta is None:
            raise LockError("lock verification failed: unreadable active lock metadata")

        stored_nonce = meta.get("nonce")
        if not isinstance(stored_nonce, str) or not stored_nonce:
            raise LockError("lock verification failed: missing stored nonce")
        if not hmac.compare_digest(stored_nonce, env_nonce):
            raise LockError("lock verification failed: nonce mismatch")

        ppid = os.getppid()
        wrapper_pid = meta.get("wrapper_pid")
        child_pid = meta.get("child_pid")
        valid_wrapper = isinstance(wrapper_pid, int) and not isinstance(wrapper_pid, bool) and wrapper_pid > 0
        valid_child = isinstance(child_pid, int) and not isinstance(child_pid, bool) and child_pid > 0
        if not (valid_wrapper and (ppid == wrapper_pid or (valid_child and ppid == child_pid))):
            raise LockError("lock verification failed: caller process does not match active lock holder")
        return 0
    finally:
        if fd >= 0:
            os.close(fd)
        os.close(dir_fd)


def _safe_close(fd: int) -> None:
    if fd < 0:
        return
    try:
        os.close(fd)
    except OSError:
        pass


def cmd_run(args: argparse.Namespace) -> int:
    cmd = list(args.command)
    if cmd and cmd[0] == "--":
        cmd = cmd[1:]
    if not cmd:
        raise LockError("run requires a command after '--'")

    lock_path = resolve_lock_path(args.lock_file)
    lease_path, lock_name, lease_name = _split_names(lock_path)
    owner = resolve_owner(args.owner)
    mode = validate_mode(args.mode)
    dir_fd = _ensure_parent_dir_fd(lock_path)

    fd = -1
    child: Optional[subprocess.Popen[bytes]] = None
    prev_handlers: Dict[int, Any] = {}
    pending_signals: List[int] = []
    child_released = False
    r_fd = -1
    w_fd = -1
    wrote_metadata = False

    def _forward_signal(signum: int, _frame: Any) -> None:
        if not child_released or child is None:
            pending_signals.append(signum)
            return
        if child.poll() is None:
            try:
                child.send_signal(signum)
            except ProcessLookupError:
                pass

    try:
        fd = _open_safe_file(dir_fd, lock_name, lock_path, os.O_CREAT | os.O_RDWR, "lock file", 0o600)
        if not _try_flock_ex(fd):
            meta, _ = _read_json_from_open_fd(fd, "lock file")
            raise LockError(f"gateway deploy lock is busy ({_format_proc_details(meta)})")
        _check_fd_matches_path(fd, dir_fd, lock_name, lock_path, "lock file")

        _check_lease_for_owner(dir_fd, lease_name, lease_path, owner, args.force_break_lock, f"run ({mode})")

        nonce = secrets.token_hex(32)
        # Copy env for the re-exec'd child (which reads GATEWAY_REPLICATION_KEY,
        # GATEWAY_ADMIN_READ_KEY, and PHALA_CLOUD_API_KEY itself), then scrub
        # all secret env vars from this wrapper's os.environ right after Popen().
        child_env = os.environ.copy()
        child_env[NONCE_ENV_VAR] = nonce

        for sig in _FORWARDED_SIGNALS:
            prev = signal.getsignal(sig)
            if prev == signal.SIG_IGN:
                # Preserve nohup / caller-ignored signals so exec'd child keeps them ignored.
                continue
            prev_handlers[sig] = prev
            signal.signal(sig, _forward_signal)

        try:
            r_fd, w_fd = os.pipe()
        except OSError as exc:
            raise LockError(f"failed to create startup pipe: {exc.strerror or type(exc).__name__}")

        # close_fds=True is intentional so operational children (phala, curl,
        # ssh) can never inherit and wedge the lock FD. Catchable fatal signals
        # are forwarded and awaited before unlocking. If the wrapper PID alone
        # (not the process group) is SIGKILLed, the kernel drops flock; the
        # child's require_lock_wrapper_alive guard aborts before its next
        # mutating step, though an already-in-flight command can finish.
        # Operators/timeouts must therefore signal the whole process group.
        trampoline = [sys.executable, "-I", "-B", "-c", _EXEC_WAIT_SCRIPT, str(r_fd), *cmd]
        try:
            child = subprocess.Popen(
                trampoline,
                close_fds=True,
                pass_fds=(r_fd,),
                env=child_env,
            )
        except (OSError, ValueError) as exc:
            detail = getattr(exc, "strerror", None) or type(exc).__name__
            raise LockError(f"failed to start command: {detail}")
        finally:
            child_env.clear()
            _scrub_wrapper_secret_env()
            close_r = r_fd
            r_fd = -1
            _safe_close(close_r)

        meta_payload = {
            "wrapper_pid": os.getpid(),
            "child_pid": child.pid,
            "owner": owner,
            "mode": mode,
            "host": _hostname(),
            "started_at": _format_iso_utc(_utc_now()),
            "nonce": nonce,
        }
        wrote_metadata = True
        _write_json_to_locked_fd(fd, meta_payload)

        # If a forwarded signal arrived before we released the trampoline,
        # abort cleanly without ever exec'ing the mutating command.
        if pending_signals:
            sig = pending_signals[0]
            close_w = w_fd
            w_fd = -1
            _safe_close(close_w)
            while True:
                try:
                    child.wait()
                    break
                except InterruptedError:
                    continue
            return 128 + sig

        try:
            os.write(w_fd, b"1")
        except BrokenPipeError:
            close_w = w_fd
            w_fd = -1
            _safe_close(close_w)
            while True:
                try:
                    rc = child.wait()
                    break
                except InterruptedError:
                    continue
            return 128 + (-rc) if rc < 0 else (rc or 1)
        except OSError as exc:
            raise LockError(f"failed to release child process: {exc.strerror or type(exc).__name__}")

        close_w = w_fd
        w_fd = -1
        _safe_close(close_w)
        child_released = True

        while pending_signals:
            sig = pending_signals.pop(0)
            if child.poll() is None:
                try:
                    child.send_signal(sig)
                except ProcessLookupError:
                    pass

        while True:
            try:
                rc = child.wait()
                break
            except InterruptedError:
                continue
        if rc < 0:
            return 128 + (-rc)
        return rc
    finally:
        close_r = r_fd
        r_fd = -1
        _safe_close(close_r)
        close_w = w_fd
        w_fd = -1
        _safe_close(close_w)
        if child is not None and child.poll() is None:
            try:
                child.terminate()
                while True:
                    try:
                        child.wait(timeout=30)
                        break
                    except InterruptedError:
                        continue
            except subprocess.TimeoutExpired:
                try:
                    sys.stderr.write(
                        f"[gateway-lock] WARNING: child pid {child.pid} did not exit within 30s after SIGTERM; waiting\n"
                    )
                except OSError:
                    pass
                while True:
                    try:
                        child.wait()
                        break
                    except InterruptedError:
                        continue
            except OSError:
                pass
        for sig, handler in prev_handlers.items():
            try:
                signal.signal(sig, handler)
            except (OSError, ValueError):
                pass
        if wrote_metadata and fd >= 0:
            try:
                _truncate_locked_fd(fd)
            except (LockError, OSError):
                pass
        if fd >= 0:
            try:
                fcntl.flock(fd, fcntl.LOCK_UN)
            except OSError:
                pass
            _safe_close(fd)
        _safe_close(dir_fd)


def _build_parser() -> argparse.ArgumentParser:
    parser = argparse.ArgumentParser(
        prog="gateway_deploy_lock.py",
        description="Machine-wide lock helper for scripts/ops/gateway-roll.sh.",
    )
    sub = parser.add_subparsers(dest="subcommand", required=True)

    p_acq = sub.add_parser("acquire", help="Acquire or renew the session lease.")
    p_acq.add_argument("--lock-file", default=None)
    p_acq.add_argument("--owner", default=None)
    p_acq.add_argument("--ttl", default=DEFAULT_TTL)
    p_acq.add_argument("--reason", default=None)
    p_acq.add_argument("--force-break-lock", action="store_true")

    p_rel = sub.add_parser("release", help="Release the session lease.")
    p_rel.add_argument("--lock-file", default=None)
    p_rel.add_argument("--owner", default=None)
    p_rel.add_argument("--force-break-lock", action="store_true")

    p_st = sub.add_parser("status", help="Inspect current lock and lease status as JSON.")
    p_st.add_argument("--lock-file", default=None)
    p_st.add_argument("--json", action="store_true")

    p_ver = sub.add_parser("verify", help="Verify active lock ownership from inside a locked child.")
    p_ver.add_argument("--lock-file", default=None)

    p_run = sub.add_parser("run", help="Hold the exclusive lock while running a command.")
    p_run.add_argument("--lock-file", default=None)
    p_run.add_argument("--owner", default=None)
    p_run.add_argument("--mode", default=None)
    p_run.add_argument("--force-break-lock", action="store_true")
    p_run.add_argument("command", nargs=argparse.REMAINDER)

    return parser


def main(argv: Optional[List[str]] = None) -> int:
    parser = _build_parser()
    try:
        args = parser.parse_args(argv)
    except SystemExit as exc:
        return exc.code if isinstance(exc.code, int) else 1

    try:
        if args.subcommand == "acquire":
            return cmd_acquire(args)
        if args.subcommand == "release":
            return cmd_release(args)
        if args.subcommand == "status":
            return cmd_status(args)
        if args.subcommand == "verify":
            return cmd_verify(args)
        if args.subcommand == "run":
            return cmd_run(args)
        raise LockError(f"unknown subcommand: {args.subcommand}")
    except LockError as exc:
        sys.stderr.write(f"[gateway-lock] ERROR: {exc}\n")
        return 1


if __name__ == "__main__":
    sys.exit(main())
