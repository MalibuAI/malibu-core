#!/usr/bin/env python3
"""Hermetic tests for scripts/ops/gateway-roll-probe.py."""
from __future__ import annotations

import http.server
import json
import os
import socket
import subprocess
import tempfile
import threading
import unittest
from pathlib import Path

REPO_ROOT = Path(__file__).resolve().parents[2]
SCRIPT = REPO_ROOT / "scripts" / "ops" / "gateway-roll-probe.py"


def _free_port() -> int:
    with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as s:
        s.bind(("127.0.0.1", 0))
        return s.getsockname()[1]


class _MockServer(http.server.ThreadingHTTPServer):
    daemon_threads = True
    healthz_status = 200
    stream_done = True
    seen_req_ids: list[str] = []


class _Handler(http.server.BaseHTTPRequestHandler):
    def log_message(self, _fmt, *_args) -> None:
        pass

    def do_GET(self) -> None:
        if self.path == "/healthz":
            if getattr(self.server, "healthz_redirect", False):
                self.send_response(302)
                self.send_header("Location", "http://127.0.0.1:9/trap")
                self.end_headers()
                return
            self.send_response(self.server.healthz_status)
            self.send_header("Content-Type", "application/json")
            self.end_headers()
            self.wfile.write(getattr(self.server, "healthz_body", b'{"status":"ok"}'))
            return
        if self.path == "/v1/models":
            self.send_response(getattr(self.server, "models_status", 200))
            self.send_header("Content-Type", "application/json")
            self.end_headers()
            self.wfile.write(getattr(self.server, "models_body", b'{"object":"list","data":[{"id":"test-model"}]}'))
            return
        self.send_response(404)
        self.end_headers()

    def do_POST(self) -> None:
        if self.path != "/v1/chat/completions":
            self.send_response(404)
            self.end_headers()
            return
        length = int(self.headers.get("Content-Length", "0"))
        body = json.loads(self.rfile.read(length).decode("utf-8"))
        req_id = self.headers.get("X-Request-ID", "")
        if req_id:
            self.server.seen_req_ids.append(req_id)
        if self.headers.get("Authorization") != "Bearer test-probe-secret":
            self.send_response(401)
            self.end_headers()
            return
        if body.get("stream"):
            self.send_response(200)
            self.send_header("Content-Type", "text/event-stream")
            self.end_headers()
            self.wfile.write(b'data: {"choices":[{"delta":{"content":"1 "}}]}\n\n')
            self.wfile.flush()
            if getattr(self.server, "stream_pause_s", 0.0) > 0:
                import time
                time.sleep(self.server.stream_pause_s)
            if self.server.stream_done:
                self.wfile.write(b"data: [DONE]\n\n")
                self.wfile.flush()
            return
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.end_headers()
        self.wfile.write(b'{"id":"cmpl_1","choices":[{"message":{"content":"ok"}}]}')


