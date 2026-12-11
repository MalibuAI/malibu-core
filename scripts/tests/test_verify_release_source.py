"""verify-release-source.sh: main releases and backport sources."""

from __future__ import annotations

import os
import shutil
import subprocess
import tempfile
import unittest
from pathlib import Path

SCRIPTS = Path(__file__).resolve().parents[1]


def git(cwd: Path, *args: str) -> str:
    env = {
        **os.environ,
        "GIT_AUTHOR_NAME": "t",
        "GIT_AUTHOR_EMAIL": "t@example.invalid",
        "GIT_COMMITTER_NAME": "t",
        "GIT_COMMITTER_EMAIL": "t@example.invalid",
    }
    return subprocess.run(["git", *args], cwd=cwd, check=True, capture_output=True, text=True, env=env).stdout.strip()


class VerifyReleaseSourceTest(unittest.TestCase):
    def setUp(self) -> None:
        self.tmp = Path(tempfile.mkdtemp())
        self.addCleanup(shutil.rmtree, self.tmp, True)
        self.remote = self.tmp / "remote.git"
        self.work = self.tmp / "work"
        git(self.tmp, "init", "-q", "--bare", "-b", "main", str(self.remote))
        git(self.tmp, "init", "-q", "-b", "main", str(self.work))
        git(self.work, "remote", "add", "origin", str(self.remote))
        scripts = self.work / "scripts"
        scripts.mkdir()
        for name in ("verify-release-source.sh", "verify-release-tag-target.sh"):
            (scripts / name).write_text((SCRIPTS / name).read_text())
        self.commit("pre.txt", "before base\n", "pre-base")
        self.pre_base = git(self.work, "rev-parse", "HEAD")
        git(self.work, "revert", "--no-edit", self.pre_base)
        self.commit("a.txt", "base\n", "base")
        self.base = git(self.work, "rev-parse", "HEAD")
        git(self.work, "tag", "-a", "v1.0.0", "-m", "v1.0.0")
        self.commit("b.txt", "unrelated\n", "unrelated main work")
        self.commit("c.txt", "fix\n", "the fix")
        self.fix = git(self.work, "rev-parse", "HEAD")
        git(self.work, "push", "-q", "origin", "main", "v1.0.0")

    def commit(self, name: str, text: str, message: str) -> None:
        (self.work / name).write_text(text)
        git(self.work, "add", name)
        git(self.work, "commit", "-q", "-m", message)

    def backport(self, *picks: str) -> str:
        git(self.work, "checkout", "-q", "-b", "release/v1.0.1", self.base)
        for pick in picks:
            git(self.work, "cherry-pick", pick)
        head = git(self.work, "rev-parse", "HEAD")
        git(self.work, "tag", "-a", "v1.0.1", "-m", "v1.0.1")
        git(self.work, "push", "-q", "origin", "v1.0.1")
        return head

    def run_script(
        self,
        commit: str,
        source: str | None,
        *,
        sha: str | None = None,
        checkout: str | None = None,
        extra_args: tuple[str, ...] = (),
    ) -> subprocess.CompletedProcess[str]:
        git(self.work, "checkout", "-q", "--detach", checkout or commit)
        env = {
            **os.environ,
            "GITHUB_EVENT_NAME": "workflow_dispatch",
            "GITHUB_REF": "refs/heads/main",
            "GITHUB_SHA": sha or git(self.work, "rev-parse", "origin/main"),
        }
        if source is not None:
            env["RELEASE_SOURCE_COMMIT"] = source
        return subprocess.run(
            ["bash", "scripts/verify-release-source.sh", "v1.0.1", commit, "origin", "--require-existing", *extra_args],
            cwd=self.work,
            capture_output=True,
            text=True,
            env=env,
        )

    def test_backport_of_a_main_commit_onto_a_release_tag_passes(self) -> None:
        head = self.backport(self.fix)
        result = self.run_script(head, head)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn("backport", result.stdout)

    def test_backport_with_a_commit_not_on_main_fails(self) -> None:
        git(self.work, "checkout", "-q", "-b", "release/v1.0.1", self.base)
        self.commit("evil.txt", "not reviewed\n", "not on main")
        head = git(self.work, "rev-parse", "HEAD")
        git(self.work, "tag", "-a", "v1.0.1", "-m", "v1.0.1")
        git(self.work, "push", "-q", "origin", "v1.0.1")
        result = self.run_script(head, head)
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("does not match any commit on origin/main", result.stderr)

    def test_backport_must_start_from_a_release_tag(self) -> None:
        git(self.work, "checkout", "-q", "-b", "release/v1.0.1", self.fix)
        self.commit("d.txt", "x\n", "on top of untagged main")
        head = git(self.work, "rev-parse", "HEAD")
        git(self.work, "tag", "-a", "v1.0.1", "-m", "v1.0.1")
        git(self.work, "push", "-q", "origin", "v1.0.1")
        result = self.run_script(head, head)
        self.assertNotEqual(result.returncode, 0)

    def test_source_must_be_the_checked_out_commit(self) -> None:
        head = self.backport(self.fix)
        result = self.run_script(head, self.fix)
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("not the requested source commit", result.stderr)

    def test_main_release_still_requires_the_dispatched_sha(self) -> None:
        tip = git(self.work, "rev-parse", "origin/main")
        git(self.work, "tag", "-a", "v1.0.1", "-m", "v1.0.1", tip)
        git(self.work, "push", "-q", "origin", "v1.0.1")
        self.assertEqual(self.run_script(tip, None).returncode, 0)
        result = self.run_script(tip, None, sha=self.base)
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("GITHUB_SHA does not match", result.stderr)

    def test_dispatch_must_select_main(self) -> None:
        head = self.backport(self.fix)
        git(self.work, "checkout", "-q", "--detach", head)
        env = {**os.environ, "GITHUB_EVENT_NAME": "workflow_dispatch", "GITHUB_REF": "refs/heads/release/v1.0.1",
               "GITHUB_SHA": head, "RELEASE_SOURCE_COMMIT": head}
        result = subprocess.run(["bash", "scripts/verify-release-source.sh", "v1.0.1", head, "origin", "--require-existing"],
                                cwd=self.work, capture_output=True, text=True, env=env)
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("must select refs/heads/main", result.stderr)

    def test_pre_checkout_verifies_backport_from_trusted_main_head(self) -> None:
        head = self.backport(self.fix)
        main_tip = git(self.work, "rev-parse", "origin/main")
        result = self.run_script(head, head, sha=main_tip, checkout=main_tip, extra_args=("--pre-checkout",))
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn("backport", result.stdout)

    def test_pre_checkout_rejected_without_source_commit(self) -> None:
        main_tip = git(self.work, "rev-parse", "origin/main")
        git(self.work, "tag", "-a", "v1.0.1", "-m", "v1.0.1", main_tip)
        git(self.work, "push", "-q", "origin", "v1.0.1")
        result = self.run_script(main_tip, None, sha=main_tip, checkout=main_tip, extra_args=("--pre-checkout",))
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("--pre-checkout is only valid", result.stderr)

    def test_backport_base_tag_not_on_main_fails(self) -> None:
        git(self.work, "checkout", "-q", "-b", "forged-base", self.base)
        self.commit("forged.txt", "unreviewed\n", "unreviewed base")
        git(self.work, "tag", "-a", "v0.9.9", "-m", "v0.9.9")
        git(self.work, "push", "-q", "origin", "v0.9.9")
        git(self.work, "cherry-pick", self.fix)
        head = git(self.work, "rev-parse", "HEAD")
        git(self.work, "tag", "-a", "v1.0.1", "-m", "v1.0.1")
        git(self.work, "push", "-q", "origin", "v1.0.1")
        result = self.run_script(head, head)
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("does not match any commit on origin/main since", result.stderr)

    def test_stacked_backport_onto_earlier_backport_tag_passes(self) -> None:
        first = self.backport(self.fix)
        git(self.work, "checkout", "-q", "main")
        self.commit("d.txt", "second fix\n", "second fix")
        second_fix = git(self.work, "rev-parse", "HEAD")
        git(self.work, "push", "-q", "origin", "main")
        git(self.work, "checkout", "-q", "-b", "release/v1.0.2", first)
        git(self.work, "cherry-pick", second_fix)
        head = git(self.work, "rev-parse", "HEAD")
        git(self.work, "tag", "-a", "v1.0.2", "-m", "v1.0.2")
        git(self.work, "push", "-q", "origin", "v1.0.2")
        git(self.work, "checkout", "-q", "--detach", head)
        env = {
            **os.environ,
            "GITHUB_EVENT_NAME": "workflow_dispatch",
            "GITHUB_REF": "refs/heads/main",
            "GITHUB_SHA": git(self.work, "rev-parse", "origin/main"),
            "RELEASE_SOURCE_COMMIT": head,
        }
        result = subprocess.run(
            ["bash", "scripts/verify-release-source.sh", "v1.0.2", head, "origin", "--require-existing"],
            cwd=self.work,
            capture_output=True,
            text=True,
            env=env,
        )
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn("2 commits from main", result.stdout)

    def test_backport_cannot_replay_commit_before_base_tag(self) -> None:
        head = self.backport(self.pre_base)
        result = self.run_script(head, head)
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("does not match any commit on origin/main since", result.stderr)

    def test_backport_source_cannot_be_existing_release_tag_itself(self) -> None:
        git(self.work, "tag", "-a", "v1.0.1", "-m", "v1.0.1", self.base)
        git(self.work, "push", "-q", "origin", "v1.0.1")
        result = self.run_script(self.base, self.base)
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("itself a release tag commit", result.stderr)

    def test_backport_rejects_merge_commit(self) -> None:
        git(self.work, "checkout", "-q", "-b", "release/v1.0.1", self.base)
        git(self.work, "merge", "-q", "--no-ff", self.fix, "-m", "merge fix")
        head = git(self.work, "rev-parse", "HEAD")
        git(self.work, "tag", "-a", "v1.0.1", "-m", "v1.0.1")
        git(self.work, "push", "-q", "origin", "v1.0.1")
        result = self.run_script(head, head)
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("not a single-parent commit", result.stderr)


if __name__ == "__main__":
    unittest.main()
