#!/usr/bin/env python3
"""Classify gateway SQLite DDL/DML/version-gate changes between two git refs.

Determines whether `gateway/` SQLite migrations (both `gateway.db` and
`seller-market.db`) from `--from` to `--to` are `unchanged`, strictly
`additive`, or `non_additive` so rolling gateway deploys and rollbacks can
enforce `schema_rollback_safe`. Reuses `scripts/station-schema-compat.py`.
"""
from __future__ import annotations

import argparse
import importlib.util
import json
import re
import subprocess
import sys
from collections import Counter
from pathlib import Path


def _load_compat_module():
    compat_path = Path(__file__).resolve().parents[1] / "station-schema-compat.py"
    spec = importlib.util.spec_from_file_location("station_schema_compat", compat_path)
    if spec is None or spec.loader is None:
        raise RuntimeError(f"cannot load {compat_path}")
    module = importlib.util.module_from_spec(spec)
    sys.modules[spec.name] = module
    spec.loader.exec_module(module)
    return module


COMPAT = _load_compat_module()

_TABLE_NAME_RE = re.compile(r"^[a-z_][a-z0-9_$]*$")
_MAX_KNOWN_SCHEMA_RE = re.compile(r"\bconst\s+maxKnownSchemaVersion\s*(?:int\s*)?=\s*(\d+)[ \t]*(?:;|$)", re.MULTILINE)
_SELLER_MIGRATIONS_START_RE = re.compile(r"\bvar\s+storeMigrations\s*=\s*\[\]string\s*\{")


def _is_excluded_gateway_path(path: str) -> bool:
    if "/testdata/" in f"/{path}/":
        return True
    if COMPAT.is_postgres_path(path):
        return True
    if path.endswith(".go") and not path.endswith("_test.go"):
        return False
    if path.endswith(".sql"):
        return False
    return True


def _git_resolve(repo: Path, ref: str) -> str | None:
    if not ref or ref.startswith("-"):
        return None
    proc = subprocess.run(
        ["git", "-C", str(repo), "rev-parse", "--verify", "--end-of-options", f"{ref}^{{commit}}"],
        capture_output=True,
        text=True,
    )
    if proc.returncode != 0:
        return None
    return proc.stdout.strip()


def _load_gateway_files(repo: Path, commit: str) -> dict[str, bytes]:
    proc = subprocess.run(
        ["git", "-C", str(repo), "ls-tree", "-r", "-z", commit, "--", "gateway"],
        capture_output=True,
    )
    if proc.returncode != 0:
        raise RuntimeError(f"git ls-tree failed for {commit}")
    wanted: list[tuple[str, str]] = []
    for entry in proc.stdout.split(b"\x00"):
        if not entry or b"\t" not in entry:
            continue
        meta_raw, path_raw = entry.split(b"\t", 1)
        meta_parts = meta_raw.decode("utf-8", errors="replace").split()
        if len(meta_parts) < 3 or meta_parts[1] != "blob":
            continue
        oid = meta_parts[2]
        path = path_raw.decode("utf-8", errors="replace")
        if _is_excluded_gateway_path(path):
            continue
        wanted.append((path, oid))

    if not wanted:
        return {}

    batch_input = "".join(f"{oid}\n" for _path, oid in wanted).encode("utf-8")
    batch = subprocess.run(
        ["git", "-C", str(repo), "cat-file", "--batch"],
        input=batch_input,
        capture_output=True,
    )
    if batch.returncode != 0:
        raise RuntimeError(f"git cat-file --batch failed for {commit}")

    files: dict[str, bytes] = {}
    buf = batch.stdout
    pos = 0
    for path, oid in wanted:
        nl = buf.find(b"\n", pos)
        if nl < 0:
            raise RuntimeError(f"unexpected EOF from git cat-file for {path}")
        header = buf[pos:nl].decode("utf-8", errors="replace").split()
        pos = nl + 1
        if len(header) < 3 or header[0] != oid or header[1] != "blob":
            raise RuntimeError(f"unexpected git cat-file header for {path}: {header!r}")
        size = int(header[2])
        files[path] = buf[pos : pos + size]
        pos += size
        if buf[pos : pos + 1] == b"\n":
            pos += 1
    return files


