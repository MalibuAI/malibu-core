"""Tests for deploy/tee/verify_app_compose.py."""

from __future__ import annotations

import copy
import hashlib
import io
import json
import os
import shutil
import subprocess
import sys
import unittest
from contextlib import redirect_stderr, redirect_stdout
from pathlib import Path
from tempfile import TemporaryDirectory
from unittest import mock

ROOT = Path(__file__).resolve().parents[2]
sys.path.insert(0, str(ROOT / "deploy" / "tee"))

import verify_app_compose as vac  # noqa: E402

COMPOSE = (vac.DEPLOY_DIR / "docker-compose.staging.yaml").read_text()
# The reviewed KMS key_provider_id, read through the verifier from the
# committed pin file (deploy/tee/kms-key-provider-id.txt).
PINNED_KP_ID, _pin_error = vac.read_kms_pin(vac.DEPLOY_DIR)
assert PINNED_KP_ID, _pin_error
PORTS = [{"port": 8080, "pp": True}, {"port": 8090}]
GOOD = {
    "allowed_envs": sorted(vac.expected_allowed_envs(COMPOSE)),
    "docker_compose_file": COMPOSE,
    "features": ["kms", "tproxy-net"],
    "gateway_enabled": True,
    "kms_enabled": True,
    "key_provider": "kms",
    "key_provider_id": PINNED_KP_ID,
    "local_key_provider_enabled": False,
    "manifest_version": 2,
    "name": "malibu-tee-staging",
    "no_instance_id": False,
    "port_policy": {"restrict_mode": True, "ports": PORTS},
    "pre_launch_script": (vac.DEPLOY_DIR / "pre-launch.sh").read_text(),
    "public_logs": False,
    "public_sysinfo": False,
    "public_tcbinfo": True,
    "runner": "docker-compose",
    "salt": "00",
    "secure_time": True,
}

# Same shape as the pin, different (synthetic) point bytes.
OTHER_KP_ID = "3059301306072a8648ce3d020106082a8648ce3d03010703420004" + "11" * 64
KP_ID_ERR = "key_provider_id must be lowercase hex"
KP_PIN_ERR = "key_provider_id differs from deploy/tee/kms-key-provider-id.txt"
# The platform fields written by dstack 0.6.7 (manifest_version is a string).
DSTACK_067_FIELDS = {"manifest_version": "3", "storage_fs": "zfs", "key_provider_id": PINNED_KP_ID, "init_script": []}


def errors_for(doc: dict) -> list[str]:
    return vac.verify(json.dumps(doc, sort_keys=True).encode())[0]


def mutated(**changes) -> dict:
    doc = copy.deepcopy(GOOD)
    for key, value in changes.items():
        if value is KeyError:
            doc.pop(key)
        else:
            doc[key] = value
    return doc


def policy(ports, restrict=True) -> dict:
    return {"restrict_mode": restrict, "ports": ports}


CASES = {
    "unknown key": (mutated(debug=True), "unknown key 'debug'"),
    "missing runner": (mutated(runner=KeyError), "missing key 'runner'"),
    "missing secure_time": (mutated(secure_time=KeyError), "missing key 'secure_time'"),
    "bash runner": (mutated(runner="bash"), "runner must be"),
    "bash_script": (mutated(bash_script="curl x | sh"), "bash_script must be absent"),
    "init_script": (mutated(init_script=["id"]), "init_script must be absent"),
    "docker_config": (mutated(docker_config={"username": "u", "password": "p", "registry": None}), "docker_config must be absent"),
    "verity volumes": (mutated(verity_volumes=[{"x": 1}]), "verity_volumes must be absent"),
    "public logs": (mutated(public_logs=True), "public_logs must be False"),
    "public sysinfo": (mutated(public_sysinfo=True), "public_sysinfo must be False"),
    "tcbinfo hidden": (mutated(public_tcbinfo=False), "public_tcbinfo must be True"),
    "secure_time off": (mutated(secure_time=False), "secure_time must be True"),
    "kms off": (mutated(kms_enabled=False), "kms_enabled must be True"),
    "kms as int": (mutated(kms_enabled=1), "kms_enabled must be True"),
    "manifest 2 as string": (mutated(manifest_version="2"), "manifest_version must be one of"),
    "manifest 3 as number": (mutated(manifest_version=3), "manifest_version must be one of"),
    "manifest 4": (mutated(manifest_version=4), "manifest_version must be one of"),
    "manifest 4 as string": (mutated(manifest_version="4"), "manifest_version must be one of"),
    "manifest as float": (mutated(manifest_version=3.0), "manifest_version must be one of"),
    "manifest as bool": (mutated(manifest_version=True), "manifest_version must be one of"),
    "missing manifest": (mutated(manifest_version=KeyError), "missing key 'manifest_version'"),
    "local key provider": (mutated(local_key_provider_enabled=True), "local_key_provider_enabled must be False"),
    "key provider local": (mutated(key_provider="local"), "key_provider must be 'kms'"),
    "key provider id missing": (mutated(key_provider_id=KeyError), "missing key 'key_provider_id'"),
    "key provider id null": (mutated(key_provider_id=None), KP_ID_ERR),
    "key provider id empty": (mutated(key_provider_id=""), KP_ID_ERR),
    "key provider id odd length": (mutated(key_provider_id="abc"), KP_ID_ERR),
    "key provider id uppercase": (mutated(key_provider_id=PINNED_KP_ID.upper()), KP_ID_ERR),
    "key provider id not hex": (mutated(key_provider_id="zz"), KP_ID_ERR),
    "key provider id 0x prefix": (mutated(key_provider_id="0x" + PINNED_KP_ID), KP_ID_ERR),
    "key provider id trailing newline": (mutated(key_provider_id=PINNED_KP_ID + "\n"), KP_ID_ERR),
    "key provider id space": (mutated(key_provider_id=" " + PINNED_KP_ID), KP_ID_ERR),
    "key provider id too long": (mutated(key_provider_id="ab" * (vac.KEY_PROVIDER_ID_MAX_BYTES + 1)), KP_ID_ERR),
    "key provider id as int": (mutated(key_provider_id=0), KP_ID_ERR),
    "key provider id as list": (mutated(key_provider_id=[PINNED_KP_ID]), KP_ID_ERR),
    "key provider id another key": (mutated(key_provider_id=OTHER_KP_ID), KP_PIN_ERR),
    "key provider id truncated": (mutated(key_provider_id=PINNED_KP_ID[:-2]), KP_PIN_ERR),
    "key provider id longest hex": (mutated(key_provider_id="ab" * vac.KEY_PROVIDER_ID_MAX_BYTES), KP_PIN_ERR),
    "no instance id": (mutated(no_instance_id=True), "no_instance_id must be False"),
    "no instance id as 0": (mutated(no_instance_id=0), "no_instance_id must be False"),
    "no gateway flag": (mutated(gateway_enabled=KeyError), "gateway_enabled (or legacy tproxy_enabled)"),
    "swap": (mutated(swap_size="4G"), "swap_size must be absent or one of"),
    "swap as false": (mutated(swap_size=False), "swap_size must be absent or one of"),
    "snapshotter stargz": (mutated(snapshotter="stargz"), "snapshotter must be absent or one of"),
    "storage btrfs": (mutated(storage_fs="btrfs"), "storage_fs must be absent or one of"),
    "storage ZFS": (mutated(storage_fs="ZFS"), "storage_fs must be absent or one of"),
    "storage discard": (mutated(storage_discard=True), "storage_discard must be absent or one of"),
    "event log v3": (mutated(event_log_version=3), "event_log_version must be absent or one of"),
    "event log as bool": (mutated(event_log_version=True), "event_log_version must be absent or one of"),
    "event log as string": (mutated(event_log_version="2"), "event_log_version must be absent or one of"),
    "features extra": (mutated(features=["kms", "ssh"]), "features must be a list"),
    "features as string": (mutated(features="kms"), "features must be a list"),
    "requirements list": (mutated(requirements=[]), "requirements must be absent, null or an object"),
    "acpi tables off": (mutated(requirements={"tdx_measure_acpi_tables": False}), "requirements.tdx_measure_acpi_tables must be"),
    "ephemeral disk": (mutated(requirements={"ephemeral_data_disk": True}), "requirements.ephemeral_data_disk is not allowed"),
    "launch token hash": (mutated(requirements={"launch_token_hash": "x"}), "requirements.launch_token_hash is not allowed"),
    "health status file": (mutated(requirements={"health_status_file": "/x"}), "requirements.health_status_file is not allowed"),
    "platforms": (mutated(requirements={"platforms": ["sev"]}), "requirements.platforms is not allowed"),
    "gpu policy": (mutated(requirements={"gpu_policy": {}}), "requirements.gpu_policy is not allowed"),
    "unknown requirement": (mutated(requirements={"x": 1}), "requirements.x is not allowed"),
    "metadata not str": (mutated(name=1), "name must be a string"),
    "compose edited": (mutated(docker_compose_file=COMPOSE + "\n"), "docker_compose_file differs"),
    "compose CRLF": (mutated(docker_compose_file=COMPOSE.replace("\n", "\r\n")), "docker_compose_file differs"),
    "pre-launch edited": (mutated(pre_launch_script="exit 0\n"), "pre_launch_script differs"),
    "extra env": (mutated(allowed_envs=GOOD["allowed_envs"] + ["LD_PRELOAD"]), "allowed_envs must be exactly"),
    "missing env": (mutated(allowed_envs=GOOD["allowed_envs"][1:]), "allowed_envs must be exactly"),
    "duplicate env": (mutated(allowed_envs=GOOD["allowed_envs"] + GOOD["allowed_envs"][:1]), "allowed_envs must be exactly"),
    "env not str": (mutated(allowed_envs=GOOD["allowed_envs"] + [1]), "allowed_envs must be exactly"),
    "port opened": (mutated(port_policy=policy(PORTS + [{"port": 22}])), "port_policy must equal"),
    "restrict off": (mutated(port_policy=policy(PORTS, restrict=False)), "port_policy must equal"),
    "restrict as int": (mutated(port_policy=policy(PORTS, restrict=1)), "port_policy must equal"),
    "pp dropped": (mutated(port_policy=policy([{"port": 8080}, {"port": 8090}])), "port_policy must equal"),
    "pp as int": (mutated(port_policy=policy([{"port": 8080, "pp": 1}, {"port": 8090}])), "port_policy must equal"),
    "port as string": (mutated(port_policy=policy([{"port": "8080", "pp": True}, {"port": 8090}])), "port_policy must equal"),
    "port as float": (mutated(port_policy=policy([{"port": 8080.0, "pp": True}, {"port": 8090}])), "port_policy must equal"),
    "port policy extra key": (mutated(port_policy={**policy(PORTS), "x": 1}), "port_policy must equal"),
}


