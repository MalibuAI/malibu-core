#!/usr/bin/env python3
"""Classify coordinator SQLite DDL changes between two git refs.

Determines whether `coordinator/` SQLite DDL changes from `--from` to `--to` are
`unchanged`, strictly `additive`, or `non_additive` so a coordinator-only rollout
can safely skip a slow live database backup when no destructive/breaking DDL
changed. Reuses the Go/SQL parser from `scripts/station-schema-compat.py`.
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


def _git_resolve(repo: Path, ref: str) -> str | None:
    proc = subprocess.run(
        ["git", "-C", str(repo), "rev-parse", "--verify", f"{ref}^{{commit}}"],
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
        if "/testdata/" in f"/{path}/":
            continue
        if COMPAT.is_postgres_path(path):
            continue
        if (path.endswith(".go") and not path.endswith("_test.go")) or path.endswith(".sql"):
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


def _extract_ddl_statements(contents: dict[str, bytes]) -> tuple[Counter[str], list[tuple[str, object]], set[str]]:
    norms: Counter[str] = Counter()
    parsed_items: list[tuple[str, object]] = []
    tables: set[str] = set()

    for path, raw_bytes in sorted(contents.items()):
        text = raw_bytes.decode("utf-8", errors="replace")
        raw_texts: list[str] = []
        if path.endswith(".sql"):
            raw_texts.append(text)
        else:
            for chain_text, _line in COMPAT.go_string_chains(text):
                raw_texts.append(chain_text)

        for chain_idx, chunk in enumerate(raw_texts):
            for stmt_toks, raw_stmt in COMPAT.split_statements(chunk):
                if not COMPAT.is_ddl(stmt_toks, raw_stmt):
                    continue
                stmt = COMPAT.Stmt(stmt_toks, raw_stmt, path, chain_idx)
                ddl = COMPAT.parse_ddl(stmt)
                norm = stmt.norm
                norms[norm] += 1
                parsed_items.append((norm, ddl))
                if ddl.op == "create_table" and ddl.table:
                    tables.add(ddl.table)
    return norms, parsed_items, tables


def _has_if_not_exists(tokens: list[str], keyword: str) -> bool:
    for idx in range(len(tokens) - 3):
        if tokens[idx] == keyword and tokens[idx + 1 : idx + 4] == ["if", "not", "exists"]:
            return True
    return False


def _references_existing_table(ddl: object, from_tables: set[str]) -> str | None:
    tdef = getattr(ddl, "tdef", None)
    if tdef is None:
        return None
    for constraint in tdef.constraints:
        ctoks = COMPAT.sql_tokens(constraint)
        for idx, tok in enumerate(ctoks):
            if tok == "references" and idx + 1 < len(ctoks) and ctoks[idx + 1] in from_tables:
                return ctoks[idx + 1]
    for col in tdef.columns.values():
        if "references" in col.kinds:
            ctoks = COMPAT.sql_tokens(col.text)
            for idx, tok in enumerate(ctoks):
                if tok == "references" and idx + 1 < len(ctoks) and ctoks[idx + 1] in from_tables:
                    return ctoks[idx + 1]
    return None


def _is_additive_ddl(ddl: object, from_tables: set[str]) -> tuple[bool, str | None]:
    op = ddl.op
    tokens = ddl.stmt.tokens
    if op == "create_table":
        if not ddl.table or not _TABLE_NAME_RE.fullmatch(ddl.table):
            return False, f"unparseable create_table statement: {ddl.stmt.norm}"
        if ddl.table in from_tables:
            return False, f"create_table modifies existing table {ddl.table!r}"
        if not _has_if_not_exists(tokens, "table"):
            return False, f"new create_table {ddl.table!r} lacks IF NOT EXISTS"
        fk_parent = _references_existing_table(ddl, from_tables)
        if fk_parent is not None:
            return False, f"new table {ddl.table!r} has REFERENCES to existing table {fk_parent!r}"
        return True, None
    if op == "create_index":
        if not _has_if_not_exists(tokens, "index"):
            return False, f"new create_index {ddl.name!r} lacks IF NOT EXISTS"
        return True, None
    if op == "add_column":
        if not ddl.table or ddl.column is None:
            return False, f"unparseable add_column statement: {ddl.stmt.norm}"
        col = ddl.column
        if col.pk:
            return False, f"add_column {ddl.table}.{col.name} sets PRIMARY KEY"
        if "unique" in col.kinds:
            return False, f"add_column {ddl.table}.{col.name} adds UNIQUE constraint"
        if "references" in col.kinds:
            return False, f"add_column {ddl.table}.{col.name} adds REFERENCES constraint"
        if col.notnull and col.default is None:
            return False, f"add_column {ddl.table}.{col.name} is NOT NULL without DEFAULT"
        return True, None
    return False, f"non-additive DDL ({op}): {ddl.stmt.norm}"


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

    from_norms, _from_items, from_tables = _extract_ddl_statements(from_files)
    to_norms, to_items, _to_tables = _extract_ddl_statements(to_files)

    removed_counter = from_norms - to_norms
    added_counter = to_norms - from_norms
    removed = sorted(removed_counter.elements())
    added = sorted(added_counter.elements())

    reasons: list[str] = []
    # Fail closed if a changed coordinator Go file introduces writable_schema.
    for path, raw_bytes in sorted(to_files.items()):
        if path.endswith(".go") and from_files.get(path) != raw_bytes:
            if b"writable_schema" in raw_bytes:
                reasons.append(f"changed file mentions writable_schema: {path}")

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

    for stmt in removed:
        reasons.append(f"removed or modified existing DDL: {stmt}")

    if added:
        needed = Counter(added_counter)
        for norm, ddl in to_items:
            if needed[norm] <= 0:
                continue
            needed[norm] -= 1
            ok, reason = _is_additive_ddl(ddl, from_tables)
            if not ok and reason:
                reasons.append(reason)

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
    parser = argparse.ArgumentParser(description="Classify coordinator SQLite DDL changes between two git refs.")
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
