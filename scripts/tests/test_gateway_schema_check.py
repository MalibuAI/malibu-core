#!/usr/bin/env python3
"""Tests for scripts/ops/gateway_schema_check.py."""
from __future__ import annotations

import importlib.util
import json
import subprocess
import tempfile
import unittest
from pathlib import Path

REPO_ROOT = Path(__file__).resolve().parents[2]
SCRIPT = REPO_ROOT / "scripts" / "ops" / "gateway_schema_check.py"

spec = importlib.util.spec_from_file_location("gateway_schema_check", SCRIPT)
assert spec and spec.loader
MOD = importlib.util.module_from_spec(spec)
spec.loader.exec_module(MOD)


def _git(repo: Path, *args: str) -> str:
    r = subprocess.run(["git", "-C", str(repo), *args], capture_output=True, text=True, check=True)
    return r.stdout.strip()


def _init_repo(tmp: Path) -> Path:
    repo = tmp / "repo"
    repo.mkdir()
    _git(repo, "init", "-b", "main")
    _git(repo, "config", "user.email", "test@example.com")
    _git(repo, "config", "user.name", "Test")
    sqlite_dir = repo / "gateway" / "internal" / "storage" / "sqlite"
    sqlite_dir.mkdir(parents=True)
    (sqlite_dir / "store.go").write_text(
        """package sqlite

const maxKnownSchemaVersion = 20

func migrate() string {
    return `CREATE TABLE IF NOT EXISTS items (id TEXT PRIMARY KEY, name TEXT);`
}
""",
        encoding="utf-8",
    )
    seller_dir = repo / "gateway" / "internal" / "sellermarket"
    seller_dir.mkdir(parents=True)
    (seller_dir / "store.go").write_text(
        """package sellermarket

var storeMigrations = []string{
    `CREATE TABLE IF NOT EXISTS offers (id TEXT PRIMARY KEY);`,
    `CREATE TABLE IF NOT EXISTS tickets (id TEXT PRIMARY KEY);`,
}
""",
        encoding="utf-8",
    )
    _git(repo, "add", ".")
    _git(repo, "commit", "-m", "base")
    return repo


