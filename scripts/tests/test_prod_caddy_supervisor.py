"""Runs the supervisor of the public listener from docker-compose.prod.yaml.

The script runs unchanged under /bin/sh (busybox ash in the image, dash on
the CI runner). Stubs stand in for the gateway (an HTTP server), wget (curl)
and caddy (a TCP listener that, like Caddy, stops listening on SIGTERM and
finishes its open connections first).
"""
from __future__ import annotations

import http.server
import os
import shutil
import signal
import socket
import subprocess
import sys
import tempfile
import textwrap
import threading
import time
import unittest
from pathlib import Path

import yaml

REPO_ROOT = Path(__file__).resolve().parents[2]
COMPOSE = REPO_ROOT / "deploy" / "tee" / "docker-compose.prod.yaml"
GATEWAY_ORIGIN = "http://172.30.250.3:9443"
SHELL = shutil.which("dash") or "/bin/sh"

FAKE_CADDY = """\
#!{python}
import os, signal, socket, sys, threading
assert sys.argv[1:] == ["run", "--config", "/etc/caddy/Caddyfile", "--adapter", "caddyfile"], sys.argv
srv = socket.socket()
srv.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
srv.bind(("127.0.0.1", int(os.environ["FAKE_CADDY_PORT"])))
srv.listen(64)
srv.settimeout(0.05)
with open(os.environ["FAKE_CADDY_LOG"], "a") as f:
    f.write("start %d\\n" % os.getpid())
stopping = threading.Event()
signal.signal(signal.SIGTERM, lambda *_: stopping.set())
def serve(conn):
    # Echoes until the client closes.
    while data := conn.recv(1024):
        conn.sendall(data)
    conn.close()
open_conns = []
while not stopping.is_set():
    try:
        conn, _ = srv.accept()
    except TimeoutError:
        continue
    conn.setblocking(True)
    t = threading.Thread(target=serve, args=(conn,), daemon=True)
    t.start()
    open_conns.append(t)
srv.close()
for t in open_conns:
    t.join()
with open(os.environ["FAKE_CADDY_LOG"], "a") as f:
    f.write("stop\\n")
"""

FAKE_WGET = """\
#!/bin/sh
# Takes exactly what the supervisor passes: -q -T SECONDS -O FILE URL
[ "$#" = 6 ] && [ "$1" = -q ] && [ "$2" = -T ] && [ "$4" = -O ] || exit 64
exec curl -q -s -f --max-time "$3" -o "$5" "$6"
"""


class _Gateway(http.server.ThreadingHTTPServer):
    daemon_threads = True
    ready = False
    door = "open\n"
    silent = False


class _GatewayHandler(http.server.BaseHTTPRequestHandler):
    def log_message(self, *_args) -> None:
        pass

    def do_GET(self) -> None:
        if self.server.silent:
            self.send_error(500)
            return
        code, body = 404, ""
        if self.path == "/readyz":
            code = 200 if self.server.ready else 503
        elif self.path == "/internal/front-door":
            code, body = 200, self.server.door
        self.send_response(code)
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body.encode())


