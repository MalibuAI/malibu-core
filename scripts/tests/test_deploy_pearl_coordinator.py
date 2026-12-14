import json
import pathlib
import subprocess
import tempfile
import unittest


REPO_ROOT = pathlib.Path(__file__).resolve().parents[2]
SCHEMA_CHECK = REPO_ROOT / "scripts" / "ops" / "coordinator_schema_check.py"
DEPLOY_SCRIPT = REPO_ROOT / "scripts" / "ops" / "deploy-pearl-coordinator.sh"


def _git(repo: pathlib.Path, *args: str) -> str:
    return subprocess.run(
        ["git", "-C", str(repo), *args],
        check=True,
        capture_output=True,
        text=True,
    ).stdout.strip()


def _init_repo_with_commit(tmp_path: pathlib.Path, files: dict[str, str]) -> tuple[pathlib.Path, str]:
    repo = tmp_path / "repo"
    repo.mkdir()
    _git(repo, "init")
    _git(repo, "config", "user.email", "test@example.com")
    _git(repo, "config", "user.name", "Test")
    for rel, content in files.items():
        path = repo / rel
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_text(content, encoding="utf-8")
    _git(repo, "add", ".")
    _git(repo, "commit", "-m", "base")
    return repo, _git(repo, "rev-parse", "HEAD")


def _commit_files(repo: pathlib.Path, files: dict[str, str], msg: str = "next") -> str:
    for rel, content in files.items():
        path = repo / rel
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_text(content, encoding="utf-8")
    _git(repo, "add", ".")
    _git(repo, "commit", "--allow-empty", "-m", msg)
    return _git(repo, "rev-parse", "HEAD")


