#!/usr/bin/env python3
"""Hermetic tests for the gateway-roll.sh enclave release manifest modes (manifest-check,
manifest-publish, the deploy-prod checks). Throwaway keys only; loopback HTTP."""
from __future__ import annotations

import hashlib
import http.server
import json
import os
import subprocess
import tempfile
import threading
import unittest
from pathlib import Path

from scripts.tests.test_gateway_roll import _make_fake_env, _stand_in_policy_path
from scripts.tests.enclave_manifest_fixture import (
    DENYLIST,
    INSTANCE,
    MANIFEST,
    STUB_SIGNER,
    ManifestFixture,
    fake_malibu,
    phala_cvm_attestation,
    publish_stubs,
    release,
    worker_info,
)

CVM_UUID = "11111111-2222-3333-4444-555555555555"

REPO_ROOT = Path(__file__).resolve().parents[2]
SCRIPT = REPO_ROOT / "scripts" / "ops" / "gateway-roll.sh"
_NO_KEY_ENV = {"GATEWAY_OPERATOR_KEY": "", "GATEWAY_REPLICATION_KEY": "", "GATEWAY_ADMIN_READ_KEY": "",
               "MALIBU_RELEASE_SIGNING_KEY_FILE": ""}

class RollModesTest(unittest.TestCase):
    def setUp(self) -> None:
        self.fx = ManifestFixture()
        self.addCleanup(self.fx.close)
        self.info, self.compose = worker_info()
        self.fx.extra["/prpc/Worker.Info"] = self.info
        self.target = ["--target-attestation-url", f"{self.fx.origin}/prpc/Worker.Info", "--standby-instance-id", INSTANCE]

    def run_roll(self, *args: str, env: dict[str, str] | None = None) -> subprocess.CompletedProcess:
        return subprocess.run(["bash", str(SCRIPT), "--manifest-url", self.fx.manifest_url, *args],
                              capture_output=True, text=True, timeout=120,
                              env={**os.environ, **_NO_KEY_ENV, **self.fx.env(), **(env or {})})

    def test_manifest_check_mode(self) -> None:
        proc = self.run_roll("--mode", "manifest-check", *self.target)
        self.assertNotEqual(proc.returncode, 0)
        self.assertIn("refused by the enclave release manifest gate (rc=10)", proc.stderr)
        self.assertIn("--mode manifest-publish", proc.stderr)
        self.fx.publish([release(self.compose)])
        proc = self.run_roll("--mode", "manifest-check", *self.target)
        self.assertEqual(proc.returncode, 0, proc.stderr + proc.stdout)
        self.assertIn("gate passed for --mode manifest-check", proc.stdout)

    def test_option_validation(self) -> None:
        cases = [
            (["--mode", "manifest-check"], "needs --standby-cvm-id, --standby-url, --target-attestation-url"),
            (["--mode", "manifest-check", *self.target, "--target-compose-hash", "ab" * 32], "give only one of"),
            (["--mode", "manifest-check", "--target-compose-hash", "xyz"], "must be 64 hex"),
            (["--mode", "manifest-check", *self.target, "--allow-unlisted-compose-hash"], "used only with --mode switch, roll, rollback or deploy-prod"),
            (["--mode", "fence", *self.target, "--primary-instance-url", "http://127.0.0.1:9"], "used only with --mode preflight"),
            (["--mode", "roll", *self.target], "used only with --mode preflight"),
            (["--mode", "manifest-publish", *self.target], "needs --to-ref"),
            (["--mode", "manifest-publish", *self.target, "--to-ref", "HEAD"], "needs --malibu-repo"),
            (["--mode", "manifest-publish", "--target-compose-hash", "ab" * 32, "--to-ref", "HEAD"], "measures the target"),
            (["--mode", "manifest-publish", "--target-attestation-url", "https://x.example/prpc/Worker.Info", "--to-ref", "HEAD"], "needs the standby's dstack instance id"),
            (["--mode", "deploy-prod", "--target-attestation-file", "/nonexistent"], "measures the deployed CVM"),
        ]
        for args, msg in cases:
            with self.subTest(args=args):
                proc = self.run_roll(*args)
                self.assertNotEqual(proc.returncode, 0)
                self.assertIn(msg, proc.stderr)

    def _fake_malibu(self, root: Path, signer: str = STUB_SIGNER) -> Path:
        return fake_malibu(self.fx, root, signer)

    def publish_env(self, root: Path, verifier_rc: int = 0, signer: str = STUB_SIGNER) -> dict[str, str]:
        verifier, pins = publish_stubs(root, verifier_rc, signer)
        return {"GATEWAY_ROLL_TEST_SIGNER_PINS": pins, "GATEWAY_ROLL_TEST_APP_COMPOSE_VERIFIER": str(verifier)}

    def test_manifest_publish_signs_opens_pr_and_waits_until_live(self) -> None:
        with tempfile.TemporaryDirectory() as td:
            root = Path(td)
            origin = self._fake_malibu(root)
            gh_log = root / "gh.log"
            gh = root / "gh"
            # "Merging and deploying": serve the PR branch's files.
            gh.write_text(f"""#!/usr/bin/env bash
printf '%s\\n' "$*" >> "{gh_log}"
head=""; while [[ $# -gt 0 ]]; do [[ "$1" == --head ]] && head="$2"; shift; done
for f in {MANIFEST} {MANIFEST}.sig; do
  git --git-dir="{origin}" show "$head:public/.well-known/$f" > "{self.fx.www}/$f"
done
echo https://github.com/MalibuAI/malibu/pull/999
""")
            gh.chmod(0o755)
            key_copy = root / "release.pem"
            key_copy.write_bytes(self.fx.release_key.read_bytes())
            key_copy.chmod(0o644)
            base = ["--mode", "manifest-publish", *self.target, "--malibu-repo", str(root / "malibu"),
                    "--gh-bin", str(gh), "--manifest-publish-timeout", "30", "--to-ref", "HEAD"]
            env = self.publish_env(root)
            proc = self.run_roll(*base, "--release-key-file", str(key_copy), env=env)
            self.assertNotEqual(proc.returncode, 0)
            self.assertIn("chmod 600", proc.stderr)
            key_copy.chmod(0o600)

            # A failing app_compose verification signs nothing.
            proc = self.run_roll(*base, "--release-key-file", str(key_copy), env=self.publish_env(root, verifier_rc=1))
            self.assertNotEqual(proc.returncode, 0)
            self.assertIn("is not the reviewed deployment", proc.stderr)
            self.assertFalse(gh_log.exists())
            # A signer that is not the pinned one is refused.
            proc = self.run_roll(*base, "--release-key-file", str(key_copy),
                                 env={**env, "GATEWAY_ROLL_TEST_SIGNER_PINS": f"scripts/sign-enclave-releases.mjs={'0' * 64}"})
            self.assertNotEqual(proc.returncode, 0)
            self.assertIn("not the version pinned", proc.stderr)
            self.assertFalse(gh_log.exists())

            proc = self.run_roll(*base, "--release-key-file", str(key_copy), env=env)
            self.assertEqual(proc.returncode, 0, proc.stderr + proc.stdout)
            out = proc.stdout + proc.stderr
            self.assertIn("signed manifest v6 lists the target as current", out)
            self.assertIn("opened https://github.com/MalibuAI/malibu/pull/999", out)
            self.assertIn("live manifest v6 lists the target", out)
            self.assertNotIn(str(key_copy), out)
            self.assertNotIn("PRIVATE KEY", out)
            pr_args = gh_log.read_text()
            self.assertIn("pr create -R MalibuAI/malibu --base main --head enclave-release/", pr_args)
            self.assertNotIn("merge", pr_args)
            served = json.loads((self.fx.www / MANIFEST).read_bytes())
            self.assertEqual(served["version"], 6)
            self.assertEqual([r["role"] for r in served["releases"]], ["current", "previous"])
            head = subprocess.run(["git", "-C", str(REPO_ROOT), "rev-parse", "HEAD"], capture_output=True, text=True).stdout.strip()
            self.assertEqual(served["releases"][0]["malibu_core_commit"], head)
            # Temporary worktree and local branch are gone.
            wts = subprocess.run(["git", "-C", str(root / "malibu"), "worktree", "list"], capture_output=True, text=True).stdout
            self.assertEqual(len(wts.strip().splitlines()), 1, wts)
            branches = subprocess.run(["git", "-C", str(root / "malibu"), "branch"], capture_output=True, text=True).stdout
            self.assertNotIn("enclave-release/", branches)

            # Now listed: the gate passes and publish has nothing to do.
            proc = self.run_roll(*base, "--release-key-file", str(key_copy), env=env)
            self.assertEqual(proc.returncode, 0, proc.stderr + proc.stdout)
            self.assertIn("nothing to publish", proc.stdout)

    def test_manifest_publish_times_out_when_never_live(self) -> None:
        with tempfile.TemporaryDirectory() as td:
            root = Path(td)
            self._fake_malibu(root)
            gh = root / "gh"
            gh.write_text("#!/usr/bin/env bash\necho https://github.com/MalibuAI/malibu/pull/998\n")
            gh.chmod(0o755)
            proc = self.run_roll("--mode", "manifest-publish", *self.target, "--malibu-repo", str(root / "malibu"),
                                 "--gh-bin", str(gh), "--manifest-publish-timeout", "0", "--to-ref", "HEAD",
                                 "--release-key-file", str(self.fx.release_key), env=self.publish_env(root))
            self.assertNotEqual(proc.returncode, 0)
            self.assertIn("does not serve manifest v6 with the target after 0s; PR: https://github.com/MalibuAI/malibu/pull/998", proc.stderr)

    def test_manifest_publish_refuses_a_signer_that_loads_unpinned_code(self) -> None:
        signer = "import './helper.mjs';\n" + STUB_SIGNER
        with tempfile.TemporaryDirectory() as td:
            root = Path(td)
            self._fake_malibu(root, signer)
            gh = root / "gh"
            gh.write_text("#!/usr/bin/env bash\necho https://github.com/MalibuAI/malibu/pull/996\n")
            gh.chmod(0o755)
            proc = self.run_roll("--mode", "manifest-publish", *self.target, "--malibu-repo", str(root / "malibu"),
                                 "--gh-bin", str(gh), "--manifest-publish-timeout", "0", "--to-ref", "HEAD",
                                 "--release-key-file", str(self.fx.release_key), env=self.publish_env(root, signer=signer))
            self.assertNotEqual(proc.returncode, 0)
            self.assertIn("loads ./helper.mjs, which is not pinned", proc.stderr)
            self.assertNotIn("pull/996", proc.stdout + proc.stderr)

    def test_manifest_publish_when_the_live_current_is_revoked(self) -> None:
        old = "ab" * 32
        self.fx.publish([release(old)])
        self.fx.deny([old])
        with tempfile.TemporaryDirectory() as td:
            root = Path(td)
            self._fake_malibu(root)
            gh = root / "gh"
            gh.write_text("#!/usr/bin/env bash\necho https://github.com/MalibuAI/malibu/pull/997\n")
            gh.chmod(0o755)
            proc = self.run_roll("--mode", "manifest-publish", *self.target, "--malibu-repo", str(root / "malibu"),
                                 "--gh-bin", str(gh), "--manifest-publish-timeout", "0", "--to-ref", "HEAD",
                                 "--release-key-file", str(self.fx.release_key), env=self.publish_env(root))
            out = proc.stdout + proc.stderr
            self.assertIn("lists the target as current", out)
            self.assertIn("opened https://github.com/MalibuAI/malibu/pull/997", out)

    def _deploy_prod(self, td: Path, role: str | None, *extra: str, cvm_instance: str = INSTANCE) -> tuple[subprocess.CompletedProcess, Path]:
        env_file = td / "env.prod"
        _make_fake_env(REPO_ROOT / "deploy" / "tee" / "docker-compose.prod.yaml", env_file)
        deployed = td / "deployed"
        phala = td / "phala"
        phala.write_text(
            "#!/usr/bin/env bash\n"
            "if [[ \"$1 $2\" == 'cvms get' ]]; then\n"
            f"  printf '%s\\n' '{json.dumps({'id': 'cvm-standby-12345', 'instance_id': cvm_instance})}'\n"
            "  exit 0\nfi\n"
            f"touch '{deployed}'\n")
        phala.chmod(0o755)
        key = td / "monitor.key"
        key.write_text("m" * 40 + "\n")
        args = ["--mode", "deploy-prod", "--prod-cvm-id", "cvm-standby-12345", "--prod-env", str(env_file),
                "--phala-bin", str(phala), *extra]
        if role is not None:
            class _H(http.server.BaseHTTPRequestHandler):
                def log_message(self, *_a) -> None:
                    pass

                def do_GET(self) -> None:
                    ok = self.headers.get("Authorization") == "Bearer " + "m" * 40
                    self.send_response(200 if ok else 401)
                    self.end_headers()
                    self.wfile.write(json.dumps({"ok": True, "role": role}).encode())
            srv = http.server.ThreadingHTTPServer(("127.0.0.1", 0), _H)
            threading.Thread(target=srv.serve_forever, daemon=True).start()
            self.addCleanup(srv.server_close)
            self.addCleanup(srv.shutdown)
            args += ["--standby-url", f"http://127.0.0.1:{srv.server_port}", "--standby-monitor-key-file", str(key)]
        proc = self.run_roll(*args, env={"PATH": _stand_in_policy_path(td)})
        return proc, deployed

    def test_deploy_prod_only_onto_a_confirmed_standby_then_reports(self) -> None:
        with tempfile.TemporaryDirectory() as td:
            proc, deployed = self._deploy_prod(Path(td), None)
            self.assertNotEqual(proc.returncode, 0)
            self.assertIn("--mode deploy-prod needs --standby-url", proc.stderr)
            self.assertFalse(deployed.exists())
        with tempfile.TemporaryDirectory() as td:
            proc, deployed = self._deploy_prod(Path(td), "primary")
            self.assertNotEqual(proc.returncode, 0)
            self.assertIn("does not answer as a standby", proc.stderr)
            self.assertFalse(deployed.exists())
        with tempfile.TemporaryDirectory() as td:
            proc, deployed = self._deploy_prod(Path(td), "standby", *self.target, cvm_instance="ab" * 20)
            self.assertNotEqual(proc.returncode, 0)
            self.assertIn("is a different instance than the standby", proc.stderr)
            self.assertFalse(deployed.exists())
        with tempfile.TemporaryDirectory() as td:
            proc, deployed = self._deploy_prod(Path(td), "standby", *self.target, "--allow-unlisted-compose-hash",
                                               cvm_instance="ab" * 20)
            self.assertNotEqual(proc.returncode, 0)
            self.assertIn("even with --allow-unlisted-compose-hash", proc.stderr)
            self.assertFalse(deployed.exists())
        with tempfile.TemporaryDirectory() as td:
            proc, deployed = self._deploy_prod(Path(td), "standby")
            self.assertNotEqual(proc.returncode, 0)
            self.assertIn("needs the standby's instance id", proc.stderr)
            self.assertFalse(deployed.exists())
        with tempfile.TemporaryDirectory() as td:
            proc, deployed = self._deploy_prod(Path(td), "standby", *self.target)
            self.assertEqual(proc.returncode, 0, proc.stderr + proc.stdout)
            self.assertTrue(deployed.exists())
            self.assertIn("is instance " + INSTANCE + " (the standby)", proc.stdout)
            self.assertIn("NOT listed yet; do not switch to it before publishing", proc.stderr)
        self.fx.publish([release(self.compose)])
        with tempfile.TemporaryDirectory() as td:
            proc, deployed = self._deploy_prod(Path(td), "standby", *self.target)
            self.assertEqual(proc.returncode, 0, proc.stderr + proc.stdout)
            self.assertIn("--mode switch to it will pass the gate", proc.stdout)
        self.fx.deny([self.compose])
        with tempfile.TemporaryDirectory() as td:
            proc, deployed = self._deploy_prod(Path(td), "standby", *self.target)
            self.assertNotEqual(proc.returncode, 0)
            self.assertIn("REVOKED", proc.stderr)
        with tempfile.TemporaryDirectory() as td:
            proc, deployed = self._deploy_prod(Path(td), None, "--allow-unlisted-compose-hash")
            self.assertEqual(proc.returncode, 0, proc.stderr + proc.stdout)
            self.assertTrue(deployed.exists())
            self.assertIn("not confirmed to be the standby", proc.stderr)

    def test_standby_url_derives_the_guest_agent_and_instance_id(self) -> None:
        inst = "ef" * 20
        with tempfile.TemporaryDirectory() as td:
            env_file = Path(td) / "env.prod"
            _make_fake_env(REPO_ROOT / "deploy" / "tee" / "docker-compose.prod.yaml", env_file)
            base = ["--mode", "deploy-prod", "--prod-cvm-id", "cvm-standby-12345", "--prod-env", str(env_file),
                    "--standby-url", f"https://{inst}-8080.example.test", "--dry-run"]
            path_env = {"PATH": _stand_in_policy_path(Path(td))}
            proc = self.run_roll(*base, env=path_env)
            self.assertEqual(proc.returncode, 0, proc.stderr + proc.stdout)
            self.assertIn(f"has instance id {inst}", proc.stdout)
            self.assertIn(f"measure https://{inst}-8090.example.test/prpc/Worker.Info", proc.stdout)
            proc = self.run_roll(*base, "--standby-instance-id", INSTANCE, env=path_env)
        self.assertNotEqual(proc.returncode, 0)
        self.assertIn("--standby-instance-id differs from the instance id in --standby-url", proc.stderr)

    def test_switch_measures_only_the_standbys_own_guest_agent(self) -> None:
        inst = "ef" * 20
        proc = self.run_roll("--mode", "switch", "--standby-url", f"https://{inst.upper()}-8080.example.test",
                             "--target-attestation-url", f"{self.fx.origin}/prpc/Worker.Info", "--dry-run")
        self.assertNotEqual(proc.returncode, 0)
        self.assertIn(f"https://{inst}-8090.example.test/prpc/Worker.Info", proc.stderr)
        self.assertIn("do not give another --target-attestation-url", proc.stderr)

    def test_switch_refuses_a_saved_attestation_file(self) -> None:
        proc = self.run_roll("--mode", "switch", "--target-attestation-file", "/nonexistent",
                             "--standby-instance-id", INSTANCE, "--dry-run")
        self.assertNotEqual(proc.returncode, 0)
        self.assertIn("a saved --target-attestation-file may predate a redeploy", proc.stderr)

    def test_standby_cvm_id_and_manifest_check_auto_derive(self) -> None:
        att, compose = phala_cvm_attestation()
        self.fx.extra[f"/api/v1/cvms/{CVM_UUID}/attestation"] = att
        cvm_prefix = "cvm_standby-02_xy"
        self.fx.extra[f"/api/v1/cvms/{cvm_prefix}/attestation"] = att
        phala_env = {"GATEWAY_ROLL_TEST_PHALA_API_URL": self.fx.origin, "PHALA_CLOUD_API_KEY": "phak_roll_test_key"}

        # manifest-check with --standby-cvm-id (UUID and cvm_*)
        proc = self.run_roll("--mode", "manifest-check", "--standby-cvm-id", CVM_UUID,
                             "--standby-instance-id", INSTANCE, env=phala_env)
        self.assertNotEqual(proc.returncode, 0)
        self.assertIn("rc=10", proc.stderr)
        self.fx.publish([release(compose)])
        for cid in (CVM_UUID, cvm_prefix):
            with self.subTest(cid=cid):
                proc = self.run_roll("--mode", "manifest-check", "--standby-cvm-id", cid,
                                     "--standby-instance-id", INSTANCE, env=phala_env)
                self.assertEqual(proc.returncode, 0, proc.stderr + proc.stdout)
                self.assertIn("gate passed for --mode manifest-check", proc.stdout)
        # Non-loopback GATEWAY_ROLL_TEST_PHALA_API_URL is rejected by the gate
        proc = self.run_roll("--mode", "manifest-check", "--standby-cvm-id", CVM_UUID,
                             "--standby-instance-id", INSTANCE,
                             env={"GATEWAY_ROLL_TEST_PHALA_API_URL": "https://evil.example"})
        self.assertNotEqual(proc.returncode, 0)
        self.assertIn("--test-phala-api-url must be an http:// loopback URL", proc.stderr)
        # Bad --standby-cvm-id rejected on manifest-check / switch / manifest-publish
        for bad_cid in ("app_12345678", "../bad"):
            for mode in ("manifest-check", "switch", "manifest-publish"):
                with self.subTest(bad_cid=bad_cid, mode=mode):
                    proc = self.run_roll("--mode", mode, "--standby-cvm-id", bad_cid,
                                         "--standby-instance-id", INSTANCE, env=phala_env)
                    self.assertNotEqual(proc.returncode, 0)
        # Combining --standby-cvm-id with explicit --target-* is refused (never silently ignored)
        for mode in ("manifest-check", "switch", "manifest-publish"):
            for extra in (["--target-attestation-url", f"{self.fx.origin}/prpc/Worker.Info"],
                          ["--target-attestation-file", "/nonexistent"],
                          ["--target-compose-hash", "ab" * 32]):
                with self.subTest(mode=mode, extra=extra):
                    proc = self.run_roll("--mode", mode, "--standby-cvm-id", CVM_UUID,
                                         "--standby-url", f"https://{INSTANCE}-8080.example.test",
                                         *extra, env=phala_env)
                    self.assertNotEqual(proc.returncode, 0)
                    self.assertIn("do not combine it with", proc.stderr)
        # Malformed --standby-cvm-id is still rejected even when an explicit --target-* is passed
        proc = self.run_roll("--mode", "manifest-check", "--standby-cvm-id", "app_12345678",
                             "--target-attestation-url", f"{self.fx.origin}/prpc/Worker.Info", env=phala_env)
        self.assertNotEqual(proc.returncode, 0)
        self.assertIn("Phala CVM UUID or cvm_<id>", proc.stderr)
        # manifest-check, switch, and manifest-publish with --standby-cvm-id all require instance binding
        for mode in ("manifest-check", "switch", "manifest-publish"):
            with self.subTest(unbound_mode=mode):
                proc = self.run_roll("--mode", mode, "--standby-cvm-id", CVM_UUID, env=phala_env)
                self.assertNotEqual(proc.returncode, 0)
                self.assertIn("to bind the measurement", proc.stderr)
        # manifest-check --standby-url auto-derives guest agent URL and instance id
        inst = "ef" * 20
        with tempfile.TemporaryDirectory() as td:
            stub_node = Path(td) / "node-stub"
            stub_node.write_text("#!/usr/bin/env bash\nprintf '%s\\n' \"$*\"\nexit 0\n")
            stub_node.chmod(0o755)
            proc = self.run_roll("--mode", "manifest-check", "--standby-url", f"https://{inst}-8080.example.test",
                                 "--node-bin", str(stub_node))
            self.assertEqual(proc.returncode, 0, proc.stderr + proc.stdout)
            self.assertIn(f"--target-url https://{inst}-8090.example.test/prpc/Worker.Info", proc.stdout)
            self.assertIn(f"--expect-instance-id {inst}", proc.stdout)

        # switch --standby-cvm-id --standby-url --dry-run uses Phala Cloud API (bound to instance id)
        proc = self.run_roll("--mode", "switch", "--standby-cvm-id", CVM_UUID,
                             "--standby-url", f"https://{INSTANCE}-8080.example.test",
                             "--primary-url", "https://primary.example.test",
                             "--primary-instance-url", f"https://{'aa' * 20}-8080.example.test",
                             "--dry-run", env=phala_env)
        self.assertEqual(proc.returncode, 0, proc.stderr + proc.stdout)
        self.assertIn("gate passed for --mode switch", proc.stdout + proc.stderr)

        # manifest-publish --standby-cvm-id works end-to-end
        self.fx.publish([release("ab" * 32)])
        with tempfile.TemporaryDirectory() as td:
            root = Path(td)
            origin = self._fake_malibu(root)
            gh = root / "gh"
            gh.write_text(f"""#!/usr/bin/env bash
head=""; while [[ $# -gt 0 ]]; do [[ "$1" == --head ]] && head="$2"; shift; done
for f in {MANIFEST} {MANIFEST}.sig; do
  git --git-dir="{origin}" show "$head:public/.well-known/$f" > "{self.fx.www}/$f"
done
echo https://github.com/MalibuAI/malibu/pull/1003
""")
            gh.chmod(0o755)
            proc = self.run_roll("--mode", "manifest-publish", "--standby-cvm-id", CVM_UUID,
                                 "--standby-instance-id", INSTANCE, "--malibu-repo", str(root / "malibu"),
                                 "--gh-bin", str(gh), "--manifest-publish-timeout", "30", "--to-ref", "HEAD",
                                 "--release-key-file", str(self.fx.release_key),
                                 env={**phala_env, **self.publish_env(root)})
            self.assertEqual(proc.returncode, 0, proc.stderr + proc.stdout)
            self.assertIn("live manifest v6 lists the target", proc.stdout + proc.stderr)

    def test_deploy_prod_uuid_defaults_to_phala_cloud_api(self) -> None:
        att, compose = phala_cvm_attestation()
        self.fx.extra[f"/api/v1/cvms/{CVM_UUID}/attestation"] = att
        self.fx.publish([release(compose)])
        phala_env = {"GATEWAY_ROLL_TEST_PHALA_API_URL": self.fx.origin, "PHALA_CLOUD_API_KEY": "phak_deploy_test"}
        with tempfile.TemporaryDirectory() as td:
            td_path = Path(td)
            env_file = td_path / "env.prod"
            _make_fake_env(REPO_ROOT / "deploy" / "tee" / "docker-compose.prod.yaml", env_file)
            path_env = {"PATH": _stand_in_policy_path(td_path), **phala_env}
            # Dry-run shows Phala Cloud API measurement
            proc = self.run_roll("--mode", "deploy-prod", "--prod-cvm-id", CVM_UUID, "--prod-env", str(env_file),
                                 "--standby-url", f"https://{INSTANCE}-8080.example.test", "--dry-run", env=path_env)
            self.assertEqual(proc.returncode, 0, proc.stderr + proc.stdout)
            self.assertIn(f"measure Phala Cloud CVM {CVM_UUID}", proc.stdout)

            # Real deploy-prod (with loopback standby status) measures via Phala Cloud API
            deployed = td_path / "deployed"
            phala = td_path / "phala"
            phala.write_text(
                "#!/usr/bin/env bash\n"
                "if [[ \"$1 $2\" == 'cvms get' ]]; then\n"
                f"  printf '%s\\n' '{json.dumps({'id': CVM_UUID, 'instance_id': INSTANCE})}'\n"
                "  exit 0\nfi\n"
                f"touch '{deployed}'\n"
            )
            phala.chmod(0o755)
            key = td_path / "monitor.key"
            key.write_text("m" * 40 + "\n")

            class _H(http.server.BaseHTTPRequestHandler):
                def log_message(self, *_a) -> None:
                    pass

                def do_GET(self) -> None:
                    self.send_response(200)
                    self.end_headers()
                    self.wfile.write(json.dumps({"ok": True, "role": "standby"}).encode())

            srv = http.server.ThreadingHTTPServer(("127.0.0.1", 0), _H)
            threading.Thread(target=srv.serve_forever, daemon=True).start()
            self.addCleanup(srv.server_close)
            self.addCleanup(srv.shutdown)
            proc = self.run_roll("--mode", "deploy-prod", "--prod-cvm-id", CVM_UUID, "--prod-env", str(env_file),
                                 "--phala-bin", str(phala), "--standby-url", f"http://127.0.0.1:{srv.server_port}",
                                 "--standby-instance-id", INSTANCE, "--standby-monitor-key-file", str(key), env=path_env)
            self.assertEqual(proc.returncode, 0, proc.stderr + proc.stdout)
            self.assertTrue(deployed.exists())
            self.assertIn("--mode switch to it will pass the gate", proc.stdout)

    def test_manifest_publish_refuses_a_main_behind_the_site(self) -> None:
        with tempfile.TemporaryDirectory() as td:
            root = Path(td)
            self._fake_malibu(root)  # origin/main holds v5
            self.fx.publish([release("aa" * 32)], version=9)
            gh = root / "gh"
            gh.write_text("#!/usr/bin/env bash\necho https://github.com/MalibuAI/malibu/pull/997\n")
            gh.chmod(0o755)
            proc = self.run_roll("--mode", "manifest-publish", *self.target, "--malibu-repo", str(root / "malibu"),
                                 "--gh-bin", str(gh), "--to-ref", "HEAD", "--release-key-file", str(self.fx.release_key),
                                 env=self.publish_env(root))
            self.assertNotEqual(proc.returncode, 0)
            self.assertIn("origin/main holds manifest v5 but the site serves v9", proc.stderr)
            self.assertIn("manifest-publish failed (rc=12)", proc.stderr)


if __name__ == "__main__":
    unittest.main()
