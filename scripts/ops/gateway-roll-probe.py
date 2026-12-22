#!/usr/bin/env python3
"""External zero-downtime probe harness for rolling gateway deploys.

Probes `<url>/healthz` continuously (and optionally runs authenticated
non-streaming chat completions and long-lived SSE streams) to prove 0 refused
connections, 0 TLS errors, 0 timeouts, and 0 5xx/non-2xx responses across a
gateway handoff. Stdlib only; API keys are never logged or written to reports.

Give the public origin as --url. The instance origin (:8080) of a TEE
production deployment serves /healthz and /admin/* only, so the /v1/models
and completion probes answer 404 there; against an instance origin pass
--no-models and no --model or --stream-model.
"""
from __future__ import annotations

import argparse
import datetime as dt
import http.client
import json
import math
import os
import signal
import socket
import ssl
import stat
import sys
import tempfile
import threading
import time
import urllib.error
import urllib.parse
import urllib.request
import uuid
from pathlib import Path

MAX_FAILURE_SAMPLES = 20
MAX_REQUEST_IDS = 5000
LOOPBACK_HOSTS = {"127.0.0.1", "localhost", "::1"}
STOP_GRACE_SECONDS = 3.0


class _NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, req, fp, code, msg, headers, newurl):
        return None


_OPENER = urllib.request.build_opener(_NoRedirect)


def _now_iso() -> str:
    return dt.datetime.now(dt.timezone.utc).isoformat(timespec="milliseconds")


def _percentile(values: list[float], q: float) -> float | None:
    if not values:
        return None
    s = sorted(values)
    idx = min(len(s) - 1, max(0, int(round(q * (len(s) - 1)))))
    return round(s[idx], 2)


def _classify_exception(exc: BaseException) -> str:
    if isinstance(exc, ssl.SSLError):
        return "tls_error"
    if isinstance(exc, (socket.timeout, TimeoutError)):
        return "timeout"
    if isinstance(exc, ConnectionRefusedError):
        return "refused"
    if isinstance(exc, urllib.error.URLError):
        reason = exc.reason
        if isinstance(reason, ssl.SSLError):
            return "tls_error"
        if isinstance(reason, (socket.timeout, TimeoutError)):
            return "timeout"
        if isinstance(reason, ConnectionRefusedError):
            return "refused"
        msg = str(reason).lower()
        if "refused" in msg:
            return "refused"
        if "timed out" in msg or "timeout" in msg:
            return "timeout"
        if "ssl" in msg or "tls" in msg or "certificate" in msg:
            return "tls_error"
        return "refused"
    if isinstance(exc, (http.client.RemoteDisconnected, ConnectionResetError, BrokenPipeError)):
        return "refused"
    return "refused"


def _safe_error_detail(exc: BaseException) -> str:
    # Never echo raw ValueError messages from header construction, which may contain secrets.
    if isinstance(exc, ValueError):
        return "ValueError (invalid header or response value)"
    return f"{type(exc).__name__}: {exc}"[:240]


def _validate_origin_url(raw_url: str) -> str:
    if any(ch.isspace() or ord(ch) < 32 or ord(ch) == 127 or ch == "\\" for ch in raw_url):
        raise ValueError("--url must not contain whitespace, control characters, or backslashes")
    base_url = raw_url.rstrip("/")
    parsed = urllib.parse.urlsplit(base_url)
    try:
        _ = parsed.port
    except ValueError as e:
        raise ValueError("--url contains an invalid port") from e
    if (
        parsed.scheme not in ("http", "https")
        or not parsed.hostname
        or parsed.username is not None
        or parsed.password is not None
        or parsed.path
        or parsed.query
        or parsed.fragment
    ):
        raise ValueError("--url must be an http(s)://host[:port] origin without path, query, fragment, or userinfo")
    if parsed.scheme == "http" and parsed.hostname.lower() not in LOOPBACK_HOSTS:
        raise ValueError("--url must use https:// for non-loopback hosts")
    return base_url


