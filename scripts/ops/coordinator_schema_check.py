#!/usr/bin/env python3
"""Classify coordinator SQLite DDL/DML/gate changes between two git refs.

Determines whether `coordinator/` SQLite migrations from `--from` to `--to` are
`unchanged`, strictly `additive`, or `non_additive` so a coordinator-only rollout
can safely skip a live database backup when no breaking DDL, row-rewriting data
migration, or gate increase occurred. Reuses `scripts/station-schema-compat.py`.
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


def _is_excluded_coordinator_path(path: str) -> bool:
    if "/testdata/" in f"/{path}/":
        return True
    if COMPAT.is_postgres_path(path):
        return True
    # Postgres bootstrap scripts under coordinator/dist/*.sql are outside internal/stats/.
    if path.startswith("coordinator/dist/") and path.endswith(".sql"):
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


def _load_coordinator_files(repo: Path, commit: str) -> dict[str, bytes]:
    proc = subprocess.run(
        ["git", "-C", str(repo), "ls-tree", "-r", "-z", commit, "--", "coordinator"],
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
        if _is_excluded_coordinator_path(path):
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


def _has_if_not_exists(tokens: list[str], keyword: str) -> bool:
    for idx in range(len(tokens) - 3):
        if tokens[idx] == keyword and tokens[idx + 1 : idx + 4] == ["if", "not", "exists"]:
            return True
    return False


def _is_additive_ddl(
    ddl: object,
    from_tables: set[str],
    frm: object,
    to: object,
) -> tuple[bool, str | None]:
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


def _gate_reasons(frm: object, to: object, from_files: dict[str, bytes], to_files: dict[str, bytes]) -> list[str]:
    reasons: list[str] = []
    for label, model in (("FROM", frm), ("TO", to)):
        for problem in model.gate_problems:
            reasons.append(f"{label} version gate problem: {problem}")
    for group, value in sorted(to.gates.items()):
        old = frm.gates.get(group)
        if old is not None and value > old:
            reasons.append(f"version gate {group} increases {old} -> {value}")
    floor_limit = frm.gate_names.get("billingCompatContract", frm.gates.get("billingCompatContract"))
    for path, where, const in to.floor_args:
        if from_files.get(path) == to_files.get(path):
            continue
        if const is None:
            reasons.append(f"{where} ({path}): compat floor argument is not a gate constant")
            continue
        val = to.gate_names.get(const)
        if val is None:
            reasons.append(f"{where} ({path}): gate constant {const} does not resolve")
        elif floor_limit is not None and val > floor_limit:
            reasons.append(f"{where} ({path}): floor {const}={val} exceeds FROM contract {floor_limit}")
    schema_limit = frm.gates.get("maxKnownSchemaVersion")
    for stmt in to.gate_writes:
        if from_files.get(stmt.path) == to_files.get(stmt.path):
            continue
        for hit in COMPAT.check_gate_write(stmt, to, floor_limit, schema_limit):
            reasons.extend(hit.get("detail", [hit.get("statement", "gate write")]))
    return reasons


def classify_schema_diff(repo: Path, from_ref: str, to_ref: str) -> dict[str, object]:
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
            "from": from_ref,
            "to": to_ref,
            "from_commit": from_commit,
            "to_commit": to_commit,
            "added": [],
            "removed": [],
            "reasons": [f"cannot resolve git ref(s): {', '.join(missing)}"],
        }

    from_files = _load_coordinator_files(repo, from_commit)
    to_files = _load_coordinator_files(repo, to_commit)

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

    # 1. Case-insensitive writable_schema in any changed/added .go or .sql file.
    for path, raw_bytes in sorted(to_files.items()):
        if from_files.get(path) != raw_bytes and b"writable_schema" in raw_bytes.lower():
            reasons.append(f"changed file mentions writable_schema: {path}")

    # 2. Bare DDL fragments in changed Go functions/files.
    for frag in COMPAT.classify_fragments(frm, to):
        reasons.extend(frag.get("detail", [frag.get("statement", "DDL fragment")]))

    # 3. Pre-existing dynamic ADD COLUMN chains whose function or backing slice changed.
    for (path, norm), ddl in sorted(to.ddl_at.items()):
        if not path.endswith(".go") or (path, norm) not in frm.ddl_at or not COMPAT._add_column_placeholder(ddl):
            continue
        if not all(COMPAT.placeholder_source_unchanged(path, off, frm, to) for off in to.ddl_offsets[(path, norm)]):
            reasons.append(f"dynamic ADD COLUMN chain changed in {path}: {norm}")

    # 4. Any dynamic DDL, schema_write, moved DDL, or destructive DDL in a new/changed site.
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

    # 5. New or changed row-rewriting DML on existing tables or dynamic targets.
    for dm in COMPAT.classify_data_migrations(frm, to):
        reasons.extend(dm.get("detail", [dm.get("statement", "data migration")]))

    # 5b. Unchanged DDL/DML helpers whose callers changed (e.g. removed guard).
    for hit in COMPAT.classify_changed_callers(frm, to):
        reasons.extend(hit.get("detail", [hit.get("statement", "changed caller")]))

    # 6. Coordinator version gates (e.g. billingCompatContract*).
    reasons.extend(_gate_reasons(frm, to, from_files, to_files))

    # 7. Removed/modified DDL and added DDL analysis.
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

    # 8. Old-code lint (positional INSERT INTO VALUES, SELECT *, ambiguous columns) for altered tables.
    if altered_tables:
        new_cols = COMPAT.added_columns(frm, to, altered_tables)
        for hit in COMPAT.lint_from(frm, to, altered_tables, new_cols):
            reasons.extend(hit.get("detail", [hit.get("statement", "old-code lint")]))

    if not removed and not added and not reasons:
        return {
            "classification": "unchanged",
            "from": from_ref,
            "to": to_ref,
            "from_commit": from_commit,
            "to_commit": to_commit,
            "added": [],
            "removed": [],
            "reasons": [],
        }

    classification = "non_additive" if reasons else "additive"
    return {
        "classification": classification,
        "from": from_ref,
        "to": to_ref,
        "from_commit": from_commit,
        "to_commit": to_commit,
        "added": added,
        "removed": removed,
        "reasons": reasons,
    }


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description="Classify coordinator SQLite DDL/DML changes between two git refs.")
    parser.add_argument("--from", dest="from_ref", required=True, help="Currently running git tag or commit")
    parser.add_argument("--to", dest="to_ref", required=True, help="Target git tag or commit")
    parser.add_argument("--repo", default=str(Path(__file__).resolve().parents[2]), help="Git repository path")
    parser.add_argument("--json", action="store_true", help="Emit JSON output")
    args = parser.parse_args(argv)

    repo = Path(args.repo).resolve()
    result = classify_schema_diff(repo, args.from_ref, args.to_ref)
    if args.json:
        print(json.dumps(result, indent=2, sort_keys=True))
    else:
        print(f"classification: {result['classification']}")
        for reason in result["reasons"]:
            print(f"reason: {reason}")

    cls = result["classification"]
    if cls in ("unchanged", "additive"):
        return 0
    if cls == "non_additive":
        return 1
    return 2


if __name__ == "__main__":
    raise SystemExit(main())