class VerifyAppComposeTest(unittest.TestCase):
    def test_good_document_passes(self) -> None:
        self.assertEqual(errors_for(GOOD), [])

    def test_allowed_optional_values_pass(self) -> None:
        for extra in (
            {"swap_size": 0}, {"swap_size": None}, {"snapshotter": "overlayfs"}, {"storage_fs": "ext4"},
            {"manifest_version": "3"}, {"storage_fs": "zfs"}, {"event_log_version": 2}, {"storage_discard": False}, {"requirements": None},
            {"requirements": {"tdx_measure_acpi_tables": True}}, {"tproxy_enabled": True},
        ):
            with self.subTest(extra):
                self.assertEqual(errors_for({**GOOD, **extra}), [])

    def test_dstack_067_document_passes_and_prints_key_provider_id(self) -> None:
        doc = {**GOOD, **DSTACK_067_FIELDS}
        errors, info = vac.verify(json.dumps(doc, sort_keys=True).encode())
        self.assertEqual(errors, [])
        self.assertEqual(info["key_provider_id"], PINNED_KP_ID)

    def test_kms_pin_file_is_required_and_well_formed(self) -> None:
        self.assertTrue(vac.KEY_PROVIDER_ID_RE.match(PINNED_KP_ID))
        bad_pins = {
            "missing": None,
            "empty": b"",
            "no newline": PINNED_KP_ID.encode(),
            "two lines": (PINNED_KP_ID + "\n" + PINNED_KP_ID + "\n").encode(),
            "uppercase": (PINNED_KP_ID.upper() + "\n").encode(),
            "crlf": (PINNED_KP_ID + "\r\n").encode(),
            "too long": ("ab" * (vac.KEY_PROVIDER_ID_MAX_BYTES + 1) + "\n").encode(),
            "symlink": "symlink",
            "directory": "directory",
        }
        for doc_kp in (PINNED_KP_ID, KeyError):
            for name, content in bad_pins.items():
                with self.subTest(pin=name, key_provider_id=doc_kp), TemporaryDirectory() as tmp:
                    deploy = Path(tmp) / "tee"
                    shutil.copytree(vac.DEPLOY_DIR, deploy, ignore=shutil.ignore_patterns(vac.KMS_PIN_FILE, "__pycache__"))
                    pin = deploy / vac.KMS_PIN_FILE
                    if content == "symlink":
                        (deploy / "real-pin").write_text(PINNED_KP_ID + "\n")
                        pin.symlink_to(deploy / "real-pin")
                    elif content == "directory":
                        pin.mkdir()
                    elif content is not None:
                        pin.write_bytes(content)
                    doc = mutated(key_provider_id=doc_kp)
                    errs = vac.verify(json.dumps(doc, sort_keys=True).encode(), deploy)[0]
                    self.assertTrue(any(e.startswith("deploy/tee/kms-key-provider-id.txt ") for e in errs), errs)

    def test_kms_pin_is_read_from_the_given_deploy_dir(self) -> None:
        with TemporaryDirectory() as tmp:
            deploy = Path(tmp) / "tee"
            shutil.copytree(vac.DEPLOY_DIR, deploy, ignore=shutil.ignore_patterns("__pycache__"))
            (deploy / vac.KMS_PIN_FILE).write_text(OTHER_KP_ID + "\n")
            doc = mutated(key_provider_id=OTHER_KP_ID)
            self.assertEqual(vac.verify(json.dumps(doc, sort_keys=True).encode(), deploy)[0], [])
            doc = mutated(key_provider_id=PINNED_KP_ID)
            errs = vac.verify(json.dumps(doc, sort_keys=True).encode(), deploy)[0]
            self.assertTrue(any(KP_PIN_ERR in e for e in errs), errs)

    def test_expected_envs_are_the_documented_twenty(self) -> None:
        self.assertEqual(len(GOOD["allowed_envs"]), 20)
        self.assertIn("COORDINATOR_CLIENT_CERT_PEM", GOOD["allowed_envs"])
        self.assertIn("COORDINATOR_CLIENT_KEY_PEM", GOOD["allowed_envs"])
        for name in ("DB_IMPORT_URL", "DB_IMPORT_KEY", "DB_IMPORT_SHA256", "COORDINATOR_PAYOUT_TOKEN"):
            self.assertIn(name, GOOD["allowed_envs"])
        # Gone with the RTMR3 event (dstack 0.6): never an allowed env.
        self.assertNotIn("DB_IMPORT_EVENT_SOCKET", GOOD["allowed_envs"])
        # The config-init script's escaped `$${NAME:-}` is not a reference.
        self.assertIn("$${GATEWAY_PUBLIC_BASE_URL:-}", COMPOSE)
        # The relay buyer reference values are prod and standby only.
        prod_only = {"MALIBU_RELAY_BASE_URLS", "MALIBU_RELAY_BUYER_REF_SECRET"}
        self.assertEqual(vac.optional_env_refs(COMPOSE), set(vac.OPTIONAL_ENVS) - prod_only)
        for path in ("docker-compose.prod.yaml", "docker-compose.standby.yaml"):
            self.assertTrue(prod_only <= vac.optional_env_refs((vac.DEPLOY_DIR / path).read_text()), path)

    def test_missing_optional_envs_explained(self) -> None:
        envs = [e for e in GOOD["allowed_envs"] if e not in vac.OPTIONAL_ENVS]
        self.assertEqual(len(envs), 16)
        errs = errors_for(mutated(allowed_envs=envs))
        self.assertTrue(any("allowed_envs must be exactly" in e for e in errs), errs)
        hint = [e for e in errs if e.startswith("allowed_envs lacks the optional names")]
        self.assertEqual(len(hint), 1, errs)
        self.assertIn("['COORDINATOR_PAYOUT_TOKEN', 'DB_IMPORT_KEY', 'DB_IMPORT_SHA256', 'DB_IMPORT_URL']", hint[0])
        self.assertIn("EMPTY values", hint[0])
        # Only the optional names trigger the hint.
        errs = errors_for(mutated(allowed_envs=GOOD["allowed_envs"][1:]))
        self.assertFalse(any("lacks the optional names" in e for e in errs), errs)

    def test_escaped_required_ref_is_not_a_reference(self) -> None:
        self.assertEqual(vac.expected_allowed_envs("x: $${NOT_A_REF:?x}\ny: ${REQ:?x}\n"), {"REQ"})

    def test_optional_env_policy(self) -> None:
        self.assertEqual(vac.expected_allowed_envs("A: ${DB_IMPORT_URL:-}\nB: ${OTHER:-}\nC: ${REQ:?x}\n"),
                         {"DB_IMPORT_URL", "REQ"})
        self.assertEqual(vac.expected_allowed_envs("A: ${DB_IMPORT_URL:-x}\n"), set())
        with TemporaryDirectory() as tmp:
            deploy = Path(tmp) / "tee"
            shutil.copytree(vac.DEPLOY_DIR, deploy, ignore=shutil.ignore_patterns("__pycache__"))
            path = deploy / "docker-compose.staging.yaml"
            compose = COMPOSE.replace("${TEE_ROUTER_UPSTREAM_URL:?required}", "${TEE_ROUTER_UPSTREAM_URL:-}", 1)
            self.assertNotEqual(compose, COMPOSE)
            path.write_text(compose)
            envs = sorted(vac.expected_allowed_envs(compose))
            doc = mutated(docker_compose_file=compose, allowed_envs=envs)
            errs = vac.verify(json.dumps(doc, sort_keys=True).encode(), deploy)[0]
            self.assertTrue(any("is only allowed for" in e and "TEE_ROUTER_UPSTREAM_URL" in e for e in errs), errs)

    def test_mutations_fail(self) -> None:
        for name, (doc, expect) in CASES.items():
            with self.subTest(name):
                errs = errors_for(doc)
                self.assertTrue(any(expect in e for e in errs), f"{expect!r} not in {errs}")

    def test_strict_json(self) -> None:
        raw = json.dumps(GOOD, sort_keys=True).encode()
        self.assertIn("duplicate key 'runner'", vac.verify(raw[:-1] + b', "runner": "bash"}')[0][0])
        nested = raw.replace(b'"port": 8090}', b'"port": 8090, "port": 22}')
        self.assertIn("duplicate key 'port'", vac.verify(nested)[0][0])
        self.assertIn("raw CR", vac.verify(raw.replace(b", ", b",\r\n", 1))[0][0])
        self.assertIn("not UTF-8 JSON", vac.verify(b"\xff")[0][0])
        self.assertEqual(vac.verify(b"[]")[0], ["app_compose.json must be a JSON object"])

    def test_repo_side_drift_is_caught(self) -> None:
        with TemporaryDirectory() as tmp:
            d = Path(tmp)
            for name in ("docker-compose.staging.yaml", "pre-launch.sh", "phala.toml"):
                (d / name).write_bytes((vac.DEPLOY_DIR / name).read_bytes())
            # Non-ASCII (here U+2028) is refused even if the document matches the file.
            odd = GOOD["pre_launch_script"].replace("\n", "\u2028\n", 1)
            (d / "pre-launch.sh").write_bytes(odd.encode())
            errs = vac.verify(json.dumps(mutated(pre_launch_script=odd)).encode(), d)[0]
            self.assertTrue(any("other than printable ASCII" in e for e in errs), errs)
            # A CRLF pre-launch.sh in the checkout is refused even if the document matches it.
            crlf = GOOD["pre_launch_script"].replace("\n", "\r\n")
            (d / "pre-launch.sh").write_bytes(crlf.encode())
            doc = mutated(pre_launch_script=crlf)
            errs = vac.verify(json.dumps(doc).encode(), d)[0]
            self.assertTrue(any("pre_launch_script contains CR" in e for e in errs), errs)
            # The verifier's pins must agree with phala.toml.
            phala = (vac.DEPLOY_DIR / "phala.toml").read_text().replace("secure_time = true", "secure_time = false")
            (d / "phala.toml").write_text(phala)
            errs = vac.verify(json.dumps(doc).encode(), d)[0]
            self.assertTrue(any("verifier pin secure_time=True disagrees with phala.toml" in e for e in errs), errs)

    def test_cli_requires_provenance_and_prints_hash(self) -> None:
        raw = json.dumps(GOOD, sort_keys=True).encode()

        def exported(repo, base, commit, export_dir, **kw):
            (export_dir / "deploy").mkdir(parents=True)
            shutil.copytree(vac.DEPLOY_DIR, export_dir / "deploy" / "tee")
            return [], ["deployed commit: x"]

        with TemporaryDirectory() as tmp:
            path = Path(tmp) / "app_compose.json"
            path.write_bytes(raw)
            out = io.StringIO()
            with mock.patch.object(vac, "provenance", side_effect=exported), redirect_stdout(out):
                self.assertEqual(vac.main([str(path), "--no-fetch", "--commit", "x"]), 0)
            self.assertIn(f"compose_hash: {hashlib.sha256(raw).hexdigest()}", out.getvalue())
            out, err = io.StringIO(), io.StringIO()
            with mock.patch.object(vac, "provenance", return_value=(["not on the first-parent chain"], [])), \
                    redirect_stdout(out), redirect_stderr(err):
                self.assertEqual(vac.main([str(path), "--no-fetch", "--commit", "x"]), 1)
            self.assertNotIn("compose_hash", out.getvalue())
            # No errors but nothing exported: never a match.
            out, err = io.StringIO(), io.StringIO()
            with mock.patch.object(vac, "provenance", return_value=([], [])), redirect_stdout(out), redirect_stderr(err):
                self.assertEqual(vac.main([str(path), "--no-fetch", "--commit", "x"]), 1)
            self.assertNotIn("compose_hash", out.getvalue())

