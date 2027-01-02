#!/usr/bin/env python3
"""Hermetic tests for scripts/ops/gateway-roll.sh."""
from __future__ import annotations

import sys
import hashlib
import base64
import http.server
import json
import os
import re
import signal
import socket
import subprocess
import tempfile
import threading
import time
import unittest
from pathlib import Path

from scripts.tests.enclave_manifest_fixture import INSTANCE, ManifestFixture, release, worker_info

REPO_ROOT = Path(__file__).resolve().parents[2]
SCRIPT = REPO_ROOT / "scripts" / "ops" / "gateway-roll.sh"


_STAND_IN_POLICY = b"{}"


def _stand_in_policy_path(td: Path) -> str:
    """A PATH whose python3 shows check_env_file.py the prod compose file with
    the hash of _STAND_IN_POLICY: the bytes behind the committed hash are
    private. Everything else runs unchanged."""
    prod = (REPO_ROOT / "deploy" / "tee" / "docker-compose.prod.yaml").read_text(encoding="utf-8")
    copy = td / "compose-with-stand-in-policy.yaml"
    copy.write_text(re.sub(r'(TEE_ROUTER_UPSTREAM_POLICY_SHA256: ")[0-9a-f]{64}"',
                           lambda m: m.group(1) + hashlib.sha256(_STAND_IN_POLICY).hexdigest() + '"', prod),
                    encoding="utf-8")
    bindir = td / "bin"
    bindir.mkdir()
    shim = bindir / "python3"
    shim.write_text(f"""#!/usr/bin/env bash
if [[ "$*" == *check_env_file.py*docker-compose.prod.yaml* ]]; then
  exec "{sys.executable}" "$1" "$2" "{copy}" "$4"
fi
exec "{sys.executable}" "$@"
""", encoding="utf-8")
    shim.chmod(0o755)
    return f"{bindir}{os.pathsep}{os.environ['PATH']}"


def _make_fake_env(compose_path: Path, out_path: Path) -> None:
    text = compose_path.read_text(encoding="utf-8")
    names = sorted(set(re.findall(r"(?<!\$)\$\{([A-Z][A-Z0-9_]*):\?", text)))
    opt_names = sorted(set(re.findall(r"(?<!\$)\$\{([A-Z][A-Z0-9_]*):-\}", text)))
    lines = []
    if "malibu-core-tee-router-attested@" in text:
        lines += ["DSTACK_DOCKER_REGISTRY=ghcr.io", "DSTACK_DOCKER_USERNAME=u", "DSTACK_DOCKER_PASSWORD=p"]
    for n in names:
        if n == "TEE_ROUTER_UPSTREAM_POLICY_B64":
            lines.append(f"{n}={base64.b64encode(_STAND_IN_POLICY).decode()}")
        elif n == "ROUTER_BACKEND_MODELS_YAML_B64":
            lines.append(f"{n}={base64.b64encode(b'  models: []').decode()}")
        elif n == "MALIBU_SUPPORT_WEBHOOK_URL":
            lines.append(f"{n}=https://support.example.com/hook")
        elif n.startswith("MALIBU_SUPPORT_"):
            lines.append(f"{n}={n.lower()}-" + ("a" * 32))
        elif n in ("GATEWAY_ADMIN_KEY", "GATEWAY_REPLICATION_KEY", "GATEWAY_ADMIN_READ_KEY"):
            lines.append(f"{n}={n.lower()}-" + ("k" * 32))
        elif n == "APPATTEST_GUEST_APP_IDS":
            lines.append(f"{n}=ABCDE12345.tech.malibu.ios")
        else:
            value = "https://peer.example.invalid:9444" if n == "MACPROVIDER_GATEWAY_PEER_URL" else "dummy-value"
            lines.append(f"{n}={value}")
    for n in opt_names:
        lines.append(f"{n}=")
    out_path.write_text("\n".join(lines) + "\n", encoding="utf-8")


# The key variables the script reads, emptied so a caller's shell cannot leak in.
_NO_KEY_ENV = {
    "GATEWAY_OPERATOR_KEY": "",
    "GATEWAY_REPLICATION_KEY": "",
    "GATEWAY_ADMIN_READ_KEY": "",
    "MALIBU_GATEWAY_LOCK_OWNER": "",
    "ANTIGRAVITY_CONVERSATION_ID": "",
    "_MALIBU_LOCK_NONCE": "",
}


class _MockPrimary(http.server.ThreadingHTTPServer):
    daemon_threads = True
    fenced = False
    journal_quarantined = 0
    quarantine_note = ""
    last_auth = ""
    prepare_fails = False
    # "" / "before" (refused before the fence) / "draining" (refused fenced)
    adoption_pending = ""
    last_body = b""
    # Bearer values accepted per route class; tests narrow these.
    control_auth = frozenset({"Bearer op-secret-token"})
    status_auth = frozenset({"Bearer op-secret-token"})

    def __init__(self, *args, **kwargs) -> None:
        super().__init__(*args, **kwargs)
        self.requests: list[tuple[str, str, str]] = []


class _PrimaryHandler(http.server.BaseHTTPRequestHandler):
    def log_message(self, _fmt, *_args) -> None:
        pass

    def _reply(self, code: int, body: dict) -> None:
        self.send_response(code)
        self.send_header("Content-Type", "application/json")
        self.end_headers()
        self.wfile.write(json.dumps(body).encode("utf-8"))

    def do_GET(self) -> None:
        self.server.last_auth = self.headers.get("Authorization", "")
        self.server.requests.append(("GET", self.path, self.server.last_auth))
        if self.path == "/healthz":
            self._reply(200, {"status": "ok"})
            return
        if self.path == "/admin/replication/status":
            if self.server.last_auth not in self.server.status_auth:
                self._reply(401, {"ok": False})
                return
            self._reply(200, {
                "ok": True,
                "role": "primary",
                "fenced": self.server.fenced,
                "drained": self.server.fenced,
                "draining": False,
                "journal_pending": 0,
                "journal_quarantined": self.server.journal_quarantined,
                "journal_malformed": 0,
                "journal_torn_tails": 0,
                "sources": {"gateway": "abcd1234/5"},
            })
            return
        self._reply(404, {})

    def do_POST(self) -> None:
        self.server.last_auth = self.headers.get("Authorization", "")
        self.server.requests.append(("POST", self.path, self.server.last_auth))
        if self.server.last_auth not in self.server.control_auth:
            self._reply(401, {"ok": False})
            return
        self.server.last_body = self.rfile.read(int(self.headers.get("Content-Length") or 0))
        if self.path == "/admin/replication/fence":
            if self.server.prepare_fails and b"skip_full_hash" not in self.server.last_body:
                self._reply(409, {"error": {"code": "replication_fence_prepare_failed"}})
                return
            if self.server.adoption_pending:
                fenced = self.server.adoption_pending in ("draining", "nofield")
                self.server.fenced = self.server.fenced or fenced
                self._reply(409, {
                    "ok": False,
                    "error": "journal_adoption_pending",
                    **({} if self.server.adoption_pending == "nofield" else {"fenced": self.server.fenced}),
                    "drained": False,
                    "journal_pending": 4,
                    "journal_quarantined": 0,
                    "journal_malformed": 0,
                    "journal_torn_tails": 0,
                    "journal_adoption": {"state": "pending", "unsealed": 3, "revalidate_remaining": 1, "quarantined": 0, "source_database": "0123456789ab"},
                })
                return
            if self.server.journal_quarantined:
                self.server.fenced = True
                self._reply(409, {
                    "ok": False,
                    "error": "journal_quarantined",
                    "fenced": True,
                    "drained": True,
                    "in_flight": 0,
                    "background_writers_in_flight": 0,
                    "journal_pending": 0,
                    "journal_quarantined": self.server.journal_quarantined,
                    "journal_malformed": 0,
                    "journal_torn_tails": 0,
                    **({"journal_adoption": {"state": "done", "last_error": self.server.quarantine_note}} if self.server.quarantine_note else {}),
                })
                return
            self.server.fenced = True
            self._reply(200, {
                "ok": True,
                "fenced": True,
                "drained": True,
                "journal_pending": 0,
                "journal_quarantined": 0,
                "journal_malformed": 0,
                "journal_torn_tails": 0,
                **({"warnings": ["gateway: not tracked"]} if b"skip_full_hash" in self.server.last_body else {}),
            })
            return
        if self.path == "/admin/replication/unfence":
            self.server.fenced = False
            self._reply(200, {"ok": True, "fenced": False})
            return
        self._reply(404, {})


