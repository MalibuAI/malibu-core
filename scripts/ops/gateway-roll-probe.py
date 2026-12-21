#!/usr/bin/env python3
"""External zero-downtime probe harness for rolling gateway deploys.

Probes `<url>/healthz` continuously (and optionally runs authenticated
non-streaming chat completions and long-lived SSE streams) to prove 0 refused
connections, 0 TLS errors, 0 timeouts, and 0 5xx/non-2xx responses across a
gateway handoff. Stdlib only; API keys are never logged or written to reports.
"""
from __future__ import annotations

import argparse
import datetime as dt
import http.client
import json
import os
import signal
import socket
import ssl
import sys
import threading
import time
import urllib.error
import urllib.parse
import urllib.request
import uuid

MAX_FAILURE_SAMPLES = 20
MAX_REQUEST_IDS = 5000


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


def _read_api_key(key_file: str | None) -> str:
    if key_file:
        with open(key_file, encoding="utf-8") as f:
            return f.read().strip()
    return os.environ.get("MALIBU_PROBE_API_KEY", "").strip()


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
        with urllib.request.urlopen(req, timeout=timeout) as resp:
            _ = resp.read(16 * 1024)
            ms = (time.monotonic() - t0) * 1000.0
            if resp.status == 200:
                return "ok", 200, ms, ""
            return "non_2xx", resp.status, ms, f"HTTP {resp.status}"
    except urllib.error.HTTPError as e:
        ms = (time.monotonic() - t0) * 1000.0
        kind = "http_5xx" if e.code >= 500 else "non_2xx"
        return kind, e.code, ms, f"HTTP {e.code}"
    except Exception as e:
        ms = (time.monotonic() - t0) * 1000.0
        return _classify_exception(e), 0, ms, f"{type(e).__name__}: {e}"


def _probe_completion(base_url: str, api_key: str, model: str, req_id: str, timeout: float) -> tuple[bool, int, float, str]:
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
            "X-Malibu-Request-Id": req_id,
        },
        method="POST",
    )
    t0 = time.monotonic()
    try:
        with urllib.request.urlopen(req, timeout=timeout) as resp:
            _ = resp.read(64 * 1024)
            ms = (time.monotonic() - t0) * 1000.0
            return resp.status == 200, resp.status, ms, "" if resp.status == 200 else f"HTTP {resp.status}"
    except urllib.error.HTTPError as e:
        ms = (time.monotonic() - t0) * 1000.0
        return False, e.code, ms, f"HTTP {e.code}"
    except Exception as e:
        ms = (time.monotonic() - t0) * 1000.0
        return False, 0, ms, f"{type(e).__name__}: {e}"


def _probe_stream(base_url: str, api_key: str, model: str, req_id: str, timeout: float) -> tuple[bool, int, str]:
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
            "X-Malibu-Request-Id": req_id,
        },
        method="POST",
    )
    saw_done = False
    try:
        with urllib.request.urlopen(req, timeout=timeout) as resp:
            if resp.status != 200:
                return False, resp.status, f"HTTP {resp.status}"
            while True:
                raw_line = resp.readline(256 * 1024)
                if not raw_line:
                    break
                line = raw_line.decode("utf-8", errors="replace").strip()
                if line == "data: [DONE]":
                    saw_done = True
                    break
            if not saw_done:
                return False, resp.status, "stream ended before data: [DONE]"
            return True, resp.status, ""
    except urllib.error.HTTPError as e:
        return False, e.code, f"HTTP {e.code}"
    except Exception as e:
        return False, 0, f"{type(e).__name__}: {e}"


def _write_report_atomic(path: str, report: dict[str, object]) -> None:
    tmp = f"{path}.tmp.{os.getpid()}"
    with open(tmp, "w", encoding="utf-8") as f:
        json.dump(report, f, indent=2, sort_keys=True)
        f.write("\n")
    os.replace(tmp, path)