def _read_api_key(key_file: str | None) -> str:
    if key_file:
        flags = os.O_RDONLY | getattr(os, "O_NOFOLLOW", 0)
        try:
            fd = os.open(key_file, flags)
        except OSError as e:
            raise ValueError(f"--api-key-file must be a readable regular non-symlink file ({e.strerror or e})") from e
        try:
            st = os.fstat(fd)
            if not stat.S_ISREG(st.st_mode):
                os.close(fd)
                raise ValueError("--api-key-file must be a regular file")
            if st.st_size > 16384:
                os.close(fd)
                raise ValueError("--api-key-file is unexpectedly large")
            f = os.fdopen(fd, "r", encoding="utf-8")
        except ValueError:
            raise
        except Exception as e:
            try:
                os.close(fd)
            except OSError:
                pass
            raise ValueError(f"cannot read --api-key-file: {type(e).__name__}") from e
        try:
            with f:
                raw = f.read()
        except Exception as e:
            raise ValueError(f"cannot read --api-key-file: {type(e).__name__}") from e
        # Allow a single trailing LF or CRLF only.
        if raw.endswith("\r\n"):
            raw = raw[:-2]
        elif raw.endswith("\n"):
            raw = raw[:-1]
        key = raw
    else:
        key = os.environ.get("MALIBU_PROBE_API_KEY", "").strip()
    if any(ch in key for ch in ("\r", "\n", "\x00", "\t", " ")):
        raise ValueError("probe API key contains disallowed whitespace or control characters")
    return key


def _record_failure(samples: list[dict[str, object]], lock: threading.Lock, kind: str, status: int, detail: str) -> None:
    with lock:
        if len(samples) < MAX_FAILURE_SAMPLES:
            samples.append({
                "ts": _now_iso(),
                "kind": kind,
                "status": status,
                "detail": detail[:240],
            })


def _probe_healthz(base_url: str, timeout: float) -> tuple[str, int, float, str]:
    t0 = time.monotonic()
    req = urllib.request.Request(
        base_url + "/healthz",
        headers={"User-Agent": "malibu-gateway-roll-probe/1", "Accept": "application/json"},
        method="GET",
    )
    try:
        with _OPENER.open(req, timeout=timeout) as resp:
            body = resp.read(16 * 1024)
            ms = (time.monotonic() - t0) * 1000.0
            if resp.status != 200:
                return "non_2xx", resp.status, ms, f"HTTP {resp.status}"
            try:
                parsed = json.loads(body.decode("utf-8"))
            except (UnicodeDecodeError, ValueError):
                return "non_2xx", 200, ms, "healthz returned non-JSON 200 body"
            if not isinstance(parsed, dict):
                return "non_2xx", 200, ms, "healthz returned non-object JSON 200 body"
            return "ok", 200, ms, ""
    except urllib.error.HTTPError as e:
        ms = (time.monotonic() - t0) * 1000.0
        kind = "http_5xx" if e.code >= 500 else "non_2xx"
        return kind, e.code, ms, f"HTTP {e.code}"
    except Exception as e:
        ms = (time.monotonic() - t0) * 1000.0
        return _classify_exception(e), 0, ms, _safe_error_detail(e)


def _probe_models(base_url: str, timeout: float) -> tuple[str, int, float, str]:
    t0 = time.monotonic()
    req = urllib.request.Request(
        base_url + "/v1/models",
        headers={
            "User-Agent": "malibu-gateway-roll-probe/1",
            "Accept": "application/json",
            "Accept-Encoding": "identity",
        },
        method="GET",
    )
    try:
        with _OPENER.open(req, timeout=timeout) as resp:
            body = resp.read(1024 * 1024)
            ms = (time.monotonic() - t0) * 1000.0
            if resp.status != 200:
                kind = "http_5xx" if resp.status >= 500 else "non_2xx"
                return kind, resp.status, ms, f"HTTP {resp.status}"
            try:
                parsed = json.loads(body.decode("utf-8"))
            except (UnicodeDecodeError, ValueError):
                return "non_2xx", 200, ms, "/v1/models returned non-JSON 200 body"
            if not isinstance(parsed, dict) or not isinstance(parsed.get("data"), list):
                return "non_2xx", 200, ms, "/v1/models returned unexpected JSON 200 shape"
            return "ok", 200, ms, ""
    except urllib.error.HTTPError as e:
        ms = (time.monotonic() - t0) * 1000.0
        kind = "http_5xx" if e.code >= 500 else "non_2xx"
        return kind, e.code, ms, f"HTTP {e.code}"
    except Exception as e:
        ms = (time.monotonic() - t0) * 1000.0
        return _classify_exception(e), 0, ms, _safe_error_detail(e)


