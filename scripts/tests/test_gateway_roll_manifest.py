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

REPO_ROOT = Path(__file__).resolve().parents[2]
SCRIPT = REPO_ROOT / "scripts" / "ops" / "gateway-roll.sh"
_NO_KEY_ENV = {"GATEWAY_OPERATOR_KEY": "", "GATEWAY_REPLICATION_KEY": "", "GATEWAY_ADMIN_READ_KEY": "",
               "MALIBU_RELEASE_SIGNING_KEY_FILE": "", "MALIBU_GATEWAY_LOCK_OWNER": "",
               "ANTIGRAVITY_CONVERSATION_ID": "", "_MALIBU_LOCK_NONCE": ""}

class RollModesTest(unittest.TestCase):
    def setUp(self) -> None:
        lock_tmp = tempfile.TemporaryDirectory()
        self.addCleanup(lock_tmp.cleanup)
        self.lock_file = Path(lock_tmp.name) / "gateway-deploy.lock"
        self.fx = ManifestFixture()
        self.addCleanup(self.fx.close)
        self.info, self.compose = worker_info()
        self.fx.extra["/prpc/Worker.Info"] = self.info
        self.target = ["--target-attestation-url", f"{self.fx.origin}/prpc/Worker.Info", "--standby-instance-id", INSTANCE]

    def run_roll(self, *args: str, env: dict[str, str] | None = None) -> subprocess.CompletedProcess:
        return subprocess.run(["bash", str(SCRIPT), "--manifest-url", self.fx.manifest_url, *args],
                              capture_output=True, text=True, timeout=120,
                              env={**os.environ, **_NO_KEY_ENV, **self.fx.env(),
                                   "MALIBU_GATEWAY_DEPLOY_LOCK": str(self.lock_file), **(env or {})})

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
            (["--mode", "manifest-check"], "needs --target-attestation-url"),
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
            (["--mode", "manifest-check", "--target-phala-cvm-id", "not-a-uuid"], "must be a UUID"),
            (["--mode", "manifest-check", "--target-phala-cvm-id", ""], "requires a non-empty value"),
            (["--mode", "manifest-check", "--target-phala-cvm-id", "01234567-89ab-cdef-0123-456789abcdef", "--phala-credentials-file", ""], "requires a non-empty value"),
            (["--mode", "manifest-check", *self.target, "--target-phala-cvm-id", "01234567-89ab-cdef-0123-456789abcdef"], "give only one of"),
            (["--mode", "manifest-check", *self.target, "--phala-credentials-file", "/tmp/c.json"], "--phala-credentials-file goes with --target-phala-cvm-id"),
            (["--mode", "roll", "--target-phala-cvm-id", "01234567-89ab-cdef-0123-456789abcdef"], "used only with --mode preflight"),
            (["--mode", "manifest-publish", "--target-phala-cvm-id", "01234567-89ab-cdef-0123-456789abcdef", "--to-ref", "HEAD"], "needs the standby's dstack instance id"),
            (["--mode", "deploy-prod", "--prod-cvm-id", "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa", "--target-phala-cvm-id", "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb", "--standby-instance-id", INSTANCE], "differs from --prod-cvm-id"),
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

    def test_phala_cvm_attestation_modes_and_secret_scrubbing(self) -> None:
        cvm_uuid = "01234567-89AB-CDEF-0123-456789ABCDEF"
        cvm_hex = "0123456789abcdef0123456789abcdef"
        token = "phala-roll-secret-token-xyzzy"
        att, compose = phala_cvm_attestation()
        self.fx.extra[f"/api/v1/cvms/{cvm_hex}/attestation"] = att
        self.fx.publish([release(compose)])
        base_env = {
            "GATEWAY_ROLL_TEST_PHALA_API_BASE_URL": self.fx.origin,
            "PHALA_CLOUD_API_KEY": token,
        }
        with tempfile.TemporaryDirectory() as td:
            root = Path(td)
            creds = root / "credentials.json"
            creds.write_text(json.dumps({"current_profile": "prod", "profiles": {"prod": {"token": token}}}))
            creds.chmod(0o600)

            # manifest-check with env token
            proc = self.run_roll("--mode", "manifest-check", "--target-phala-cvm-id", cvm_uuid,
                                 "--standby-instance-id", INSTANCE, env=base_env)
            self.assertEqual(proc.returncode, 0, proc.stderr + proc.stdout)
            self.assertIn("from Phala Cloud CVM attestation", proc.stdout)
            self.assertIn("gate passed for --mode manifest-check", proc.stdout)
            self.assertNotIn(token, proc.stdout + proc.stderr)

            # manifest-check with explicit credentials file
            proc = self.run_roll("--mode", "manifest-check", "--target-phala-cvm-id", cvm_uuid,
                                 "--phala-credentials-file", str(creds),
                                 "--standby-instance-id", INSTANCE,
                                 env={**base_env, "PHALA_CLOUD_API_KEY": ""})
            self.assertEqual(proc.returncode, 0, proc.stderr + proc.stdout)
            self.assertNotIn(token, proc.stdout + proc.stderr)

            # switch --dry-run with <instance-id>-8080 standby-url and --target-phala-cvm-id
            # Also verify Node runtime/TLS/proxy env vars are scrubbed before calling node.
            repl_key = root / "repl.key"
            repl_key.write_text("r" * 40 + "\n")
            node_env = root / "node.env"
            node_wrap = root / "node-wrap"
            node_wrap.write_text(f"#!/usr/bin/env bash\nenv > '{node_env}'\nexec node \"$@\"\n")
            node_wrap.chmod(0o755)
            proc = self.run_roll("--mode", "switch",
                                 "--primary-url", "https://primary.example.test",
                                 "--primary-instance-url", f"https://{'ab' * 20}-8080.example.test",
                                 "--standby-url", f"https://{INSTANCE}-8080.example.test",
                                 "--replication-key-file", str(repl_key),
                                 "--target-phala-cvm-id", cvm_uuid,
                                 "--node-bin", str(node_wrap),
                                 "--dry-run",
                                 env={**base_env, "NODE_TLS_REJECT_UNAUTHORIZED": "0", "NODE_OPTIONS": "--require /nonexistent"})
            self.assertEqual(proc.returncode, 0, proc.stderr + proc.stdout)
            self.assertIn("gate passed for --mode switch", proc.stdout)
            self.assertNotIn(token, proc.stdout + proc.stderr)
            dumped_node_env = node_env.read_text()
            self.assertIn(f"PHALA_CLOUD_API_KEY={token}", dumped_node_env)
            self.assertNotIn("NODE_TLS_REJECT_UNAUTHORIZED", dumped_node_env)
            self.assertNotIn("NODE_OPTIONS", dumped_node_env)

            # switch rejects missing instance binding when standby-url is not <instance-id>-8080
            proc = self.run_roll("--mode", "switch",
                                 "--standby-url", "https://standby.example.test",
                                 "--target-phala-cvm-id", cvm_uuid,
                                 "--dry-run", env=base_env)
            self.assertNotEqual(proc.returncode, 0)
            self.assertIn("needs the standby's dstack instance id", proc.stderr)

            # manifest-publish with --target-phala-cvm-id scrubs PHALA_CLOUD_API_KEY from gh
            self.fx.publish([release("ab" * 32)])
            origin = self._fake_malibu(root)
            gh_env = root / "gh.env"
            gh = root / "gh"
            gh.write_text(f"""#!/usr/bin/env bash
env > "{gh_env}"
head=""; while [[ $# -gt 0 ]]; do [[ "$1" == --head ]] && head="$2"; shift; done
for f in {MANIFEST} {MANIFEST}.sig; do
  git --git-dir="{origin}" show "$head:public/.well-known/$f" > "{self.fx.www}/$f"
done
echo https://github.com/MalibuAI/malibu/pull/992
""")
            gh.chmod(0o755)
            proc = self.run_roll("--mode", "manifest-publish",
                                 "--standby-url", f"https://{INSTANCE}-8080.example.test",
                                 "--target-phala-cvm-id", cvm_uuid,
                                 "--malibu-repo", str(root / "malibu"),
                                 "--gh-bin", str(gh), "--manifest-publish-timeout", "30",
                                 "--to-ref", "HEAD", "--release-key-file", str(self.fx.release_key),
                                 env={**base_env, **self.publish_env(root)})
            self.assertEqual(proc.returncode, 0, proc.stderr + proc.stdout)
            self.assertIn("live manifest v6 lists the target", proc.stdout + proc.stderr)
            self.assertNotIn(token, proc.stdout + proc.stderr)
            self.assertNotIn("PHALA_CLOUD_API_KEY", gh_env.read_text())

            # deploy-prod with --target-phala-cvm-id scrubs PHALA_CLOUD_API_KEY from phala CLI
            env_file = root / "env.prod"
            _make_fake_env(REPO_ROOT / "deploy" / "tee" / "docker-compose.prod.yaml", env_file)
            phala_env = root / "phala.env"
            phala = root / "phala"
            phala.write_text(
                "#!/usr/bin/env bash\n"
                f"env >> '{phala_env}'\n"
                "if [[ \"$1 $2\" == 'cvms get' ]]; then\n"
                f"  printf '%s\\n' '{json.dumps({'id': cvm_uuid, 'instance_id': INSTANCE})}'\n"
                "  exit 0\nfi\n")
            phala.chmod(0o755)
            key = root / "monitor.key"
            key.write_text("m" * 40 + "\n")

            class _H(http.server.BaseHTTPRequestHandler):
                def log_message(self, *_a) -> None:
                    pass

                def do_GET(self) -> None:
                    ok = self.headers.get("Authorization") == "Bearer " + "m" * 40
                    self.send_response(200 if ok else 401)
                    self.end_headers()
                    self.wfile.write(json.dumps({"ok": True, "role": "standby"}).encode())

            srv = http.server.ThreadingHTTPServer(("127.0.0.1", 0), _H)
            threading.Thread(target=srv.serve_forever, daemon=True).start()
            self.addCleanup(srv.server_close)
            self.addCleanup(srv.shutdown)
            policy_path = _stand_in_policy_path(root)
            proc = self.run_roll("--mode", "deploy-prod", "--prod-cvm-id", cvm_uuid,
                                 "--prod-env", str(env_file), "--phala-bin", str(phala),
                                 "--standby-url", f"http://127.0.0.1:{srv.server_port}",
                                 "--standby-monitor-key-file", str(key),
                                 "--standby-instance-id", INSTANCE,
                                 "--target-phala-cvm-id", cvm_uuid,
                                 env={**base_env, "PATH": policy_path})
            self.assertEqual(proc.returncode, 0, proc.stderr + proc.stdout)
            self.assertIn("--mode switch to it will pass the gate", proc.stdout)
            self.assertNotIn(token, proc.stdout + proc.stderr)
            self.assertNotIn("PHALA_CLOUD_API_KEY", phala_env.read_text())

            # deploy-prod dry-run mentions Phala Cloud CVM attestation
            proc = self.run_roll("--mode", "deploy-prod", "--prod-cvm-id", cvm_uuid,
                                 "--prod-env", str(env_file),
                                 "--standby-url", f"https://{INSTANCE}-8080.example.test",
                                 "--target-phala-cvm-id", cvm_uuid, "--dry-run",
                                 env={**base_env, "PATH": policy_path})
            self.assertEqual(proc.returncode, 0, proc.stderr + proc.stdout)
            self.assertIn(f"measure Phala Cloud CVM attestation for {cvm_hex}", proc.stdout)


if __name__ == "__main__":
    unittest.main()
