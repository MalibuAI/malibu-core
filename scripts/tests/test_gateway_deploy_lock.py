#!/usr/bin/env python3
"""Hermetic unit tests for scripts/ops/gateway_deploy_lock.py and gateway-roll.sh locking."""
from __future__ import annotations

import datetime as dt
import http.server
import importlib.util
import json
import os
import signal
import subprocess
import sys
import tempfile
import threading
import time
import unittest
from pathlib import Path
from unittest import mock

from scripts.tests.enclave_manifest_fixture import INSTANCE, ManifestFixture, release, worker_info
from scripts.tests.test_gateway_roll import _make_fake_env

REPO_ROOT = Path(__file__).resolve().parents[2]
LOCK_HELPER = REPO_ROOT / "scripts" / "ops" / "gateway_deploy_lock.py"
ROLL_SCRIPT = REPO_ROOT / "scripts" / "ops" / "gateway-roll.sh"
_BASE_ENV_SCRUB = {
    "GATEWAY_OPERATOR_KEY": "",
    "GATEWAY_REPLICATION_KEY": "",
    "GATEWAY_ADMIN_READ_KEY": "",
    "MALIBU_GATEWAY_LOCK_OWNER": "",
    "ANTIGRAVITY_CONVERSATION_ID": "",
    "_MALIBU_LOCK_NONCE": "",
}
_OK_PRIMARY = {
    "ok": True, "role": "primary", "fenced": False, "drained": False, "draining": False,
    "journal_pending": 0, "journal_quarantined": 0, "journal_malformed": 0, "journal_torn_tails": 0,
    "sources": {"gateway": "abcd1234/5"},
}


class _MockGatewayHandler(http.server.BaseHTTPRequestHandler):
    def log_message(self, _fmt: str, *_args: object) -> None:
        pass

    def _json(self, code: int, body: dict) -> None:
        self.send_response(code)
        self.send_header("Content-Type", "application/json")
        self.end_headers()
        self.wfile.write(json.dumps(body).encode("utf-8"))

    def do_GET(self) -> None:
        self._json(200, {"status": "ok"} if self.path == "/healthz" else _OK_PRIMARY)

    def do_POST(self) -> None:
        self.rfile.read(int(self.headers.get("Content-Length") or 0))
        self._json(200, {"ok": True, "fenced": True, "drained": True, "journal_pending": 0,
                         "journal_quarantined": 0, "journal_malformed": 0, "journal_torn_tails": 0})