def _strip_go_comments(src: str) -> str:
    """Strip Go // and /* */ comments while preserving string literals."""
    out: list[str] = []
    i = 0
    n = len(src)
    while i < n:
        ch = src[i]
        nxt = src[i + 1] if i + 1 < n else ""
        if ch == "`":
            end = src.find("`", i + 1)
            if end < 0:
                out.append(src[i:])
                break
            out.append(src[i : end + 1])
            i = end + 1
        elif ch == '"':
            j = i + 1
            while j < n:
                if src[j] == "\\":
                    j += 2
                    continue
                if src[j] == '"':
                    j += 1
                    break
                j += 1
            out.append(src[i:j])
            i = j
        elif ch == "'":
            j = i + 1
            while j < n:
                if src[j] == "\\":
                    j += 2
                    continue
                if src[j] == "'":
                    j += 1
                    break
                j += 1
            out.append(src[i:j])
            i = j
        elif ch == "/" and nxt == "/":
            end = src.find("\n", i + 2)
            if end < 0:
                break
            out.append("\n")
            i = end + 1
        elif ch == "/" and nxt == "*":
            end = src.find("*/", i + 2)
            if end < 0:
                break
            i = end + 2
        else:
            out.append(ch)
            i += 1
    return "".join(out)


def _extract_gateway_schema_version(files: dict[str, bytes]) -> tuple[int | None, str | None]:
    matches: list[tuple[str, int]] = []
    has_sqlite_dir = False
    for path, raw in sorted(files.items()):
        if not path.startswith("gateway/internal/storage/sqlite/") or not path.endswith(".go"):
            continue
        has_sqlite_dir = True
        text = _strip_go_comments(raw.decode("utf-8", errors="replace"))
        for m in _MAX_KNOWN_SCHEMA_RE.finditer(text):
            matches.append((path, int(m.group(1))))
    if not has_sqlite_dir:
        return None, None
    if len(matches) != 1:
        return None, f"expected exactly 1 maxKnownSchemaVersion const in gateway/internal/storage/sqlite/, found {len(matches)}"
    return matches[0][1], None


def _extract_go_string_slice_elements(body: str) -> tuple[list[str] | None, str | None]:
    """Extract normalized top-level elements in a Go []string{ ... } composite literal body."""
    elems: list[str] = []
    elem_start: int | None = None
    i = 0
    n = len(body)
    depth = 0
    while i < n:
        ch = body[i]
        nxt = body[i + 1] if i + 1 < n else ""
        if ch == "`":
            end = body.find("`", i + 1)
            if end < 0:
                return None, "unterminated raw string literal in storeMigrations"
            if depth == 0 and elem_start is None:
                elem_start = i
            i = end + 1
        elif ch == '"':
            j = i + 1
            while j < n:
                if body[j] == "\\":
                    j += 2
                    continue
                if body[j] == '"':
                    j += 1
                    break
                j += 1
            if j == i + 1 or j > n or body[j - 1] != '"':
                return None, "unterminated string literal in storeMigrations"
            if depth == 0 and elem_start is None:
                elem_start = i
            i = j
        elif ch == "'":
            j = i + 1
            while j < n:
                if body[j] == "\\":
                    j += 2
                    continue
                if body[j] == "'":
                    j += 1
                    break
                j += 1
            if j == i + 1 or j > n or body[j - 1] != "'":
                return None, "unterminated rune literal in storeMigrations"
            if depth == 0 and elem_start is None:
                elem_start = i
            i = j
        elif ch == "/" and nxt == "/":
            end = body.find("\n", i + 2)
            i = n if end < 0 else end + 1
        elif ch == "/" and nxt == "*":
            end = body.find("*/", i + 2)
            if end < 0:
                return None, "unterminated block comment in storeMigrations"
            i = end + 2
        elif ch in "([{":
            depth += 1
            if depth == 1 and elem_start is None:
                elem_start = i
            i += 1
        elif ch in ")]}":
            depth -= 1
            if depth < 0:
                return None, "unbalanced bracket in storeMigrations"
            i += 1
        elif ch == "," and depth == 0:
            if elem_start is not None:
                elems.append(body[elem_start:i].strip())
                elem_start = None
            i += 1
        elif ch.isspace():
            i += 1
        else:
            if depth == 0 and elem_start is None:
                elem_start = i
            i += 1
    if depth != 0:
        return None, "unbalanced delimiter in storeMigrations"
    if elem_start is not None:
        elems.append(body[elem_start:n].strip())
    return elems, None