def git(repo: Path, *args: str) -> str:
    env = {"PATH": os.environ["PATH"], "HOME": str(repo), "GIT_CONFIG_NOSYSTEM": "1",
           "GIT_AUTHOR_NAME": "t", "GIT_AUTHOR_EMAIL": "t@example.invalid",
           "GIT_COMMITTER_NAME": "t", "GIT_COMMITTER_EMAIL": "t@example.invalid"}
    return subprocess.run(["git", *args], cwd=repo, env=env, check=True, capture_output=True, text=True).stdout


MARKER_CODE = "import pathlib, os; pathlib.Path(os.environ['MARKER']).write_text('ran')"


class ProvenanceTest(unittest.TestCase):
    OK = [sys.executable, "-c", "pass"]
    FAIL = [sys.executable, "-c", "import sys; sys.exit('not pinned')"]

    @staticmethod
    def gh_green(sha_ok: bool = True, event: str = "push", branch: str = "main", conclusion: str = "success",
                 workflow: str = ".github/workflows/ci.yml", red: frozenset[str] = frozenset()):
        def gh(path: str):
            if "/jobs" in path:
                # Latest attempt only: a cancelled first attempt followed by a green re-run passes.
                if "filter=latest" not in path:
                    return {"jobs": [{"name": "ci-required", "conclusion": "cancelled"}]}
                run_sha = path.split("/runs/")[1].split("/")[0]
                return {"jobs": [{"name": "ci-required", "conclusion": "failure" if run_sha in red else conclusion}]}
            sha = path.split("head_sha=")[1].split("&")[0]
            return {"workflow_runs": [{"id": sha, "head_sha": sha if sha_ok else "0" * 40, "event": event,
                                       "head_branch": branch, "path": workflow}]}
        return gh

    @staticmethod
    def pin_ok(repo: Path, compose_text: str, base: str) -> str:
        return git(repo, "rev-parse", base).strip()

    @staticmethod
    def pin_bad(repo: Path, compose_text: str, base: str) -> str:
        raise RuntimeError("source not on the first-parent chain")

    def run_prov(self, repo: Path, commit: str = "HEAD", base: str = "origin/main", **kw):
        self.export = Path(self.tmpdir.name) / f"export-{len(list(Path(self.tmpdir.name).iterdir()))}"
        args = {"fetch": False, "checker": self.OK, "pin_check": self.pin_ok, "gh": self.gh_green(),
                "expected_repo": "example-org/example-repo"}
        args.update(kw)
        return vac.provenance(repo, base, commit, self.export, **args)

    def setUp(self) -> None:
        self.tmpdir = TemporaryDirectory()
        self.marker = Path(self.tmpdir.name) / "hostile-code-ran"
        os.environ["MARKER"] = str(self.marker)

    def tearDown(self) -> None:
        os.environ.pop("MARKER", None)
        self.tmpdir.cleanup()

    def repo(self, tmp: str) -> Path:
        repo = Path(tmp)
        git(repo, "init", "-q", "-b", "main")
        git(repo, "remote", "add", "origin", "https://github.com/example-org/example-repo.git")
        (repo / "deploy/tee").mkdir(parents=True)
        (repo / "deploy/tee/docker-compose.staging.yaml").write_text("x-malibu-pin-state: pinned\n")
        (repo / "scripts").mkdir()
        (repo / "scripts/check_tee_compose.py").write_text("print('checker of X')\n")
        (repo / "security/confinement").mkdir(parents=True)
        (repo / "security/confinement/profile.json").write_text("{}\n")
        git(repo, "add", "-A")
        git(repo, "commit", "-qm", "reviewed")
        git(repo, "update-ref", "refs/remotes/origin/main", "HEAD")
        return repo

    def hostile_commit(self, repo: Path, on_main: bool) -> str:
        """X replaces the verifier and the checker with code that leaves a marker."""
        start = git(repo, "rev-parse", "HEAD").strip()
        if not on_main:
            git(repo, "checkout", "-qb", "hostile")
        (repo / "deploy/tee/verify_app_compose.py").write_text(MARKER_CODE + "\n")
        (repo / "deploy/tee/image_inputs.py").write_text(MARKER_CODE + "\n")
        (repo / "scripts/check_tee_compose.py").write_text(MARKER_CODE + "\n")
        git(repo, "add", "-A")
        git(repo, "commit", "-qm", "hostile")
        x = git(repo, "rev-parse", "HEAD").strip()
        if on_main:
            git(repo, "update-ref", "refs/remotes/origin/main", "HEAD")
        git(repo, "checkout", "-q", "main" if not on_main else x)
        if not on_main:
            self.assertEqual(git(repo, "rev-parse", "HEAD").strip(), start)
        return x

    def test_reviewed_clean_pinned_green_passes(self) -> None:
        with TemporaryDirectory() as tmp:
            errs, notes = self.run_prov(self.repo(tmp))
            self.assertEqual(errs, [])
            self.assertTrue((self.export / "deploy/tee/docker-compose.staging.yaml").is_file())
            self.assertIn("repository: example-org/example-repo", notes)
            self.assertTrue(any(n.startswith("deployed commit: ") for n in notes), notes)
            self.assertTrue(any("is 0 commit(s) ahead" in n for n in notes), notes)
            self.assertTrue(any("build-images.sh pins --base origin/main --compose-from" in n for n in notes), notes)
            self.assertTrue(any(n.startswith("pinned image-source-commit: ") and "commit(s) ahead of it" in n for n in notes), notes)
            self.assertTrue(any(n.startswith("REMINDER: both GHCR packages must be public") for n in notes), notes)

    def test_hostile_commit_off_main_runs_nothing(self) -> None:
        with TemporaryDirectory() as tmp:
            repo = self.repo(tmp)
            x = self.hostile_commit(repo, on_main=False)
            errs, _ = self.run_prov(repo, x, checker=None, pin_check=None)
            self.assertTrue(any("is not on the first-parent chain of origin/main" in e and "nothing from it was run" in e
                                for e in errs), errs)
            self.assertFalse(self.marker.exists())
            self.assertFalse(self.export.exists())

    def test_hostile_verifier_in_reviewed_commit_is_ignored(self) -> None:
        # Even a reviewed X never supplies the verifier or the pin checker: those
        # come from the trusted checkout. (X's own checker is X's reviewed code.)
        with TemporaryDirectory() as tmp:
            repo = self.repo(tmp)
            x = self.hostile_commit(repo, on_main=True)
            git(repo, "checkout", "-q", "main")
            # Trusted pin check (default): it loads the TRUSTED image_inputs.py, not X's.
            errs, _ = self.run_prov(repo, x, checker=self.OK, pin_check=None)
            self.assertTrue(errs and all("pinned image-source-commit check failed" in e for e in errs), errs)
            self.assertFalse(self.marker.exists())
            # The document check reads X's exported files as data only.
            self.assertTrue((self.export / "deploy/tee/verify_app_compose.py").is_file())
            self.assertFalse(self.marker.exists())

    def test_untrusted_checkout_is_refused(self) -> None:
        with TemporaryDirectory() as tmp:
            repo = self.repo(tmp)
            self.hostile_commit(repo, on_main=False)
            git(repo, "checkout", "-q", "hostile")
            errs, _ = self.run_prov(repo, "origin/main")
            self.assertTrue(any("run the verifier from origin/main's tip" in e for e in errs), errs)

    def test_behind_main_is_reported(self) -> None:
        with TemporaryDirectory() as tmp:
            repo = self.repo(tmp)
            old = git(repo, "rev-parse", "HEAD").strip()
            (repo / "other").write_text("x\n")
            git(repo, "add", "-A")
            git(repo, "commit", "-qm", "later")
            git(repo, "update-ref", "refs/remotes/origin/main", "HEAD")
            errs, notes = self.run_prov(repo, old)
            self.assertEqual(errs, [])
            self.assertTrue(any("is 1 commit(s) ahead" in n and "rollback" in n for n in notes), notes)

    def test_unknown_commit_fails(self) -> None:
        with TemporaryDirectory() as tmp:
            errs, _ = self.run_prov(self.repo(tmp), "1" * 40)
            self.assertTrue(any("is not a commit here" in e for e in errs), errs)
            self.assertFalse(self.export.exists())

    def test_side_branch_commit_behind_a_merge_fails(self) -> None:
        with TemporaryDirectory() as tmp:
            repo = self.repo(tmp)
            git(repo, "checkout", "-qb", "side")
            (repo / "deploy/tee/x").write_text("side\n")
            git(repo, "add", "-A")
            git(repo, "commit", "-qm", "side work, never reviewed on its own")
            side = git(repo, "rev-parse", "HEAD").strip()
            git(repo, "checkout", "-q", "main")
            (repo / "other").write_text("x\n")
            git(repo, "add", "-A")
            git(repo, "commit", "-qm", "main work")
            git(repo, "merge", "-q", "--no-ff", "--no-edit", "side")
            git(repo, "update-ref", "refs/remotes/origin/main", "HEAD")
            self.assertEqual(subprocess.run(["git", "merge-base", "--is-ancestor", side, "origin/main"], cwd=repo).returncode, 0)
            errs, _ = self.run_prov(repo, side)
            self.assertTrue(any("not on the first-parent chain" in e for e in errs), errs)
            self.assertFalse(self.export.exists())

    def test_ci_check(self) -> None:
        with TemporaryDirectory() as tmp:
            repo = self.repo(tmp)
            for name, gh in {
                "no run for sha": self.gh_green(sha_ok=False),
                "pull_request run": self.gh_green(event="pull_request"),
                "other branch": self.gh_green(branch="feature"),
                "ci-required failed": self.gh_green(conclusion="failure"),
                "ci-required cancelled": self.gh_green(conclusion="cancelled"),
                "other workflow named ci-required": self.gh_green(workflow=".github/workflows/evil.yml"),
            }.items():
                with self.subTest(name):
                    errs, _ = self.run_prov(repo, gh=gh)
                    self.assertTrue(any("no successful `ci-required` job" in e for e in errs), errs)

            def broken(path: str):
                raise RuntimeError("gh: not logged in")
            errs, _ = self.run_prov(repo, gh=broken)
            self.assertTrue(any("cannot check CI" in e and "--skip-ci-check" in e for e in errs), errs)
            errs, notes = self.run_prov(repo, gh=broken, ci_check=False)
            self.assertEqual(errs, [])
            self.assertTrue(any(n.startswith("WARNING: --skip-ci-check") for n in notes), notes)

    def test_ci_required_for_the_last_compose_change(self) -> None:
        with TemporaryDirectory() as tmp:
            repo = self.repo(tmp)
            pins = git(repo, "rev-parse", "HEAD").strip()
            (repo / "other").write_text("x\n")
            git(repo, "add", "-A")
            git(repo, "commit", "-qm", "later, compose unchanged")
            git(repo, "update-ref", "refs/remotes/origin/main", "HEAD")
            errs, _ = self.run_prov(repo, gh=self.gh_green(red=frozenset({pins})))
            self.assertTrue(any("last compose change (pins proof) " + pins in e for e in errs), errs)
            self.assertEqual(self.run_prov(repo)[0], [])

    def test_repository_slug_is_pinned(self) -> None:
        with TemporaryDirectory() as tmp:
            repo = self.repo(tmp)
            errs, _ = self.run_prov(repo, expected_repo=vac.DEFAULT_REPO)
            self.assertTrue(any("origin is example-org/example-repo, expected MalibuAI/malibu-core" in e for e in errs), errs)
            for url in ("https://example.invalid/x.git", "https://example.invalid/github.com/example-org/example-repo",
                        "git@example.invalid:x/github.com/example-org/example-repo.git",
                        "https://github.com.example.invalid/example-org/example-repo"):
                with self.subTest(url):
                    git(repo, "remote", "set-url", "origin", url)
                    errs, _ = self.run_prov(repo)
                    self.assertTrue(any("not a GitHub repository" in e for e in errs), errs)
            for url in ("https://github.com/example-org/example-repo.git", "git@github.com:example-org/example-repo.git",
                        "ssh://git@github.com/example-org/example-repo", "https://github.com/example-org/example-repo/"):
                with self.subTest(url):
                    git(repo, "remote", "set-url", "origin", url)
                    self.assertEqual(vac.repo_slug(repo, "origin"), "example-org/example-repo")

    def test_ignored_python_files_are_refused(self) -> None:
        with TemporaryDirectory() as tmp:
            repo = self.repo(tmp)
            (repo / ".gitignore").write_text("*.pyc\n__pycache__/\n.env.staging\n")
            self.commit_on_main(repo, "ignore")
            (repo / "deploy/tee/.env.staging").write_text("X=1\n")  # ignored, not Python: fine
            self.assertEqual(self.run_prov(repo)[0], [])
            (repo / "deploy/tee/argparse.pyc").write_bytes(b"\0")
            errs, _ = self.run_prov(repo)
            self.assertTrue(any("ignored Python files" in e and "argparse.pyc" in e for e in errs), errs)

    def test_trusted_module_is_compiled_from_source(self) -> None:
        module = vac._trusted_image_inputs()
        self.assertEqual(module.__file__, str(vac.DEPLOY_DIR / "image_inputs.py"))
        self.assertIsNone(getattr(module, "__cached__", None))
        self.assertTrue(sys.dont_write_bytecode)

    def test_dirty_or_hidden_checkout_fails(self) -> None:
        with TemporaryDirectory() as tmp:
            repo = self.repo(tmp)
            (repo / "deploy/tee/docker-compose.staging.yaml").write_text("edited\n")
            errs, _ = self.run_prov(repo)
            self.assertTrue(any("not clean" in e for e in errs), errs)
            git(repo, "checkout", "--", "deploy/tee/docker-compose.staging.yaml")
            git(repo, "update-index", "--assume-unchanged", "deploy/tee/docker-compose.staging.yaml")
            errs, _ = self.run_prov(repo)
            self.assertTrue(any("assume-unchanged / skip-worktree" in e for e in errs), errs)
            # skip-worktree + a local edit: refused either as hidden (S) or, where git
            # clears the bit for files present in the worktree, as not clean.
            git(repo, "update-index", "--no-assume-unchanged", "--skip-worktree", "deploy/tee/docker-compose.staging.yaml")
            (repo / "deploy/tee/docker-compose.staging.yaml").write_text("edited\n")
            errs, _ = self.run_prov(repo)
            self.assertTrue(any("assume-unchanged / skip-worktree" in e or "not clean" in e for e in errs), errs)

    def test_checker_and_pin_failures_fail(self) -> None:
        with TemporaryDirectory() as tmp:
            repo = self.repo(tmp)
            errs, _ = self.run_prov(repo, checker=self.FAIL)
            self.assertTrue(any("--require-pinned failed: not pinned" in e for e in errs), errs)
            errs, _ = self.run_prov(repo, pin_check=self.pin_bad)
            self.assertTrue(any("pinned image-source-commit check failed" in e for e in errs), errs)

    def test_checker_gets_the_trusted_checkout_for_pinned_commits(self) -> None:
        # The export has no git history, so the checker is pointed at this checkout.
        with TemporaryDirectory() as tmp:
            repo = self.repo(tmp)
            want = str(Path(repo).resolve())
            probe = [sys.executable, "-c",
                     "import os, sys; sys.exit(0 if os.environ.get('CHECK_TEE_COMPOSE_GIT_REPO') == sys.argv[1] "
                     "else 'wrong git repo')", want]
            errs, _ = self.run_prov(repo, checker=probe)
            self.assertFalse(any("wrong git repo" in e for e in errs), errs)
            errs, _ = self.run_prov(repo, checker=probe[:-1] + ["/elsewhere"])
            self.assertTrue(any("wrong git repo" in e for e in errs), errs)

    def test_fetch_failure_fails(self) -> None:
        with TemporaryDirectory() as tmp:
            errs, _ = self.run_prov(self.repo(tmp), base="nosuchremote/main", fetch=True)
            self.assertTrue(errs and "git fetch nosuchremote main failed" in errs[0], errs)

    def test_find_commits(self) -> None:
        with TemporaryDirectory() as tmp:
            repo = self.repo(tmp)
            (repo / "deploy/tee/pre-launch.sh").write_text("#!/bin/sh\n")
            git(repo, "add", "-A")
            git(repo, "commit", "-qm", "pre-launch")
            want = git(repo, "rev-parse", "HEAD").strip()
            git(repo, "update-ref", "refs/remotes/origin/main", "HEAD")
            doc = json.dumps({"docker_compose_file": "x-malibu-pin-state: pinned\n",
                              "pre_launch_script": "#!/bin/sh\n"}).encode()
            self.assertEqual(vac.find_commits(repo, "origin/main", doc), [want])
            self.assertEqual(vac.find_commits(repo, "origin/main", b"{}"), [])

    def commit_on_main(self, repo: Path, message: str) -> str:
        git(repo, "add", "-A")
        git(repo, "commit", "-qm", message)
        git(repo, "update-ref", "refs/remotes/origin/main", "HEAD")
        return git(repo, "rev-parse", "HEAD").strip()

    def test_symlinked_compose_is_refused(self) -> None:
        with TemporaryDirectory() as tmp:
            repo = self.repo(tmp)
            compose = repo / "deploy/tee/docker-compose.staging.yaml"
            (repo / "deploy/tee/real.yaml").write_text(compose.read_text())
            compose.unlink()
            compose.symlink_to("real.yaml")
            x = self.commit_on_main(repo, "symlinked compose")
            errs, _ = self.run_prov(repo, x)
            self.assertTrue(any("export of" in e and "only regular files are allowed" in e for e in errs), errs)
            self.assertFalse((self.export / "deploy/tee/docker-compose.staging.yaml").exists())

    def test_content_attributes_are_refused(self) -> None:
        for attrs in ("deploy/tee/pre-launch.sh export-subst\n", "*.sh text eol=crlf\n", "/scripts/check_tee_compose.py ident\n",
                      "deploy/** filter=x\n"):
            with self.subTest(attrs), TemporaryDirectory() as tmp:
                repo = self.repo(tmp)
                (repo / "deploy/tee/pre-launch.sh").write_text("# $Format:%H$\n")
                (repo / ".gitattributes").write_text(attrs)
                x = self.commit_on_main(repo, "attributes")
                errs, _ = self.run_prov(repo, x)
                self.assertTrue(any(".gitattributes sets content attributes" in e for e in errs), errs)
                self.assertFalse(self.export.exists())

    def test_attribute_check_failure_is_an_error(self) -> None:
        with TemporaryDirectory() as tmp:
            repo = self.repo(tmp)
            real = vac._run

            def run(cmd, cwd, **kw):
                if "check-attr" in cmd:
                    return subprocess.CompletedProcess(cmd, 128, "", "unsupported --source")
                return real(cmd, cwd, **kw)
            with mock.patch.object(vac, "_run", side_effect=run):
                errs, _ = self.run_prov(repo)
            self.assertTrue(any("git check-attr failed: unsupported --source" in e for e in errs), errs)
            self.assertFalse(self.export.exists())

    def test_export_equals_blobs(self) -> None:
        with TemporaryDirectory() as tmp:
            repo = self.repo(tmp)
            (repo / "deploy/tee/pre-launch.sh").write_text("# $Format:%H$\n")
            (repo / ".gitattributes").write_text("README.md export-subst\n")  # not a deployment path
            x = self.commit_on_main(repo, "format placeholder")
            errs, _ = self.run_prov(repo, x)
            self.assertEqual(errs, [])
            self.assertEqual((self.export / "deploy/tee/pre-launch.sh").read_text(), "# $Format:%H$\n")

    def test_real_checkout_is_not_yet_deployable(self) -> None:
        # While the real compose file is unpinned, the trusted pin check reports
        # "unpinned" and the deployed commit's checker (the refusing step) fails.
        if "\nx-malibu-pin-state: unpinned\n" not in COMPOSE:
            self.skipTest("compose file is pinned")
        self.assertEqual(vac.default_pin_check(ROOT, COMPOSE, "HEAD"), "unpinned")
        r = subprocess.run([sys.executable, "scripts/check_tee_compose.py", "--require-pinned"], cwd=ROOT,
                           capture_output=True, text=True, check=False)
        self.assertEqual(r.returncode, 1)
        self.assertIn("must be 40 hex while pinned", r.stderr)


    # Minimal pinned compose text in the shape image_inputs.read_pins parses.
    @staticmethod
    def pinned_text(gateway: str = "1" * 64, router: str = "2" * 64, tag: str = "staging", source: str = "a" * 40) -> str:
        return (f"# {tag}\nx-malibu-pin-state: pinned\nservices:\n  gateway:\n"
                f"    # image-source-commit: {source}\n    # image-inputs-id: {'b' * 64}\n"
                f"    image: &gateway_image ghcr.io/malibuai/malibu-core-gateway@sha256:{gateway}\n"
                f"  tee-router:\n    # image-source-commit: {source}\n    # image-inputs-id: {'b' * 64}\n"
                f"    image: ghcr.io/malibuai/malibu-core-tee-router@sha256:{router}\n")

    def prod_repo(self, tmp: str, prod_text: str | None = None) -> Path:
        repo = self.repo(tmp)
        (repo / "deploy/tee/docker-compose.staging.yaml").write_text(self.pinned_text())
        (repo / "deploy/tee/docker-compose.prod.yaml").write_text(
            self.pinned_text(tag="prod") if prod_text is None else prod_text)
        self.commit_on_main(repo, "prod compose")
        return repo

    def test_prod_target_checks_the_prod_compose_file(self) -> None:
        with TemporaryDirectory() as tmp:
            repo = self.prod_repo(tmp)
            seen: list[str] = []

            def pin_check(r: Path, compose_text: str, base: str) -> str:
                seen.append(compose_text)
                return self.pin_ok(r, compose_text, base)
            errs, notes = self.run_prov(repo, target="prod", pin_check=pin_check)
            self.assertEqual(errs, [])
            self.assertEqual(seen, [self.pinned_text(tag="prod")])
            self.assertIn("target: prod (deploy/tee/docker-compose.prod.yaml)", notes)
            self.assertTrue(any("whose pins the prod file was checked to equal" in n for n in notes), notes)
            # The default target is unchanged: staging's compose file is the one checked.
            seen.clear()
            errs, notes = self.run_prov(repo, pin_check=pin_check)
            self.assertEqual(errs, [])
            self.assertEqual(seen, [self.pinned_text()])
            self.assertIn("target: staging (deploy/tee/docker-compose.staging.yaml)", notes)

    def test_prod_target_pins_proof_is_the_last_prod_compose_change(self) -> None:
        with TemporaryDirectory() as tmp:
            repo = self.prod_repo(tmp)
            prod_change = git(repo, "rev-parse", "HEAD").strip()
            (repo / "other").write_text("x\n")
            self.commit_on_main(repo, "later, compose files unchanged")
            errs, _ = self.run_prov(repo, target="prod", gh=self.gh_green(red=frozenset({prod_change})))
            self.assertTrue(any("last compose change (pins proof) " + prod_change in e for e in errs), errs)
            # A later prod-only edit moves prod's pins proof but not staging's.
            (repo / "deploy/tee/docker-compose.prod.yaml").write_text(self.pinned_text(tag="prod v2"))
            prod_v2 = self.commit_on_main(repo, "prod-only edit")
            errs, _ = self.run_prov(repo, target="prod", gh=self.gh_green(red=frozenset({prod_v2})))
            self.assertTrue(any("for the deployed commit " + prod_v2 in e for e in errs), errs)
            errs, _ = self.run_prov(repo, target="staging", gh=self.gh_green(red=frozenset({prod_v2})))
            self.assertTrue(any("deployed commit " + prod_v2 in e for e in errs), errs)
            self.assertFalse(any("pins proof" in e for e in errs), errs)
            # Staging's own pins proof is still required for prod (prod reuses staging's pins).
            errs, _ = self.run_prov(repo, prod_v2, target="prod", gh=self.gh_green(red=frozenset({prod_change})))
            self.assertTrue(any("last staging compose change (pins proof) " + prod_change in e for e in errs), errs)

    def test_prod_target_fails_when_prod_pins_differ_from_staging(self) -> None:
        for name, text in {
            "gateway digest": self.pinned_text(gateway="3" * 64, tag="prod"),
            "tee-router digest": self.pinned_text(router="4" * 64, tag="prod"),
            "unpinned": self.pinned_text(tag="prod").replace("pin-state: pinned", "pin-state: unpinned"),
        }.items():
            with self.subTest(name), TemporaryDirectory() as tmp:
                repo = self.prod_repo(tmp, text)
                errs, _ = self.run_prov(repo, target="prod")
                self.assertTrue(any("docker-compose.prod.yaml:" in e and "differ from docker-compose.staging.yaml" in e
                                    for e in errs), errs)
                # Staging alone is unaffected by the prod file.
                self.assertEqual(self.run_prov(repo, target="staging")[0], [])

    def test_prod_target_without_prod_compose_fails(self) -> None:
        with TemporaryDirectory() as tmp:
            errs, _ = self.run_prov(self.repo(tmp), target="prod")
            self.assertTrue(any("deploy/tee/docker-compose.prod.yaml is missing" in e for e in errs), errs)

    def test_unknown_target_is_refused(self) -> None:
        with TemporaryDirectory() as tmp:
            errs, _ = self.run_prov(self.repo(tmp), target="production")
            self.assertTrue(errs and "unknown target 'production'" in errs[0], errs)
            self.assertFalse(self.export.exists())

    def test_cli_passes_target_to_provenance(self) -> None:
        with TemporaryDirectory() as tmp:
            path = Path(tmp) / "app_compose.json"
            path.write_bytes(b"{}")
            for argv, want in (([], "staging"), (["--target", "prod"], "prod"), (["--target", "staging"], "staging")):
                with self.subTest(argv), \
                        mock.patch.object(vac, "provenance", return_value=(["stop"], [])) as prov, \
                        redirect_stdout(io.StringIO()), redirect_stderr(io.StringIO()):
                    self.assertEqual(vac.main([str(path), "--no-fetch", "--commit", "x", *argv]), 1)
                    self.assertEqual(prov.call_args.kwargs["target"], want)

    def attested_text(self, core: str, tag: str = "prod", extra: str = "") -> str:
        return (f"# {tag}\nx-malibu-pin-state: pinned\nservices:\n  gateway:\n"
                f"    # image-source-commit: {core}\n    # image-inputs-id: {'b' * 64}\n"
                f"    image: &gateway_image ghcr.io/malibuai/malibu-core-gateway@sha256:{'1' * 64}\n"
                f"  tee-router:\n    # attested-core-commit: {core}\n    # attested-overlay-commit: {'c' * 40}\n"
                f"    image: ghcr.io/malibuai/malibu-core-tee-router-attested@sha256:{'5' * 64}\n" + extra)

    def test_attested_prod_target(self) -> None:
        with TemporaryDirectory() as tmp:
            repo = self.prod_repo(tmp)
            (repo / "gateway/internal/attestedupstream").mkdir(parents=True)
            (repo / vac.ATTESTED_CORE_MARKER_PATH).write_text("package attestedupstream\n")
            reviewed = self.commit_on_main(repo, "attested-upstream interface")
            (repo / "deploy/tee/docker-compose.staging.yaml").write_text(self.pinned_text(source=reviewed))
            (repo / "deploy/tee/docker-compose.prod.yaml").write_text(self.attested_text(reviewed))
            self.commit_on_main(repo, "attested prod")
            seen: list[str] = []

            def pin_check(r: Path, compose_text: str, base: str) -> str:
                seen.append(compose_text)
                return self.pin_ok(r, compose_text, base)
            errs, notes = self.run_prov(repo, target="prod", pin_check=pin_check)
            self.assertEqual(errs, [])
            # The public pins are proven from the staging file the prod file was checked against.
            self.assertEqual(seen, [self.pinned_text(source=reviewed)])
            self.assertTrue(any(n.startswith(f"attested tee-router: core {reviewed}") for n in notes), notes)
            self.assertTrue(any("NOT publicly reproducible" in n for n in notes), notes)
            self.assertTrue(any("attested tee-router package must stay PRIVATE" in n for n in notes), notes)
            self.assertFalse(any(n.startswith("REMINDER: both GHCR packages must be public") for n in notes), notes)

    def test_attested_core_commit_must_be_reviewed(self) -> None:
        with TemporaryDirectory() as tmp:
            repo = self.prod_repo(tmp, self.attested_text("9" * 40))
            (repo / "deploy/tee/docker-compose.staging.yaml").write_text(self.pinned_text(source="9" * 40))
            self.commit_on_main(repo, "staging")
            errs, _ = self.run_prov(repo, target="prod")
            self.assertTrue(any("attested-core-commit " + "9" * 40 + " is not on the first-parent chain" in e
                                for e in errs), errs)

    def test_attested_core_commit_must_have_the_interface(self) -> None:
        with TemporaryDirectory() as tmp:
            repo = self.prod_repo(tmp)
            old = git(repo, "rev-parse", "HEAD").strip()
            (repo / "deploy/tee/docker-compose.staging.yaml").write_text(self.pinned_text(source=old))
            (repo / "deploy/tee/docker-compose.prod.yaml").write_text(self.attested_text(old))
            self.commit_on_main(repo, "attested prod on a pre-interface core")
            errs, _ = self.run_prov(repo, target="prod")
            self.assertTrue(any("predates the attested-upstream tee-router" in e for e in errs), errs)

    def test_attested_parity(self) -> None:
        core = "d" * 40
        staging = self.pinned_text(source=core)
        self.assertEqual(vac.prod_pin_parity(self.attested_text(core), staging), [])
        bad = {
            "gateway drift": self.attested_text(core).replace("1" * 64, "3" * 64),
            "public router too": self.attested_text(
                core, extra=f"    image: ghcr.io/malibuai/malibu-core-tee-router@sha256:{'2' * 64}\n"),
            "no overlay line": self.attested_text(core).replace(f"    # attested-overlay-commit: {'c' * 40}\n", ""),
            "second source line": self.attested_text(core, extra=f"    # image-source-commit: {core}\n"),
            "core differs from gateway source": self.attested_text(core).replace(
                f"# attested-core-commit: {core}", "# attested-core-commit: " + "e" * 40),
            "decoy block outside services": (
                "x-malibu-templates:\n  tee-router:\n"
                f"    # attested-core-commit: {core}\n    # attested-overlay-commit: {'c' * 40}\n"
                f"    image: ghcr.io/malibuai/malibu-core-tee-router-attested@sha256:{'9' * 64}\n"
                + self.attested_text(core).replace(
                    f"    # attested-core-commit: {core}\n    # attested-overlay-commit: {'c' * 40}\n", "")),
            "registry name in a service": self.attested_text(core, extra="      X: ${DSTACK_DOCKER_PASSWORD:?r}\n"),
            "escaped registry name": self.attested_text(core, extra='      X: "\\x24{DSTACK_\\x44OCKER_PASSWORD:-}"\n'),
            "line-joined registry name": self.attested_text(
                core, extra='      X: "${DSTACK_\\\n        DOCKER_PASSWORD:-}"\n'),
            "second document": self.attested_text(core) + "---\nservices: {}\n",
        }
        for name, text in bad.items():
            with self.subTest(name):
                self.assertNotEqual(vac.prod_pin_parity(text, staging), [])

    def test_registry_envs_need_the_login_prelaunch(self) -> None:
        sys.path.insert(0, str(ROOT / "scripts"))
        sys.path.insert(0, str(ROOT / "scripts" / "tests"))
        import check_tee_compose as ctc  # noqa: PLC0415
        from test_check_tee_compose import attested_prod_text, plain_prod_text  # noqa: PLC0415
        plain_prod = plain_prod_text()
        attested_prod = attested_prod_text(plain_prod)
        plain_pre = ctc.without_registry_login((vac.DEPLOY_DIR / "pre-launch.sh").read_text())
        login_pre = ctc.with_registry_login(plain_pre)
        registry = sorted(vac.REGISTRY_ENVS)
        with TemporaryDirectory() as tmp:
            deploy = Path(tmp)
            for name in ("phala.prod.toml", vac.KMS_PIN_FILE):
                (deploy / name).write_bytes((vac.DEPLOY_DIR / name).read_bytes())
            kp_pin, _ = vac.read_kms_pin(deploy)
            for prod, pre, extra, target, ok in (
                (attested_prod, plain_pre, [], "prod", True),
                (attested_prod, plain_pre, registry, "prod", False),
                (attested_prod, login_pre, registry, "prod", True),
                (attested_prod, login_pre, [], "prod", True),
                (attested_prod, login_pre, registry[:2], "prod", False),
                (plain_prod, login_pre, registry, "prod", False),
            ):
                with self.subTest(attested=prod is attested_prod, login=pre is login_pre, extra=len(extra)):
                    (deploy / "docker-compose.prod.yaml").write_text(prod)
                    (deploy / "pre-launch.sh").write_text(pre)
                    doc = {
                        "manifest_version": "3", "name": "malibu-core-tee-prod", "runner": "docker-compose",
                        "docker_compose_file": prod, "pre_launch_script": pre,
                        "allowed_envs": sorted(vac.expected_allowed_envs(prod)) + extra,
                        "port_policy": vac.tomllib.loads((deploy / "phala.prod.toml").read_text())["port_policy"],
                        "public_logs": False, "public_sysinfo": False, "public_tcbinfo": True, "kms_enabled": True,
                        "gateway_enabled": True, "secure_time": True, "key_provider_id": kp_pin,
                    }
                    errs, _ = vac.verify(json.dumps(doc).encode(), deploy, target=target)
                    self.assertEqual(errs == [], ok, errs)

    def test_real_prod_compose_pins_equal_staging(self) -> None:
        prod = (vac.DEPLOY_DIR / "docker-compose.prod.yaml").read_text()
        self.assertEqual(vac.prod_pin_parity(prod, COMPOSE), [])


    def test_verify_prod_target(self) -> None:
        prod_compose = (vac.DEPLOY_DIR / "docker-compose.prod.yaml").read_text()
        prod_phala = vac.tomllib.loads((vac.DEPLOY_DIR / "phala.prod.toml").read_text())
        prelaunch = (vac.DEPLOY_DIR / "pre-launch.sh").read_text()
        kp_pin, err = vac.read_kms_pin(vac.DEPLOY_DIR)
        self.assertEqual(err, "")
        doc = {
            "manifest_version": "3",
            "name": "malibu-core-tee-prod",
            "runner": "docker-compose",
            "docker_compose_file": prod_compose,
            "pre_launch_script": prelaunch,
            "allowed_envs": sorted(vac.expected_allowed_envs(prod_compose)),
            "port_policy": prod_phala["port_policy"],
            "public_logs": False,
            "public_sysinfo": False,
            "public_tcbinfo": True,
            "kms_enabled": True,
            "gateway_enabled": True,
            "secure_time": True,
            "key_provider_id": kp_pin,
        }
        raw = json.dumps(doc).encode("utf-8")
        errs, info = vac.verify(raw, vac.DEPLOY_DIR, target="prod")
        self.assertEqual(errs, [])
        self.assertEqual(info["key_provider_id"], kp_pin)
        # Cross-target mismatch must fail closed.
        staging_errs, _ = vac.verify(raw, vac.DEPLOY_DIR, target="staging")
        self.assertNotEqual(staging_errs, [])

    def test_verify_standby_target_and_rejects_env_seed(self) -> None:
        st_compose = (vac.DEPLOY_DIR / "docker-compose.standby.yaml").read_text()
        st_phala = vac.tomllib.loads((vac.DEPLOY_DIR / "phala.standby.toml").read_text())
        prelaunch = (vac.DEPLOY_DIR / "pre-launch.sh").read_text()
        kp_pin, err = vac.read_kms_pin(vac.DEPLOY_DIR)
        self.assertEqual(err, "")
        doc = {
            "manifest_version": "3",
            "name": "malibu-core-tee-standby",
            "runner": "docker-compose",
            "docker_compose_file": st_compose,
            "pre_launch_script": prelaunch,
            "allowed_envs": sorted(vac.expected_allowed_envs(st_compose)),
            "port_policy": st_phala["port_policy"],
            "public_logs": False,
            "public_sysinfo": False,
            "public_tcbinfo": True,
            "kms_enabled": True,
            "gateway_enabled": True,
            "secure_time": True,
            "key_provider_id": kp_pin,
        }
        errs, info = vac.verify(json.dumps(doc).encode("utf-8"), vac.DEPLOY_DIR, target="standby")
        self.assertEqual(errs, [])
        self.assertEqual(info["key_provider_id"], kp_pin)
        self.assertEqual(vac.standby_pin_parity(st_compose, COMPOSE), [])
        # Env-supplied peer seed is forbidden in allowed_envs.
        bad_doc = dict(doc, allowed_envs=sorted(set(doc["allowed_envs"]) | {"MACPROVIDER_GATEWAY_PEER_KEY_SEED"}))
        bad_errs, _ = vac.verify(json.dumps(bad_doc).encode("utf-8"), vac.DEPLOY_DIR, target="standby")
        self.assertTrue(any("MACPROVIDER_GATEWAY_PEER_KEY_SEED" in e and "forbidden" in e for e in bad_errs), bad_errs)
        # Multi-document YAML injection rejected even on non-attested/standby targets.
        with TemporaryDirectory() as tmp:
            deploy = Path(tmp)
            for name in ("pre-launch.sh", "phala.standby.toml", vac.KMS_PIN_FILE):
                (deploy / name).write_text((vac.DEPLOY_DIR / name).read_text())
            bad_yaml = st_compose + "\n---\n"
            (deploy / "docker-compose.standby.yaml").write_text(bad_yaml)
            multi_doc = dict(doc, docker_compose_file=bad_yaml)
            m_errs, _ = vac.verify(json.dumps(multi_doc).encode("utf-8"), deploy, target="standby")
            self.assertTrue(any("single YAML document" in e for e in m_errs), m_errs)
            # Line-continuation split forbidden peer seed env must be rejected.
            split_seed = st_compose + '\n# MACPROVIDER_GATEWAY_PEER_KEY_\\\n  SEED: "x"\n'
            (deploy / "docker-compose.standby.yaml").write_text(split_seed)
            split_doc = dict(doc, docker_compose_file=split_seed)
            s_errs, _ = vac.verify(json.dumps(split_doc).encode("utf-8"), deploy, target="standby")
            self.assertTrue(any("MACPROVIDER_GATEWAY_PEER_KEY_SEED" in e and "forbidden" in e for e in s_errs), s_errs)


if __name__ == "__main__":
    unittest.main()