class CoordinatorSchemaCheckTest(unittest.TestCase):
    BASE_GO = '''package store

func Migrate(db any) {
	_ = `CREATE TABLE IF NOT EXISTS accounts (
		id TEXT PRIMARY KEY,
		balance INTEGER NOT NULL DEFAULT 0
	)`
}
'''

    def _run_check(self, repo: pathlib.Path, from_ref: str, to_ref: str) -> tuple[int, dict]:
        proc = subprocess.run(
            [
                "python3",
                str(SCHEMA_CHECK),
                "--repo",
                str(repo),
                "--from",
                from_ref,
                "--to",
                to_ref,
                "--json",
            ],
            capture_output=True,
            text=True,
            check=False,
        )
        return proc.returncode, json.loads(proc.stdout)

    def test_unchanged_schema(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            repo, base = _init_repo_with_commit(
                pathlib.Path(tmp),
                {"coordinator/internal/store/store.go": self.BASE_GO},
            )
            nxt = _commit_files(
                repo,
                {"coordinator/internal/handler/ping.go": "package handler\nconst Ok = \"pong\"\n"},
            )
            ec, out = self._run_check(repo, base, nxt)
            self.assertEqual(ec, 0)
            self.assertEqual(out["classification"], "unchanged")

    def test_ignores_stats_postgres_and_tests(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            repo, base = _init_repo_with_commit(
                pathlib.Path(tmp),
                {"coordinator/internal/store/store.go": self.BASE_GO},
            )
            nxt = _commit_files(
                repo,
                {
                    "coordinator/internal/stats/pg.go": 'package stats\nconst Q = "DROP TABLE old_pg"\n',
                    "coordinator/internal/store/store_test.go": 'package store\nconst T = "DROP TABLE accounts"\n',
                },
            )
            ec, out = self._run_check(repo, base, nxt)
            self.assertEqual(ec, 0)
            self.assertEqual(out["classification"], "unchanged")

    def test_additive_table_index_and_nullable_or_defaulted_column(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            repo, base = _init_repo_with_commit(
                pathlib.Path(tmp),
                {"coordinator/internal/store/store.go": self.BASE_GO},
            )
            updated = self.BASE_GO + '''
func MigrateV2(db any) {
	_ = `CREATE TABLE IF NOT EXISTS seller_offers (
		id TEXT PRIMARY KEY,
		note TEXT NOT NULL DEFAULT ''
	);
	CREATE INDEX IF NOT EXISTS idx_seller_offers_note ON seller_offers(note);
	ALTER TABLE accounts ADD COLUMN label TEXT DEFAULT '';
	ALTER TABLE accounts ADD COLUMN optional_tag TEXT;`
}
'''
            nxt = _commit_files(repo, {"coordinator/internal/store/store.go": updated})
            ec, out = self._run_check(repo, base, nxt)
            self.assertEqual(ec, 0, msg=out)
            self.assertEqual(out["classification"], "additive")

    def test_non_additive_cases_rejected(self) -> None:
        cases = [
            ("drop_table", self.BASE_GO + '\nfunc Bad() { _ = "DROP TABLE accounts" }\n'),
            ("drop_column", self.BASE_GO + '\nfunc Bad() { _ = "ALTER TABLE accounts DROP COLUMN balance" }\n'),
            ("rename_table", self.BASE_GO + '\nfunc Bad() { _ = "ALTER TABLE accounts RENAME TO accounts_v2" }\n'),
            ("unique_index", self.BASE_GO + '\nfunc Bad() { _ = "CREATE UNIQUE INDEX IF NOT EXISTS uidx_bal ON accounts(balance)" }\n'),
            ("notnull_no_default", self.BASE_GO + '\nfunc Bad() { _ = "ALTER TABLE accounts ADD COLUMN tier TEXT NOT NULL" }\n'),
            ("pk_add_column", self.BASE_GO + '\nfunc Bad() { _ = "ALTER TABLE accounts ADD COLUMN k TEXT PRIMARY KEY" }\n'),
            ("fk_to_existing", self.BASE_GO + '\nfunc Bad() { _ = "CREATE TABLE IF NOT EXISTS child (aid TEXT REFERENCES accounts(id))" }\n'),
            ("missing_if_not_exists", self.BASE_GO + '\nfunc Bad() { _ = "CREATE TABLE fresh_tbl (id TEXT PRIMARY KEY)" }\n'),
            (
                "modified_existing_create",
                self.BASE_GO.replace("balance INTEGER NOT NULL DEFAULT 0", "balance INTEGER NOT NULL DEFAULT 0, tier TEXT"),
            ),
            ("writable_schema", self.BASE_GO + '\nfunc Bad() { _ = "PRAGMA writable_schema = 1" }\n'),
        ]
        for label, body in cases:
            with self.subTest(case=label):
                with tempfile.TemporaryDirectory() as tmp:
                    repo, base = _init_repo_with_commit(
                        pathlib.Path(tmp),
                        {"coordinator/internal/store/store.go": self.BASE_GO},
                    )
                    nxt = _commit_files(repo, {"coordinator/internal/store/store.go": body})
                    ec, out = self._run_check(repo, base, nxt)
                    self.assertEqual(ec, 1, msg=f"{label}: {out}")
                    self.assertEqual(out["classification"], "non_additive", msg=f"{label}: {out}")

    def test_unknown_git_ref_exits_2(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            repo, base = _init_repo_with_commit(
                pathlib.Path(tmp),
                {"coordinator/internal/store/store.go": self.BASE_GO},
            )
            ec, out = self._run_check(repo, "v999.0.0-missing", base)
            self.assertEqual(ec, 2)
            self.assertEqual(out["classification"], "unknown")


class DeployPearlCoordinatorScriptTest(unittest.TestCase):
    def test_bash_syntax_and_no_live_sqlite_backup(self) -> None:
        proc = subprocess.run(
            ["bash", "-n", str(DEPLOY_SCRIPT)],
            capture_output=True,
            text=True,
            check=False,
        )
        self.assertEqual(proc.returncode, 0, msg=proc.stderr)
        body = DEPLOY_SCRIPT.read_text(encoding="utf-8")
        # Exclude comment and help-banner lines; executable commands must never run sqlite3 .backup.
        exec_lines = [
            line
            for line in body.splitlines()
            if not line.lstrip().startswith("#") and "never running live online" not in line
        ]
        self.assertNotIn(".backup", "\n".join(exec_lines))

    def test_rejects_invalid_cli_arguments(self) -> None:
        valid_sha = "a" * 40
        bad_invocations = [
            (["--tag", "1.8.347", "--expected-commit", valid_sha, "--host", "pearl"], "--tag"),
            (["--tag", "v1.8.347", "--expected-commit", "not-a-sha", "--host", "pearl"], "--expected-commit"),
            (["--tag", "v1.8.347", "--expected-commit", valid_sha, "--host", "-oProxyCommand=evil"], "--host"),
            (["--tag", "v1.8.347", "--expected-commit", valid_sha, "--host", "pearl;id"], "--host"),
            (["--tag", "v1.8.347", "--expected-commit", valid_sha, "--host", "pearl", "--db-backup", "live"], "--db-backup"),
            (["--tag", "v1.8.347", "--expected-commit", valid_sha, "--host", "pearl", "--health-timeout", "5"], "--health-timeout"),
            (["--tag", "v1.8.347", "--expected-commit", valid_sha, "--host", "pearl", "--release-dir", "/nonexistent/dir"], "--release-dir"),
        ]
        for argv, expected_err in bad_invocations:
            proc = subprocess.run(
                ["bash", str(DEPLOY_SCRIPT), *argv],
                capture_output=True,
                text=True,
                check=False,
            )
            self.assertNotEqual(proc.returncode, 0, msg=f"unexpected pass for {argv!r}")
            self.assertIn(expected_err, proc.stderr, msg=f"argv={argv!r} stderr={proc.stderr!r}")


if __name__ == "__main__":
    unittest.main()