def _extract_seller_schema_version(files: dict[str, bytes]) -> tuple[int | None, list[str] | None, str | None]:
    has_seller_dir = False
    matches: list[tuple[str, list[str]]] = []
    for path, raw in sorted(files.items()):
        if not path.startswith("gateway/internal/sellermarket/") or not path.endswith(".go"):
            continue
        has_seller_dir = True
        text = _strip_go_comments(raw.decode("utf-8", errors="replace"))
        for m in _SELLER_MIGRATIONS_START_RE.finditer(text):
            brace_open = m.end() - 1
            i = brace_open + 1
            n = len(text)
            depth = 1
            while i < n and depth > 0:
                ch = text[i]
                if ch == "`":
                    end = text.find("`", i + 1)
                    if end < 0:
                        return None, None, f"unterminated raw string in {path}:storeMigrations"
                    i = end + 1
                elif ch == '"':
                    j = i + 1
                    while j < n:
                        if text[j] == "\\":
                            j += 2
                            continue
                        if text[j] == '"':
                            j += 1
                            break
                        j += 1
                    i = j
                elif ch == "'":
                    j = i + 1
                    while j < n:
                        if text[j] == "\\":
                            j += 2
                            continue
                        if text[j] == "'":
                            j += 1
                            break
                        j += 1
                    i = j
                elif ch == "{":
                    depth += 1
                    i += 1
                elif ch == "}":
                    depth -= 1
                    i += 1
                else:
                    i += 1
            if depth != 0:
                return None, None, f"unbalanced braces in {path}:storeMigrations"
            body = text[brace_open + 1 : i - 1]
            elems, err = _extract_go_string_slice_elements(body)
            if err:
                return None, None, f"{path}: {err}"
            matches.append((path, elems or []))
    if not has_seller_dir:
        return None, None, None
    if len(matches) != 1:
        return None, None, f"expected exactly 1 storeMigrations slice in gateway/internal/sellermarket/, found {len(matches)}"
    return len(matches[0][1]), matches[0][1], None


def _has_if_not_exists(tokens: list[str], keyword: str) -> bool:
    for idx in range(len(tokens) - 3):
        if tokens[idx] == keyword and tokens[idx + 1 : idx + 4] == ["if", "not", "exists"]:
            return True
    return False