class GatewayRollScriptTest(unittest.TestCase):
    def setUp(self) -> None:
        lock_tmp = tempfile.TemporaryDirectory()
        self.addCleanup(lock_tmp.cleanup)
        self.lock_file = Path(lock_tmp.name) / "gateway-deploy.lock"

    def _lock_env(self, extra: dict[str, str] | None = None) -> dict[str, str]:
        return {
            **os.environ,
            **_NO_KEY_ENV,
            "MALIBU_GATEWAY_DEPLOY_LOCK": str(self.lock_file),
            **(extra or {}),
        }

    def _start_primary(self, quarantined: int = 0) -> tuple[_MockPrimary, str]:
        srv = _MockPrimary(("127.0.0.1", 0), _PrimaryHandler)
        srv.journal_quarantined = quarantined
        t = threading.Thread(target=srv.serve_forever, daemon=True)
        t.start()
        self.addCleanup(srv.shutdown)
        self.addCleanup(srv.server_close)
        return srv, f"http://127.0.0.1:{srv.server_port}"

    def test_refuses_cvms_stop_in_standby_hook_and_phala_bin(self) -> None:
        for flag, val in (
            ("--standby-exec-cmd", "phala cvms stop abc-123"),
            ("--standby-exec-cmd", "npx phala cvms stop abc-123"),
            ("--standby-exec-cmd", 'phala "cvms" stop abc-123'),
            ("--standby-exec-cmd", "phala cvms --yes stop abc-123"),
            ("--standby-exec-cmd", "phala deploy --confirm-data-wipe"),
            ("--standby-exec-cmd", "docker compose down -v"),
            ("--standby-exec-cmd", "docker compose down --remove-orphans -v"),
            ("--phala-bin", "phala cvms stop"),
        ):
            with self.subTest(flag=flag, val=val):
                proc = subprocess.run(
                    ["bash", str(SCRIPT), "--mode", "preflight", flag, val],
                    capture_output=True,
                    text=True,
                    env=self._lock_env(),
                )
                self.assertNotEqual(proc.returncode, 0)
                self.assertIn("refused", proc.stderr)

    def test_fence_checks_all_four_journal_counters(self) -> None:
        srv, url = self._start_primary(quarantined=2)
        with tempfile.TemporaryDirectory() as tmp:
            key_file = Path(tmp) / "op.key"
            key_file.write_text("op-secret-token\n", encoding="utf-8")
            proc = subprocess.run(
                [
                    "bash", str(SCRIPT),
                    "--mode", "fence",
                    "--primary-instance-url", url,
                    "--primary-operator-key-file", str(key_file),
                    "--allow-transition-key",
                ],
                capture_output=True,
                text=True,
                env=self._lock_env(),
            )
            self.assertNotEqual(proc.returncode, 0)
            self.assertIn("journal_quarantined=2", proc.stderr)
            self.assertIn("primary remains FENCED", proc.stderr)
            self.assertNotIn("op-secret-token", proc.stdout + proc.stderr)
            self.assertIn("sending the transition key (class: single operator key) to the primary", proc.stderr)

            srv.journal_quarantined = 0
            ok = subprocess.run(
                [
                    "bash", str(SCRIPT),
                    "--mode", "fence",
                    "--primary-instance-url", url,
                    "--primary-operator-key-file", str(key_file),
                    "--allow-transition-key",
                ],
                capture_output=True,
                text=True,
                env=self._lock_env(),
            )
            self.assertEqual(ok.returncode, 0, ok.stderr)
            self.assertIn("all 4 journal counters == 0", ok.stdout)

    def test_fence_refused_before_fencing(self) -> None:
        srv, url = self._start_primary()
        srv.prepare_fails = True
        with tempfile.TemporaryDirectory() as tmp:
            key_file = Path(tmp) / "op.key"
            key_file.write_text("op-secret-token\n", encoding="utf-8")
            cmd = ["bash", str(SCRIPT), "--mode", "fence", "--primary-instance-url", url,
                   "--primary-operator-key-file", str(key_file), "--allow-transition-key"]
            proc = subprocess.run(cmd, capture_output=True, text=True, env=self._lock_env())
            self.assertNotEqual(proc.returncode, 0)
            self.assertIn("it is NOT fenced", proc.stderr)
            self.assertNotIn("remains FENCED", proc.stderr)
            self.assertNotIn(b"skip_full_hash", srv.last_body)

            ok = subprocess.run([*cmd, "--skip-full-hash"], capture_output=True, text=True,
                                env=self._lock_env())
            self.assertEqual(ok.returncode, 0, ok.stderr)
            self.assertIn("WARNING: gateway: not tracked", ok.stderr)
            self.assertEqual(json.loads(srv.last_body), {"drain_timeout_seconds": 45, "skip_full_hash": True})

    def test_fence_refused_while_a_journal_adoption_is_pending(self) -> None:
        """409 journal_adoption_pending is not a fence of this run when the
        primary reports itself unfenced, and is one when it reports fenced."""
        srv, url = self._start_primary()
        with tempfile.TemporaryDirectory() as tmp:
            key_file = Path(tmp) / "op.key"
            key_file.write_text("op-secret-token\n", encoding="utf-8")
            cmd = ["bash", str(SCRIPT), "--mode", "fence", "--primary-instance-url", url,
                   "--primary-operator-key-file", str(key_file), "--allow-transition-key"]

            srv.adoption_pending = "before"
            proc = subprocess.run(cmd, capture_output=True, text=True, env=self._lock_env())
            self.assertEqual(proc.returncode, 1, proc.stderr)
            self.assertIn("journal_adoption_pending); it is NOT fenced and still serves", proc.stderr)
            self.assertIn("journal_adoption: state='pending', unsealed=3, revalidate_remaining=1, quarantined=0", proc.stderr)
            self.assertNotIn("remains FENCED", proc.stderr)
            self.assertNotIn("POST /admin/replication/fence returned HTTP 409", proc.stderr)
            self.assertFalse(srv.fenced)

            # Another refusal whose body merely mentions the code is not one.
            srv.adoption_pending = ""
            srv.journal_quarantined = 1
            srv.quarantine_note = "journal_adoption_pending"
            proc = subprocess.run(cmd, capture_output=True, text=True, env=self._lock_env())
            self.assertEqual(proc.returncode, 1, proc.stderr)
            self.assertIn("POST /admin/replication/fence returned HTTP 409", proc.stderr)
            self.assertNotIn("has not finished adopting", proc.stderr)
            srv.journal_quarantined, srv.fenced = 0, False

            srv.adoption_pending = "draining"
            proc = subprocess.run(cmd, capture_output=True, text=True, env=self._lock_env())
            self.assertEqual(proc.returncode, 1, proc.stderr)
            self.assertIn("(journal_adoption_pending) and did not report itself unfenced", proc.stderr)
            self.assertIn("primary remains FENCED", proc.stderr)
            self.assertNotIn("it is NOT fenced", proc.stderr)
            self.assertTrue(srv.fenced)

            # No fenced flag in the answer: not known unfenced.
            srv.adoption_pending, srv.fenced = "nofield", False
            proc = subprocess.run(cmd, capture_output=True, text=True, env=self._lock_env())
            self.assertEqual(proc.returncode, 1, proc.stderr)
            self.assertIn("did not report itself unfenced", proc.stderr)
            self.assertIn("primary remains FENCED", proc.stderr)

    def test_deploy_standby_stages_outside_deploy_tee_and_caps_marker_ttl(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            td = Path(tmp)
            env_file = td / "env.standby"
            _make_fake_env(REPO_ROOT / "deploy" / "tee" / "docker-compose.standby.yaml", env_file)
            log_file = td / "phala.log"
            stub = td / "phala-stub"
            stub.write_text(
                f"""#!/usr/bin/env bash
printf 'PWD=%s\\nARGS=%s\\n' "$PWD" "$*" >> "{log_file}"
""",
                encoding="utf-8",
            )
            stub.chmod(0o755)
            marker = td / "roll.json"
            proc = subprocess.run(
                [
                    "bash", str(SCRIPT),
                    "--mode", "deploy-standby",
                    "--standby-cvm-id", "cvm-standby-12345",
                    "--standby-env", str(env_file),
                    "--phala-bin", str(stub),
                    "--roll-marker", str(marker),
                    "--roll-marker-ttl", "9999",
                    "--roll-target", "cvmB",
                ],
                capture_output=True,
                text=True,
                env=self._lock_env(),
            )
            self.assertEqual(proc.returncode, 0, proc.stderr + proc.stdout)
            logged = log_file.read_text(encoding="utf-8")
            self.assertNotIn("deploy/tee", logged.splitlines()[0])
            self.assertNotIn("--confirm-data-wipe", logged)
            self.assertIn("--pre-launch-script pre-launch.sh", logged)
            self.assertIn("--cvm-id cvm-standby-12345", logged)
            self.assertIn("ttl=1200s", proc.stdout)
            self.assertFalse(marker.exists())

            # Failed deploy-standby must also clean up the roll marker.
            fail_stub = td / "phala-fail"
            fail_stub.write_text("#!/usr/bin/env bash\nexit 1\n", encoding="utf-8")
            fail_stub.chmod(0o755)
            fproc = subprocess.run(
                [
                    "bash", str(SCRIPT),
                    "--mode", "deploy-standby",
                    "--standby-cvm-id", "cvm-standby-12345",
                    "--standby-env", str(env_file),
                    "--phala-bin", str(fail_stub),
                    "--roll-marker", str(marker),
                    "--roll-target", "cvmB",
                ],
                capture_output=True,
                text=True,
                env=self._lock_env(),
            )
            self.assertNotEqual(fproc.returncode, 0)
            self.assertFalse(marker.exists(), "roll marker must be cleaned up on failure")

    def _run(self, *args: str, env: dict[str, str] | None = None) -> subprocess.CompletedProcess:
        return subprocess.run(["bash", str(SCRIPT), *args], capture_output=True, text=True,
                              env=self._lock_env(env), timeout=60)

    def test_control_calls_need_the_instance_url(self) -> None:
        srv, url = self._start_primary()
        with tempfile.TemporaryDirectory() as tmp:
            key_file = Path(tmp) / "op.key"
            key_file.write_text("op-secret-token\n", encoding="utf-8")
            keys = ["--primary-operator-key-file", str(key_file), "--allow-transition-key"]
            for mode in ("fence", "unfence", "demote-primary"):
                with self.subTest(mode=mode, case="public url only"):
                    proc = self._run("--mode", mode, "--primary-url", url, *keys)
                    self.assertNotEqual(proc.returncode, 0)
                    self.assertIn(f"--mode {mode} needs --primary-instance-url", proc.stderr)
                    self.assertIn("--primary-url is the public origin", proc.stderr)
                with self.subTest(mode=mode, case="no url"):
                    proc = self._run("--mode", mode, *keys)
                    self.assertNotEqual(proc.returncode, 0)
                    self.assertIn(f"--primary-instance-url is required for --mode {mode}", proc.stderr)
                with self.subTest(mode=mode, case="instance url equals public url"):
                    proc = self._run("--mode", mode, "--primary-url", url, "--primary-instance-url", url + "/",
                                     *keys)
                    self.assertNotEqual(proc.returncode, 0)
                    self.assertIn("not the public origin given as --primary-url", proc.stderr)
            # A roll is refused before anything is validated, deployed or fenced.
            for mode in ("roll", "rollback"):
                with self.subTest(mode=mode):
                    proc = self._run("--mode", mode, "--primary-url", url, "--from-ref", "HEAD", "--to-ref", "HEAD",
                                     "--standby-cvm-id", "cvm-standby-12345", *keys)
                    self.assertNotEqual(proc.returncode, 0)
                    self.assertIn(f"--mode {mode} needs --primary-instance-url", proc.stderr)
            self.assertEqual(srv.requests, [])
            self.assertFalse(srv.fenced)

    def test_scoped_keys_per_call(self) -> None:
        srv, url = self._start_primary()
        repl, mon = "Bearer replication-secret-token-0123456789abcdef", "Bearer monitor-secret-token-0123456789abcdef0123"
        srv.control_auth = frozenset({repl})
        srv.status_auth = frozenset({repl, mon})
        with tempfile.TemporaryDirectory() as tmp:
            repl_file = Path(tmp) / "replication.key"
            repl_file.write_text("replication-secret-token-0123456789abcdef\n", encoding="utf-8")
            mon_file = Path(tmp) / "monitor.key"
            mon_file.write_text("monitor-secret-token-0123456789abcdef0123\n", encoding="utf-8")
            keys = ["--replication-key-file", str(repl_file), "--monitor-key-file", str(mon_file)]

            # A monitor key alone never reaches a control route.
            proc = self._run("--mode", "fence", "--primary-instance-url", url, "--monitor-key-file", str(mon_file))
            self.assertNotEqual(proc.returncode, 0)
            self.assertIn("no key for control calls on the primary", proc.stderr)
            self.assertEqual(srv.requests, [])

            proc = self._run("--mode", "fence", "--primary-instance-url", url, *keys)
            self.assertEqual(proc.returncode, 0, proc.stderr)
            self.assertEqual(srv.requests, [("POST", "/admin/replication/fence", repl)])
            self.assertTrue(srv.fenced)

            # The status read before a demote-reset carries the monitor key.
            srv.requests.clear()
            proc = self._run("--mode", "demote-primary", "--primary-instance-url", url, "--dry-run", *keys)
            self.assertEqual(proc.returncode, 0, proc.stderr)
            self.assertEqual(srv.requests, [("GET", "/admin/replication/status", mon)])
            self.assertIn(f"DRY-RUN POST {url}/admin/replication/demote-reset", proc.stdout)

            # Without a monitor key the replication key reads status; keys may come from the environment.
            srv.requests.clear()
            proc = self._run("--mode", "demote-primary", "--primary-instance-url", url, "--dry-run",
                             env={"GATEWAY_REPLICATION_KEY": "replication-secret-token-0123456789abcdef"})
            self.assertEqual(proc.returncode, 0, proc.stderr)
            self.assertEqual(srv.requests, [("GET", "/admin/replication/status", repl)])

            srv.requests.clear()
            proc = self._run("--mode", "unfence", "--primary-instance-url", url,
                             env={"GATEWAY_REPLICATION_KEY": "replication-secret-token-0123456789abcdef",
                                  "GATEWAY_ADMIN_READ_KEY": "monitor-secret-token-0123456789abcdef0123"})
            self.assertEqual(proc.returncode, 0, proc.stderr)
            self.assertEqual(srv.requests, [("POST", "/admin/replication/unfence", repl)])
            self.assertFalse(srv.fenced)
            self.assertNotIn("secret-token", proc.stdout + proc.stderr)

    def _key_files(self, td: Path) -> dict[str, Path]:
        files = {}
        for name in ("primary-replication", "standby-replication", "primary-monitor", "standby-monitor",
                     "primary-single", "standby-single"):
            files[name] = td / f"{name}.key"
            files[name].write_text(self._key_value(name) + "\n", encoding="utf-8")
        return files

    @staticmethod
    def _key_value(name: str) -> str:
        return f"{name}-token-" + "0" * 24

    def test_refused_call_sends_no_stronger_or_other_target_key(self) -> None:
        """A stub that answers 401 to everything receives only the key of the
        call's own class for its own target, and the target's transition key
        only when that was allowed."""
        srv, url = self._start_primary()
        srv.control_auth = frozenset()
        srv.status_auth = frozenset()
        bearer = lambda name: "Bearer " + self._key_value(name)  # noqa: E731
        with tempfile.TemporaryDirectory() as tmp:
            files = self._key_files(Path(tmp))
            scoped = []
            for name in ("primary-replication", "standby-replication", "primary-monitor", "standby-monitor"):
                scoped += [f"--{name}-key-file", str(files[name])]
            ambient = {"GATEWAY_OPERATOR_KEY": "ambient-single-key-" + "9" * 24}

            status = ["--mode", "demote-primary", "--primary-instance-url", url, "--dry-run"]
            fence = ["--mode", "fence", "--primary-instance-url", url]
            unfence = ["--mode", "unfence", "--primary-instance-url", url]

            for label, args, want in (
                ("status read", status, [("GET", "/admin/replication/status", bearer("primary-monitor"))]),
                ("fence", fence, [("POST", "/admin/replication/fence", bearer("primary-replication"))]),
                ("unfence", unfence, [("POST", "/admin/replication/unfence", bearer("primary-replication"))]),
            ):
                with self.subTest(label, transition=False):
                    srv.requests.clear()
                    proc = self._run(*args, *scoped, env=ambient)
                    self.assertNotEqual(proc.returncode, 0)
                    self.assertIn("returned HTTP 401", proc.stderr)
                    self.assertEqual(srv.requests, want)
                    self.assertIn("GATEWAY_OPERATOR_KEY is set and is not read", proc.stderr)
                    self.assertNotIn("transition key", proc.stderr)
                    self.assertNotIn("-token-", proc.stdout + proc.stderr)
                    self.assertNotIn("ambient-single-key", proc.stdout + proc.stderr)

            transition = ["--primary-operator-key-file", str(files["primary-single"]),
                          "--standby-operator-key-file", str(files["standby-single"]), "--allow-transition-key"]
            for label, args, method, path, own in (
                ("status read", status, "GET", "/admin/replication/status", "primary-monitor"),
                ("fence", fence, "POST", "/admin/replication/fence", "primary-replication"),
            ):
                with self.subTest(label, transition=True):
                    srv.requests.clear()
                    proc = self._run(*args, *scoped, *transition, env=ambient)
                    self.assertNotEqual(proc.returncode, 0)
                    self.assertEqual(srv.requests, [(method, path, bearer(own)),
                                                    (method, path, bearer("primary-single"))])
                    self.assertEqual(proc.stderr.count("sending the transition key (class: single operator key) "
                                                       "to the primary"), 1, proc.stderr)
                    self.assertNotIn("-token-", proc.stdout + proc.stderr)

            # A generic key is used for a target only when that target has no key of its own.
            srv.requests.clear()
            proc = self._run(*fence, "--replication-key-file", str(files["standby-replication"]),
                             "--primary-replication-key-file", str(files["primary-replication"]))
            self.assertNotEqual(proc.returncode, 0)
            self.assertEqual([r[2] for r in srv.requests], [bearer("primary-replication")])

            # Without a monitor key the replication key reads status; with one, it is not sent.
            srv.requests.clear()
            proc = self._run(*status, "--primary-replication-key-file", str(files["primary-replication"]),
                             "--standby-monitor-key-file", str(files["standby-monitor"]))
            self.assertNotEqual(proc.returncode, 0)
            self.assertEqual([r[2] for r in srv.requests], [bearer("primary-replication")])
            self.assertFalse(srv.fenced)

    def test_key_sources_are_checked_once_at_startup(self) -> None:
        srv, url = self._start_primary()
        with tempfile.TemporaryDirectory() as tmp:
            td = Path(tmp)
            files = self._key_files(td)
            good = ["--primary-replication-key-file", str(files["primary-replication"])]
            fence = ["--mode", "fence", "--primary-instance-url", url]
            bad = td / "bad.key"
            bad.write_text('line"one-' + "0" * 32 + "\n", encoding="utf-8")
            spaced = td / "spaced.key"
            spaced.write_text("two words " + "0" * 32 + "\n", encoding="utf-8")
            empty = td / "empty.key"
            empty.write_text("\n", encoding="utf-8")
            short = td / "short.key"
            short.write_text("k" * 31 + "\n", encoding="utf-8")
            link = td / "link.key"
            link.symlink_to(files["standby-monitor"])
            missing = td / "missing.key"
            scoped_flags = ("--replication-key-file", "--monitor-key-file", "--primary-replication-key-file",
                            "--standby-replication-key-file", "--primary-monitor-key-file",
                            "--standby-monitor-key-file")
            # A bad file stops the run even when this call would not use it.
            for flag in scoped_flags:
                for path, want in ((bad, f"{flag}: key contains disallowed"),
                                   (spaced, f"{flag}: key contains disallowed"),
                                   (empty, f"{flag}: the key file is empty"),
                                   (short, f"{flag}: key is shorter than 32 bytes"),
                                   (link, f"{flag} must be a readable regular non-symlink file"),
                                   (missing, f"{flag} must be a readable regular non-symlink file")):
                    with self.subTest(flag=flag, file=path.name):
                        proc = self._run(*fence, *good, flag, str(path))
                        self.assertNotEqual(proc.returncode, 0)
                        self.assertIn(want, proc.stderr)
            for flag in ("--primary-operator-key-file", "--standby-operator-key-file"):
                for path, want in ((bad, f"{flag}: key contains disallowed"),
                                   (empty, f"{flag}: the key file is empty"),
                                   (link, f"{flag} must be a readable regular non-symlink file")):
                    with self.subTest(flag=flag, file=path.name):
                        proc = self._run(*fence, *good, flag, str(path), "--allow-transition-key")
                        self.assertNotEqual(proc.returncode, 0)
                        self.assertIn(want, proc.stderr)
                with self.subTest(flag=flag, case="needs the allow flag"):
                    proc = self._run(*fence, *good, flag, str(files["primary-single"]))
                    self.assertNotEqual(proc.returncode, 0)
                    self.assertIn("are used only with --allow-transition-key", proc.stderr)
            cases = (
                ([*good, "--operator-key-file", str(files["primary-single"])], {}, "--operator-key-file is no longer read"),
                ([*good, "--allow-transition-key"], {}, "--allow-transition-key needs --primary-operator-key-file"),
                ([], {"GATEWAY_REPLICATION_KEY": "k" * 31}, "GATEWAY_REPLICATION_KEY is shorter than 32 bytes"),
                (good, {"GATEWAY_ADMIN_READ_KEY": "two words " + "0" * 32}, "GATEWAY_ADMIN_READ_KEY contains disallowed"),
                ([], {"GATEWAY_OPERATOR_KEY": "ambient-single-key-" + "9" * 24}, "no key for control calls on the primary"),
                (["--standby-replication-key-file", str(files["standby-replication"])], {},
                 "no key for control calls on the primary"),
            )
            for args, env, want in cases:
                with self.subTest(want=want):
                    proc = self._run(*fence, *args, env=env)
                    self.assertNotEqual(proc.returncode, 0)
                    self.assertIn(want, proc.stderr)
            self.assertEqual(srv.requests, [])
            self.assertFalse(srv.fenced)

    def test_child_processes_do_not_inherit_keys(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            td = Path(tmp)
            env_file = td / "env.standby"
            _make_fake_env(REPO_ROOT / "deploy" / "tee" / "docker-compose.standby.yaml", env_file)
            seen_env = td / "child-env.txt"
            stub = td / "phala-stub"
            stub.write_text(f"#!/usr/bin/env bash\nenv > \"{seen_env}\"\n", encoding="utf-8")
            stub.chmod(0o755)
            names = ("GATEWAY_OPERATOR_KEY", "GATEWAY_REPLICATION_KEY", "GATEWAY_ADMIN_READ_KEY",
                     "GATEWAY_ADMIN_KEY", "COORDINATOR_OPERATOR_KEY")
            proc = self._run("--mode", "deploy-standby", "--standby-cvm-id", "cvm-standby-12345",
                             "--standby-env", str(env_file), "--phala-bin", str(stub),
                             env={n: f"child-env-probe-{n.lower()}-" + "7" * 24 for n in names})
            self.assertEqual(proc.returncode, 0, proc.stderr + proc.stdout)
            child = seen_env.read_text(encoding="utf-8")
            for n in names:
                self.assertNotIn(f"{n}=", child)
            self.assertNotIn("_MALIBU_LOCK_NONCE=", child)
            self.assertNotIn("child-env-probe", child + proc.stdout + proc.stderr)

    def test_roll_dry_run_and_rollback_override_refused(self) -> None:
        proc = subprocess.run(
            ["bash", str(SCRIPT), "--mode", "rollback", "--allow-one-way-migration"],
            capture_output=True,
            text=True,
            env=self._lock_env(),
        )
        self.assertNotEqual(proc.returncode, 0)
        self.assertIn("not allowed with --mode rollback", proc.stderr)

        with tempfile.TemporaryDirectory() as tmp:
            td = Path(tmp)
            st_env = td / "env.standby"
            pr_env = td / "env.prod"
            _make_fake_env(REPO_ROOT / "deploy" / "tee" / "docker-compose.standby.yaml", st_env)
            _make_fake_env(REPO_ROOT / "deploy" / "tee" / "docker-compose.prod.yaml", pr_env)
            # Same --prod-cvm-id and --standby-cvm-id must be refused.
            same_id = subprocess.run(
                [
                    "bash", str(SCRIPT),
                    "--mode", "roll",
                    "--primary-url", "https://api.malibu.tech",
                    "--primary-instance-url", "https://primary-instance.example.com",
                    "--from-ref", "HEAD",
                    "--to-ref", "HEAD",
                    "--standby-cvm-id", "cvm-same-12345",
                    "--prod-cvm-id", "cvm-same-12345",
                    "--standby-env", str(st_env),
                    "--prod-env", str(pr_env),
                    "--skip-public-check",
                    "--dry-run",
                ],
                capture_output=True,
                text=True,
                env=self._lock_env(),
            )
            self.assertNotEqual(same_id.returncode, 0)
            self.assertIn("must differ", same_id.stderr)

            dry = subprocess.run(
                [
                    "bash", str(SCRIPT),
                    "--mode", "roll",
                    "--primary-url", "https://api.malibu.tech",
                    "--primary-instance-url", "https://primary-instance.example.com",
                    "--from-ref", "HEAD",
                    "--to-ref", "HEAD",
                    "--standby-cvm-id", "cvm-standby-12345",
                    "--prod-cvm-id", "cvm-prod-67890",
                    "--standby-env", str(st_env),
                    "--prod-env", str(pr_env),
                    "--skip-public-check",
                    "--dry-run",
                ],
                capture_output=True,
                text=True,
                env=self._lock_env({"PATH": _stand_in_policy_path(td)}),
            )
            self.assertEqual(dry.returncode, 0, dry.stderr + dry.stdout)
            self.assertIn(f"--env-file {st_env}", dry.stdout)
            self.assertIn("-sync-final", dry.stdout)
            self.assertIn("-promote-dry-run", dry.stdout)
            self.assertIn("schema_rollback_safe=true", dry.stdout)

    def test_preflight_requires_the_same_relay_buyer_ref(self) -> None:
        secret_a = "0123456789abcdef" * 4
        secret_b = "fedcba9876543210" * 4
        base = "https://relay.example/_relay/video"

        def run(standby_vals: dict[str, str], prod_vals: dict[str, str]) -> subprocess.CompletedProcess:
            with tempfile.TemporaryDirectory() as tmp:
                td = Path(tmp)
                files = {}
                for role, vals in (("standby", standby_vals), ("prod", prod_vals)):
                    f = td / f"env.{role}"
                    _make_fake_env(REPO_ROOT / "deploy" / "tee" / f"docker-compose.{role}.yaml", f)
                    text = f.read_text(encoding="utf-8")
                    for k, v in vals.items():
                        text = re.sub(rf"^{k}=.*$", f"{k}={v}", text, flags=re.M)
                    f.write_text(text, encoding="utf-8")
                    files[role] = f
                return subprocess.run(
                    ["bash", str(SCRIPT), "--mode", "preflight", "--skip-public-check",
                     "--standby-env", str(files["standby"]), "--prod-env", str(files["prod"])],
                    capture_output=True, text=True, timeout=120,
                    env={**os.environ, **_NO_KEY_ENV, "PATH": _stand_in_policy_path(td)},
                )

        same = {"MALIBU_RELAY_BUYER_REF_SECRET": secret_a, "MALIBU_RELAY_BASE_URLS": base}
        proc = run(same, {**same, "MALIBU_RELAY_BASE_URLS": base + "/"})
        self.assertEqual(proc.returncode, 0, proc.stderr + proc.stdout)
        self.assertIn("secret fingerprint 98240764", proc.stdout)
        out = proc.stdout + proc.stderr
        self.assertNotIn(secret_a, out)
        for standby_vals, prod_vals, want in (
            (same, {**same, "MALIBU_RELAY_BUYER_REF_SECRET": secret_b}, "differs between the gateway env files"),
            (same, {"MALIBU_RELAY_BUYER_REF_SECRET": "", "MALIBU_RELAY_BASE_URLS": base}, "set in some gateway env files but not all"),
            (same, {**same, "MALIBU_RELAY_BASE_URLS": "https://relay2.example/_relay/video"}, "MALIBU_RELAY_BASE_URLS: differs"),
        ):
            with self.subTest(want=want):
                proc = run(standby_vals, prod_vals)
                out = proc.stdout + proc.stderr
                self.assertNotEqual(proc.returncode, 0, out)
                self.assertIn(want, out)
                self.assertIn("must carry the same MALIBU_RELAY_BUYER_REF_SECRET", out)
                self.assertNotIn(secret_a, out)
                self.assertNotIn(secret_b, out)

    def test_deploy_modes_compare_the_relay_buyer_ref_with_the_peer_env(self) -> None:
        secret_a = "0123456789abcdef" * 4
        secret_b = "fedcba9876543210" * 4
        base = "https://relay.example/_relay/video"
        with tempfile.TemporaryDirectory() as tmp:
            td = Path(tmp)
            path = _stand_in_policy_path(td)
            log_file = td / "phala.log"
            stub = td / "phala-stub"
            stub.write_text(f"#!/usr/bin/env bash\nprintf 'ARGS=%s\\n' \"$*\" >> \"{log_file}\"\n", encoding="utf-8")
            stub.chmod(0o755)

            def env_file(name: str, role: str, vals: dict[str, str]) -> Path:
                f = td / name
                _make_fake_env(REPO_ROOT / "deploy" / "tee" / f"docker-compose.{role}.yaml", f)
                text = f.read_text(encoding="utf-8")
                for k, v in vals.items():
                    text = re.sub(rf"^{k}=.*$", f"{k}={v}", text, flags=re.M)
                f.write_text(text, encoding="utf-8")
                return f

            same = {"MALIBU_RELAY_BUYER_REF_SECRET": secret_a, "MALIBU_RELAY_BASE_URLS": base}
            prod_a = env_file("a.env.prod", "prod", same)
            prod_a2 = env_file("b.env.prod", "prod", same)
            prod_b = env_file("c.env.prod", "prod", {**same, "MALIBU_RELAY_BUYER_REF_SECRET": secret_b})
            prod_empty = env_file("d.env.prod", "prod", {})
            standby_a = env_file("a.env.standby", "standby", same)
            standby_b = env_file("b.env.standby", "standby", {**same, "MALIBU_RELAY_BUYER_REF_SECRET": secret_b})
            # Outside the strict env syntax: a colon line hiding another
            # secret, and an open quote hiding a line.
            prod_colon = env_file("e.env.prod", "prod", {"MALIBU_RELAY_BUYER_REF_SECRET": ""})
            prod_colon.write_text(prod_colon.read_text(encoding="utf-8") + f"MALIBU_RELAY_BUYER_REF_SECRET: {secret_b}\n", encoding="utf-8")
            peer_hide = env_file("f.env.prod", "prod", same)
            peer_hide.write_text(peer_hide.read_text(encoding="utf-8") + f'NOTE="x\nMALIBU_RELAY_BUYER_REF_SECRET={secret_b}\n"\n',
                                 encoding="utf-8")

            def run(mode: str, *args: str) -> subprocess.CompletedProcess:
                if log_file.exists():
                    log_file.unlink()
                extra = (["--prod-cvm-id", "cvm-prod-12345", "--allow-unlisted-compose-hash"] if mode == "deploy-prod"
                         else ["--standby-cvm-id", "cvm-standby-12345"])
                return subprocess.run(["bash", str(SCRIPT), "--mode", mode, "--phala-bin", str(stub), *extra, *args],
                                      capture_output=True, text=True, timeout=120,
                                      env={**os.environ, **_NO_KEY_ENV, "PATH": path})

            refused = (
                ("deploy-prod", ["--prod-env", str(prod_a)], "give --peer-env"),
                ("deploy-prod", ["--prod-env", str(prod_a), "--peer-env", str(prod_b)], "differs between the gateway env files"),
                ("deploy-prod", ["--prod-env", str(prod_a), "--peer-env", str(prod_empty)], "set in some gateway env files but not all"),
                ("deploy-prod", ["--prod-env", str(prod_a), "--peer-env", str(prod_a2), "--standby-env", str(standby_b)],
                 "differs between the gateway env files"),
                ("deploy-prod", ["--prod-env", str(prod_a), "--peer-env", str(prod_a)], "--peer-env is the same file"),
                ("deploy-prod", ["--prod-env", str(prod_a), "--peer-env", str(td / "." / "a.env.prod")], "--peer-env is the same file"),
                ("deploy-prod", ["--prod-env", str(prod_colon)], "not a KEY=VALUE line"),
                ("deploy-prod", ["--prod-env", str(prod_a), "--peer-env", str(peer_hide)], "quote not closed on the same line"),
                ("deploy-standby", ["--standby-env", str(standby_a)], "give --peer-env"),
                ("deploy-standby", ["--standby-env", str(standby_a), "--peer-env", str(prod_b)], "differs between the gateway env files"),
            )
            for mode, args, want in refused:
                with self.subTest(mode=mode, want=want, n=len(args)):
                    proc = run(mode, *args)
                    out = proc.stdout + proc.stderr
                    self.assertNotEqual(proc.returncode, 0, out)
                    self.assertIn(want, out)
                    self.assertFalse(log_file.exists(), "nothing may be deployed")
                    self.assertNotIn(secret_a, out)
                    self.assertNotIn(secret_b, out)

            # Matching peer env: compared, fingerprint printed, deployed.
            for mode, args in (("deploy-standby", ["--standby-env", str(standby_a), "--peer-env", str(prod_a)]),
                               ("deploy-prod", ["--prod-env", str(prod_a), "--peer-env", str(prod_a2)])):
                with self.subTest(mode=mode, ok=True):
                    proc = run(mode, *args)
                    out = proc.stdout + proc.stderr
                    self.assertIn("secret fingerprint 98240764 in 2 env files", out)
                    self.assertTrue(log_file.exists(), out)
                    self.assertNotIn(secret_a, out)
            # No relay values: no peer env needed.
            proc = run("deploy-prod", "--prod-env", str(prod_empty))
            self.assertNotIn("give --peer-env", proc.stdout + proc.stderr)
            self.assertTrue(log_file.exists(), proc.stdout + proc.stderr)

    def test_bash_syntax(self) -> None:
        proc = subprocess.run(["bash", "-n", str(SCRIPT)], capture_output=True, text=True)
        self.assertEqual(proc.returncode, 0, proc.stderr)

    def test_roll_marker_ssh_validation_and_remote_lifecycle(self) -> None:
        for bad_args in (
            ["--roll-marker-ssh", "-oProxyCommand=id", "--roll-marker", "/run/malibu-gateway-roll.json"],
            ["--roll-marker-ssh", "bad host", "--roll-marker", "/run/malibu-gateway-roll.json"],
            ["--roll-marker-ssh", "monitor", "--roll-marker", "/run/../etc/passwd"],
            ["--roll-marker-ssh", "monitor"],
        ):
            with self.subTest(bad_args=bad_args):
                proc = subprocess.run(
                    ["bash", str(SCRIPT), "--mode", "preflight", *bad_args],
                    capture_output=True,
                    text=True,
                    env=self._lock_env(),
                )
                self.assertNotEqual(proc.returncode, 0)

        with tempfile.TemporaryDirectory() as tmp:
            td = Path(tmp)
            env_file = td / "env.standby"
            _make_fake_env(REPO_ROOT / "deploy" / "tee" / "docker-compose.standby.yaml", env_file)
            phala_stub = td / "phala-stub"
            phala_stub.write_text("#!/usr/bin/env bash\nexit 0\n", encoding="utf-8")
            phala_stub.chmod(0o755)
            ssh_log = td / "ssh.log"
            ssh_stub = td / "ssh-stub"
            ssh_stub.write_text(
                f"""#!/usr/bin/env bash
printf 'ARGS=%s\\n' "$*" >> "{ssh_log}"
cat > /dev/null
""",
                encoding="utf-8",
            )
            ssh_stub.chmod(0o755)
            proc = subprocess.run(
                [
                    "bash", str(SCRIPT),
                    "--mode", "deploy-standby",
                    "--standby-cvm-id", "cvm-standby-12345",
                    "--standby-env", str(env_file),
                    "--phala-bin", str(phala_stub),
                    "--ssh-bin", str(ssh_stub),
                    "--roll-marker", "/run/malibu-gateway-roll.json",
                    "--roll-marker-ssh", "ops-host",
                    "--roll-target", "cvmB",
                ],
                capture_output=True,
                text=True,
                env=self._lock_env(),
            )
            self.assertEqual(proc.returncode, 0, proc.stderr + proc.stdout)
            lines = ssh_log.read_text(encoding="utf-8").splitlines()
            self.assertEqual(len(lines), 2, f"expected remote write + remove, got: {lines}")
            self.assertIn("ops-host", lines[0])
            self.assertIn("ops-host", lines[1])
            self.assertIn("removed remote roll marker", proc.stdout)

    def test_zero_ssh_roll_end_to_end_and_demote_primary(self) -> None:
        self._zero_ssh_roll(rotate_keys=False)

    def test_zero_ssh_roll_across_a_key_change(self) -> None:
        self._zero_ssh_roll(rotate_keys=True)

    def test_zero_ssh_roll_proves_the_standby_control_key_before_fence(self) -> None:
        self._zero_ssh_roll(rotate_keys=True, standby_refuses_control=True)

    def test_roll_without_the_emergency_flag_is_refused_before_any_deploy(self) -> None:
        self._zero_ssh_roll(rotate_keys=False, gate="none")

    def test_zero_ssh_roll_warns_about_held_journal_mirrors(self) -> None:
        self._zero_ssh_roll(rotate_keys=False, held_mirrors=True)

    def test_zero_ssh_roll_refused_while_a_journal_adoption_is_pending(self) -> None:
        self._zero_ssh_roll(rotate_keys=False, pending_adoption=True)

    def test_roll_without_standby_url_refused_while_a_journal_adoption_is_pending(self) -> None:
        self._zero_ssh_roll(rotate_keys=False, pending_adoption=True, legacy=True)

    def test_roll_without_standby_url_deploys_the_standby_and_fences(self) -> None:
        self._zero_ssh_roll(rotate_keys=False, legacy=True)

    def _zero_ssh_roll(self, rotate_keys: bool, standby_refuses_control: bool = False, gate: str = "bypass",
                       held_mirrors: bool = False, pending_adoption: bool = False, legacy: bool = False) -> None:
        """With rotate_keys, an instance accepts the single key until it is
        redeployed and only the scoped keys afterwards. With
        standby_refuses_control, the standby already holds scoped keys, takes
        the monitor key on status and refuses the replication key given."""
        single = "Bearer op-secret-token"
        repl = "Bearer replication-secret-token-0123456789abcdef"
        mon = "Bearer monitor-secret-token-0123456789abcdef0123"
        accepted = {
            "old": {"status": {single}, "control": {single}},
            "new": {"status": {mon, repl}, "control": {repl}},
        }
        seen: list[tuple[str, str, str, str, bool]] = []
        events: list[str] = []
        state = {
            "a_role": "primary",
            "a_fenced": False,
            "a_demoted": False,
            "b_role": "standby",
            "b_fenced": False,
            "b_promoted": False,
            "public_target": "a",
            "a_keys": "old",
            "b_keys": "new" if standby_refuses_control else "old",
        }
        old_gens = {"gateway": "abcd1234/5", "seller": "ef001122/3"}
        new_gens = {"gateway": "abcd1234/7", "seller": "ef001122/5"}
        # Files the deploy stub writes; filled in below, before the script runs.
        flip_files: dict[str, Path] = {}
        flip_lock = threading.Lock()

        def apply_flips() -> None:
            """A deploy changes the instance before the deploy command returns:
            each request applies the stub's files first, so a key set or a role
            never changes between two requests of one call."""
            with flip_lock:
                redeployed_b = flip_files.get("redeployed_b")
                flip_a = flip_files.get("flip_a")
                flip_b = flip_files.get("flip_b")
                if rotate_keys and redeployed_b is not None and redeployed_b.exists():
                    state["b_keys"] = "new"
                if flip_a is not None and flip_a.exists():
                    if rotate_keys:
                        state["a_keys"] = "new"
                    state["a_role"] = "standby"
                if flip_b is not None and flip_b.exists():
                    state["b_role"] = "primary"
                    state["public_target"] = "b"

        def make_handler(which: str):
            class _H(http.server.BaseHTTPRequestHandler):
                def log_message(self, _fmt, *_args) -> None:
                    pass

                def _reply(self, code: int, body: dict) -> None:
                    self.send_response(code)
                    self.send_header("Content-Type", "application/json")
                    self.end_headers()
                    self.wfile.write(json.dumps(body).encode("utf-8"))

                def _target(self) -> str:
                    return state["public_target"] if which == "pub" else which

                def _authorized(self, kind: str) -> bool:
                    auth = self.headers.get("Authorization", "")
                    allowed = accepted[state[f"{self._target()}_keys"]][kind]
                    if standby_refuses_control and self._target() == "b":
                        allowed = {mon} if kind == "status" else set()
                    ok = auth in allowed
                    seen.append((which, self.command, self.path, auth, ok))
                    return ok

                def do_GET(self) -> None:
                    apply_flips()
                    t = self._target()
                    if self.path == "/healthz":
                        self._reply(200, {"status": "ok"})
                        return
                    if self.path == "/admin/replication/status":
                        if not self._authorized("status"):
                            self._reply(401, {"ok": False})
                            return
                        if state[f"{t}_role"] == "primary":
                            self._reply(200, {
                                "ok": True,
                                "role": "primary",
                                "fenced": state[f"{t}_fenced"],
                                "drained": state[f"{t}_fenced"],
                                "draining": False,
                                "demoted": state.get(f"{t}_demoted", False),
                                "journal_pending": 0,
                                "journal_quarantined": 0,
                                "journal_malformed": 0,
                                "journal_torn_tails": 0,
                                "sources": old_gens if t == "a" else new_gens,
                                **({"journal_adoption": {"state": "none", "held_mirror": True}} if held_mirrors else {}),
                                **({"journal_adoption": {"state": "pending", "unsealed": 2}} if pending_adoption else {}),
                            })
                            return
                        self._reply(200, {
                            "ok": True,
                            "role": "standby",
                            "manifest_parity": True,
                            "serving_parity": True,
                            "certs_parity": True,
                            "databases": {
                                "gateway": {"verified": True, "stopped": False},
                                "seller": {"verified": True, "stopped": False},
                            },
                            **({"journal_replica": {"held_for_adoption": True, "held_source_database": "0123456789ab"}} if held_mirrors else {}),
                        })
                        return
                    self._reply(404, {})

                def do_POST(self) -> None:
                    apply_flips()
                    if not self._authorized("control"):
                        self._reply(401, {"ok": False})
                        return
                    length = int(self.headers.get("Content-Length") or "0")
                    body = json.loads(self.rfile.read(length).decode("utf-8") or "{}")
                    if which == "a" and self.path == "/admin/replication/fence":
                        events.append("fence_a")
                        state["a_fenced"] = True
                        self._reply(200, {
                            "ok": True,
                            "fenced": True,
                            "drained": True,
                            "journal_pending": 0,
                            "journal_quarantined": 0,
                            "journal_malformed": 0,
                            "journal_torn_tails": 0,
                            "sources": old_gens,
                        })
                        return
                    if which == "b" and self.path == "/admin/replication/promote":
                        is_dry = bool(body.get("dry_run"))
                        events.append("promote_b_dry" if is_dry else "promote_b_live")
                        if not is_dry:
                            state["b_promoted"] = True
                        self._reply(200, {
                            "ok": True,
                            "dry_run": is_dry,
                            "promoted": not is_dry,
                            "databases": {"gateway": {"identity": {"generation": 6}}, "seller": {"identity": {"generation": 4}}},
                        })
                        return
                    if which == "a" and self.path == "/admin/replication/demote-reset":
                        if body.get("confirm") != "reset-fenced-primary" or body.get("expected_generations") != old_gens:
                            self._reply(409, {"ok": False})
                            return
                        events.append("demote_a")
                        state["a_demoted"] = True
                        self._reply(200, {"ok": True, "demoted": True, "removed_files": ["/var/lib/malibu-gateway/gateway.db"]})
                        return
                    self._reply(404, {})
            return _H

        def start(which: str) -> str:
            srv = http.server.ThreadingHTTPServer(("127.0.0.1", 0), make_handler(which))
            srv.daemon_threads = True
            t = threading.Thread(target=srv.serve_forever, daemon=True)
            t.start()
            self.addCleanup(srv.shutdown)
            self.addCleanup(srv.server_close)
            return f"http://127.0.0.1:{srv.server_port}"

        url_a = start("a")
        url_b = start("b")
        url_pub = start("pub")

        with tempfile.TemporaryDirectory() as tmp:
            td = Path(tmp)
            st_env = td / "env.standby"
            pr_env = td / "env.prod"
            a_st_env = td / "env.a.standby"
            _make_fake_env(REPO_ROOT / "deploy" / "tee" / "docker-compose.standby.yaml", st_env)
            _make_fake_env(REPO_ROOT / "deploy" / "tee" / "docker-compose.standby.yaml", a_st_env)
            _make_fake_env(REPO_ROOT / "deploy" / "tee" / "docker-compose.prod.yaml", pr_env)
            key_file = td / "op.key"
            key_file.write_text("op-secret-token\n", encoding="utf-8")
            key_args = ["--primary-operator-key-file", str(key_file), "--allow-transition-key"]
            if not standby_refuses_control:
                key_args += ["--standby-operator-key-file", str(key_file)]
            if rotate_keys:
                repl_file = td / "replication.key"
                repl_file.write_text("replication-secret-token-0123456789abcdef\n", encoding="utf-8")
                mon_file = td / "monitor.key"
                mon_file.write_text("monitor-secret-token-0123456789abcdef0123\n", encoding="utf-8")
                key_args += ["--replication-key-file", str(repl_file), "--monitor-key-file", str(mon_file)]
            marker = td / "roll.json"
            event_log = td / "events.log"
            phala_stub = td / "phala-stub"
            phala_stub.write_text(
                f"""#!/usr/bin/env bash
set -euo pipefail
args="$*"
if [[ "$args" == *"cvm-standby-b"* && -f docker-compose.standby.yaml ]]; then
  printf 'deploy_standby_b\\n' >> "{event_log}"
elif [[ "$args" == *"cvm-standby-b"* && -f docker-compose.prod.yaml ]]; then
  printf 'deploy_prod_b\\n' >> "{event_log}"
  curl -sS -X POST "http://127.0.0.1:1/noop" >/dev/null 2>&1 || true
elif [[ "$args" == *"cvm-prod-a"* && -f docker-compose.standby.yaml ]]; then
  printf 'deploy_standby_a\\n' >> "{event_log}"
fi
""",
                encoding="utf-8",
            )
            # The stub writes a file per deploy; the handlers read them on
            # every request (apply_flips).
            flip_b = td / "flip_b"
            flip_a = td / "flip_a"
            redeployed_b = td / "redeployed_b"
            flip_files.update(flip_b=flip_b, flip_a=flip_a, redeployed_b=redeployed_b)
            phala_stub.write_text(
                f"""#!/usr/bin/env bash
set -euo pipefail
args="$*"
if [[ "$args" == *"cvm-standby-b"* && -f docker-compose.standby.yaml ]]; then
  printf 'deploy_standby_b\\n' >> "{event_log}"
  touch "{redeployed_b}"
elif [[ "$args" == *"cvm-standby-b"* && -f docker-compose.prod.yaml ]]; then
  printf 'deploy_prod_b\\n' >> "{event_log}"
  touch "{flip_b}"
elif [[ "$args" == *"cvm-prod-a"* && -f docker-compose.standby.yaml ]]; then
  printf 'deploy_standby_a\\n' >> "{event_log}"
  touch "{flip_a}"
fi
""",
                encoding="utf-8",
            )
            phala_stub.chmod(0o755)
            fx = ManifestFixture()
            self.addCleanup(fx.close)
            gate_args = ["--manifest-url", fx.manifest_url]
            if gate == "bypass":
                gate_args.append("--allow-unlisted-compose-hash")
            proc = subprocess.run(
                [
                    "bash", str(SCRIPT),
                    "--mode", "roll",
                    *gate_args,
                    "--primary-url", url_pub,
                    "--primary-instance-url", url_a,
                    *([] if legacy else ["--standby-url", url_b]),
                    "--from-ref", "HEAD",
                    "--to-ref", "HEAD",
                    "--prod-cvm-id", "cvm-prod-a",
                    "--standby-cvm-id", "cvm-standby-b",
                    "--prod-env", str(pr_env),
                    "--standby-env", str(st_env),
                    *([] if legacy else ["--former-primary-standby-env", str(a_st_env)]),
                    *key_args,
                    "--phala-bin", str(phala_stub),
                    "--roll-marker", str(marker),
                    "--skip-public-check",
                ],
                capture_output=True,
                text=True,
                timeout=60,
                env=self._lock_env({**fx.env(), "PATH": _stand_in_policy_path(td)}),
            )
            if gate == "none":
                self.assertNotEqual(proc.returncode, 0, proc.stderr + proc.stdout)
                self.assertIn("--mode roll puts a compose live that cannot be checked", proc.stderr)
                self.assertEqual(events, [])
                self.assertFalse(event_log.exists() and event_log.read_text(encoding="utf-8").strip())
                return
            self.assertIn("WARNING: --allow-unlisted-compose-hash: --mode roll puts a compose live", proc.stderr)
            if pending_adoption:
                self.assertNotEqual(proc.returncode, 0, proc.stderr + proc.stdout)
                self.assertIn("journal_adoption.state=pending", proc.stderr)
                self.assertIn("Nothing was deployed or fenced", proc.stderr)
                self.assertEqual(events, [])
                self.assertFalse(state["a_fenced"])
                self.assertFalse(event_log.exists() and event_log.read_text(encoding="utf-8").strip())
                return
            if legacy:
                # No hook: the run stops after the standby deploy and the fence.
                self.assertNotEqual(proc.returncode, 0, proc.stderr + proc.stdout)
                self.assertIn("standby fenced and updated", proc.stderr)
                self.assertEqual(events, ["fence_a"])
                self.assertEqual(event_log.read_text(encoding="utf-8").splitlines(), ["deploy_standby_b"])
                return
            if standby_refuses_control:
                self.assertNotEqual(proc.returncode, 0, proc.stderr + proc.stdout)
                self.assertIn("the control key for the standby was not accepted", proc.stderr)
                self.assertIn("nothing was fenced", proc.stderr)
                self.assertEqual(events, [])
                self.assertFalse(state["a_fenced"])
                self.assertFalse([r for r in seen if r[1] == "POST"], seen)
                self.assertEqual(event_log.read_text(encoding="utf-8").splitlines(), ["deploy_standby_b"])
                return
            self.assertEqual(proc.returncode, 0, proc.stderr + proc.stdout)
            self.assertEqual(events, ["fence_a", "promote_b_dry", "promote_b_live", "demote_a"])
            held_primary = "WARNING: primary holds a settlement journal mirror kept while it was a standby"
            held_standby = "WARNING: standby holds a settlement journal mirror awaiting adoption (held_source_database='0123456789ab')"
            if held_mirrors:
                self.assertIn(held_primary, proc.stderr)
                self.assertIn(held_standby, proc.stderr)
            else:
                self.assertNotIn(held_primary, proc.stderr)
                self.assertNotIn(held_standby, proc.stderr)
            self.assertEqual(
                event_log.read_text(encoding="utf-8").splitlines(),
                ["deploy_standby_b", "deploy_prod_b", "deploy_standby_a"],
            )
            self.assertIn("5/5 fresh connections matched promoted primary", proc.stdout)
            self.assertFalse(marker.exists())
            for secret in ("op-secret-token", "replication-secret-token-0123456789abcdef", "monitor-secret-token-0123456789abcdef0123"):
                self.assertNotIn(secret, proc.stdout + proc.stderr)
            # Control calls go to an instance URL only, and never carry the monitor key.
            posts = [r for r in seen if r[1] == "POST"]
            self.assertTrue(posts)
            self.assertFalse([r for r in posts if r[0] == "pub"], posts)
            self.assertFalse([r for r in posts if r[3] == mon], posts)
            self.assertFalse([r for r in seen if r[0] == "pub" and r[2] != "/admin/replication/status"], seen)
            if rotate_keys:
                # The first key tried is the scoped one; the single key is the
                # repeat for an instance that has not been redeployed yet.
                self.assertEqual({r[3] for r in posts if r[4]}, {single, repl})
                self.assertEqual({r[3] for r in posts if not r[4]}, {repl})
                self.assertIn((mon, True), {(r[3], r[4]) for r in seen if r[1] == "GET"})
                # The control key is proven on both instances before the fence.
                first_post = seen.index(posts[0])
                proofs = {(r[0], r[3]) for r in seen[:first_post] if r[1] == "GET" and r[4] and r[3] != mon}
                self.assertLessEqual({("b", repl), ("a", single)}, proofs)
                self.assertIn("sending the transition key (class: single operator key) to the primary", proc.stderr)
                self.assertIn("control key accepted on the standby", proc.stdout)
            else:
                self.assertEqual({r[3] for r in seen}, {single})
                self.assertTrue(all(r[4] for r in seen), seen)

            # Standalone demote-primary refuses unfenced target.
            state["a_role"] = "primary"
            state["a_fenced"] = False
            unf = subprocess.run(
                [
                    "bash", str(SCRIPT),
                    "--mode", "demote-primary",
                    "--primary-instance-url", url_a,
                    *key_args,
                ],
                capture_output=True,
                text=True,
                env=self._lock_env(),
            )
            self.assertNotEqual(unf.returncode, 0)
            self.assertIn("fenced+drained", unf.stderr)


class _Pair:
    """Two gateways with the automatic role, a (primary) and b (standby), and
    the public origin in front of them. The fault hooks change one answer."""

    KEY = "Bearer replication-secret-token-0123456789abcdef"
    OLD = {"gateway": "abcd1234/5", "seller": "ef001122/3"}
    NEW = {"gateway": "abcd1234/6", "seller": "ef001122/4"}

    def __init__(self) -> None:
        self.role = {"a": "primary", "b": "standby"}
        self.sources = {"a": dict(self.OLD), "b": dict(self.NEW)}
        self.fenced = {"a": False, "b": False}
        self.demoted = False
        self.promoted = self.paused = self.halted = False
        self.automatic = {"a": True, "b": True}
        self.events: list[str] = []
        self.promote_faults: list[str] = []
        self.demote_faults: list[str] = []
        self.settling = 0  # status reads until a held gateway settled its answers
        self.resetting = 0  # status reads until a running demote-reset is done
        self.fence_fault = ""
        self.adoption = ""  # journal_adoption.state the primary reports
        self.unreachable = False
        self.new_listener = True  # the public listener of b
        self.accepted: set[str] = set()
        self.reads = 0

    def status(self, which: str) -> dict:
        auto = {"automatic_role": True} if self.automatic[which] else {}
        if self.role[which] == "held":
            self.settling = max(self.settling - 1, 0)
            return {"ok": True, "role": "held", "reason": "superseded", "answers_pending": self.settling > 0,
                    "sources": self.sources[which], **auto}
        if self.role[which] == "primary":
            running = which == "a" and self.resetting > 0
            if running:
                self.resetting -= 1
                if self.resetting == 0:
                    self.role["a"], self.demoted = "standby", True
                    self.promoted = self.paused = self.halted = False
            return {"ok": True, "role": "primary", "fenced": self.fenced[which], "drained": self.fenced[which],
                    "hold": {"held": 3, "held_bytes": 70, "held_total": 9, "refused": 1, "forwards": 2, "forwarded_total": 4},
                    "running_answers": 7, "draining": False, "demoting": running, "demoted": False, "demote_running": running, "journal_pending": 0,
                    "journal_quarantined": 0, "journal_malformed": 0, "journal_torn_tails": 0,
                    "sources": self.sources[which], **auto,
                    **({"journal_adoption": {"state": self.adoption}} if self.adoption else {})}
        return {"ok": True, "role": "standby", "manifest_parity": True, "serving_parity": True, "certs_parity": True,
                "promoted": self.promoted, "follower_paused": self.paused, "follower_halted": self.halted,
                "databases": {n: {"verified": True, "stopped": False, "verified_at": self.verified_at()} for n in self.OLD}, **auto}

    def verified_at(self) -> str:
        # A pass follows the preparation.
        if "prepare_a" in self.events:
            self.reads += 1
        return f"pass-{min(self.reads // 6, 1)}"

    def finish_promotion(self) -> None:
        self.role["b"], self.promoted = "primary", True

    def post(self, which: str, path: str, body: dict) -> tuple[int, dict] | None:
        """Returns the answer, or None for a dropped connection."""
        op = path.removeprefix("/admin/replication/")
        if op == "fence" and body.get("prepare_only"):
            self.events.append(f"prepare_{which}")
            if self.fence_fault == "no_standby":
                return 409, {"error": {"code": "replication_peer_not_standby"}}
            if self.fence_fault == "prepare":
                return 409, {"error": {"code": "replication_fence_prepare_failed"}}
            if self.fence_fault == "adoption":
                return 409, {"ok": False, "error": "journal_adoption_pending", "fenced": False,
                             "journal_adoption": {"state": "pending", "unsealed": 2}}
            return 200, {"ok": True, "prepared": True, "fenced": False}
        self.events.append(f"{op}_{which}")
        if which == "a" and op == "fence":
            self.fenced["a"] = True
            if self.fence_fault == "slow":
                time.sleep(1.5)
                return 200, {"ok": True, "fenced": True, "drained": False}
            if self.fence_fault == "drain_timeout":
                return 409, {"ok": False, "error": "drain_timeout", "fenced": True, "drained": False}
            return 200, {"ok": True, "fenced": True, "drained": True, "journal_pending": 0, "journal_quarantined": 0,
                         "journal_malformed": 0, "journal_torn_tails": 0, "sources": self.sources["a"]}
        if which == "a" and op == "unfence":
            if self.role["b"] == "primary":
                return 409, {"ok": False}
            if self.unreachable and not body.get("force"):
                return 409, {"error": {"code": "replication_peer_unclear"}}
            self.fenced["a"] = False
            return 200, {"ok": True, "fenced": False}
        if which == "b" and op == "promote" and self.role["b"] == "standby":
            if not self.fenced["a"] and body.get("sync_final"):
                return 409, {"ok": False}
            fault = self.promote_faults.pop(0) if self.promote_faults else ""
            if fault == "refused":
                return 409, {"ok": False, "error": {"code": "sync_final_failed"}}
            if fault == "lost_before":
                return None
            if fault == "lost_after":
                self.finish_promotion()
                return None
            if fault == "partial":
                self.halted = True
                return 500, {"ok": False, "promoted": False}
            if fault == "hangs":
                self.paused = True
                time.sleep(1.5)
                return None
            if self.halted and body.get("sync_final"):
                return 409, {"ok": False, "error": {"code": "follower_halted_partial_promote"}}
            self.finish_promotion()
            return 200, {"ok": True, "dry_run": False, "promoted": True}
        if which == "a" and op == "demote-reset":
            if body.get("expected_generations") != self.OLD or self.role["b"] != "primary" or not (self.fenced["a"] or self.role["a"] == "held"):
                return 409, {"ok": False}
            self.accepted = {k for k in ("accept_pending_journal", "force") if body.get(k) is True}
            fault = self.demote_faults.pop(0) if self.demote_faults else ""
            if self.role["a"] == "held" and self.settling:
                return 409, {"error": {"code": "replication_journal_not_empty"}}
            if fault == "crash":
                self.role["a"], self.settling = "held", 12
                return None
            if fault == "busy":
                return 500, {"ok": False}
            if fault in ("still_running", "answers"):
                self.resetting = 12  # more reads than there are attempts
                return None if fault == "still_running" else (202, {"ok": True, "demoted": False, "demote_running": True, "running_answers": 7})
            self.role["a"], self.demoted = "standby", True
            self.promoted = self.paused = self.halted = False
            return None if fault == "lost_after" else (200, {"ok": True, "demoted": True, "removed_files": ["x"]})
        return 404, {}


class SwitchModeTest(unittest.TestCase):
    def setUp(self) -> None:
        self.pair = pair = _Pair()
        turn = [0]

        def make_handler(which: str):
            class _H(http.server.BaseHTTPRequestHandler):
                def log_message(self, _fmt, *_args) -> None:
                    pass

                def _send(self, answer: tuple[int, dict] | None) -> None:
                    if answer is None:
                        self.connection.shutdown(socket.SHUT_RDWR)
                        self.close_connection = True
                        return
                    self.send_response(answer[0])
                    self.end_headers()
                    self.wfile.write(json.dumps(answer[1]).encode())

                def do_GET(self) -> None:
                    target = which
                    if which == "pub":
                        # Every connection lands on an instance with a listener.
                        up = [w for w in "ab" if pair.role[w] == "primary" and (w == "a" or pair.new_listener)]
                        turn[0] += 1
                        target = up[turn[0] % len(up)]
                    if self.path == "/healthz":
                        self._send((200, {}))
                    elif self.headers.get("Authorization") != pair.KEY:
                        self._send((401, {}))
                    else:
                        self._send((200, pair.status(target)) if self.path == "/admin/replication/status" else (404, {}))

                def do_POST(self) -> None:
                    raw = self.rfile.read(int(self.headers.get("Content-Length") or 0))
                    if self.headers.get("Authorization") != pair.KEY:
                        self._send((401, {}))
                        return
                    self._send(pair.post(which, self.path, json.loads(raw or b"{}")))
            return _H

        self.urls = {}
        for which in ("a", "b", "pub"):
            srv = http.server.ThreadingHTTPServer(("127.0.0.1", 0), make_handler(which))
            srv.daemon_threads = True
            threading.Thread(target=srv.serve_forever, daemon=True).start()
            self.addCleanup(srv.server_close)
            self.addCleanup(srv.shutdown)
            self.urls[which] = f"http://127.0.0.1:{srv.server_port}"
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.key = Path(tmp.name) / "replication.key"
        self.key.write_text(self.pair.KEY.removeprefix("Bearer ") + "\n")
        self.marker = Path(tmp.name) / "marker.json"
        self.lock_file = Path(tmp.name) / "gateway-deploy.lock"
        # The standby's guest agent and a signed manifest that lists it.
        self.fx = ManifestFixture()
        self.addCleanup(self.fx.close)
        info, self.standby_compose = worker_info()
        self.fx.extra["/prpc/Worker.Info"] = info
        self.fx.publish([release(self.standby_compose), release("aa" * 32, "previous")])
        self.gate = ["--manifest-url", self.fx.manifest_url,
                     "--target-attestation-url", f"{self.fx.origin}/prpc/Worker.Info", "--standby-instance-id", INSTANCE]

    def start(self, *extra: str, mode: str = "switch", gate: list[str] | None = None) -> subprocess.Popen:
        return subprocess.Popen(
            ["bash", str(SCRIPT), "--mode", mode, "--primary-url", self.urls["pub"],
             "--primary-instance-url", self.urls["a"], "--standby-url", self.urls["b"],
             "--replication-key-file", str(self.key), "--roll-marker", str(self.marker),
             *(self.gate if gate is None and mode == "switch" else gate or []), *extra],
            stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True,
            env={**os.environ, **_NO_KEY_ENV, **self.fx.env(), "MALIBU_GATEWAY_DEPLOY_LOCK": str(self.lock_file)},
        )

    def switch(self, *extra: str, mode: str = "switch", gate: list[str] | None = None) -> tuple[int, str]:
        proc = self.start(*extra, mode=mode, gate=gate)
        out, err = proc.communicate(timeout=60)
        self.assertNotIn(self.pair.KEY.split()[1], out + err)
        self.assertFalse(self.marker.exists())
        return proc.returncode, out + err

    def assert_switched(self, rc: int, out: str) -> None:
        self.assertEqual(rc, 0, out)
        self.assertEqual(self.pair.role, {"a": "standby", "b": "primary"})
        self.assertIn("switch complete", out)
        self.assertIn("5/5 fresh connections matched promoted primary", out)
        self.assertNotIn("unfence_a", self.pair.events)
        self.assertIn(self.HOLD, out)

    HOLD = "requests held by the old primary: held=3 held_bytes=70 held_total=9 refused=1 forwards=2 forwarded_total=4"

    def assert_undone(self, rc: int, out: str) -> None:
        self.assertNotEqual(rc, 0, out)
        self.assertEqual(self.pair.role, {"a": "primary", "b": "standby"})
        self.assertFalse(self.pair.fenced["a"], out)
        self.assertIn("switch aborted; the primary serves again", out)
        self.assertLess(out.index(self.HOLD), out.index("switch aborted"))

    def test_switch(self) -> None:
        rc, out = self.switch()
        self.assert_switched(rc, out)
        self.assertEqual(self.pair.events, ["prepare_a", "fence_a", "promote_b", "demote-reset_a"])

    def assert_gate_refused(self, rc: int, out: str) -> None:
        self.assertNotEqual(rc, 0, out)
        self.assertEqual(self.pair.events, [])
        self.assertEqual(self.pair.role, {"a": "primary", "b": "standby"})
        self.assertFalse(self.pair.fenced["a"])

    def test_switch_passes_the_manifest_gate(self) -> None:
        rc, out = self.switch()
        self.assert_switched(rc, out)
        self.assertIn(f"target compose_hash={self.standby_compose}", out)
        self.assertIn("enclave release manifest gate passed for --mode switch", out)
        self.assertLess(out.index("gate passed"), out.index("switch complete"))

    def test_unlisted_standby_is_not_switched_to(self) -> None:
        self.fx.publish([release("aa" * 32)])
        rc, out = self.switch()
        self.assert_gate_refused(rc, out)
        self.assertIn("compose_hash is not listed", out)
        self.assertIn("--mode manifest-publish", out)
        self.assertIn("--mode switch refused by the enclave release manifest gate (rc=10)", out)

    def test_bad_manifest_signature_or_fetch_failure_is_not_switched_to(self) -> None:
        self.fx.publish([release(self.standby_compose)], key=self.fx.deny_key)
        rc, out = self.switch()
        self.assert_gate_refused(rc, out)
        self.assertIn("does not verify under the pinned release-manifest key", out)
        self.fx.publish([release(self.standby_compose)])
        self.fx.missing = {"/.well-known/malibu-enclave-releases.json.sig"}
        rc, out = self.switch()
        self.assert_gate_refused(rc, out)
        self.assertIn("rc=3", out)

    def test_switch_without_a_target_measurement_is_refused(self) -> None:
        rc, out = self.switch(gate=[])
        self.assert_gate_refused(rc, out)
        self.assertIn("needs the target's measurement", out)
        rc, out = self.switch("--dry-run", gate=[])
        self.assertEqual(rc, 0, out)
        self.assertIn("DRY-RUN enclave release manifest gate not run", out)

    def test_measurement_of_another_cvm_is_refused(self) -> None:
        info, compose = worker_info(instance="ef" * 20)
        self.fx.extra["/prpc/Worker.Info"] = info
        self.fx.publish([release(compose)])
        rc, out = self.switch("--allow-unlisted-compose-hash")
        self.assert_gate_refused(rc, out)
        self.assertIn("not the expected", out)
        rc, out = self.switch(gate=["--manifest-url", self.fx.manifest_url, "--target-attestation-url",
                                    f"{self.fx.origin}/prpc/Worker.Info"])
        self.assert_gate_refused(rc, out)
        self.assertIn("needs the standby's dstack instance id", out)
        rc, out = self.switch(gate=["--manifest-url", self.fx.manifest_url, "--target-compose-hash", compose,
                                    "--standby-instance-id", INSTANCE])
        self.assert_gate_refused(rc, out)
        self.assertIn("not --target-compose-hash", out)

    def test_emergency_bypass_switches_loudly(self) -> None:
        self.fx.publish([release("aa" * 32)])
        rc, out = self.switch("--allow-unlisted-compose-hash")
        self.assert_switched(rc, out)
        self.assertIn("WARNING: --allow-unlisted-compose-hash", out)
        self.assertIn("Update Malibu to keep chatting", out)

    def test_revoked_standby_is_refused_even_with_the_bypass(self) -> None:
        self.fx.deny([self.standby_compose])
        rc, out = self.switch("--allow-unlisted-compose-hash")
        self.assert_gate_refused(rc, out)
        self.assertIn("revoked in the signed deny list", out)

    def test_without_a_new_public_listener_nothing_is_demoted(self) -> None:
        self.pair.new_listener = False
        rc, out = self.switch()
        self.assertNotEqual(rc, 0, out)
        self.assertIn("the public origin does not reach the new primary", out)
        self.assertEqual(self.pair.events, ["prepare_a", "fence_a", "promote_b"])

    def test_dry_run_changes_nothing(self) -> None:
        rc, out = self.switch("--dry-run")
        self.assertEqual(rc, 0, out)
        self.assertEqual(self.pair.events, [])

    def test_refuses_without_the_automatic_role(self) -> None:
        for which in ("a", "b"):
            with self.subTest(which):
                self.pair.automatic = {"a": True, "b": True, which: False}
                rc, out = self.switch()
                self.assertNotEqual(rc, 0)
                self.assertIn("does not run with the automatic role", out)
                self.assertEqual(self.pair.events, [])

    def test_lost_promote_answer(self) -> None:
        self.pair.promote_faults = ["lost_after"]
        rc, out = self.switch()
        self.assert_switched(rc, out)
        self.assertEqual(self.pair.events.count("promote_b"), 1)

    def test_promote_that_never_arrived_is_sent_again(self) -> None:
        self.pair.promote_faults = ["lost_before"]
        rc, out = self.switch()
        self.assert_switched(rc, out)
        self.assertEqual(self.pair.events.count("promote_b"), 2)

    def test_partial_promotion_is_finished(self) -> None:
        self.pair.promote_faults = ["partial"]
        rc, out = self.switch()
        self.assert_switched(rc, out)
        self.assertEqual(self.pair.events.count("promote_b"), 2)

    def test_refused_promotion_unfences(self) -> None:
        self.pair.promote_faults = ["refused"]
        self.assert_undone(*self.switch())
        self.assertEqual(self.pair.events, ["prepare_a", "fence_a", "promote_b", "unfence_a"])

    def test_drain_timeout_unfences(self) -> None:
        self.pair.fence_fault = "drain_timeout"
        self.assert_undone(*self.switch())
        self.assertEqual(self.pair.events, ["prepare_a", "fence_a", "unfence_a"])

    def test_failed_preparation_fences_nothing(self) -> None:
        self.pair.fence_fault = "prepare"
        rc, out = self.switch()
        self.assertNotEqual(rc, 0)
        self.assertIn("it is not fenced and still serves", out)
        self.assertEqual(self.pair.events, ["prepare_a"])

    def test_switch_refused_while_a_journal_adoption_is_pending(self) -> None:
        self.pair.adoption = "pending"
        rc, out = self.switch()
        self.assertNotEqual(rc, 0, out)
        self.assertIn("journal_adoption.state=pending", out)
        self.assertIn("Nothing was deployed or fenced", out)
        self.assertIn("WARNING: primary journal_adoption is pending", out)
        self.assertEqual(self.pair.events, [])
        self.assertFalse(self.pair.fenced["a"])
        # A blocked adoption only warns; the switch goes on.
        self.pair.adoption = "blocked"
        rc, out = self.switch()
        self.assert_switched(rc, out)
        self.assertIn("WARNING: primary journal_adoption is blocked", out)

    def test_switch_preparation_refused_for_a_journal_adoption(self) -> None:
        self.pair.fence_fault = "adoption"
        rc, out = self.switch()
        self.assertNotEqual(rc, 0, out)
        self.assertIn("(journal_adoption_pending); it is NOT fenced and still serves", out)
        self.assertEqual(self.pair.events, ["prepare_a"])
        self.assertFalse(self.pair.fenced["a"])

    def test_primary_that_reaches_no_standby_is_not_fenced(self) -> None:
        self.pair.fence_fault = "no_standby"
        rc, out = self.switch()
        self.assertNotEqual(rc, 0)
        self.assertIn("replication_peer_not_standby", out)
        self.assertEqual(self.pair.events, ["prepare_a"])

    def test_refused_promotion_unfences_without_the_peer_channel(self) -> None:
        self.pair.promote_faults = ["refused"]
        self.pair.unreachable = True
        self.assert_undone(*self.switch())

    def test_closed_terminal_unfences(self) -> None:
        for sig in (signal.SIGHUP, signal.SIGINT):
            with self.subTest(sig):
                self.setUp()
                self.pair.fence_fault = "slow"
                proc = self.start()
                for _ in range(400):
                    if "fence_a" in self.pair.events:
                        break
                    time.sleep(0.05)
                proc.stdout.close()  # nobody reads any more
                proc.stderr.close()
                proc.send_signal(sig)
                self.assertNotEqual(proc.wait(timeout=30), 0)
                self.assertFalse(self.pair.fenced["a"], self.pair.events)
                self.assertFalse(self.marker.exists())

    def test_unfence_with_an_unreachable_peer_needs_the_option(self) -> None:
        self.pair.unreachable = self.pair.fenced["a"] = True
        rc, out = self.switch(mode="unfence")
        self.assertNotEqual(rc, 0)
        self.assertIn("--force", out)
        self.assertTrue(self.pair.fenced["a"])
        rc, out = self.switch("--force", mode="unfence")
        self.assertEqual(rc, 0, out)
        self.assertFalse(self.pair.fenced["a"])

    def test_held_gateway_is_demoted(self) -> None:
        for extra in ((), ("--accept-pending-journal",), ("--force",)):
            with self.subTest(extra):
                self.setUp()
                self.pair.role = {"a": "held", "b": "primary"}
                rc, out = self.switch(*extra, mode="demote-primary")
                self.assertEqual(rc, 0, out)
                self.assertEqual(self.pair.role["a"], "standby")
                self.assertEqual(self.pair.accepted, {o.removeprefix("--").replace("-", "_") for o in extra})

    def test_skipped_hash_still_checks_the_peer(self) -> None:
        self.pair.fence_fault = "no_standby"
        rc, out = self.switch("--skip-full-hash")
        self.assertNotEqual(rc, 0)
        self.assertEqual(self.pair.events, ["prepare_a"])

    def test_transition_key_is_refused(self) -> None:
        rc, out = self.switch("--allow-transition-key", "--standby-operator-key-file", str(self.key))
        self.assertNotEqual(rc, 0)
        self.assertIn("does not take --allow-transition-key", out)
        self.assertEqual(self.pair.events, [])

    def test_interrupt_with_unknown_outcome_never_unfences(self) -> None:
        self.pair.promote_faults = ["hangs"]
        proc = self.start()
        for _ in range(400):
            if "promote_b" in self.pair.events:
                break
            time.sleep(0.05)
        time.sleep(2)
        proc.send_signal(signal.SIGTERM)
        out, err = proc.communicate(timeout=30)
        self.assertEqual(proc.returncode, 143, out + err)
        self.assertIn("the outcome of the promotion is unknown and the primary stays FENCED", err)
        self.assertTrue(self.pair.fenced["a"])
        self.assertNotIn("unfence_a", self.pair.events)

    def test_new_primary_without_a_side_database_still_takes_over(self) -> None:
        self.pair.sources["b"] = {"gateway": self.pair.NEW["gateway"]}
        rc, out = self.switch()
        self.assert_switched(rc, out)
        self.assertIn("does not serve ['seller']", out)

    def test_demote_waits_for_running_answers(self) -> None:
        self.pair.demote_faults = ["answers"]
        rc, out = self.switch()
        self.assert_switched(rc, out)
        self.assertEqual(self.pair.events.count("demote-reset_a"), 1)
        self.assertIn("still runs 7 answers of its own and forwards 2", out)

    def test_demote_primary_waits_for_running_answers(self) -> None:
        self.pair.role["b"], self.pair.fenced["a"] = "primary", True
        self.pair.demote_faults = ["answers"]
        rc, out = self.switch(mode="demote-primary")
        self.assertEqual(rc, 0, out)
        self.assertEqual(self.pair.role["a"], "standby")

    def test_demote_is_tried_again(self) -> None:
        for fault, count in (("busy", 2), ("lost_after", 1), ("still_running", 1), ("crash", 2)):
            with self.subTest(fault):
                self.setUp()
                self.pair.demote_faults = [fault]
                rc, out = self.switch()
                self.assert_switched(rc, out)
                self.assertEqual(self.pair.events.count("demote-reset_a"), count)


if __name__ == "__main__":
    unittest.main()
