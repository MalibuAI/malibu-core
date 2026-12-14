"""Tests for fail-closed PR classifier scripts/ci/classify_pr_changes.py."""

from __future__ import annotations

import os
from pathlib import Path
import re
import subprocess
import sys
from tempfile import TemporaryDirectory
import unittest

REPO_ROOT = Path(__file__).resolve().parents[2]
sys.path.insert(0, str(REPO_ROOT / "scripts" / "ci"))
sys.path.insert(0, str(REPO_ROOT / "scripts"))

import check_tee_compose  # type: ignore  # noqa: E402
import classify_pr_changes as clf  # type: ignore  # noqa: E402

SAMPLE_COMPOSE = """name: malibu-tee-prod
x-malibu-pin-state: pinned
services:
  gateway:
    # image-source-commit: {src}
    # image-inputs-id: {inp}
    image: &gateway_image ghcr.io/malibuai/malibu-core-gateway@sha256:{gw}
  tee-router:
    # image-source-commit: {src}
    # image-inputs-id: {inp}
    image: ghcr.io/malibuai/malibu-core-tee-router@sha256:{tr}
    environment:
      TEE_ROUTER_BINARY_ZDR_PROOF_SHA256: {proof}
"""


def _git(repo: Path, *args: str) -> str:
    r = subprocess.run(["git", "--no-replace-objects", *args], cwd=repo, check=True, capture_output=True, text=True)
    return r.stdout.strip()


def _init_repo(tmp: str, staging: str, prod: str) -> tuple[Path, str]:
    repo = Path(tmp)
    _git(repo, "init", "-q")
    _git(repo, "config", "user.name", "Test")
    _git(repo, "config", "user.email", "test@example.invalid")
    (repo / "deploy" / "tee").mkdir(parents=True)
    (repo / "deploy" / "tee" / "docker-compose.staging.yaml").write_text(staging, encoding="utf-8")
    (repo / "deploy" / "tee" / "docker-compose.prod.yaml").write_text(prod, encoding="utf-8")
    (repo / "README.md").write_text("base\n", encoding="utf-8")
    _git(repo, "add", "-A")
    _git(repo, "commit", "-qm", "base")
    return repo, _git(repo, "rev-parse", "HEAD")


BASE_PINS = {
    "src": "a" * 40,
    "inp": "b" * 64,
    "gw": "c" * 64,
    "tr": "d" * 64,
    "proof": "e" * 64,
}
NEW_PINS = {
    "src": "1" * 40,
    "inp": "2" * 64,
    "gw": "3" * 64,
    "tr": "4" * 64,
    "proof": "5" * 64,
}


class TestClassifyPrChanges(unittest.TestCase):
    def test_pin_patterns_match_check_tee_compose(self) -> None:
        self.assertEqual(
            [(p.pattern, p.flags, c) for p, c in clf.PIN_PATTERNS],
            [(p.pattern, p.flags, c) for p, c in check_tee_compose.PIN_PATTERNS],
        )

    def test_accepts_staging_prod_or_both_pin_updates(self) -> None:
        base_txt = SAMPLE_COMPOSE.format(**BASE_PINS)
        new_txt = SAMPLE_COMPOSE.format(**NEW_PINS).replace("x-malibu-pin-state: pinned", "x-malibu-pin-state: unpinned")
        for case in ("staging", "prod", "both"):
            with self.subTest(case), TemporaryDirectory() as tmp:
                repo, base = _init_repo(tmp, base_txt, base_txt)
                if case in ("staging", "both"):
                    (repo / "deploy/tee/docker-compose.staging.yaml").write_text(new_txt, encoding="utf-8")
                if case in ("prod", "both"):
                    (repo / "deploy/tee/docker-compose.prod.yaml").write_text(new_txt, encoding="utf-8")
                _git(repo, "commit", "-qam", "repin")
                self.assertTrue(clf.is_pin_only_change(repo, base, "HEAD"))

    def test_rejects_comment_whitespace_template_and_other_file_edits(self) -> None:
        base_txt = SAMPLE_COMPOSE.format(**BASE_PINS)
        valid_new = SAMPLE_COMPOSE.format(**NEW_PINS)

        cases = {
            "extra_file": lambda r: (
                (r / "deploy/tee/docker-compose.prod.yaml").write_text(valid_new, encoding="utf-8"),
                (r / "README.md").write_text("tamper\n", encoding="utf-8"),
            ),
            "comment_edit": lambda r: (
                (r / "deploy/tee/docker-compose.prod.yaml").write_text(valid_new + "# extra comment\n", encoding="utf-8"),
            ),
            "trailing_space": lambda r: (
                (r / "deploy/tee/docker-compose.prod.yaml").write_text(valid_new.replace("services:", "services: "), encoding="utf-8"),
            ),
            "env_edit": lambda r: (
                (r / "deploy/tee/docker-compose.prod.yaml").write_text(
                    valid_new.replace("    environment:\n", "    environment:\n      EVIL: 1\n"),
                    encoding="utf-8",
                ),
            ),
            "crlf": lambda r: (
                (r / "deploy/tee/docker-compose.prod.yaml").write_bytes(valid_new.replace("\n", "\r\n").encode("ascii")),
            ),
            "non_ascii": lambda r: (
                (r / "deploy/tee/docker-compose.prod.yaml").write_bytes(valid_new.encode("ascii") + b"# \xc3\xa9\n"),
            ),
            "mode_change": lambda r: (
                (r / "deploy/tee/docker-compose.prod.yaml").write_text(valid_new, encoding="utf-8"),
                os.chmod(r / "deploy/tee/docker-compose.prod.yaml", 0o755),
            ),
            "symlink": lambda r: (
                (r / "deploy/tee/docker-compose.prod.yaml").unlink(),
                (r / "deploy/tee/docker-compose.prod.yaml").symlink_to("docker-compose.staging.yaml"),
            ),
            "pattern_count_mismatch": lambda r: (
                (r / "deploy/tee/docker-compose.prod.yaml").write_text(
                    valid_new.replace(f"TEE_ROUTER_BINARY_ZDR_PROOF_SHA256: {NEW_PINS['proof']}\n", ""),
                    encoding="utf-8",
                ),
            ),
        }

        for name, mutate in cases.items():
            with self.subTest(name), TemporaryDirectory() as tmp:
                repo, base = _init_repo(tmp, base_txt, base_txt)
                mutate(repo)
                _git(repo, "add", "-A")
                _git(repo, "commit", "-qm", name)
                self.assertFalse(clf.is_pin_only_change(repo, base, "HEAD"), f"{name} must fail closed")

    def test_rejects_empty_diff_and_invalid_base(self) -> None:
        base_txt = SAMPLE_COMPOSE.format(**BASE_PINS)
        with TemporaryDirectory() as tmp:
            repo, base = _init_repo(tmp, base_txt, base_txt)
            self.assertFalse(clf.is_pin_only_change(repo, base, "HEAD"))
            self.assertFalse(clf.is_pin_only_change(repo, "0" * 40, "HEAD"))
            self.assertFalse(clf.is_pin_only_change(repo, "nonexistent-sha", "HEAD"))


if __name__ == "__main__":
    unittest.main()
