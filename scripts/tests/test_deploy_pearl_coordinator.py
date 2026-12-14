import hashlib
import json
import os
import pathlib
import shutil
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


def _make_exec(path: pathlib.Path, content: str) -> None:
    path.write_text(content, encoding="utf-8")
    path.chmod(0o755)


class CoordinatorSchemaCheckTest(unittest.TestCase):
    BASE_GO = '''package store

const billingCompatContract = 3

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
                f"--repo={repo}",
                f"--from={from_ref}",
                f"--to={to_ref}",
                "--json",
            ],
            capture_output=True,
            text=True,
            check=False,
        )
        return proc.returncode, json.loads(proc.stdout)

    def test_unchanged_schema_and_fmt_errorf_w_ignored(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            repo, base = _init_repo_with_commit(
                pathlib.Path(tmp),
                {"coordinator/internal/store/store.go": self.BASE_GO},
            )
            nxt = _commit_files(
                repo,
                {
                    "coordinator/internal/handler/ping.go": (
                        'package handler\nimport "fmt"\n'
                        'func errFn(e error) error { return fmt.Errorf("select row failed: %w", e) }\n'
                    )
                },
            )
            ec, out = self._run_check(repo, base, nxt)
            self.assertEqual(ec, 0, msg=out)
            self.assertEqual(out["classification"], "unchanged")

    def test_ignores_stats_postgres_dist_sql_and_tests(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            repo, base = _init_repo_with_commit(
                pathlib.Path(tmp),
                {"coordinator/internal/store/store.go": self.BASE_GO},
            )
            nxt = _commit_files(
                repo,
                {
                    "coordinator/internal/stats/pg.go": 'package stats\nconst Q = "DROP TABLE old_pg"\n',
                    "coordinator/dist/stats-bootstrap.sql": "DROP TABLE IF EXISTS pg_tbl;\n",
                    "coordinator/internal/store/store_test.go": 'package store\nconst T = "DROP TABLE accounts"\n',
                },
            )
            ec, out = self._run_check(repo, base, nxt)
            self.assertEqual(ec, 0, msg=out)
            self.assertEqual(out["classification"], "unchanged")

    def test_additive_table_index_and_nullable_or_defaulted_column(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            repo, base = _init_repo_with_commit(
                pathlib.Path(tmp),
                {
                    "coordinator/internal/store/store.go": self.BASE_GO,
                    "coordinator/internal/reader/read.go": (
                        'package reader\nfunc List(db any) { _ = "SELECT id, balance FROM accounts" }\n'
                    ),
                },
            )
            updated = self.BASE_GO + '''