def _probe_completion(base_url: str, api_key: str, model: str, req_id: str, timeout: float) -> tuple[bool, int, float, str, str]:
    payload = json.dumps({
        "model": model,
        "max_tokens": 4,
        "stream": False,
        "messages": [{"role": "user", "content": "Reply with the word ok."}],
    }).encode("utf-8")
    req = urllib.request.Request(
        base_url + "/v1/chat/completions",
        data=payload,
        headers={
            "User-Agent": "malibu-gateway-roll-probe/1",
            "Content-Type": "application/json",
            "Authorization": f"Bearer {api_key}",
            "X-Request-ID": req_id,
        },
        method="POST",
    )
    t0 = time.monotonic()
    try:
        with _OPENER.open(req, timeout=timeout) as resp:
            _ = resp.read(64 * 1024)
            ms = (time.monotonic() - t0) * 1000.0
            resp_id = (resp.headers.get("X-Request-ID") or "").strip() or req_id
            return resp.status == 200, resp.status, ms, "" if resp.status == 200 else f"HTTP {resp.status}", resp_id
    except urllib.error.HTTPError as e:
        ms = (time.monotonic() - t0) * 1000.0
        resp_id = (e.headers.get("X-Request-ID") if e.headers else "") or ""
        return False, e.code, ms, f"HTTP {e.code}", resp_id.strip() or req_id
    except Exception as e:
        ms = (time.monotonic() - t0) * 1000.0
        return False, 0, ms, _safe_error_detail(e), req_id


def _get_resp_socket(resp):
    try:
        raw = getattr(getattr(resp, "fp", None), "raw", None)
        return getattr(raw, "_sock", None)
    except Exception:
        return None


def _probe_stream(
    base_url: str,
    api_key: str,
    model: str,
    req_id: str,
    timeout: float,
    stop_event: threading.Event,
) -> tuple[bool, int, str, str]:
    payload = json.dumps({
        "model": model,
        "max_tokens": 128,
        "stream": True,
        "messages": [{"role": "user", "content": "Count from 1 to 50 separated by spaces."}],
    }).encode("utf-8")
    req = urllib.request.Request(
        base_url + "/v1/chat/completions",
        data=payload,
        headers={
            "User-Agent": "malibu-gateway-roll-probe/1",
            "Content-Type": "application/json",
            "Accept": "text/event-stream",
            "Authorization": f"Bearer {api_key}",
            "X-Request-ID": req_id,
        },
        method="POST",
    )
    saw_done = False
    stream_deadline = time.monotonic() + timeout
    resp_id = req_id
    line_buf = bytearray()
    done_event = threading.Event()
    aborted_reason: list[str] = []
    try:
        with _OPENER.open(req, timeout=timeout) as resp:
            resp_id = (resp.headers.get("X-Request-ID") or "").strip() or req_id
            if resp.status != 200:
                return False, resp.status, f"HTTP {resp.status}", resp_id
            sock = _get_resp_socket(resp)

            # Enforce total wall-clock deadline and stop_event by shutting down
            # the socket from a watcher thread, avoiding short socket timeouts
            # that permanently poison Python's SocketIO._timeout_occurred.
            def _deadline_watcher() -> None:
                while not done_event.is_set():
                    if stop_event.is_set():
                        aborted_reason.append("stream interrupted before data: [DONE]")
                        break
                    remaining = stream_deadline - time.monotonic()
                    if remaining <= 0:
                        aborted_reason.append(f"stream exceeded total timeout ({timeout}s)")
                        break
                    done_event.wait(min(0.2, remaining))
                if aborted_reason and sock is not None:
                    try:
                        sock.shutdown(socket.SHUT_RDWR)
                    except OSError:
                        pass

            watcher = threading.Thread(target=_deadline_watcher, daemon=True)
            watcher.start()
            try:
                while True:
                    if aborted_reason:
                        return False, resp.status, aborted_reason[0], resp_id
                    if stop_event.is_set():
                        return False, resp.status, "stream interrupted before data: [DONE]", resp_id
                    if time.monotonic() >= stream_deadline:
                        return False, resp.status, f"stream exceeded total timeout ({timeout}s)", resp_id
                    chunk = resp.read1(4096) if hasattr(resp, "read1") else resp.read(4096)
                    if not chunk:
                        break
                    line_buf.extend(chunk)
                    if len(line_buf) > 512 * 1024:
                        return False, resp.status, "SSE line exceeded 512 KiB limit", resp_id
                    while b"\n" in line_buf:
                        raw_line, _, rest = line_buf.partition(b"\n")
                        line_buf = bytearray(rest)
                        line = raw_line.decode("utf-8", errors="replace").strip()
                        if line == "data: [DONE]":
                            saw_done = True
                            break
                    if saw_done:
                        break
            except Exception as e:
                if aborted_reason:
                    return False, resp.status, aborted_reason[0], resp_id
                return False, 0, _safe_error_detail(e), resp_id
            finally:
                done_event.set()
                watcher.join(timeout=1.0)
            if aborted_reason:
                return False, resp.status, aborted_reason[0], resp_id
            if not saw_done and line_buf.decode("utf-8", errors="replace").strip() == "data: [DONE]":
                saw_done = True
            if not saw_done:
                return False, resp.status, "stream ended before data: [DONE]", resp_id
            return True, resp.status, "", resp_id
    except urllib.error.HTTPError as e:
        hdr_id = (e.headers.get("X-Request-ID") if e.headers else "") or ""
        return False, e.code, f"HTTP {e.code}", hdr_id.strip() or req_id
    except Exception as e:
        return False, 0, _safe_error_detail(e), resp_id