def _is_additive_ddl(ddl: object, from_tables: set[str], frm: object, to: object) -> tuple[bool, str | None]:
    op = ddl.op
    tokens = ddl.stmt.tokens
    if op == "schema_write":
        return False, f"non-additive DDL (schema_write): {ddl.stmt.norm}"
    if COMPAT.PLACEHOLDER in tokens or COMPAT.PRINTF_RE.search(ddl.stmt.raw):
        return False, f"non-additive DDL (unanalyzable dynamic SQL): {ddl.stmt.norm}"
    if op == "create_table":
        if not ddl.table or not _TABLE_NAME_RE.fullmatch(ddl.table):
            return False, f"unparseable create_table statement: {ddl.stmt.norm}"
        if ddl.table in from_tables:
            return False, f"create_table modifies existing table {ddl.table!r}"
        if not _has_if_not_exists(tokens, "table"):
            return False, f"new create_table {ddl.table!r} lacks IF NOT EXISTS"
        fk_parents = sorted(COMPAT.referenced_tables(tokens) & from_tables)
        if fk_parents:
            return False, f"new table {ddl.table!r} has REFERENCES to existing table(s) {fk_parents}"
        return True, None
    if op == "create_index":
        if not _has_if_not_exists(tokens, "index"):
            return False, f"new create_index {ddl.name!r} lacks IF NOT EXISTS"
        if ddl.table in from_tables:
            shape = COMPAT.index_shape(tokens)
            if shape:
                return False, f"new index on existing table {ddl.table!r} has {shape}"
        return True, None
    if op == "add_column":
        if not ddl.table or ddl.table == COMPAT.PLACEHOLDER or ddl.column is None:
            return False, f"unparseable add_column statement: {ddl.stmt.norm}"
        col = ddl.column
        if col.notnull and col.default is not None and col.default.lower() == "default null":
            return False, f"add_column {ddl.table}.{col.name} is NOT NULL DEFAULT NULL"
        others = COMPAT.columns_of(frm, ddl.table) | COMPAT.columns_of(to, ddl.table)
        col_errors = COMPAT.new_column_errors(ddl.table, col, others)
        if col_errors:
            return False, "; ".join(col_errors)
        col_reviews = COMPAT.new_column_reviews(ddl.table, col)
        if col_reviews:
            return False, "; ".join(col_reviews)
        return True, None
    return False, f"non-additive DDL ({op}): {ddl.stmt.norm}"


