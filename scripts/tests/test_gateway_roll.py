#!/usr/bin/env python3
"""Hermetic tests for scripts/ops/gateway-roll.sh."""
from __future__ import annotations

import http.server
import json
import os
import re
import subprocess
import tempfile
import threading
import unittest
from pathlib import Path

REPO_ROOT = Path(__file__).resolve().parents[2]
SCRIPT = REPO_ROOT / "scripts" / "ops" / "gateway-roll.sh"


def _make_fake_env(compose_path: Path, out_path: Path) -> None:
    text = compose_path.read_text(encoding="utf-8")
    names = sorted(set(re.findall(r"(?<!\$)\$\{([A-Z][A-Z0-9_]*):\?", text)))
    opt_names = sorted(set(re.findall(r"(?<!\$)\$\{([A-Z][A-Z0-9_]*):-\}", text)))
    lines = []
    for n in names:
        if n == "MALIBU_SUPPORT_WEBHOOK_URL":
            lines.append(f"{n}=https://support.example.com/hook")
        elif n.startswith("MALIBU_SUPPORT_"):
            lines.append(f"{n}=" + ("a" * 36))
        else:
            lines.append(f"{n}=dummy-value")
    for n in opt_names:
        lines.append(f"{n}=")
    out_path.write_text("\n".join(lines) + "\n", encoding="utf-8")


class _MockPrimary(http.server.ThreadingHTTPServer):
    daemon_threads = True
    fenced = False
    journal_quarantined = 0
    last_auth = ""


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
        if self.path == "/healthz":
            self._reply(200, {"status": "ok"})
            return
        if self.path == "/admin/replication/status":
            if self.server.last_auth != "Bearer op-secret-token":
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
            })
            return
        self._reply(404, {})

    def do_POST(self) -> None:
        self.server.last_auth = self.headers.get("Authorization", "")
        if self.server.last_auth != "Bearer op-secret-token":
            self._reply(401, {"ok": False})
            return
        if self.path == "/admin/replication/fence":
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
            })
            return
        if self.path == "/admin/replication/unfence":
            self.server.fenced = False
            self._reply(200, {"ok": True, "fenced": False})
            return
        self._reply(404, {})


class GatewayRollScriptTest(unittest.TestCase):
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
                    "--primary-url", url,
                    "--operator-key-file", str(key_file),
                ],
                capture_output=True,
                text=True,
            )
            self.assertNotEqual(proc.returncode, 0)
            self.assertIn("journal_quarantined=2", proc.stderr)
            self.assertIn("primary remains FENCED", proc.stderr)
            self.assertNotIn("op-secret-token", proc.stdout + proc.stderr)

            srv.journal_quarantined = 0
            ok = subprocess.run(
                [
                    "bash", str(SCRIPT),
                    "--mode", "fence",
                    "--primary-url", url,
                    "--operator-key-file", str(key_file),
                ],
                capture_output=True,
                text=True,
            )
            self.assertEqual(ok.returncode, 0, ok.stderr)
            self.assertIn("all 4 journal counters == 0", ok.stdout)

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
            )
            self.assertNotEqual(fproc.returncode, 0)
            self.assertFalse(marker.exists(), "roll marker must be cleaned up on failure")

    def test_roll_dry_run_and_rollback_override_refused(self) -> None:
        proc = subprocess.run(
            ["bash", str(SCRIPT), "--mode", "rollback", "--allow-one-way-migration"],
            capture_output=True,
            text=True,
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
            )
            self.assertNotEqual(same_id.returncode, 0)
            self.assertIn("must differ", same_id.stderr)

            dry = subprocess.run(
                [
                    "bash", str(SCRIPT),
                    "--mode", "roll",
                    "--primary-url", "https://api.malibu.tech",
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
                env={**os.environ, "GATEWAY_OPERATOR_KEY": ""},
            )
            self.assertEqual(dry.returncode, 0, dry.stderr + dry.stdout)
            self.assertIn(f"--env-file {st_env}", dry.stdout)
            self.assertIn("-sync-final", dry.stdout)
            self.assertIn("-promote-dry-run", dry.stdout)
            self.assertIn("schema_rollback_safe=true", dry.stdout)

    def test_bash_syntax(self) -> None:
        proc = subprocess.run(["bash", "-n", str(SCRIPT)], capture_output=True, text=True)
        self.assertEqual(proc.returncode, 0, proc.stderr)


if __name__ == "__main__":
    unittest.main()
