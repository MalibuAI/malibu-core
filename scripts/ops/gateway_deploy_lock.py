#!/usr/bin/env python3
"""Machine-wide lock helper for scripts/ops/gateway-roll.sh (stdlib-only).

Provides a two-layer lock using only Python's standard library (macOS + Linux,
without relying on /usr/bin/flock):
  1. Session lease (<lock_file>.lease.json): advisory multi-step ownership
     across separate gateway-roll.sh invocations with a bounded TTL.
  2. Active process lock (fcntl.flock LOCK_EX on <lock_file>): prevents
     concurrent mutating gateway-roll.sh processes even for the same owner.

Never prints secrets, tokens, environment values, or internal lock nonces.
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
import tempfile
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

_OWNER_RE = re.compile(r"^[!-~]{1,128}$")
_MODE_RE = re.compile(r"^[A-Za-z0-9._-]{1,64}$")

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
    except ValueError:
        return None
    if parsed.tzinfo is None:
        return None
    return parsed.astimezone(dt.timezone.utc)


def _hostname() -> str:
    raw = socket.gethostname() or "unknown"
    cleaned = "".join(ch if 0x21 <= ord(ch) <= 0x7E else "_" for ch in raw)
    return cleaned[:64] or "unknown"


def _has_control_chars(value: str) -> bool:
    return any(ord(ch) < 0x20 or ord(ch) == 0x7F for ch in value)


def _validate_path(raw: str, label: str = "lock file path") -> str:
    if not raw:
        raise LockError(f"{label} must not be empty")
    if _has_control_chars(raw) or "\x00" in raw:
        raise LockError(f"{label} must not contain control or NUL characters")
    if raw.startswith("-"):
        raise LockError(f"{label} must not start with '-'")
    if raw.endswith(os.sep):
        raise LockError(f"{label} must not be a directory path")
    base = os.path.basename(raw)
    if base in ("", ".", ".."):
        raise LockError(f"{label} must name a regular file")
    return os.path.abspath(raw)


def resolve_lock_path(arg_path: Optional[str]) -> str:
    if arg_path is not None:
        return _validate_path(arg_path, "--lock-file")
    env_path = os.environ.get(LOCK_ENV_VAR)
    if env_path is not None:
        return _validate_path(env_path, LOCK_ENV_VAR)
    xdg = os.environ.get("XDG_STATE_HOME", "")
    if xdg:
        state_root = _validate_path(xdg, "XDG_STATE_HOME") if not xdg.endswith(os.sep) else _validate_path(xdg.rstrip(os.sep), "XDG_STATE_HOME")
    else:
        home = os.environ.get("HOME", "")
        if not home:
            raise LockError("cannot determine default lock path: neither XDG_STATE_HOME nor HOME is set")
        if _has_control_chars(home) or "\x00" in home or home.startswith("-"):
            raise LockError("HOME contains disallowed characters")
        state_root = os.path.join(os.path.abspath(home), ".local", "state")
    return _validate_path(os.path.join(state_root, "malibu", "gateway-deploy.lock"), "default lock file path")


def lease_path_for(lock_path: str) -> str:
    return f"{lock_path}.lease.json"


def resolve_owner(arg_owner: Optional[str]) -> str:
    if arg_owner is not None:
        if not _OWNER_RE.match(arg_owner):
            raise LockError("--lock-owner must be 1..128 printable ASCII characters without whitespace or control characters")
        return arg_owner
    env_owner = os.environ.get(OWNER_ENV_VAR, "")
    if env_owner:
        if not _OWNER_RE.match(env_owner):
            raise LockError(f"{OWNER_ENV_VAR} must be 1..128 printable ASCII characters without whitespace or control characters")
        return env_owner
    conv_id = os.environ.get(CONV_ENV_VAR, "")
    if conv_id:
        if not _OWNER_RE.match(conv_id):
            raise LockError(f"{CONV_ENV_VAR} must be 1..128 printable ASCII characters without whitespace or control characters")
        return conv_id
    user = os.environ.get("USER") or "unknown"
    candidate = f"{user}@{_hostname()}"
    cleaned = "".join(ch if 0x21 <= ord(ch) <= 0x7E else "_" for ch in candidate)[:MAX_OWNER_LEN]
    return cleaned or "unknown@unknown"


def validate_ttl(raw: Any) -> int:
    if isinstance(raw, bool):
        raise LockError(f"--lock-ttl must be an integer between {MIN_TTL} and {MAX_TTL}")
    try:
        val = int(raw)
    except (TypeError, ValueError):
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
    if not _MODE_RE.match(raw):
        raise LockError("--mode must be 1..64 characters matching [A-Za-z0-9._-]")
    return raw


def _check_parent_exists_safe(parent: str) -> bool:
    """Return True if parent exists and is a safe real directory, False if missing.

    Raises LockError if parent exists as a symlink or non-directory.
    """
    try:
        st = os.lstat(parent)
    except FileNotFoundError:
        return False
    except OSError as exc:
        raise LockError(f"cannot inspect lock directory {parent}: {exc.strerror or type(exc).__name__}")
    if stat.S_ISLNK(st.st_mode):
        raise LockError(f"refusing lock directory symlink: {parent}")
    if not stat.S_ISDIR(st.st_mode):
        raise LockError(f"lock parent path is not a directory: {parent}")
    return True


def _ensure_parent_dir(lock_path: str) -> str:
    parent = os.path.dirname(lock_path)
    missing: List[str] = []
    cur = parent
    while True:
        try:
            st = os.lstat(cur)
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

    for path in reversed(missing):
        try:
            os.mkdir(path, 0o700)
        except FileExistsError:
            pass
        except OSError as exc:
            raise LockError(f"cannot create lock directory {path}: {exc.strerror or type(exc).__name__}")
        st = os.lstat(path)
        if stat.S_ISLNK(st.st_mode) or not stat.S_ISDIR(st.st_mode):
            raise LockError(f"refusing unsafe lock directory: {path}")
        if st.st_uid != os.getuid():
            raise LockError(f"lock directory not owned by current user: {path}")
        if (st.st_mode & 0o077) != 0:
            os.chmod(path, 0o700)

    final_st = os.lstat(parent)
    if stat.S_ISLNK(final_st.st_mode):
        raise LockError(f"refusing lock directory symlink: {parent}")
    if not stat.S_ISDIR(final_st.st_mode):
        raise LockError(f"lock parent path is not a directory: {parent}")
    return parent


def _verify_regular_file_stat(st: os.stat_result, path: str, label: str) -> None:
    if not stat.S_ISREG(st.st_mode):
        raise LockError(f"refusing non-regular {label}: {path}")
    if st.st_nlink != 1:
        raise LockError(f"refusing {label} with hardlink count {st.st_nlink}: {path}")
    if st.st_uid != os.getuid():
        raise LockError(f"refusing {label} not owned by current user: {path}")
    if (st.st_mode & 0o077) != 0:
        raise LockError(f"refusing {label} with unsafe permissions {oct(stat.S_IMODE(st.st_mode))} (must be 0600): {path}")


def _open_safe_file(path: str, flags: int, label: str, mode: int = 0o600) -> int:
    open_flags = flags | getattr(os, "O_NOFOLLOW", 0) | getattr(os, "O_NONBLOCK", 0)
    try:
        fd = os.open(path, open_flags, mode)
    except OSError as exc:
        if exc.errno == errno.ELOOP:
            raise LockError(f"refusing symlink {label}: {path}")
        if exc.errno == errno.ENOENT:
            raise
        raise LockError(f"cannot open {label} {path}: {exc.strerror or type(exc).__name__}")
    try:
        st = os.fstat(fd)
        _verify_regular_file_stat(st, path, label)
    except Exception:
        os.close(fd)
        raise
    return fd


def _check_fd_matches_path(fd: int, path: str, label: str) -> None:
    try:
        path_st = os.lstat(path)
    except OSError as exc:
        raise LockError(f"cannot verify {label} path {path}: {exc.strerror or type(exc).__name__}")
    if stat.S_ISLNK(path_st.st_mode):
        raise LockError(f"refusing symlink {label}: {path}")
    fd_st = os.fstat(fd)
    if path_st.st_dev != fd_st.st_dev or path_st.st_ino != fd_st.st_ino:
        raise LockError(f"{label} was replaced concurrently: {path}")


def _read_bounded_fd(fd: int, label: str) -> bytes:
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


def _read_safe_json_file(path: str, label: str) -> Tuple[bool, Optional[Dict[str, Any]], Optional[str]]:
    """Read and parse a JSON object from a safe regular 0600 file.

    Returns (exists, data, parse_error). Raises LockError on filesystem safety violations.
    """
    try:
        fd = _open_safe_file(path, os.O_RDONLY, label)
    except FileNotFoundError:
        return False, None, None
    try:
        raw = _read_bounded_fd(fd, label)
    finally:
        os.close(fd)
    if not raw.strip():
        return True, None, f"{label} is empty"
    try:
        parsed = json.loads(raw.decode("utf-8"))
    except (UnicodeDecodeError, json.JSONDecodeError) as exc:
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
    except (UnicodeDecodeError, json.JSONDecodeError):
        return None, f"invalid JSON in {label}"
    if not isinstance(parsed, dict):
        return None, f"{label} must contain a JSON object"
    return parsed, None


def _write_json_to_locked_fd(fd: int, payload: Dict[str, Any]) -> None:
    raw = (json.dumps(payload, sort_keys=True) + "\n").encode("utf-8")
    if len(raw) > MAX_FILE_BYTES:
        raise LockError("lock metadata exceeds maximum size")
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


def _truncate_locked_fd(fd: int) -> None:
    os.lseek(fd, 0, os.SEEK_SET)
    os.ftruncate(fd, 0)
    os.fsync(fd)


def _atomic_write_lease(lease_path: str, payload: Dict[str, Any]) -> None:
    parent = os.path.dirname(lease_path)
    # If a lease file already exists, refuse to overwrite unsafe targets (symlinks, etc.).
    try:
        existing_st = os.lstat(lease_path)
    except FileNotFoundError:
        existing_st = None
    if existing_st is not None:
        _verify_regular_file_stat(existing_st, lease_path, "lease file")

    raw = (json.dumps(payload, indent=2, sort_keys=True) + "\n").encode("utf-8")
    if len(raw) > MAX_FILE_BYTES:
        raise LockError("lease metadata exceeds maximum size")

    tmp_fd, tmp_path = tempfile.mkstemp(prefix=".gateway-deploy-lease.", dir=parent)
    try:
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
        os.replace(tmp_path, lease_path)
        tmp_path = ""
    finally:
        if tmp_fd >= 0:
            os.close(tmp_fd)
        if tmp_path:
            try:
                os.unlink(tmp_path)
            except OSError:
                pass


def _safe_unlink_lease(lease_path: str) -> bool:
    try:
        st = os.lstat(lease_path)
    except FileNotFoundError:
        return False
    _verify_regular_file_stat(st, lease_path, "lease file")
    os.unlink(lease_path)
    return True


def _strip_nonce(proc_meta: Optional[Dict[str, Any]]) -> Optional[Dict[str, Any]]:
    if proc_meta is None:
        return None
    return {k: v for k, v in proc_meta.items() if k != "nonce"}


def _evaluate_lease(data: Dict[str, Any], now: dt.datetime) -> Dict[str, Any]:
    owner = data.get("owner")
    reason = data.get("reason", "")
    acquired_at = data.get("acquired_at")
    expires_at = data.get("expires_at")
    ttl_seconds = data.get("ttl_seconds")
    host = data.get("host")
    pid = data.get("pid")

    exp_dt = _parse_iso_utc(expires_at)
    if not isinstance(owner, str) or not _OWNER_RE.match(owner) or exp_dt is None:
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
        "reason": reason if isinstance(reason, str) else "",
        "host": host if isinstance(host, str) else "",
        "pid": pid if isinstance(pid, int) and not isinstance(pid, bool) else None,
        "acquired_at": acquired_at if isinstance(acquired_at, str) else "",
        "expires_at": _format_iso_utc(exp_dt),
        "ttl_seconds": ttl_seconds if isinstance(ttl_seconds, int) and not isinstance(ttl_seconds, bool) else None,
        "active": active,
        "expired": not active,
        "remaining_seconds": max(remaining, 0),
    }


def _format_holder_details(info: Dict[str, Any]) -> str:
    parts = [f"owner={info.get('owner', '<unknown>')}"]
    if info.get("reason"):
        parts.append(f"reason={info['reason']!r}")
    if info.get("acquired_at"):
        parts.append(f"acquired_at={info['acquired_at']}")
    if info.get("expires_at"):
        parts.append(f"expires_at={info['expires_at']}")
    if info.get("remaining_seconds") is not None:
        parts.append(f"remaining_seconds={info['remaining_seconds']}")
    return ", ".join(parts)


def _format_proc_details(proc_meta: Optional[Dict[str, Any]]) -> str:
    if not proc_meta:
        return "active holder metadata unavailable"
    clean = _strip_nonce(proc_meta) or {}
    parts: List[str] = []
    for key in ("owner", "mode", "wrapper_pid", "child_pid", "host", "started_at"):
        val = clean.get(key)
        if val is not None and val != "":
            parts.append(f"{key}={val}")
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


def _check_lease_for_owner(
    lease_path: str,
    owner: str,
    force_break: bool,
    action: str,
) -> Tuple[bool, Optional[Dict[str, Any]]]:
    """Check existing lease ownership under the held lock.

    Returns (existed, evaluated_info). Raises LockError if blocked.
    """
    exists, data, parse_err = _read_safe_json_file(lease_path, "lease file")
    if not exists:
        return False, None
    if parse_err or data is None:
        if not force_break:
            raise LockError(
                f"gateway deploy lease file is malformed ({parse_err}); "
                "inspect it before overriding or pass --force-break-lock"
            )
        sys.stderr.write(
            f"[gateway-lock] WARNING: --force-break-lock overriding malformed lease file ({parse_err}) during {action}\n"
        )
        return True, None

    info = _evaluate_lease(data, _utc_now())
    if not info["valid"]:
        if not force_break:
            raise LockError(
                f"gateway deploy lease file is invalid ({info['error']}); "
                "inspect it before overriding or pass --force-break-lock"
            )
        sys.stderr.write(
            f"[gateway-lock] WARNING: --force-break-lock overriding invalid lease file ({info['error']}) during {action}\n"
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


def cmd_acquire(args: argparse.Namespace) -> int:
    lock_path = resolve_lock_path(args.lock_file)
    lease_path = lease_path_for(lock_path)
    owner = resolve_owner(args.owner)
    ttl = validate_ttl(args.ttl)
    reason = validate_reason(args.reason)
    _ensure_parent_dir(lock_path)

    fd = _open_safe_file(lock_path, os.O_CREAT | os.O_RDWR, "lock file", 0o600)
    try:
        if not _try_flock_ex(fd):
            meta, _ = _read_json_from_open_fd(fd, "lock file")
            raise LockError(f"gateway deploy lock is busy ({_format_proc_details(meta)})")
        _check_fd_matches_path(fd, lock_path, "lock file")

        existed, prev_info = _check_lease_for_owner(lease_path, owner, args.force_break_lock, "acquire")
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
        _atomic_write_lease(lease_path, payload)
        renewed = bool(existed and prev_info and prev_info.get("valid") and prev_info.get("active") and prev_info.get("owner") == owner)
        verb = "renewed" if renewed else "acquired"
        print(
            f"[gateway-lock] {verb} lease: owner={owner}, expires_at={payload['expires_at']}, ttl_seconds={ttl}"
            + (f", reason={reason!r}" if reason else "")
        )
        return 0
    finally:
        try:
            fcntl.flock(fd, fcntl.LOCK_UN)
        except OSError:
            pass
        os.close(fd)


def cmd_release(args: argparse.Namespace) -> int:
    lock_path = resolve_lock_path(args.lock_file)
    lease_path = lease_path_for(lock_path)
    owner = resolve_owner(args.owner)
    parent = os.path.dirname(lock_path)

    if not _check_parent_exists_safe(parent):
        print("[gateway-lock] no active gateway deploy lease")
        return 0

    try:
        fd = _open_safe_file(lock_path, os.O_RDWR, "lock file")
    except FileNotFoundError:
        # Check whether an orphaned lease file exists before reporting none.
        existed, _ = _check_lease_for_owner(lease_path, owner, args.force_break_lock, "release")
        if not existed:
            print("[gateway-lock] no active gateway deploy lease")
            return 0
        _safe_unlink_lease(lease_path)
        print(f"[gateway-lock] released lease (owner={owner})")
        return 0

    try:
        if not _try_flock_ex(fd):
            meta, _ = _read_json_from_open_fd(fd, "lock file")
            raise LockError(f"gateway deploy lock is busy ({_format_proc_details(meta)}); refusing release")
        _check_fd_matches_path(fd, lock_path, "lock file")

        existed, _ = _check_lease_for_owner(lease_path, owner, args.force_break_lock, "release")
        if not existed:
            print("[gateway-lock] no active gateway deploy lease")
            return 0
        _safe_unlink_lease(lease_path)
        print(f"[gateway-lock] released lease (owner={owner})")
        return 0
    finally:
        try:
            fcntl.flock(fd, fcntl.LOCK_UN)
        except OSError:
            pass
        os.close(fd)


def cmd_status(args: argparse.Namespace) -> int:
    lock_path = resolve_lock_path(args.lock_file)
    lease_path = lease_path_for(lock_path)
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

    if not _check_parent_exists_safe(parent):
        print(json.dumps(result, indent=2, sort_keys=True))
        return 0

    try:
        fd = _open_safe_file(lock_path, os.O_RDONLY, "lock file")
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

    exists, data, parse_err = _read_safe_json_file(lease_path, "lease file")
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

    print(json.dumps(result, indent=2, sort_keys=True))
    return 0


def cmd_verify(args: argparse.Namespace) -> int:
    lock_path = resolve_lock_path(args.lock_file)
    parent = os.path.dirname(lock_path)
    env_nonce = os.environ.get(NONCE_ENV_VAR, "")
    if not isinstance(env_nonce, str) or not env_nonce:
        raise LockError("missing lock verification nonce")
    if not _check_parent_exists_safe(parent):
        raise LockError("lock directory does not exist during verification")

    try:
        fd = _open_safe_file(lock_path, os.O_RDONLY, "lock file")
    except FileNotFoundError:
        raise LockError("lock file does not exist during verification")

    try:
        _check_fd_matches_path(fd, lock_path, "lock file")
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
        os.close(fd)


def cmd_run(args: argparse.Namespace) -> int:
    cmd = list(args.command)
    if cmd and cmd[0] == "--":
        cmd = cmd[1:]
    if not cmd:
        raise LockError("run requires a command after '--'")

    lock_path = resolve_lock_path(args.lock_file)
    lease_path = lease_path_for(lock_path)
    owner = resolve_owner(args.owner)
    mode = validate_mode(args.mode)
    _ensure_parent_dir(lock_path)

    fd = _open_safe_file(lock_path, os.O_CREAT | os.O_RDWR, "lock file", 0o600)
    child: Optional[subprocess.Popen[bytes]] = None
    prev_handlers: Dict[int, Any] = {}
    pending_signals: List[int] = []
    r_fd = -1
    w_fd = -1
    wrote_metadata = False

    def _forward_signal(signum: int, _frame: Any) -> None:
        if child is None:
            pending_signals.append(signum)
            return
        if child.poll() is None:
            try:
                child.send_signal(signum)
            except ProcessLookupError:
                pass

    try:
        if not _try_flock_ex(fd):
            meta, _ = _read_json_from_open_fd(fd, "lock file")
            raise LockError(f"gateway deploy lock is busy ({_format_proc_details(meta)})")
        _check_fd_matches_path(fd, lock_path, "lock file")

        _check_lease_for_owner(lease_path, owner, args.force_break_lock, f"run ({mode})")

        nonce = secrets.token_hex(32)
        child_env = os.environ.copy()
        child_env[NONCE_ENV_VAR] = nonce

        for sig in (signal.SIGINT, signal.SIGTERM, signal.SIGHUP):
            prev_handlers[sig] = signal.getsignal(sig)
            signal.signal(sig, _forward_signal)

        r_fd, w_fd = os.pipe()
        trampoline = [sys.executable, "-I", "-B", "-c", _EXEC_WAIT_SCRIPT, str(r_fd), *cmd]
        try:
            child = subprocess.Popen(
                trampoline,
                close_fds=True,
                pass_fds=(r_fd,),
                env=child_env,
            )
        except OSError as exc:
            raise LockError(f"failed to start command: {exc.strerror or type(exc).__name__}")
        finally:
            os.close(r_fd)
            r_fd = -1

        meta_payload = {
            "wrapper_pid": os.getpid(),
            "child_pid": child.pid,
            "owner": owner,
            "mode": mode,
            "host": _hostname(),
            "started_at": _format_iso_utc(_utc_now()),
            "nonce": nonce,
        }
        _write_json_to_locked_fd(fd, meta_payload)
        wrote_metadata = True

        os.write(w_fd, b"1")
        os.close(w_fd)
        w_fd = -1

        for sig in pending_signals:
            if child.poll() is None:
                try:
                    child.send_signal(sig)
                except ProcessLookupError:
                    pass
        pending_signals.clear()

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
        if r_fd >= 0:
            os.close(r_fd)
        if w_fd >= 0:
            os.close(w_fd)
        if child is not None and child.poll() is None:
            try:
                child.terminate()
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
        if wrote_metadata:
            try:
                _truncate_locked_fd(fd)
            except (LockError, OSError):
                pass
        try:
            fcntl.flock(fd, fcntl.LOCK_UN)
        except OSError:
            pass
        os.close(fd)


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
