#!/usr/bin/env python3
"""catalog-release.py in a checkout without the provider CLI's tree.

malibu-core carries the signed catalog but not the Swift sources or the git
history of the provider releases a native-MTP admission binds. These tests pin
the two fallbacks: a bound release's Package.resolved comes from git when the
commit is here and only otherwise from its committed pinned copy (missing or
symlinked copies refuse, and the mlx-swift-lm pin check still runs), and the
baked Swift snapshot is written only into an existing Swift tree or on demand.
"""

from __future__ import annotations

import hashlib
import importlib.util
import json
import os
import pathlib
import subprocess
import sys
import tempfile
import unittest
from unittest import mock

REPO = pathlib.Path(__file__).resolve().parents[2]
SCRIPT = REPO / "scripts" / "catalog-release.py"

_spec = importlib.util.spec_from_file_location("catalog_release_split_repo_test", SCRIPT)
assert _spec is not None and _spec.loader is not None
cr = importlib.util.module_from_spec(_spec)
_spec.loader.exec_module(cr)

PIN = "0123456789abcdef0123456789abcdef01234567"
RESOLVED = json.dumps({
    "pins": [{"identity": "mlx-swift-lm", "kind": "remoteSourceControl",
              "location": "https://example.invalid/mlx-swift-lm.git",
              "state": {"revision": PIN}}],
    "version": 3,
}, indent=2) + "\n"


def head_commit() -> str:
    return subprocess.run(["git", "-C", str(REPO), "rev-parse", "HEAD"],
                          check=True, capture_output=True, text=True).stdout.strip()


class BoundPackageResolvedTests(unittest.TestCase):
    def setUp(self) -> None:
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.pins = pathlib.Path(self.tmp.name)
        patcher = mock.patch.object(cr, "BOUND_PACKAGE_RESOLVED_DIR", self.pins)
        patcher.start()
        self.addCleanup(patcher.stop)
        # relative_to(ROOT) in messages: keep the pin dir under ROOT's view.
        root_patch = mock.patch.object(cr, "ROOT", self.pins.parent)
        root_patch.start()
        self.addCleanup(root_patch.stop)

    def absent(self):
        return mock.patch.object(cr, "commit_in_repo", return_value=False)

    def test_absent_commit_reads_its_pinned_copy(self) -> None:
        commit = "a" * 40
        (self.pins / f"{commit}.json").write_text(RESOLVED)
        with self.absent():
            text = cr.bound_release_package_resolved(commit)
        self.assertEqual(text, RESOLVED)
        self.assertEqual(cr.mlx_swift_lm_pin(text, "pinned"), PIN)

    def test_absent_commit_without_a_pinned_copy_refuses(self) -> None:
        with self.absent(), self.assertRaisesRegex(cr.CatalogError, "is not in this repository"):
            cr.bound_release_package_resolved("b" * 40)

    def test_symlinked_pinned_copy_refuses(self) -> None:
        commit = "c" * 40
        target = self.pins / "elsewhere.json"
        target.write_text(RESOLVED)
        os.symlink(target, self.pins / f"{commit}.json")
        with self.absent(), self.assertRaisesRegex(cr.CatalogError, "is missing"):
            cr.bound_release_package_resolved(commit)

    def test_malformed_commit_id_refuses_before_any_lookup(self) -> None:
        with mock.patch.object(cr, "commit_in_repo") as probe, self.assertRaises(cr.CatalogError):
            cr.bound_release_package_resolved("41597f20")
        probe.assert_not_called()

    def test_pinned_copy_without_a_valid_pin_still_fails_the_pin_check(self) -> None:
        commit = "d" * 40
        (self.pins / f"{commit}.json").write_text(json.dumps({"pins": [], "version": 3}))
        with self.absent():
            text = cr.bound_release_package_resolved(commit)
        with self.assertRaisesRegex(cr.CatalogError, "exactly one valid mlx-swift-lm pin"):
            cr.mlx_swift_lm_pin(text, "pinned")


class PresentCommitNeverUsesPinnedCopyTests(unittest.TestCase):
    def test_commit_in_this_repository_is_read_from_git_only(self) -> None:
        commit = head_commit()
        self.assertTrue(cr.commit_in_repo(commit))
        with tempfile.TemporaryDirectory() as tmp:
            (pathlib.Path(tmp) / f"{commit}.json").write_text(RESOLVED)
            with mock.patch.object(cr, "BOUND_PACKAGE_RESOLVED_DIR", pathlib.Path(tmp)):
                # This repository has no phase3-binary/Package.resolved at
                # HEAD: git refuses, and the pinned copy is not consulted.
                with self.assertRaisesRegex(cr.CatalogError, "cannot read phase3-binary/Package.resolved"):
                    cr.bound_release_package_resolved(commit)