class GatewayRollProbeTest(unittest.TestCase):
    def _start_server(self, healthz_status: int = 200, stream_done: bool = True) -> tuple[_MockServer, str]:
        srv = _MockServer(("127.0.0.1", 0), _Handler)
        srv.healthz_status = healthz_status
        srv.stream_done = stream_done
        srv.seen_req_ids = []
        t = threading.Thread(target=srv.serve_forever, daemon=True)
        t.start()
        self.addCleanup(srv.shutdown)
        self.addCleanup(srv.server_close)
        return srv, f"http://127.0.0.1:{srv.server_port}"

    def test_pass_with_healthz_completion_and_stream(self) -> None:
        srv, url = self._start_server(healthz_status=200, stream_done=True)
        with tempfile.TemporaryDirectory() as tmp:
            report_path = Path(tmp) / "report.json"
            key_path = Path(tmp) / "probe.key"
            key_path.write_text("test-probe-secret\n", encoding="utf-8")
            proc = subprocess.run(
                [
                    "python3", str(SCRIPT),
                    "--url", url,
                    "--duration", "0.5",
                    "--healthz-interval", "0.1",
                    "--completion-interval", "0.25",
                    "--model", "test-model",
                    "--stream-model", "test-model",
                    "--api-key-file", str(key_path),
                    "--report", str(report_path),
                ],
                capture_output=True,
                text=True,
            )
            self.assertEqual(proc.returncode, 0, proc.stderr + proc.stdout)
            rep = json.loads(report_path.read_text(encoding="utf-8"))
            self.assertTrue(rep["pass"])
            self.assertGreaterEqual(rep["healthz"]["ok_200"], 1)
            self.assertEqual(rep["healthz"]["refused"], 0)
            self.assertTrue(rep["models"]["enabled"])
            self.assertGreaterEqual(rep["models"]["ok_200"], 1)
            self.assertEqual(rep["models"]["http_5xx"], 0)
            self.assertGreaterEqual(rep["completions"]["ok_200"], 1)
            self.assertEqual(rep["streams"]["completed_done"], 1)
            self.assertNotIn("test-probe-secret", report_path.read_text(encoding="utf-8"))
            self.assertTrue(set(rep["completions"]["request_ids"]).issubset(set(srv.seen_req_ids)))

    def test_fail_on_5xx_healthz(self) -> None:
        _srv, url = self._start_server(healthz_status=503)
        proc = subprocess.run(
            ["python3", str(SCRIPT), "--url", url, "--duration", "0.3", "--healthz-interval", "0.1"],
            capture_output=True,
            text=True,
        )
        self.assertEqual(proc.returncode, 1)
        rep = json.loads(proc.stdout)
        self.assertFalse(rep["pass"])
        self.assertGreaterEqual(rep["healthz"]["http_5xx"], 1)

    def test_fail_on_connection_refused(self) -> None:
        port = _free_port()
        proc = subprocess.run(
            ["python3", str(SCRIPT), "--url", f"http://127.0.0.1:{port}", "--duration", "0.3", "--healthz-interval", "0.1"],
            capture_output=True,
            text=True,
        )
        self.assertEqual(proc.returncode, 1)
        rep = json.loads(proc.stdout)
        self.assertFalse(rep["pass"])
        self.assertGreaterEqual(rep["healthz"]["refused"], 1)

    def test_fail_on_truncated_stream(self) -> None:
        _srv, url = self._start_server(healthz_status=200, stream_done=False)
        env = {**os.environ, "MALIBU_PROBE_API_KEY": "test-probe-secret"}
        proc = subprocess.run(
            [
                "python3", str(SCRIPT),
                "--url", url,
                "--duration", "0.3",
                "--healthz-interval", "0.1",
                "--stream-model", "test-model",
            ],
            capture_output=True,
            text=True,
            env=env,
        )
        self.assertEqual(proc.returncode, 1)
        rep = json.loads(proc.stdout)
        self.assertFalse(rep["pass"])
        self.assertEqual(rep["streams"]["failed"], 1)
        self.assertEqual(rep["streams"]["completed_done"], 0)

    def test_rejects_redirects_non_json_healthz_nan_timeout_and_bad_url(self) -> None:
        srv, url = self._start_server(healthz_status=200)
        srv.healthz_redirect = True
        proc = subprocess.run(
            ["python3", str(SCRIPT), "--url", url, "--duration", "0.3", "--healthz-interval", "0.1"],
            capture_output=True,
            text=True,
        )
        self.assertEqual(proc.returncode, 1)
        rep = json.loads(proc.stdout)
        self.assertFalse(rep["pass"])
        self.assertGreaterEqual(rep["healthz"]["non_2xx"], 1)

        srv.healthz_redirect = False
        srv.healthz_body = b"<html>maintenance</html>"
        proc2 = subprocess.run(
            ["python3", str(SCRIPT), "--url", url, "--duration", "0.3", "--healthz-interval", "0.1"],
            capture_output=True,
            text=True,
        )
        self.assertEqual(proc2.returncode, 1)
        self.assertFalse(json.loads(proc2.stdout)["pass"])

        # Non-finite timeout and non-loopback http:// rejected.
        for bad_args in (
            ["--url", url, "--request-timeout=nan"],
            ["--url", url, "--stream-timeout=inf"],
            ["--url", "http://example.com", "--duration", "0.3"],
            ["--url", f"{url}/extra", "--duration", "0.3"],
        ):
            r = subprocess.run(["python3", str(SCRIPT), *bad_args], capture_output=True, text=True)
            self.assertEqual(r.returncode, 2, bad_args)

    def test_rejects_multiline_api_key_without_leaking_secret(self) -> None:
        _srv, url = self._start_server(healthz_status=200)
        with tempfile.TemporaryDirectory() as tmp:
            key_path = Path(tmp) / "bad.key"
            key_path.write_text("secret-line-1\nsecret-line-2\n", encoding="utf-8")
            r = subprocess.run(
                [
                    "python3", str(SCRIPT),
                    "--url", url,
                    "--duration", "0.3",
                    "--model", "test-model",
                    "--api-key-file", str(key_path),
                ],
                capture_output=True,
                text=True,
            )
            self.assertEqual(r.returncode, 2)
            self.assertNotIn("secret-line-1", r.stdout + r.stderr)
            self.assertNotIn("secret-line-2", r.stdout + r.stderr)

    def test_sse_stream_survives_pause_over_500ms(self) -> None:
        srv, url = self._start_server(healthz_status=200, stream_done=True)
        srv.stream_pause_s = 0.8
        env = {**os.environ, "MALIBU_PROBE_API_KEY": "test-probe-secret"}
        proc = subprocess.run(
            [
                "python3", str(SCRIPT),
                "--url", url,
                "--duration", "1.2",
                "--healthz-interval", "0.2",
                "--stream-model", "test-model",
                "--stream-timeout", "5.0",
            ],
            capture_output=True,
            text=True,
            env=env,
        )
        self.assertEqual(proc.returncode, 0, proc.stderr + proc.stdout)
        rep = json.loads(proc.stdout)
        self.assertTrue(rep["pass"])
        self.assertEqual(rep["streams"]["completed_done"], 1)

    def test_fail_on_fenced_503_models_while_healthz_200(self) -> None:
        srv, url = self._start_server(healthz_status=200)
        srv.models_status = 503
        srv.models_body = b'{"error":{"message":"briefly handing over"}}'
        proc = subprocess.run(
            ["python3", str(SCRIPT), "--url", url, "--duration", "0.3", "--healthz-interval", "0.1", "--models-interval", "0.1"],
            capture_output=True,
            text=True,
        )
        self.assertEqual(proc.returncode, 1)
        rep = json.loads(proc.stdout)
        self.assertFalse(rep["pass"])
        self.assertGreaterEqual(rep["healthz"]["ok_200"], 1)
        self.assertGreaterEqual(rep["models"]["http_5xx"], 1)

    def test_no_models_opt_out(self) -> None:
        srv, url = self._start_server(healthz_status=200)
        srv.models_status = 503
        proc = subprocess.run(
            ["python3", str(SCRIPT), "--url", url, "--duration", "0.3", "--healthz-interval", "0.1", "--no-models"],
            capture_output=True,
            text=True,
        )
        self.assertEqual(proc.returncode, 0, proc.stderr + proc.stdout)
        rep = json.loads(proc.stdout)
        self.assertTrue(rep["pass"])
        self.assertFalse(rep["models"]["enabled"])
        self.assertEqual(rep["models"]["total"], 0)


if __name__ == "__main__":
    unittest.main()
