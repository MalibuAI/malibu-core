#!/usr/bin/env python3
"""Hermetic unit tests for scripts/ops/gateway_deploy_lock.py and gateway-roll.sh locking."""
from __future__ import annotations

import datetime as dt
import http.server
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


class _MockGatewayHandler(http.server.BaseHTTPRequestHandler):
    def log_message(self, _fmt: str, *_args: object) -> None:
        pass

    def do_GET(self) -> None:
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.end_headers()
        if self.path == "/healthz":
            self.wfile.write(b'{"status":"ok"}')
        else:
            self.wfile.write(
                json.dumps(
                    {
                        "ok": True,
                        "role": "primary",
                        "fenced": False,
                        "drained": False,
                        "draining": False,
                        "journal_pending": 0,
                        "journal_quarantined": 0,
                        "journal_malformed": 0,
                        "journal_torn_tails": 0,
                        "sources": {"gateway": "abcd1234/5"},
                    }
                ).encode("utf-8")
            )

    def do_POST(self) -> None:
        self.rfile.read(int(self.headers.get("Content-Length") or 0))
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.end_headers()
        self.wfile.write(
            json.dumps(
                {
                    "ok": True,
                    "fenced": True,
                    "drained": True,
                    "journal_pending": 0,
                    "journal_quarantined": 0,
                    "journal_malformed": 0,
                    "journal_torn_tails": 0,
                }
            ).encode("utf-8")
        )