def _write_report_atomic(path: str, report: dict[str, object]) -> None:
    target = Path(path)
    parent = target.parent
    if not parent.exists() or not parent.is_dir():
        raise OSError(f"report parent directory does not exist: {parent}")
    tmp_path = ""
    try:
        with tempfile.NamedTemporaryFile(
            mode="w",
            encoding="utf-8",
            dir=str(parent),
            prefix=f".{target.name}.",
            suffix=".tmp",
            delete=False,
        ) as f:
            tmp_path = f.name
            json.dump(report, f, indent=2, sort_keys=True)
            f.write("\n")
        os.replace(tmp_path, str(target))
    except Exception:
        if tmp_path:
            try:
                os.unlink(tmp_path)
            except OSError:
                pass
        raise


def run_probe(args: argparse.Namespace) -> dict[str, object]:
    base_url = _validate_origin_url(args.url)

    api_key = ""
    if args.model or args.stream_model:
        api_key = _read_api_key(args.api_key_file)
        if not api_key:
            raise ValueError("--model / --stream-model requires --api-key-file or MALIBU_PROBE_API_KEY")

    run_id = uuid.uuid4().hex[:10]
    stop_event = threading.Event()
    force_exit_event = threading.Event()
    lock = threading.Lock()
    signal_count = 0

    healthz = {
        "total": 0,
        "ok_200": 0,
        "refused": 0,
        "tls_errors": 0,
        "timeouts": 0,
        "http_5xx": 0,
        "non_2xx": 0,
    }
    healthz_latencies: list[float] = []
    healthz_failures: list[dict[str, object]] = []

    models = {
        "enabled": not args.no_models,
        "total": 0,
        "ok_200": 0,
        "refused": 0,
        "tls_errors": 0,
        "timeouts": 0,
        "http_5xx": 0,
        "non_2xx": 0,
    }
    models_latencies: list[float] = []
    models_failures: list[dict[str, object]] = []

    completions = {
        "enabled": bool(args.model),
        "total": 0,
        "ok_200": 0,
        "failed": 0,
        "request_ids": [],
    }
    completion_failures: list[dict[str, object]] = []

    streams = {
        "enabled": bool(args.stream_model),
        "started": 0,
        "completed_done": 0,
        "failed": 0,
        "request_ids": [],
    }
    stream_failures: list[dict[str, object]] = []

    prev_int = signal.getsignal(signal.SIGINT)
    prev_term = signal.getsignal(signal.SIGTERM)

    def _handle_stop(_signum, _frame):
        nonlocal signal_count
        signal_count += 1
        stop_event.set()
        if signal_count >= 2:
            force_exit_event.set()

    if threading.current_thread() is threading.main_thread():
        signal.signal(signal.SIGINT, _handle_stop)
        signal.signal(signal.SIGTERM, _handle_stop)

    started_at = _now_iso()
    deadline = None if args.until_signal else (time.monotonic() + float(args.duration))

    def _healthz_loop():
        while not stop_event.is_set():
            if deadline is not None and time.monotonic() >= deadline:
                break
            kind, status, ms, detail = _probe_healthz(base_url, args.request_timeout)
            with lock:
                healthz["total"] += 1
                healthz_latencies.append(ms)
                if kind == "ok":
                    healthz["ok_200"] += 1
                elif kind == "refused":
                    healthz["refused"] += 1
                elif kind == "tls_error":
                    healthz["tls_errors"] += 1
                elif kind == "timeout":
                    healthz["timeouts"] += 1
                elif kind == "http_5xx":
                    healthz["http_5xx"] += 1
                else:
                    healthz["non_2xx"] += 1
            if kind != "ok":
                _record_failure(healthz_failures, lock, kind, status, detail)
            if deadline is not None:
                remaining = deadline - time.monotonic()
                if remaining <= 0:
                    break
                stop_event.wait(min(args.healthz_interval, remaining))
            else:
                stop_event.wait(args.healthz_interval)

    def _models_loop():
        while not stop_event.is_set():
            if deadline is not None and time.monotonic() >= deadline:
                break
            kind, status, ms, detail = _probe_models(base_url, args.request_timeout)
            with lock:
                models["total"] += 1
                models_latencies.append(ms)
                if kind == "ok":
                    models["ok_200"] += 1
                elif kind == "refused":
                    models["refused"] += 1
                elif kind == "tls_error":
                    models["tls_errors"] += 1
                elif kind == "timeout":
                    models["timeouts"] += 1
                elif kind == "http_5xx":
                    models["http_5xx"] += 1
                else:
                    models["non_2xx"] += 1
            if kind != "ok":
                _record_failure(models_failures, lock, kind, status, detail)
            if deadline is not None:
                remaining = deadline - time.monotonic()
                if remaining <= 0:
                    break
                stop_event.wait(min(args.models_interval, remaining))
            else:
                stop_event.wait(args.models_interval)

    def _completion_loop():
        while not stop_event.is_set():
            if deadline is not None and time.monotonic() >= deadline:
                break
            req_id = str(uuid.uuid4())
            ok, status, _ms, detail, resp_id = _probe_completion(base_url, api_key, args.model, req_id, args.request_timeout)
            with lock:
                completions["total"] += 1
                if ok:
                    completions["ok_200"] += 1
                else:
                    completions["failed"] += 1
                if len(completions["request_ids"]) < MAX_REQUEST_IDS:
                    completions["request_ids"].append(resp_id)
            if not ok:
                _record_failure(completion_failures, lock, "completion_failed", status, detail)
            if deadline is not None:
                remaining = deadline - time.monotonic()
                if remaining <= 0:
                    break
                stop_event.wait(min(args.completion_interval, remaining))
            else:
                stop_event.wait(args.completion_interval)

    def _stream_once():
        req_id = str(uuid.uuid4())
        with lock:
            streams["started"] += 1
            streams["request_ids"].append(req_id)
        ok, status, detail, resp_id = _probe_stream(
            base_url, api_key, args.stream_model, req_id, args.stream_timeout, stop_event
        )
        with lock:
            if resp_id != req_id and streams["request_ids"] and streams["request_ids"][-1] == req_id:
                streams["request_ids"][-1] = resp_id
            if ok:
                streams["completed_done"] += 1
            else:
                streams["failed"] += 1
        if not ok:
            _record_failure(stream_failures, lock, "stream_failed", status, detail)

    threads: list[threading.Thread] = []
    try:
        t_hz = threading.Thread(target=_healthz_loop, daemon=True)
        t_hz.start()
        threads.append(t_hz)
        if not args.no_models:
            t_m = threading.Thread(target=_models_loop, daemon=True)
            t_m.start()
            threads.append(t_m)
        if args.model:
            t_c = threading.Thread(target=_completion_loop, daemon=True)
            t_c.start()
            threads.append(t_c)
        if args.stream_model:
            t_s = threading.Thread(target=_stream_once, daemon=True)
            t_s.start()
            threads.append(t_s)
        stop_grace_deadline: float | None = None
        for t in threads:
            while t.is_alive():
                if force_exit_event.is_set():
                    break
                if stop_event.is_set():
                    if stop_grace_deadline is None:
                        stop_grace_deadline = time.monotonic() + STOP_GRACE_SECONDS
                    if time.monotonic() >= stop_grace_deadline:
                        break
                t.join(timeout=0.2)
            if force_exit_event.is_set() or (stop_grace_deadline is not None and time.monotonic() >= stop_grace_deadline):
                break
    finally:
        if threading.current_thread() is threading.main_thread():
            signal.signal(signal.SIGINT, prev_int)
            signal.signal(signal.SIGTERM, prev_term)

    # Account for any stream thread that did not finish before stop grace / second signal
    # and snapshot mutable collections under lock before returning.
    with lock:
        unfinished_streams = max(0, streams["started"] - (streams["completed_done"] + streams["failed"]))
        if unfinished_streams > 0:
            streams["failed"] += unfinished_streams
            if len(stream_failures) < MAX_FAILURE_SAMPLES:
                stream_failures.append({
                    "ts": _now_iso(),
                    "kind": "stream_aborted",
                    "status": 0,
                    "detail": "stream did not finish before shutdown grace deadline",
                })
        hz_snap = dict(healthz)
        hz_lat_snap = list(healthz_latencies)
        hz_fail_snap = list(healthz_failures)
        models_snap = dict(models)
        models_lat_snap = list(models_latencies)
        models_fail_snap = list(models_failures)
        comp_snap = {**completions, "request_ids": list(completions["request_ids"])}
        comp_fail_snap = list(completion_failures)
        stream_snap = {**streams, "request_ids": list(streams["request_ids"])}
        stream_fail_snap = list(stream_failures)

    ended_at = _now_iso()
    passed = (
        hz_snap["total"] > 0
        and hz_snap["refused"] == 0
        and hz_snap["tls_errors"] == 0
        and hz_snap["timeouts"] == 0
        and hz_snap["http_5xx"] == 0
        and hz_snap["non_2xx"] == 0
        and (
            not models_snap["enabled"]
            or (
                models_snap["total"] > 0
                and models_snap["refused"] == 0
                and models_snap["tls_errors"] == 0
                and models_snap["timeouts"] == 0
                and models_snap["http_5xx"] == 0
                and models_snap["non_2xx"] == 0
            )
        )
        and comp_snap["failed"] == 0
        and (not comp_snap["enabled"] or comp_snap["total"] > 0)
        and stream_snap["failed"] == 0
        and stream_snap["completed_done"] == stream_snap["started"]
        and (not stream_snap["enabled"] or stream_snap["completed_done"] >= 1)
    )
    return {
        "run_id": run_id,
        "url": base_url,
        "started_at": started_at,
        "ended_at": ended_at,
        "pass": passed,
        "healthz": {
            **hz_snap,
            "p50_ms": _percentile(hz_lat_snap, 0.5),
            "p95_ms": _percentile(hz_lat_snap, 0.95),
            "max_ms": round(max(hz_lat_snap), 2) if hz_lat_snap else None,
            "failures": hz_fail_snap,
        },
        "models": {
            **models_snap,
            "p50_ms": _percentile(models_lat_snap, 0.5),
            "p95_ms": _percentile(models_lat_snap, 0.95),
            "max_ms": round(max(models_lat_snap), 2) if models_lat_snap else None,
            "failures": models_fail_snap,
        },
        "completions": {
            **comp_snap,
            "failures": comp_fail_snap,
        },
        "streams": {
            **stream_snap,
            "failures": stream_fail_snap,
        },
    }


