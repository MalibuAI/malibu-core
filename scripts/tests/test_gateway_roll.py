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
    prepare_fails = False
    last_body = b""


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
        self.server.last_body = self.rfile.read(int(self.headers.get("Content-Length") or 0))
        if self.path == "/admin/replication/fence":
            if self.server.prepare_fails and b"skip_full_hash" not in self.server.last_body:
                self._reply(409, {"error": {"code": "replication_fence_prepare_failed"}})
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

    def test_fence_refused_before_fencing(self) -> None:
        srv, url = self._start_primary()
        srv.prepare_fails = True
        with tempfile.TemporaryDirectory() as tmp:
            key_file = Path(tmp) / "op.key"
            key_file.write_text("op-secret-token\n", encoding="utf-8")
            cmd = ["bash", str(SCRIPT), "--mode", "fence", "--primary-url", url, "--operator-key-file", str(key_file)]
            proc = subprocess.run(cmd, capture_output=True, text=True)
            self.assertNotEqual(proc.returncode, 0)
            self.assertIn("it is NOT fenced", proc.stderr)
            self.assertNotIn("remains FENCED", proc.stderr)
            self.assertNotIn(b"skip_full_hash", srv.last_body)

            ok = subprocess.run([*cmd, "--skip-full-hash"], capture_output=True, text=True)
            self.assertEqual(ok.returncode, 0, ok.stderr)
            self.assertIn("WARNING: gateway: not tracked", ok.stderr)
            self.assertEqual(json.loads(srv.last_body), {"drain_timeout_seconds": 45, "skip_full_hash": True})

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
            )
            self.assertEqual(proc.returncode, 0, proc.stderr + proc.stdout)
            lines = ssh_log.read_text(encoding="utf-8").splitlines()
            self.assertEqual(len(lines), 2, f"expected remote write + remove, got: {lines}")
            self.assertIn("ops-host", lines[0])
            self.assertIn("ops-host", lines[1])
            self.assertIn("removed remote roll marker", proc.stdout)

    def test_zero_ssh_roll_end_to_end_and_demote_primary(self) -> None:
        events: list[str] = []
        state = {
            "a_role": "primary",
            "a_fenced": False,
            "a_demoted": False,
            "b_role": "standby",
            "b_fenced": False,
            "b_promoted": False,
            "public_target": "a",
        }
        old_gens = {"gateway": "abcd1234/5", "seller": "ef001122/3"}
        new_gens = {"gateway": "abcd1234/7", "seller": "ef001122/5"}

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

                def do_GET(self) -> None:
                    t = self._target()
                    if self.path == "/healthz":
                        self._reply(200, {"status": "ok"})
                        return
                    if self.path == "/admin/replication/status":
                        if self.headers.get("Authorization") != "Bearer op-secret-token":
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
                        })
                        return
                    self._reply(404, {})

                def do_POST(self) -> None:
                    if self.headers.get("Authorization") != "Bearer op-secret-token":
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
            # Flip mock server roles via side-channel state endpoint isn't needed;
            # inject tiny python wrapper that writes a marker file the handler watches.
            flip_b = td / "flip_b"
            flip_a = td / "flip_a"
            phala_stub.write_text(
                f"""#!/usr/bin/env bash
set -euo pipefail
args="$*"
if [[ "$args" == *"cvm-standby-b"* && -f docker-compose.standby.yaml ]]; then
  printf 'deploy_standby_b\\n' >> "{event_log}"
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
            stop_watch = threading.Event()

            def watch_flips() -> None:
                while not stop_watch.is_set():
                    if flip_b.exists() and state["b_role"] != "primary":
                        state["b_role"] = "primary"
                        state["public_target"] = "b"
                    if flip_a.exists() and state["a_role"] != "standby":
                        state["a_role"] = "standby"
                    stop_watch.wait(0.05)

            wt = threading.Thread(target=watch_flips, daemon=True)
            wt.start()
            self.addCleanup(stop_watch.set)

            proc = subprocess.run(
                [
                    "bash", str(SCRIPT),
                    "--mode", "roll",
                    "--primary-url", url_pub,
                    "--primary-instance-url", url_a,
                    "--standby-url", url_b,
                    "--from-ref", "HEAD",
                    "--to-ref", "HEAD",
                    "--prod-cvm-id", "cvm-prod-a",
                    "--standby-cvm-id", "cvm-standby-b",
                    "--prod-env", str(pr_env),
                    "--standby-env", str(st_env),
                    "--former-primary-standby-env", str(a_st_env),
                    "--operator-key-file", str(key_file),
                    "--phala-bin", str(phala_stub),
                    "--roll-marker", str(marker),
                    "--skip-public-check",
                ],
                capture_output=True,
                text=True,
                timeout=60,
            )
            self.assertEqual(proc.returncode, 0, proc.stderr + proc.stdout)
            self.assertEqual(events, ["fence_a", "promote_b_dry", "promote_b_live", "demote_a"])
            self.assertEqual(
                event_log.read_text(encoding="utf-8").splitlines(),
                ["deploy_standby_b", "deploy_prod_b", "deploy_standby_a"],
            )
            self.assertIn("5/5 fresh connections matched promoted primary", proc.stdout)
            self.assertFalse(marker.exists())

            # Standalone demote-primary refuses unfenced target.
            state["a_role"] = "primary"
            state["a_fenced"] = False
            unf = subprocess.run(
                [
                    "bash", str(SCRIPT),
                    "--mode", "demote-primary",
                    "--primary-instance-url", url_a,
                    "--operator-key-file", str(key_file),
                ],
                capture_output=True,
                text=True,
            )
            self.assertNotEqual(unf.returncode, 0)
            self.assertIn("fenced+drained", unf.stderr)


if __name__ == "__main__":
    unittest.main()