class GatewayDeployLockTest(unittest.TestCase):
    def setUp(self) -> None:
        self._tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self._tmp.cleanup)
        self.td = Path(self._tmp.name)
        self.lock_file = self.td / "gateway-deploy.lock"
        self.lease_file = Path(f"{self.lock_file}.lease.json")

    def _env(self, extra: dict[str, str] | None = None) -> dict[str, str]:
        return {**os.environ, **_BASE_ENV_SCRUB, "MALIBU_GATEWAY_DEPLOY_LOCK": str(self.lock_file), **(extra or {})}

    def _roll(self, *args: str, env: dict[str, str] | None = None) -> subprocess.CompletedProcess:
        return subprocess.run(["bash", str(ROLL_SCRIPT), *args], capture_output=True, text=True, env=self._env(env), timeout=30)

    def _helper(self, *args: str, env: dict[str, str] | None = None) -> subprocess.CompletedProcess:
        return subprocess.run([sys.executable, "-I", "-B", str(LOCK_HELPER), *args], capture_output=True, text=True, env=self._env(env), timeout=30)

    def _start_mock_gateway(self) -> str:
        srv = http.server.ThreadingHTTPServer(("127.0.0.1", 0), _MockGatewayHandler)
        srv.daemon_threads = True
        threading.Thread(target=srv.serve_forever, daemon=True).start()
        self.addCleanup(srv.server_close)
        self.addCleanup(srv.shutdown)
        return f"http://127.0.0.1:{srv.server_port}"

    def _make_key(self, name: str = "repl.key") -> Path:
        p = self.td / name
        p.write_text("r" * 40 + "\n", encoding="utf-8")
        p.chmod(0o600)
        return p

    def test_lifecycle_and_same_owner_renewal(self) -> None:
        missing = self.td / "never-created" / "deploy.lock"
        st0 = self._roll("--mode", "lock-status", "--lock-file", str(missing))
        self.assertEqual(st0.returncode, 0, st0.stderr)
        data0 = json.loads(st0.stdout)
        self.assertFalse(data0["process_locked"])
        self.assertFalse(data0["lease_active"])
        self.assertFalse(missing.parent.exists())

        rel0 = self._roll("--mode", "lock-release", "--lock-owner", "session-a")
        self.assertEqual(rel0.returncode, 0, rel0.stderr)
        self.assertIn("no active gateway deploy lease", rel0.stdout)

        acq1 = self._roll("--mode", "lock-acquire", "--lock-owner", "session-a", "--lock-ttl", "120", "--lock-reason", "rolling standby gateway")
        self.assertEqual(acq1.returncode, 0, acq1.stderr)
        self.assertIn("acquired lease", acq1.stdout)
        self.assertEqual(self.lock_file.stat().st_mode & 0o777, 0o600)
        self.assertEqual(self.lease_file.stat().st_mode & 0o777, 0o600)

        acq2 = self._roll("--mode", "lock-acquire", "--lock-owner", "session-a", "--lock-ttl", "300", "--lock-reason", "still rolling")
        self.assertEqual(acq2.returncode, 0, acq2.stderr)
        self.assertIn("renewed lease", acq2.stdout)

        data1 = json.loads(self._roll("--mode", "lock-status").stdout)
        self.assertTrue(data1["lease_active"])
        self.assertFalse(data1["process_locked"])
        self.assertEqual(data1["lease"]["owner"], "session-a")
        self.assertEqual(data1["lease"]["reason"], "still rolling")
        self.assertEqual(data1["lease"]["ttl_seconds"], 300)
        self.assertGreater(data1["lease"]["remaining_seconds"], 0)

        rel1 = self._roll("--mode", "lock-release", "--lock-owner", "session-a")
        self.assertEqual(rel1.returncode, 0, rel1.stderr)
        self.assertFalse(self.lease_file.exists())

    def test_different_owner_refusal_and_force_break(self) -> None:
        self.assertEqual(self._roll("--mode", "lock-acquire", "--lock-owner", "owner-one", "--lock-ttl", "600", "--lock-reason", "maintenance window").returncode, 0)
        acq_bad = self._roll("--mode", "lock-acquire", "--lock-owner", "owner-two")
        self.assertNotEqual(acq_bad.returncode, 0)
        for token in ("owner-one", "maintenance window", "remaining_seconds="):
            self.assertIn(token, acq_bad.stderr)

        rel_bad = self._roll("--mode", "lock-release", "--lock-owner", "owner-two")
        self.assertNotEqual(rel_bad.returncode, 0)
        self.assertIn("owner-one", rel_bad.stderr)
        self.assertTrue(self.lease_file.exists())

        acq_force = self._roll("--mode", "lock-acquire", "--lock-owner", "owner-two", "--force-break-lock")
        self.assertEqual(acq_force.returncode, 0, acq_force.stderr)
        self.assertIn("WARNING", acq_force.stderr)
        self.assertIn("owner-one", acq_force.stderr)

        rel_force = self._roll("--mode", "lock-release", "--lock-owner", "owner-three", "--force-break-lock")
        self.assertEqual(rel_force.returncode, 0, rel_force.stderr)
        self.assertIn("WARNING", rel_force.stderr)
        self.assertIn("owner-two", rel_force.stderr)
        self.assertFalse(self.lease_file.exists())

    def test_expired_lease_allows_takeover(self) -> None:
        past_acq = (dt.datetime.now(dt.timezone.utc) - dt.timedelta(seconds=600)).replace(microsecond=0)
        past_exp = past_acq + dt.timedelta(seconds=120)
        self.lock_file.write_text("", encoding="utf-8")
        self.lock_file.chmod(0o600)
        self.lease_file.write_text(json.dumps({
            "version": 1, "owner": "stale-owner", "reason": "old deploy", "host": "localhost", "pid": 1,
            "acquired_at": past_acq.isoformat().replace("+00:00", "Z"),
            "expires_at": past_exp.isoformat().replace("+00:00", "Z"), "ttl_seconds": 120,
        }), encoding="utf-8")
        self.lease_file.chmod(0o600)
        st = json.loads(self._roll("--mode", "lock-status").stdout)
        self.assertFalse(st["lease_active"])
        self.assertTrue(st["lease"]["expired"])
        self.assertEqual(st["lease"]["remaining_seconds"], 0)
        take = self._roll("--mode", "lock-acquire", "--lock-owner", "fresh-owner")
        self.assertEqual(take.returncode, 0, take.stderr)
        self.assertIn("acquired lease", take.stdout)

    def test_mutating_mode_respects_antigravity_conversation_owner(self) -> None:
        self.assertEqual(self._roll("--mode", "lock-acquire", env={"ANTIGRAVITY_CONVERSATION_ID": "conv-holder-111"}).returncode, 0)
        url, key = self._start_mock_gateway(), self._make_key()
        refused = self._roll("--mode", "fence", "--primary-instance-url", url, "--replication-key-file", str(key), env={"ANTIGRAVITY_CONVERSATION_ID": "conv-other-222"})
        self.assertNotEqual(refused.returncode, 0)
        self.assertIn("conv-holder-111", refused.stderr)
        self.assertEqual(self._roll("--mode", "fence", "--primary-instance-url", url, "--replication-key-file", str(key), env={"ANTIGRAVITY_CONVERSATION_ID": "conv-holder-111"}).returncode, 0)
        self.assertEqual(self._roll("--mode", "fence", "--primary-instance-url", url, "--dry-run", env={"ANTIGRAVITY_CONVERSATION_ID": "conv-other-222"}).returncode, 0)
        self.assertEqual(self._roll("--mode", "preflight", "--skip-public-check", env={"ANTIGRAVITY_CONVERSATION_ID": "conv-other-222"}).returncode, 0)

        fx = ManifestFixture()
        self.addCleanup(fx.close)
        info, compose = worker_info()
        fx.extra["/prpc/Worker.Info"] = info
        fx.publish([release(compose)])
        mc = self._roll("--mode", "manifest-check", "--manifest-url", fx.manifest_url,
                        "--target-attestation-url", f"{fx.origin}/prpc/Worker.Info", "--standby-instance-id", INSTANCE,
                        env={**fx.env(), "ANTIGRAVITY_CONVERSATION_ID": "conv-other-222"})
        self.assertEqual(mc.returncode, 0, mc.stderr)

    def test_concurrent_same_owner_refused_and_sigterm_runs_cleanup_and_releases(self) -> None:
        env_file = self.td / "env.standby"
        _make_fake_env(REPO_ROOT / "deploy" / "tee" / "docker-compose.standby.yaml", env_file)
        started, seen_env, marker, phala = self.td / "started", self.td / "child-env.txt", self.td / "roll-marker.json", self.td / "phala-sleep"
        phala.write_text(f'#!/usr/bin/env bash\nenv > "{seen_env}"\ntouch "{started}"\nsleep 15\n', encoding="utf-8")
        phala.chmod(0o755)
        p1 = subprocess.Popen(
            ["bash", str(ROLL_SCRIPT), "--mode", "deploy-standby", "--standby-cvm-id", "cvm-standby-12345",
             "--standby-env", str(env_file), "--phala-bin", str(phala), "--roll-marker", str(marker), "--lock-owner", "same-owner"],
            stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True, env=self._env(),
        )
        try:
            deadline = time.time() + 10
            while not started.exists() and time.time() < deadline:
                time.sleep(0.05)
            self.assertTrue(started.exists(), "first process did not start phala stub")
            self.assertNotIn("_MALIBU_LOCK_NONCE=", seen_env.read_text(encoding="utf-8"))
            st_proc = self._roll("--mode", "lock-status")
            self.assertEqual(st_proc.returncode, 0, st_proc.stderr)
            st = json.loads(st_proc.stdout)
            self.assertTrue(st["process_locked"])
            self.assertEqual(st["process"]["owner"], "same-owner")
            self.assertNotIn("nonce", st_proc.stdout)

            p2 = self._roll("--mode", "deploy-standby", "--standby-cvm-id", "cvm-standby-12345",
                            "--standby-env", str(env_file), "--phala-bin", str(phala), "--lock-owner", "same-owner")
            self.assertNotEqual(p2.returncode, 0)
            self.assertIn("busy", p2.stderr)
            self.assertNotIn("nonce", p2.stdout + p2.stderr)

            p1.send_signal(signal.SIGTERM)
            out1, err1 = p1.communicate(timeout=20)
            self.assertEqual(p1.returncode, 143, out1 + err1)
            self.assertIn("cleaning up", out1)
            self.assertFalse(marker.exists())
            self.assertNotIn("nonce", out1 + err1)
        finally:
            if p1.poll() is None:
                p1.kill()
                p1.communicate()
        self.assertFalse(json.loads(self._roll("--mode", "lock-status").stdout)["process_locked"])
        self.assertEqual(self.lock_file.read_bytes(), b"")

    def test_spoofed_nonce_fails_closed(self) -> None:
        url, key = self._start_mock_gateway(), self._make_key()
        proc = self._roll("--mode", "fence", "--primary-instance-url", url, "--replication-key-file", str(key),
                          env={"_MALIBU_LOCK_NONCE": "deadbeef" * 8})
        self.assertNotEqual(proc.returncode, 0)
        self.assertIn("ERROR", proc.stderr)
        self.assertNotIn("deadbeef", proc.stdout + proc.stderr)

        ready = self.td / "holder-ready"
        holder = subprocess.Popen(
            [sys.executable, "-I", "-B", str(LOCK_HELPER), "run", "--lock-file", str(self.lock_file), "--owner", "real-holder",
             "--mode", "test", "--", sys.executable, "-c", f"import pathlib, time; pathlib.Path({str(ready)!r}).write_text('ok'); time.sleep(10)"],
            stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True, env=self._env(),
        )
        try:
            deadline = time.time() + 10
            while not ready.exists() and time.time() < deadline:
                time.sleep(0.05)
            self.assertTrue(ready.exists())
            ver = self._helper("verify", "--lock-file", str(self.lock_file), env={"_MALIBU_LOCK_NONCE": "deadbeef" * 8})
            self.assertNotEqual(ver.returncode, 0)
            self.assertIn("nonce mismatch", ver.stderr)
            meta = json.loads(self.lock_file.read_text(encoding="utf-8"))
            replay = self._helper("verify", "--lock-file", str(self.lock_file), env={"_MALIBU_LOCK_NONCE": meta["nonce"]})
            self.assertNotEqual(replay.returncode, 0)
            self.assertIn("caller process does not match", replay.stderr)
        finally:
            holder.terminate()
            holder.communicate(timeout=10)

    def test_security_symlinks_permissions_and_hardlinks_refused(self) -> None:
        real = self.td / "real.lock"
        real.write_bytes(b"")
        real.chmod(0o600)
        os.symlink(real, self.lock_file)
        self.assertNotEqual(self._roll("--mode", "lock-acquire").returncode, 0)
        self.assertNotEqual(self._roll("--mode", "lock-status").returncode, 0)
        self.lock_file.unlink()

        self.lock_file.write_bytes(b"")
        self.lock_file.chmod(0o644)
        self.assertIn("0600", self._roll("--mode", "lock-acquire").stderr)
        self.lock_file.unlink()

        os.link(real, self.lock_file)
        self.assertIn("hardlink", self._roll("--mode", "lock-acquire").stderr)
        self.lock_file.unlink()

        self.lock_file.write_bytes(b"")
        self.lock_file.chmod(0o600)
        real_lease = self.td / "real.lease.json"
        real_lease.write_text("{}", encoding="utf-8")
        real_lease.chmod(0o600)
        os.symlink(real_lease, self.lease_file)
        for m in ("lock-acquire", "lock-release", "lock-status"):
            self.assertNotEqual(self._roll("--mode", m).returncode, 0)
        self.lease_file.unlink()

        self.lease_file.write_text("{}", encoding="utf-8")
        self.lease_file.chmod(0o644)
        self.assertIn("0600", self._roll("--mode", "lock-acquire").stderr)
        self.lease_file.unlink()

        real_dir, link_dir = self.td / "real_dir", self.td / "link_dir"
        real_dir.mkdir(mode=0o700)
        os.symlink(real_dir, link_dir)
        self.assertIn("symlink", self._roll("--mode", "lock-acquire", "--lock-file", str(link_dir / "deploy.lock")).stderr)

        open_dir = self.td / "open_dir"
        open_dir.mkdir(mode=0o755)
        open_dir.chmod(0o755)
        self.assertIn("0700", self._roll("--mode", "lock-acquire", "--lock-file", str(open_dir / "deploy.lock")).stderr)

    def test_malformed_oversized_and_extreme_timestamp_lease_recovery(self) -> None:
        self.lock_file.write_bytes(b"")
        self.lock_file.chmod(0o600)
        cases = (
            ("empty", ""), ("bad_json", "{not json"), ("non_object", "[]"),
            ("oversized", "x" * 70000), ("huge_int", '{"n": ' + ("9" * 5000) + "}"),
            ("extreme_offset", json.dumps({"version": 1, "owner": "weird", "expires_at": "9999-12-31T23:59:59-01:00"})),
        )
        for label, content in cases:
            with self.subTest(label=label):
                self.lease_file.write_text(content, encoding="utf-8")
                self.lease_file.chmod(0o600)
                st = self._roll("--mode", "lock-status")
                self.assertEqual(st.returncode, 0, st.stderr)
                self.assertIsNotNone(json.loads(st.stdout)["lease_error"])
                self.assertNotEqual(self._roll("--mode", "lock-acquire", "--lock-owner", "recover-owner").returncode, 0)
                rec = self._roll("--mode", "lock-acquire", "--lock-owner", "recover-owner", "--force-break-lock")
                self.assertEqual(rec.returncode, 0, rec.stderr)
                self.assertIn("WARNING", rec.stderr)

    def test_orphaned_lease_release_and_run_missing_exec(self) -> None:
        exp = (dt.datetime.now(dt.timezone.utc) + dt.timedelta(seconds=300)).replace(microsecond=0)
        self.lease_file.write_text(json.dumps({"version": 1, "owner": "orphan-owner", "expires_at": exp.isoformat().replace("+00:00", "Z"), "ttl_seconds": 300}), encoding="utf-8")
        self.lease_file.chmod(0o600)
        self.assertFalse(self.lock_file.exists())
        rel = self._roll("--mode", "lock-release", "--lock-owner", "orphan-owner")
        self.assertEqual(rel.returncode, 0, rel.stderr)
        self.assertFalse(self.lease_file.exists())
        missing = self._helper("run", "--lock-file", str(self.lock_file), "--owner", "exec-test", "--mode", "test", "--", "/nonexistent/malibu-no-such-bin")
        self.assertEqual(missing.returncode, 127, missing.stderr)

    def test_macos_tmp_subdir_creation_and_home_fallback(self) -> None:
        with tempfile.TemporaryDirectory(dir="/tmp") as tmp_root:
            nested = Path(tmp_root) / "nested" / "sub" / "deploy.lock"
            proc = self._roll("--mode", "lock-acquire", "--lock-file", str(nested), "--lock-owner", "tmp-test")
            self.assertEqual(proc.returncode, 0, proc.stderr)
            self.assertEqual(nested.parent.stat().st_mode & 0o777, 0o700)

        fake_home = self.td / "home"
        fake_home.mkdir(mode=0o700)
        env = {**os.environ, **_BASE_ENV_SCRUB, "HOME": str(fake_home), "XDG_STATE_HOME": "relative/path"}
        env.pop("MALIBU_GATEWAY_DEPLOY_LOCK", None)
        proc = subprocess.run(["bash", str(ROLL_SCRIPT), "--mode", "lock-acquire", "--lock-owner", "home-test"], capture_output=True, text=True, env=env, timeout=30)
        self.assertEqual(proc.returncode, 0, proc.stderr)
        self.assertTrue((fake_home / ".local" / "state" / "malibu" / "gateway-deploy.lock").is_file())

    def test_invalid_inputs_and_flag_combinations_refused(self) -> None:
        cases = [
            ("--mode", "lock-acquire", "--lock-owner", "has space"),
            ("--mode", "lock-acquire", "--lock-owner", "bad\nline"),
            ("--mode", "lock-acquire", "--lock-owner", "trailing\n"),
            ("--mode", "lock-acquire", "--lock-owner", ""),
            ("--mode", "lock-acquire", "--lock-owner", "a" * 129),
            ("--mode", "lock-acquire", "--lock-ttl", "59"),
            ("--mode", "lock-acquire", "--lock-ttl", "7201"),
            ("--mode", "lock-acquire", "--lock-ttl", "abc"),
            ("--mode", "lock-acquire", "--lock-ttl", " 120 "),
            ("--mode", "lock-acquire", "--lock-ttl", "1_2_0"),
            ("--mode", "lock-acquire", "--lock-ttl", ""),
            ("--mode", "lock-acquire", "--lock-reason", "bad\nreason"),
            ("--mode", "lock-acquire", "--lock-reason", "x" * 257),
            ("--mode", "lock-acquire", "--lock-file", "-bad.lock"),
            ("--mode", "lock-acquire", "--lock-file", "relative.lock"),
            ("--mode", "lock-acquire", "--lock-file", ""),
            ("--mode", "lock-acquire", "--dry-run"),
            ("--mode", "lock-acquire", "--primary-url", "https://example.com"),
            ("--mode", "lock-release", "--lock-ttl", "120"),
            ("--mode", "lock-release", "--lock-reason", "nope"),
            ("--mode", "lock-status", "--lock-owner", "nope"),
            ("--mode", "lock-status", "--force-break-lock"),
            ("--mode", "preflight", "--force-break-lock"),
            ("--mode", "preflight", "--lock-ttl", "120"),
            ("--mode", "preflight", "--lock-reason", "nope"),
        ]
        for args in cases:
            with self.subTest(args=args):
                self.assertNotEqual(self._roll(*args).returncode, 0)

    def test_xdg_state_home_default_path_creates_0700_dir(self) -> None:
        xdg = self.td / "xdg-state"
        env = {**os.environ, **_BASE_ENV_SCRUB, "XDG_STATE_HOME": str(xdg)}
        env.pop("MALIBU_GATEWAY_DEPLOY_LOCK", None)
        proc = subprocess.run(["bash", str(ROLL_SCRIPT), "--mode", "lock-acquire", "--lock-owner", "xdg-test"], capture_output=True, text=True, env=env, timeout=30)
        self.assertEqual(proc.returncode, 0, proc.stderr)
        self.assertEqual((xdg / "malibu").stat().st_mode & 0o777, 0o700)
        self.assertTrue((xdg / "malibu" / "gateway-deploy.lock").is_file())

    def test_verify_child_env_scrubbed_and_wrapper_env_scrubbed(self) -> None:
        url = self._start_mock_gateway()
        shim_dir, verify_env_file = self.td / "py-shim", self.td / "verify-env.txt"
        shim_dir.mkdir(mode=0o700)
        shim = shim_dir / "python3"
        shim.write_text(f'#!/usr/bin/env bash\n[[ "$*" == *"gateway_deploy_lock.py verify"* ]] && env > "{verify_env_file}"\nexec "{sys.executable}" "$@"\n', encoding="utf-8")
        shim.chmod(0o755)
        secrets_map = {n: f"s-{i}-" + "x" * 32 for i, n in enumerate((
            "GATEWAY_OPERATOR_KEY", "GATEWAY_REPLICATION_KEY", "GATEWAY_ADMIN_READ_KEY",
            "GATEWAY_ADMIN_KEY", "COORDINATOR_OPERATOR_KEY", "PHALA_CLOUD_API_KEY",
        ))}
        proc = self._roll("--mode", "fence", "--primary-instance-url", url, env={**secrets_map, "PATH": f"{shim_dir}{os.pathsep}{os.environ['PATH']}"})
        self.assertEqual(proc.returncode, 0, proc.stderr + proc.stdout)
        verify_keys = {line.split("=", 1)[0] for line in verify_env_file.read_text(encoding="utf-8").splitlines() if "=" in line}
        self.assertIn("_MALIBU_LOCK_NONCE", verify_keys)
        for name in secrets_map:
            self.assertNotIn(name, verify_keys)

        spec = importlib.util.spec_from_file_location("gdl_mod", LOCK_HELPER)
        assert spec is not None and spec.loader is not None
        gdl = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(gdl)
        saved_env = {k: os.environ.get(k) for k in secrets_map}
        captured: dict[str, str] = {}

        class _FakeChild:
            pid = 42424
            def poll(self) -> int: return 0
            def wait(self) -> int:
                for n in secrets_map:
                    assert n not in os.environ, f"{n} still in wrapper env during child.wait()"
                return 0

        def _fake_popen(*_a: object, **kw: object) -> _FakeChild:
            captured.update(kw["env"])  # type: ignore[arg-type]
            self.addCleanup(os.close, os.dup(kw["pass_fds"][0]))  # type: ignore[index]
            return _FakeChild()

        try:
            os.environ.update(secrets_map)
            args = gdl._build_parser().parse_args(["run", "--lock-file", str(self.lock_file), "--owner", "scrub-test", "--mode", "test", "--", "true"])
            with mock.patch.object(gdl.subprocess, "Popen", side_effect=_fake_popen):
                self.assertEqual(gdl.cmd_run(args), 0)
            for name, val in secrets_map.items():
                self.assertEqual(captured.get(name), val)
                self.assertNotIn(name, os.environ)
        finally:
            for k, v in saved_env.items():
                os.environ.pop(k, None) if v is None else os.environ.__setitem__(k, v)

    def test_wrapper_sigkill_aborts_child_before_next_mutation(self) -> None:
        fx = ManifestFixture()
        self.addCleanup(fx.close)
        info, compose = worker_info()
        fx.publish([release(compose)])
        killed, posts, lock_file = threading.Event(), [], self.lock_file

        class _H(http.server.BaseHTTPRequestHandler):
            def log_message(self, _fmt: str, *_args: object) -> None: pass
            def do_GET(self) -> None:
                if self.path == "/prpc/Worker.Info":
                    if not killed.is_set():
                        os.kill(int(json.loads(lock_file.read_text(encoding="utf-8"))["wrapper_pid"]), signal.SIGKILL)
                        killed.set()
                        time.sleep(0.2)
                    self.send_response(200)
                    self.send_header("Content-Type", "application/json")
                    self.end_headers()
                    self.wfile.write(info)
                    return
                body = {"status": "ok"} if self.path == "/healthz" else (
                    {**_OK_PRIMARY, "automatic_role": True} if self.server.role == "primary" else {  # type: ignore[attr-defined]
                        "ok": True, "role": "standby", "automatic_role": True, "manifest_parity": True,
                        "serving_parity": True, "certs_parity": True, "promoted": False, "follower_paused": False,
                        "follower_halted": False, "databases": {"gateway": {"verified": True, "stopped": False, "verified_at": "pass-0"}},
                    }
                )
                self.send_response(200)
                self.send_header("Content-Type", "application/json")
                self.end_headers()
                self.wfile.write(json.dumps(body).encode("utf-8"))
            def do_POST(self) -> None:
                posts.append(self.path)
                self.send_response(500)
                self.end_headers()

        servers = {}
        for name in ("pub", "primary", "standby"):
            srv = http.server.ThreadingHTTPServer(("127.0.0.1", 0), _H)
            srv.role, srv.daemon_threads = name, True  # type: ignore[attr-defined]
            threading.Thread(target=srv.serve_forever, daemon=True).start()
            self.addCleanup(srv.server_close)
            self.addCleanup(srv.shutdown)
            servers[name] = f"http://127.0.0.1:{srv.server_port}"

        key, err_log, out_log = self._make_key("sw.key"), self.td / "child-err.log", self.td / "child-out.log"
        cpids: list[int] = []
        self.addCleanup(lambda: [os.kill(p, signal.SIGKILL) for p in cpids if _pid_alive(p)])
        with open(out_log, "w", encoding="utf-8") as fout, open(err_log, "w", encoding="utf-8") as ferr:
            proc = subprocess.Popen(
                ["bash", str(ROLL_SCRIPT), "--mode", "switch", "--primary-url", servers["pub"],
                 "--primary-instance-url", servers["primary"], "--standby-url", servers["standby"],
                 "--replication-key-file", str(key), "--manifest-url", fx.manifest_url,
                 "--target-attestation-url", f"{servers['standby']}/prpc/Worker.Info", "--standby-instance-id", INSTANCE],
                stdout=fout, stderr=ferr, env=self._env(fx.env()),
            )
            self.assertEqual(proc.wait(timeout=20), -signal.SIGKILL)
            self.assertTrue(killed.is_set())
            raw = self.lock_file.read_text(encoding="utf-8").strip() if self.lock_file.exists() else ""
            if raw:
                cpids.append(int(json.loads(raw)["child_pid"]))
            deadline = time.time() + 15
            while time.time() < deadline:
                text = err_log.read_text(encoding="utf-8")
                if "exited unexpectedly" in text and "aborting before next mutation" in text:
                    break
                time.sleep(0.1)
        err_text = err_log.read_text(encoding="utf-8")
        self.assertIn("exited unexpectedly", err_text)
        self.assertIn("aborting before next mutation", err_text)
        self.assertEqual(posts, [])

    def test_cmd_run_force_break_malformed_lease_warns_and_leaves_file(self) -> None:
        self.lock_file.write_bytes(b"")
        self.lock_file.chmod(0o600)
        self.lease_file.write_text("{broken", encoding="utf-8")
        self.lease_file.chmod(0o600)
        self.assertIn("malformed", self._helper("run", "--lock-file", str(self.lock_file), "--owner", "r1", "--mode", "fence", "--", "true").stderr)
        forced = self._helper("run", "--lock-file", str(self.lock_file), "--owner", "r1", "--mode", "fence", "--force-break-lock", "--", "true")
        self.assertEqual(forced.returncode, 0, forced.stderr)
        self.assertIn("left unchanged", forced.stderr)
        self.assertEqual(self.lease_file.read_text(encoding="utf-8"), "{broken")

    def test_fence_force_break_lock_end_to_end_preserves_other_owners_lease(self) -> None:
        self.assertEqual(self._roll("--mode", "lock-acquire", "--lock-owner", "other-session", "--lock-ttl", "600", "--lock-reason", "ongoing work").returncode, 0)
        before_lease = self.lease_file.read_text(encoding="utf-8")
        url = self._start_mock_gateway()
        # Supply the replication key via env (not --replication-key-file) to prove
        # the re-exec path preserves GATEWAY_REPLICATION_KEY while unsetting unused vars.
        env_key = {"GATEWAY_REPLICATION_KEY": "e" * 40, "GATEWAY_OPERATOR_KEY": "unused-op-" + "x" * 32}
        refused = self._roll("--mode", "fence", "--primary-instance-url", url, "--lock-owner", "override-session", env=env_key)
        self.assertNotEqual(refused.returncode, 0)
        self.assertIn("other-session", refused.stderr)
        forced = self._roll("--mode", "fence", "--primary-instance-url", url, "--lock-owner", "override-session", "--force-break-lock", env=env_key)
        self.assertEqual(forced.returncode, 0, forced.stderr + forced.stdout)
        self.assertIn("WARNING", forced.stderr)
        self.assertIn("other-session", forced.stderr)
        self.assertEqual(self.lease_file.read_text(encoding="utf-8"), before_lease)


def _pid_alive(pid: int) -> bool:
    try:
        os.kill(pid, 0)
        return True
    except OSError:
        return False


if __name__ == "__main__":
    unittest.main()
