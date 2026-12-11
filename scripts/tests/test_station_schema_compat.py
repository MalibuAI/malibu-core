"""Tests for scripts/station-schema-compat.py.

Run from the repo root: python3 -m unittest scripts.tests.test_station_schema_compat
"""

from __future__ import annotations

import json
import shutil
import subprocess
import sys
import tempfile
import textwrap
import unittest
from pathlib import Path

REPO = Path(__file__).resolve().parents[2]
SCRIPT = REPO / "scripts" / "station-schema-compat.py"
REVIEWED = REPO / "scripts" / "station-schema-compat-reviewed.json"


def _load_module():
    import importlib.util

    spec = importlib.util.spec_from_file_location("station_schema_compat", SCRIPT)
    module = importlib.util.module_from_spec(spec)
    sys.modules["station_schema_compat"] = module
    spec.loader.exec_module(module)
    return module


SPEC_MODULE = _load_module()

BASE_SCHEMA = """
CREATE TABLE IF NOT EXISTS holds (
    hold_id TEXT PRIMARY KEY,
    account_id TEXT NOT NULL,
    amount INTEGER NOT NULL CHECK(amount >= 0),
    note TEXT NULL
);
CREATE INDEX IF NOT EXISTS idx_holds_account ON holds(account_id);
CREATE TRIGGER IF NOT EXISTS holds_no_delete
BEFORE DELETE ON holds BEGIN SELECT RAISE(ABORT, 'holds is append-only'); END;
"""

OLD_CODE = """
func insertHold(db *sql.DB) {
	db.Exec(`INSERT INTO holds (hold_id, account_id, amount) VALUES (?, ?, ?)`, 1, 2, 3)
	db.QueryRow(`SELECT hold_id, account_id, amount FROM holds WHERE hold_id = ?`, 1)
}
"""


def go_file(schema: str, extra: str = "") -> str:
    return f"package store\n\nconst schema = `{schema}`\n{extra}\n"


class Repo:
    def __init__(self, root: Path) -> None:
        self.root = root
        root.mkdir(parents=True)
        self.git("init", "-q")
        for key, value in (
            ("user.email", "test@example.invalid"),
            ("user.name", "test"),
            ("commit.gpgsign", "false"),
            ("tag.gpgsign", "false"),
            ("core.hooksPath", "/dev/null"),
        ):
            self.git("config", key, value)
        for module in ("coordinator", "gateway"):
            self.write(f"{module}/go.mod", f"module example/{module}\n")
            self.write(f"{module}/go.sum", "")

    def git(self, *args: str) -> str:
        return subprocess.run(["git", "-C", str(self.root), *args], check=True, capture_output=True, text=True).stdout

    def write(self, path: str, text: str) -> None:
        target = self.root / path
        target.parent.mkdir(parents=True, exist_ok=True)
        target.write_text(text, encoding="utf-8")

    def commit(self, files: dict[str, str], tag: str | None = None) -> str:
        for path, text in files.items():
            self.write(path, text)
        self.git("add", "-A")
        self.git("commit", "-q", "-m", "c", "--allow-empty")
        if tag:
            self.git("tag", tag)
        return self.git("rev-parse", "HEAD").strip()


