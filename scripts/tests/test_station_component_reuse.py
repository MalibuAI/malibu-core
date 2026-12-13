from __future__ import annotations

import argparse
import hashlib
import importlib.machinery
import importlib.util
import json
import subprocess
import tempfile
import unittest
from pathlib import Path
from unittest import mock

SCRIPT = Path(__file__).resolve().parents[1] / "station-component-reuse.py"
loader = importlib.machinery.SourceFileLoader("station_component_reuse", str(SCRIPT))
spec = importlib.util.spec_from_loader(loader.name, loader)
assert spec is not None
reuse = importlib.util.module_from_spec(spec)
loader.exec_module(reuse)

REPO = Path(__file__).resolve().parents[2]
REAL_RUN = subprocess.run


class ComponentReuseTests(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory()
        self.root = Path(self.temp.name)
        self.assets = self.root / "assets"
        self.assets.mkdir()
        for asset in ("coordinator-linux-amd64", "gateway-linux-amd64"):
            (self.assets / asset).write_bytes(b"fresh " + asset.encode())
        self.commit = subprocess.run(
            ["git", "-C", str(REPO), "rev-parse", "HEAD"], check=True, capture_output=True, text=True
        ).stdout.strip()
        self.digests = {
            name: reuse.source_digest(REPO, self.commit, "go version go1.25 linux/amd64", dirs)
            for name, (_asset, dirs) in reuse.COMPONENTS.items()
        }
        self.previous_assets = {
            "coordinator-linux-amd64": b"previous coordinator",
            "gateway-linux-amd64": b"previous gateway",
        }
        self.metadata = {
            "tag": "v1.8.40",
            "release_lane": "pearl_runtime",
            "components": {
                "coordinator": {
                    "asset": "coordinator-linux-amd64",
                    "sha256": hashlib.sha256(self.previous_assets["coordinator-linux-amd64"]).hexdigest(),
                    "embedded_version": "v1.8.39",
                    "source_digest": self.digests["coordinator"],
                },
                "gateway": {
                    "asset": "gateway-linux-amd64",
                    "sha256": hashlib.sha256(self.previous_assets["gateway-linux-amd64"]).hexdigest(),
                    "embedded_version": "v1.8.40",
                    "source_digest": "0" * 64,
                },
            },
        }
        self.signature_ok = True

    def tearDown(self):
        self.temp.cleanup()

    def fake_run(self, argv, *, cwd=None):
        if argv[:2] == ["git", "rev-parse"]:
            return REAL_RUN(argv, check=True, capture_output=True, text=True, cwd=cwd).stdout
        if argv[:3] == ["gh", "release", "list"]:
            return json.dumps(
                [
                    {"tagName": "v1.8.41", "isDraft": False},
                    {"tagName": "v1.8.40", "isDraft": False},
                    {"tagName": "v1.8.39", "isDraft": False},
                    {"tagName": "v1.8.42", "isDraft": True},
                ]
            )
        if argv[:3] == ["gh", "release", "download"]:
            self.assertEqual(argv[3], "v1.8.40")
            directory = Path(argv[argv.index("--dir") + 1])
            patterns = [argv[index + 1] for index, value in enumerate(argv) if value == "--pattern"]
            for pattern in patterns:
                if pattern == "pearl-release.json":
                    (directory / pattern).write_text(json.dumps(self.metadata))
                elif pattern == "pearl-release.json.sig":
                    (directory / pattern).write_bytes(b"sig")
                else:
                    (directory / pattern).write_bytes(self.previous_assets[pattern])
            return ""
        raise AssertionError(f"unexpected command {argv}")

    def decide(self, *, no_reuse=False):
        args = argparse.Namespace(
            tag="v1.8.41",
            commit=self.commit,
            repository="example/repo",
            go_version="go version go1.25 linux/amd64",
            public_key=str(self.root / "public.pem"),
            openssl="openssl",
            assets=str(self.assets),
            repo=str(REPO),
            no_reuse=no_reuse,
        )
        verify = subprocess.CompletedProcess([], 0 if self.signature_ok else 1, "", "")
        with mock.patch.object(reuse, "run", side_effect=self.fake_run), mock.patch.object(
            reuse.subprocess, "run", return_value=verify
        ):
            return reuse.decide(args)

    def test_unchanged_component_is_republished_from_the_previous_release(self):
        decisions = self.decide()
        self.assertEqual(decisions["COORDINATOR_EMBEDDED_VERSION"], "v1.8.39")
        self.assertEqual(decisions["GATEWAY_EMBEDDED_VERSION"], "v1.8.41")
        self.assertEqual(decisions["COORDINATOR_SOURCE_DIGEST"], self.digests["coordinator"])
        self.assertEqual((self.assets / "coordinator-linux-amd64").read_bytes(), b"previous coordinator")
        self.assertEqual((self.assets / "gateway-linux-amd64").read_bytes(), b"fresh gateway-linux-amd64")

    def test_no_reuse_keeps_fresh_builds(self):
        decisions = self.decide(no_reuse=True)
        self.assertEqual(decisions["COORDINATOR_EMBEDDED_VERSION"], "v1.8.41")
        self.assertEqual((self.assets / "coordinator-linux-amd64").read_bytes(), b"fresh coordinator-linux-amd64")

    def test_bad_previous_signature_refuses(self):
        self.signature_ok = False
        with self.assertRaises(SystemExit):
            self.decide()

    def test_tampered_previous_asset_refuses(self):
        self.previous_assets["coordinator-linux-amd64"] = b"tampered"
        with self.assertRaises(SystemExit):
            self.decide()

    def test_previous_metadata_without_a_digest_keeps_fresh_builds(self):
        del self.metadata["components"]["coordinator"]["source_digest"]
        decisions = self.decide()
        self.assertEqual(decisions["COORDINATOR_EMBEDDED_VERSION"], "v1.8.41")

    def test_embedded_version_newer_than_the_previous_release_is_ignored(self):
        self.metadata["components"]["coordinator"]["embedded_version"] = "v1.8.41"
        decisions = self.decide()
        self.assertEqual(decisions["COORDINATOR_EMBEDDED_VERSION"], "v1.8.41")

    def test_components_cover_every_local_replace(self):
        import re

        for name, (_asset, dirs) in reuse.COMPONENTS.items():
            gomod = (REPO / name / "go.mod").read_text()
            local = set(re.findall(r"=>\s*\.\./([A-Za-z0-9_.-]+)", gomod))
            self.assertTrue(local <= set(dirs), f"{name}: {sorted(local - set(dirs))} missing from COMPONENTS")

    def test_source_digest_binds_toolchain_and_every_local_module(self):
        dirs = reuse.COMPONENTS["coordinator"][1]
        self.assertIn("ehbp", dirs)
        self.assertIn("verify", dirs)
        other = reuse.source_digest(REPO, self.commit, "go version go1.26 linux/amd64", dirs)
        self.assertNotEqual(other, self.digests["coordinator"])
        self.assertNotEqual(self.digests["coordinator"], self.digests["gateway"])


if __name__ == "__main__":
    unittest.main()
