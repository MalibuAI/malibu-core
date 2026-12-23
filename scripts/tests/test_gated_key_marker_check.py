"""Tests for scripts/ops/gated_key_marker_check.py (synthetic databases only)."""
from __future__ import annotations

import importlib.util
import io
import sqlite3
import tempfile
import unittest
from contextlib import redirect_stderr, redirect_stdout
from pathlib import Path

SCRIPT = Path(__file__).resolve().parents[1] / "ops" / "gated_key_marker_check.py"
_spec = importlib.util.spec_from_file_location("gated_key_marker_check", SCRIPT)
assert _spec and _spec.loader
mod = importlib.util.module_from_spec(_spec)
_spec.loader.exec_module(mod)


def make_db(path: Path, prefixes: list[tuple[str, str]]) -> None:
    conn = sqlite3.connect(path)
    conn.execute(
        "CREATE TABLE api_keys (key_id TEXT PRIMARY KEY, account_id TEXT, key_hash BLOB, "
        "key_hash_prefix TEXT NOT NULL, status TEXT NOT NULL, created_at TEXT, revoked_at TEXT DEFAULT '')"
    )
    for i, (prefix, status) in enumerate(prefixes):
        conn.execute(
            "INSERT INTO api_keys (key_id, account_id, key_hash, key_hash_prefix, status, created_at) VALUES (?,?,?,?,?,?)",
            (f"key_{i}", "acct", bytes([i]), prefix, status, "2026-01-01T00:00:00Z"),
        )
    conn.commit()
    conn.close()


class GatedKeyMarkerCheckTest(unittest.TestCase):
    def test_prefix_read_from_go_source_fits_stored_prefix(self) -> None:
        prefix = mod.gated_prefix()
        self.assertTrue(prefix.startswith("mp_"))
        self.assertLessEqual(len(prefix), mod.STORED_PREFIX_LEN)
        self.assertGreater(len(prefix), 3)

    def run_main(self, *dbs: str) -> tuple[int, str]:
        out = io.StringIO()
        with redirect_stdout(out):
            code = mod.main(list(dbs))
        return code, out.getvalue()

    def test_clean_database_passes(self) -> None:
        prefix = mod.gated_prefix()
        with tempfile.TemporaryDirectory() as tmp:
            db = Path(tmp) / "gateway.db"
            # Near misses: shorter, different case, marker later in the prefix.
            make_db(db, [("mp_abcdefghi", "active"), (prefix[:-1] + "Z", "active"),
                         (prefix.upper(), "active"), ("mp_x" + prefix[3:11], "active")])
            code, out = self.run_main(str(db))
            self.assertEqual(code, 0, out)
            self.assertIn('"ok": true', out)

    def test_active_match_fails_and_revoked_is_reported(self) -> None:
        prefix = mod.gated_prefix()
        with tempfile.TemporaryDirectory() as tmp:
            revoked = Path(tmp) / "revoked.db"
            make_db(revoked, [(prefix, "revoked")])
            code, out = self.run_main(str(revoked))
            self.assertEqual(code, 0, out)
            self.assertIn('"revoked": 1', out)

            active = Path(tmp) / "active.db"
            make_db(active, [(prefix, "active"), ("mp_zzzzzzzzz", "active")])
            code, out = self.run_main(str(revoked), str(active))
            self.assertEqual(code, 1, out)
            self.assertIn('"active_matches": 1', out)
            self.assertNotIn(prefix, out.replace(str(active), "").replace(str(revoked), ""))

    def test_unreadable_database_exits_2_and_is_never_created(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            missing = Path(tmp) / "missing.db"
            code, _ = self.run_main(str(missing))
            self.assertEqual(code, 2)
            self.assertFalse(missing.exists())

    def test_unreadable_marker_exits_2_not_1(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            db = Path(tmp) / "gateway.db"
            make_db(db, [])
            original = mod.KEYS_GO
            try:
                mod.gated_prefix.__defaults__ = (Path(tmp) / "absent.go",)
                err = io.StringIO()
                with redirect_stderr(err):
                    code, _ = self.run_main(str(db))
            finally:
                mod.gated_prefix.__defaults__ = (original,)
            self.assertEqual(code, 2)

    def test_read_only(self) -> None:
        prefix = mod.gated_prefix()
        with tempfile.TemporaryDirectory() as tmp:
            db = Path(tmp) / "gateway.db"
            make_db(db, [("mp_abcdefghi", "active")])
            before = db.read_bytes()
            self.assertEqual(mod.count_matches(str(db), prefix), {})
            self.assertEqual(db.read_bytes(), before)


if __name__ == "__main__":
    unittest.main()