def parse_args(argv: list[str] | None = None) -> argparse.Namespace:
    parser = argparse.ArgumentParser(description="External zero-downtime probe harness for gateway rolling deploys.")
    parser.add_argument("--url", required=True, help="Target gateway origin; the public origin for the /v1 probes (e.g. https://api.malibu.tech)")
    parser.add_argument("--duration", type=float, default=60.0, help="Probe duration in seconds (0.2..7200)")
    parser.add_argument("--until-signal", action="store_true", help="Run until SIGINT/SIGTERM instead of fixed duration")
    parser.add_argument("--healthz-interval", type=float, default=1.0, help="Seconds between /healthz probes (>= 0.05)")
    parser.add_argument("--models-interval", type=float, default=1.0, help="Seconds between /v1/models probes (>= 0.05)")
    parser.add_argument("--no-models", action="store_true", help="Disable the default unauthenticated /v1/models probe")
    parser.add_argument("--completion-interval", type=float, default=5.0, help="Seconds between completion probes (>= 0.2)")
    parser.add_argument("--model", default="", help="Optional model ID for periodic non-streaming completions")
    parser.add_argument("--stream-model", default="", help="Optional model ID for one SSE stream completion check")
    parser.add_argument("--api-key-file", default="", help="File containing probe API key (else MALIBU_PROBE_API_KEY)")
    parser.add_argument("--request-timeout", type=float, default=15.0, help="Timeout for /healthz and completion requests")
    parser.add_argument("--stream-timeout", type=float, default=240.0, help="Total timeout for the SSE stream check")
    parser.add_argument("--report", default="", help="Optional path to write JSON report atomically")
    args = parser.parse_args(argv)
    for name, val in (
        ("--duration", args.duration),
        ("--healthz-interval", args.healthz_interval),
        ("--models-interval", args.models_interval),
        ("--completion-interval", args.completion_interval),
        ("--request-timeout", args.request_timeout),
        ("--stream-timeout", args.stream_timeout),
    ):
        if not math.isfinite(val):
            parser.error(f"{name} must be a finite number")
    if not args.until_signal and not (0.2 <= args.duration <= 7200.0):
        parser.error("--duration must be between 0.2 and 7200 seconds")
    if not (0.05 <= args.healthz_interval <= 3600.0):
        parser.error("--healthz-interval must be between 0.05 and 3600 seconds")
    if not (0.05 <= args.models_interval <= 3600.0):
        parser.error("--models-interval must be between 0.05 and 3600 seconds")
    if not (0.2 <= args.completion_interval <= 3600.0):
        parser.error("--completion-interval must be between 0.2 and 3600 seconds")
    if not (0.0 < args.request_timeout <= 3600.0) or not (0.0 < args.stream_timeout <= 86400.0):
        parser.error("timeouts must be > 0 and bounded (request <= 3600s, stream <= 86400s)")
    return args


def main(argv: list[str] | None = None) -> int:
    try:
        args = parse_args(argv)
        if args.report:
            report_path = Path(args.report)
            if report_path.exists() and report_path.is_dir():
                raise ValueError(f"--report path is a directory: {report_path}")
            parent = report_path.parent
            if not parent.exists() or not parent.is_dir():
                raise ValueError(f"--report parent directory does not exist: {parent}")
            if not os.access(parent, os.W_OK):
                raise ValueError(f"--report parent directory is not writable: {parent}")
        report = run_probe(args)
    except ValueError as e:
        print(f"gateway-roll-probe: {e}", file=sys.stderr)
        return 2
    print(json.dumps(report, indent=2, sort_keys=True))
    if args.report:
        try:
            _write_report_atomic(args.report, report)
        except OSError as e:
            print(f"gateway-roll-probe: failed to write report: {e}", file=sys.stderr)
            return 2
    return 0 if report["pass"] else 1


if __name__ == "__main__":
    raise SystemExit(main())
