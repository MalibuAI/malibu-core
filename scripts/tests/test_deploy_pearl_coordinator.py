import hashlib
import json
import os
import pathlib
import shutil
import sqlite3
import subprocess
import sys
import tempfile
import unittest


REPO_ROOT = pathlib.Path(__file__).resolve().parents[2]
SCHEMA_CHECK = REPO_ROOT / "scripts" / "ops" / "coordinator_schema_check.py"
DEPLOY_SCRIPT = REPO_ROOT / "scripts" / "ops" / "deploy-pearl-coordinator.sh"
LIVE_STATE_HELPER = REPO_ROOT / "scripts" / "ops" / "coordinator_live_state.py"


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

    def test_changed_site_unsafe_create_index_rejected(self) -> None:
        guarded = self.BASE_GO + '''
func InitIdx(run bool) {
	if false && run {
		_ = "CREATE INDEX idx_acct_email ON accounts(email)"
	}
}
'''
        unguarded = guarded.replace("if false && run {", "if run {")
        with tempfile.TemporaryDirectory() as tmp:
            repo, base = _init_repo_with_commit(
                pathlib.Path(tmp),
                {"coordinator/internal/store/store.go": guarded},
            )
            nxt = _commit_files(repo, {"coordinator/internal/store/store.go": unguarded})
            ec, out = self._run_check(repo, base, nxt)
            self.assertEqual(ec, 1, msg=out)
            self.assertEqual(out["classification"], "non_additive", msg=out)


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

    def _build_signed_repo_and_release(
        self,
        tmp_path: pathlib.Path,
        *,
        non_additive_next: bool = False,
        release_yaml: str | None = None,
    ):
        repo = tmp_path / "repo"
        repo.mkdir()
        _git(repo, "init")
        _git(repo, "config", "user.email", "test@example.com")
        _git(repo, "config", "user.name", "Test")

        for rel in (
            "scripts/ops/deploy-pearl-coordinator.sh",
            "scripts/ops/coordinator_schema_check.py",
            "scripts/ops/sync_routed_rate_card.py",
            "scripts/ops/coordinator_live_state.py",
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
        if release_yaml is not None:
            dist_yaml = repo / "coordinator" / "dist" / "coordinator.yaml"
            dist_yaml.parent.mkdir(parents=True, exist_ok=True)
            dist_yaml.write_text(release_yaml, encoding="utf-8")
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

    def _run_against_stub_host(
        self,
        tmp_path: pathlib.Path,
        *,
        extra_args: tuple[str, ...] = (),
        version: str = "v1.0.1",
        live_state: dict | None = None,
        held_timers: list[str] | None = None,
        release_yaml: str | None = None,
        live_yaml: str | None = None,
    ) -> tuple[subprocess.CompletedProcess[str], pathlib.Path, pathlib.Path]:
        """Run the whole script against a stub ssh/scp whose host runs the
        target release. Returns the result, the rollout log and the scp marker."""
        repo, bundle_dir, commit_sha, _asset_names = self._build_signed_repo_and_release(
            tmp_path, non_additive_next=False, release_yaml=release_yaml
        )
        held_timers = held_timers or []
        preflight = {"status": "ok", "version": version}
        preflight_file = tmp_path / "preflight.json"
        preflight_file.write_text(json.dumps(preflight), encoding="utf-8")
        live_state_file = tmp_path / "live-state.json"
        live_state_file.write_text(json.dumps(live_state if live_state is not None else {
            "live": True, "reasons": [], "held_timers": held_timers,
        }), encoding="utf-8")
        live_yaml_file = tmp_path / "live-coordinator.yaml"
        if live_yaml is not None:
            live_yaml_file.write_text(live_yaml, encoding="utf-8")
        live_args_log = tmp_path / "live-args.json"
        rollout_log = tmp_path / "rollout.json"
        scp_marker = tmp_path / "scp.called"
        stub_bin = tmp_path / "bin"
        stub_bin.mkdir()
        _make_exec(
            stub_bin / "ssh",
            f"""#!/usr/bin/env python3
import json, pathlib, sys
sys.stdin.read()
cmd, args = sys.argv[2], sys.argv[3:]
if "mktemp" in cmd:
    print("/tmp/malibu-coord-stage.Abc123")
elif cmd == "sudo bash -s --":
    pathlib.Path({str(rollout_log)!r}).write_text(json.dumps(args), encoding="utf-8")
elif cmd == "sudo python3 -I -":
    pathlib.Path({str(live_args_log)!r}).write_text(json.dumps(args), encoding="utf-8")
    print(pathlib.Path({str(live_state_file)!r}).read_text(encoding="utf-8"))
elif cmd.startswith("sudo python3 -c "):
    live_yaml = pathlib.Path({str(live_yaml_file)!r})
    if not live_yaml.exists():
        sys.exit(1)
    sys.stdout.write(live_yaml.read_text(encoding="utf-8"))
elif cmd == "bash -s --" and args and args[0].startswith("v"):
    print(pathlib.Path({str(preflight_file)!r}).read_text(encoding="utf-8"))
""",
        )
        _make_exec(stub_bin / "scp", f"#!/bin/sh\ntouch {scp_marker}\n")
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
                "offline-copy",
                *extra_args,
            ],
            capture_output=True,
            text=True,
            env=env,
            check=False,
        )
        self.live_args_log = live_args_log
        return proc, rollout_log, scp_marker

    def test_already_live_release_exits_zero_before_staging(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            proc, rollout_log, scp_marker = self._run_against_stub_host(pathlib.Path(tmp))
            self.assertEqual(proc.returncode, 0, msg=proc.stderr)
            self.assertRegex(
                proc.stderr,
                r"already at v1\.0\.1 \([0-9a-f]{40}\); skipping restart \(pass --force-redeploy to override\)",
            )
            self.assertFalse(scp_marker.exists())
            self.assertFalse(rollout_log.exists())

    def test_force_redeploy_stages_and_runs_the_rollout(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            proc, rollout_log, scp_marker = self._run_against_stub_host(
                pathlib.Path(tmp), extra_args=("--force-redeploy",)
            )
            self.assertEqual(proc.returncode, 0, msg=proc.stderr)
            self.assertIn("--force-redeploy given", proc.stderr)
            self.assertFalse(self.live_args_log.exists())
            self.assertTrue(scp_marker.exists())
            args = json.loads(rollout_log.read_text(encoding="utf-8"))
            self.assertEqual(args[5], "offline-copy")
            self.assertEqual(args[-1], "1")

    def test_not_live_host_runs_the_rollout_without_force(self) -> None:
        cases = {
            "helper-not-live": {"live_state": {"live": False, "reasons": ["deploy lock busy"], "held_timers": []}},
            "helper-output-without-live": {"live_state": {"status": "ok"}},
            "old-version": {"version": "v1.0.0"},
        }
        for label, kwargs in cases.items():
            with self.subTest(case=label), tempfile.TemporaryDirectory() as tmp:
                proc, rollout_log, scp_marker = self._run_against_stub_host(pathlib.Path(tmp), **kwargs)
                self.assertEqual(proc.returncode, 0, msg=proc.stderr)
                self.assertNotIn("already at", proc.stderr)
                self.assertTrue(scp_marker.exists())
                self.assertEqual(json.loads(rollout_log.read_text(encoding="utf-8"))[-1], "0")

    def test_live_state_check_gets_release_hashes_sidecars_and_lock_probes(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            proc, _rollout_log, _scp_marker = self._run_against_stub_host(pathlib.Path(tmp))
            self.assertEqual(proc.returncode, 0, msg=proc.stderr)
            args = json.loads(self.live_args_log.read_text(encoding="utf-8"))
            self.assertEqual(args[0], "check")
            sidecars = [args[i + 1].split(":")[0] for i, a in enumerate(args) if a == "--sidecar"]
            self.assertEqual(sidecars, ["stats-billing-mirror", "stats-hardware-verifier", "stats-inventory-sync"])
            locks = [args[i + 1] for i, a in enumerate(args) if a == "--probe-lock"]
            self.assertEqual(
                locks, ["/run/lock/malibu-station-updater.lock", "/opt/macprovider/.coordinator-deploy.lock"]
            )
            self.assertEqual(args[args.index("--owner-uid") + 1], "0")

    def test_release_rate_card_rows_missing_live_runs_the_rollout(self) -> None:
        release_yaml = RoutedRateCardSyncTest.RELEASE_WITH_ADD
        with tempfile.TemporaryDirectory() as tmp:
            proc, rollout_log, _ = self._run_against_stub_host(
                pathlib.Path(tmp), release_yaml=release_yaml, live_yaml=RoutedRateCardSyncTest.BASE_YAML
            )
            self.assertEqual(proc.returncode, 0, msg=proc.stderr)
            self.assertNotIn("already at", proc.stderr)
            self.assertTrue(rollout_log.exists())
        with tempfile.TemporaryDirectory() as tmp:
            proc, rollout_log, _ = self._run_against_stub_host(
                pathlib.Path(tmp), release_yaml=release_yaml, live_yaml=release_yaml
            )
            self.assertEqual(proc.returncode, 0, msg=proc.stderr)
            self.assertIn("skipping restart", proc.stderr)
            self.assertFalse(rollout_log.exists())
        # An unreadable live coordinator.yaml is "not live", never fatal.
        with tempfile.TemporaryDirectory() as tmp:
            proc, rollout_log, _ = self._run_against_stub_host(pathlib.Path(tmp), release_yaml=release_yaml)
            self.assertEqual(proc.returncode, 0, msg=proc.stderr)
            self.assertNotIn("skipping restart", proc.stderr)
            self.assertTrue(rollout_log.exists())

    def test_force_redeploy_skips_the_live_checks(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            # The live coordinator.yaml read would fail; a forced run never makes it.
            proc, rollout_log, _ = self._run_against_stub_host(
                pathlib.Path(tmp), extra_args=("--force-redeploy",), release_yaml=RoutedRateCardSyncTest.RELEASE_WITH_ADD
            )
            self.assertEqual(proc.returncode, 0, msg=proc.stderr)
            self.assertFalse(self.live_args_log.exists())
            self.assertEqual(json.loads(rollout_log.read_text(encoding="utf-8"))[-1], "1")

    def test_skip_reports_held_sidecar_timers(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            proc, _, _ = self._run_against_stub_host(pathlib.Path(tmp), held_timers=["stats-billing-mirror.timer"])
            self.assertEqual(proc.returncode, 0, msg=proc.stderr)
            self.assertIn("disabled (possibly held until stats-migrate completes): stats-billing-mirror.timer", proc.stderr)
            self.assertEqual(json.loads(proc.stdout.strip().splitlines()[-1])["result"], "already_live")

    def test_dry_run_reports_already_live(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            proc, rollout_log, scp_marker = self._run_against_stub_host(pathlib.Path(tmp), extra_args=("--dry-run",))
            self.assertEqual(proc.returncode, 0, msg=proc.stderr)
            out = json.loads(proc.stdout)
            self.assertIs(out["already_live"], True)
            self.assertIs(out["force_redeploy"], False)
            self.assertIs(out["would_skip"], True)
            self.assertIs(out["live_state"]["live"], True)
            self.assertFalse(scp_marker.exists())
            self.assertFalse(rollout_log.exists())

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
        self.assertIn("backup verification failed", body)
        self.assertIn("os.O_EXCL | os.O_NOFOLLOW", body)
        self.assertIn("set +e", body)
        self.assertIn("O_NOFOLLOW", body)
        self.assertIn("--max-time 5", body)
        self.assertIn("restore_held_sidecar_units", body)
        self.assertIn('fields == ["0", "-1", "-1"]', body)
        self.assertIn('"${db_path}-journal"', body)


def _extract_remote_rollout_body(script_text: str) -> str:
    marker = "ssh \"$host\" 'sudo bash -s --'"
    idx = script_text.index(marker)
    heredoc_start = script_text.index("<<'EOF'\n", idx) + len("<<'EOF'\n")
    heredoc_end = script_text.rindex("\nEOF")
    return script_text[heredoc_start:heredoc_end] + "\n"


class RemoteRolloutExecutionTest(unittest.TestCase):
    """Execute the remote sudo bash rollout/rollback body against disposable DBs/paths."""

    def _prepare_harness(
        self,
        tmp_path: pathlib.Path,
        *,
        db_journal_mode: str = "WAL",
        healthz_fail: bool = False,
        hold_stats_sidecar: bool = True,
    ) -> dict[str, object]:
        root = tmp_path / "root"
        opt_mp = root / "opt_macprovider"
        opt_stats = root / "opt_macprovider_stats"
        var_db = root / "var_lib_macprovider"
        var_updater = root / "var_lib_updater"
        etc_mp = root / "etc_macprovider"
        run_lock = root / "run_lock"
        stage = tmp_path / "stage"
        fake_bin = tmp_path / "bin"
        for d in (opt_mp, opt_stats, var_db, var_updater, etc_mp, run_lock, stage, fake_bin):
            d.mkdir(parents=True, exist_ok=True)

        real_sqlite = shutil.which("sqlite3")
        if real_sqlite is None:
            shim_sqlite = fake_bin / "sqlite3"
            shim_sqlite.write_text(
                "#!/usr/bin/env python3\n"
                "import sqlite3, sys\n"
                "args = sys.argv[1:]\n"
                "while args and args[0].startswith('-'):\n"
                "    f = args.pop(0)\n"
                "    if f == '-cmd':\n"
                "        args.pop(0)\n"
                "target, sql = args[0], args[1]\n"
                "conn = sqlite3.connect(target, uri=target.startswith('file:'))\n"
                "rows = conn.execute(sql).fetchall()\n"
                "conn.close()\n"
                "for r in rows:\n"
                "    print('|'.join(str(x) for x in r))\n",
                encoding="utf-8",
            )
            shim_sqlite.chmod(0o755)
            sqlite_target = str(shim_sqlite)
        else:
            sqlite_target = real_sqlite

        # Seed real SQLite DB in either WAL or DELETE mode.
        db_path = var_db / "coordinator.db"
        conn = sqlite3.connect(str(db_path))
        conn.execute(f"PRAGMA journal_mode={db_journal_mode};")
        conn.execute("CREATE TABLE items (id INTEGER PRIMARY KEY, val TEXT);")
        conn.execute("INSERT INTO items (id, val) VALUES (1, 'before');")
        conn.commit()
        conn.close()

        # Config files pointing at sandbox DB path.
        (opt_mp / "coordinator.yaml").write_text(
            f"storage:\n  db_path: {db_path}\n", encoding="utf-8"
        )
        (etc_mp / "coordinator.pearl-overlays.yaml").write_text("", encoding="utf-8")

        # Initial old binaries (shell scripts returning v1.0.0) & new binaries (v1.0.1).
        old_coord = opt_mp / "coordinator"
        old_cli = opt_mp / "coordinator-cli"
        old_coord.write_text("#!/bin/sh\necho 'v1.0.0'\n", encoding="utf-8")
        old_cli.write_text("#!/bin/sh\necho 'v1.0.0'\n", encoding="utf-8")
        old_coord.chmod(0o750)
        old_cli.chmod(0o750)

        new_coord = stage / "coordinator-linux-amd64"
        new_cli = stage / "coordinator-cli-linux-amd64"
        new_coord.write_text("#!/bin/sh\necho 'v1.0.1'\n", encoding="utf-8")
        new_cli.write_text("#!/bin/sh\necho 'v1.0.1'\n", encoding="utf-8")
        new_coord.chmod(0o750)
        new_cli.chmod(0o750)

        old_sidecar = opt_stats / "stats-billing-mirror"
        old_sidecar.write_text("#!/bin/sh\necho 'sidecar-old'\n", encoding="utf-8")
        old_sidecar.chmod(0o750)
        new_sidecar = stage / "stats-billing-mirror-linux-amd64"
        new_sidecar.write_text("#!/bin/sh\necho 'sidecar-new'\n", encoding="utf-8")
        new_sidecar.chmod(0o750)

        coord_sha = hashlib.sha256(new_coord.read_bytes()).hexdigest()
        cli_sha = hashlib.sha256(new_cli.read_bytes()).hexdigest()
        sidecar_sha = hashlib.sha256(new_sidecar.read_bytes()).hexdigest()
        sidecar_spec = (
            f"stats-billing-mirror-linux-amd64:stats-billing-mirror:{sidecar_sha}"
            if hold_stats_sidecar
            else ""
        )

        # Fake systemctl + state tracking.
        state_file = tmp_path / "systemd_state.json"
        log_file = tmp_path / "systemd.log"
        units_init = {
            "macprovider-coordinator.service": {"active": "active", "enabled": "enabled"},
            "stats-billing-mirror.timer": {"active": "active", "enabled": "enabled"},
            "stats-billing-mirror.service": {"active": "inactive", "enabled": "disabled"},
            "macprovider-archive-rotate.timer": {"active": "active", "enabled": "enabled"},
            "macprovider-archive-rotate.service": {"active": "inactive", "enabled": "disabled"},
        }
        state_file.write_text(json.dumps(units_init), encoding="utf-8")

        (fake_bin / "systemctl").write_text(
            "#!/usr/bin/env python3\n"
            "import json, os, pathlib, sqlite3, sys\n"
            "state_path = pathlib.Path(os.environ['FAKE_SYSTEMD_STATE'])\n"
            "log_path = pathlib.Path(os.environ['FAKE_SYSTEMD_LOG'])\n"
            "state = json.loads(state_path.read_text(encoding='utf-8'))\n"
            "cmd, unit = sys.argv[1], sys.argv[-1]\n"
            "sandbox = {'ProtectSystem': 'strict', 'ProtectHome': 'yes', 'PrivateTmp': 'yes', 'ReadWritePaths': '/data/a /data/b', 'ReadOnlyPaths': '', 'InaccessiblePaths': ''}\n"
            "if cmd == 'show' and sys.argv[3] in sandbox:\n"
            "    print(sandbox[sys.argv[3]])\n"
            "    sys.exit(0)\n"
            "if cmd == 'show' and sys.argv[3] in ('ActiveState', 'SubState', 'MainPID'):\n"
            "    up = state.get(unit, {}).get('active') == 'active'\n"
            "    print({'ActiveState': 'active' if up else 'inactive', 'SubState': 'running' if up else 'dead',\n"
            "           'MainPID': os.environ.get('FAKE_MAINPID', '4242') if up else '0'}[sys.argv[3]])\n"
            "    sys.exit(0)\n"
            "if cmd == 'show':\n"
            "    n = state.setdefault('_nrestarts', 0)\n"
            "    if os.environ.get('FAKE_CRASHLOOP') == '1' and state.get(unit, {}).get('active') == 'active':\n"
            "        state['_nrestarts'] = n + 1\n"
            "    state_path.write_text(json.dumps(state), encoding='utf-8')\n"
            "    print(state['_nrestarts'])\n"
            "    sys.exit(0)\n"
            "with log_path.open('a', encoding='utf-8') as f:\n"
            "    f.write(f'{cmd} {unit}\\n')\n"
            "info = state.setdefault(unit, {'active': 'inactive', 'enabled': 'disabled'})\n"
            "if cmd == 'is-active':\n"
            "    print(info['active'])\n"
            "    sys.exit(0 if info['active'] == 'active' else 3)\n"
            "if cmd == 'is-enabled':\n"
            "    print(info['enabled'])\n"
            "    sys.exit(0 if info['enabled'] == 'enabled' else 1)\n"
            "if cmd == 'stop':\n"
            "    info['active'] = 'inactive'\n"
            "elif cmd in ('start', 'restart'):\n"
            "    info['active'] = 'active'\n"
            "    if cmd == 'restart' and unit == 'macprovider-coordinator.service':\n"
            "        mutate_db = os.environ.get('FAKE_MUTATE_DB_ON_RESTART')\n"
            "        coord_bin = pathlib.Path(os.environ['FAKE_OPT_MP']) / 'coordinator'\n"
            "        if mutate_db and 'v1.0.1' in coord_bin.read_text(encoding='utf-8'):\n"
            "            keep = os.environ.get('FAKE_MUTATE_KEEP_STAT') == '1'\n"
            "            st0 = os.stat(mutate_db)\n"
            "            conn = sqlite3.connect(mutate_db)\n"
            "            conn.execute(\"UPDATE items SET val='mutated_by_bad_release' WHERE id=1\")\n"
            "            conn.commit()\n"
            "            if keep:\n"
            "                conn.execute('PRAGMA wal_checkpoint(TRUNCATE)')\n"
            "            conn.close()\n"
            "            if keep:\n"
            "                os.utime(mutate_db, ns=(st0.st_atime_ns, st0.st_mtime_ns))\n"
            "            corrupt_bak = os.environ.get('FAKE_CORRUPT_BAK_GLOB')\n"
            "            if corrupt_bak:\n"
            "                for p in pathlib.Path(corrupt_bak).parent.glob(pathlib.Path(corrupt_bak).name):\n"
            "                    p.write_bytes(b'not-a-sqlite-db')\n"
            "elif cmd == 'disable':\n"
            "    info['enabled'] = 'disabled'\n"
            "elif cmd == 'enable':\n"
            "    info['enabled'] = 'enabled'\n"
            "state_path.write_text(json.dumps(state), encoding='utf-8')\n",
            encoding="utf-8",
        )
        (fake_bin / "journalctl").write_text("#!/bin/sh\necho 'fake journal'\n", encoding="utf-8")
        (fake_bin / "chown").write_text("#!/bin/sh\nexit 0\n", encoding="utf-8")
        (fake_bin / "systemd-run").write_text(
            "#!/usr/bin/env python3\n"
            "import json, os, subprocess, sys\n"
            "args = sys.argv[1:]\n"
            "with open(os.environ['FAKE_SYSTEMD_LOG'] + '.run', 'a', encoding='utf-8') as f:\n"
            "    f.write(json.dumps(args) + '\\n')\n"
            "while args and args[0].startswith('-'):\n"
            "    flag = args.pop(0)\n"
            "    if flag == '-p' and args:\n"
            "        args.pop(0)\n"
            "sys.exit(subprocess.run(args, check=False).returncode)\n",
            encoding="utf-8",
        )
        (fake_bin / "install").write_text(
            "#!/usr/bin/env python3\n"
            "import shutil, sys\n"
            "args, mode = sys.argv[1:], None\n"
            "pos = []\n"
            "i = 0\n"
            "while i < len(args):\n"
            "    if args[i] in ('-o', '-g'):\n"
            "        i += 2\n"
            "    elif args[i] == '-m':\n"
            "        mode = int(args[i + 1], 8)\n"
            "        i += 2\n"
            "    else:\n"
            "        pos.append(args[i])\n"
            "        i += 1\n"
            "shutil.copyfile(pos[0], pos[1])\n"
            "if mode is not None:\n"
            "    import os; os.chmod(pos[1], mode)\n",
            encoding="utf-8",
        )
        (fake_bin / "stat").write_text(
            "#!/usr/bin/env python3\n"
            "import os, stat, sys\n"
            "assert sys.argv[1] == '-c'\n"
            "fmt, target = sys.argv[2], sys.argv[3]\n"
            "st = os.stat(target)\n"
            "if fmt == '%u:%g':\n"
            "    print(f'{st.st_uid}:{st.st_gid}')\n"
            "elif fmt == '%a':\n"
            "    print(f'{stat.S_IMODE(st.st_mode):o}')\n"
            "else:\n"
            "    raise SystemExit(2)\n",
            encoding="utf-8",
        )
        (fake_bin / "curl").write_text(
            "#!/usr/bin/env python3\n"
            "import json, os, sys\n"
            "if os.environ.get('FAKE_HEALTHZ_FAIL') == '1':\n"
            "    sys.exit(22)\n"
            "ver = os.environ.get('FAKE_HEALTHZ_VERSION', 'v1.0.1')\n"
            "print(json.dumps({'status': 'ok', 'version': ver}))\n",
            encoding="utf-8",
        )
        (fake_bin / "ss").write_text(
            "#!/usr/bin/env python3\n"
            "import os\n"
            "pid = os.environ.get('FAKE_LISTENER_PID', os.environ.get('FAKE_MAINPID', '4242'))\n"
            "for port in (8443, 8444):\n"
            "    print(f'LISTEN 0 4096 127.0.0.1:{port} 0.0.0.0:* users:((\"coordinator\",pid={pid},fd=7))')\n"
            "if os.environ.get('FAKE_SS_SPLIT_LINE') == '1':\n"
            "    print('LISTEN 0 4096 127.0.0.2:8443 0.0.0.0:* users:((\"pid=4242')\n"
            "    print('\",pid=999,fd=3))')\n",
            encoding="utf-8",
        )
        fake_proc = root / "proc"
        (fake_proc / "4242").mkdir(parents=True)
        (fake_proc / "4242" / "exe").symlink_to(opt_mp / "coordinator")
        shutil.copy2(LIVE_STATE_HELPER, stage / "coordinator_live_state.py")
        if shutil.which("flock") is None:
            (fake_bin / "flock").write_text(
                "#!/usr/bin/env python3\n"
                "import fcntl, sys\n"
                "args = sys.argv[1:]\n"
                "nb = '-n' in args\n"
                "fd = int(args[-1])\n"
                "try:\n"
                "    fcntl.flock(fd, fcntl.LOCK_EX | (fcntl.LOCK_NB if nb else 0))\n"
                "except BlockingIOError:\n"
                "    sys.exit(1)\n",
                encoding="utf-8",
            )
        for p in fake_bin.iterdir():
            p.chmod(0o755)

        raw_remote = _extract_remote_rollout_body(DEPLOY_SCRIPT.read_text(encoding="utf-8"))
        # Replace longest prefixes first so sandboxed test never touches system directories.
        uid, gid = os.getuid(), os.getgid()
        rewritten = (
            raw_remote.replace("/opt/macprovider-tools/sqlite-3.53.2/bin/sqlite3", sqlite_target)
            .replace("/opt/macprovider-stats", str(opt_stats))
            .replace("/opt/macprovider", str(opt_mp))
            .replace("/var/lib/macprovider", str(var_db))
            .replace("/var/lib/malibu-station-updater", str(var_updater))
            .replace("/etc/macprovider", str(etc_mp))
            .replace("/run/lock", str(run_lock))
            .replace("meta.st_uid != 0", f"meta.st_uid != {uid}")
            .replace("--owner-uid 0", f"--owner-uid {uid}")
            .replace("--proc-root /proc", f"--proc-root {fake_proc}")
            .replace("meta.st_gid != 0", f"meta.st_gid != {gid}")
        )
        remote_script = tmp_path / "remote_rollout.sh"
        remote_script.write_text(rewritten, encoding="utf-8")
        remote_script.chmod(0o755)

        env = os.environ.copy()
        env["PATH"] = f"{fake_bin}:{env.get('PATH', '')}"
        env["FAKE_SYSTEMD_STATE"] = str(state_file)
        env["FAKE_SYSTEMD_LOG"] = str(log_file)
        env["FAKE_OPT_MP"] = str(opt_mp)
        env["FAKE_HEALTHZ_FAIL"] = "1" if healthz_fail else "0"

        return {
            "root": root,
            "opt_mp": opt_mp,
            "opt_stats": opt_stats,
            "var_db": var_db,
            "var_updater": var_updater,
            "run_lock": run_lock,
            "stage": stage,
            "proc": fake_proc,
            "db_path": db_path,
            "state_file": state_file,
            "log_file": log_file,
            "remote_script": remote_script,
            "coord_sha": coord_sha,
            "cli_sha": cli_sha,
            "sidecar_spec": sidecar_spec,
            "env": env,
        }

    def _run_remote(
        self,
        h: dict[str, object],
        *,
        db_action: str = "offline-copy",
        health_timeout: str = "1",
        extra_env: dict[str, str] | None = None,
        allow_config_only: bool = False,
        force_redeploy: bool = False,
    ) -> subprocess.CompletedProcess[str]:
        env = dict(h["env"])  # type: ignore[arg-type]
        if extra_env:
            env.update(extra_env)
        return subprocess.run(
            [
                "bash",
                str(h["remote_script"]),
                str(h["stage"]),
                "v1.0.1",
                "a" * 40,
                str(h["coord_sha"]),
                str(h["cli_sha"]),
                db_action,
                health_timeout,
                "v1.0.1",
                "non_additive",
                str(h["sidecar_spec"]),
                "1" if allow_config_only else "0",
                "1" if force_redeploy else "0",
            ],
            env=env,
            capture_output=True,
            text=True,
            check=False,
        )

    def test_offline_copy_healthz_failure_rolls_back_db_binaries_and_units(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            h = self._prepare_harness(pathlib.Path(tmp), db_journal_mode="WAL", healthz_fail=True)
            db_path = h["db_path"]
            assert isinstance(db_path, pathlib.Path)
            # Plant stale -journal too to confirm rollback clears -wal/-shm/-journal.
            db_path.with_name(db_path.name + "-journal").write_bytes(b"")

            proc = self._run_remote(
                h,
                extra_env={"FAKE_MUTATE_DB_ON_RESTART": str(db_path)},
            )
            self.assertNotEqual(proc.returncode, 0)
            self.assertIn("failed health check", proc.stderr)

            # Database value was restored from the pre-swap snapshot, and binaries rolled back.
            conn = sqlite3.connect(str(db_path))
            val = conn.execute("SELECT val FROM items WHERE id=1").fetchone()[0]
            conn.close()
            self.assertEqual(val, "before")
            self.assertFalse(db_path.with_name(db_path.name + "-journal").exists())

            opt_mp = h["opt_mp"]
            opt_stats = h["opt_stats"]
            assert isinstance(opt_mp, pathlib.Path) and isinstance(opt_stats, pathlib.Path)
            self.assertIn("v1.0.0", (opt_mp / "coordinator").read_text(encoding="utf-8"))
            self.assertIn("v1.0.0", (opt_mp / "coordinator-cli").read_text(encoding="utf-8"))
            self.assertIn("sidecar-old", (opt_stats / "stats-billing-mirror").read_text(encoding="utf-8"))

            state = json.loads(pathlib.Path(str(h["state_file"])).read_text(encoding="utf-8"))
            self.assertEqual(state["stats-billing-mirror.timer"]["enabled"], "enabled")
            self.assertEqual(state["stats-billing-mirror.timer"]["active"], "active")
            self.assertEqual(state["macprovider-archive-rotate.timer"]["active"], "active")
            self.assertEqual(state["macprovider-coordinator.service"]["active"], "active")

    def test_offline_copy_delete_journal_mode_succeeds_and_records_release(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            h = self._prepare_harness(
                pathlib.Path(tmp),
                db_journal_mode="DELETE",
                healthz_fail=False,
                hold_stats_sidecar=False,
            )
            proc = self._run_remote(h)
            self.assertEqual(proc.returncode, 0, msg=proc.stderr)

            opt_mp = h["opt_mp"]
            var_updater = h["var_updater"]
            assert isinstance(opt_mp, pathlib.Path) and isinstance(var_updater, pathlib.Path)
            self.assertIn("v1.0.1", (opt_mp / "coordinator").read_text(encoding="utf-8"))
            rec = json.loads((var_updater / "coordinator-only-release.json").read_text(encoding="utf-8"))
            self.assertEqual(rec["tag"], "v1.0.1")
            self.assertEqual(rec["db_action"], "offline-copy")

    def test_pricing_txn_markers_refuse_with_exit_75_under_lock(self) -> None:
        for marker_name in (".pricing-txn", ".pricing-txn.conflict-held.1"):
            with tempfile.TemporaryDirectory() as tmp:
                h = self._prepare_harness(pathlib.Path(tmp))
                opt_mp = h["opt_mp"]
                assert isinstance(opt_mp, pathlib.Path)
                (opt_mp / marker_name).write_text("active\n", encoding="utf-8")
                proc = self._run_remote(h, db_action="skip")
                self.assertEqual(proc.returncode, 75, msg=proc.stderr)
                self.assertIn("--recover-pricing-txn", proc.stderr)
                self.assertEqual(pathlib.Path(str(h["log_file"])).exists(), False)
                self.assertIn("v1.0.0", (opt_mp / "coordinator").read_text(encoding="utf-8"))

    def test_lock_contender_does_not_delete_staged_new_files(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            h = self._prepare_harness(pathlib.Path(tmp))
            opt_mp = h["opt_mp"]
            run_lock = h["run_lock"]
            assert isinstance(opt_mp, pathlib.Path) and isinstance(run_lock, pathlib.Path)
            staged_new = opt_mp / "coordinator.new"
            staged_new.write_text("in-flight", encoding="utf-8")

            lock_file = run_lock / "malibu-station-updater.lock"
            fd = os.open(lock_file, os.O_RDWR | os.O_CREAT, 0o600)
            try:
                import fcntl

                fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
                proc = self._run_remote(h, db_action="skip")
            finally:
                os.close(fd)

            self.assertEqual(proc.returncode, 1)
            self.assertIn("could not lock", proc.stderr)
            self.assertTrue(staged_new.exists())

    def test_corrupt_backup_quick_check_aborts_db_restore_and_keeps_coordinator_stopped(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            h = self._prepare_harness(pathlib.Path(tmp), db_journal_mode="WAL", healthz_fail=True)
            db_path = h["db_path"]
            assert isinstance(db_path, pathlib.Path)
            proc = self._run_remote(
                h,
                extra_env={
                    "FAKE_MUTATE_DB_ON_RESTART": str(db_path),
                    "FAKE_CORRUPT_BAK_GLOB": f"{db_path}.bak-pre-*",
                },
            )
            self.assertNotEqual(proc.returncode, 0)
            self.assertIn("CRITICAL: DB rollback aborted", proc.stderr)
            self.assertIn("backup verification failed", proc.stderr)
            state = json.loads(pathlib.Path(str(h["state_file"])).read_text(encoding="utf-8"))
            self.assertEqual(state["macprovider-coordinator.service"]["active"], "inactive")
            # Nothing was renamed into place: the live DB is still the mutated
            # one, and no staged copy is left behind.
            conn = sqlite3.connect(str(db_path))
            val = conn.execute("SELECT val FROM items WHERE id=1").fetchone()[0]
            conn.close()
            self.assertEqual(val, "mutated_by_bad_release")
            self.assertFalse((db_path.parent / (db_path.name + ".restore.tmp")).exists())

    def test_boot_failure_that_quotes_the_flag_error_is_not_treated_as_an_old_binary(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            h = self._prepare_harness(pathlib.Path(tmp), db_journal_mode="WAL", hold_stats_sidecar=False)
            self._replace_new_coordinator(
                h,
                "#!/bin/sh\n"
                'if [ "$1" = "--validate-boot" ]; then echo "autotune feeds: note flag provided but not defined: -validate-boot" >&2; exit 1; fi\n'
                'if [ "$1" = "--validate-config" ]; then echo "config: ok"; exit 0; fi\n'
                "echo 'v1.0.1'\n",
            )
            proc = self._run_remote(h, allow_config_only=True)
            self.assertNotEqual(proc.returncode, 0)
            self.assertNotIn("predates --validate-boot", proc.stderr)
            self.assertIn("nothing was stopped", proc.stderr)

    def _replace_new_coordinator(self, h: dict[str, object], body: str) -> None:
        stage = h["stage"]
        assert isinstance(stage, pathlib.Path)
        new_coord = stage / "coordinator-linux-amd64"
        new_coord.write_text(body, encoding="utf-8")
        new_coord.chmod(0o750)
        h["coord_sha"] = hashlib.sha256(new_coord.read_bytes()).hexdigest()

    def test_boot_check_failure_aborts_before_anything_is_stopped(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            h = self._prepare_harness(pathlib.Path(tmp), db_journal_mode="WAL")
            self._replace_new_coordinator(
                h,
                "#!/bin/sh\n"
                'if [ "$1" = "--validate-boot" ]; then echo "autotune feeds: live feed rejected" >&2; exit 1; fi\n'
                "echo 'v1.0.1'\n",
            )
            proc = self._run_remote(h)
            self.assertNotEqual(proc.returncode, 0)
            self.assertIn("autotune feeds: live feed rejected", proc.stderr)
            self.assertIn("nothing was stopped", proc.stderr)
            log = pathlib.Path(str(h["log_file"]))
            calls = log.read_text(encoding="utf-8") if log.exists() else ""
            self.assertNotIn("stop macprovider-coordinator.service", calls)
            opt_mp, var_db = h["opt_mp"], h["var_db"]
            assert isinstance(opt_mp, pathlib.Path) and isinstance(var_db, pathlib.Path)
            self.assertIn("v1.0.0", (opt_mp / "coordinator").read_text(encoding="utf-8"))
            self.assertEqual(list(var_db.glob("*.bak-pre-*")), [])

    def _configure_witness(self, h: dict[str, object]) -> pathlib.Path:
        opt_mp, var_db = h["opt_mp"], h["var_db"]
        assert isinstance(opt_mp, pathlib.Path) and isinstance(var_db, pathlib.Path)
        witness_dir = var_db / "witness"
        witness_dir.mkdir()
        witness = witness_dir / "manifest-witness.json"
        witness.write_text("{}\n", encoding="utf-8")
        with (opt_mp / "coordinator.yaml").open("a", encoding="utf-8") as f:
            f.write(f"trusted_pools:\n  enabled: true\n  manifest_acceptance_witness_path: {witness}  # high-water\n")
        return witness

    def _assert_refused_before_stop(self, h: dict[str, object], proc: subprocess.CompletedProcess[str]) -> None:
        self.assertNotEqual(proc.returncode, 0)
        self.assertIn("nothing was stopped", proc.stderr)
        log = pathlib.Path(str(h["log_file"]))
        calls = log.read_text(encoding="utf-8") if log.exists() else ""
        self.assertNotIn("stop macprovider-coordinator.service", calls)
        self.assertNotIn("restart macprovider-coordinator.service", calls)
        opt_mp = h["opt_mp"]
        assert isinstance(opt_mp, pathlib.Path)
        self.assertIn("v1.0.0", (opt_mp / "coordinator").read_text(encoding="utf-8"))

    @unittest.skipIf(os.geteuid() == 0, "root ignores file modes")
    def test_unreadable_manifest_witness_aborts_before_anything_is_stopped(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            h = self._prepare_harness(pathlib.Path(tmp))
            witness = self._configure_witness(h)
            witness.chmod(0o000)
            proc = self._run_remote(h)
            self.assertIn(f"service user cannot read {witness}", proc.stderr)
            self._assert_refused_before_stop(h, proc)

    @unittest.skipIf(os.geteuid() == 0, "root ignores file modes")
    def test_unwritable_manifest_witness_directory_aborts_before_anything_is_stopped(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            h = self._prepare_harness(pathlib.Path(tmp))
            witness = self._configure_witness(h)
            witness.parent.chmod(0o500)
            try:
                proc = self._run_remote(h)
            finally:
                witness.parent.chmod(0o700)
            self.assertIn(f"service user cannot write to {witness.parent}", proc.stderr)
            self._assert_refused_before_stop(h, proc)

    def test_readable_or_missing_manifest_witness_deploys(self) -> None:
        for missing in (False, True):
            with self.subTest(missing=missing), tempfile.TemporaryDirectory() as tmp:
                h = self._prepare_harness(pathlib.Path(tmp), hold_stats_sidecar=False)
                witness = self._configure_witness(h)
                if missing:
                    witness.unlink()
                proc = self._run_remote(h)
                self.assertEqual(proc.returncode, 0, msg=proc.stderr)

    @unittest.skipIf(os.geteuid() == 0, "root ignores file modes")
    def test_overlay_manifest_witness_path_wins_over_the_base_config(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            h = self._prepare_harness(pathlib.Path(tmp), hold_stats_sidecar=False)
            self._configure_witness(h).chmod(0o000)
            root = h["root"]
            assert isinstance(root, pathlib.Path)
            overlay = root / "etc_macprovider" / "coordinator.pearl-overlays.yaml"
            overlay.write_text('trusted_pools:\n  manifest_acceptance_witness_path: ""\n', encoding="utf-8")
            proc = self._run_remote(h)
            self.assertEqual(proc.returncode, 0, msg=proc.stderr)

    @unittest.skipIf(os.geteuid() == 0, "root ignores file modes")
    def test_binary_that_checks_the_witness_itself_is_trusted(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            h = self._prepare_harness(pathlib.Path(tmp), hold_stats_sidecar=False)
            self._configure_witness(h).chmod(0o000)
            self._replace_new_coordinator(
                h,
                "#!/bin/sh\n"
                'if [ "$1" = "--validate-boot" ]; then echo "manifest witness: not used" >&2; echo "boot: ok"; exit 0; fi\n'
                "echo 'v1.0.1'\n",
            )
            proc = self._run_remote(h)
            self.assertEqual(proc.returncode, 0, msg=proc.stderr)

    def test_pre_stop_checks_run_under_the_live_unit_restrictions(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            h = self._prepare_harness(pathlib.Path(tmp), hold_stats_sidecar=False)
            self._configure_witness(h)
            proc = self._run_remote(h)
            self.assertEqual(proc.returncode, 0, msg=proc.stderr)
            runs = [json.loads(line) for line in pathlib.Path(f"{h['log_file']}.run").read_text(encoding="utf-8").splitlines()]
            self.assertEqual(len(runs), 2)
            for args in runs:
                self.assertIn("ProtectSystem=strict", args)
                self.assertIn("ProtectHome=yes", args)
                self.assertIn("ReadWritePaths=/data/a /data/b", args)
                self.assertIn("PrivateTmp=yes", args)
                self.assertIn(f"WorkingDirectory={h['opt_mp']}", args)
                # An unset property is left out, not passed on empty.
                self.assertFalse([a for a in args if a.startswith(("ReadOnlyPaths", "InaccessiblePaths"))])

    def test_manifest_witness_is_checked_as_the_service_user(self) -> None:
        body = _extract_remote_rollout_body(DEPLOY_SCRIPT.read_text(encoding="utf-8"))
        check = body[body.index('if [ -n "$witness_path" ]') : body.index('stamp="$(date')]
        self.assertIn("systemd-run", check)
        self.assertIn("-p User=macprovider -p Group=macprovider", check)

    def test_binary_without_validate_boot_falls_back_to_validate_config_with_warning(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            h = self._prepare_harness(pathlib.Path(tmp), db_journal_mode="WAL", hold_stats_sidecar=False)
            self._replace_new_coordinator(
                h,
                "#!/bin/sh\n"
                'if [ "$1" = "--validate-boot" ]; then echo "flag provided but not defined: -validate-boot" >&2; exit 2; fi\n'
                'if [ "$1" = "--validate-config" ]; then echo "config: ok"; exit 0; fi\n'
                "echo 'v1.0.1'\n",
            )
            refused = self._run_remote(h)
            self.assertNotEqual(refused.returncode, 0)
            self.assertIn("--allow-config-only-check", refused.stderr)
            self.assertIn("nothing was stopped", refused.stderr)
            calls = pathlib.Path(str(h["log_file"])).read_text(encoding="utf-8") if pathlib.Path(str(h["log_file"])).exists() else ""
            self.assertNotIn("stop macprovider-coordinator.service", calls)
        with tempfile.TemporaryDirectory() as tmp2:
            h2 = self._prepare_harness(pathlib.Path(tmp2), db_journal_mode="WAL", hold_stats_sidecar=False)
            self._replace_new_coordinator(
                h2,
                "#!/bin/sh\n"
                'if [ "$1" = "--validate-boot" ]; then echo "flag provided but not defined: -validate-boot" >&2; exit 2; fi\n'
                'if [ "$1" = "--validate-config" ]; then echo "config: ok"; exit 0; fi\n'
                "echo 'v1.0.1'\n",
            )
            proc = self._run_remote(h2, allow_config_only=True)
            self.assertEqual(proc.returncode, 0, msg=proc.stderr)
            self.assertIn("predates --validate-boot", proc.stderr)

    def test_unchanged_database_rollback_skips_quick_check_and_restore(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            h = self._prepare_harness(pathlib.Path(tmp), db_journal_mode="WAL", healthz_fail=True)
            db_path = h["db_path"]
            assert isinstance(db_path, pathlib.Path)
            # A corrupt backup would abort a restore; the fast path must never read it.
            inode_before = db_path.stat().st_ino
            proc = self._run_remote(h, extra_env={"FAKE_CORRUPT_BAK_GLOB": f"{db_path}.bak-pre-*"})
            self.assertNotEqual(proc.returncode, 0)
            self.assertIn("unchanged since backup; not restored", proc.stderr)
            self.assertNotIn("backup verification failed", proc.stderr)
            self.assertEqual(db_path.stat().st_ino, inode_before)
            self.assertFalse((db_path.parent / (db_path.name + ".restore.tmp")).exists())
            self.assertNotIn("CRITICAL", proc.stderr)
            state = json.loads(pathlib.Path(str(h["state_file"])).read_text(encoding="utf-8"))
            self.assertEqual(state["macprovider-coordinator.service"]["active"], "active")
            opt_mp = h["opt_mp"]
            assert isinstance(opt_mp, pathlib.Path)
            self.assertIn("v1.0.0", (opt_mp / "coordinator").read_text(encoding="utf-8"))

    def test_mutated_database_still_restores_from_backup(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            h = self._prepare_harness(pathlib.Path(tmp), db_journal_mode="WAL", healthz_fail=True)
            db_path = h["db_path"]
            assert isinstance(db_path, pathlib.Path)
            proc = self._run_remote(h, extra_env={"FAKE_MUTATE_DB_ON_RESTART": str(db_path)})
            self.assertNotEqual(proc.returncode, 0)
            self.assertNotIn("coordinator.db unchanged since backup", proc.stderr)
            conn = sqlite3.connect(str(db_path))
            val = conn.execute("SELECT val FROM items WHERE id=1").fetchone()[0]
            conn.close()
            self.assertEqual(val, "before")

    def test_db_writer_units_are_quiesced_and_read_only_watchers_are_not(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            h = self._prepare_harness(pathlib.Path(tmp), db_journal_mode="WAL", hold_stats_sidecar=False)
            state_file = pathlib.Path(str(h["state_file"]))
            state = json.loads(state_file.read_text(encoding="utf-8"))
            for unit in ("stats-billing-mirror.timer", "macprovider-monitor.timer", "malibu-kpi-watchdog.timer"):
                state[unit] = {"active": "active", "enabled": "enabled"}
            state_file.write_text(json.dumps(state), encoding="utf-8")
            proc = self._run_remote(h)
            self.assertEqual(proc.returncode, 0, msg=proc.stderr)
            calls = pathlib.Path(str(h["log_file"])).read_text(encoding="utf-8")
            self.assertIn("stop stats-billing-mirror.timer", calls)
            self.assertIn("start stats-billing-mirror.timer", calls)
            # Read-only watchers (outage alerting) keep running through a deploy.
            for unit in ("macprovider-monitor.timer", "malibu-kpi-watchdog.timer"):
                self.assertNotIn(f"stop {unit}", calls)
            state = json.loads(state_file.read_text(encoding="utf-8"))
            self.assertEqual(state["stats-billing-mirror.timer"]["active"], "active")

    def test_writer_holding_the_lock_is_waited_for_and_its_commit_is_in_the_backup(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            h = self._prepare_harness(pathlib.Path(tmp), db_journal_mode="WAL", hold_stats_sidecar=False)
            db_path = h["db_path"]
            assert isinstance(db_path, pathlib.Path)
            # A writer outside systemd (for example a cron job) commits while the
            # deploy is running. The copy must either exclude it or include it
            # whole, never fail the "modified during offline copy" check.
            writer = subprocess.Popen(
                [
                    sys.executable,
                    "-c",
                    "import sqlite3, time\n"
                    "for i in range(40):\n"
                    "    c = sqlite3.connect(%r, timeout=10)\n"
                    "    c.execute(\"INSERT INTO items (val) VALUES ('cron')\")\n"
                    "    c.commit(); c.close(); time.sleep(0.05)\n" % str(db_path),
                ]
            )
            try:
                proc = self._run_remote(h)
            finally:
                writer.wait(timeout=30)
            self.assertNotIn("modified during offline copy", proc.stderr)
            self.assertEqual(proc.returncode, 0, msg=proc.stderr)
            baks = list(db_path.parent.glob("coordinator.db.bak-pre-*"))
            self.assertEqual(len(baks), 1)
            conn = sqlite3.connect(f"file:{baks[0]}?mode=ro", uri=True)
            self.assertEqual(conn.execute("PRAGMA integrity_check").fetchone()[0], "ok")
            conn.close()

    def _install_staged_release_as_live(self, h: dict[str, object]) -> None:
        stage, opt_mp, opt_stats = h["stage"], h["opt_mp"], h["opt_stats"]
        assert isinstance(stage, pathlib.Path) and isinstance(opt_mp, pathlib.Path) and isinstance(opt_stats, pathlib.Path)
        shutil.copy2(stage / "coordinator-linux-amd64", opt_mp / "coordinator")
        shutil.copy2(stage / "coordinator-cli-linux-amd64", opt_mp / "coordinator-cli")
        shutil.copy2(stage / "stats-billing-mirror-linux-amd64", opt_stats / "stats-billing-mirror")
        var_updater = h["var_updater"]
        assert isinstance(var_updater, pathlib.Path)
        (var_updater / "coordinator-only-release.json").write_text(
            json.dumps(
                {
                    "tag": "v1.0.1",
                    "commit": "a" * 40,
                    "coordinator_sha256": h["coord_sha"],
                    "coordinator_cli_sha256": h["cli_sha"],
                }
            ),
            encoding="utf-8",
        )

    def _systemctl_calls(self, h: dict[str, object]) -> str:
        log = pathlib.Path(str(h["log_file"]))
        return log.read_text(encoding="utf-8") if log.exists() else ""

    def test_already_live_release_is_a_noop_under_the_lock(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            h = self._prepare_harness(pathlib.Path(tmp), db_journal_mode="WAL")
            self._install_staged_release_as_live(h)
            proc = self._run_remote(h, db_action="offline-copy")
            self.assertEqual(proc.returncode, 0, msg=proc.stderr)
            self.assertIn(
                "already at v1.0.1 (" + "a" * 40 + "); skipping restart (pass --force-redeploy to override)",
                proc.stderr,
            )
            self.assertNotIn("Failure detected", proc.stderr)
            calls = self._systemctl_calls(h)
            self.assertNotIn("stop ", calls)
            self.assertNotIn("restart ", calls)
            opt_mp, opt_stats, var_db, var_updater, stage = (
                h["opt_mp"], h["opt_stats"], h["var_db"], h["var_updater"], h["stage"]
            )
            assert isinstance(opt_mp, pathlib.Path) and isinstance(opt_stats, pathlib.Path)
            assert isinstance(var_db, pathlib.Path) and isinstance(var_updater, pathlib.Path)
            assert isinstance(stage, pathlib.Path)
            # No duplicate offline copy, no binary backups, nothing left staged.
            self.assertEqual(list(var_db.glob("*.bak-pre-*")), [])
            self.assertEqual(list(opt_mp.glob("*.bak-pre-*")), [])
            self.assertEqual(list(opt_stats.glob("*.bak-pre-*")), [])
            self.assertEqual(list(opt_mp.glob("*.new")), [])
            self.assertEqual(list(opt_stats.glob("*.new")), [])
            self.assertFalse(stage.exists())
            rec = json.loads((var_updater / "coordinator-only-release.json").read_text(encoding="utf-8"))
            self.assertNotIn("installed_at", rec)
            self.assertEqual(
                json.loads(proc.stdout.strip().splitlines()[-1]),
                {"result": "already_live", "tag": "v1.0.1", "commit": "a" * 40, "embedded_version": "v1.0.1"},
            )
            # The --validate-boot check was never run either.
            self.assertFalse(pathlib.Path(f"{h['log_file']}.run").exists())

    def test_force_redeploy_reinstalls_and_restarts_an_already_live_release(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            h = self._prepare_harness(pathlib.Path(tmp), db_journal_mode="WAL")
            self._install_staged_release_as_live(h)
            proc = self._run_remote(h, db_action="offline-copy", force_redeploy=True)
            self.assertEqual(proc.returncode, 0, msg=proc.stderr)
            self.assertNotIn("skipping restart", proc.stderr)
            calls = self._systemctl_calls(h)
            self.assertIn("stop macprovider-coordinator.service", calls)
            self.assertIn("restart macprovider-coordinator.service", calls)
            var_db, var_updater = h["var_db"], h["var_updater"]
            assert isinstance(var_db, pathlib.Path) and isinstance(var_updater, pathlib.Path)
            self.assertEqual(len(list(var_db.glob("coordinator.db.bak-pre-v1.0.1-*"))), 1)
            rec = json.loads((var_updater / "coordinator-only-release.json").read_text(encoding="utf-8"))
            self.assertEqual(rec["tag"], "v1.0.1")

    def test_partially_live_release_is_not_skipped(self) -> None:
        # Each case leaves exactly one thing different from the target release.
        def sidecar_differs(h: dict[str, object]) -> dict[str, str]:
            opt_stats = h["opt_stats"]
            assert isinstance(opt_stats, pathlib.Path)
            (opt_stats / "stats-billing-mirror").write_text("#!/bin/sh\necho 'sidecar-old'\n", encoding="utf-8")
            return {}

        def cli_differs(h: dict[str, object]) -> dict[str, str]:
            opt_mp = h["opt_mp"]
            assert isinstance(opt_mp, pathlib.Path)
            (opt_mp / "coordinator-cli").write_text("#!/bin/sh\necho 'v1.0.0'\n", encoding="utf-8")
            return {}

        def old_version_running(h: dict[str, object]) -> dict[str, str]:
            return {"FAKE_HEALTHZ_VERSION": "v1.0.0"}

        def healthz_down(h: dict[str, object]) -> dict[str, str]:
            return {"FAKE_HEALTHZ_FAIL": "1"}

        def coordinator_differs(h: dict[str, object]) -> dict[str, str]:
            opt_mp = h["opt_mp"]
            assert isinstance(opt_mp, pathlib.Path)
            (opt_mp / "coordinator").write_text("#!/bin/sh\necho 'v1.0.0'\n", encoding="utf-8")
            return {}

        def running_exe_deleted(h: dict[str, object]) -> dict[str, str]:
            proc_dir, opt_mp = h["proc"], h["opt_mp"]
            assert isinstance(proc_dir, pathlib.Path) and isinstance(opt_mp, pathlib.Path)
            exe = proc_dir / "4242" / "exe"
            exe.unlink()
            exe.symlink_to(f"{opt_mp / 'coordinator'} (deleted)")
            return {}

        def running_exe_other_binary(h: dict[str, object]) -> dict[str, str]:
            proc_dir, opt_mp = h["proc"], h["opt_mp"]
            assert isinstance(proc_dir, pathlib.Path) and isinstance(opt_mp, pathlib.Path)
            exe = proc_dir / "4242" / "exe"
            exe.unlink()
            exe.symlink_to(opt_mp / "coordinator-cli")
            return {}

        def listener_is_another_process(h: dict[str, object]) -> dict[str, str]:
            return {"FAKE_LISTENER_PID": "999"}

        def listener_name_hides_pid(h: dict[str, object]) -> dict[str, str]:
            return {"FAKE_SS_SPLIT_LINE": "1"}

        def unit_not_running(h: dict[str, object]) -> dict[str, str]:
            state_file = pathlib.Path(str(h["state_file"]))
            state = json.loads(state_file.read_text(encoding="utf-8"))
            state["macprovider-coordinator.service"]["active"] = "inactive"
            state_file.write_text(json.dumps(state), encoding="utf-8")
            return {}

        def stale_release_record(h: dict[str, object]) -> dict[str, str]:
            var_updater = h["var_updater"]
            assert isinstance(var_updater, pathlib.Path)
            (var_updater / "coordinator-only-release.json").write_text('{"tag": "v1.0.0"}', encoding="utf-8")
            return {}

        def missing_release_record(h: dict[str, object]) -> dict[str, str]:
            var_updater = h["var_updater"]
            assert isinstance(var_updater, pathlib.Path)
            (var_updater / "coordinator-only-release.json").unlink()
            return {}

        def symlinked_binary(h: dict[str, object]) -> dict[str, str]:
            opt_mp = h["opt_mp"]
            assert isinstance(opt_mp, pathlib.Path)
            real = opt_mp / "coordinator-cli.real"
            (opt_mp / "coordinator-cli").rename(real)
            (opt_mp / "coordinator-cli").symlink_to(real)
            return {}

        def group_writable_binary(h: dict[str, object]) -> dict[str, str]:
            opt_mp = h["opt_mp"]
            assert isinstance(opt_mp, pathlib.Path)
            (opt_mp / "coordinator-cli").chmod(0o770)
            return {}

        for label, mutate in (
            ("sidecar", sidecar_differs),
            ("cli", cli_differs),
            ("coordinator", coordinator_differs),
            ("version", old_version_running),
            ("healthz", healthz_down),
            ("exe-deleted", running_exe_deleted),
            ("exe-other", running_exe_other_binary),
            ("listener", listener_is_another_process),
            ("listener-split-line", listener_name_hides_pid),
            ("unit", unit_not_running),
            ("record-stale", stale_release_record),
            ("record-missing", missing_release_record),
            ("symlink", symlinked_binary),
            ("group-writable", group_writable_binary),
        ):
            with self.subTest(case=label), tempfile.TemporaryDirectory() as tmp:
                h = self._prepare_harness(pathlib.Path(tmp), db_journal_mode="WAL")
                self._install_staged_release_as_live(h)
                extra_env = mutate(h)
                proc = self._run_remote(h, db_action="offline-copy", extra_env=extra_env)
                self.assertNotIn("skipping restart", proc.stderr)
                self.assertIn("stop macprovider-coordinator.service", self._systemctl_calls(h))

    def test_release_that_adds_routed_rate_card_rows_is_not_skipped(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            h = self._prepare_harness(pathlib.Path(tmp), db_journal_mode="WAL")
            self._install_staged_release_as_live(h)
            opt_mp, stage = h["opt_mp"], h["stage"]
            assert isinstance(opt_mp, pathlib.Path) and isinstance(stage, pathlib.Path)
            live_yaml = opt_mp / "coordinator.yaml"
            live_yaml.write_text(RoutedRateCardSyncTest.BASE_YAML, encoding="utf-8")
            (stage / "release-coordinator.yaml").write_text(RoutedRateCardSyncTest.RELEASE_WITH_ADD, encoding="utf-8")
            shutil.copy2(REPO_ROOT / "scripts" / "ops" / "sync_routed_rate_card.py", stage / "sync_routed_rate_card.py")
            proc = self._run_remote(h, db_action="skip")
            self.assertEqual(proc.returncode, 0, msg=proc.stderr)
            self.assertNotIn("skipping restart", proc.stderr)
            self.assertIn("beta/model-b:", live_yaml.read_text(encoding="utf-8"))
            self.assertIn("restart macprovider-coordinator.service", self._systemctl_calls(h))

    def test_crash_loop_is_detected_without_waiting_for_the_full_health_timeout(self) -> None:
        import time

        with tempfile.TemporaryDirectory() as tmp:
            h = self._prepare_harness(pathlib.Path(tmp), db_journal_mode="WAL", healthz_fail=True)
            started = time.monotonic()
            proc = self._run_remote(h, health_timeout="60", extra_env={"FAKE_CRASHLOOP": "1"})
            elapsed = time.monotonic() - started
            self.assertNotEqual(proc.returncode, 0)
            self.assertIn("crash-looping", proc.stderr)
            self.assertLess(elapsed, 30, msg=f"waited {elapsed:.1f}s")
            opt_mp = h["opt_mp"]
            assert isinstance(opt_mp, pathlib.Path)
            self.assertIn("v1.0.0", (opt_mp / "coordinator").read_text(encoding="utf-8"))

    def test_restore_never_writes_through_a_planted_restore_tmp_symlink(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            h = self._prepare_harness(pathlib.Path(tmp), db_journal_mode="WAL", healthz_fail=True)
            db_path = h["db_path"]
            assert isinstance(db_path, pathlib.Path)
            victim = pathlib.Path(tmp) / "victim.txt"
            victim.write_text("untouched", encoding="utf-8")
            (db_path.parent / (db_path.name + ".restore.tmp")).symlink_to(victim)
            proc = self._run_remote(h, extra_env={"FAKE_MUTATE_DB_ON_RESTART": str(db_path)})
            self.assertNotEqual(proc.returncode, 0)
            self.assertEqual(victim.read_text(encoding="utf-8"), "untouched")
            conn = sqlite3.connect(str(db_path))
            val = conn.execute("SELECT val FROM items WHERE id=1").fetchone()[0]
            conn.close()
            self.assertEqual(val, "before")

    def test_backup_is_never_written_through_a_symlink(self) -> None:
        body = DEPLOY_SCRIPT.read_text(encoding="utf-8")
        self.assertNotIn("shutil.copy2(db, bak)", body)
        self.assertNotIn('cp -p "$db_bak"', body)
        self.assertNotIn('chmod 0600 "$db_bak"', body)
        self.assertNotIn("fix_sidecar_owners", body)

    def test_writer_keeping_its_connection_open_does_not_block_the_copy(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            h = self._prepare_harness(pathlib.Path(tmp), db_journal_mode="WAL", hold_stats_sidecar=False)
            db_path = h["db_path"]
            assert isinstance(db_path, pathlib.Path)
            stop_file = pathlib.Path(tmp) / "stop-writer"
            writer = subprocess.Popen(
                [
                    sys.executable,
                    "-c",
                    "import os, sqlite3, time\n"
                    "c = sqlite3.connect(%r, timeout=10, isolation_level=None)\n"
                    "while not os.path.exists(%r):\n"
                    "    c.execute(\"INSERT INTO items (val) VALUES ('hot')\")\n"
                    "    time.sleep(0.005)\n"
                    "c.close()\n" % (str(db_path), str(stop_file)),
                ]
            )
            try:
                proc = self._run_remote(h)
            finally:
                stop_file.write_text("x", encoding="utf-8")
                writer.wait(timeout=30)
            self.assertNotIn("modified during offline copy", proc.stderr)
            self.assertEqual(proc.returncode, 0, msg=proc.stderr)
            baks = list(db_path.parent.glob("coordinator.db.bak-pre-*"))
            self.assertEqual(len(baks), 1)
            conn = sqlite3.connect(f"file:{baks[0]}?mode=ro", uri=True)
            self.assertEqual(conn.execute("PRAGMA integrity_check").fetchone()[0], "ok")
            conn.close()

    def test_change_hidden_from_inode_size_and_mtime_is_still_restored(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            h = self._prepare_harness(pathlib.Path(tmp), db_journal_mode="WAL", healthz_fail=True)
            db_path = h["db_path"]
            assert isinstance(db_path, pathlib.Path)
            proc = self._run_remote(
                h,
                extra_env={"FAKE_MUTATE_DB_ON_RESTART": str(db_path), "FAKE_MUTATE_KEEP_STAT": "1"},
            )
            self.assertNotEqual(proc.returncode, 0)
            self.assertNotIn("coordinator.db unchanged since backup", proc.stderr)
            conn = sqlite3.connect(str(db_path))
            val = conn.execute("SELECT val FROM items WHERE id=1").fetchone()[0]
            conn.close()
            self.assertEqual(val, "before")


class RoutedRateCardSyncTest(unittest.TestCase):
    BASE_YAML = (
        "billing:\n"
        "  ceiling_restatement_enabled: false\n"
        "  # existing comment\n"
        "  routed_rate_card:\n"
        "    alpha/model-a:\n"
        "      prompt_credits_per_mtok: 100\n"
        "      prompt_cache_hit_credits_per_mtok: 20\n"
        "      completion_credits_per_mtok: 300\n"
        "settlement:\n"
        "  enabled: true\n"
    )
    RELEASE_WITH_ADD = (
        "billing:\n"
        "  routed_rate_card:\n"
        "    alpha/model-a:\n"
        "      prompt_credits_per_mtok: 100\n"
        "      prompt_cache_hit_credits_per_mtok: 20\n"
        "      completion_credits_per_mtok: 300\n"
        "    beta/model-b:\n"
        "      prompt_credits_per_mtok: 500\n"
        "      prompt_cache_hit_credits_per_mtok: 50\n"
        "      completion_credits_per_mtok: 1500\n"
        "admission:\n"
        "  provisional_pool_max: 100\n"
    )

    def _helper(self):
        ops_dir = str(REPO_ROOT / "scripts" / "ops")
        if ops_dir not in sys.path:
            sys.path.insert(0, ops_dir)
        import sync_routed_rate_card as mod
        return mod

    def test_additive_sync_noop_and_divergent_preserved(self) -> None:
        mod = self._helper()
        merged, summary = mod.apply_additive_sync(self.RELEASE_WITH_ADD, self.BASE_YAML)
        self.assertEqual(summary["additive_models"], ["beta/model-b"])
        self.assertEqual(summary["divergent_models"], [])
        self.assertIn("  # existing comment\n", merged)
        self.assertIn("settlement:\n  enabled: true\n", merged)
        self.assertIn("    beta/model-b:\n      prompt_credits_per_mtok: 500\n", merged)

        # Already synced -> byte-identical no-op.
        noop_text, noop_sum = mod.apply_additive_sync(self.RELEASE_WITH_ADD, merged)
        self.assertEqual(noop_sum["additive_count"], 0)
        self.assertEqual(noop_text, merged)

        # Divergent existing row stays untouched while new additive rows are appended.
        div_rel = self.RELEASE_WITH_ADD.replace("prompt_credits_per_mtok: 100", "prompt_credits_per_mtok: 999")
        div_merged, div_sum = mod.apply_additive_sync(div_rel, self.BASE_YAML)
        self.assertEqual(div_sum["additive_models"], ["beta/model-b"])
        self.assertEqual(div_sum["divergent_models"], ["alpha/model-a"])
        self.assertIn("prompt_credits_per_mtok: 100", div_merged)
        self.assertNotIn("prompt_credits_per_mtok: 999", div_merged)

    def test_rejects_malformed_and_invalid_rate_cards(self) -> None:
        mod = self._helper()
        bad_docs = [
            "settlement:\n  enabled: true\n",  # missing billing
            "billing:\n  foo: 1\n",  # missing routed_rate_card
            self.BASE_YAML.replace("alpha/model-a:", "malibu/model-a:"),  # forbidden prefix
            self.BASE_YAML.replace("alpha/model-a:", "default:"),  # forbidden default key
            self.BASE_YAML.replace("prompt_cache_hit_credits_per_mtok: 20", "prompt_cache_hit_credits_per_mtok: 200"),  # cache > prompt
            self.BASE_YAML.replace("alpha/model-a:", "Alpha/Model-A:"),  # uppercase
            self.BASE_YAML.replace("alpha/model-a:", "alpha/model:a:"),  # colon rejected (catalog-release.py parity)
            self.BASE_YAML.replace("      prompt_cache_hit_credits_per_mtok: 20\n", ""),  # omitted cache rate rejected
            self.BASE_YAML.replace("prompt_credits_per_mtok: 100", "prompt_credits_per_mtok: 0100"),  # leading zero octal
            self.BASE_YAML.replace("prompt_credits_per_mtok: 100", "prompt_credits_per_mtok: 100#000"),  # unspaced '#'
            self.BASE_YAML + "# ok\u2028    evil/x:\n",  # Unicode line separator
            self.BASE_YAML.replace(
                "settlement:\n",
                "    alpha/model-a:\n      prompt_credits_per_mtok: 1\n      prompt_cache_hit_credits_per_mtok: 0\n      completion_credits_per_mtok: 2\nsettlement:\n",
            ),  # duplicate model
            self.BASE_YAML + "billing:\n  routed_rate_card: {}\n",  # duplicate billing after settlement
            self.BASE_YAML.replace(
                "settlement:\n",
                "  other_key: true\n  routed_rate_card: {}\nsettlement:\n",
            ),  # duplicate routed_rate_card after sibling key
            self.BASE_YAML.replace("      prompt_credits_per_mtok: 100", "\tprompt_credits_per_mtok: 100"),  # tab
            self.BASE_YAML.replace("prompt_credits_per_mtok: 100", "prompt_credits_per_mtok: &a 100"),  # anchor
        ]
        for idx, doc in enumerate(bad_docs):
            with self.subTest(case=idx), self.assertRaises(ValueError):
                mod.parse_routed_rate_card(doc)

        # Valid parity cases: '+' in model id, flow-empty live card, and missing section in older release YAML.
        plus_rel = self.RELEASE_WITH_ADD.replace("beta/model-b:", "beta/model+b:")
        plus_merged, plus_sum = mod.apply_additive_sync(plus_rel, self.BASE_YAML)
        self.assertEqual(plus_sum["additive_models"], ["beta/model+b"])
        self.assertIn("    beta/model+b:\n", plus_merged)

        flow_live = "billing:\n  routed_rate_card: {}\nsettlement:\n  enabled: true\n"
        flow_merged, flow_sum = mod.apply_additive_sync(self.RELEASE_WITH_ADD, flow_live)
        self.assertEqual(flow_sum["additive_models"], ["alpha/model-a", "beta/model-b"])
        self.assertIn("billing:\n  routed_rate_card:\n    alpha/model-a:\n", flow_merged)
        self.assertNotIn("routed_rate_card: {}", flow_merged)

        old_rel = "settlement:\n  enabled: true\n"
        old_merged, old_sum = mod.apply_additive_sync(old_rel, self.BASE_YAML)
        self.assertEqual(old_sum["additive_count"], 0)
        self.assertEqual(old_merged, self.BASE_YAML)
        # Empty/absent release rate card also skips live parse during emergency rollbacks.
        old_live_doc = "---\nsettlement:\n  enabled: true\n"
        old_merged2, old_sum2 = mod.apply_additive_sync(old_rel, old_live_doc)
        self.assertEqual(old_sum2["additive_count"], 0)
        self.assertEqual(old_merged2, old_live_doc)
        # Non-empty release still fails closed when live YAML has a --- marker or lacks billing.routed_rate_card.
        with self.assertRaises(ValueError):
            mod.compute_sync(self.RELEASE_WITH_ADD, old_live_doc)

    def test_dry_run_remote_reader_oneliner_and_json_output(self) -> None:
        script_text = DEPLOY_SCRIPT.read_text(encoding="utf-8")
        marker = "if ssh \"$host\" 'sudo python3 -c "
        self.assertIn(marker, script_text)
        line = next(l for l in script_text.splitlines() if marker in l)
        start = line.index("python3 -c ")
        end = line.index("' >\"$live_yaml_local\"")
        cmd = line[start:end]
        with tempfile.TemporaryDirectory() as tmp:
            tmp_path = pathlib.Path(tmp)
            live_yaml = tmp_path / "coordinator.yaml"
            live_yaml.write_text(self.BASE_YAML, encoding="utf-8")
            rel_yaml = tmp_path / "release.yaml"
            rel_yaml.write_text(self.RELEASE_WITH_ADD, encoding="utf-8")
            out_yaml = tmp_path / "fetched.yaml"
            patched_cmd = cmd.replace("/opt/macprovider/coordinator.yaml", str(live_yaml))
            proc = subprocess.run(["sh", "-c", patched_cmd], capture_output=True, check=False)
            self.assertEqual(proc.returncode, 0, msg=proc.stderr)
            out_yaml.write_bytes(proc.stdout)
            self.assertEqual(out_yaml.read_text(encoding="utf-8"), self.BASE_YAML)
            diff_proc = subprocess.run(
                [
                    "python3",
                    str(REPO_ROOT / "scripts" / "ops" / "sync_routed_rate_card.py"),
                    "diff",
                    "--release",
                    str(rel_yaml),
                    "--live",
                    str(out_yaml),
                ],
                capture_output=True,
                text=True,
                check=False,
            )
            self.assertEqual(diff_proc.returncode, 0, msg=diff_proc.stderr)
            info = json.loads(diff_proc.stdout)
            self.assertEqual(info["additive_models"], ["beta/model-b"])

    def test_remote_rollout_syncs_validates_preserves_mode_and_rolls_back(self) -> None:
        harness = RemoteRolloutExecutionTest()
        helper_src = REPO_ROOT / "scripts" / "ops" / "sync_routed_rate_card.py"

        # 1. Additive sync succeeds, preserves 0640 mode, passes staged YAML to --validate-boot, creates backup.
        with tempfile.TemporaryDirectory() as tmp:
            h = harness._prepare_harness(pathlib.Path(tmp), db_journal_mode="WAL", hold_stats_sidecar=False)
            opt_mp, stage = h["opt_mp"], h["stage"]
            assert isinstance(opt_mp, pathlib.Path) and isinstance(stage, pathlib.Path)
            live_yaml = opt_mp / "coordinator.yaml"
            live_yaml.write_text(self.BASE_YAML, encoding="utf-8")
            live_yaml.chmod(0o640)
            (stage / "release-coordinator.yaml").write_text(self.RELEASE_WITH_ADD, encoding="utf-8")
            shutil.copy2(helper_src, stage / "sync_routed_rate_card.py")

            proc = harness._run_remote(h, db_action="skip")
            self.assertEqual(proc.returncode, 0, msg=proc.stderr)
            self.assertIn("Staged additive billing.routed_rate_card row(s): beta/model-b", proc.stderr)
            self.assertIn("beta/model-b:", live_yaml.read_text(encoding="utf-8"))
            self.assertEqual(live_yaml.stat().st_mode & 0o777, 0o640)
            self.assertEqual(len(list(opt_mp.glob("coordinator.yaml.bak-pre-*"))), 1)
            runs = pathlib.Path(f"{h['log_file']}.run").read_text(encoding="utf-8")
            self.assertIn("coordinator.yaml.sync.tmp", runs)

        # 2. No-op when already synced: no backup created, live YAML untouched.
        with tempfile.TemporaryDirectory() as tmp:
            h = harness._prepare_harness(pathlib.Path(tmp), db_journal_mode="WAL", hold_stats_sidecar=False)
            opt_mp, stage = h["opt_mp"], h["stage"]
            assert isinstance(opt_mp, pathlib.Path) and isinstance(stage, pathlib.Path)
            live_yaml = opt_mp / "coordinator.yaml"
            live_yaml.write_text(self.RELEASE_WITH_ADD, encoding="utf-8")
            live_yaml.chmod(0o640)
            (stage / "release-coordinator.yaml").write_text(self.RELEASE_WITH_ADD, encoding="utf-8")
            shutil.copy2(helper_src, stage / "sync_routed_rate_card.py")

            proc = harness._run_remote(h, db_action="skip")
            self.assertEqual(proc.returncode, 0, msg=proc.stderr)
            self.assertNotIn("Staged additive", proc.stderr)
            self.assertEqual(list(opt_mp.glob("coordinator.yaml.bak-pre-*")), [])

        # 3. --validate-boot failure aborts BEFORE touching live YAML or stopping the coordinator.
        with tempfile.TemporaryDirectory() as tmp:
            h = harness._prepare_harness(pathlib.Path(tmp), db_journal_mode="WAL", hold_stats_sidecar=False)
            opt_mp, stage = h["opt_mp"], h["stage"]
            assert isinstance(opt_mp, pathlib.Path) and isinstance(stage, pathlib.Path)
            live_yaml = opt_mp / "coordinator.yaml"
            live_yaml.write_text(self.BASE_YAML, encoding="utf-8")
            live_yaml.chmod(0o640)
            (stage / "release-coordinator.yaml").write_text(self.RELEASE_WITH_ADD, encoding="utf-8")
            shutil.copy2(helper_src, stage / "sync_routed_rate_card.py")
            harness._replace_new_coordinator(
                h,
                "#!/bin/sh\n"
                'if [ "$1" = "--validate-boot" ]; then echo "bad rate card" >&2; exit 1; fi\n'
                "echo 'v1.0.1'\n",
            )
            proc = harness._run_remote(h, db_action="skip")
            self.assertNotEqual(proc.returncode, 0)
            self.assertEqual(live_yaml.read_text(encoding="utf-8"), self.BASE_YAML)
            self.assertEqual(list(opt_mp.glob("coordinator.yaml.bak-pre-*")), [])
            self.assertFalse((opt_mp / "coordinator.yaml.sync.tmp").exists())

        # 4. Healthz failure after commit rolls back coordinator.yaml (bytes + mode) AND binaries.
        with tempfile.TemporaryDirectory() as tmp:
            h = harness._prepare_harness(pathlib.Path(tmp), db_journal_mode="WAL", healthz_fail=True, hold_stats_sidecar=False)
            opt_mp, stage = h["opt_mp"], h["stage"]
            assert isinstance(opt_mp, pathlib.Path) and isinstance(stage, pathlib.Path)
            live_yaml = opt_mp / "coordinator.yaml"
            live_yaml.write_text(self.BASE_YAML, encoding="utf-8")
            live_yaml.chmod(0o640)
            (stage / "release-coordinator.yaml").write_text(self.RELEASE_WITH_ADD, encoding="utf-8")
            shutil.copy2(helper_src, stage / "sync_routed_rate_card.py")

            proc = harness._run_remote(h, db_action="skip")
            self.assertNotEqual(proc.returncode, 0)
            self.assertIn(f"restored {live_yaml}", proc.stderr)
            self.assertEqual(live_yaml.read_text(encoding="utf-8"), self.BASE_YAML)
            self.assertEqual(live_yaml.stat().st_mode & 0o777, 0o640)
            self.assertIn("v1.0.0", (opt_mp / "coordinator").read_text(encoding="utf-8"))
            state_ok = json.loads(pathlib.Path(str(h["state_file"])).read_text(encoding="utf-8"))
            self.assertEqual(state_ok["macprovider-coordinator.service"]["active"], "active")

        # 5. Corrupt YAML backup on db_action=skip explicitly stops the service and logs YAML rollback abort.
        with tempfile.TemporaryDirectory() as tmp:
            h = harness._prepare_harness(pathlib.Path(tmp), db_journal_mode="WAL", healthz_fail=True, hold_stats_sidecar=False)
            opt_mp, stage = h["opt_mp"], h["stage"]
            assert isinstance(opt_mp, pathlib.Path) and isinstance(stage, pathlib.Path)
            live_yaml = opt_mp / "coordinator.yaml"
            live_yaml.write_text(self.BASE_YAML, encoding="utf-8")
            live_yaml.chmod(0o640)
            (stage / "release-coordinator.yaml").write_text(self.RELEASE_WITH_ADD, encoding="utf-8")
            shutil.copy2(helper_src, stage / "sync_routed_rate_card.py")

            proc = harness._run_remote(
                h,
                db_action="skip",
                extra_env={
                    "FAKE_MUTATE_DB_ON_RESTART": str(h["db_path"]),
                    "FAKE_CORRUPT_BAK_GLOB": f"{opt_mp}/coordinator.yaml.bak-pre-*",
                },
            )
            self.assertNotEqual(proc.returncode, 0)
            self.assertIn("CRITICAL: coordinator.yaml rollback aborted", proc.stderr)
            self.assertNotIn("DB rollback aborted", proc.stderr)
            state = json.loads(pathlib.Path(str(h["state_file"])).read_text(encoding="utf-8"))
            self.assertEqual(state["macprovider-coordinator.service"]["active"], "inactive")

        # 6. Concurrent live YAML edit before commit fails cleanly without replacing YAML or creating a backup.
        with tempfile.TemporaryDirectory() as tmp:
            h = harness._prepare_harness(pathlib.Path(tmp), db_journal_mode="WAL", hold_stats_sidecar=False)
            opt_mp, stage = h["opt_mp"], h["stage"]
            assert isinstance(opt_mp, pathlib.Path) and isinstance(stage, pathlib.Path)
            live_yaml = opt_mp / "coordinator.yaml"
            live_yaml.write_text(self.BASE_YAML, encoding="utf-8")
            live_yaml.chmod(0o640)
            (stage / "release-coordinator.yaml").write_text(self.RELEASE_WITH_ADD, encoding="utf-8")
            shutil.copy2(helper_src, stage / "sync_routed_rate_card.py")
            # Mutate live_yaml during --validate-boot to simulate a concurrent edit between stage and commit.
            concurrent_yaml = self.BASE_YAML + "# concurrent edit\n"
            harness._replace_new_coordinator(
                h,
                "#!/bin/sh\n"
                f'if [ "$1" = "--validate-boot" ]; then printf "%s\\n" "# concurrent edit" >> "{live_yaml}"; echo "boot: ok"; exit 0; fi\n'
                "echo 'v1.0.1'\n",
            )
            proc = harness._run_remote(h, db_action="skip")
            self.assertNotEqual(proc.returncode, 0)
            self.assertIn("changed concurrently since staging", proc.stderr)
            self.assertIn("failed to commit synced", proc.stderr)
            self.assertIn("live YAML was not replaced", proc.stderr)
            self.assertEqual(live_yaml.read_text(encoding="utf-8"), concurrent_yaml)
            self.assertEqual(list(opt_mp.glob("coordinator.yaml.bak-pre-*")), [])
            self.assertIn("v1.0.0", (opt_mp / "coordinator").read_text(encoding="utf-8"))
            state = json.loads(pathlib.Path(str(h["state_file"])).read_text(encoding="utf-8"))
            self.assertEqual(state["macprovider-coordinator.service"]["active"], "active")


class CoordinatorLiveStateHelperTest(unittest.TestCase):
    def _sha(self, path: pathlib.Path) -> str:
        proc = subprocess.run(
            ["python3", str(LIVE_STATE_HELPER), "sha256", "--owner-uid", str(os.getuid()), str(path)],
            capture_output=True, text=True, check=True, timeout=10,
        )
        return proc.stdout.strip()

    def test_sha256_only_for_safely_installed_regular_files(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            d = pathlib.Path(tmp)
            good = d / "good"
            good.write_bytes(b"bin")
            good.chmod(0o750)
            self.assertEqual(self._sha(good), hashlib.sha256(b"bin").hexdigest())
            link = d / "link"
            link.symlink_to(good)
            self.assertEqual(self._sha(link), "")
            writable = d / "writable"
            writable.write_bytes(b"bin")
            writable.chmod(0o770)
            self.assertEqual(self._sha(writable), "")
            linked = d / "hardlinked"
            linked.write_bytes(b"bin")
            linked.chmod(0o750)
            os.link(linked, d / "second-name")
            self.assertEqual(self._sha(linked), "")
            fifo = d / "fifo"
            os.mkfifo(fifo)
            self.assertEqual(self._sha(fifo), "")  # returns instead of blocking
            self.assertEqual(self._sha(d / "missing"), "")
            proc = subprocess.run(
                ["python3", str(LIVE_STATE_HELPER), "sha256", "--owner-uid", str(os.getuid() + 1), str(good)],
                capture_output=True, text=True, check=True, timeout=10,
            )
            self.assertEqual(proc.stdout.strip(), "")

    def test_held_deploy_lock_is_never_live(self) -> None:
        import fcntl

        with tempfile.TemporaryDirectory() as tmp:
            d = pathlib.Path(tmp)
            lock = d / "deploy.lock"
            lock.write_text("", encoding="utf-8")
            argv = [
                "python3", str(LIVE_STATE_HELPER), "check",
                "--install-dir", str(d / "absent"), "--stats-dir", str(d / "absent-stats"),
                "--state-dir", str(d / "absent-state"), "--proc-root", str(d / "proc"),
                "--owner-uid", str(os.getuid()), "--tag", "v1.0.1", "--commit", "a" * 40,
                "--coordinator-sha256", "0" * 64, "--cli-sha256", "0" * 64,
                "--probe-lock", str(lock), "--probe-lock", str(d / "never-created.lock"),
            ]
            fd = os.open(lock, os.O_RDWR)
            try:
                fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
                held = json.loads(subprocess.run(argv, capture_output=True, text=True, check=True, timeout=30).stdout)
            finally:
                os.close(fd)
            self.assertIs(held["live"], False)
            self.assertIn(f"deploy lock {lock} is held by another run", held["reasons"])
            free = json.loads(subprocess.run(argv, capture_output=True, text=True, check=True, timeout=30).stdout)
            self.assertFalse(any("deploy lock" in r for r in free["reasons"]))

    def test_rejects_malformed_hashes_and_sidecar_names(self) -> None:
        base = [
            "python3", str(LIVE_STATE_HELPER), "check", "--install-dir", "/x", "--stats-dir", "/x",
            "--state-dir", "/x", "--proc-root", "/x", "--owner-uid", "0", "--tag", "v1.0.1",
            "--commit", "a" * 40, "--cli-sha256", "0" * 64,
        ]
        for extra in (
            ["--coordinator-sha256", "ABC"],
            ["--coordinator-sha256", "0" * 64, "--sidecar", "../etc/passwd:" + "0" * 64],
        ):
            proc = subprocess.run(base + extra, capture_output=True, text=True, check=False, timeout=10)
            self.assertEqual(proc.returncode, 2, msg=proc.stderr)


if __name__ == "__main__":
    unittest.main()
