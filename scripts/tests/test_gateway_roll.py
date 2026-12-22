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
        elif n in ("GATEWAY_ADMIN_KEY", "GATEWAY_REPLICATION_KEY", "GATEWAY_ADMIN_READ_KEY"):
            lines.append(f"{n}={n.lower()}-" + ("k" * 32))
        else:
            lines.append(f"{n}=dummy-value")
    for n in opt_names:
        lines.append(f"{n}=")
    out_path.write_text("\n".join(lines) + "\n", encoding="utf-8")


# The key variables the script reads, emptied so a caller's shell cannot leak in.
_NO_KEY_ENV = {"GATEWAY_OPERATOR_KEY": "", "GATEWAY_REPLICATION_KEY": "", "GATEWAY_ADMIN_READ_KEY": ""}


class _MockPrimary(http.server.ThreadingHTTPServer):
    daemon_threads = True
    fenced = False
    journal_quarantined = 0
    last_auth = ""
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
                    "--primary-instance-url", url,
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
                    "--primary-instance-url", url,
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

    def _run(self, *args: str, env: dict[str, str] | None = None) -> subprocess.CompletedProcess:
        return subprocess.run(["bash", str(SCRIPT), *args], capture_output=True, text=True,
                              env={**os.environ, **_NO_KEY_ENV, **(env or {})}, timeout=60)

    def test_control_calls_need_the_instance_url(self) -> None:
        srv, url = self._start_primary()
        with tempfile.TemporaryDirectory() as tmp:
            key_file = Path(tmp) / "op.key"
            key_file.write_text("op-secret-token\n", encoding="utf-8")
            for mode in ("fence", "unfence", "demote-primary"):
                with self.subTest(mode=mode, case="public url only"):
                    proc = self._run("--mode", mode, "--primary-url", url, "--operator-key-file", str(key_file))
                    self.assertNotEqual(proc.returncode, 0)
                    self.assertIn(f"--mode {mode} needs --primary-instance-url", proc.stderr)
                    self.assertIn("--primary-url is the public origin", proc.stderr)
                with self.subTest(mode=mode, case="no url"):
                    proc = self._run("--mode", mode, "--operator-key-file", str(key_file))
                    self.assertNotEqual(proc.returncode, 0)
                    self.assertIn(f"--primary-instance-url is required for --mode {mode}", proc.stderr)
                with self.subTest(mode=mode, case="instance url equals public url"):
                    proc = self._run("--mode", mode, "--primary-url", url, "--primary-instance-url", url + "/",
                                     "--operator-key-file", str(key_file))
                    self.assertNotEqual(proc.returncode, 0)
                    self.assertIn("not the public origin given as --primary-url", proc.stderr)
            # A roll is refused before anything is validated, deployed or fenced.
            for mode in ("roll", "rollback"):
                with self.subTest(mode=mode):
                    proc = self._run("--mode", mode, "--primary-url", url, "--from-ref", "HEAD", "--to-ref", "HEAD",
                                     "--standby-cvm-id", "cvm-standby-12345", "--operator-key-file", str(key_file))
                    self.assertNotEqual(proc.returncode, 0)
                    self.assertIn(f"--mode {mode} needs --primary-instance-url", proc.stderr)
            self.assertEqual(srv.requests, [])
            self.assertFalse(srv.fenced)

    def test_scoped_keys_per_call(self) -> None:
        srv, url = self._start_primary()
        repl, mon = "Bearer replication-secret-token", "Bearer monitor-secret-token"
        srv.control_auth = frozenset({repl})
        srv.status_auth = frozenset({repl, mon})
        with tempfile.TemporaryDirectory() as tmp:
            repl_file = Path(tmp) / "replication.key"
            repl_file.write_text("replication-secret-token\n", encoding="utf-8")
            mon_file = Path(tmp) / "monitor.key"
            mon_file.write_text("monitor-secret-token\n", encoding="utf-8")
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
                             env={"GATEWAY_REPLICATION_KEY": "replication-secret-token"})
            self.assertEqual(proc.returncode, 0, proc.stderr)
            self.assertEqual(srv.requests, [("GET", "/admin/replication/status", repl)])

            srv.requests.clear()
            proc = self._run("--mode", "unfence", "--primary-instance-url", url,
                             env={"GATEWAY_REPLICATION_KEY": "replication-secret-token",
                                  "GATEWAY_ADMIN_READ_KEY": "monitor-secret-token"})
            self.assertEqual(proc.returncode, 0, proc.stderr)
            self.assertEqual(srv.requests, [("POST", "/admin/replication/unfence", repl)])
            self.assertFalse(srv.fenced)
            self.assertNotIn("secret-token", proc.stdout + proc.stderr)

    def test_per_target_keys_and_repeat_after_401(self) -> None:
        srv, url = self._start_primary()
        srv.control_auth = frozenset({"Bearer new-replication-token"})
        srv.status_auth = frozenset({"Bearer new-monitor-token"})
        with tempfile.TemporaryDirectory() as tmp:
            td = Path(tmp)
            files = {}
            for name in ("old-replication", "new-replication", "old-monitor", "new-monitor", "single"):
                files[name] = td / f"{name}.key"
                files[name].write_text(f"{name}-token\n", encoding="utf-8")

            # The primary's own key is tried first; the standby's key is the repeat after a 401.
            proc = self._run("--mode", "fence", "--primary-instance-url", url,
                             "--primary-replication-key-file", str(files["old-replication"]),
                             "--standby-replication-key-file", str(files["new-replication"]),
                             "--primary-monitor-key-file", str(files["old-monitor"]))
            self.assertEqual(proc.returncode, 0, proc.stderr)
            self.assertEqual(srv.requests, [
                ("POST", "/admin/replication/fence", "Bearer old-replication-token"),
                ("POST", "/admin/replication/fence", "Bearer new-replication-token"),
            ])
            self.assertIn("answered 401; repeating with the next replication key given", proc.stderr)
            self.assertNotIn("-token", proc.stdout + proc.stderr)

            # Order for a status read: target monitor key, target replication key,
            # single key, then the other target's keys of the same kinds.
            srv.requests.clear()
            proc = self._run("--mode", "demote-primary", "--primary-instance-url", url, "--dry-run",
                             "--primary-monitor-key-file", str(files["old-monitor"]),
                             "--primary-replication-key-file", str(files["old-replication"]),
                             "--operator-key-file", str(files["single"]),
                             "--standby-monitor-key-file", str(files["new-monitor"]),
                             "--standby-replication-key-file", str(files["new-replication"]))
            self.assertEqual(proc.returncode, 0, proc.stderr)
            self.assertEqual([r[2] for r in srv.requests], [
                "Bearer old-monitor-token", "Bearer old-replication-token", "Bearer single-token",
                "Bearer new-monitor-token",
            ])

            # Every key refused: the call fails with 401 and each key was sent once.
            srv.requests.clear()
            proc = self._run("--mode", "unfence", "--primary-instance-url", url,
                             "--primary-replication-key-file", str(files["old-replication"]),
                             "--operator-key-file", str(files["single"]),
                             "--replication-key-file", str(files["old-replication"]))
            self.assertNotEqual(proc.returncode, 0)
            self.assertIn("unfence returned HTTP 401", proc.stderr)
            self.assertEqual([r[2] for r in srv.requests],
                             ["Bearer old-replication-token", "Bearer single-token"])
            self.assertTrue(srv.fenced)

    def test_key_file_must_be_a_clean_regular_file(self) -> None:
        srv, url = self._start_primary()
        with tempfile.TemporaryDirectory() as tmp:
            bad = Path(tmp) / "bad.key"
            bad.write_text('line"one\n', encoding="utf-8")
            link = Path(tmp) / "link.key"
            link.symlink_to(bad)
            for flag in ("--replication-key-file", "--primary-replication-key-file", "--operator-key-file"):
                with self.subTest(flag=flag):
                    proc = self._run("--mode", "fence", "--primary-instance-url", url, flag, str(bad))
                    self.assertNotEqual(proc.returncode, 0)
                    self.assertIn(f"{flag}: key contains disallowed", proc.stderr)
                    proc = self._run("--mode", "fence", "--primary-instance-url", url, flag, str(link))
                    self.assertNotEqual(proc.returncode, 0)
                    self.assertIn(f"{flag} must be a readable regular non-symlink file", proc.stderr)
            self.assertEqual(srv.requests, [])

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
                env={**os.environ, **_NO_KEY_ENV},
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
        self._zero_ssh_roll(rotate_keys=False)

    def test_zero_ssh_roll_across_a_key_change(self) -> None:
        self._zero_ssh_roll(rotate_keys=True)

    def _zero_ssh_roll(self, rotate_keys: bool) -> None:
        """With rotate_keys, an instance accepts the single key until it is
        redeployed and only the scoped keys afterwards."""
        single = "Bearer op-secret-token"
        repl = "Bearer replication-secret-token"
        mon = "Bearer monitor-secret-token"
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
            "b_keys": "old",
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

                def _authorized(self, kind: str) -> bool:
                    auth = self.headers.get("Authorization", "")
                    ok = auth in accepted[state[f"{self._target()}_keys"]][kind]
                    seen.append((which, self.command, self.path, auth, ok))
                    return ok

                def do_GET(self) -> None:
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
            key_args = ["--operator-key-file", str(key_file)]
            if rotate_keys:
                repl_file = td / "replication.key"
                repl_file.write_text("replication-secret-token\n", encoding="utf-8")
                mon_file = td / "monitor.key"
                mon_file.write_text("monitor-secret-token\n", encoding="utf-8")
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
            # Flip mock server roles via side-channel state endpoint isn't needed;
            # inject tiny python wrapper that writes a marker file the handler watches.
            flip_b = td / "flip_b"
            flip_a = td / "flip_a"
            redeployed_b = td / "redeployed_b"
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
            stop_watch = threading.Event()

            def watch_flips() -> None:
                while not stop_watch.is_set():
                    if rotate_keys and redeployed_b.exists():
                        state["b_keys"] = "new"
                    if rotate_keys and flip_a.exists():
                        state["a_keys"] = "new"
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
                    *key_args,
                    "--phala-bin", str(phala_stub),
                    "--roll-marker", str(marker),
                    "--skip-public-check",
                ],
                capture_output=True,
                text=True,
                timeout=60,
                env={**os.environ, **_NO_KEY_ENV},
            )
            self.assertEqual(proc.returncode, 0, proc.stderr + proc.stdout)
            self.assertEqual(events, ["fence_a", "promote_b_dry", "promote_b_live", "demote_a"])
            self.assertEqual(
                event_log.read_text(encoding="utf-8").splitlines(),
                ["deploy_standby_b", "deploy_prod_b", "deploy_standby_a"],
            )
            self.assertIn("5/5 fresh connections matched promoted primary", proc.stdout)
            self.assertFalse(marker.exists())
            for secret in ("op-secret-token", "replication-secret-token", "monitor-secret-token"):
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
                self.assertIn("answered 401; repeating with the next replication key given", proc.stderr)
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
                env={**os.environ, **_NO_KEY_ENV},
            )
            self.assertNotEqual(unf.returncode, 0)
            self.assertIn("fenced+drained", unf.stderr)


if __name__ == "__main__":
    unittest.main()