func MigrateV2(db any) {
	_ = `CREATE TABLE IF NOT EXISTS seller_offers (
		id TEXT PRIMARY KEY,
		note TEXT NOT NULL DEFAULT ''
	);
	CREATE INDEX IF NOT EXISTS idx_seller_offers_note ON seller_offers(note);
	CREATE INDEX IF NOT EXISTS idx_accounts_bal ON accounts(balance);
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
            ("func_index_on_existing", self.BASE_GO + '\nfunc Bad() { _ = "CREATE INDEX IF NOT EXISTS idx_fn ON accounts(lower(id))" }\n'),
            ("collate_index_on_existing", self.BASE_GO + '\nfunc Bad() { _ = "CREATE INDEX IF NOT EXISTS idx_col ON accounts(id COLLATE custom_c)" }\n'),
            ("notnull_no_default", self.BASE_GO + '\nfunc Bad() { _ = "ALTER TABLE accounts ADD COLUMN tier TEXT NOT NULL" }\n'),
            ("notnull_default_null", self.BASE_GO + '\nfunc Bad() { _ = "ALTER TABLE accounts ADD COLUMN tier TEXT NOT NULL DEFAULT NULL" }\n'),
            ("check_constraint_add_col", self.BASE_GO + "\nfunc Bad() { _ = \"ALTER TABLE accounts ADD COLUMN tier TEXT DEFAULT 'a' CHECK (tier IN ('a','b'))\" }\n"),
            ("generated_add_col", self.BASE_GO + "\nfunc Bad() { _ = \"ALTER TABLE accounts ADD COLUMN gen TEXT GENERATED ALWAYS AS ('x') STORED\" }\n"),
            ("expr_default_add_col", self.BASE_GO + '\nfunc Bad() { _ = "ALTER TABLE accounts ADD COLUMN ts TEXT DEFAULT (datetime(\'now\'))" }\n'),
            ("custom_collate_add_col", self.BASE_GO + '\nfunc Bad() { _ = "ALTER TABLE accounts ADD COLUMN tag TEXT COLLATE custom_coll" }\n'),
            ("pk_add_column", self.BASE_GO + '\nfunc Bad() { _ = "ALTER TABLE accounts ADD COLUMN k TEXT PRIMARY KEY" }\n'),
            ("fk_to_existing", self.BASE_GO + '\nfunc Bad() { _ = "CREATE TABLE IF NOT EXISTS child (aid TEXT REFERENCES accounts(id))" }\n'),
            ("schema_prefixed_fk_to_existing", self.BASE_GO + '\nfunc Bad() { _ = "CREATE TABLE IF NOT EXISTS child (aid TEXT REFERENCES main.accounts(id))" }\n'),
            ("missing_if_not_exists", self.BASE_GO + '\nfunc Bad() { _ = "CREATE TABLE fresh_tbl (id TEXT PRIMARY KEY)" }\n'),
            (
                "modified_existing_create",
                self.BASE_GO.replace("balance INTEGER NOT NULL DEFAULT 0", "balance INTEGER NOT NULL DEFAULT 0, tier TEXT"),
            ),
            ("dynamic_go_expr_alter", self.BASE_GO + '\nfunc Bad(t, c string) { _ = "ALTER TABLE " + t + " ADD COLUMN " + c + " TEXT" }\n'),
            ("dynamic_go_expr_table", self.BASE_GO + '\nfunc Bad(t string) { _ = "CREATE TABLE IF NOT EXISTS " + t + " (id TEXT PRIMARY KEY)" }\n'),
            ("printf_ddl", self.BASE_GO + '\nimport "fmt"\nfunc Bad(c string) { _ = fmt.Sprintf("ALTER TABLE accounts ADD COLUMN %s TEXT", c) }\n'),
            ("fragment_drop_column", self.BASE_GO + '\nfunc Bad() { _ = "DROP COLUMN balance" }\n'),
            ("fragment_rename_to", self.BASE_GO + '\nfunc Bad() { _ = "RENAME TO accounts_v2" }\n'),
            ("writable_schema_go", self.BASE_GO + '\nfunc Bad() { _ = "PRAGMA WRITABLE_SCHEMA = 1" }\n'),
            ("dml_update_existing", self.BASE_GO + '\nfunc Bad() { _ = "UPDATE accounts SET balance = 0" }\n'),
            ("dml_delete_existing", self.BASE_GO + '\nfunc Bad() { _ = "DELETE FROM accounts" }\n'),
            ("version_gate_bump", self.BASE_GO.replace("billingCompatContract = 3", "billingCompatContract = 4")),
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

    def test_sql_writable_schema_and_old_positional_insert_rejected(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            repo, base = _init_repo_with_commit(
                pathlib.Path(tmp),
                {
                    "coordinator/internal/store/store.go": self.BASE_GO,
                    "coordinator/internal/writer/write.go": (
                        'package writer\nfunc Put() { _ = "INSERT INTO accounts VALUES (?, ?)" }\n'
                    ),
                },
            )
            nxt = _commit_files(
                repo,
                {
                    "coordinator/internal/store/store.go": self.BASE_GO
                    + '\nfunc AddCol() { _ = "ALTER TABLE accounts ADD COLUMN extra TEXT" }\n'
                },
            )
            ec, out = self._run_check(repo, base, nxt)
            self.assertEqual(ec, 1, msg=out)
            self.assertEqual(out["classification"], "non_additive", msg=out)

    def test_changed_caller_and_activated_destructive_ddl_rejected(self) -> None:
        # Modified function removing guard around existing destructive DDL -> non_additive.
        guarded_go = self.BASE_GO + '''
func Risky(run bool) {
	if false && run {
		_ = "DROP TABLE accounts"
	}
}
'''
        unguarded_go = guarded_go.replace("if false && run {", "if run {")
        with tempfile.TemporaryDirectory() as tmp:
            repo, base = _init_repo_with_commit(
                pathlib.Path(tmp),
                {"coordinator/internal/store/store.go": guarded_go},
            )
            nxt = _commit_files(repo, {"coordinator/internal/store/store.go": unguarded_go})
            ec, out = self._run_check(repo, base, nxt)
            self.assertEqual(ec, 1, msg=out)
            self.assertEqual(out["classification"], "non_additive", msg=out)

        # Unchanged helper containing DELETE whose caller changes -> non_additive.
        helper_go = self.BASE_GO + '''
func WipeRows() {
	_ = "DELETE FROM accounts"
}
'''
        caller_v1 = 'package svc\nimport "store"\nfunc Run(ok bool) { if ok { store.WipeRows() } }\n'
        caller_v2 = 'package svc\nimport "store"\nfunc Run(ok bool) { store.WipeRows() }\n'
        with tempfile.TemporaryDirectory() as tmp:
            repo, base = _init_repo_with_commit(
                pathlib.Path(tmp),
                {
                    "coordinator/internal/store/store.go": helper_go,
                    "coordinator/internal/svc/run.go": caller_v1,
                },
            )
            nxt = _commit_files(repo, {"coordinator/internal/svc/run.go": caller_v2})
            ec, out = self._run_check(repo, base, nxt)
            self.assertEqual(ec, 1, msg=out)
            self.assertEqual(out["classification"], "non_additive", msg=out)

        with tempfile.TemporaryDirectory() as tmp:
            repo, base = _init_repo_with_commit(
                pathlib.Path(tmp),
                {"coordinator/internal/store/store.go": self.BASE_GO},
            )
            nxt = _commit_files(
                repo,
                {"coordinator/internal/store/mig.sql": "PRAGMA WRITABLE_SCHEMA = ON;\n"},
            )
            ec, out = self._run_check(repo, base, nxt)
            self.assertEqual(ec, 1, msg=out)
            self.assertEqual(out["classification"], "non_additive", msg=out)

    def test_changed_caller_and_activated_destructive_ddl_rejected(self) -> None:
        # Modified function removing guard around existing destructive DDL -> non_additive.
        guarded_go = self.BASE_GO + '''
func Risky(run bool) {
	if false && run {
		_ = "DROP TABLE accounts"
	}
}
'''
        unguarded_go = guarded_go.replace("if false && run {", "if run {")
        with tempfile.TemporaryDirectory() as tmp:
            repo, base = _init_repo_with_commit(
                pathlib.Path(tmp),
                {"coordinator/internal/store/store.go": guarded_go},
            )
            nxt = _commit_files(repo, {"coordinator/internal/store/store.go": unguarded_go})
            ec, out = self._run_check(repo, base, nxt)
            self.assertEqual(ec, 1, msg=out)
            self.assertEqual(out["classification"], "non_additive", msg=out)

        # Unchanged helper containing DELETE whose caller changes -> non_additive.
        helper_go = self.BASE_GO + '''
func WipeRows() {
	_ = "DELETE FROM accounts"
}
'''
        caller_v1 = 'package svc\nimport "store"\nfunc Run(ok bool) { if ok { store.WipeRows() } }\n'
        caller_v2 = 'package svc\nimport "store"\nfunc Run(ok bool) { store.WipeRows() }\n'
        with tempfile.TemporaryDirectory() as tmp:
            repo, base = _init_repo_with_commit(
                pathlib.Path(tmp),
                {
                    "coordinator/internal/store/store.go": helper_go,
                    "coordinator/internal/svc/run.go": caller_v1,
                },
            )
            nxt = _commit_files(repo, {"coordinator/internal/svc/run.go": caller_v2})
            ec, out = self._run_check(repo, base, nxt)
            self.assertEqual(ec, 1, msg=out)
            self.assertEqual(out["classification"], "non_additive", msg=out)

    def test_unknown_and_leading_dash_git_ref_exits_2(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            repo, base = _init_repo_with_commit(
                pathlib.Path(tmp),
                {"coordinator/internal/store/store.go": self.BASE_GO},
            )
            for bad_ref in ("v999.0.0-missing", "--output=/tmp/pwn"):
                ec, out = self._run_check(repo, bad_ref, base)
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
        # Exclude comments and help banner; executable commands must never invoke sqlite3 .backup.
        exec_lines = [
            line
            for line in body.splitlines()
            if not line.lstrip().startswith("#") and "sqlite3 .backup" not in line
        ]
        self.assertNotIn(".backup", "\n".join(exec_lines))

    def test_rejects_invalid_cli_arguments_and_missing_values(self) -> None:
        valid_sha = "a" * 40
        bad_invocations = [
            (["--tag"], "--tag requires a value"),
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

    def _build_signed_repo_and_release(self, tmp_path: pathlib.Path, *, non_additive_next: bool = False):
        repo = tmp_path / "repo"
        repo.mkdir()
        _git(repo, "init")
        _git(repo, "config", "user.email", "test@example.com")
        _git(repo, "config", "user.name", "Test")

        for rel in (
            "scripts/ops/deploy-pearl-coordinator.sh",
            "scripts/ops/coordinator_schema_check.py",
            "scripts/station-schema-compat.py",
            "scripts/station-database-schema-fingerprint.py",
            "scripts/verify-station-runtime-release.sh",
            "scripts/verify-release-tag-target.sh",
            "scripts/provider-code-identity.py",
        ):
            dst = repo / rel
            dst.parent.mkdir(parents=True, exist_ok=True)
            shutil.copy2(REPO_ROOT / rel, dst)

        priv = tmp_path / "priv.pem"
        pub = repo / "ops" / "station-updater" / "release-signing-public.pem"
        pub.parent.mkdir(parents=True, exist_ok=True)
        subprocess.run(
            ["openssl", "ecparam", "-name", "prime256v1", "-genkey", "-noout", "-out", str(priv)],
            check=True,
            capture_output=True,
        )
        subprocess.run(
            ["openssl", "ec", "-in", str(priv), "-pubout", "-out", str(pub)],
            check=True,
            capture_output=True,
        )

        store_path = repo / "coordinator" / "internal" / "store" / "store.go"
        store_path.parent.mkdir(parents=True, exist_ok=True)
        store_path.write_text(CoordinatorSchemaCheckTest.BASE_GO, encoding="utf-8")
        _git(repo, "add", ".")
        _git(repo, "commit", "-m", "v1.0.0")
        _git(repo, "tag", "-a", "v1.0.0", "-m", "v1.0.0")

        if non_additive_next:
            store_path.write_text(
                CoordinatorSchemaCheckTest.BASE_GO + '\nfunc Bad() { _ = "DROP TABLE accounts" }\n',
                encoding="utf-8",
            )
        else:
            store_path.write_text(
                CoordinatorSchemaCheckTest.BASE_GO + '\nfunc Next() { _ = "ALTER TABLE accounts ADD COLUMN label TEXT" }\n',
                encoding="utf-8",
            )
        _git(repo, "add", ".")
        _git(repo, "commit", "-m", "v1.0.1")
        _git(repo, "tag", "-a", "v1.0.1", "-m", "v1.0.1")
        commit_sha = _git(repo, "rev-parse", "v1.0.1^{commit}")

        # Point origin remote at repo itself so verify-release-tag-target works offline.
        _git(repo, "remote", "add", "origin", str(repo))
        _git(repo, "fetch", "origin", "--tags")

        bundle_dir = tmp_path / "bundle"
        bundle_dir.mkdir()
        assets = {
            "coordinator-linux-amd64": b"coord-bin",
            "coordinator-cli-linux-amd64": b"cli-bin",
            "gateway-linux-amd64": b"gw-bin",
            "stats-inventory-sync-linux-amd64": b"sis-bin",
            "stats-billing-mirror-linux-amd64": b"sbm-bin",
            "stats-hardware-verifier-linux-amd64": b"shv-bin",
        }
        shas = {}
        for name, data in assets.items():
            (bundle_dir / name).write_bytes(data)
            shas[name] = hashlib.sha256(data).hexdigest()

        metadata = {
            "schema_version": 1,
            "release_lane": "pearl_runtime",
            "repository": "MalibuAI/malibu-core",
            "tag": "v1.0.1",
            "release_version": "1.0.1",
            "commit": commit_sha,
            "architecture": "linux-amd64",
            "components": {
                "coordinator": {
                    "asset": "coordinator-linux-amd64",
                    "sha256": shas["coordinator-linux-amd64"],
                    "embedded_version": "v1.0.1",
                },
                "gateway": {
                    "asset": "gateway-linux-amd64",
                    "sha256": shas["gateway-linux-amd64"],
                    "embedded_version": "v1.0.1",
                },
            },
            "catalog": None,
            "operator_artifacts": {
                "coordinator_cli": {
                    "asset": "coordinator-cli-linux-amd64",
                    "sha256": shas["coordinator-cli-linux-amd64"],
                },
                "stats_inventory_sync": {
                    "asset": "stats-inventory-sync-linux-amd64",
                    "sha256": shas["stats-inventory-sync-linux-amd64"],
                },
                "stats_billing_mirror": {
                    "asset": "stats-billing-mirror-linux-amd64",
                    "sha256": shas["stats-billing-mirror-linux-amd64"],
                },
                "stats_hardware_verifier": {
                    "asset": "stats-hardware-verifier-linux-amd64",
                    "sha256": shas["stats-hardware-verifier-linux-amd64"],
                },
            },
        }
        (bundle_dir / "pearl-release.json").write_text(
            json.dumps(metadata, sort_keys=True, separators=(",", ":")) + "\n",
            encoding="utf-8",
        )
        subprocess.run(
            ["openssl", "dgst", "-sha256", "-sign", str(priv), "-out", str(bundle_dir / "pearl-release.json.sig"), str(bundle_dir / "pearl-release.json")],
            check=True,
            capture_output=True,
        )
        chk_lines = [
            f"{hashlib.sha256((bundle_dir / name).read_bytes()).hexdigest()}  {name}\n"
            for name in sorted([*assets.keys(), "pearl-release.json", "pearl-release.json.sig"])
        ]
        (bundle_dir / "checksums.txt").write_text("".join(chk_lines), encoding="utf-8")
        subprocess.run(
            ["openssl", "dgst", "-sha256", "-sign", str(priv), "-out", str(bundle_dir / "checksums.txt.sig"), str(bundle_dir / "checksums.txt")],
            check=True,
            capture_output=True,
        )
        return repo, bundle_dir, commit_sha, sorted([*assets.keys(), "pearl-release.json", "pearl-release.json.sig", "checksums.txt", "checksums.txt.sig"])

    def test_hermetic_gh_download_with_bound_sidecars_dry_run_and_skip_additive_refusal(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            tmp_path = pathlib.Path(tmp)
            repo, bundle_dir, commit_sha, asset_names = self._build_signed_repo_and_release(
                tmp_path, non_additive_next=False
            )
            stub_bin = tmp_path / "bin"
            stub_bin.mkdir()

            release_view = {
                "tagName": "v1.0.1",
                "isDraft": False,
                "isPrerelease": True,
                "assets": [{"name": n} for n in asset_names],
            }
            view_file = tmp_path / "release-view.json"
            view_file.write_text(json.dumps(release_view), encoding="utf-8")

            _make_exec(
                stub_bin / "gh",
                f'''#!/bin/bash
set -euo pipefail
if [ "$1" = "release" ] && [ "$2" = "view" ]; then
  cat "{view_file}"
  exit 0
fi
if [ "$1" = "release" ] && [ "$2" = "download" ]; then
  dir=""
  patterns=()
  while [ $# -gt 0 ]; do
    case "$1" in
      --dir) dir="$2"; shift 2 ;;
      --pattern) patterns+=("$2"); shift 2 ;;
      *) shift ;;
    esac
  done
  for p in "${{patterns[@]}}"; do
    cp "{bundle_dir}/$p" "$dir/$p"
  done
  exit 0
fi
exit 1
''',
            )
            _make_exec(
                stub_bin / "ssh",
                '''#!/bin/bash
printf '{"status":"ok","version":"v1.0.0"}\\n'
''',
            )
            _make_exec(stub_bin / "scp", "#!/bin/bash\nexit 0\n")

            env = os.environ.copy()
            env["PATH"] = f"{stub_bin}:{env.get('PATH', '')}"
            proc = subprocess.run(
                [
                    "bash",
                    str(repo / "scripts" / "ops" / "deploy-pearl-coordinator.sh"),
                    "--tag",
                    "v1.0.1",
                    "--expected-commit",
                    commit_sha,
                    "--host",
                    "mock-pearl",
                    "--dry-run",
                ],
                capture_output=True,
                text=True,
                env=env,
                check=False,
            )
            self.assertEqual(proc.returncode, 0, msg=proc.stderr + "\n" + proc.stdout)
            dry_out = json.loads(proc.stdout)
            self.assertEqual(dry_out["schema_classification"], "additive")
            self.assertEqual(dry_out["db_action"], "skip")
            self.assertEqual(len(dry_out["sidecars"]), 3)

        # Now confirm --db-backup skip-additive STILL refuses non_additive schema changes.
        with tempfile.TemporaryDirectory() as tmp:
            tmp_path = pathlib.Path(tmp)
            repo, bundle_dir, commit_sha, _asset_names = self._build_signed_repo_and_release(
                tmp_path, non_additive_next=True
            )
            stub_bin = tmp_path / "bin"
            stub_bin.mkdir()
            _make_exec(
                stub_bin / "ssh",
                '''#!/bin/bash
printf '{"status":"ok","version":"v1.0.0"}\\n'
''',
            )
            _make_exec(stub_bin / "scp", "#!/bin/bash\nexit 0\n")
            env = os.environ.copy()
            env["PATH"] = f"{stub_bin}:{env.get('PATH', '')}"
            proc = subprocess.run(
                [
                    "bash",
                    str(repo / "scripts" / "ops" / "deploy-pearl-coordinator.sh"),
                    "--tag",
                    "v1.0.1",
                    "--expected-commit",
                    commit_sha,
                    "--host",
                    "mock-pearl",
                    "--release-dir",
                    str(bundle_dir),
                    "--db-backup",
                    "skip-additive",
                    "--dry-run",
                ],
                capture_output=True,
                text=True,
                env=env,
                check=False,
            )
            self.assertNotEqual(proc.returncode, 0)
            self.assertIn("refusing to skip DB backup", proc.stderr)

    def test_preflight_rejects_bad_healthz_shape_and_symlink_release_dir(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            tmp_path = pathlib.Path(tmp)
            repo, bundle_dir, commit_sha, _asset_names = self._build_signed_repo_and_release(
                tmp_path, non_additive_next=False
            )
            stub_bin = tmp_path / "bin"
            stub_bin.mkdir()
            # Simulate remote /healthz returning degraded status instead of ok.
            _make_exec(
                stub_bin / "ssh",
                '''#!/bin/bash
printf 'port 8444 /healthz status is '\''degraded'\'', expected '\''ok'\''\\n' >&2
exit 1
''',
            )
            _make_exec(stub_bin / "scp", "#!/bin/bash\nexit 0\n")
            env = os.environ.copy()
            env["PATH"] = f"{stub_bin}:{env.get('PATH', '')}"

            proc_bad_health = subprocess.run(
                [
                    "bash",
                    str(repo / "scripts" / "ops" / "deploy-pearl-coordinator.sh"),
                    "--tag",
                    "v1.0.1",
                    "--expected-commit",
                    commit_sha,
                    "--host",
                    "mock-pearl",
                    "--release-dir",
                    str(bundle_dir),
                    "--dry-run",
                ],
                capture_output=True,
                text=True,
                env=env,
                check=False,
            )
            self.assertNotEqual(proc_bad_health.returncode, 0)
            self.assertIn("status is degraded", proc_bad_health.stderr)

            # Symlink inside --release-dir must fail closed before verification.
            sym_dir = tmp_path / "sym-bundle"
            shutil.copytree(bundle_dir, sym_dir)
            coord_path = sym_dir / "coordinator-linux-amd64"
            real_coord = sym_dir / "coordinator-real"
            coord_path.rename(real_coord)
            coord_path.symlink_to(real_coord)
            proc_sym = subprocess.run(
                [
                    "bash",
                    str(repo / "scripts" / "ops" / "deploy-pearl-coordinator.sh"),
                    "--tag",
                    "v1.0.1",
                    "--expected-commit",
                    commit_sha,
                    "--host",
                    "mock-pearl",
                    "--release-dir",
                    str(sym_dir),
                    "--dry-run",
                ],
                capture_output=True,
                text=True,
                env=env,
                check=False,
            )
            self.assertNotEqual(proc_sym.returncode, 0)
            self.assertIn("refusing symlink in --release-dir", proc_sym.stderr)

    def test_wal_backup_immutable_quick_check_and_hardening_guards(self) -> None:
        sqlite_bin = shutil.which("sqlite3")
        if sqlite_bin is not None:
            with tempfile.TemporaryDirectory() as tmp:
                tmp_path = pathlib.Path(tmp)
                live_db = tmp_path / "coord.db"
                bak_db = tmp_path / "coord #1.db.bak"
                subprocess.run(
                    [
                        sqlite_bin,
                        "-bail",
                        str(live_db),
                        "PRAGMA journal_mode=WAL; CREATE TABLE t(x INT); INSERT INTO t VALUES (1); PRAGMA wal_checkpoint(TRUNCATE);",
                    ],
                    check=True,
                    capture_output=True,
                )
                shutil.copy2(live_db, bak_db)
                import urllib.parse

                bak_uri = f"file:{urllib.parse.quote(str(bak_db), safe='/')}?mode=ro&immutable=1"
                qc = subprocess.run(
                    [sqlite_bin, "-bail", bak_uri, "PRAGMA quick_check;"],
                    capture_output=True,
                    text=True,
                    check=False,
                )
                self.assertEqual(qc.returncode, 0, msg=qc.stderr)
                self.assertEqual(qc.stdout.strip(), "ok")

        body = DEPLOY_SCRIPT.read_text(encoding="utf-8")
        self.assertIn("?mode=ro&immutable=1", body)
        self.assertIn("set +e", body)
        self.assertIn("O_NOFOLLOW", body)
        self.assertIn("--max-time 5", body)


if __name__ == "__main__":
    unittest.main()
