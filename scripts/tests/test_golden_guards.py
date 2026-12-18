"""Self-tests proving every golden-path guard (ADR-001..004) catches real violations."""

from __future__ import annotations

import json
import shutil
import subprocess
import tempfile
import unittest
from pathlib import Path

REPO_ROOT = Path(__file__).resolve().parents[2]


class TestGoldenGuards(unittest.TestCase):
    def test_repo_passes_lint_guards(self) -> None:
        res = subprocess.run(
            ["python3", "scripts/golden/lint_guards.py"],
            cwd=str(REPO_ROOT),
            capture_output=True,
            text=True,
        )
        self.assertEqual(res.returncode, 0, msg=res.stdout + res.stderr)

    def test_repo_passes_formal_specs_and_broken_configs(self) -> None:
        res = subprocess.run(
            ["python3", "scripts/golden/verify_specs.py"],
            cwd=str(REPO_ROOT),
            capture_output=True,
            text=True,
        )
        self.assertEqual(res.returncode, 0, msg=res.stdout + res.stderr)

    def test_drift_lock_blocks_code_change_without_spec_update(self) -> None:
        res = subprocess.run(
            [
                "python3",
                "scripts/golden/check_drift_lock.py",
                "--changed-files",
                "coordinator/internal/payout/eip55.go",
            ],
            cwd=str(REPO_ROOT),
            capture_output=True,
            text=True,
        )
        self.assertNotEqual(res.returncode, 0, msg="drift lock must block modeled code edit without spec update")
        self.assertIn("provider-payouts", res.stderr)
        self.assertIn("Fix (ADR-003):", res.stderr)

    def test_drift_lock_passes_when_spec_updated_together(self) -> None:
        res = subprocess.run(
            [
                "python3",
                "scripts/golden/check_drift_lock.py",
                "--changed-files",
                "coordinator/internal/payout/eip55.go",
                "golden/specs/provider-payouts.spec.json",
            ],
            cwd=str(REPO_ROOT),
            capture_output=True,
            text=True,
        )
        self.assertEqual(res.returncode, 0, msg=res.stdout + res.stderr)

    def test_selective_runner_fast_skips_unrelated_changes(self) -> None:
        res = subprocess.run(
            [
                "python3",
                "scripts/golden/run_affected.py",
                "--dry-run",
                "--changed-files",
                "README.md",
            ],
            cwd=str(REPO_ROOT),
            capture_output=True,
            text=True,
        )
        self.assertEqual(res.returncode, 0, msg=res.stdout + res.stderr)
        self.assertIn("fast skip", res.stdout)

    def _affected(self, *args: str) -> subprocess.CompletedProcess:
        return subprocess.run(
            ["python3", "scripts/golden/run_affected.py", "--dry-run", *args],
            cwd=str(REPO_ROOT),
            capture_output=True,
            text=True,
        )

    def test_external_repo_files_select_mapped_paths_only(self) -> None:
        res = self._affected(
            "--repo", "malibu-apple", "--changed-files",
            "phase3-binary/Sources/macprovider-cli/ProbedCapabilities.swift",
        )
        self.assertEqual(res.returncode, 0, msg=res.stdout + res.stderr)
        self.assertIn("selective via malibu-apple (inference-loop)", res.stdout)

    def test_external_repo_core_named_files_do_not_force_all(self) -> None:
        # A malibu-apple file that shares a name with a core guard file maps only
        # through external_owner_files, never through core/guard patterns.
        res = self._affected("--repo", "malibu-apple", "--changed-files", "Makefile", "README.md")
        self.assertEqual(res.returncode, 0, msg=res.stdout + res.stderr)
        self.assertIn("fast skip", res.stdout)

    def test_external_repo_fails_closed_when_unknown_or_without_input(self) -> None:
        unknown = self._affected("--repo", "not-a-repo", "--changed-files", "x.swift")
        self.assertNotEqual(unknown.returncode, 0)
        no_input = self._affected("--repo", "malibu-apple")
        self.assertNotEqual(no_input.returncode, 0)
        bad_root = self._affected("--repo", "malibu-apple", "--repo-root", "/nonexistent-golden-root")
        self.assertNotEqual(bad_root.returncode, 0)

    def test_external_repo_root_missing_mapped_file_fails_closed(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            res = self._affected("--repo", "malibu-apple", "--repo-root", tmp)
        self.assertNotEqual(res.returncode, 0)
        self.assertIn("renamed or removed", res.stderr)

    def test_repo_root_cannot_skip_core_guards(self) -> None:
        core_as_external = self._affected("--repo", "malibu-apple", "--repo-root", str(REPO_ROOT))
        self.assertNotEqual(core_as_external.returncode, 0)
        with tempfile.TemporaryDirectory() as tmp:
            fake_core = Path(tmp) / "core-clone"
            (fake_core / "golden").mkdir(parents=True)
            (fake_core / "golden" / "registry.json").write_text("{}", encoding="utf-8")
            clone_as_external = self._affected("--repo", "malibu-apple", "--repo-root", str(fake_core))
            self.assertNotEqual(clone_as_external.returncode, 0)
            no_repo = self._affected("--repo-root", tmp)
        self.assertNotEqual(no_repo.returncode, 0)
        empty = self._affected("--repo", "malibu-apple", "--changed-files")
        self.assertNotEqual(empty.returncode, 0)

    def test_git_diff_errors_fail_closed(self) -> None:
        for script in ("scripts/golden/check_drift_lock.py", "scripts/golden/run_affected.py"):
            res = subprocess.run(
                ["python3", script, "--base", "deadbeefdeadbeef", "--head", "HEAD"],
                cwd=str(REPO_ROOT),
                capture_output=True,
                text=True,
            )
            self.assertNotEqual(res.returncode, 0, msg=f"{script} must fail closed on invalid git SHA")

    def test_verify_specs_rejects_unknown_path_id(self) -> None:
        res = subprocess.run(
            ["python3", "scripts/golden/verify_specs.py", "--path-id", "does-not-exist"],
            cwd=str(REPO_ROOT),
            capture_output=True,
            text=True,
        )
        self.assertNotEqual(res.returncode, 0, msg="verify_specs must reject unknown --path-id")

    def test_verify_specs_bounds_spec_max_states(self) -> None:
        import sys

        sys.path.insert(0, str(REPO_ROOT / "scripts" / "golden"))
        try:
            import verify_specs
        finally:
            sys.path.pop(0)
        tiny = {
            "variables": {"x": [0, 1, 2]},
            "initial": {"x": 0},
            "actions": [{"name": "Inc", "guard": "x < 2", "updates": {"x": "x + 1"}}],
            "invariants": [],
            "terminal_states": ["x == 2"],
        }
        self.assertEqual(verify_specs.spec_max_states(tiny), verify_specs.DEFAULT_MAX_STATES)
        self.assertTrue(verify_specs.check_spec(tiny)["ok"])
        capped = dict(tiny, max_states=2)
        self.assertEqual(verify_specs.check_spec(capped).get("violation"), "state_space_limit")
        for bad in (0, -1, True, "120000", verify_specs.MAX_STATES_CEILING + 1):
            with self.assertRaises(verify_specs.SafeExprError, msg=f"max_states={bad!r} must be refused"):
                verify_specs.spec_max_states(dict(tiny, max_states=bad))

    def test_verify_specs_checks_each_additional_defect(self) -> None:
        import sys

        sys.path.insert(0, str(REPO_ROOT / "scripts" / "golden"))
        try:
            import verify_specs
        finally:
            sys.path.pop(0)
        base = {
            "variables": {"x": [0, 1, 2], "y": [0, 1, 2]},
            "initial": {"x": 0, "y": 0},
            "actions": [
                {"name": "IncX", "guard": "x < 1", "updates": {"x": "x + 1"}},
                {"name": "IncY", "guard": "y < 1", "updates": {"y": "y + 1"}},
            ],
            "invariants": [{"name": "XBound", "expr": "x <= 1"}, {"name": "YBound", "expr": "y <= 1"}],
            "terminal_states": ["x == 1 and y == 1"],
        }
        self.assertTrue(verify_specs.check_spec(base)["ok"])
        broken = {
            "expected_violation": "XBound",
            "override_actions": [{"name": "IncX", "guard": "x < 2", "updates": {"x": "x + 1"}}],
            "additional_defects": [
                {
                    "expected_violation": "YBound",
                    "override_actions": [{"name": "IncY", "guard": "y < 2", "updates": {"y": "y + 1"}}],
                }
            ],
        }
        defects = verify_specs.broken_defects(broken)
        self.assertEqual([label for label, _ in defects], ["primary", "additional_defects[0]"])
        # Each defect is applied alone: the additional one fails YBound, not XBound.
        violations = [verify_specs.check_spec(verify_specs.apply_broken_overlay(base, d)).get("violation") for _, d in defects]
        self.assertEqual(violations, ["XBound", "YBound"])
        for bad in ({"additional_defects": {}}, {"additional_defects": [{"additional_defects": []}]}):
            with self.assertRaises(verify_specs.SafeExprError):
                verify_specs.broken_defects(bad)

    def test_lint_catches_duplicate_helper_disable_comment_and_skipped_test(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            # Minimal replica of protected files
            for rel in (
                "golden/registry.json",
                "golden/drift-lock.json",
                ".github/workflows/ci.yml",
                "coordinator/.golangci.yml",
                "Makefile",
                "scripts/ci/classify_pr_changes.py",
                "scripts/tests/test_classify_pr_changes.py",
                "scripts/golden/verify_specs.py",
                "scripts/golden/check_drift_lock.py",
                "scripts/golden/lint_guards.py",
                "scripts/golden/run_affected.py",
                "docs/adrs/ADR-001-one-canonical-path.md",
                "docs/adrs/ADR-002-one-owner-per-concept.md",
                "docs/adrs/ADR-003-golden-paths-require-proof.md",
                "docs/adrs/ADR-004-unbypassable-guards.md",
            ):
                src = REPO_ROOT / rel
                dst = root / rel
                dst.parent.mkdir(parents=True, exist_ok=True)
                shutil.copy2(src, dst)

            for p in (REPO_ROOT / "golden" / "specs").glob("*.json"):
                dst = root / "golden" / "specs" / p.name
                dst.parent.mkdir(parents=True, exist_ok=True)
                shutil.copy2(p, dst)

            # Create stub owner files and golden test files
            reg = json.loads((root / "golden" / "registry.json").read_text(encoding="utf-8"))
            for path_entry in reg["paths"]:
                for owner in path_entry["owner_files"]:
                    dst = root / owner
                    dst.parent.mkdir(parents=True, exist_ok=True)
                    dst.write_text("package stub\n", encoding="utf-8")

            from scripts.golden import lint_guards

            for tf in lint_guards.collect_golden_test_files(reg):
                dst = root / tf
                dst.parent.mkdir(parents=True, exist_ok=True)
                dst.write_text("package stub\n", encoding="utf-8")

            # Clean replica must pass
            self.assertEqual(lint_guards.check_repo(root), [])

            # 1. Inject banned duplicate helper (ADR-002)
            dup_file = root / "coordinator/internal/payout/addresses.go"
            dup_file.write_text("package payout\nfunc bearerFromHeader(h string) string { return h }\n", encoding="utf-8")
            findings = lint_guards.check_repo(root)
            self.assertTrue(any("bearerFromHeader" in f and "ADR-002" in f for f in findings), findings)

            # 2. Inject line and block lint-disable comments (ADR-004)
            dup_file.write_text("package payout\n/* " + "no" + "lint:all */\n", encoding="utf-8")
            findings = lint_guards.check_repo(root)
            self.assertTrue(any("nolint-block" in f and "ADR-004" in f and "Fix:" in f for f in findings), findings)
            dup_file.write_text("package payout\n", encoding="utf-8")

            # 3. Inject t.Skip in golden E2E test (ADR-004)
            e2e = root / "test/integration/golden_paths_e2e_test.go"
            e2e.write_text("package integration\nfunc TestX(t *testing.T) { t." + "Skip(\"nope\") }\n", encoding="utf-8")
            findings = lint_guards.check_repo(root)
            self.assertTrue(any("go-t-skip" in f and "ADR-004" in f for f in findings), findings)
            e2e.write_text("package integration\n", encoding="utf-8")

            # 4. Inject multi-line sensitive body logging in tee-router (ADR-004 / Confined ZDR)
            tee_main = root / "gateway/cmd/tee-router/main.go"
            tee_main.write_text('package main\nfunc leak(plainBody []byte) {\n\tslog.Info("debug",\n\t\t"body", string(plainBody),\n\t)\n}\n', encoding="utf-8")
            findings = lint_guards.check_repo(root)
            self.assertTrue(any("ADR-004/ZDR" in f for f in findings), findings)

            # 5. Known bypass shapes from the EHBP audit must each be caught.
            bypasses = [
                'fmt.Fprintf(os.Stderr, "req=%s\\n", plainBody)',
                "os.Stderr.Write(plainBody)",
                "println(string(plainBody))",
                'log.Panicf("x %s", plainBody)',
                'lg := tr.logger; lg.Info("x", "b", string(plainBody))',
                'tr.logger.Info("auth", "h", r.Header.Get("authorization"))',
                'tr.logger.Info("a2", "h", r.Header["Authorization"])',
                'tr.logger.Info("hdrs", "h", r.Header)',
            ]
            for snippet in bypasses:
                tee_main.write_text("package main\nfunc leak() {\n\t" + snippet + "\n}\n", encoding="utf-8")
                findings = lint_guards.check_repo(root)
                self.assertTrue(any("ADR-004/ZDR" in f for f in findings), (snippet, findings))
            # The slog.Logger type name alone is not a log call.
            tee_main.write_text("package main\nvar plainBody []byte\ntype x struct{ l *slog.Logger }\n", encoding="utf-8")
            self.assertFalse(any("ADR-004/ZDR" in f for f in lint_guards.check_repo(root)))

            # 6. Write-mode file opens in the enclave path are rejected (#43).
            write_opens = [
                "f, _ := os.OpenFile(p, os.O_CREATE|os.O_WRONLY, 0o600)",
                "f, _ := os.OpenFile(p,\n\t\tos.O_RDWR, 0)",
                "f, _ := os.Create(p)",
                "fd, _ := syscall.Open(p, 0, 0)",
                "syscall.Syscall(syscall.SYS_OPENAT, 0, 0, 0)",
            ]
            for snippet in write_opens:
                tee_main.write_text("package main\nfunc persist(p string) {\n\t" + snippet + "\n}\n", encoding="utf-8")
                findings = lint_guards.check_repo(root)
                self.assertTrue(any("write-mode file open" in f for f in findings), (snippet, findings))
            # Read-only opens stay allowed.
            tee_main.write_text("package main\nfunc read(p string) {\n\tf, _ := os.Open(p)\n\t_ = f\n}\n", encoding="utf-8")
            self.assertFalse(any("write-mode file open" in f for f in lint_guards.check_repo(root)))


if __name__ == "__main__":
    unittest.main()