class UnusableGitRefusesTests(unittest.TestCase):
    def test_a_directory_that_is_not_a_repository_refuses_instead_of_reading_a_pin(self) -> None:
        commit = "c" * 40
        with tempfile.TemporaryDirectory() as tmp:
            root = pathlib.Path(tmp) / "checkout"
            pins = root / "pins"
            pins.mkdir(parents=True)
            (pins / f"{commit}.json").write_text(RESOLVED)
            env = dict(os.environ, GIT_CEILING_DIRECTORIES=tmp)
            with mock.patch.object(cr, "ROOT", root), mock.patch.object(cr, "BOUND_PACKAGE_RESOLVED_DIR", pins), \
                    mock.patch.dict(os.environ, env):
                with self.assertRaisesRegex(cr.CatalogError, "not a usable git repository"):
                    cr.commit_in_repo(commit)
                with self.assertRaisesRegex(cr.CatalogError, "not a usable git repository"):
                    cr.bound_release_package_resolved(commit)

    def test_a_missing_git_binary_refuses(self) -> None:
        with mock.patch.object(cr.subprocess, "run", side_effect=FileNotFoundError("git")):
            with self.assertRaisesRegex(cr.CatalogError, "git is unusable"):
                cr.commit_in_repo("d" * 40)

    def test_a_working_repository_reports_an_absent_object_as_absent(self) -> None:
        self.assertFalse(cr.commit_in_repo("e" * 40))

    def test_only_the_exact_missing_answer_means_absent(self) -> None:
        commit = "f" * 40
        def answer(stdout, returncode=0, stderr=""):
            return mock.patch.object(cr.subprocess, "run", return_value=subprocess.CompletedProcess(
                ["git"], returncode, stdout=stdout, stderr=stderr))
        with answer(f"{commit}^{{commit}} missing\n"):
            self.assertFalse(cr.commit_in_repo(commit))
        with answer(f"{commit} commit 1234\n"):
            self.assertTrue(cr.commit_in_repo(commit))
        for bad in ("", f"{commit}^{{commit}} ambiguous\n", f"{commit} blob 12\n", "garbage\n"):
            with self.subTest(stdout=bad), answer(bad):
                with self.assertRaisesRegex(cr.CatalogError, "unexpected git cat-file answer"):
                    cr.commit_in_repo(commit)
        with answer("", returncode=128, stderr="fatal: bad object store"):
            with self.assertRaisesRegex(cr.CatalogError, "not a usable git repository"):
                cr.commit_in_repo(commit)

    def test_a_present_commit_is_present(self) -> None:
        self.assertTrue(cr.commit_in_repo(head_commit()))


class CommittedPinnedCopiesTests(unittest.TestCase):
    def test_every_committed_copy_is_a_bound_release_absent_here_with_one_pin(self) -> None:
        directory = REPO / "catalog" / "autotune" / "bound-release-package-resolved"
        copies = sorted(directory.glob("*.json"))
        self.assertTrue(copies)
        for path in copies:
            with self.subTest(path=path.name):
                self.assertRegex(path.stem, r"^[0-9a-f]{40}$")
                self.assertFalse(path.is_symlink())
                self.assertFalse(cr.commit_in_repo(path.stem))
                cr.mlx_swift_lm_pin(path.read_text(), path.name)

    def test_native_mtp_release_input_binds_a_pinned_commit(self) -> None:
        body = json.loads((REPO / "catalog" / "autotune" / "native-mtp-admission-release.json").read_text())
        commit = body["entry"]["source_commit"]
        if cr.commit_in_repo(commit):
            self.skipTest("bound release is in this repository's history")
        path = REPO / "catalog" / "autotune" / "bound-release-package-resolved" / f"{commit}.json"
        self.assertTrue(path.is_file(), f"missing pinned Package.resolved for bound release {commit}")