class SchemaCompatTest(unittest.TestCase):
    def setUp(self) -> None:
        self.tmp = Path(tempfile.mkdtemp(prefix="schema-compat-test-"))
        self.repo = Repo(self.tmp / "repo")
        self.reviewed = self.tmp / "reviewed.json"
        self.reviewed.write_text("[]", encoding="utf-8")

    def tearDown(self) -> None:
        shutil.rmtree(self.tmp)

    def run_tool(self, *args: str) -> tuple[int, dict | list, str]:
        result = subprocess.run(
            [sys.executable, str(SCRIPT), "--repo", str(self.repo.root), "--reviewed", str(self.reviewed), *args],
            capture_output=True,
            text=True,
        )
        out = json.loads(result.stdout) if result.stdout.strip() else {}
        return result.returncode, out, result.stderr

    def prove(self, old: dict[str, str], new: dict[str, str]) -> tuple[int, dict]:
        frm = self.repo.commit(old)
        to = self.repo.commit(new)
        code, verdict, _ = self.run_tool("--from", frm, "--to", to, "--json")
        return code, verdict

    def kinds(self, verdict: dict, classification: str) -> list[str]:
        return sorted(i["kind"] for i in verdict["added_ddl"] + verdict["lint"] + verdict["version_gates"] if i["classification"] == classification)

    def base(self, extra: str = "") -> dict[str, str]:
        return {"coordinator/store/schema.go": go_file(BASE_SCHEMA, OLD_CODE + extra)}

    def test_identical_trees_are_compatible(self) -> None:
        code, verdict = self.prove(self.base(), self.base())
        self.assertEqual(code, 0)
        self.assertTrue(verdict["compatible"])
        self.assertEqual(verdict["added_ddl"], [])

    def test_new_table_ok(self) -> None:
        new = go_file(BASE_SCHEMA + "CREATE TABLE IF NOT EXISTS alerts (id TEXT PRIMARY KEY, n INTEGER NOT NULL);", OLD_CODE)
        code, verdict = self.prove(self.base(), {"coordinator/store/schema.go": new})
        self.assertEqual(code, 0, verdict)
        self.assertEqual(self.kinds(verdict, "ok"), ["new_table"])

    def test_add_column_with_default_ok(self) -> None:
        extra = '\nvar m = `ALTER TABLE holds ADD COLUMN rate INTEGER NOT NULL DEFAULT 0`\n'
        code, verdict = self.prove(self.base(), self.base(extra))
        self.assertEqual(code, 0, verdict)
        self.assertEqual(self.kinds(verdict, "ok"), ["add_column"])
        self.assertEqual(verdict["changed_tables"], ["holds"])

    def test_add_column_not_null_without_default_errors(self) -> None:
        extra = '\nvar m = `ALTER TABLE holds ADD COLUMN rate INTEGER NOT NULL`\n'
        code, verdict = self.prove(self.base(), self.base(extra))
        self.assertEqual(code, 1)
        self.assertEqual(self.kinds(verdict, "error"), ["add_column"])

    def test_create_table_new_column_not_null_without_default_errors(self) -> None:
        schema = BASE_SCHEMA.replace("note TEXT NULL", "note TEXT NULL,\n    rate INTEGER NOT NULL")
        code, verdict = self.prove(self.base(), {"coordinator/store/schema.go": go_file(schema, OLD_CODE)})
        self.assertEqual(code, 1)
        self.assertEqual(self.kinds(verdict, "error"), ["column_change"])

    def test_dropped_column_errors(self) -> None:
        schema = BASE_SCHEMA.replace(",\n    note TEXT NULL", "")
        code, verdict = self.prove(self.base(), {"coordinator/store/schema.go": go_file(schema, OLD_CODE)})
        self.assertEqual(code, 1)
        self.assertIn("column holds.note is dropped", verdict["violations"][0]["detail"])

    def test_drop_column_statement_errors(self) -> None:
        code, verdict = self.prove(self.base(), self.base('\nvar m = "ALTER TABLE holds DROP COLUMN note"\n'))
        self.assertEqual(code, 1)
        self.assertEqual(self.kinds(verdict, "error"), ["drop_column"])

    def test_type_change_errors(self) -> None:
        schema = BASE_SCHEMA.replace("amount INTEGER NOT NULL", "amount TEXT NOT NULL")
        code, verdict = self.prove(self.base(), {"coordinator/store/schema.go": go_file(schema, OLD_CODE)})
        self.assertEqual(code, 1)
        self.assertTrue(any("type changes" in d for d in verdict["violations"][0]["detail"]))

    def test_column_reorder_and_reformat_ok(self) -> None:
        schema = BASE_SCHEMA.replace(
            "hold_id TEXT PRIMARY KEY,\n    account_id TEXT NOT NULL,",
            "account_id text not null,\n    hold_id TEXT   PRIMARY KEY,",
        ).replace("note TEXT NULL", "note TEXT NULL,\n    rate INTEGER NOT NULL DEFAULT 0")
        code, verdict = self.prove(self.base(), {"coordinator/store/schema.go": go_file(schema, OLD_CODE)})
        self.assertEqual(code, 0, verdict)
        self.assertEqual(self.kinds(verdict, "ok"), ["existing_table"])

    def test_check_change_needs_review_and_ack_passes(self) -> None:
        schema = BASE_SCHEMA.replace("CHECK(amount >= 0)", "CHECK(amount >= -1)")
        code, verdict = self.prove(self.base(), {"coordinator/store/schema.go": go_file(schema, OLD_CODE)})
        self.assertEqual(code, 1)
        self.assertEqual(self.kinds(verdict, "needs_review"), ["constraints"])
        sha = verdict["violations"][0]["review_sha256"]
        self.reviewed.write_text(json.dumps([{"table": "holds", "kind": "constraints", "review_sha256": sha, "reason": "widened"}]))
        code, verdict, _ = self.run_tool("--from", "HEAD~1", "--to", "HEAD", "--json")
        self.assertEqual(code, 0, verdict)
        self.assertEqual(len(verdict["acknowledged"]), 1)

    def rebuild_code(self) -> str:
        return '''
func rebuild(db *sql.DB) {
	const rebuildSQL = `
DROP TABLE IF EXISTS holds_new;
CREATE TABLE holds_new (
    hold_id TEXT PRIMARY KEY,
    account_id TEXT NOT NULL,
    rate INTEGER NOT NULL DEFAULT 0,
    amount INTEGER NOT NULL CHECK(amount >= 0),
    note TEXT NULL
);
INSERT INTO holds_new (hold_id, account_id, amount, note)
SELECT hold_id, account_id, amount, note FROM holds;
DROP TABLE holds;
ALTER TABLE holds_new RENAME TO holds;
CREATE INDEX IF NOT EXISTS idx_holds_account ON holds(account_id);
CREATE TRIGGER IF NOT EXISTS holds_no_delete
BEFORE DELETE ON holds BEGIN SELECT RAISE(ABORT, 'holds is append-only'); END;
`
	db.Exec(rebuildSQL)
}
'''

    def test_rebuild_recognized_needs_review_and_ack_passes(self) -> None:
        code, verdict = self.prove(self.base(), self.base(self.rebuild_code()))
        self.assertEqual(code, 1)
        self.assertEqual(self.kinds(verdict, "needs_review"), ["rebuild"])
        self.assertEqual(self.kinds(verdict, "error"), [])
        rebuild = verdict["violations"][0]
        self.assertEqual(rebuild["table"], "holds")
        self.reviewed.write_text(json.dumps([
            {"table": "holds", "kind": "rebuild", "review_sha256": rebuild["review_sha256"], "reason": "keeps all columns"}
        ]))
        code, verdict, _ = self.run_tool("--from", "HEAD~1", "--to", "HEAD", "--json")
        self.assertEqual(code, 0, verdict)

    def test_rebuild_that_drops_a_column_errors(self) -> None:
        code_text = self.rebuild_code().replace(",\n    note TEXT NULL\n);", "\n);").replace(", note)", ")").replace(", note FROM", " FROM")
        code, verdict = self.prove(self.base(), self.base(code_text))
        self.assertEqual(code, 1)
        self.assertEqual(self.kinds(verdict, "error"), ["rebuild"])

    def test_drop_table_outside_rebuild_errors(self) -> None:
        code, verdict = self.prove(self.base(), self.base('\nvar m = `DROP TABLE IF EXISTS holds`\n'))
        self.assertEqual(code, 1)
        self.assertEqual(self.kinds(verdict, "error"), ["drop_table"])

    def test_select_star_in_from_tree_errors(self) -> None:
        old = self.base('\nvar q = `SELECT h.* FROM holds h WHERE h.hold_id = ?`\n')
        new = {"coordinator/store/schema.go": old["coordinator/store/schema.go"] + '\nvar m = `ALTER TABLE holds ADD COLUMN rate INTEGER NULL`\n'}
        code, verdict = self.prove(old, new)
        self.assertEqual(code, 1)
        self.assertEqual(self.kinds(verdict, "error"), ["select_star"])

    def test_select_star_on_other_table_and_count_star_ok(self) -> None:
        old = self.base('\nvar q = `SELECT COUNT(*) FROM holds; SELECT * FROM other WHERE id IN (SELECT hold_id FROM holds)`\n')
        new = {"coordinator/store/schema.go": old["coordinator/store/schema.go"] + '\nvar m = `ALTER TABLE holds ADD COLUMN rate INTEGER NULL`\n'}
        code, verdict = self.prove(old, new)
        self.assertEqual(code, 0, verdict)

    def test_positional_insert_and_replace_in_from_tree(self) -> None:
        old = self.base('\nvar q = "INSERT OR IGNORE INTO holds VALUES (?, ?, ?, ?)"\nvar r = `INSERT OR REPLACE INTO holds (hold_id, account_id, amount) VALUES (?, ?, ?)`\n')
        new = {"coordinator/store/schema.go": old["coordinator/store/schema.go"] + '\nvar m = `ALTER TABLE holds ADD COLUMN rate INTEGER NULL`\n'}
        code, verdict = self.prove(old, new)
        self.assertEqual(code, 1)
        self.assertEqual(self.kinds(verdict, "error"), ["positional_insert"])
        self.assertEqual(self.kinds(verdict, "needs_review"), ["replace"])

    def test_concatenated_add_column_fragment(self) -> None:
        schema = BASE_SCHEMA.replace("note TEXT NULL", "note TEXT NULL,\n    owner TEXT NOT NULL DEFAULT ''")
        extra = '\nfunc m(db *sql.DB, table string) {\n\tdb.Exec("ALTER TABLE "+table+" ADD COLUMN owner TEXT NOT NULL DEFAULT \'\'")\n}\n'
        code, verdict = self.prove(self.base(), {"coordinator/store/schema.go": go_file(schema, OLD_CODE + extra)})
        self.assertEqual(code, 0, verdict)
        fragment = [i for i in verdict["added_ddl"] if i["kind"] == "add_column"]
        self.assertEqual(len(fragment), 1)
        self.assertEqual(fragment[0]["table"], "holds")
        self.assertIn("__go_expr__", fragment[0]["statement"])

    def test_bare_add_column_fragment_not_null_errors(self) -> None:
        extra = '\nfunc m(stmt string) string {\n\treturn stmt + " ADD COLUMN owner TEXT NOT NULL"\n}\n'
        code, verdict = self.prove(self.base(), self.base(extra))
        self.assertEqual(code, 1)
        self.assertEqual(self.kinds(verdict, "error"), ["add_column"])

    def test_printf_ddl_needs_review(self) -> None:
        extra = '\nfunc m(t string) string {\n\treturn fmt.Sprintf("CREATE INDEX IF NOT EXISTS idx_%s ON %s(account_id)", t, t)\n}\n'
        code, verdict = self.prove(self.base(), self.base(extra))
        self.assertEqual(code, 1)
        self.assertEqual(self.kinds(verdict, "needs_review"), ["unanalyzable"])

    def test_new_trigger_needs_review_and_body_is_one_statement(self) -> None:
        trigger = (
            "CREATE TRIGGER IF NOT EXISTS holds_no_update BEFORE UPDATE ON holds BEGIN "
            "SELECT CASE WHEN NEW.amount < 0 THEN RAISE(ABORT, 'neg; no') END; "
            "SELECT RAISE(ABORT, 'holds is append-only'); END;\n"
            "CREATE INDEX IF NOT EXISTS idx_holds_note ON holds(note);"
        )
        code, verdict = self.prove(self.base(), {"coordinator/store/schema.go": go_file(BASE_SCHEMA + trigger, OLD_CODE)})
        self.assertEqual(code, 1)
        # A new trigger on an existing table is never ackable (runtime check rejects it).
        self.assertEqual(self.kinds(verdict, "error"), ["trigger"])
        self.assertEqual(self.kinds(verdict, "ok"), ["index"])
        trig = [i for i in verdict["added_ddl"] if i["kind"] == "trigger"][0]
        self.assertTrue(trig["statement"].endswith("end"), trig["statement"])

    def test_unique_index_on_existing_table_is_an_error(self) -> None:
        code, verdict = self.prove(self.base(), self.base('\nvar m = `CREATE UNIQUE INDEX IF NOT EXISTS u ON holds(account_id)`\n'))
        self.assertEqual(code, 1)
        self.assertEqual(self.kinds(verdict, "error"), ["unique_index"])

    def test_test_files_are_ignored(self) -> None:
        old = self.base()
        new = dict(old)
        new["coordinator/store/schema_test.go"] = go_file("DROP TABLE holds;")
        new["coordinator/store/testdata/x.sql"] = "DROP TABLE holds;"
        code, verdict = self.prove(old, new)
        self.assertEqual(code, 0, verdict)

    def test_version_gate_rise_errors(self) -> None:
        old = self.base("\nconst maxKnownSchemaVersion = 3\n")
        new = self.base("\nconst maxKnownSchemaVersion = 4\n")
        code, verdict = self.prove(old, new)
        self.assertEqual(code, 1)
        self.assertEqual(self.kinds(verdict, "error"), ["version_gate"])

    def test_bad_revision_exits_2(self) -> None:
        self.repo.commit(self.base())
        code, _, _ = self.run_tool("--from", "no-such-rev", "--to", "HEAD")
        self.assertEqual(code, 2)

    def test_invalid_reviewed_file_exits_2(self) -> None:
        self.repo.commit(self.base())
        self.reviewed.write_text(json.dumps([{"table": "holds", "kind": "rebuild", "review_sha256": "xyz", "reason": "r"}]))
        code, _, _ = self.run_tool("--from", "HEAD", "--to", "HEAD")
        self.assertEqual(code, 2)

    def test_candidates_mode(self) -> None:
        self.repo.commit(self.base(), tag="v1.0.0")
        self.repo.commit(self.base('\nvar m = `ALTER TABLE holds ADD COLUMN x INTEGER NOT NULL`\n'), tag="v1.0.1")
        self.repo.commit(self.base('\nvar m = `ALTER TABLE holds ADD COLUMN x INTEGER NOT NULL`\nvar n = 1\n'), tag="v1.0.2")
        to = self.repo.commit(self.base('\nvar m = `ALTER TABLE holds ADD COLUMN x INTEGER NOT NULL`\nvar n = 2\n'))
        code, out, _ = self.run_tool("--to", to, "--candidates", "v1.0.2", "v1.0.1", "v1.0.0", "v9.9.9")
        self.assertEqual(code, 0)
        expected = []
        for tag in ("v1.0.2", "v1.0.1"):
            expected.append(subprocess.run(
                [sys.executable, str(REPO / "scripts" / "station-database-schema-fingerprint.py"), "--repo", str(self.repo.root), "--commit", tag],
                check=True, capture_output=True, text=True,
            ).stdout.strip())
        # v1.0.0 lacks the NOT NULL column TO adds (incompatible); v9.9.9 does not exist.
        self.assertEqual(out, expected)


    # ---- audit follow-up -------------------------------------------------

    def ack(self, entry: dict, table: str | None = None) -> None:
        self.reviewed.write_text(json.dumps([{
            "table": entry["table"] if table is None else table,
            "kind": entry["kind"],
            "review_sha256": entry["review_sha256"],
            "reason": "reviewed",
        }]))

    def test_percent_w_chain_with_drop_index_is_analyzed(self) -> None:
        extra = "\nvar q = `UPDATE holds SET note = strftime('%w','now') WHERE hold_id = ?; DROP INDEX idx_holds_account;`\n"
        code, verdict = self.prove(self.base(), self.base(extra))
        self.assertEqual(code, 1)
        self.assertEqual(self.kinds(verdict, "error"), ["drop_index"])

    def test_percent_w_chain_with_drop_column_is_analyzed(self) -> None:
        extra = "\nvar q = `DELETE FROM holds WHERE note LIKE '%warmup%'; ALTER TABLE holds DROP COLUMN note;`\n"
        code, verdict = self.prove(self.base(), self.base(extra))
        self.assertEqual(code, 1)
        self.assertEqual(self.kinds(verdict, "error"), ["drop_column"])

    def test_percent_w_error_message_without_ddl_is_skipped(self) -> None:
        extra = '\nfunc e(err error) error { return fmt.Errorf("holds lookup failed: %w", err) }\n'
        code, verdict = self.prove(self.base(), self.base(extra))
        self.assertEqual(code, 0, verdict)

    def test_ack_is_bound_to_from_table_definition(self) -> None:
        v1 = self.base()
        v2 = {"coordinator/store/schema.go": go_file(BASE_SCHEMA.replace("note TEXT NULL", "note TEXT NULL,\n    extra TEXT NULL"), OLD_CODE)}
        v3_schema = BASE_SCHEMA.replace("note TEXT NULL", "note TEXT NULL,\n    extra TEXT NULL").replace("CHECK(amount >= 0)", "CHECK(amount >= -1)")
        v3 = {"coordinator/store/schema.go": go_file(v3_schema, OLD_CODE)}
        c1 = self.repo.commit(v1)
        c2 = self.repo.commit(v2)
        c3 = self.repo.commit(v3)
        _, verdict, _ = self.run_tool("--from", c2, "--to", c3, "--json")
        review = [v for v in verdict["violations"] if v["kind"] == "constraints"][0]
        self.ack(review)
        code, verdict, _ = self.run_tool("--from", c2, "--to", c3, "--json")
        self.assertEqual(code, 0, verdict)
        code, verdict, _ = self.run_tool("--from", c1, "--to", c3, "--json")
        self.assertEqual(code, 1, "an ack for v2->v3 must not cover v1->v3")

    def test_ack_with_wrong_table_does_not_count(self) -> None:
        schema = BASE_SCHEMA.replace("CHECK(amount >= 0)", "CHECK(amount >= -1)")
        code, verdict = self.prove(self.base(), {"coordinator/store/schema.go": go_file(schema, OLD_CODE)})
        self.ack(verdict["violations"][0], table="other_table")
        code, verdict, _ = self.run_tool("--from", "HEAD~1", "--to", "HEAD", "--json")
        self.assertEqual(code, 1)

    def test_replace_ack_is_bound_to_to_table_definition(self) -> None:
        old = self.base('\nvar r = `INSERT OR REPLACE INTO holds (hold_id, account_id, amount) VALUES (?, ?, ?)`\n')
        src = old["coordinator/store/schema.go"]
        frm = self.repo.commit(old)
        to1 = self.repo.commit({"coordinator/store/schema.go": src + '\nvar m = `ALTER TABLE holds ADD COLUMN rate INTEGER NULL`\n'})
        _, verdict, _ = self.run_tool("--from", frm, "--to", to1, "--json")
        self.ack([v for v in verdict["violations"] if v["kind"] == "replace"][0])
        code, verdict, _ = self.run_tool("--from", frm, "--to", to1, "--json")
        self.assertEqual(code, 0, verdict)
        to2 = self.repo.commit({"coordinator/store/schema.go": src
                                + '\nvar m = `ALTER TABLE holds ADD COLUMN rate INTEGER NULL`\n'
                                + '\nvar n = `ALTER TABLE holds ADD COLUMN rate2 INTEGER NULL`\n'})
        code, verdict, _ = self.run_tool("--from", frm, "--to", to2, "--json")
        self.assertEqual(code, 1)
        self.assertEqual([v["kind"] for v in verdict["violations"]], ["replace"])

    def test_check_on_new_add_column_needs_review(self) -> None:
        extra = '\nvar m = `ALTER TABLE holds ADD COLUMN rate INTEGER NOT NULL DEFAULT 0 CHECK(rate >= 0)`\n'
        code, verdict = self.prove(self.base(), self.base(extra))
        self.assertEqual(code, 1)
        self.assertEqual(self.kinds(verdict, "needs_review"), ["constraints"])

    def test_check_on_new_create_table_column_needs_review(self) -> None:
        schema = BASE_SCHEMA.replace("note TEXT NULL", "note TEXT NULL,\n    rate INTEGER NOT NULL DEFAULT 0 CHECK(rate >= 0)")
        code, verdict = self.prove(self.base(), {"coordinator/store/schema.go": go_file(schema, OLD_CODE)})
        self.assertEqual(code, 1)
        self.assertEqual(self.kinds(verdict, "needs_review"), ["constraints"])

    PLACEHOLDER_FUNC = """
var holdColumns = []struct {
	name string
	ddl  string
}{
	{"note2", "TEXT NULL"},
}

func addColumns(db *sql.DB) {
	for _, column := range holdColumns {
		db.Exec("ALTER TABLE holds ADD COLUMN " + column.name + " " + column.ddl)
	}
}
"""

    def test_placeholder_add_column_in_changed_file_needs_review(self) -> None:
        old = self.base(self.PLACEHOLDER_FUNC)
        new = self.base(self.PLACEHOLDER_FUNC.replace('{"note2", "TEXT NULL"},', '{"note2", "TEXT NULL"},\n\t{"x", "INTEGER NOT NULL"},'))
        code, verdict = self.prove(old, new)
        self.assertEqual(code, 1)
        self.assertEqual(self.kinds(verdict, "needs_review"), ["unanalyzable"])

    def test_placeholder_add_column_with_identical_function_and_list_passes(self) -> None:
        old = self.base(self.PLACEHOLDER_FUNC)
        new = self.base(self.PLACEHOLDER_FUNC + "\nfunc unrelated() {}\n")
        code, verdict = self.prove(old, new)
        self.assertEqual(code, 0, verdict)

    def test_new_placeholder_add_column_needs_review(self) -> None:
        code, verdict = self.prove(self.base(), self.base(self.PLACEHOLDER_FUNC))
        self.assertEqual(code, 1)
        self.assertEqual(self.kinds(verdict, "needs_review"), ["unanalyzable"])

    def test_ddl_moved_to_another_file_counts_as_added(self) -> None:
        trigger = "CREATE TRIGGER IF NOT EXISTS holds_no_update BEFORE UPDATE ON holds BEGIN SELECT RAISE(ABORT, 'no'); END;"
        old = {"coordinator/store/schema.go": go_file(BASE_SCHEMA, OLD_CODE), "gateway/x/a.go": go_file(trigger)}
        new = {"coordinator/store/schema.go": go_file(BASE_SCHEMA + trigger, OLD_CODE), "gateway/x/a.go": go_file("")}
        code, verdict = self.prove(old, new)
        # Identical definition, but run from a new site: reviewed per call site.
        self.assertEqual(code, 1)
        self.assertEqual(self.kinds(verdict, "needs_review"), ["reused"])

    def test_changed_index_or_trigger_definition_is_an_error(self) -> None:
        old = self.base("\nvar i = `CREATE INDEX IF NOT EXISTS ix ON holds(account_id)`\n")
        new = self.base("\nvar i = `CREATE INDEX IF NOT EXISTS ix ON holds(account_id, amount)`\n")
        code, verdict = self.prove(old, new)
        self.assertEqual(code, 1)
        self.assertIn("changed_index", self.kinds(verdict, "error"))

    def test_removed_index_is_an_error(self) -> None:
        old = self.base("\nvar i = `CREATE INDEX IF NOT EXISTS ix ON holds(account_id)`\n")
        code, verdict = self.prove(old, self.base())
        self.assertEqual(code, 1)
        self.assertEqual(self.kinds(verdict, "error"), ["removed_index"])

    def test_new_column_check_change_on_non_check_constraint_is_an_error(self) -> None:
        schema = BASE_SCHEMA.replace("amount INTEGER NOT NULL", "amount INTEGER NOT NULL UNIQUE")
        code, verdict = self.prove(self.base(), {"coordinator/store/schema.go": go_file(schema, OLD_CODE)})
        self.assertEqual(code, 1)
        self.assertEqual(self.kinds(verdict, "error"), ["column_change"])

    def test_bare_keyword_split_from_object_needs_review(self) -> None:
        extra = '\nfunc m(kind string) string {\n\tq := "CREATE "\n\treturn q + kind\n}\n'
        code, verdict = self.prove(self.base(), self.base(extra))
        self.assertEqual(code, 1)
        self.assertEqual(self.kinds(verdict, "needs_review"), ["unanalyzable"])

    def test_select_star_with_schema_prefix_and_parentheses(self) -> None:
        for query in ("SELECT * FROM main.holds", "SELECT * FROM (holds) WHERE hold_id = ?"):
            with self.subTest(query=query):
                old = self.base(f"\nvar q = `{query}`\n")
                new = {"coordinator/store/schema.go": old["coordinator/store/schema.go"]
                       + '\nvar m = `ALTER TABLE holds ADD COLUMN rate INTEGER NULL`\n'}
                code, verdict = self.prove(old, new)
                self.assertEqual(code, 1)
                self.assertEqual(self.kinds(verdict, "error"), ["select_star"])

    def test_non_literal_version_gate_errors(self) -> None:
        old = self.base("\nconst maxKnownSchemaVersion = 3\n")
        new = self.base("\nconst maxKnownSchemaVersion = baseVersion + 1\n")
        code, verdict = self.prove(old, new)
        self.assertEqual(code, 1)
        self.assertEqual(self.kinds(verdict, "error"), ["version_gate"])

    def test_version_gate_alias_resolves(self) -> None:
        src = "\nconst billingCompatContract = billingCompatContractX\nconst billingCompatContractX = 8\n"
        code, verdict = self.prove(self.base(src), self.base(src + "\nvar unrelated = 1\n"))
        self.assertEqual(code, 0, verdict)

    def test_schema_table_write_needs_review(self) -> None:
        extra = "\nvar q = `UPDATE sqlite_master SET sql = replace(sql, 'a', 'b') WHERE name = 'holds'`\n"
        code, verdict = self.prove(self.base(), self.base(extra))
        self.assertEqual(code, 1)
        self.assertEqual(self.kinds(verdict, "needs_review"), ["unanalyzable"])

    def test_rebuild_prefers_same_file_definition(self) -> None:
        # Another module defines a same-named table that matches the rebuild
        # target perfectly; the rebuild must still be compared with its own
        # file's definition, which has a column the rebuild drops.
        rebuild = self.rebuild_code().replace(",\n    note TEXT NULL\n);", "\n);").replace(", note)", ")").replace(", note FROM", " FROM")
        mirror = go_file("CREATE TABLE IF NOT EXISTS holds (hold_id TEXT PRIMARY KEY, account_id TEXT NOT NULL, rate INTEGER NOT NULL DEFAULT 0, amount INTEGER NOT NULL CHECK(amount >= 0));")
        old = {"coordinator/store/schema.go": go_file(BASE_SCHEMA, OLD_CODE), "gateway/mirror/m.go": mirror}
        new = {"coordinator/store/schema.go": go_file(BASE_SCHEMA, OLD_CODE + rebuild), "gateway/mirror/m.go": mirror}
        code, verdict = self.prove(old, new)
        self.assertEqual(code, 1)
        self.assertEqual(self.kinds(verdict, "error"), ["rebuild"])


    # ---- data migrations ---------------------------------------------------

    def test_backfill_update_in_ensure_function_needs_review_and_ack_passes(self) -> None:
        extra = ('\nfunc (s *Store) ensureHoldNotes(db *sql.DB) {\n'
                 '\tdb.Exec(`UPDATE holds SET note = \'migrated\' WHERE note IS NULL`)\n}\n')
        code, verdict = self.prove(self.base(), self.base(extra))
        self.assertEqual(code, 1)
        self.assertEqual(self.kinds(verdict, "needs_review"), ["data_migration"])
        entry = verdict["violations"][0]
        self.assertEqual(entry["table"], "holds")
        self.ack(entry)
        code, verdict, _ = self.run_tool("--from", "HEAD~1", "--to", "HEAD", "--json")
        self.assertEqual(code, 0, verdict)

    def test_data_migration_ack_is_bound_to_table_context(self) -> None:
        extra = ('\nfunc (s *Store) ensureHoldNotes(db *sql.DB) {\n'
                 '\tdb.Exec(`UPDATE holds SET note = \'migrated\' WHERE note IS NULL`)\n}\n')
        frm = self.repo.commit(self.base())
        to1 = self.repo.commit(self.base(extra))
        _, verdict, _ = self.run_tool("--from", frm, "--to", to1, "--json")
        self.ack(verdict["violations"][0])
        to2 = self.repo.commit(self.base(extra + '\nvar m = `ALTER TABLE holds ADD COLUMN rate INTEGER NULL`\n'))
        code, verdict, _ = self.run_tool("--from", frm, "--to", to2, "--json")
        self.assertEqual(code, 1)
        self.assertEqual([v["kind"] for v in verdict["violations"]], ["data_migration"])

    def test_request_path_update_is_also_a_data_migration(self) -> None:
        # Request-path scope cannot be proven statically: every new rewrite is reviewed.
        extra = ('\nfunc (s *Store) SettleHold(db *sql.DB) {\n'
                 '\tdb.Exec(`UPDATE holds SET amount = ? WHERE hold_id = ?`, 1, 2)\n}\n')
        code, verdict = self.prove(self.base(), self.base(extra))
        self.assertEqual(code, 1)
        self.assertEqual(self.kinds(verdict, "needs_review"), ["data_migration"])
        self.assertIn("function SettleHold", verdict["violations"][0]["detail"][0])

    def test_delete_in_function_that_runs_ddl_needs_review(self) -> None:
        extra = ('\nfunc (s *Store) prepare(db *sql.DB) {\n'
                 '\tdb.Exec(`CREATE INDEX IF NOT EXISTS idx_holds_note ON holds(note)`)\n'
                 '\tdb.Exec(`DELETE FROM holds WHERE amount = 0`)\n}\n')
        code, verdict = self.prove(self.base(), self.base(extra))
        self.assertEqual(code, 1)
        self.assertEqual(self.kinds(verdict, "needs_review"), ["data_migration"])

    def test_insert_select_in_ddl_literal_needs_review_but_insert_values_does_not(self) -> None:
        schema = BASE_SCHEMA + (
            "CREATE TABLE IF NOT EXISTS archive (hold_id TEXT PRIMARY KEY);\n"
            "INSERT OR IGNORE INTO holds (hold_id, account_id, amount) SELECT hold_id, 'x', 0 FROM archive;\n"
            "INSERT OR IGNORE INTO holds (hold_id, account_id, amount) VALUES ('seed', 'x', 0);\n"
        )
        code, verdict = self.prove(self.base(), {"coordinator/store/schema.go": go_file(schema, OLD_CODE)})
        self.assertEqual(code, 1)
        self.assertEqual(self.kinds(verdict, "needs_review"), ["data_migration"])
        self.assertIn("select", verdict["violations"][0]["statement"])

    def test_dml_on_new_table_is_not_flagged(self) -> None:
        schema = BASE_SCHEMA + "CREATE TABLE IF NOT EXISTS alerts (id TEXT PRIMARY KEY, n INTEGER NULL);\nUPDATE alerts SET n = 0;"
        code, verdict = self.prove(self.base(), {"coordinator/store/schema.go": go_file(schema, OLD_CODE)})
        self.assertEqual(code, 0, verdict)

    def test_replace_in_migrations_sql_file_needs_review(self) -> None:
        old = self.base()
        new = dict(old)
        new["coordinator/store/migrations/0002_fix.sql"] = "REPLACE INTO holds (hold_id, account_id, amount) SELECT hold_id, account_id, 0 FROM holds;"
        code, verdict = self.prove(old, new)
        self.assertEqual(code, 1)
        self.assertEqual(self.kinds(verdict, "needs_review"), ["data_migration"])


    # ---- adversarial round -------------------------------------------------

    COLUMNS_DECL = 'package store\n\nvar holdColumns = []struct {\n\tname string\n\tddl  string\n}{\n\t{"note2", "TEXT NULL"},\n}\n'
    COLUMNS_FUNC = """
func addColumns(db *sql.DB) {
	for _, column := range holdColumns {
		db.Exec("ALTER TABLE holds ADD COLUMN " + column.name + " " + column.ddl)
	}
}
"""

    def test_placeholder_column_list_in_other_file_changed(self) -> None:
        old = self.base(self.COLUMNS_FUNC)
        old["coordinator/store/columns.go"] = self.COLUMNS_DECL
        new = dict(old)
        new["coordinator/store/columns.go"] = self.COLUMNS_DECL.replace(
            '{"note2", "TEXT NULL"},', '{"note2", "TEXT NULL"},\n\t{"x", "INTEGER NOT NULL"},')
        code, verdict = self.prove(old, new)
        self.assertEqual(code, 1)
        self.assertEqual(self.kinds(verdict, "needs_review"), ["unanalyzable"])
        self.assertEqual(verdict["violations"][0]["files"], ["coordinator/store/schema.go"])

    def test_placeholder_range_over_call(self) -> None:
        func = self.COLUMNS_FUNC.replace("range holdColumns", "range holdCols()")
        helper = '\nfunc holdCols() []struct{ name, ddl string } {\n\treturn []struct{ name, ddl string }{{"note2", "TEXT NULL"}}\n}\n'
        old = self.base(func + helper)
        same = self.base(func + helper + "\nvar unrelated = 1\n")
        code, verdict = self.prove(old, same)
        self.assertEqual(code, 0, verdict)
        changed = self.base(func + helper.replace('"TEXT NULL"', '"INTEGER NOT NULL"'))
        code, verdict = self.prove(old, changed)
        self.assertEqual(code, 1)
        self.assertEqual(self.kinds(verdict, "needs_review"), ["unanalyzable"])

    def test_placeholder_range_over_selector_needs_review_when_file_changes(self) -> None:
        func = self.COLUMNS_FUNC.replace("range holdColumns", "range s.columns")
        code, verdict = self.prove(self.base(func), self.base(func + "\nvar unrelated = 1\n"))
        self.assertEqual(code, 1)
        self.assertEqual(self.kinds(verdict, "needs_review"), ["unanalyzable"])

    FLOOR = """
const billingCompatContract = billingCompatContractA
const billingCompatContractA = 2
func recordBillingCompatFloorExec(ctx context.Context, db execer, contract int64) error {
	_, err := db.ExecContext(ctx, `INSERT INTO billing_compat_floor (id, contract, recorded_at_utc) VALUES (1, ?, ?)`, contract, now)
	return err
}
func migrate(db execer) { recordBillingCompatFloorExec(ctx, db, billingCompatContractA) }
"""

    def test_floor_baseline_passes(self) -> None:
        code, verdict = self.prove(self.base(self.FLOOR), self.base(self.FLOOR + "\nvar unrelated = 1\n"))
        self.assertEqual(code, 0, verdict)

    def test_floor_argument_must_be_gate_constant(self) -> None:
        new = self.FLOOR + "\nfunc other(db execer, n int64) { recordBillingCompatFloorExec(ctx, db, n+1) }\n"
        code, verdict = self.prove(self.base(self.FLOOR), self.base(new))
        self.assertEqual(code, 1)
        self.assertEqual(self.kinds(verdict, "error"), ["version_gate"])

    def test_floor_parameter_forwarding_resolves_callers(self) -> None:
        extra = ("\nfunc widen(db execer, floorContract int64) { recordBillingCompatFloorExec(ctx, db, floorContract) }\n"
                 "func caller(db execer) { widen(db, billingCompatContractA) }\n")
        code, verdict = self.prove(self.base(self.FLOOR), self.base(self.FLOOR + extra))
        self.assertEqual(code, 0, verdict)
        bad = extra.replace("widen(db, billingCompatContractA)", "widen(db, 9)")
        code, verdict = self.prove(self.base(self.FLOOR), self.base(self.FLOOR + bad))
        self.assertEqual(code, 1)

    def test_floor_constant_above_from_contract_errors(self) -> None:
        new = self.FLOOR + "\nconst billingCompatContractB = 3\nfunc m2(db execer) { recordBillingCompatFloorExec(ctx, db, billingCompatContractB) }\n"
        new = new.replace("const billingCompatContract = billingCompatContractA", "const billingCompatContract = billingCompatContractB")
        code, verdict = self.prove(self.base(self.FLOOR), self.base(new))
        self.assertEqual(code, 1)
        self.assertIn("version_gate", self.kinds(verdict, "error"))

    def test_literal_floor_write_above_contract_errors(self) -> None:
        new = self.FLOOR + "\nvar q = `UPDATE billing_compat_floor SET contract = 5 WHERE id = 1`\n"
        code, verdict = self.prove(self.base(self.FLOOR), self.base(new))
        self.assertEqual(code, 1)
        self.assertEqual(self.kinds(verdict, "error"), ["version_gate"])

    def test_schema_migrations_writes(self) -> None:
        old = self.base("\nconst maxKnownSchemaVersion = 3\nvar v = `INSERT OR IGNORE INTO schema_migrations(version, applied_at) VALUES(3, ?)`\n")
        ok = self.base("\nconst maxKnownSchemaVersion = 3\nvar v = `INSERT OR IGNORE INTO schema_migrations(version, applied_at) VALUES(3, ?)`\nvar w = 1\n")
        code, verdict = self.prove(old, ok)
        self.assertEqual(code, 0, verdict)
        for stmt in ("INSERT OR IGNORE INTO schema_migrations(version, applied_at) VALUES(4, ?)",
                     "INSERT INTO schema_migrations(version, applied_at) VALUES(?, ?)"):
            with self.subTest(stmt=stmt):
                new = self.base(f"\nconst maxKnownSchemaVersion = 3\nvar v = `{stmt}`\n")
                code, verdict = self.prove(old, new)
                self.assertEqual(code, 1)
                self.assertEqual(self.kinds(verdict, "error"), ["version_gate"])

    def test_lint_insert_as_alias_rowid_star_and_bracket(self) -> None:
        for query, kind in (
            ("INSERT INTO holds AS h VALUES (?, ?, ?, ?)", "positional_insert"),
            ("SELECT rowid, * FROM holds", "select_star"),
            ("SELECT hold_id, * FROM holds WHERE amount * 2 > 3", "select_star"),
            ("SELECT * FROM [holds]", "select_star"),
        ):
            with self.subTest(query=query):
                old = self.base(f"\nvar q = `{query}`\n")
                new = {"coordinator/store/schema.go": old["coordinator/store/schema.go"]
                       + '\nvar m = `ALTER TABLE holds ADD COLUMN rate INTEGER NULL`\n'}
                code, verdict = self.prove(old, new)
                self.assertEqual(code, 1)
                self.assertEqual(self.kinds(verdict, "error"), [kind])

    def test_lint_multiplication_is_not_a_star(self) -> None:
        old = self.base("\nvar q = `SELECT amount * 2 FROM holds`\n")
        new = {"coordinator/store/schema.go": old["coordinator/store/schema.go"]
               + '\nvar m = `ALTER TABLE holds ADD COLUMN rate INTEGER NULL`\n'}
        code, verdict = self.prove(old, new)
        self.assertEqual(code, 0, verdict)

    def test_ack_context_includes_from_indexes(self) -> None:
        changed = BASE_SCHEMA.replace("CHECK(amount >= 0)", "CHECK(amount >= -1)")
        v1 = self.base()
        v2 = {"coordinator/store/schema.go": go_file(BASE_SCHEMA + "CREATE INDEX IF NOT EXISTS idx_holds_note ON holds(note);", OLD_CODE)}
        to = {"coordinator/store/schema.go": go_file(changed + "CREATE INDEX IF NOT EXISTS idx_holds_note ON holds(note);", OLD_CODE)}
        c1 = self.repo.commit(v1)
        c2 = self.repo.commit(v2)
        c3 = self.repo.commit(to)
        _, verdict, _ = self.run_tool("--from", c1, "--to", c3, "--json")
        self.ack([v for v in verdict["violations"] if v["kind"] == "constraints"][0])
        code, verdict, _ = self.run_tool("--from", c1, "--to", c3, "--json")
        self.assertEqual(code, 0, verdict)
        code, verdict, _ = self.run_tool("--from", c2, "--to", c3, "--json")
        self.assertEqual(code, 1, "an ack for v1->TO must not cover v2->TO when FROM's indexes differ")

    def test_rebuild_ack_includes_lost_list(self) -> None:
        rebuild = self.rebuild_code().replace(
            "CREATE INDEX IF NOT EXISTS idx_holds_account ON holds(account_id);\n", "")
        code, verdict = self.prove(self.base(), self.base(rebuild))
        self.assertEqual(code, 1)
        item_ = verdict["violations"][0]
        self.assertEqual(item_["kind"], "rebuild")
        self.assertTrue(any("not recreated" in d for d in item_["detail"]))
        with_index = self.prove(self.base(), self.base(self.rebuild_code()))[1]["violations"][0]
        self.assertNotEqual(item_["review_sha256"], with_index["review_sha256"])

    def test_split_keywords_are_unanalyzable(self) -> None:
        for extra in (
            '\nfunc m() string { return strings.Join([]string{"DROP", "TABLE holds"}, " ") }\n',
            '\nfunc m() string {\n\tq := "ALTER"\n\tq += " TABLE holds DROP COLUMN note"\n\treturn q\n}\n',
        ):
            with self.subTest(extra=extra):
                code, verdict = self.prove(self.base(), self.base(extra))
                self.assertEqual(code, 1)
                self.assertEqual(self.kinds(verdict, "needs_review"), ["unanalyzable"])

    def test_bracket_identifier_with_comment_and_quote(self) -> None:
        stmts = SPEC_MODULE.split_statements("DROP TABLE [we--ird'name]; CREATE INDEX i ON t(a)")
        self.assertEqual(len(stmts), 2)
        self.assertEqual(stmts[0][0], ["drop", "table", "[we--ird'name]"])


    # ---- adversarial round 3 -----------------------------------------------

    def with_new_column(self, extra_old: str, column: str = "status TEXT NULL") -> tuple[int, dict]:
        old = self.base(extra_old)
        new = {"coordinator/store/schema.go": old["coordinator/store/schema.go"]
               + f'\nvar m = `ALTER TABLE holds ADD COLUMN {column}`\n'}
        return self.prove(old, new)

    def test_ambiguous_unqualified_new_column_in_join(self) -> None:
        code, verdict = self.with_new_column("\nvar q = `SELECT status, h.amount FROM charges c JOIN holds h ON h.hold_id = c.hold_id`\n")
        self.assertEqual(code, 1)
        self.assertEqual(self.kinds(verdict, "needs_review"), ["ambiguous_column"])

    def test_ambiguous_comma_join_natural_and_using(self) -> None:
        for query in (
            "SELECT status FROM charges, holds WHERE charges.hold_id = holds.hold_id",
            "SELECT hold_id FROM holds NATURAL JOIN charges",
            "SELECT amount FROM holds JOIN charges USING (hold_id)",
        ):
            with self.subTest(query=query):
                code, verdict = self.with_new_column(f"\nvar q = `{query}`\n")
                self.assertEqual(code, 1)
                self.assertEqual(self.kinds(verdict, "needs_review"), ["ambiguous_column"])

    def test_qualified_or_single_table_use_is_not_ambiguous(self) -> None:
        for query in (
            "SELECT c.status, h.amount FROM charges c JOIN holds h ON h.hold_id = c.hold_id",
            "SELECT amount FROM holds WHERE hold_id = ?",
        ):
            with self.subTest(query=query):
                code, verdict = self.with_new_column(f"\nvar q = `{query}`\n")
                self.assertEqual(code, 0, verdict)

    def test_function_calling_index_on_existing_table_is_an_error(self) -> None:
        for ddl in (
            "CREATE INDEX IF NOT EXISTS ix ON holds(json_extract(note, '$.a'))",
            "CREATE INDEX IF NOT EXISTS ix ON holds(account_id) WHERE length(note) > 0",
        ):
            with self.subTest(ddl=ddl):
                code, verdict = self.prove(self.base(), self.base(f"\nvar m = `{ddl}`\n"))
                self.assertEqual(code, 1)
                self.assertEqual(self.kinds(verdict, "error"), ["index"])

    def test_plain_or_literal_partial_index_is_ok(self) -> None:
        for ddl in (
            "CREATE INDEX IF NOT EXISTS ix ON holds(account_id COLLATE NOCASE, amount DESC)",
            "CREATE INDEX IF NOT EXISTS ix ON holds(account_id) WHERE note = 'active' AND amount IN (1, 2)",
        ):
            with self.subTest(ddl=ddl):
                code, verdict = self.prove(self.base(), self.base(f"\nvar m = `{ddl}`\n"))
                self.assertEqual(code, 0, verdict)

    def test_lowercase_split_keywords_are_unanalyzable(self) -> None:
        for extra in (
            '\nfunc m() string { return strings.Join([]string{"drop index", "ux_charges_hold"}, " ") }\n',
            '\nfunc m() string { return fmt.Sprint("drop", " index ux_charges_hold") }\n',
        ):
            with self.subTest(extra=extra):
                code, verdict = self.prove(self.base(), self.base(extra))
                self.assertEqual(code, 1)
                self.assertEqual(set(self.kinds(verdict, "needs_review")), {"unanalyzable"})

    BACKFILL_CONST = "\nconst backfill = `UPDATE holds SET note = 'x' WHERE note IS NULL`\n"

    def test_package_level_backfill_const_is_a_data_migration(self) -> None:
        code, verdict = self.prove(self.base(), self.base(self.BACKFILL_CONST))
        self.assertEqual(code, 1)
        self.assertEqual(self.kinds(verdict, "needs_review"), ["data_migration"])
        self.assertIn("package level", verdict["violations"][0]["detail"][0])

    GATE_BASE = "\nconst maxKnownSchemaVersion = 3\n"

    def test_gate_upsert_and_row_value_writes(self) -> None:
        old = self.base(self.GATE_BASE)
        cases = {
            "INSERT INTO schema_migrations(version, applied_at) VALUES(3, ?) ON CONFLICT(version) DO UPDATE SET version = 99": 1,
            "INSERT INTO schema_migrations(version, applied_at) VALUES(3, ?) ON CONFLICT(version) DO UPDATE SET version = excluded.version": 0,
            "INSERT INTO schema_migrations(version, applied_at) VALUES(3, ?) ON CONFLICT(version) DO NOTHING": 0,
            "UPDATE schema_migrations SET (version) = (99)": 1,
            "UPDATE schema_migrations SET (applied_at, version) = (?, 2)": 0,
            "UPDATE schema_migrations SET version = version + 1": 1,
            "INSERT INTO schema_migrations(version, applied_at) SELECT 2, ?": 1,
        }
        for stmt, expected in cases.items():
            with self.subTest(stmt=stmt):
                code, verdict = self.prove(old, self.base(self.GATE_BASE + f"\nvar v = `{stmt}`\n"))
                self.assertEqual(code, expected, verdict["violations"])
                if expected:
                    self.assertIn("version_gate", self.kinds(verdict, "error"))

    def test_ack_context_includes_from_writers(self) -> None:
        check = "\nvar m = `ALTER TABLE holds ADD COLUMN rate INTEGER NULL CHECK(rate IS NULL OR rate >= 0)`\n"
        v1 = self.base()
        v2 = self.base("\nvar w = `INSERT INTO holds (hold_id, account_id, amount, note) VALUES (?, ?, ?, ?)`\n")
        to = {"coordinator/store/schema.go": v2["coordinator/store/schema.go"] + check}
        c1 = self.repo.commit(v1)
        c2 = self.repo.commit(v2)
        c3 = self.repo.commit(to)
        _, verdict, _ = self.run_tool("--from", c2, "--to", c3, "--json")
        self.ack([v for v in verdict["violations"] if v["kind"] == "constraints"][0])
        code, verdict, _ = self.run_tool("--from", c2, "--to", c3, "--json")
        self.assertEqual(code, 0, verdict)
        code, verdict, _ = self.run_tool("--from", c1, "--to", c3, "--json")
        self.assertEqual(code, 1, "an ack for v2->TO must not cover v1->TO when FROM's writers differ")

    def test_select_star_from_view_over_changed_table(self) -> None:
        view = "\nvar v = `CREATE VIEW IF NOT EXISTS holds_view AS SELECT * FROM holds`\nvar q = `SELECT * FROM holds_view`\n"
        code, verdict = self.with_new_column(view, "rate INTEGER NULL")
        self.assertEqual(code, 1)
        self.assertIn("select_star", self.kinds(verdict, "error"))
        self.assertTrue(any("view holds_view" in d for v in verdict["violations"] for d in v["detail"]))

    def test_new_column_check_rejecting_default_errors(self) -> None:
        code, verdict = self.prove(self.base(), self.base('\nvar m = `ALTER TABLE holds ADD COLUMN rate INTEGER NOT NULL DEFAULT 0 CHECK(rate > 0)`\n'))
        self.assertEqual(code, 1)
        self.assertEqual(self.kinds(verdict, "error"), ["add_column"])
        self.assertTrue(any("rejects its own DEFAULT" in d for d in verdict["violations"][0]["detail"]))


    # ---- adversarial round 4 -----------------------------------------------

    FRAG_OLD = '\nfunc f(db *sql.DB){ q := "ALTER TABLE holds"; q += " ADD COLUMN note TEXT"; _ = q }\n'

    def test_reused_from_ddl_in_new_function_counts_as_added(self) -> None:
        rb = self.rebuild_code()
        code, verdict = self.prove(self.base(rb), self.base(rb + '\nfunc wipe(db *sql.DB){ db.Exec(`DROP TABLE holds`) }\n'))
        self.assertEqual(code, 1)
        self.assertIn("drop_table", self.kinds(verdict, "error"))

    def test_extra_occurrence_in_same_function_counts_as_added(self) -> None:
        old = self.base('\nfunc m(db *sql.DB){ db.Exec(`CREATE TRIGGER IF NOT EXISTS t1 BEFORE UPDATE ON holds BEGIN SELECT 1; END`) }\n')
        new = self.base('\nfunc m(db *sql.DB){ db.Exec(`CREATE TRIGGER IF NOT EXISTS t1 BEFORE UPDATE ON holds BEGIN SELECT 1; END`); '
                        'db.Exec(`DROP TABLE holds`) }\n'
                        '\nfunc n(db *sql.DB){ db.Exec(`DROP TABLE holds`) }\n')
        code, verdict = self.prove(old, new)
        self.assertEqual(code, 1)
        self.assertIn("drop_table", self.kinds(verdict, "error"))

    def test_alter_table_fragments_in_changed_function_are_unanalyzable(self) -> None:
        for tail in ('" DROP COLUMN note"', '" RENAME COLUMN note TO memo"', '" RENAME TO holds_old"'):
            with self.subTest(tail=tail):
                new = self.FRAG_OLD + f'\nfunc g(db *sql.DB){{ q := "ALTER TABLE holds"; q += {tail}; db.Exec(q) }}\n'
                code, verdict = self.prove(self.base(self.FRAG_OLD), self.base(new))
                self.assertEqual(code, 1)
                self.assertEqual(set(self.kinds(verdict, "needs_review")), {"unanalyzable"})

    def test_fragment_in_identical_function_is_ok(self) -> None:
        code, verdict = self.prove(self.base(self.FRAG_OLD), self.base(self.FRAG_OLD + "\nvar unrelated = 1\n"))
        self.assertEqual(code, 0, verdict)

    def test_upsert_on_from_table_is_a_data_migration(self) -> None:
        extra = ('\nfunc mig(db *sql.DB){ db.Exec(`INSERT INTO holds (hold_id, account_id, amount) VALUES (?, ?, 0) '
                 'ON CONFLICT(hold_id) DO UPDATE SET amount = 0`) }\n')
        code, verdict = self.prove(self.base(), self.base(extra))
        self.assertEqual(code, 1)
        self.assertEqual(self.kinds(verdict, "needs_review"), ["data_migration"])

    def test_runtime_target_dml_is_unanalyzable(self) -> None:
        for extra in (
            '\nfunc g(db *sql.DB, t string){ db.Exec("DELETE FROM " + t + " WHERE amount >= 0") }\n',
            '\nfunc g(db *sql.DB){ db.Exec(fmt.Sprintf("UPDATE %s SET amount = 0", "holds")) }\n',
            '\nfunc g(db *sql.DB){ db.Exec(`UPDATE holds SET amount = 0 -- %w`) }\n',
        ):
            with self.subTest(extra=extra):
                code, verdict = self.prove(self.base(), self.base(extra))
                self.assertEqual(code, 1)
                self.assertTrue(set(self.kinds(verdict, "needs_review")) <= {"unanalyzable", "data_migration"})
                self.assertTrue(self.kinds(verdict, "needs_review"))

    def test_trigger_on_new_table_naming_from_table_is_an_error(self) -> None:
        extra = ("\nvar m = `CREATE TABLE IF NOT EXISTS evs (id TEXT PRIMARY KEY); "
                 "CREATE TRIGGER IF NOT EXISTS evs_ai AFTER INSERT ON evs BEGIN DELETE FROM holds; END;`\n")
        code, verdict = self.prove(self.base(), self.base(extra))
        self.assertEqual(code, 1)
        self.assertEqual(self.kinds(verdict, "error"), ["trigger"])

    def test_new_column_check_naming_other_column_is_an_error(self) -> None:
        extra = "\nvar m = `ALTER TABLE holds ADD COLUMN cap INTEGER DEFAULT NULL CHECK(cap IS NULL OR cap >= amount)`\n"
        code, verdict = self.prove(self.base(), self.base(extra))
        self.assertEqual(code, 1)
        self.assertEqual(self.kinds(verdict, "error"), ["add_column"])

    def test_rebuild_column_text_change_beyond_check_is_an_error(self) -> None:
        rb = self.rebuild_code()
        code, verdict = self.prove(self.base(), self.base(rb.replace("    note TEXT NULL\n);", "    note TEXT\n);")))
        self.assertEqual(code, 1)
        self.assertIn("rebuild", self.kinds(verdict, "error"))
        # Moving only the CHECK clause is not a definition change.
        moved = rb.replace("amount INTEGER NOT NULL CHECK(amount >= 0)", "amount INTEGER CHECK(amount >= 0) NOT NULL")
        code, verdict = self.prove(self.base(), self.base(moved))
        self.assertEqual(self.kinds(verdict, "error"), [])

    def test_data_migration_ack_bound_to_from_readers(self) -> None:
        upd = '\nfunc g(db *sql.DB){ db.Exec("DELETE FROM holds WHERE amount = 0") }\n'
        c1 = self.repo.commit(self.base())
        c2 = self.repo.commit(self.base("\nvar r = `SELECT amount FROM holds WHERE note = ?`\n"))
        c3 = self.repo.commit(self.base(upd))
        _, verdict, _ = self.run_tool("--from", c1, "--to", c3, "--json")
        self.ack(verdict["violations"][0])
        code, verdict, _ = self.run_tool("--from", c1, "--to", c3, "--json")
        self.assertEqual(code, 0, verdict)
        code, verdict, _ = self.run_tool("--from", c2, "--to", c3, "--json")
        self.assertEqual(code, 1)


    # ---- adversarial round 5 -----------------------------------------------

    def test_json_operator_regexp_and_custom_collate_index_is_an_error(self) -> None:
        for ddl in (
            "CREATE INDEX IF NOT EXISTS ix ON holds(note ->> '$.a')",
            "CREATE INDEX IF NOT EXISTS ix ON holds(account_id) WHERE note -> '$.a' IS NOT NULL",
            "CREATE INDEX IF NOT EXISTS ix ON holds(account_id) WHERE note REGEXP 'x'",
            "CREATE INDEX IF NOT EXISTS ix ON holds(account_id) WHERE note MATCH 'x'",
            "CREATE INDEX IF NOT EXISTS ix ON holds(note COLLATE my_collation)",
        ):
            with self.subTest(ddl=ddl):
                code, verdict = self.prove(self.base(), self.base(f"\nvar m = `{ddl}`\n"))
                self.assertEqual(code, 1)
                self.assertEqual(self.kinds(verdict, "error"), ["index"])

    def test_builtin_collate_index_is_ok(self) -> None:
        for coll in ("BINARY", "NOCASE", "RTRIM"):
            with self.subTest(coll=coll):
                ddl = f"CREATE INDEX IF NOT EXISTS ix ON holds(note COLLATE {coll})"
                code, verdict = self.prove(self.base(), self.base(f"\nvar m = `{ddl}`\n"))
                self.assertEqual(code, 0, verdict)

    def test_new_table_referencing_from_table_is_an_error(self) -> None:
        for ddl in (
            "CREATE TABLE IF NOT EXISTS kids (id TEXT PRIMARY KEY, hold_id TEXT REFERENCES holds(hold_id))",
            "CREATE TABLE IF NOT EXISTS kids (id TEXT PRIMARY KEY, hold_id TEXT, "
            "FOREIGN KEY (hold_id) REFERENCES holds(hold_id) ON DELETE CASCADE)",
        ):
            with self.subTest(ddl=ddl):
                code, verdict = self.prove(self.base(), self.base(f"\nvar m = `{ddl}`\n"))
                self.assertEqual(code, 1)
                self.assertEqual(self.kinds(verdict, "error"), ["references"])

    def test_new_column_referencing_from_table_is_an_error(self) -> None:
        extra = "\nvar m = `ALTER TABLE holds ADD COLUMN parent TEXT NULL REFERENCES holds(hold_id)`\n"
        code, verdict = self.prove(self.base(), self.base(extra))
        self.assertEqual(code, 1)
        self.assertEqual(self.kinds(verdict, "error"), ["add_column"])

    UPD = "db.Exec(`UPDATE holds SET note = NULL WHERE account_id = ?`, 1)"

    def test_data_migration_ack_is_per_call_site(self) -> None:
        one = self.base(f"\nfunc sweepDeadPeer(db *sql.DB){{ {self.UPD} }}\n")
        two = self.base(f"\nfunc sweepDeadPeer(db *sql.DB){{ {self.UPD} }}\nfunc onEveryRequest(db *sql.DB){{ {self.UPD} }}\n")
        other = dict(one)
        other["coordinator/store/other.go"] = f"package store\n\nfunc onEveryRequest(db *sql.DB){{ {self.UPD} }}\n"
        c0 = self.repo.commit(self.base())
        c1 = self.repo.commit(one)
        _, verdict, _ = self.run_tool("--from", c0, "--to", c1, "--json")
        self.assertEqual(len(verdict["violations"]), 1)
        self.ack(verdict["violations"][0])
        code, verdict, _ = self.run_tool("--from", c0, "--to", c1, "--json")
        self.assertEqual(code, 0, verdict)
        for tree in (two, other):
            c2 = self.repo.commit(tree)
            code, verdict, _ = self.run_tool("--from", c0, "--to", c2, "--json")
            self.assertEqual(code, 1)
            self.assertEqual([v["kind"] for v in verdict["violations"]], ["data_migration"])
            self.assertIn("onEveryRequest", verdict["violations"][0]["detail"][0])


    # ---- adversarial round 6 -----------------------------------------------

    def test_new_column_with_custom_collation_is_an_error(self) -> None:
        for extra in (
            "\nvar m = `ALTER TABLE holds ADD COLUMN sk TEXT COLLATE ICU_ROOT`\n",
            "\nvar m = `ALTER TABLE holds ADD COLUMN sk TEXT COLLATE ICU_ROOT; CREATE INDEX IF NOT EXISTS ix ON holds(sk)`\n",
        ):
            with self.subTest(extra=extra):
                code, verdict = self.prove(self.base(), self.base(extra))
                self.assertEqual(code, 1)
                self.assertIn("add_column", self.kinds(verdict, "error"))
        code, verdict = self.prove(self.base(), self.base("\nvar m = `ALTER TABLE holds ADD COLUMN sk TEXT COLLATE NOCASE`\n"))
        self.assertEqual(code, 0, verdict)

    def test_rebuild_column_with_custom_collation_is_an_error(self) -> None:
        rb = self.rebuild_code().replace("    note TEXT NULL\n);", "    note TEXT NULL,\n    sk TEXT COLLATE ICU_ROOT\n);")
        code, verdict = self.prove(self.base(), self.base(rb))
        self.assertEqual(code, 1)
        self.assertIn("rebuild", self.kinds(verdict, "error"))

    CHILD = "\nCREATE TABLE IF NOT EXISTS hold_events (id TEXT PRIMARY KEY, hold_id TEXT REFERENCES holds(hold_id){action});"

    def rebuild_with_child(self, action: str) -> tuple[int, dict]:
        schema = BASE_SCHEMA + self.CHILD.format(action=action)
        old = {"coordinator/store/schema.go": go_file(schema, OLD_CODE)}
        new = {"coordinator/store/schema.go": go_file(schema, OLD_CODE + self.rebuild_code())}
        return self.prove(old, new)

    def test_rebuild_of_parent_with_cascading_child_is_an_error(self) -> None:
        for action in (" ON DELETE CASCADE", " ON DELETE SET NULL", " ON DELETE SET DEFAULT"):
            with self.subTest(action=action):
                code, verdict = self.rebuild_with_child(action)
                self.assertEqual(code, 1)
                self.assertIn("rebuild", self.kinds(verdict, "error"))

    def test_rebuild_of_parent_with_plain_child_lists_it(self) -> None:
        for action in ("", " ON DELETE RESTRICT"):
            with self.subTest(action=action):
                code, verdict = self.rebuild_with_child(action)
                self.assertEqual(code, 1)
                self.assertEqual(self.kinds(verdict, "needs_review"), ["rebuild"])
                self.assertTrue(any("hold_events" in d for d in verdict["violations"][0]["detail"]))

    def test_partial_index_escape_must_be_one_character(self) -> None:
        bad = "CREATE INDEX IF NOT EXISTS ix ON holds(account_id) WHERE note LIKE 'a%' ESCAPE 'ab'"
        good = "CREATE INDEX IF NOT EXISTS ix ON holds(account_id) WHERE note LIKE 'a%' ESCAPE '!'"
        code, verdict = self.prove(self.base(), self.base(f"\nvar m = `{bad}`\n"))
        self.assertEqual(code, 1)
        self.assertEqual(self.kinds(verdict, "error"), ["index"])
        code, verdict = self.prove(self.base(), self.base(f"\nvar m = `{good}`\n"))
        self.assertEqual(code, 0, verdict)


    # ---- adversarial round 7 -----------------------------------------------

    def test_new_column_default_calling_a_function_is_an_error(self) -> None:
        for column in (
            "created INTEGER DEFAULT (myfn())",
            "created INTEGER NOT NULL DEFAULT (abs(-9223372036854775808))",
            "meta TEXT DEFAULT (json('{bad'))",
            "ts TEXT DEFAULT (strftime('%Y', 'now'))",
            "j TEXT DEFAULT ('{}' ->> '$.a')",
        ):
            with self.subTest(column=column):
                code, verdict = self.prove(self.base(), self.base(f"\nvar m = `ALTER TABLE holds ADD COLUMN {column}`\n"))
                self.assertEqual(code, 1)
                self.assertEqual(self.kinds(verdict, "error"), ["add_column"])
        code, verdict = self.prove(self.base(), self.base("\nvar m = `ALTER TABLE holds ADD COLUMN ts TEXT DEFAULT CURRENT_TIMESTAMP`\n"))
        self.assertEqual(code, 0, verdict)

    def test_rebuild_new_column_default_calling_a_function_is_an_error(self) -> None:
        rb = self.rebuild_code().replace("    note TEXT NULL\n);", "    note TEXT NULL,\n    ts TEXT DEFAULT (datetime('now'))\n);")
        code, verdict = self.prove(self.base(), self.base(rb))
        self.assertEqual(code, 1)
        self.assertIn("rebuild", self.kinds(verdict, "error"))

    REUSED = "\nconst backfill = `UPDATE holds SET note = 'x' WHERE note IS NULL`\n\nfunc a(db *sql.DB) { db.Exec(backfill) }\n"

    def test_reused_constant_in_new_function_needs_review(self) -> None:
        code, verdict = self.prove(self.base(self.REUSED), self.base(self.REUSED + "\nfunc b(db *sql.DB) { db.Exec(backfill) }\n"))
        self.assertEqual(code, 1)
        self.assertEqual(self.kinds(verdict, "needs_review"), ["data_migration"])
        code, verdict = self.prove(self.base(self.REUSED), self.base(self.REUSED + "\nvar unrelated = 1\n"))
        self.assertEqual(code, 0, verdict)

    def test_reused_ddl_constant_in_new_function_needs_review(self) -> None:
        ddl = "\nconst dropIdx = `DROP INDEX IF EXISTS idx_old`\n\nfunc a(db *sql.DB) { db.Exec(dropIdx) }\n"
        code, verdict = self.prove(self.base(ddl), self.base(ddl + "\nfunc b(db *sql.DB) { db.Exec(dropIdx) }\n"))
        self.assertEqual(code, 1)
        self.assertEqual(self.kinds(verdict, "needs_review"), ["reused"])


    # ---- adversarial round 8: FROM text that FROM never ran -----------------

    UQ = "CREATE UNIQUE INDEX IF NOT EXISTS ux_holds_account ON holds(account_id)"
    PURGE = "UPDATE holds SET note = NULL, amount = 0"

    def test_guard_removed_in_same_function_is_reviewed(self) -> None:
        old = self.base(f'\nconst devUnique = `{self.UQ}`\nfunc devOnly(db *sql.DB) {{ if os.Getenv("X") == "1" {{ db.Exec(devUnique) }} }}\n')
        new = self.base(f'\nconst devUnique = `{self.UQ}`\nfunc devOnly(db *sql.DB) {{ db.Exec(devUnique) }}\n')
        code, verdict = self.prove(old, new)
        self.assertEqual(code, 1)
        self.assertEqual(self.kinds(verdict, "needs_review"), ["reused"])

    def test_typed_constant_and_var_new_reference_are_reviewed(self) -> None:
        for decl in (f"const purgeHolds string = `{self.PURGE}`", f"var purgeHolds string = `{self.PURGE}`",
                     f"var (\n\tother = 1\n\tpurgeHolds = `{self.PURGE}`\n)"):
            with self.subTest(decl=decl):
                old = self.base(f"\n{decl}\nfunc purge(db *sql.DB) {{ db.Exec(purgeHolds) }}\n")
                new = self.base(f"\n{decl}\nfunc purge(db *sql.DB) {{ db.Exec(purgeHolds) }}\nfunc Open(db *sql.DB) {{ db.Exec(purgeHolds) }}\n")
                code, verdict = self.prove(old, new)
                self.assertEqual(code, 1)
                self.assertEqual(self.kinds(verdict, "needs_review"), ["data_migration"])

    def test_typed_constant_unchanged_is_not_flagged(self) -> None:
        tree = self.base(f"\nconst purgeHolds string = `{self.PURGE}`\nfunc purge(db *sql.DB) {{ db.Exec(purgeHolds) }}\n")
        new = dict(tree)
        new["coordinator/store/schema.go"] += "\nfunc helper(s string) string { return s }\n"
        code, verdict = self.prove(tree, new)
        self.assertEqual(code, 0, verdict)

    def test_exported_constant_used_from_another_package_is_reviewed(self) -> None:
        store = self.base(f"\nconst PurgeHolds = `{self.PURGE}`\nfunc purge(db *sql.DB) {{ db.Exec(PurgeHolds) }}\n")
        old = dict(store, **{"coordinator/cmd/x/main.go": "package main\n\nfunc main() { _ = 1 }\n"})
        new = dict(store, **{"coordinator/cmd/x/main.go": "package main\n\nfunc main() { db.Exec(store.PurgeHolds) }\n"})
        code, verdict = self.prove(old, new)
        self.assertEqual(code, 1)
        self.assertEqual(self.kinds(verdict, "needs_review"), ["data_migration"])

    def test_constant_newly_in_package_level_slice_is_reviewed(self) -> None:
        old = self.base(f"\nconst uq = `{self.UQ}`\n")
        new = self.base(f"\nconst uq = `{self.UQ}`\nvar migrations = []string{{uq}}\n"
                        "func Open(db *sql.DB) { for _, m := range migrations { db.Exec(m) } }\n")
        code, verdict = self.prove(old, new)
        self.assertEqual(code, 1)
        self.assertEqual(self.kinds(verdict, "needs_review"), ["reused"])

    def test_sql_file_newly_embedded_is_reviewed(self) -> None:
        old = self.base()
        old["coordinator/store/extra.sql"] = self.UQ + ";\n"
        new = dict(old)
        new["coordinator/store/schema.go"] += '\n//go:embed extra.sql\nvar extraSQL string\nfunc Open(db *sql.DB) { db.Exec(extraSQL) }\n'
        code, verdict = self.prove(old, new)
        self.assertEqual(code, 1)
        self.assertEqual(self.kinds(verdict, "needs_review"), ["reused"])
        code, verdict = self.prove(new, dict(new))
        self.assertEqual(code, 0, verdict)

    def test_reused_drop_from_another_site_stays_an_error(self) -> None:
        rb = self.rebuild_code()
        code, verdict = self.prove(self.base(rb), self.base(rb + '\nfunc wipe(db *sql.DB){ db.Exec(`DROP TABLE holds`) }\n'))
        self.assertEqual(code, 1)
        self.assertIn("drop_table", self.kinds(verdict, "error"))


    # ---- one-level caller check ----------------------------------------------

    RESET = "\nfunc resetNotes(db *sql.DB) { db.Exec(`UPDATE holds SET note = NULL, amount = 0`) }\n"

    def test_dead_function_newly_called_is_added(self) -> None:
        code, verdict = self.prove(self.base(self.RESET), self.base(self.RESET + "\nfunc Open(db *sql.DB) { resetNotes(db) }\n"))
        self.assertEqual(code, 1)
        self.assertEqual(self.kinds(verdict, "needs_review"), ["data_migration"])

    def test_dead_ddl_function_newly_called_is_reviewed(self) -> None:
        fn = f"\nfunc addUnique(db *sql.DB) {{ db.Exec(`{self.UQ}`) }}\n"
        code, verdict = self.prove(self.base(fn), self.base(fn + "\nfunc Open(db *sql.DB) { addUnique(db) }\n"))
        self.assertEqual(code, 1)
        self.assertEqual(self.kinds(verdict, "needs_review"), ["reused"])

    def test_changed_caller_of_unchanged_function_is_reviewed_per_caller(self) -> None:
        old = self.base(self.RESET + '\nfunc Open(db *sql.DB) {\n\tif os.Getenv("X") == "1" {\n\t\tresetNotes(db)\n\t}\n}\n')
        new = self.base(self.RESET + "\nfunc Open(db *sql.DB) {\n\tresetNotes(db)\n}\n")
        code, verdict = self.prove(old, new)
        self.assertEqual(code, 1)
        self.assertEqual(self.kinds(verdict, "needs_review"), ["reused"])
        self.assertIn("caller func Open", verdict["violations"][0]["detail"][0])
        code, verdict = self.prove(old, dict(old))
        self.assertEqual(code, 0, verdict)

    def test_method_caller_in_same_package_counts(self) -> None:
        fn = "\nfunc (s *Store) resetNotes(db *sql.DB) { db.Exec(`UPDATE holds SET note = NULL, amount = 0`) }\n"
        code, verdict = self.prove(self.base(fn), self.base(fn + "\nfunc (s *Store) Open(db *sql.DB) { s.resetNotes(db) }\n"))
        self.assertEqual(code, 1)
        self.assertEqual(self.kinds(verdict, "needs_review"), ["data_migration"])