class SupervisorTest(unittest.TestCase):
    def setUp(self) -> None:
        self.gw = _Gateway(("127.0.0.1", 0), _GatewayHandler)
        threading.Thread(target=self.gw.serve_forever, daemon=True).start()
        self.addCleanup(self.gw.server_close)
        self.addCleanup(self.gw.shutdown)
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        td = Path(tmp.name)
        self.log = td / "caddy.log"
        for name, text in (("caddy", textwrap.dedent(FAKE_CADDY).format(python=sys.executable)), ("wget", FAKE_WGET)):
            (td / name).write_text(text)
            (td / name).chmod(0o755)
        with socket.socket() as s:
            s.bind(("127.0.0.1", 0))
            self.port = s.getsockname()[1]

        service = yaml.safe_load(COMPOSE.read_text())["services"]["caddy"]
        self.assertEqual(service["command"][:2], ["/bin/sh", "-c"])
        script = service["command"][2].replace("$$", "$")
        self.assertEqual(script.count(GATEWAY_ORIGIN), 3)
        script = script.replace(GATEWAY_ORIGIN, f"http://127.0.0.1:{self.gw.server_port}")
        self.assertEqual(script.count("sleep 60"), 1)
        if self._testMethodName == "test_term_ends_an_endless_request":
            script = script.replace("sleep 60", "sleep 1")
        self.proc = subprocess.Popen(
            [SHELL, "-c", script],
            env={**os.environ, "PATH": f"{td}:{os.environ['PATH']}", "FAKE_CADDY_PORT": str(self.port), "FAKE_CADDY_LOG": str(self.log)},
            stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, start_new_session=True,
        )
        self.addCleanup(self._kill)

    def _kill(self) -> None:
        try:
            os.killpg(self.proc.pid, signal.SIGKILL)
        except (ProcessLookupError, PermissionError):
            pass
        self.proc.wait()

    def listening(self) -> bool:
        try:
            socket.create_connection(("127.0.0.1", self.port), timeout=1).close()
            return True
        except OSError:
            return False

    def wait_for(self, want: bool, seconds: float = 6) -> float:
        start = time.monotonic()
        while time.monotonic() - start < seconds:
            if self.listening() is want:
                return time.monotonic() - start
            time.sleep(0.02)
        self.fail(f"listener is {'closed' if want else 'open'} after {seconds}s")

    def events(self) -> list[str]:
        return [line.split()[0] for line in self.log.read_text().splitlines()] if self.log.exists() else []

    def caddy_pid(self) -> int:
        return int([line for line in self.log.read_text().splitlines() if line.startswith("start")][-1].split()[1])

    def test_never_listens_before_ready(self) -> None:
        time.sleep(2.5)
        self.assertFalse(self.listening())
        self.assertEqual(self.events(), [])
        self.gw.ready = True
        self.wait_for(True, 4)

    def test_closed_stops_new_connections_and_finishes_open_ones(self) -> None:
        self.gw.ready = True
        self.wait_for(True)
        conn = socket.create_connection(("127.0.0.1", self.port), timeout=5)
        conn.sendall(b"a")
        self.assertEqual(conn.recv(1), b"a")
        # The gateway gives up the primary role.
        self.gw.ready, self.gw.door = False, "closed\n"
        self.wait_for(False, 4)
        conn.sendall(b"b")
        self.assertEqual(conn.recv(1), b"b", "an open request was cut")
        self.assertEqual(self.events(), ["start"])
        conn.close()
        # It opens again only when this gateway is the primary again.
        time.sleep(2.5)
        self.assertFalse(self.listening())
        self.assertEqual(self.events(), ["start", "stop"])
        self.gw.ready, self.gw.door = True, "open\n"
        self.wait_for(True, 4)

    def test_a_stuck_client_does_not_keep_the_next_listener_closed(self) -> None:
        self.gw.ready = True
        self.wait_for(True)
        conn = socket.create_connection(("127.0.0.1", self.port), timeout=5)
        conn.sendall(b"a")
        self.assertEqual(conn.recv(1), b"a")
        self.gw.ready, self.gw.door = False, "closed\n"
        self.wait_for(False, 4)
        time.sleep(1.5)
        self.gw.silent = True  # the gateway restarts
        time.sleep(1.5)
        conn.sendall(b"b")
        self.assertEqual(conn.recv(1), b"b", "an open request was cut")
        self.gw.silent, self.gw.ready, self.gw.door = False, True, "open\n"
        self.wait_for(True, 5)  # the primary again
        self.assertEqual(self.events(), ["start", "start"])
        conn.close()

    def test_silent_or_unready_gateway_keeps_the_listener(self) -> None:
        self.gw.ready = True
        self.wait_for(True)
        self.gw.ready = False  # fenced: /readyz fails, the door stays open
        time.sleep(1.5)
        self.assertTrue(self.listening())
        self.gw.silent = True  # answers errors only
        time.sleep(2.5)
        self.assertTrue(self.listening())
        self.assertEqual(self.events(), ["start"])

    def test_restarts_a_crashed_caddy(self) -> None:
        self.gw.ready = True
        self.wait_for(True)
        os.kill(self.caddy_pid(), signal.SIGKILL)
        self.wait_for(False)
        self.wait_for(True)
        self.assertEqual(self.events(), ["start", "start"])

    def test_term_drains_and_exits(self) -> None:
        self.gw.ready = True
        self.wait_for(True)
        conn = socket.create_connection(("127.0.0.1", self.port), timeout=5)
        conn.sendall(b"a")
        self.assertEqual(conn.recv(1), b"a")
        self.proc.send_signal(signal.SIGTERM)
        self.wait_for(False, 4)
        self.assertIsNone(self.proc.poll(), "exited while a request was open")
        conn.sendall(b"b")
        self.assertEqual(conn.recv(1), b"b")
        conn.close()
        self.assertEqual(self.proc.wait(5), 0)
        self.assertEqual(self.events(), ["start", "stop"])

    def test_term_ends_an_endless_request(self) -> None:
        self.gw.ready = True
        self.wait_for(True)
        conn = socket.create_connection(("127.0.0.1", self.port), timeout=5)
        conn.sendall(b"a")
        self.assertEqual(conn.recv(1), b"a")
        self.proc.send_signal(signal.SIGTERM)
        # Caddy itself would wait for an hour; the container must not.
        self.assertEqual(self.proc.wait(5), 0)
        self.assertEqual(self.events(), ["start"])
        conn.close()

    def test_term_while_waiting_for_readiness(self) -> None:
        time.sleep(0.5)  # the trap is set
        self.proc.send_signal(signal.SIGTERM)
        self.assertEqual(self.proc.wait(4), 0)

    def test_term_during_a_closed_drain_still_waits(self) -> None:
        self.gw.ready = True
        self.wait_for(True)
        conn = socket.create_connection(("127.0.0.1", self.port), timeout=5)
        conn.sendall(b"a")
        self.assertEqual(conn.recv(1), b"a")
        self.gw.ready, self.gw.door = False, "closed\n"
        self.wait_for(False, 4)
        self.proc.send_signal(signal.SIGTERM)
        time.sleep(1)
        self.assertIsNone(self.proc.poll(), "exited while a request was open")
        conn.close()
        self.assertEqual(self.proc.wait(5), 0)
        self.assertEqual(self.events(), ["start", "stop"])


if __name__ == "__main__":
    unittest.main()