class SwiftSnapshotTests(unittest.TestCase):
    def test_swift_generated_matches_what_verify_requires(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            out = pathlib.Path(tmp) / "AutotuneCatalog.generated.swift"
            subprocess.run([sys.executable, "-I", str(SCRIPT), "swift-generated", "--output", str(out)],
                           check=True, capture_output=True, text=True,
                           env=dict(os.environ, PYTHONDONTWRITEBYTECODE="1"))
            candidate = (cr.CATALOG_DIR / "autotune-candidates.json").read_bytes()
            artifacts, _ = cr.published_artifact_feed(candidate, cr.validate_candidate(candidate), cr.ARTIFACT_FEED_PATH)
            want = cr.generated_swift(
                candidate,
                (cr.CATALOG_DIR / "demand-rank.json").read_bytes(),
                (cr.CATALOG_DIR / cr.RATE_CARD_FEED_NAME).read_bytes(),
                (cr.CATALOG_DIR / cr.CB_POLICY_FEED_NAME).read_bytes(),
                artifacts=artifacts,
            )
            self.assertEqual(out.read_text(), want)

    def test_swift_generated_verifies_the_release_before_writing(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            out = pathlib.Path(tmp) / "AutotuneCatalog.generated.swift"
            calls = []
            def refuse(previous_release_dir=None, *rest):
                calls.append(previous_release_dir)
                raise cr.CatalogError("release does not verify")
            with mock.patch.object(cr, "verify", side_effect=refuse):
                with self.assertRaisesRegex(cr.CatalogError, "does not verify"):
                    cr.write_generated_swift(out, pathlib.Path(tmp) / "prev")
            self.assertEqual(calls, [pathlib.Path(tmp) / "prev"])
            self.assertFalse(out.exists())

    def test_swift_source_readers_refuse_without_the_swift_tree(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            missing = pathlib.Path(tmp) / "Sources" / "AutotuneRecommend.swift"
            with mock.patch.object(cr, "SWIFT_SOURCE", missing), mock.patch.object(cr, "ROOT", pathlib.Path(tmp)):
                with self.assertRaisesRegex(cr.CatalogError, "not in this checkout"):
                    cr.extract_baked("bakedCandidateCatalogJSON")
                with self.assertRaisesRegex(cr.CatalogError, "not in this checkout"):
                    cr.migrate_swift_source()

    def test_generate_writes_the_snapshot_only_into_an_existing_swift_tree(self) -> None:
        source = SCRIPT.read_text()
        self.assertIn("    if SWIFT_GENERATED.parent.is_dir():\n        SWIFT_GENERATED.write_text(swift_text)\n", source)
        self.assertEqual(source.count("SWIFT_GENERATED.write_text("), 1)


class MuseGlimmerCandidateIntakeTests(unittest.TestCase):
    """Unsigned Muse-Glimmer 1.5 candidate intake passes all release validators."""

    def test_intake_bundle_matches_release_validators(self) -> None:
        staging = REPO / "catalog" / "intake" / "muse-glimmer-1-5-30b"
        candidate = cr.validate_candidate((staging / "autotune-candidates.json").read_bytes())
        artifacts = cr.validate_artifact_source(
            (staging / "autotune-artifacts-source.json").read_bytes(), candidate
        )
        demand = cr.validate_demand((staging / "demand-rank.json").read_bytes())
        source = cr.validate_rate_card_source((staging / "rate-card-source.json").read_bytes())
        rates = cr.expand_rate_card(source, cr.artifact_rate_classes(artifacts), candidate)
        self.assertEqual(rates, (staging / "rate-card.json").read_bytes())
        cr.validate_release_inputs(candidate, demand, cr.validate_rate_card(rates))

        key = "duckets/muse-glimmer-1.5-30b-mlx-4bit"
        rate_key = "duckets/muse-glimmer-1.5-30b-mlx"
        self.assertEqual(cr.normalize_model_key(key), rate_key)

        row = candidate["rows"][key]
        artifact = artifacts["models"][key]["artifacts"]["mlx-4bit"]
        manifest = json.loads((staging / "artifact-manifest.json").read_text())
        files = manifest["files"]
        self.assertEqual(len(files), 13)
        self.assertEqual(len({item["path"] for item in files}), 13)
        payload = "".join(
            f'{item["path"]}\n{item["size_bytes"]}\n{item["sha256"]}\n'
            for item in sorted(files, key=lambda item: item["path"])
        ).encode()
        digest = hashlib.sha256(payload).hexdigest()
        self.assertEqual(digest, manifest["sha256"])
        self.assertEqual(digest, row["model_sha256"])
        self.assertEqual(digest, artifact["hash"])
        self.assertEqual(digest, "a16afc2d09ab351f16a70ca61d290ce4c165f6e6de7bfe6889ab513a5fecf2b0")
        self.assertEqual(sum(item["size_bytes"] for item in files), manifest["size_bytes"])
        self.assertEqual(manifest["size_bytes"], artifact["size_bytes"])
        self.assertEqual(manifest["size_bytes"], 19542761391)
        self.assertEqual(row["model_id"], manifest["model_id"])
        self.assertEqual(manifest["model_id"], artifact["source_ref"]["repo_id"])
        self.assertEqual(row["model_revision"], manifest["model_revision"])
        self.assertEqual(manifest["model_revision"], artifact["source_ref"]["revision"])
        self.assertEqual(row["min_ram_gb"], artifact["min_ram_gb"])
        self.assertEqual(row["min_ram_gb"], 32)
        self.assertEqual(row["runtime_status"], "candidate")
        self.assertEqual(artifact["allowed_runtime_sources"], ["mlx_cache"])
        self.assertEqual(artifacts["models"][key]["rate_class"], "class-32b")
        self.assertEqual(source["rows"][rate_key], source["classes"]["class-32b"])
        self.assertEqual(demand["rows"][key], {
            "demand_weight": 0, "min_provider_target": 0, "rank": None, "recommendable": False
        })


if __name__ == "__main__":
    unittest.main()