class RealHistoryTest(unittest.TestCase):
    def test_v1_8_336_to_4356c8a(self) -> None:
        self.check_real("4356c8a")

    def test_v1_8_336_to_43ad168(self) -> None:
        self.check_real("43ad168")

    def check_real(self, to_rev: str) -> None:
        for rev in ("v1.8.336", to_rev):
            probe = subprocess.run(["git", "-C", str(REPO), "rev-parse", "--verify", "--quiet", f"{rev}^{{commit}}"], capture_output=True)
            if probe.returncode != 0:
                self.skipTest(f"{rev} is not available in this checkout")
        result = subprocess.run(
            [sys.executable, str(SCRIPT), "--repo", str(REPO), "--reviewed", str(REVIEWED), "--from", "v1.8.336", "--to", to_rev, "--json"],
            capture_output=True,
            text=True,
        )
        verdict = json.loads(result.stdout)
        self.assertEqual(result.returncode, 0, textwrap.shorten(json.dumps(verdict["violations"]), 2000))
        self.assertTrue(verdict["compatible"])
        self.assertEqual(
            verdict["changed_tables"],
            ["concurrency_reservations", "quota_reservations", "routed_billing_charges", "routed_holds"],
        )
        acked = {(a["kind"], a["table"]) for a in verdict["acknowledged"]}
        for expected in (
            ("constraints", "routed_billing_charges"),
            ("constraints", "routed_holds"),
            ("data_migration", "api_keys"),
            ("data_migration", "concurrency_reservations"),
            ("data_migration", "quota_reservations"),
            ("rebuild", "routed_billing_charges"),
            ("unanalyzable", None),
        ):
            self.assertIn(expected, acked)
        # Every ack in the file is bound to a real item of some proven TO.
        self.assertTrue(all(a["kind"] in ("constraints", "data_migration", "rebuild", "unanalyzable", "reused")
                            for a in verdict["acknowledged"]))

if __name__ == "__main__":
    unittest.main()