class GatewayDeployLockTest(unittest.TestCase):
    def setUp(self) -> None:
        self._tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self._tmp.cleanup)
        self.td = Path(self._tmp.name)
        self.lock_file = self.td / "gateway-deploy.lock"
        self.lease_file = Path(f"{self.lock_file}.lease.json")

    def _env(self, extra: dict[str, str] | None = None) -> dict[str, str]:
        return {
            **os.environ,
            **_BASE_ENV_SCRUB,
            "MALIBU_GATEWAY_DEPLOY_LOCK": str(self.lock_file),
            **(extra or {}),
        }

    def _roll(self, *args: str, env: dict[str, str] | None = None) -> subprocess.CompletedProcess:
        return subprocess.run(
            ["bash", str(ROLL_SCRIPT), *args],
            capture_output=True,
            text=True,
            env=self._env(env),
            timeout=30,
        )

    def _helper(self, *args: str, env: dict[str, str] | None = None) -> subprocess.CompletedProcess:
        return subprocess.run(
            [sys.executable, "-I", "-B", str(LOCK_HELPER), *args],
            capture_output=True,
            text=True,
            env=self._env(env),
            timeout=30,
        )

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
        # Status on missing path creates nothing.
        missing = self.td / "never-created" / "deploy.lock"
        st0 = self._roll("--mode", "lock-status", "--lock-file", str(missing))
        self.assertEqual(st0.returncode, 0, st0.stderr)
        data0 = json.loads(st0.stdout)
        self.assertFalse(data0["process_locked"])
        self.assertFalse(data0["lease_active"])
        self.assertFalse(missing.parent.exists())

        # Release with no lease exits 0 cleanly.
        rel0 = self._roll("--mode", "lock-release", "--lock-owner", "session-a")
        self.assertEqual(rel0.returncode, 0, rel0.stderr)
        self.assertIn("no active gateway deploy lease", rel0.stdout)

        # Acquire.
        acq1 = self._roll(
            "--mode", "lock-acquire",
            "--lock-owner", "session-a",
            "--lock-ttl", "120",
            "--lock-reason", "rolling standby gateway",
        )
        self.assertEqual(acq1.returncode, 0, acq1.stderr)
        self.assertIn("acquired lease", acq1.stdout)
        self.assertEqual(self.lock_file.stat().st_mode & 0o777, 0o600)
        self.assertEqual(self.lease_file.stat().st_mode & 0o777, 0o600)

        # Same-owner renewal succeeds.
        acq2 = self._roll(
            "--mode", "lock-acquire",
            "--lock-owner", "session-a",
            "--lock-ttl", "300",
            "--lock-reason", "still rolling",
        )
        self.assertEqual(acq2.returncode, 0, acq2.stderr)
        self.assertIn("renewed lease", acq2.stdout)

        st1 = self._roll("--mode", "lock-status")
        self.assertEqual(st1.returncode, 0, st1.stderr)
        data1 = json.loads(st1.stdout)
        self.assertTrue(data1["lease_active"])
        self.assertFalse(data1["process_locked"])
        self.assertEqual(data1["lease"]["owner"], "session-a")
        self.assertEqual(data1["lease"]["reason"], "still rolling")
        self.assertEqual(data1["lease"]["ttl_seconds"], 300)
        self.assertGreater(data1["lease"]["remaining_seconds"], 0)

        # Release by same owner succeeds.
        rel1 = self._roll("--mode", "lock-release", "--lock-owner", "session-a")
        self.assertEqual(rel1.returncode, 0, rel1.stderr)
        self.assertFalse(self.lease_file.exists())

    def test_different_owner_refusal_and_force_break(self) -> None:
        acq = self._roll(
            "--mode", "lock-acquire",
            "--lock-owner", "owner-one",
            "--lock-ttl", "600",
            "--lock-reason", "maintenance window",
        )
        self.assertEqual(acq.returncode, 0, acq.stderr)

        # Different owner refused on acquire.
        acq_bad = self._roll("--mode", "lock-acquire", "--lock-owner", "owner-two")
        self.assertNotEqual(acq_bad.returncode, 0)
        self.assertIn("owner-one", acq_bad.stderr)
        self.assertIn("maintenance window", acq_bad.stderr)
        self.assertIn("remaining_seconds=", acq_bad.stderr)

        # Different owner refused on release.
        rel_bad = self._roll("--mode", "lock-release", "--lock-owner", "owner-two")
        self.assertNotEqual(rel_bad.returncode, 0)
        self.assertIn("owner-one", rel_bad.stderr)
        self.assertTrue(self.lease_file.exists())

        # --force-break-lock allows takeover with loud stderr warning.
        acq_force = self._roll(
            "--mode", "lock-acquire",
            "--lock-owner", "owner-two",
            "--force-break-lock",
        )
        self.assertEqual(acq_force.returncode, 0, acq_force.stderr)
        self.assertIn("WARNING", acq_force.stderr)
        self.assertIn("owner-one", acq_force.stderr)

        # Force release by a third owner also warns loudly.
        rel_force = self._roll(
            "--mode", "lock-release",
            "--lock-owner", "owner-three",
            "--force-break-lock",
        )
        self.assertEqual(rel_force.returncode, 0, rel_force.stderr)
        self.assertIn("WARNING", rel_force.stderr)
        self.assertIn("owner-two", rel_force.stderr)
        self.assertFalse(self.lease_file.exists())

    def test_expired_lease_allows_takeover(self) -> None:
        past_acq = (dt.datetime.now(dt.timezone.utc) - dt.timedelta(seconds=600)).replace(microsecond=0)
        past_exp = past_acq + dt.timedelta(seconds=120)
        self.lock_file.write_text("", encoding="utf-8")
        self.lock_file.chmod(0o600)
        self.lease_file.write_text(
            json.dumps(
                {
                    "version": 1,
                    "owner": "stale-owner",
                    "reason": "old deploy",
                    "host": "localhost",
                    "pid": 1,
                    "acquired_at": past_acq.isoformat().replace("+00:00", "Z"),
                    "expires_at": past_exp.isoformat().replace("+00:00", "Z"),
                    "ttl_seconds": 120,
                }
            ),
            encoding="utf-8",
        )
        self.lease_file.chmod(0o600)

        st = json.loads(self._roll("--mode", "lock-status").stdout)
        self.assertFalse(st["lease_active"])
        self.assertTrue(st["lease"]["expired"])
        self.assertEqual(st["lease"]["remaining_seconds"], 0)

        take = self._roll("--mode", "lock-acquire", "--lock-owner", "fresh-owner")
        self.assertEqual(take.returncode, 0, take.stderr)
        self.assertIn("acquired lease", take.stdout)

    def test_mutating_mode_respects_antigravity_conversation_owner(self) -> None:
        acq = self._roll("--mode", "lock-acquire", env={"ANTIGRAVITY_CONVERSATION_ID": "conv-holder-111"})
        self.assertEqual(acq.returncode, 0, acq.stderr)

        url = self._start_mock_gateway()
        key = self._make_key()

        # Different conversation refused.
        refused = self._roll(
            "--mode", "fence",
            "--primary-instance-url", url,
            "--replication-key-file", str(key),
            env={"ANTIGRAVITY_CONVERSATION_ID": "conv-other-222"},
        )
        self.assertNotEqual(refused.returncode, 0)
        self.assertIn("conv-holder-111", refused.stderr)

        # Same conversation allowed.
        allowed = self._roll(
            "--mode", "fence",
            "--primary-instance-url", url,
            "--replication-key-file", str(key),
            env={"ANTIGRAVITY_CONVERSATION_ID": "conv-holder-111"},
        )
        self.assertEqual(allowed.returncode, 0, allowed.stderr)

        # Dry-run succeeds even for a different conversation.
        dry = self._roll(
            "--mode", "fence",
            "--primary-instance-url", url,
            "--dry-run",
            env={"ANTIGRAVITY_CONVERSATION_ID": "conv-other-222"},
        )
        self.assertEqual(dry.returncode, 0, dry.stderr)

        # Read-only preflight succeeds even for a different conversation.
        pre = self._roll(
            "--mode", "preflight",
            "--skip-public-check",
            env={"ANTIGRAVITY_CONVERSATION_ID": "conv-other-222"},
        )
        self.assertEqual(pre.returncode, 0, pre.stderr)

        # Read-only manifest-check succeeds even for a different conversation.
        fx = ManifestFixture()
        self.addCleanup(fx.close)
        info, compose = worker_info()
        fx.extra["/prpc/Worker.Info"] = info
        fx.publish([release(compose)])
        mc = self._roll(
            "--mode", "manifest-check",
            "--manifest-url", fx.manifest_url,
            "--target-attestation-url", f"{fx.origin}/prpc/Worker.Info",
            "--standby-instance-id", INSTANCE,
            env={**fx.env(), "ANTIGRAVITY_CONVERSATION_ID": "conv-other-222"},
        )
        self.assertEqual(mc.returncode, 0, mc.stderr)

    def test_concurrent_same_owner_refused_and_sigterm_runs_cleanup_and_releases(self) -> None:
        env_file = self.td / "env.standby"
        _make_fake_env(REPO_ROOT / "deploy" / "tee" / "docker-compose.standby.yaml", env_file)
        started = self.td / "started"
        seen_env = self.td / "child-env.txt"
        marker = self.td / "roll-marker.json"
        phala = self.td / "phala-sleep"
        phala.write_text(
            f"""#!/usr/bin/env bash
env > "{seen_env}"
touch "{started}"
sleep 15
""",
            encoding="utf-8",
        )
        phala.chmod(0o755)

        p1 = subprocess.Popen(
            [
                "bash", str(ROLL_SCRIPT),
                "--mode", "deploy-standby",
                "--standby-cvm-id", "cvm-standby-12345",
                "--standby-env", str(env_file),
                "--phala-bin", str(phala),
                "--roll-marker", str(marker),
                "--lock-owner", "same-owner",
            ],
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            text=True,
            env=self._env(),
        )
        try:
            deadline = time.time() + 10
            while not started.exists() and time.time() < deadline:
                time.sleep(0.05)
            self.assertTrue(started.exists(), "first process did not start phala stub")

            # Child must NOT inherit _MALIBU_LOCK_NONCE.
            child_env_text = seen_env.read_text(encoding="utf-8")
            self.assertNotIn("_MALIBU_LOCK_NONCE=", child_env_text)

            # lock-status reports process_locked=True and NEVER leaks nonce.
            st_proc = self._roll("--mode", "lock-status")
            self.assertEqual(st_proc.returncode, 0, st_proc.stderr)
            st = json.loads(st_proc.stdout)
            self.assertTrue(st["process_locked"])
            self.assertEqual(st["process"]["owner"], "same-owner")
            self.assertNotIn("nonce", st_proc.stdout)

            # Concurrent mutating call with the SAME owner must be refused.
            p2 = self._roll(
                "--mode", "deploy-standby",
                "--standby-cvm-id", "cvm-standby-12345",
                "--standby-env", str(env_file),
                "--phala-bin", str(phala),
                "--lock-owner", "same-owner",
            )
            self.assertNotEqual(p2.returncode, 0)
            self.assertIn("busy", p2.stderr)
            self.assertNotIn("nonce", p2.stdout + p2.stderr)

            # Send SIGTERM to wrapper; child cleanup trap must remove roll marker and release flock.
            p1.send_signal(signal.SIGTERM)
            out1, err1 = p1.communicate(timeout=20)
            self.assertEqual(p1.returncode, 143, out1 + err1)
            self.assertIn("cleaning up", out1)
            self.assertFalse(marker.exists(), "roll marker should be removed by child cleanup trap on SIGTERM")
            self.assertNotIn("nonce", out1 + err1)
        finally:
            if p1.poll() is None:
                p1.kill()
                p1.communicate()

        # After SIGTERM exit, lock is released and metadata truncated.
        st_after = json.loads(self._roll("--mode", "lock-status").stdout)
        self.assertFalse(st_after["process_locked"])
        self.assertEqual(self.lock_file.read_bytes(), b"")

    def test_spoofed_nonce_fails_closed(self) -> None:
        url = self._start_mock_gateway()
        key = self._make_key()
        proc = self._roll(
            "--mode", "fence",
            "--primary-instance-url", url,
            "--replication-key-file", str(key),
            env={"_MALIBU_LOCK_NONCE": "deadbeef" * 8},
        )
        self.assertNotEqual(proc.returncode, 0)
        self.assertIn("ERROR", proc.stderr)
        self.assertNotIn("deadbeef", proc.stdout + proc.stderr)

        # While a lock IS actively held by another process, a spoofed nonce
        # (and even the real nonce from a different PPID) fails closed.
        ready = self.td / "holder-ready"
        holder = subprocess.Popen(
            [
                sys.executable, "-I", "-B", str(LOCK_HELPER),
                "run", "--lock-file", str(self.lock_file), "--owner", "real-holder", "--mode", "test",
                "--", sys.executable, "-c",
                f"import pathlib, time; pathlib.Path({str(ready)!r}).write_text('ok'); time.sleep(10)",
            ],
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            text=True,
            env=self._env(),
        )
        try:
            deadline = time.time() + 10
            while not ready.exists() and time.time() < deadline:
                time.sleep(0.05)
            self.assertTrue(ready.exists(), "lock holder did not start")

            ver = self._helper(
                "verify",
                "--lock-file", str(self.lock_file),
                env={"_MALIBU_LOCK_NONCE": "deadbeef" * 8},
            )
            self.assertNotEqual(ver.returncode, 0)
            self.assertIn("nonce mismatch", ver.stderr)

            # Even if an unrelated process reads the real nonce from the 0600 lock
            # file, verify fails closed because its PPID is not the holder.
            meta = json.loads(self.lock_file.read_text(encoding="utf-8"))
            replay = self._helper(
                "verify",
                "--lock-file", str(self.lock_file),
                env={"_MALIBU_LOCK_NONCE": meta["nonce"]},
            )
            self.assertNotEqual(replay.returncode, 0)
            self.assertIn("caller process does not match", replay.stderr)
        finally:
            holder.terminate()
            holder.communicate(timeout=10)

    def test_security_symlinks_permissions_and_hardlinks_refused(self) -> None:
        # Symlink lock file.
        real = self.td / "real.lock"
        real.write_bytes(b"")
        real.chmod(0o600)
        os.symlink(real, self.lock_file)
        self.assertNotEqual(self._roll("--mode", "lock-acquire").returncode, 0)
        self.assertNotEqual(self._roll("--mode", "lock-status").returncode, 0)
        self.lock_file.unlink()

        # 0644 lock file.
        self.lock_file.write_bytes(b"")
        self.lock_file.chmod(0o644)
        p = self._roll("--mode", "lock-acquire")
        self.assertNotEqual(p.returncode, 0)
        self.assertIn("0600", p.stderr)
        self.lock_file.unlink()

        # Hardlinked lock file.
        real.chmod(0o600)
        os.link(real, self.lock_file)
        p_hl = self._roll("--mode", "lock-acquire")
        self.assertNotEqual(p_hl.returncode, 0)
        self.assertIn("hardlink", p_hl.stderr)
        self.lock_file.unlink()

        # Symlink lease file.
        self.lock_file.write_bytes(b"")
        self.lock_file.chmod(0o600)
        real_lease = self.td / "real.lease.json"
        real_lease.write_text("{}", encoding="utf-8")
        real_lease.chmod(0o600)
        os.symlink(real_lease, self.lease_file)
        self.assertNotEqual(self._roll("--mode", "lock-acquire").returncode, 0)
        self.assertNotEqual(self._roll("--mode", "lock-release").returncode, 0)
        self.assertNotEqual(self._roll("--mode", "lock-status").returncode, 0)
        self.lease_file.unlink()

        # 0644 lease file.
        self.lease_file.write_text("{}", encoding="utf-8")
        self.lease_file.chmod(0o644)
        p_lp = self._roll("--mode", "lock-acquire")
        self.assertNotEqual(p_lp.returncode, 0)
        self.assertIn("0600", p_lp.stderr)
        self.lease_file.unlink()

        # Symlink parent directory.
        real_dir = self.td / "real_dir"
        real_dir.mkdir(mode=0o700)
        link_dir = self.td / "link_dir"
        os.symlink(real_dir, link_dir)
        p_pd = self._roll("--mode", "lock-acquire", "--lock-file", str(link_dir / "deploy.lock"))
        self.assertNotEqual(p_pd.returncode, 0)
        self.assertIn("symlink", p_pd.stderr)

        # World-readable existing parent directory (0755) refused.
        open_dir = self.td / "open_dir"
        open_dir.mkdir(mode=0o755)
        open_dir.chmod(0o755)
        p_od = self._roll("--mode", "lock-acquire", "--lock-file", str(open_dir / "deploy.lock"))
        self.assertNotEqual(p_od.returncode, 0)
        self.assertIn("0700", p_od.stderr)

    def test_malformed_oversized_and_extreme_timestamp_lease_recovery(self) -> None:
        self.lock_file.write_bytes(b"")
        self.lock_file.chmod(0o600)

        for label, content in (
            ("empty", ""),
            ("bad_json", "{not json"),
            ("non_object", "[]"),
            ("oversized", "x" * 70000),
            ("huge_int", '{"n": ' + ("9" * 5000) + "}"),
            (
                "extreme_offset",
                json.dumps(
                    {
                        "version": 1,
                        "owner": "weird",
                        "expires_at": "9999-12-31T23:59:59-01:00",
                    }
                ),
            ),
        ):
            with self.subTest(label=label):
                self.lease_file.write_text(content, encoding="utf-8")
                self.lease_file.chmod(0o600)
                st = self._roll("--mode", "lock-status")
                self.assertEqual(st.returncode, 0, st.stderr)
                self.assertIsNotNone(json.loads(st.stdout)["lease_error"])
                refused = self._roll("--mode", "lock-acquire", "--lock-owner", "recover-owner")
                self.assertNotEqual(refused.returncode, 0)
                recovered = self._roll(
                    "--mode", "lock-acquire", "--lock-owner", "recover-owner", "--force-break-lock"
                )
                self.assertEqual(recovered.returncode, 0, recovered.stderr)
                self.assertIn("WARNING", recovered.stderr)

    def test_orphaned_lease_release_and_run_missing_exec(self) -> None:
        # Orphaned lease file with no lock file can still be released safely.
        now = dt.datetime.now(dt.timezone.utc).replace(microsecond=0)
        exp = now + dt.timedelta(seconds=300)
        self.lease_file.write_text(
            json.dumps(
                {
                    "version": 1,
                    "owner": "orphan-owner",
                    "expires_at": exp.isoformat().replace("+00:00", "Z"),
                    "ttl_seconds": 300,
                }
            ),
            encoding="utf-8",
        )
        self.lease_file.chmod(0o600)
        self.assertFalse(self.lock_file.exists())
        rel = self._roll("--mode", "lock-release", "--lock-owner", "orphan-owner")
        self.assertEqual(rel.returncode, 0, rel.stderr)
        self.assertFalse(self.lease_file.exists())

        # Missing executable under run returns 127 cleanly.
        missing = self._helper(
            "run", "--lock-file", str(self.lock_file), "--owner", "exec-test", "--mode", "test",
            "--", "/nonexistent/malibu-no-such-bin",
        )
        self.assertEqual(missing.returncode, 127, missing.stderr)

    def test_macos_tmp_subdir_creation_and_home_fallback(self) -> None:
        # Creating a missing directory under /tmp (a symlink on macOS) works cleanly.
        with tempfile.TemporaryDirectory(dir="/tmp") as tmp_root:
            nested = Path(tmp_root) / "nested" / "sub" / "deploy.lock"
            proc = self._roll("--mode", "lock-acquire", "--lock-file", str(nested), "--lock-owner", "tmp-test")
            self.assertEqual(proc.returncode, 0, proc.stderr)
            self.assertEqual(nested.parent.stat().st_mode & 0o777, 0o700)

        # HOME fallback works when XDG_STATE_HOME is absent or relative.
        fake_home = self.td / "home"
        fake_home.mkdir(mode=0o700)
        env = {**os.environ, **_BASE_ENV_SCRUB, "HOME": str(fake_home), "XDG_STATE_HOME": "relative/path"}
        env.pop("MALIBU_GATEWAY_DEPLOY_LOCK", None)
        proc = subprocess.run(
            ["bash", str(ROLL_SCRIPT), "--mode", "lock-acquire", "--lock-owner", "home-test"],
            capture_output=True,
            text=True,
            env=env,
            timeout=30,
        )
        self.assertEqual(proc.returncode, 0, proc.stderr)
        self.assertTrue((fake_home / ".local" / "state" / "malibu" / "gateway-deploy.lock").is_file())

    def test_invalid_inputs_and_flag_combinations_refused(self) -> None:
        cases = [
            ["--mode", "lock-acquire", "--lock-owner", "has space"],
            ["--mode", "lock-acquire", "--lock-owner", "bad\nline"],
            ["--mode", "lock-acquire", "--lock-owner", "trailing\n"],
            ["--mode", "lock-acquire", "--lock-owner", ""],
            ["--mode", "lock-acquire", "--lock-owner", "a" * 129],
            ["--mode", "lock-acquire", "--lock-ttl", "59"],
            ["--mode", "lock-acquire", "--lock-ttl", "7201"],
            ["--mode", "lock-acquire", "--lock-ttl", "abc"],
            ["--mode", "lock-acquire", "--lock-ttl", " 120 "],
            ["--mode", "lock-acquire", "--lock-ttl", "1_2_0"],
            ["--mode", "lock-acquire", "--lock-ttl", ""],
            ["--mode", "lock-acquire", "--lock-reason", "bad\nreason"],
            ["--mode", "lock-acquire", "--lock-reason", "x" * 257],
            ["--mode", "lock-acquire", "--lock-file", "-bad.lock"],
            ["--mode", "lock-acquire", "--lock-file", "relative.lock"],
            ["--mode", "lock-acquire", "--lock-file", ""],
            ["--mode", "lock-acquire", "--dry-run"],
            ["--mode", "lock-acquire", "--primary-url", "https://example.com"],
            ["--mode", "lock-release", "--lock-ttl", "120"],
            ["--mode", "lock-release", "--lock-reason", "nope"],
            ["--mode", "lock-status", "--lock-owner", "nope"],
            ["--mode", "lock-status", "--force-break-lock"],
            ["--mode", "preflight", "--force-break-lock"],
            ["--mode", "preflight", "--lock-ttl", "120"],
            ["--mode", "preflight", "--lock-reason", "nope"],
        ]
        for args in cases:
            with self.subTest(args=args):
                proc = self._roll(*args)
                self.assertNotEqual(proc.returncode, 0, proc.stdout + proc.stderr)

    def test_xdg_state_home_default_path_creates_0700_dir(self) -> None:
        xdg = self.td / "xdg-state"
        env = {
            **os.environ,
            **_BASE_ENV_SCRUB,
            "XDG_STATE_HOME": str(xdg),
        }
        env.pop("MALIBU_GATEWAY_DEPLOY_LOCK", None)
        proc = subprocess.run(
            ["bash", str(ROLL_SCRIPT), "--mode", "lock-acquire", "--lock-owner", "xdg-test"],
            capture_output=True,
            text=True,
            env=env,
            timeout=30,
        )
        self.assertEqual(proc.returncode, 0, proc.stderr)
        lock_dir = xdg / "malibu"
        self.assertTrue(lock_dir.is_dir())
        self.assertEqual(lock_dir.stat().st_mode & 0o777, 0o700)
        self.assertTrue((lock_dir / "gateway-deploy.lock").is_file())

    def test_verify_child_env_scrubbed_and_wrapper_env_scrubbed(self) -> None:
        # Intercept `python3 ... gateway_deploy_lock.py verify` via a PATH shim to
        # assert none of the 6 secret env vars are passed to `verify` while
        # `_MALIBU_LOCK_NONCE` IS present for verification only.
        url = self._start_mock_gateway()
        shim_dir = self.td / "py-shim"
        shim_dir.mkdir(mode=0o700)
        verify_env_file = self.td / "verify-env.txt"
        shim = shim_dir / "python3"
        shim.write_text(
            f"""#!/usr/bin/env bash
if [[ "$*" == *"gateway_deploy_lock.py verify"* ]]; then
  env > "{verify_env_file}"
fi
exec "{sys.executable}" "$@"
""",
            encoding="utf-8",
        )
        shim.chmod(0o755)
        secret_vars = {
            "GATEWAY_OPERATOR_KEY": "op-secret-" + "x" * 32,
            "GATEWAY_REPLICATION_KEY": "repl-secret-" + "x" * 32,
            "GATEWAY_ADMIN_READ_KEY": "read-secret-" + "x" * 32,
            "GATEWAY_ADMIN_KEY": "admin-secret-" + "x" * 32,
            "COORDINATOR_OPERATOR_KEY": "coord-secret-" + "x" * 32,
            "PHALA_CLOUD_API_KEY": "phala-secret-" + "x" * 32,
        }
        proc = self._roll(
            "--mode", "fence",
            "--primary-instance-url", url,
            env={**secret_vars, "PATH": f"{shim_dir}{os.pathsep}{os.environ['PATH']}"},
        )
        self.assertEqual(proc.returncode, 0, proc.stderr + proc.stdout)
        verify_env = verify_env_file.read_text(encoding="utf-8")
        self.assertIn("_MALIBU_LOCK_NONCE=", verify_env)
        for name in secret_vars:
            self.assertNotIn(f"{name}=", verify_env)

        # Verify cmd_run scrubs secret env vars from the wrapper's own os.environ
        # immediately after Popen() while still forwarding them to child_env.
        import importlib.util
        from unittest import mock

        spec = importlib.util.spec_from_file_location("gdl_mod", LOCK_HELPER)
        assert spec is not None and spec.loader is not None
        gdl = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(gdl)

        saved_env = {k: os.environ.get(k) for k in secret_vars}
        captured_child_env: dict[str, str] = {}

        class _FakeChild:
            pid = 42424

            def poll(self) -> int:
                return 0

            def wait(self) -> int:
                # Assert wrapper already scrubbed all secret env vars while child is live.
                for name in secret_vars:
                    assert name not in os.environ, f"{name} still in wrapper env during child.wait()"
                return 0

        def _fake_popen(*_a: object, **kw: object) -> _FakeChild:
            captured_child_env.update(kw["env"])  # type: ignore[arg-type]
            # Keep a duplicate of the startup pipe read end open so os.write(w_fd, b"1")
            # does not hit BrokenPipeError when cmd_run closes its copy of r_fd.
            dup_r = os.dup(kw["pass_fds"][0])  # type: ignore[index]
            self.addCleanup(os.close, dup_r)
            return _FakeChild()

        try:
            os.environ.update(secret_vars)
            args = gdl._build_parser().parse_args(
                ["run", "--lock-file", str(self.lock_file), "--owner", "scrub-test", "--mode", "test", "--", "true"]
            )
            with mock.patch.object(gdl.subprocess, "Popen", side_effect=_fake_popen):
                rc = gdl.cmd_run(args)
            self.assertEqual(rc, 0)
            for name, val in secret_vars.items():
                self.assertEqual(captured_child_env.get(name), val)
                self.assertNotIn(name, os.environ)
        finally:
            for k, v in saved_env.items():
                if v is None:
                    os.environ.pop(k, None)
                else:
                    os.environ[k] = v

    def test_wrapper_sigkill_aborts_child_before_next_mutation(self) -> None:
        # Start a switch with a live manifest server; SIGKILL the wrapper PID
        # when the child fetches /prpc/Worker.Info (after verify, before any POST).
        fx = ManifestFixture()
        self.addCleanup(fx.close)
        info, compose = worker_info()
        fx.publish([release(compose)])
        killed = threading.Event()
        posts: list[str] = []
        lock_file = self.lock_file

        class _SwitchKillHandler(http.server.BaseHTTPRequestHandler):
            def log_message(self, _fmt: str, *_args: object) -> None:
                pass

            def do_GET(self) -> None:
                if self.path == "/prpc/Worker.Info" and not killed.is_set():
                    meta = json.loads(lock_file.read_text(encoding="utf-8"))
                    os.kill(int(meta["wrapper_pid"]), signal.SIGKILL)
                    killed.set()
                    time.sleep(0.2)
                    self.send_response(200)
                    self.send_header("Content-Type", "application/json")
                    self.end_headers()
                    self.wfile.write(info)
                    return
                if self.path == "/prpc/Worker.Info":
                    self.send_response(200)
                    self.send_header("Content-Type", "application/json")
                    self.end_headers()
                    self.wfile.write(info)
                    return
                if self.path == "/healthz":
                    self.send_response(200)
                    self.end_headers()
                    self.wfile.write(b'{"status":"ok"}')
                    return
                role = "primary" if self.server.role == "primary" else "standby"  # type: ignore[attr-defined]
                self.send_response(200)
                self.send_header("Content-Type", "application/json")
                self.end_headers()
                if role == "primary":
                    payload = {
                        "ok": True,
                        "role": "primary",
                        "automatic_role": True,
                        "fenced": False,
                        "drained": False,
                        "draining": False,
                        "journal_pending": 0,
                        "journal_quarantined": 0,
                        "journal_malformed": 0,
                        "journal_torn_tails": 0,
                        "sources": {"gateway": "abcd1234/5"},
                    }
                else:
                    payload = {
                        "ok": True,
                        "role": "standby",
                        "automatic_role": True,
                        "manifest_parity": True,
                        "serving_parity": True,
                        "certs_parity": True,
                        "promoted": False,
                        "follower_paused": False,
                        "follower_halted": False,
                        "databases": {"gateway": {"verified": True, "stopped": False, "verified_at": "pass-0"}},
                    }
                self.wfile.write(json.dumps(payload).encode("utf-8"))

            def do_POST(self) -> None:
                posts.append(self.path)
                self.send_response(500)
                self.end_headers()

        servers = {}
        for name in ("pub", "primary", "standby"):
            srv = http.server.ThreadingHTTPServer(("127.0.0.1", 0), _SwitchKillHandler)
            srv.role = name  # type: ignore[attr-defined]
            srv.daemon_threads = True
            threading.Thread(target=srv.serve_forever, daemon=True).start()
            self.addCleanup(srv.server_close)
            self.addCleanup(srv.shutdown)
            servers[name] = f"http://127.0.0.1:{srv.server_port}"

        key = self._make_key("sw.key")
        err_log = self.td / "child-err.log"
        out_log = self.td / "child-out.log"
        child_pid_box: list[int] = []

        def _cleanup_child() -> None:
            for cpid in child_pid_box:
                try:
                    os.kill(cpid, signal.SIGKILL)
                except OSError:
                    pass

        self.addCleanup(_cleanup_child)
        with open(out_log, "w", encoding="utf-8") as fout, open(err_log, "w", encoding="utf-8") as ferr:
            proc = subprocess.Popen(
                [
                    "bash", str(ROLL_SCRIPT),
                    "--mode", "switch",
                    "--primary-url", servers["pub"],
                    "--primary-instance-url", servers["primary"],
                    "--standby-url", servers["standby"],
                    "--replication-key-file", str(key),
                    "--manifest-url", fx.manifest_url,
                    "--target-attestation-url", f"{servers['standby']}/prpc/Worker.Info",
                    "--standby-instance-id", INSTANCE,
                ],
                stdout=fout,
                stderr=ferr,
                env=self._env(fx.env()),
            )
            try:
                rc = proc.wait(timeout=20)
            except subprocess.TimeoutExpired:
                proc.kill()
                proc.wait(timeout=5)
                raise
            self.assertEqual(rc, -signal.SIGKILL)
            self.assertTrue(killed.is_set(), "wrapper was never SIGKILLed")
            if self.lock_file.exists():
                raw = self.lock_file.read_text(encoding="utf-8").strip()
                if raw:
                    child_pid_box.append(int(json.loads(raw)["child_pid"]))
            # Wait for the orphaned child to detect dead wrapper and abort.
            deadline = time.time() + 15
            while time.time() < deadline:
                text = err_log.read_text(encoding="utf-8")
                if "exited unexpectedly" in text and "aborting before next mutation" in text:
                    break
                time.sleep(0.1)

        err_text = err_log.read_text(encoding="utf-8")
        self.assertIn("exited unexpectedly", err_text)
        self.assertIn("aborting before next mutation", err_text)
        self.assertEqual(posts, [], f"expected zero mutating POSTs after wrapper SIGKILL, got {posts}")

    def test_fence_force_break_lock_end_to_end_preserves_other_owners_lease(self) -> None:
        acq = self._roll(
            "--mode", "lock-acquire",
            "--lock-owner", "other-session",
            "--lock-ttl", "600",
            "--lock-reason", "ongoing work",
        )
        self.assertEqual(acq.returncode, 0, acq.stderr)
        before_lease = self.lease_file.read_text(encoding="utf-8")
        url = self._start_mock_gateway()
        key = self._make_key("fb.key")

        # Without --force-break-lock, fence fails closed naming the holder.
        refused = self._roll(
            "--mode", "fence",
            "--primary-instance-url", url,
            "--replication-key-file", str(key),
            "--lock-owner", "override-session",
        )
        self.assertNotEqual(refused.returncode, 0)
        self.assertIn("other-session", refused.stderr)

        # With --force-break-lock, fence warns loudly, succeeds, and leaves the
        # other owner's lease file untouched on disk.
        forced = self._roll(
            "--mode", "fence",
            "--primary-instance-url", url,
            "--replication-key-file", str(key),
            "--lock-owner", "override-session",
            "--force-break-lock",
        )
        self.assertEqual(forced.returncode, 0, forced.stderr + forced.stdout)
        self.assertIn("WARNING", forced.stderr)
        self.assertIn("other-session", forced.stderr)
        self.assertEqual(self.lease_file.read_text(encoding="utf-8"), before_lease)

    def test_cmd_run_force_break_malformed_lease_warns_and_leaves_file(self) -> None:
        self.lock_file.write_bytes(b"")
        self.lock_file.chmod(0o600)
        self.lease_file.write_text("{broken", encoding="utf-8")
        self.lease_file.chmod(0o600)
        refused = self._helper(
            "run", "--lock-file", str(self.lock_file), "--owner", "r1", "--mode", "fence", "--", "true"
        )
        self.assertNotEqual(refused.returncode, 0)
        self.assertIn("malformed", refused.stderr)
        forced = self._helper(
            "run", "--lock-file", str(self.lock_file), "--owner", "r1", "--mode", "fence", "--force-break-lock", "--", "true"
        )
        self.assertEqual(forced.returncode, 0, forced.stderr)
        self.assertIn("left unchanged", forced.stderr)
        self.assertEqual(self.lease_file.read_text(encoding="utf-8"), "{broken")


if __name__ == "__main__":
    unittest.main()