class GatewaySchemaCheckTest(unittest.TestCase):
    def test_unchanged_schema_is_rollback_safe(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            repo = _init_repo(Path(tmp))
            base = _git(repo, "rev-parse", "HEAD")
            (repo / "gateway" / "internal" / "storage" / "sqlite" / "helper.go").write_text(
                "package sqlite\nfunc ok() int { return 1 }\n", encoding="utf-8"
            )
            _git(repo, "add", ".")
            _git(repo, "commit", "-m", "no schema change")
            head = _git(repo, "rev-parse", "HEAD")
            res = MOD.classify_gateway_schema_diff(repo, base, head)
            self.assertEqual(res["classification"], "unchanged")
            self.assertTrue(res["schema_rollback_safe"])
            self.assertEqual(res["gateway_schema_version"], {"from": 20, "to": 20})
            self.assertEqual(res["seller_schema_version"], {"from": 2, "to": 2})

    def test_additive_new_table_is_rollback_safe(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            repo = _init_repo(Path(tmp))
            base = _git(repo, "rev-parse", "HEAD")
            (repo / "gateway" / "internal" / "storage" / "sqlite" / "extra.go").write_text(
                """package sqlite
func extraDDL() string {
    return `CREATE TABLE IF NOT EXISTS extra_notes (id TEXT PRIMARY KEY, body TEXT);`
}
""",
                encoding="utf-8",
            )
            _git(repo, "add", ".")
            _git(repo, "commit", "-m", "additive table")
            head = _git(repo, "rev-parse", "HEAD")
            res = MOD.classify_gateway_schema_diff(repo, base, head)
            self.assertEqual(res["classification"], "additive", res)
            self.assertTrue(res["schema_rollback_safe"])

    def test_max_known_schema_version_bump_is_non_additive(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            repo = _init_repo(Path(tmp))
            base = _git(repo, "rev-parse", "HEAD")
            p = repo / "gateway" / "internal" / "storage" / "sqlite" / "store.go"
            p.write_text(p.read_text(encoding="utf-8").replace("= 20", "= 21"), encoding="utf-8")
            _git(repo, "add", ".")
            _git(repo, "commit", "-m", "bump schema v21")
            head = _git(repo, "rev-parse", "HEAD")
            res = MOD.classify_gateway_schema_diff(repo, base, head)
            self.assertEqual(res["classification"], "non_additive")
            self.assertFalse(res["schema_rollback_safe"])
            self.assertTrue(any("maxKnownSchemaVersion increases 20 -> 21" in r for r in res["reasons"]), res["reasons"])

    def test_seller_store_migrations_bump_is_non_additive(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            repo = _init_repo(Path(tmp))
            base = _git(repo, "rev-parse", "HEAD")
            p = repo / "gateway" / "internal" / "sellermarket" / "store.go"
            p.write_text(
                p.read_text(encoding="utf-8").replace(
                    "}\n",
                    "    `CREATE TABLE IF NOT EXISTS seller_notes (id TEXT PRIMARY KEY);`,\n}\n",
                ),
                encoding="utf-8",
            )
            _git(repo, "add", ".")
            _git(repo, "commit", "-m", "add seller migration")
            head = _git(repo, "rev-parse", "HEAD")
            res = MOD.classify_gateway_schema_diff(repo, base, head)
            self.assertEqual(res["classification"], "non_additive")
            self.assertFalse(res["schema_rollback_safe"])
            self.assertTrue(any("storeMigrations increases 2 -> 3" in r for r in res["reasons"]), res["reasons"])

    def test_reviewed_rewrites_are_accepted_one_by_one(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            repo = _init_repo(Path(tmp))
            base = _git(repo, "rev-parse", "HEAD")
            extra = repo / "gateway" / "internal" / "storage" / "sqlite" / "extra.go"
            extra.write_text("package sqlite\nfunc a() string { return `UPDATE items SET name = 'a' WHERE id = '1';` }\n", encoding="utf-8")
            _git(repo, "add", ".")
            _git(repo, "commit", "-m", "rewrite")
            head = _git(repo, "rev-parse", "HEAD")
            models = [MOD.COMPAT.build_model(c, MOD._load_gateway_files(repo, c)) for c in (base, head)]
            hits = MOD.COMPAT.classify_data_migrations(*models)
            ack = [{k: hits[0][k] for k in ("table", "kind", "review_sha256")} | {"reason": "touches one row"}]
            self.assertFalse(MOD.classify_gateway_schema_diff(repo, base, "HEAD")["schema_rollback_safe"])
            res = MOD.classify_gateway_schema_diff(repo, base, "HEAD", ack)
            self.assertTrue(res["schema_rollback_safe"], res)
            self.assertEqual([a["reason"] for a in res["acknowledged"]], ["touches one row"])
            # Another statement is not covered.
            extra.write_text(extra.read_text(encoding="utf-8").replace("'1'", "'2'"), encoding="utf-8")
            _git(repo, "commit", "-am", "another rewrite")
            self.assertFalse(MOD.classify_gateway_schema_diff(repo, base, "HEAD", ack)["schema_rollback_safe"])

    def test_drop_column_is_non_additive(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            repo = _init_repo(Path(tmp))
            base = _git(repo, "rev-parse", "HEAD")
            (repo / "gateway" / "internal" / "storage" / "sqlite" / "drop.go").write_text(
                """package sqlite
func drop() string {
    return `ALTER TABLE items DROP COLUMN name;`
}
""",
                encoding="utf-8",
            )
            _git(repo, "add", ".")
            _git(repo, "commit", "-m", "drop col")
            head = _git(repo, "rev-parse", "HEAD")
            res = MOD.classify_gateway_schema_diff(repo, base, head)
            self.assertEqual(res["classification"], "non_additive")
            self.assertFalse(res["schema_rollback_safe"])

    def test_invalid_ref_returns_exit_2(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            repo = _init_repo(Path(tmp))
            proc = subprocess.run(
                ["python3", str(SCRIPT), "--repo", str(repo), "--from", "does-not-exist", "--to", "HEAD", "--json"],
                capture_output=True,
                text=True,
            )
            self.assertEqual(proc.returncode, 2)
            payload = json.loads(proc.stdout)
            self.assertEqual(payload["classification"], "unknown")
            self.assertFalse(payload["schema_rollback_safe"])

    def test_real_repo_head_parses_both_schema_versions(self) -> None:
        res = MOD.classify_gateway_schema_diff(REPO_ROOT, "HEAD", "HEAD")
        self.assertEqual(res["classification"], "unchanged")
        self.assertTrue(res["schema_rollback_safe"])
        self.assertGreaterEqual(res["gateway_schema_version"]["from"], 20)
        self.assertGreaterEqual(res["seller_schema_version"]["from"], 2)

    def test_downgrades_and_reordered_migrations_and_arithmetic_const_fail_closed(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            repo = _init_repo(Path(tmp))
            base = _git(repo, "rev-parse", "HEAD")
            store_p = repo / "gateway" / "internal" / "storage" / "sqlite" / "store.go"
            seller_p = repo / "gateway" / "internal" / "sellermarket" / "store.go"

            # 1. Version downgrade (21 -> 20) fails closed even if called backwards directly.
            store_p.write_text(store_p.read_text(encoding="utf-8").replace("= 20", "= 21"), encoding="utf-8")
            _git(repo, "add", ".")
            _git(repo, "commit", "-m", "v21")
            v21 = _git(repo, "rev-parse", "HEAD")
            rev = MOD.classify_gateway_schema_diff(repo, v21, base)
            self.assertEqual(rev["classification"], "non_additive")
            self.assertFalse(rev["schema_rollback_safe"])
            self.assertTrue(any("decreases 21 -> 20" in r for r in rev["reasons"]), rev["reasons"])

            # 2. Arithmetic const expression (20 + 1) fails closed.
            store_p.write_text(store_p.read_text(encoding="utf-8").replace("= 21", "= 20 + 1"), encoding="utf-8")
            _git(repo, "add", ".")
            _git(repo, "commit", "-m", "arith")
            arith = _git(repo, "rev-parse", "HEAD")
            ares = MOD.classify_gateway_schema_diff(repo, base, arith)
            self.assertEqual(ares["classification"], "non_additive")
            self.assertFalse(ares["schema_rollback_safe"])

            # 3. Reordered storeMigrations entries fail closed.
            store_p.write_text(store_p.read_text(encoding="utf-8").replace("= 20 + 1", "= 20"), encoding="utf-8")
            seller_p.write_text(
                """package sellermarket

var storeMigrations = []string{
    `CREATE TABLE IF NOT EXISTS tickets (id TEXT PRIMARY KEY);`,
    `CREATE TABLE IF NOT EXISTS offers (id TEXT PRIMARY KEY);`,
}
""",
                encoding="utf-8",
            )
            _git(repo, "add", ".")
            _git(repo, "commit", "-m", "reorder")
            reord = _git(repo, "rev-parse", "HEAD")
            rres = MOD.classify_gateway_schema_diff(repo, base, reord)
            self.assertEqual(rres["classification"], "non_additive")
            self.assertFalse(rres["schema_rollback_safe"])
            self.assertTrue(any("reordered" in r for r in rres["reasons"]), rres["reasons"])

            # 4. Raw PRAGMA user_version assignment fails closed.
            seller_p.write_text(
                """package sellermarket

var storeMigrations = []string{
    `CREATE TABLE IF NOT EXISTS offers (id TEXT PRIMARY KEY);`,
    `CREATE TABLE IF NOT EXISTS tickets (id TEXT PRIMARY KEY);`,
}
const p = "PRAGMA user_version = 99"
""",
                encoding="utf-8",
            )
            _git(repo, "add", ".")
            _git(repo, "commit", "-m", "pragma")
            pragma = _git(repo, "rev-parse", "HEAD")
            pres = MOD.classify_gateway_schema_diff(repo, base, pragma)
            self.assertEqual(pres["classification"], "non_additive")
            self.assertFalse(pres["schema_rollback_safe"])

            # 5. In-place PRAGMA user_version RHS edit fails closed (not just count change).
            seller_p.write_text(
                """package sellermarket

var storeMigrations = []string{
    `CREATE TABLE IF NOT EXISTS offers (id TEXT PRIMARY KEY);`,
    `CREATE TABLE IF NOT EXISTS tickets (id TEXT PRIMARY KEY);`,
}
const p = "PRAGMA main.user_version = 100"
""",
                encoding="utf-8",
            )
            _git(repo, "add", ".")
            _git(repo, "commit", "-m", "pragma-edit")
            pragma2 = _git(repo, "rev-parse", "HEAD")
            pres2 = MOD.classify_gateway_schema_diff(repo, pragma, pragma2)
            self.assertEqual(pres2["classification"], "non_additive")
            self.assertFalse(pres2["schema_rollback_safe"])

            # 6. Multiline fmt.Sprintf PRAGMA user_version edit fails closed.
            seller_p.write_text(
                """package sellermarket

import "fmt"
var storeMigrations = []string{
    `CREATE TABLE IF NOT EXISTS offers (id TEXT PRIMARY KEY);`,
    `CREATE TABLE IF NOT EXISTS tickets (id TEXT PRIMARY KEY);`,
}
var q = fmt.Sprintf(
    `PRAGMA user_version = %d`,
    len(storeMigrations),
)
""",
                encoding="utf-8",
            )
            _git(repo, "add", ".")
            _git(repo, "commit", "-m", "pragma-ml1")
            ml1 = _git(repo, "rev-parse", "HEAD")
            seller_p.write_text(seller_p.read_text(encoding="utf-8").replace("len(storeMigrations),", "len(storeMigrations)+1,"), encoding="utf-8")
            _git(repo, "add", ".")
            _git(repo, "commit", "-m", "pragma-ml2")
            ml2 = _git(repo, "rev-parse", "HEAD")
            pres3 = MOD.classify_gateway_schema_diff(repo, ml1, ml2)
            self.assertEqual(pres3["classification"], "non_additive")
            self.assertFalse(pres3["schema_rollback_safe"])

            # 7. Escaped double-quoted PRAGMA user_version edit fails closed.
            seller_p.write_text(
                """package sellermarket

var storeMigrations = []string{
    `CREATE TABLE IF NOT EXISTS offers (id TEXT PRIMARY KEY);`,
    `CREATE TABLE IF NOT EXISTS tickets (id TEXT PRIMARY KEY);`,
}
const q = "PRAGMA \\"user_version\\" = 1"
""",
                encoding="utf-8",
            )
            _git(repo, "add", ".")
            _git(repo, "commit", "-m", "pragma-esc1")
            esc1 = _git(repo, "rev-parse", "HEAD")
            seller_p.write_text(seller_p.read_text(encoding="utf-8").replace("= 1", "= 99"), encoding="utf-8")
            _git(repo, "add", ".")
            _git(repo, "commit", "-m", "pragma-esc2")
            esc2 = _git(repo, "rev-parse", "HEAD")
            pres4 = MOD.classify_gateway_schema_diff(repo, esc1, esc2)
            self.assertEqual(pres4["classification"], "non_additive")
            self.assertFalse(pres4["schema_rollback_safe"])

            # 8. Go `--` operator / escaped `\n` and SQL quoted `'/*'`/`'--'` do not hide PRAGMA user_version.
            go_dash = repo / "gateway" / "internal" / "storage" / "sqlite" / "dash.go"
            go_dash.write_text(
                'package sqlite\nfunc f(i int) string { i--; return "PRAGMA -- c\\nuser_version = 1" }\n',
                encoding="utf-8",
            )
            sql_q = repo / "gateway" / "internal" / "storage" / "sqlite" / "q.sql"
            sql_q.write_text("SELECT '/*';\nPRAGMA user_version = 1;\nSELECT '*/';\n", encoding="utf-8")
            _git(repo, "add", ".")
            _git(repo, "commit", "-m", "dash-sql-1")
            ds1 = _git(repo, "rev-parse", "HEAD")
            go_dash.write_text(go_dash.read_text(encoding="utf-8").replace("= 1", "= 99"), encoding="utf-8")
            _git(repo, "add", ".")
            _git(repo, "commit", "-m", "dash-sql-2")
            ds2 = _git(repo, "rev-parse", "HEAD")
            pres5 = MOD.classify_gateway_schema_diff(repo, ds1, ds2)
            self.assertEqual(pres5["classification"], "non_additive")
            self.assertFalse(pres5["schema_rollback_safe"])
            sql_q.write_text("SELECT '/*';\nPRAGMA user_version = 99;\nSELECT '*/';\n", encoding="utf-8")
            _git(repo, "add", ".")
            _git(repo, "commit", "-m", "dash-sql-3")
            ds3 = _git(repo, "rev-parse", "HEAD")
            pres6 = MOD.classify_gateway_schema_diff(repo, ds2, ds3)
            self.assertEqual(pres6["classification"], "non_additive")
            self.assertFalse(pres6["schema_rollback_safe"])

            # 9. SQLite backtick and bracket identifiers containing /* or -- do not hide PRAGMA user_version.
            sql_bt = repo / "gateway" / "internal" / "storage" / "sqlite" / "bt.sql"
            sql_bt.write_text("SELECT 1 AS `/*`;\nSELECT 1 AS [--];\nPRAGMA user_version = 1;\nSELECT 1 AS `*/`;\n", encoding="utf-8")
            _git(repo, "add", ".")
            _git(repo, "commit", "-m", "bt-1")
            bt1 = _git(repo, "rev-parse", "HEAD")
            sql_bt.write_text("SELECT 1 AS `/*`;\nSELECT 1 AS [--];\nPRAGMA user_version = 99;\nSELECT 1 AS `*/`;\n", encoding="utf-8")
            _git(repo, "add", ".")
            _git(repo, "commit", "-m", "bt-2")
            bt2 = _git(repo, "rev-parse", "HEAD")
            pres7 = MOD.classify_gateway_schema_diff(repo, bt1, bt2)
            self.assertEqual(pres7["classification"], "non_additive")
            self.assertFalse(pres7["schema_rollback_safe"])


if __name__ == "__main__":
    unittest.main()