def run_probe(args: argparse.Namespace) -> dict[str, object]:
    base_url = args.url.rstrip("/")
    parsed = urllib.parse.urlsplit(base_url)
    if parsed.scheme not in ("http", "https") or not parsed.netloc or parsed.username or parsed.password:
        raise ValueError("--url must be an http(s):// origin without userinfo")

    api_key = ""
    if args.model or args.stream_model:
        api_key = _read_api_key(args.api_key_file)
        if not api_key:
            raise ValueError("--model / --stream-model requires --api-key-file or MALIBU_PROBE_API_KEY")

    run_id = uuid.uuid4().hex[:10]
    stop_event = threading.Event()
    lock = threading.Lock()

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
        stop_event.set()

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

    def _completion_loop():
        seq = 0
        while not stop_event.is_set():
            if deadline is not None and time.monotonic() >= deadline:
                break
            seq += 1
            req_id = f"roll-probe-{run_id}-c{seq}"
            ok, status, _ms, detail = _probe_completion(base_url, api_key, args.model, req_id, args.request_timeout)
            with lock:
                completions["total"] += 1
                if ok:
                    completions["ok_200"] += 1
                else:
                    completions["failed"] += 1
                if len(completions["request_ids"]) < MAX_REQUEST_IDS:
                    completions["request_ids"].append(req_id)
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
        req_id = f"roll-probe-{run_id}-s1"
        with lock:
            streams["started"] += 1
            streams["request_ids"].append(req_id)
        ok, status, detail = _probe_stream(base_url, api_key, args.stream_model, req_id, args.stream_timeout)
        with lock:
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
        if args.model:
            t_c = threading.Thread(target=_completion_loop, daemon=True)
            t_c.start()
            threads.append(t_c)
        if args.stream_model:
            t_s = threading.Thread(target=_stream_once, daemon=True)
            t_s.start()
            threads.append(t_s)
        for t in threads:
            while t.is_alive():
                t.join(timeout=0.5)
    finally:
        if threading.current_thread() is threading.main_thread():
            signal.signal(signal.SIGINT, prev_int)
            signal.signal(signal.SIGTERM, prev_term)

    ended_at = _now_iso()
    passed = (
        healthz["total"] > 0
        and healthz["refused"] == 0
        and healthz["tls_errors"] == 0
        and healthz["timeouts"] == 0
        and healthz["http_5xx"] == 0
        and healthz["non_2xx"] == 0
        and completions["failed"] == 0
        and streams["failed"] == 0
        and streams["completed_done"] == streams["started"]
    )
    return {
        "run_id": run_id,
        "url": base_url,
        "started_at": started_at,
        "ended_at": ended_at,
        "pass": passed,
        "healthz": {
            **healthz,
            "p50_ms": _percentile(healthz_latencies, 0.5),
            "p95_ms": _percentile(healthz_latencies, 0.95),
            "max_ms": round(max(healthz_latencies), 2) if healthz_latencies else None,
            "failures": healthz_failures,
        },
        "completions": {
            **completions,
            "failures": completion_failures,
        },
        "streams": {
            **streams,
            "failures": stream_failures,
        },
    }


def parse_args(argv: list[str] | None = None) -> argparse.Namespace:
    parser = argparse.ArgumentParser(description="External zero-downtime probe harness for gateway rolling deploys.")
    parser.add_argument("--url", required=True, help="Target gateway origin (e.g. https://api.malibu.tech)")
    parser.add_argument("--duration", type=float, default=60.0, help="Probe duration in seconds (1..7200)")
    parser.add_argument("--until-signal", action="store_true", help="Run until SIGINT/SIGTERM instead of fixed duration")
    parser.add_argument("--healthz-interval", type=float, default=1.0, help="Seconds between /healthz probes (>= 0.1)")
    parser.add_argument("--completion-interval", type=float, default=5.0, help="Seconds between completion probes (>= 0.5)")
    parser.add_argument("--model", default="", help="Optional model ID for periodic non-streaming completions")
    parser.add_argument("--stream-model", default="", help="Optional model ID for one SSE stream completion check")
    parser.add_argument("--api-key-file", default="", help="File containing probe API key (else MALIBU_PROBE_API_KEY)")
    parser.add_argument("--request-timeout", type=float, default=15.0, help="Timeout for /healthz and completion requests")
    parser.add_argument("--stream-timeout", type=float, default=240.0, help="Timeout for the SSE stream check")
    parser.add_argument("--report", default="", help="Optional path to write JSON report atomically")
    args = parser.parse_args(argv)
    if not args.until_signal and not (0.2 <= args.duration <= 7200.0):
        parser.error("--duration must be between 0.2 and 7200 seconds")
    if args.healthz_interval < 0.05:
        parser.error("--healthz-interval must be >= 0.05")
    if args.completion_interval < 0.2:
        parser.error("--completion-interval must be >= 0.2")
    if args.request_timeout <= 0 or args.stream_timeout <= 0:
        parser.error("timeouts must be > 0")
    return args


def main(argv: list[str] | None = None) -> int:
    try:
        args = parse_args(argv)
        report = run_probe(args)
    except ValueError as e:
        print(f"gateway-roll-probe: {e}", file=sys.stderr)
        return 2
    if args.report:
        _write_report_atomic(args.report, report)
    print(json.dumps(report, indent=2, sort_keys=True))
    return 0 if report["pass"] else 1


if __name__ == "__main__":
    raise SystemExit(main())