def classify_gateway_schema_diff(repo: Path, from_ref: str, to_ref: str, reviewed: list[dict] | None = None) -> dict[str, object]:
    from_commit = _git_resolve(repo, from_ref)
    to_commit = _git_resolve(repo, to_ref)
    if from_commit is None or to_commit is None:
        missing = []
        if from_commit is None:
            missing.append(f"--from {from_ref!r}")
        if to_commit is None:
            missing.append(f"--to {to_ref!r}")
        return {
            "classification": "unknown",
            "schema_rollback_safe": False,
            "from": from_ref,
            "to": to_ref,
            "from_commit": from_commit,
            "to_commit": to_commit,
            "gateway_schema_version": {"from": None, "to": None},
            "seller_schema_version": {"from": None, "to": None},
            "added": [],
            "removed": [],
            "reasons": [f"cannot resolve git ref(s): {', '.join(missing)}"],
        }

    from_files = _load_gateway_files(repo, from_commit)
    to_files = _load_gateway_files(repo, to_commit)

    frm = COMPAT.build_model(from_commit, from_files)
    to = COMPAT.build_model(to_commit, to_files)

    from_tables = set(frm.table_defs) | set(frm.add_columns)
    from_norms: Counter[str] = Counter(stmt.norm for stmt, _ddl in frm.ddl_list)
    to_norms: Counter[str] = Counter(stmt.norm for stmt, _ddl in to.ddl_list)

    removed_counter = from_norms - to_norms
    added_counter = to_norms - from_norms
    removed = sorted(removed_counter.elements())
    added = sorted(added_counter.elements())

    reasons: list[str] = []

    # 1. Explicit gateway.db maxKnownSchemaVersion gate (reject both bumps and downgrades).
    gw_from_v, gw_from_err = _extract_gateway_schema_version(from_files)
    gw_to_v, gw_to_err = _extract_gateway_schema_version(to_files)
    if gw_from_err:
        reasons.append(f"FROM gateway schema version check failed: {gw_from_err}")
    if gw_to_err:
        reasons.append(f"TO gateway schema version check failed: {gw_to_err}")
    if gw_from_v is not None and gw_to_v is not None:
        if gw_to_v > gw_from_v:
            reasons.append(
                f"gateway.db maxKnownSchemaVersion increases {gw_from_v} -> {gw_to_v} "
                "(older binary refuses to reopen migrated DB)"
            )
        elif gw_to_v < gw_from_v:
            reasons.append(
                f"gateway.db maxKnownSchemaVersion decreases {gw_from_v} -> {gw_to_v} "
                "(target binary refuses DB migrated by newer schema)"
            )
    elif gw_from_v is not None and gw_to_v is None:
        reasons.append("gateway.db maxKnownSchemaVersion removed in TO")

    # 2. Explicit seller-market.db storeMigrations count & ordering (PRAGMA user_version) gate.
    sm_from_v, sm_from_elems, sm_from_err = _extract_seller_schema_version(from_files)
    sm_to_v, sm_to_elems, sm_to_err = _extract_seller_schema_version(to_files)
    if sm_from_err:
        reasons.append(f"FROM seller schema version check failed: {sm_from_err}")
    if sm_to_err:
        reasons.append(f"TO seller schema version check failed: {sm_to_err}")
    if sm_from_v is not None and sm_to_v is not None:
        if sm_to_v > sm_from_v:
            reasons.append(
                f"seller-market.db storeMigrations increases {sm_from_v} -> {sm_to_v} "
                "(older binary refuses newer PRAGMA user_version)"
            )
        elif sm_to_v < sm_from_v:
            reasons.append(
                f"seller-market.db storeMigrations decreases {sm_from_v} -> {sm_to_v} "
                "(target binary refuses DB with newer PRAGMA user_version)"
            )
        elif sm_from_elems is not None and sm_to_elems is not None and sm_from_elems != sm_to_elems:
            reasons.append("seller-market.db storeMigrations entries modified or reordered")
    elif sm_from_v is not None and sm_to_v is None:
        reasons.append("seller-market.db storeMigrations removed in TO")

    # 2b. Delegate explicit version/PRAGMA/schema_migrations gate writes to COMPAT.
    for gate in COMPAT.check_gates(frm, to):
        details = gate.get("detail")
        if isinstance(details, list) and details:
            reasons.extend(str(d) for d in details)
        else:
            reasons.append(str(gate.get("statement", "version_gate change")))
    # Also catch any added, removed, or modified PRAGMA user_version write/site
    # across Go (comment-stripped via _strip_go_comments so "/*" in string literals
    # never hides code) and SQL files, covering multiline fmt.Sprintf, SQL line
    # comments, escaped quotes, and all SQLite identifier quoting styles.
    user_version_re = re.compile(r"user_version", re.IGNORECASE)
    ident_strip_re = re.compile(r"""[\\"'`\[\]]""")

    def _strip_sql_comments(sql: str) -> str:
        """Strip SQL -- and /* */ comments while preserving quoted literals."""
        out: list[str] = []
        i = 0
        n = len(sql)
        while i < n:
            ch = sql[i]
            nxt = sql[i + 1] if i + 1 < n else ""
            if ch in ("'", '"', "`"):
                quote = ch
                j = i + 1
                while j < n:
                    if sql[j] == quote:
                        if j + 1 < n and sql[j + 1] == quote:
                            j += 2
                            continue
                        j += 1
                        break
                    j += 1
                out.append(sql[i:j])
                i = j
            elif ch == "[":
                end = sql.find("]", i + 1)
                if end < 0:
                    out.append(sql[i:])
                    break
                out.append(sql[i : end + 1])
                i = end + 1
            elif ch == "-" and nxt == "-":
                end = sql.find("\n", i + 2)
                if end < 0:
                    break
                out.append("\n")
                i = end + 1
            elif ch == "/" and nxt == "*":
                end = sql.find("*/", i + 2)
                if end < 0:
                    break
                out.append(" ")
                i = end + 2
            else:
                out.append(ch)
                i += 1
        return "".join(out)

    def _pragma_uv_windows(path: str, raw: bytes) -> list[str]:
        txt = raw.decode("utf-8", errors="replace")
        if path.endswith(".go"):
            txt = _strip_go_comments(txt)
        else:
            txt = _strip_sql_comments(txt)
        lines = txt.splitlines()
        windows: list[str] = []
        for idx, line in enumerate(lines):
            norm_line = ident_strip_re.sub("", line).lower()
            if "user_version" in norm_line or (
                "pragma" in norm_line
                and idx + 1 < len(lines)
                and user_version_re.search(" ".join(lines[idx : min(len(lines), idx + 4)]))
            ):
                window = "\n".join(lines[idx : min(len(lines), idx + 6)])
                window = re.sub(r"\s+", " ", window).strip().lower()
                windows.append(window)
        return windows

    for path in sorted(set(from_files) | set(to_files)):
        if from_files.get(path) == to_files.get(path):
            continue
        from_win = _pragma_uv_windows(path, from_files.get(path, b""))
        to_win = _pragma_uv_windows(path, to_files.get(path, b""))
        if from_win != to_win:
            reasons.append(f"changed file modifies PRAGMA user_version assignment: {path}")

    # 3. Case-insensitive writable_schema in any changed/added .go or .sql file.
    for path, raw_bytes in sorted(to_files.items()):
        if from_files.get(path) != raw_bytes and b"writable_schema" in raw_bytes.lower():
            reasons.append(f"changed file mentions writable_schema: {path}")

    # 4. Bare DDL fragments in changed Go functions/files.
    for frag in COMPAT.classify_fragments(frm, to):
        reasons.extend(frag.get("detail", [frag.get("statement", "DDL fragment")]))

    # 5. Pre-existing dynamic ADD COLUMN chains whose function or backing slice changed.
    for (path, norm), ddl in sorted(to.ddl_at.items()):
        if not path.endswith(".go") or (path, norm) not in frm.ddl_at or not COMPAT._add_column_placeholder(ddl):
            continue
        if not all(COMPAT.placeholder_source_unchanged(path, off, frm, to) for off in to.ddl_offsets[(path, norm)]):
            reasons.append(f"dynamic ADD COLUMN chain changed in {path}: {norm}")

    # 6. Any dynamic DDL, schema_write, moved DDL, or destructive DDL in a new/changed site.
    for stmt, ddl in to.ddl_list:
        if COMPAT.is_old(stmt, frm, to):
            continue
        if ddl.op == "schema_write":
            reasons.append(f"changed site writes schema table in {stmt.path}: {stmt.norm}")
        elif COMPAT.PLACEHOLDER in stmt.tokens or COMPAT.PRINTF_RE.search(stmt.raw):
            reasons.append(f"changed site contains dynamic DDL in {stmt.path}: {stmt.norm}")
        elif ddl.op in (
            "drop_table",
            "drop_index",
            "drop_view",
            "drop_trigger",
            "rename_table",
            "rename_column",
            "drop_column",
            "create_unique_index",
            "create_trigger",
            "create_view",
        ):
            reasons.append(f"changed site contains non-additive DDL ({ddl.op}) in {stmt.path}: {stmt.norm}")
        elif stmt.norm in from_norms:
            if ddl.op != "create_index":
                reasons.append(f"existing DDL ({ddl.op}) moved or altered caller site in {stmt.path}: {stmt.norm}")
            elif not _has_if_not_exists(stmt.tokens, "index") or (
                ddl.table in from_tables and COMPAT.index_shape(stmt.tokens)
            ):
                reasons.append(f"changed site activates unsafe create_index in {stmt.path}: {stmt.norm}")

    # 7. New or changed row-rewriting DML on existing tables or dynamic targets, and
    # 8. unchanged DDL/DML helpers whose callers changed. A reviewed entry
    # accepts one statement at one site, against one schema of its table.
    acks = {(e["kind"], e["table"], e["review_sha256"]): e["reason"] for e in reviewed or []}
    acknowledged: list[dict] = []
    for hit in COMPAT.classify_data_migrations(frm, to) + COMPAT.classify_changed_callers(frm, to):
        detail = hit.get("detail") or [hit.get("statement", hit["kind"])]
        ack = acks.get((hit["kind"], hit["table"], hit["review_sha256"]))
        if ack is not None and hit["classification"] == "needs_review":
            acknowledged.append({"detail": detail, "reason": ack})
        else:
            reasons.extend(detail)

    # 9. Removed/modified DDL and added DDL analysis.
    for stmt_text in removed:
        reasons.append(f"removed or modified existing DDL: {stmt_text}")

    altered_tables: set[str] = set()
    if added:
        needed = Counter(added_counter)
        for stmt, ddl in to.ddl_list:
            norm = stmt.norm
            if needed[norm] <= 0:
                continue
            needed[norm] -= 1
            ok, reason = _is_additive_ddl(ddl, from_tables, frm, to)
            if not ok and reason:
                reasons.append(reason)
            elif ddl.op == "add_column" and ddl.table and ddl.table in from_tables:
                altered_tables.add(ddl.table)

    # 10. Old-code lint for altered tables.
    if altered_tables:
        new_cols = COMPAT.added_columns(frm, to, altered_tables)
        for hit in COMPAT.lint_from(frm, to, altered_tables, new_cols):
            reasons.extend(hit.get("detail", [hit.get("statement", "old-code lint")]))

    if not removed and not added and not reasons:
        classification = "unchanged"
    elif reasons:
        classification = "non_additive"
    else:
        classification = "additive"

    return {
        "classification": classification,
        "schema_rollback_safe": classification in ("unchanged", "additive"),
        "from": from_ref,
        "to": to_ref,
        "from_commit": from_commit,
        "to_commit": to_commit,
        "gateway_schema_version": {"from": gw_from_v, "to": gw_to_v},
        "seller_schema_version": {"from": sm_from_v, "to": sm_to_v},
        "added": added,
        "removed": removed,
        "reasons": reasons,
        "acknowledged": acknowledged,
    }


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description="Classify gateway SQLite schema rollback safety between two git refs.")
    parser.add_argument("--from", dest="from_ref", required=True, help="Currently running git tag or commit")
    parser.add_argument("--to", dest="to_ref", required=True, help="Target git tag or commit")
    parser.add_argument("--repo", default=str(Path(__file__).resolve().parents[2]), help="Git repository path")
    parser.add_argument("--json", action="store_true", help="Emit JSON output")
    args = parser.parse_args(argv)

    repo = Path(args.repo).resolve()
    try:
        reviewed = COMPAT.load_reviewed(COMPAT.DEFAULT_REVIEWED)
    except COMPAT.InputError as exc:
        print(f"error: {exc}", file=sys.stderr)
        return 2
    result = classify_gateway_schema_diff(repo, args.from_ref, args.to_ref, reviewed)
    if args.json:
        print(json.dumps(result, indent=2, sort_keys=True))
    else:
        print(f"classification: {result['classification']}")
        print(f"schema_rollback_safe: {str(result['schema_rollback_safe']).lower()}")
        print(f"gateway_schema_version: {result['gateway_schema_version']['from']} -> {result['gateway_schema_version']['to']}")
        print(f"seller_schema_version: {result['seller_schema_version']['from']} -> {result['seller_schema_version']['to']}")
        for reason in result["reasons"]:
            print(f"reason: {reason}")
        for ack in result["acknowledged"]:
            print(f"acknowledged: {'; '.join(ack['detail'])}: {ack['reason']}")

    cls = result["classification"]
    if cls in ("unchanged", "additive"):
        return 0
    if cls == "non_additive":
        return 1
    return 2


if __name__ == "__main__":
    raise SystemExit(main())
