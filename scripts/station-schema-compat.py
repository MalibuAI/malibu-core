#!/usr/bin/env python3
"""Prove statically that a candidate commit's SQLite schema is backward compatible.

"Backward compatible from FROM to TO" means the SQL that the FROM binaries run
keeps working against the schema the TO binaries create and migrate. Only then
may the Pearl updater run old and new gateway processes side by side on one
database (blue/green) and roll back to old binaries without restoring a
snapshot. The updater skips its stop-the-world snapshot/buyer-hold path only
when the candidate's signed pearl-release.json lists the live release's
`database_schema_fingerprint` in `database_schema_compatible_from`; the release
workflow fills that list with the `--candidates` mode below.

Usage:
  station-schema-compat.py --from <commit> --to <commit> [--reviewed <path>] [--json]
  station-schema-compat.py --to <commit> --candidates <tag>... [--reviewed <path>]

Both trees are read through git (no checkout). The proof mode prints a JSON
verdict on stdout and exits 0 only when `"compatible": true`; it exits 1 when
any rule fails (violations listed in the verdict and, without --json, on
stderr) and 2 on usage or IO errors. The candidates mode prints a JSON list of
the fingerprints (station-database-schema-fingerprint.py algorithm) of the
candidate tags the proof passes for; tags that cannot be read or fail the
proof are omitted (reported on stderr), the TO fingerprint itself is never
listed, and it exits 0 unless TO or the reviewed file cannot be read.

Rules:
 1. SQL is extracted from every non-test Go file (not `_test.go`, not under
    `testdata/`) and every `.sql` file under coordinator/ and gateway/. Go
    string literals joined by `+` form one text; a non-literal operand in the
    chain becomes the placeholder `__go_expr__`. A chain containing `%w`
    (an fmt.Errorf message) is skipped only when it carries no DDL keyword
    (CREATE/ALTER/DROP/RENAME/REINDEX, sqlite_master/sqlite_schema). Texts are
    split into statements (quotes, comments, parentheses, Postgres dollar
    quotes and trigger `BEGIN ... END` bodies are respected) and normalized
    (comments dropped, whitespace collapsed, case folded outside string
    literals) for comparison.
 2. DDL statements (CREATE/ALTER/DROP of tables, indexes, views, triggers and
    any other object, bare ` ADD COLUMN <def>` fragments, and writes to
    sqlite_master/sqlite_schema), and row-rewriting DML (rule 2b), count as
    ADDED unless FROM provably ran them the same way: the file exists in FROM;
    a statement in a Go function sits in a function byte-identical in FROM
    (its callers are not compared); a package-level constant/var (any form:
    typed, grouped, composite element) has an identical declaration line and
    text in FROM, and every site referencing its name (unqualified in the
    package, `pkg.Name` anywhere in the same module, followed through
    package-level declarations up to 3 levels) is byte-identical with the
    same set of sites in FROM; a .sql file is byte-identical and embedded by
    identical `//go:embed` sites whose vars pass the same reference rule.
    For a statement in a function F, every site referencing F (one level:
    callers, method values, initializers; unqualified or `.F` in the same
    package directory, `pkg.F` module-wide for exported plain functions) must
    exist in FROM, else the statement is added; with the same sites but a
    changed caller body it is needs_review (`reused`) per (statement site,
    changed caller).
    An added statement whose text FROM also has at the same site (or an
    identical CREATE anywhere) and that would otherwise be an error or
    "unchanged" is needs_review (`reused`, per call site); a FROM drop or
    rename reused from another site stays an error. A plain non-unique index,
    and objects recreated identically inside a recognized rebuild, stay ok;
    an ADD COLUMN identical to FROM's is ok. Each added statement is classified ok / needs_review / error:
    - CREATE TABLE of a table not defined in FROM: ok.
    - CREATE TABLE of a table defined in FROM (any CREATE TABLE of it, or of a
      rebuild target renamed to it): its columns are compared with the closest
      FROM definition (preferring the same file, then the same module and file
      type) plus FROM's ADD COLUMNs of the table. Every FROM column must remain
      (in the body or a TO ADD COLUMN) with the same declared type, NOT NULL,
      PRIMARY KEY, DEFAULT and non-CHECK constraint text; every new column must
      be nullable or have a DEFAULT, and carry no UNIQUE/REFERENCES (error
      otherwise); column order may change; changed non-CHECK table constraints
      or table options: error. Only CHECK changes (on a column or the table)
      and a new column with a CHECK are needs_review (kind `constraints`); a
      new column whose CHECK rejects its own DEFAULT (evaluated in an
      in-memory sqlite3) is an error. This mirrors the updater's runtime schema
      check, which rejects everything else, so no ack can let it through.
    - ALTER TABLE ... ADD COLUMN (also fragments): ok, error when NOT NULL
      without DEFAULT or PRIMARY KEY or with UNIQUE/REFERENCES, needs_review
      (`constraints`) with CHECK. A fragment or placeholder table is resolved to
      the TO tables whose CREATE TABLE gained that column; unresolved, or a
      column name/definition that is a placeholder: needs_review
      (`unanalyzable`).
    - A CREATE INDEX/TRIGGER/VIEW whose name FROM already defines (SQLite and
      Postgres definitions kept apart): ok when the normalized text is
      identical, error (`changed_*`) otherwise. A SQLite index/trigger/view FROM
      defines and TO no longer defines: error (`removed_*`).
    - CREATE INDEX: ok, unless on a FROM table its key or WHERE clause calls
      a function (identifier followed by "(", excluding IN/AND/OR/NOT/EXISTS/
      BETWEEN/LIKE/IS/CASE), or uses ->, ->>, REGEXP, MATCH or a COLLATE
      other than BINARY/NOCASE/RTRIM: error.
    - A new table with REFERENCES (column or FOREIGN KEY) to a FROM table:
      error (`references`): with foreign_keys=ON an old DELETE of the parent
      fails or a CASCADE rewrites rows.
    - A new column (ADD COLUMN, new table column of an existing table, or in
      a rebuild) with a COLLATE other than BINARY/NOCASE/RTRIM: error. So is
      one whose DEFAULT calls a function (identifier followed by "(", builtins
      included) or uses -> / ->>; CURRENT_TIMESTAMP/DATE/TIME stay allowed. A
      partial-index ESCAPE literal that is not exactly one character: error.
    - A rebuild of T whose DROP TABLE would cascade (FROM tables, or TO tables
      that exist in FROM, referencing T with ON DELETE CASCADE / SET NULL /
      SET DEFAULT): error; other referencing tables are listed in the item
      and its ack context. CREATE UNIQUE INDEX or CREATE TRIGGER on a FROM table: error.
    - CREATE VIEW: needs_review (`view`).
    - DROP TABLE/INDEX/VIEW/TRIGGER, RENAME (table or column), DROP COLUMN:
      error, except inside a recognized rebuild of table T within one Go
      literal chain: [DROP TABLE IF EXISTS N;] CREATE TABLE N (...);
      INSERT INTO N (cols) SELECT ... FROM T; DROP TABLE T;
      ALTER TABLE N RENAME TO T. A rebuild is needs_review (`rebuild`, its
      statements joined by ";\n"), N's columns are checked against FROM's T
      with the column rule (errors still fail), the INSERT must copy every
      column that T had, and every FROM SQLite index/trigger of T in the same
      module (not .sql files, not internal/stats/ Postgres definitions) must be
      recreated identically (error otherwise).
    - Added DDL containing printf verbs (%s %d %v %q), a placeholder object
      name, a CREATE/ALTER/DROP keyword split off from its object (also an
      upper-case keyword literal such as "DROP" or "ALTER TABLE"), any other
      object kind, a write to sqlite_master/sqlite_schema, or that does not
      parse: needs_review (`unanalyzable`).
    - An ADD COLUMN whose column comes from runtime values
      (`"ADD COLUMN "+c.name+" "+c.ddl`), whichever file changed: needs_review
      (`unanalyzable`) unless its enclosing function is byte-identical in FROM
      and so is everything it ranges over: inline literals and locals are part
      of the function; a package variable's declaration (any file of the
      package) and a no-argument package function `f()` must be identical in
      FROM's file at the same path; any other range expression counts as
      changed.
    - A Go literal chain that is `ALTER TABLE <t>` with nothing analysable
      after it, or that starts with DROP COLUMN / RENAME COLUMN / RENAME TO /
      DROP TABLE / DROP INDEX (outside a recognized rebuild), new or not:
      needs_review (`unanalyzable`) unless its enclosing function (or, at
      package level, its source line) is byte-identical in FROM's same file.
    - A new trigger whose body names any FROM table, on any table: error.
    - A new column whose CHECK names another column of the table: error.
    - In a rebuild, a FROM column whose definition text without CHECK clauses
      (normalized; clause order and NULL keywords kept) changes: error.
    - A changed non-test Go file that mentions `writable_schema` (direct
      sqlite_master edits are invisible to this parser): needs_review
      (`unanalyzable`, table "*").
 2b. Data migrations: in a changed non-test Go/.sql file, every new (same
    occurrence diff) UPDATE, DELETE, INSERT ... SELECT, upsert (ON CONFLICT
    ... DO UPDATE), REPLACE or INSERT OR REPLACE on a table FROM defines is
    needs_review (`data_migration`), package-level constants included; its
    ack context is FROM's table definitions plus every FROM statement writing
    or reading the table. data_migration and unanalyzable acks are per call
    site: their hash includes the file path and the enclosing function. A new
    rewrite whose target is built at runtime (placeholder, printf verb) or
    does not parse: needs_review (`unanalyzable`). A FROM package-level
    constant holding DDL or rewriting DML, unchanged in TO, that a function
    references for the first time: needs_review (`unanalyzable` /
    `data_migration`) per new referencing function. Chains holding `%w` are analyzed when they start with a
    DML verb or carry a DDL keyword. Request-path scope cannot be proven
    statically, so none is exempt; the item names the enclosing function. A
    rebuild's copy INSERT is part of the rebuild item.
 3. Old-code lint on the FROM tree for every table whose definition changes
    (CREATE TABLE of an existing table that differs, ADD COLUMN, rebuild):
    `INSERT [OR x] INTO T VALUES`, `INSERT ... INTO T SELECT` without a column
    list (also `INSERT INTO T AS a VALUES`), a bare `*` anywhere in the
    select list / `T.*` / `alias.*` reading T (also `main.T`, `(T)`, `[T]`),
    `RETURNING *` on T: error; `REPLACE INTO T` / `INSERT OR REPLACE INTO T`:
    needs_review (`replace`), since a replace resets new columns. A star
    select over a FROM view whose body names T: error. For each column a
    table gains, a FROM statement reading T with another table that names the
    column unqualified, or uses NATURAL JOIN / JOIN ... USING with T:
    needs_review (`ambiguous_column`).
 4. Version gates: every assignment to a `maxKnown*Version` (gateway) or
    `billingCompatContract*` (coordinator) constant must be a plain integer
    literal or another such constant (error otherwise), and a TO maximum above
    FROM's is an error: the FROM binaries would refuse the migrated database.
    Gate-table writes are analyzed through VALUES rows, `SET col = v`, row-value
    `SET (a, b) = (x, y)` and upsert `ON CONFLICT ... DO UPDATE SET` (where
    `excluded.col` stands for the VALUES entry); INSERT ... SELECT, expressions
    and any other form are errors.
    Every TO call of recordBillingCompatFloorAt/Exec must pass a gate constant
    (directly, or through one parameter of the enclosing function whose every
    caller passes one) whose TO value is at most FROM's billingCompatContract;
    every TO write to billing_compat_floor / schema_migrations must write a
    literal at most FROM's billingCompatContract / maxKnownSchemaVersion
    (a `?` is allowed only inside the floor writer, whose callers are checked).
    Anything else is an error.
 5. needs_review items fail unless acknowledged in the reviewed file (default
    scripts/station-schema-compat-reviewed.json): a JSON list of
    {"table", "kind", "review_sha256", "reason"} objects, matched on kind, table
    and review_sha256. review_sha256 is the sha256 of a JSON object holding the
    kind, the table, the normalized statement and its context: for added DDL
    the FROM tree's CREATE TABLE / ADD COLUMN / index / trigger statements of
    the table plus FROM's normalized DML writing it (so an ack for v2->v3 does
    not cover v1->v3 when the table or its writers differed), for lint
    items the TO tree's ones (so later column changes need a new review), and
    for file-level items the FROM and TO file digests. Any edit of the
    statement or its context needs a new review. Unacknowledged items print
    the exact entry to add.

Not proven (reviewers own these): behavior of old code against data that only
new code writes (e.g. a widened CHECK admitting values old code
misinterprets), old code that inspects sqlite_master/PRAGMA table_info text
and rebuilds when it does not match, SQL built entirely at runtime, and
side-by-side process semantics (e.g. startup sweeps that are not
instance-scoped). It is a gate that fails closed on what it can see.
"""

from __future__ import annotations

import argparse
import fnmatch
import hashlib
import importlib.util
import json
import re
import sys
from collections import Counter
from dataclasses import dataclass, field
from pathlib import Path, PurePosixPath

SCRIPT_DIR = Path(__file__).resolve().parent
DEFAULT_REVIEWED = SCRIPT_DIR / "station-schema-compat-reviewed.json"
PLACEHOLDER = "__go_expr__"
# Only what the updater's runtime schema check also accepts can be acknowledged:
# new triggers/unique keys on existing tables and changed indexes/views/triggers
# are hard errors (the runtime check would roll the release back).
REVIEW_KINDS = (
    "constraints", "rebuild", "view", "replace", "unanalyzable", "data_migration", "ambiguous_column", "reused",
)
# Postgres (stats database) definitions that share table names with SQLite ones.
POSTGRES_PATH_RE = re.compile(r"(?:^|/)internal/stats/")


def is_postgres_path(path: str) -> bool:
    return bool(POSTGRES_PATH_RE.search(path))
SHA_RE = re.compile(r"^[0-9a-f]{64}$")
PRINTF_RE = re.compile(r"%[-+# 0]*\d*(?:\.\d+)?[sdvq]")
TAG_RE = re.compile(r"^v\d+\.\d+\.\d+$")


def _load_fingerprint_module():
    spec = importlib.util.spec_from_file_location(
        "station_database_schema_fingerprint", SCRIPT_DIR / "station-database-schema-fingerprint.py"
    )
    module = importlib.util.module_from_spec(spec)
    assert spec.loader is not None
    spec.loader.exec_module(module)
    return module


FP = _load_fingerprint_module()


class InputError(Exception):
    """A tree or the reviewed file cannot be read (exit 2)."""


def sha256_text(text: str) -> str:
    return hashlib.sha256(text.encode("utf-8")).hexdigest()


# --------------------------------------------------------------------------
# Go source: string literal chains


def _decode_go_escapes(body: str) -> str:
    out: list[str] = []
    i = 0
    simple = {"a": "\a", "b": "\b", "f": "\f", "n": "\n", "r": "\r", "t": "\t", "v": "\v", "\\": "\\", "'": "'", '"': '"'}
    while i < len(body):
        ch = body[i]
        if ch != "\\" or i + 1 >= len(body):
            out.append(ch)
            i += 1
            continue
        nxt = body[i + 1]
        if nxt in simple:
            out.append(simple[nxt])
            i += 2
        elif nxt == "x":
            out.append(chr(int(body[i + 2 : i + 4] or "0", 16)))
            i += 4
        elif nxt == "u":
            out.append(chr(int(body[i + 2 : i + 6] or "0", 16)))
            i += 6
        elif nxt == "U":
            out.append(chr(int(body[i + 2 : i + 10] or "0", 16)))
            i += 10
        elif nxt in "01234567":
            out.append(chr(int(body[i + 1 : i + 4], 8)))
            i += 4
        else:
            out.append(nxt)
            i += 2
    return "".join(out)


def go_tokens(src: str, positions: list[int] | None = None) -> list[tuple[str, str]]:
    """Tokenize Go source; when positions is given, append each token's offset."""
    toks: list[tuple[str, str]] = []
    i, n = 0, len(src)

    def emit(tok: tuple[str, str]) -> None:
        toks.append(tok)
        if positions is not None:
            positions.append(i)

    while i < n:
        ch = src[i]
        if ch.isspace():
            i += 1
        elif src.startswith("//", i):
            j = src.find("\n", i)
            i = n if j < 0 else j
        elif src.startswith("/*", i):
            j = src.find("*/", i + 2)
            i = n if j < 0 else j + 2
        elif ch == "`":
            j = src.find("`", i + 1)
            j = n if j < 0 else j
            emit(("str", src[i + 1 : j].replace("\r", "")))
            i = j + 1
        elif ch == '"' or ch == "'":
            j = i + 1
            while j < n and src[j] != ch and src[j] != "\n":
                j += 2 if src[j] == "\\" else 1
            if ch == '"':
                emit(("str", _decode_go_escapes(src[i + 1 : j])))
            else:
                emit(("rune", src[i : j + 1]))
            i = j + 1
        elif ch.isalpha() or ch == "_":
            j = i + 1
            while j < n and (src[j].isalnum() or src[j] == "_"):
                j += 1
            emit(("ident", src[i:j]))
            i = j
        elif ch.isdigit():
            j = i + 1
            while j < n and (src[j].isalnum() or src[j] in "._"):
                j += 1
            emit(("num", src[i:j]))
            i = j
        else:
            emit(("op", ch))
            i += 1
    return toks


def _operand_end(toks: list[tuple[str, str]], k: int) -> int:
    """Index after a simple Go operand (ident, selector, call, index) at k."""
    n = len(toks)
    if k >= n:
        return k
    if toks[k][0] in ("ident", "num"):
        j = k + 1
    elif toks[k] == ("op", "("):
        j = _skip_group(toks, k)
    else:
        return k
    while j < n:
        if toks[j] == ("op", ".") and j + 1 < n and toks[j + 1][0] == "ident":
            j += 2
        elif toks[j] in (("op", "("), ("op", "[")):
            j = _skip_group(toks, j)
        else:
            break
    return j


def _skip_group(toks: list[tuple[str, str]], k: int) -> int:
    depth = 0
    for j in range(k, len(toks)):
        if toks[j][0] == "op" and toks[j][1] in "([{":
            depth += 1
        elif toks[j][0] == "op" and toks[j][1] in ")]}":
            depth -= 1
            if depth == 0:
                return j + 1
    return len(toks)


def go_string_chains(
    src: str, toks: list[tuple[str, str]] | None = None, positions: list[int] | None = None
) -> list[tuple[str, int]]:
    """Literal chains joined by `+`, with the offset of their first literal."""
    if toks is None or positions is None:
        positions = []
        toks = go_tokens(src, positions)
    chains: list[tuple[str, int]] = []
    i, n = 0, len(toks)
    while i < n:
        if toks[i][0] != "str":
            i += 1
            continue
        parts = [toks[i][1]]
        j = i + 1
        while j < n and toks[j] == ("op", "+") and not (j + 1 < n and toks[j + 1] == ("op", "=")):
            k = j + 1
            if k < n and toks[k][0] == "str":
                parts.append(toks[k][1])
                j = k + 1
                continue
            end = _operand_end(toks, k)
            if end == k:
                break
            parts.append(PLACEHOLDER)
            j = end
        chains.append(("".join(parts), positions[i]))
        i = max(j, i + 1)
    return chains


# --------------------------------------------------------------------------
# SQL tokenizing, splitting, normalizing

SQL_TOKEN_RE = re.compile(
    r"""
     (?P<ws>\s+)
    |(?P<br>\[[^\]\n]*\])
    |(?P<lc>--[^\n]*)
    |(?P<bc>/\*.*?(?:\*/|\Z))
    |(?P<str>'(?:[^']|'')*'?)
    |(?P<dq>"(?:[^"]|"")*"?)
    |(?P<bq>`[^`]*`?)
    |(?P<dollar>\$(?P<dtag>[A-Za-z_]*)\$.*?(?:\$(?P=dtag)\$|\Z))
    |(?P<word>[A-Za-z_][A-Za-z0-9_$]*)
    |(?P<num>\d+(?:\.\d*)?(?:[eE][+-]?\d+)?|\.\d+)
    |(?P<param>[?:@$]\w*)
    |(?P<op><=|>=|<>|!=|==|\|\||<<|>>|::|->>|->|.)
    """,
    re.S | re.X,
)
NO_SPACE_AFTER = {"(", "."}
NO_SPACE_BEFORE = {"(", ")", ",", "."}


def join_tokens(toks: list[str]) -> str:
    out: list[str] = []
    prev = None
    for tok in toks:
        if prev is not None and prev not in NO_SPACE_AFTER and tok not in NO_SPACE_BEFORE:
            out.append(" ")
        out.append(tok)
        prev = tok
    return "".join(out)


@dataclass
class Stmt:
    tokens: list[str]
    raw: str
    path: str
    chain: int
    offset: int = 0
    scope: str = "package"  # enclosing Go function name, "package" or "sql"
    decl: str = ""  # package level: the declared Go name holding the statement

    @property
    def key(self) -> tuple[str, str, str]:
        return (self.path, self.scope, self.norm)

    @property
    def norm(self) -> str:
        return join_tokens(self.tokens)

    @property
    def sha(self) -> str:
        return sha256_text(self.norm)


def _norm_token(m: re.Match) -> str | None:
    kind = m.lastgroup
    value = m.group(0)
    if kind in ("ws", "lc", "bc"):
        return None
    if kind == "word":
        return value.lower()
    if kind in ("dq", "bq", "br"):
        inner = value[1:-1] if len(value) >= 2 else value[1:]
        return inner.lower() if re.fullmatch(r"[A-Za-z_][A-Za-z0-9_$]*", inner) else value
    return value


def sql_tokens(text: str) -> list[str]:
    return [tok for tok in (_norm_token(m) for m in SQL_TOKEN_RE.finditer(text)) if tok is not None]


def split_statements(text: str) -> list[tuple[list[str], str]]:
    """Split SQL text into (tokens, raw text) statements."""
    result: list[tuple[list[str], str]] = []
    cur: list[str] = []
    start = 0
    depth = case_depth = 0
    trigger = in_body = body_done = False
    for m in SQL_TOKEN_RE.finditer(text):
        tok = _norm_token(m)
        if tok is None:
            continue
        if tok == ";" and depth == 0 and (not in_body or body_done):
            if cur:
                result.append((cur, text[start : m.start()]))
            cur, depth, case_depth = [], 0, 0
            trigger = in_body = body_done = False
            continue
        if not cur:
            start = m.start()
        cur.append(tok)
        if tok == "(":
            depth += 1
        elif tok == ")":
            depth = max(0, depth - 1)
        if not trigger and cur[0] == "create" and len(cur) <= 3 and tok == "trigger":
            trigger = True
        elif trigger and not in_body and tok == "begin":
            in_body = True
        elif in_body and tok == "case":
            case_depth += 1
        elif in_body and tok == "end":
            if case_depth:
                case_depth -= 1
            else:
                body_done = True
    if cur:
        result.append((cur, text[start:]))
    return result


# --------------------------------------------------------------------------
# DDL parsing

OBJECT_KINDS = {
    "table", "index", "view", "trigger", "virtual", "function", "procedure", "schema", "extension", "type",
    "sequence", "role", "user", "policy", "materialized", "database", "domain", "aggregate", "operator",
    "rule", "publication", "subscription", "unique",
}
COLUMN_CONSTRAINT_STARTS = {
    "constraint", "primary", "not", "null", "unique", "check", "default", "collate", "references", "generated", "as",
}
TABLE_CONSTRAINT_STARTS = {"constraint", "primary", "unique", "check", "foreign"}


def is_ddl(toks: list[str], raw: str = "") -> bool:
    if len(toks) >= 3 and toks[0] == "add" and toks[1] == "column":
        return True
    if not toks or toks[0] not in ("create", "alter", "drop"):
        return False
    # A keyword split off from its object ("CREATE " + kind + ...): unanalyzable.
    if PLACEHOLDER in toks[1:3]:
        return True
    if len(toks) <= 2 and all(t in OBJECT_KINDS | {"temp", "temporary"} for t in toks[1:]):
        return True  # "drop", "DROP INDEX " ...: the object is joined on at runtime
    if len(toks) < 3:
        return False
    i = 1
    while i < len(toks) and toks[i] in ("temp", "temporary", "or", "replace", "unique", "if", "not", "exists"):
        if toks[i] == "unique":
            return True
        i += 1
    return i < len(toks) and toks[i] in OBJECT_KINDS


def _skip(toks: list[str], i: int, words: tuple[str, ...]) -> int:
    if toks[i : i + len(words)] == list(words):
        return i + len(words)
    return i


def _name(toks: list[str], i: int) -> tuple[str | None, int]:
    if i >= len(toks):
        return None, i
    name = toks[i]
    i += 1
    if i + 1 < len(toks) and toks[i] == ".":
        name = toks[i + 1]
        i += 2
    if not re.fullmatch(r"[a-z_][a-z0-9_$]*", name):
        return None, i
    return name, i


def _split_top(toks: list[str], sep: str = ",") -> list[list[str]]:
    items: list[list[str]] = [[]]
    depth = 0
    for tok in toks:
        if tok == "(":
            depth += 1
        elif tok == ")":
            depth -= 1
        if tok == sep and depth == 0:
            items.append([])
        else:
            items[-1].append(tok)
    return [item for item in items if item]


def _close_paren(toks: list[str], i: int) -> int:
    depth = 0
    for j in range(i, len(toks)):
        if toks[j] == "(":
            depth += 1
        elif toks[j] == ")":
            depth -= 1
            if depth == 0:
                return j
    return -1


@dataclass
class ColumnDef:
    name: str
    type: str
    notnull: bool
    pk: bool
    default: str | None
    sig: tuple[str, ...]
    kinds: frozenset[str]
    text: str = ""


def parse_column(toks: list[str]) -> ColumnDef | None:
    if not toks or not re.fullmatch(r"[a-z_][a-z0-9_$]*", toks[0]):
        return None
    name = toks[0]
    i = 1
    depth = 0
    type_toks: list[str] = []
    while i < len(toks):
        tok = toks[i]
        if depth == 0 and tok in COLUMN_CONSTRAINT_STARTS:
            break
        depth += tok == "("
        depth -= tok == ")"
        type_toks.append(tok)
        i += 1
    segments: list[list[str]] = []
    depth = 0
    for tok in toks[i:]:
        starts = depth == 0 and tok in COLUMN_CONSTRAINT_STARTS
        if starts and segments:
            last = segments[-1]
            if last in (["not"], ["default"]) or (last[0] == "constraint" and len(last) == 2) or (
                tok == "as" and last[0] == "generated"
            ):
                starts = False
        if starts:
            segments.append([tok])
        elif not segments:
            return None
        else:
            segments[-1].append(tok)
        depth += tok == "("
        depth -= tok == ")"
    notnull = pk = False
    default = None
    sig: list[str] = []
    kinds: set[str] = set()
    for seg in segments:
        body = seg[2:] if seg[0] == "constraint" else seg
        head = body[0] if body else ""
        if head == "not" and body[1:2] == ["null"]:
            notnull = True
        if head == "primary":
            pk = True
        if head == "default":
            default = join_tokens(body)
            continue
        if head == "null":
            continue
        kinds.add(head)
        sig.append(join_tokens(seg))
    return ColumnDef(name, join_tokens(type_toks), notnull, pk, default, tuple(sorted(sig)), frozenset(kinds), join_tokens(toks))


@dataclass
class TableDef:
    name: str
    columns: dict[str, ColumnDef]
    constraints: tuple[str, ...]
    options: str
    path: str = ""


def parse_create_table(toks: list[str]) -> tuple[str | None, TableDef | None]:
    i = 1
    while i < len(toks) and toks[i] in ("temp", "temporary"):
        i += 1
    if toks[i : i + 1] != ["table"]:
        return None, None
    i = _skip(toks, i + 1, ("if", "not", "exists"))
    name, i = _name(toks, i)
    if name is None or toks[i : i + 1] != ["("]:
        return name, None
    end = _close_paren(toks, i)
    if end < 0:
        return name, None
    columns: dict[str, ColumnDef] = {}
    constraints: list[str] = []
    pk_cols: list[str] = []
    for item in _split_top(toks[i + 1 : end]):
        head = item[2] if item[0] == "constraint" and len(item) > 2 else item[0]
        if head in TABLE_CONSTRAINT_STARTS:
            constraints.append(join_tokens(item))
            if head == "primary" and "(" in item:
                start = item.index("(")
                for col in _split_top(item[start + 1 : _close_paren(item, start)]):
                    pk_cols.append(col[0])
            continue
        col = parse_column(item)
        if col is None:
            return name, None
        columns[col.name] = col
    for col in pk_cols:
        if col in columns:
            columns[col].pk = True
    return name, TableDef(name, columns, tuple(sorted(constraints)), join_tokens(toks[end + 1 :]))


@dataclass
class Ddl:
    op: str
    stmt: Stmt
    table: str | None = None
    name: str | None = None
    column: ColumnDef | None = None
    tdef: TableDef | None = None
    new_name: str | None = None


def parse_ddl(stmt: Stmt) -> Ddl:
    t = stmt.tokens
    if len(t) < 3 or PLACEHOLDER in t[1:2]:
        return Ddl("unanalyzable", stmt)
    if t[0] == "add":
        col = parse_column(t[2:])
        return Ddl("add_column", stmt, table=None, column=col) if col else Ddl("unanalyzable", stmt)
    if t[0] == "create":
        i = 1
        unique = False
        while i < len(t) and t[i] in ("temp", "temporary", "or", "replace", "unique"):
            unique = unique or t[i] == "unique"
            i += 1
        kind = t[i] if i < len(t) else ""
        if kind == "table" and not unique:
            name, tdef = parse_create_table(t)
            if name is None or tdef is None:
                return Ddl("unanalyzable", stmt, table=name)
            return Ddl("create_table", stmt, table=name, tdef=tdef)
        if kind == "index":
            j = _skip(t, i + 1, ("if", "not", "exists"))
            name, j = _name(t, j)
            if name is None or t[j : j + 1] != ["on"]:
                return Ddl("unanalyzable", stmt)
            table, _ = _name(t, j + 1)
            if table is None:
                return Ddl("unanalyzable", stmt)
            return Ddl("create_unique_index" if unique else "create_index", stmt, table=table, name=name)
        if kind in ("trigger", "view") and not unique:
            j = _skip(t, i + 1, ("if", "not", "exists"))
            name, j = _name(t, j)
            table = name
            if kind == "trigger" and "on" in t[j:]:
                table, _ = _name(t, t.index("on", j) + 1)
            if name is None:
                return Ddl("unanalyzable", stmt)
            return Ddl("create_" + kind, stmt, table=table, name=name)
        return Ddl("unanalyzable", stmt)
    if t[0] == "drop":
        kind = t[1]
        if kind in ("table", "index", "view", "trigger"):
            j = _skip(t, 2, ("if", "exists"))
            name, _ = _name(t, j)
            if name is None:
                return Ddl("unanalyzable", stmt)
            return Ddl("drop_" + kind, stmt, table=name if kind == "table" else None, name=name)
        return Ddl("unanalyzable", stmt)
    if t[0] == "alter" and t[1] == "table":
        table, j = _name(t, 2)
        if table is None:
            return Ddl("unanalyzable", stmt)
        rest = t[j:]
        if rest[:1] == ["add"]:
            k = 2 if rest[1:2] == ["column"] else 1
            col = parse_column(rest[k:])
            return Ddl("add_column", stmt, table=table, column=col) if col else Ddl("unanalyzable", stmt, table=table)
        if rest[:2] == ["rename", "to"]:
            new, _ = _name(rest, 2)
            return Ddl("rename_table", stmt, table=table, new_name=new)
        if rest[:1] == ["rename"]:
            return Ddl("rename_column", stmt, table=table)
        if rest[:1] == ["drop"]:
            return Ddl("drop_column", stmt, table=table)
        return Ddl("unanalyzable", stmt, table=table)
    return Ddl("unanalyzable", stmt)


def parse_insert(toks: list[str]) -> tuple[str | None, list[str] | None, str | None]:
    """(target, column list or None, source table of a top-level SELECT ... FROM)."""
    if "into" not in toks[:4]:
        return None, None, None
    i = toks.index("into") + 1
    target, i = _name(toks, i)
    cols = None
    if toks[i : i + 1] == ["("]:
        end = _close_paren(toks, i)
        cols = [c[0] for c in _split_top(toks[i + 1 : end])]
        i = end + 1
    source = None
    depth = 0
    seen_select = False
    for j in range(i, len(toks)):
        tok = toks[j]
        depth += tok == "("
        depth -= tok == ")"
        if depth == 0 and tok == "select":
            seen_select = True
        if depth == 0 and seen_select and tok == "from" and j + 1 < len(toks):
            source, _ = _name(toks, j + 1)
            break
    return target, cols, source


# --------------------------------------------------------------------------
# Tree model


@dataclass
class Rebuild:
    table: str
    new: str
    create: Stmt
    insert: Stmt
    statements: list[Stmt]
    tdef: TableDef | None
    insert_cols: list[str]
    path: str = ""

    @property
    def norm(self) -> str:
        return ";\n".join(s.norm for s in self.statements)


@dataclass
class TreeModel:
    commit: str
    contents: dict[str, bytes]
    statements: list[Stmt] = field(default_factory=list)
    # DDL keyed per file: (path, normalized statement) -> parsed statement.
    ddl_at: dict[tuple[str, str], Ddl] = field(default_factory=dict)
    ddl_offsets: dict[tuple[str, str], list[int]] = field(default_factory=dict)
    table_defs: dict[str, list[TableDef]] = field(default_factory=dict)
    table_ctx: dict[str, set[str]] = field(default_factory=dict)
    add_columns: dict[str, dict[str, ColumnDef]] = field(default_factory=dict)
    rebuilds: list[Rebuild] = field(default_factory=list)
    rebuild_members: dict[tuple[str, str], Rebuild] = field(default_factory=dict)
    # Every DDL occurrence, and recognized rebuild membership per statement object.
    ddl_list: list[tuple[Stmt, Ddl]] = field(default_factory=list)
    rebuild_of: dict[int, Rebuild] = field(default_factory=dict)
    # (path, offset, scope, reason) of Go chains that are DDL fragments.
    fragments: list[tuple[str, int, str, str]] = field(default_factory=list)
    # Go source index for deciding whether a statement is unchanged AND runs
    # from unchanged sites: path -> (text, tokens, positions, function spans),
    # identifier -> [(path, position, qualified)], //go:embed declarations,
    # package-level statements (path, declared name, norm, header line).
    go: dict[str, tuple[str, list, list[int], list[tuple[int, int, str]]]] = field(default_factory=dict)
    idents: dict[str, list[tuple[str, int, bool]]] = field(default_factory=dict)
    embeds: list[tuple[str, list[str], str, int, str]] = field(default_factory=list)
    pkg_stmts: set[tuple[str, str, str, str]] = field(default_factory=set)
    func_texts: dict[tuple[str, str], set[str]] = field(default_factory=dict)
    closure_cache: dict[tuple[str, str], frozenset] = field(default_factory=dict)
    gates: dict[str, int] = field(default_factory=dict)
    gate_names: dict[str, int] = field(default_factory=dict)
    # (path, description, gate constant or None) per compat-floor argument.
    floor_args: list[tuple[str, str, str | None]] = field(default_factory=list)
    gate_writes: list[Stmt] = field(default_factory=list)
    gate_problems: list[str] = field(default_factory=list)


GATE_NAME_RE = re.compile(r"^(maxKnown\w*Version|billingCompatContract\w*)$")
GATE_ARITH = set("+-*/%<>|&^.([")
DDL_HINT_RE = re.compile(r"(?i)\b(?:create|alter|drop|rename|reindex)\b|sqlite_(?:master|schema)")
SCHEMA_TABLES = ("sqlite_master", "sqlite_schema")


def gate_group(name: str) -> str:
    return "maxKnownSchemaVersion" if name.startswith("maxKnown") else "billingCompatContract"


def scan_gates(path: str, toks: list[tuple[str, str]], values: dict[str, list[tuple[str, object]]], problems: list[str]) -> None:
    """Record every `<gate> [type] = value` assignment; non-literal values are problems."""
    n = len(toks)
    for i, (kind, name) in enumerate(toks):
        if kind != "ident" or not GATE_NAME_RE.match(name):
            continue
        j = i + 1
        if j < n and toks[j][0] == "ident":
            j += 1
        if not (j + 1 < n and toks[j] == ("op", "=") and toks[j + 1] != ("op", "=")):
            continue
        if i > 0 and toks[i - 1][0] == "op" and toks[i - 1][1] in "=!<>:":
            continue
        value = toks[j + 1]
        after = toks[j + 2] if j + 2 < n else ("op", ";")
        plain = not (after[0] == "op" and after[1] in GATE_ARITH)
        if value[0] == "num" and re.fullmatch(r"\d+", value[1]) and plain:
            values.setdefault(name, []).append(("int", int(value[1])))
        elif value[0] == "ident" and GATE_NAME_RE.match(value[1]) and plain:
            values.setdefault(name, []).append(("alias", value[1]))
        else:
            problems.append(f"{path}: {name} is not assigned a plain integer literal")


def resolve_gates(values: dict[str, list[tuple[str, object]]], problems: list[str]) -> tuple[dict[str, int], dict[str, int]]:
    def resolve(name: str, seen: frozenset[str]) -> int | None:
        if name in seen or name not in values:
            return None
        found = []
        for kind, value in values[name]:
            got = value if kind == "int" else resolve(str(value), seen | {name})
            if got is None:
                return None
            found.append(int(got))
        return max(found)

    gates: dict[str, int] = {}
    names: dict[str, int] = {}
    for name in sorted(values):
        value = resolve(name, frozenset())
        if value is None:
            problems.append(f"{name} does not resolve to an integer literal")
            continue
        names[name] = value
        group = gate_group(name)
        gates[group] = max(gates.get(group, value), value)
    return gates, names



FLOOR_FUNCS = {"recordBillingCompatFloorAt", "recordBillingCompatFloorExec"}
GATE_TABLES = ("billing_compat_floor", "schema_migrations")


def _matching_open(toks: list[tuple[str, str]], close: int) -> int:
    depth = 0
    for k in range(close, -1, -1):
        if toks[k] == ("op", ")"):
            depth += 1
        elif toks[k] == ("op", "("):
            depth -= 1
            if depth == 0:
                return k
    return -1


def _is_func_decl(toks: list[tuple[str, str]], i: int) -> bool:
    if i > 0 and toks[i - 1] == ("ident", "func"):
        return True
    if i > 0 and toks[i - 1] == ("op", ")"):
        k = _matching_open(toks, i - 1)
        return k > 0 and toks[k - 1] == ("ident", "func")
    return False


def _call_args(toks: list[tuple[str, str]], open_idx: int) -> list[list[tuple[str, str]]]:
    args: list[list[tuple[str, str]]] = [[]]
    depth = 0
    for k in range(open_idx, len(toks)):
        tok = toks[k]
        if tok[0] == "op" and tok[1] in "([{":
            depth += 1
            if depth == 1:
                continue
        elif tok[0] == "op" and tok[1] in ")]}":
            depth -= 1
            if depth == 0:
                break
        if depth == 1 and tok == ("op", ","):
            args.append([])
        else:
            args[-1].append(tok)
    return [a for a in args if a]


def _calls(go_toks: dict[str, tuple[list[tuple[str, str]], list[int]]], name: str):
    """(path, offset, args) for every call (not declaration) of name."""
    for path, (toks, positions) in go_toks.items():
        for i, tok in enumerate(toks):
            if tok == ("ident", name) and toks[i + 1 : i + 2] == [("op", "(")] and not _is_func_decl(toks, i):
                yield path, positions[i], _call_args(toks, i + 1)


def _gate_ident(arg: list[tuple[str, str]]) -> str | None:
    return arg[0][1] if len(arg) == 1 and arg[0][0] == "ident" and GATE_NAME_RE.match(arg[0][1]) else None


def scan_floor_args(contents: dict[str, bytes], go_toks: dict[str, tuple[list[tuple[str, str]], list[int]]]) -> list[tuple[str, str, str | None]]:
    """Every contract a billing compat floor writer is called with. An argument
    must be a gate constant, or a parameter of the enclosing function whose
    every caller passes a gate constant in that position (one level)."""
    out: list[tuple[str, str, str | None]] = []
    for func in sorted(FLOOR_FUNCS):
        for path, offset, args in _calls(go_toks, func):
            where = f"{path}: {func}"
            arg = args[-1] if args else []
            const = _gate_ident(arg)
            if const is not None:
                out.append((path, where, const))
                continue
            text = contents[path].decode("utf-8", "replace")
            span = _func_span(text, offset)
            param = arg[0][1] if len(arg) == 1 and arg[0][0] == "ident" else None
            if span is None or param is None:
                out.append((path, f"{where} argument is not a gate constant", None))
                continue
            start, _end, outer = span
            header = text[start : text.find("{", start)]
            m = re.search(rf"\b{re.escape(outer)}\(([^)]*)\)", header)
            params = [piece.strip().split()[0] for piece in (m.group(1).split(",") if m else []) if piece.strip()]
            if param not in params:
                out.append((path, f"{where} argument {param} is not a gate constant", None))
                continue
            index = params.index(param)
            sites = list(_calls(go_toks, outer))
            if not sites:
                out.append((path, f"{where} via {outer}({param}) has no callers", None))
            for site_path, _off, site_args in sites:
                site_const = _gate_ident(site_args[index]) if index < len(site_args) else None
                out.append((site_path, f"{site_path}: {outer} -> {func}", site_const))
    return out


def sql_sources(contents: dict[str, bytes]) -> list[tuple[str, str]]:
    out = []
    for path in sorted(contents):
        if FP.is_test_path(path) or not (path.endswith(".go") or path.endswith(".sql")):
            continue
        if PurePosixPath(path).parts[0] not in FP.MODULES:
            continue
        out.append((path, contents[path].decode("utf-8", "replace")))
    return out


def find_rebuilds(chain: list[tuple[Stmt, Ddl | None]]) -> list[Rebuild]:
    found = []
    for stmt, ddl in chain:
        if ddl is None or ddl.op != "create_table":
            continue
        new = ddl.table
        rename = drop = insert = drop_new = None
        insert_cols: list[str] = []
        target = None
        for other, odl in chain:
            if odl is not None and odl.op == "rename_table" and odl.table == new:
                rename, target = other, odl.new_name
        if target is None:
            continue
        for other, odl in chain:
            if odl is not None and odl.op == "drop_table" and odl.name == target:
                drop = other
            if odl is not None and odl.op == "drop_table" and odl.name == new:
                drop_new = other
            if other.tokens[0] == "insert":
                into, cols, source = parse_insert(other.tokens)
                if into == new and source == target and cols:
                    insert, insert_cols = other, cols
        if drop is None or insert is None:
            continue
        members = [s for s in (drop_new, stmt, insert, drop, rename) if s is not None]
        found.append(Rebuild(target, new, stmt, insert, members, ddl.tdef, insert_cols))
    return found


def is_schema_write(toks: list[str]) -> bool:
    return toks[0] in ("update", "insert", "replace", "delete") and _dml_target(toks) in SCHEMA_TABLES


DML_START_RE = re.compile(r"(?is)^\s*(?:insert|update|delete|replace|with)\b")


def func_spans(text: str, toks: list[tuple[str, str]], positions: list[int]) -> list[tuple[int, int, str]]:
    """(start, end, name) of every top-level Go function, by brace matching
    on the file's tokens (struct/interface braces in signatures skipped)."""
    import bisect

    starts = [m.start() + 1 for m in re.finditer(r"\nfunc ", text)]
    if text.startswith("func "):
        starts.insert(0, 0)
    spans: list[tuple[int, int, str]] = []
    for start in starts:
        k = bisect.bisect_left(positions, start)
        parens = braces = type_braces = 0
        body = False
        prev: tuple[str, str] = ("", "")
        for tok, pos in zip(toks[k:], positions[k:]):
            last, prev = prev, tok
            if tok[0] != "op":
                continue
            if not body and (type_braces or (tok[1] == "{" and last in (("ident", "struct"), ("ident", "interface")))):
                type_braces += (tok[1] == "{") - (tok[1] == "}")
                continue
            if tok[1] in "([":
                parens += 1
            elif tok[1] in ")]":
                parens -= 1
            elif tok[1] == "{":
                if parens == 0 and not body:
                    body = True
                braces += 1
            elif tok[1] == "}":
                braces -= 1
                if body and braces == 0:
                    m = FUNC_NAME_RE.match(text[start:])
                    spans.append((start, pos + 1, m.group(1) if m else ""))
                    break
    return spans


def scope_at(spans: list[tuple[int, int, str]], offset: int) -> str:
    for start, end, name in spans:
        if start <= offset < end:
            return "func " + name
    return "package"


def fragment_reason(toks: list[str]) -> str | None:
    """Why a Go literal chain is a DDL fragment whose completion this tool
    cannot see: `ALTER TABLE t` with nothing analysable after it, or a chain
    starting with DROP COLUMN / RENAME COLUMN / RENAME TO / DROP TABLE / DROP INDEX."""
    if not toks:
        return None
    head = toks[:2]
    if head in (["drop", "column"], ["rename", "column"], ["rename", "to"]):
        return f"fragment starting with {' '.join(head).upper()}"
    if head in (["drop", "table"], ["drop", "index"]):
        return f"{' '.join(head).upper()} statement or fragment"
    if head == ["alter", "table"]:
        name, i = _name(toks, 2)
        rest = [t for t in toks[i:] if t != ";"] if name is not None else toks[2:]
        if not rest or all(t == PLACEHOLDER for t in rest):
            return "ALTER TABLE with nothing analysable after the table name"
    return None


def build_model(commit: str, contents: dict[str, bytes]) -> TreeModel:
    model = TreeModel(commit, contents)
    gate_values: dict[str, list[tuple[str, object]]] = {}
    go_toks: dict[str, tuple[list[tuple[str, str]], list[int]]] = {}
    chain_id = 0
    file_spans: dict[str, list[tuple[int, int, str]]] = {}
    for path, text in sql_sources(contents):
        if path.endswith(".sql"):
            texts = [(text, 0)]
        else:
            # `%w` marks fmt.Errorf messages; such a chain is skipped only when
            # it carries no DDL keyword at all.
            positions: list[int] = []
            toks_go = go_tokens(text, positions)
            go_toks[path] = (toks_go, positions)
            texts = [
                (c, off) for c, off in go_string_chains(text, toks_go, positions)
                if "%w" not in c or DDL_HINT_RE.search(c) or DML_START_RE.match(c)
            ]
            scan_gates(path, toks_go, gate_values, model.gate_problems)
            spans = func_spans(text, toks_go, positions)
            file_spans[path] = spans
            model.go[path] = (text, toks_go, positions, spans)
            for start, end, name in spans:
                model.func_texts.setdefault((path, name), set()).add(text[start:end])
            for k, (tok, pos) in enumerate(zip(toks_go, positions)):
                if tok[0] == "ident":
                    model.idents.setdefault(tok[1], []).append((path, pos, k > 0 and toks_go[k - 1] == ("op", ".")))
            for m in EMBED_RE.finditer(text):
                model.embeds.append((path, m.group(1).split(), m.group(2), m.start(2), m.group(0)))
        for chain_text, offset in texts:
            chain_id += 1
            chain: list[tuple[Stmt, Ddl | None]] = []
            scope = "sql" if path.endswith(".sql") else scope_at(spans, offset)
            decl, header = ("", "")
            if scope == "package" and not path.endswith(".sql"):
                found = decl_at(model, path, offset)
                if found:
                    decl, header = found[0], found[2]
            for toks, raw in split_statements(chain_text):
                stmt = Stmt(toks, raw, path, chain_id, offset, scope, decl)
                if decl:
                    model.pkg_stmts.add((path, decl, stmt.norm, header))
                ddl = parse_ddl(stmt) if is_ddl(toks, raw) else None
                if ddl is None and is_schema_write(toks):
                    ddl = Ddl("schema_write", stmt, table=_dml_target(toks))
                if toks[0] in ("insert", "replace", "select", "with", "update", "delete") or ddl is not None:
                    model.statements.append(stmt)
                    chain.append((stmt, ddl))
                if toks[0] in ("insert", "replace", "update", "with") and any(t in GATE_TABLES for t in toks):
                    target = _dml_target(toks) if toks[0] != "with" else None
                    if target in GATE_TABLES or toks[0] == "with":
                        model.gate_writes.append(stmt)
                if ddl is not None:
                    model.ddl_list.append((stmt, ddl))
                    key = (path, stmt.norm)
                    model.ddl_at.setdefault(key, ddl)
                    model.ddl_offsets.setdefault(key, []).append(offset)
            rebuilt: set[int] = set()
            for rebuild in find_rebuilds(chain):
                rebuild.path = path
                model.rebuilds.append(rebuild)
                for member in rebuild.statements:
                    model.rebuild_members[(path, member.norm)] = rebuild
                    model.rebuild_of[id(member)] = rebuild
                    rebuilt.add(id(member))
            if not path.endswith(".sql") and not (chain and id(chain[0][0]) in rebuilt):
                reason = fragment_reason(sql_tokens(chain_text))
                if reason:
                    model.fragments.append((path, offset, scope, reason))
    model.gates, model.gate_names = resolve_gates(gate_values, model.gate_problems)
    model.floor_args = scan_floor_args(contents, go_toks)
    rebuild_new = {r.new: r.table for r in model.rebuilds}
    for (path, norm), ddl in model.ddl_at.items():
        if ddl.op == "create_table" and ddl.tdef is not None and ddl.table:
            target = rebuild_new.get(ddl.table, ddl.table)
            ddl.tdef.path = path
            model.table_defs.setdefault(target, []).append(ddl.tdef)
            model.table_ctx.setdefault(target, set()).add(norm)
        if ddl.op == "add_column" and ddl.column is not None and ddl.table and ddl.table != PLACEHOLDER:
            model.add_columns.setdefault(ddl.table, {}).setdefault(ddl.column.name, ddl.column)
            model.table_ctx.setdefault(ddl.table, set()).add(norm)
        if ddl.op in ("create_index", "create_unique_index", "create_trigger") and ddl.table:
            model.table_ctx.setdefault(ddl.table, set()).add(norm)
    return model


# --------------------------------------------------------------------------
# Comparison


def _preferred(defs: list[TableDef], prefer_path: str | None) -> list[TableDef]:
    """Same file, else same module and file type, else same module, else all."""
    if not prefer_path:
        return defs
    module = prefer_path.split("/", 1)[0]
    suffix = PurePosixPath(prefer_path).suffix
    for keep in (
        lambda d: d.path == prefer_path,
        lambda d: d.path.split("/", 1)[0] == module and PurePosixPath(d.path).suffix == suffix,
        lambda d: d.path.split("/", 1)[0] == module,
    ):
        chosen = [d for d in defs if keep(d)]
        if chosen:
            return chosen
    return defs


def compare_columns(
    to_cols: dict[str, ColumnDef],
    to_constraints: tuple[str, ...] | None,
    to_options: str | None,
    table: str,
    frm: TreeModel,
    to: TreeModel,
    prefer_path: str | None = None,
) -> tuple[list[str], list[str], bool]:
    """Errors, review notes, and whether the definition differs from FROM's."""
    candidates = _preferred(frm.table_defs.get(table, []), prefer_path) or [TableDef(table, {}, (), "")]
    from_adds = frm.add_columns.get(table, {})
    to_adds = to.add_columns.get(table, {})
    best: tuple[list[str], list[str], bool] | None = None
    for fd in candidates:
        errors: list[str] = []
        reviews: list[str] = []
        from_cols = dict(fd.columns)
        for name, col in from_adds.items():
            from_cols.setdefault(name, col)
        for name, fc in from_cols.items():
            tc = to_cols.get(name) or to_adds.get(name)
            if tc is None:
                errors.append(f"column {table}.{name} is dropped")
                continue
            if tc.type != fc.type:
                errors.append(f"column {table}.{name} type changes {fc.type!r} -> {tc.type!r}")
            if tc.notnull != fc.notnull:
                errors.append(f"column {table}.{name} NOT NULL changes {fc.notnull} -> {tc.notnull}")
            if tc.pk != fc.pk:
                errors.append(f"column {table}.{name} PRIMARY KEY changes {fc.pk} -> {tc.pk}")
            if fc.default != tc.default:
                errors.append(f"column {table}.{name} DEFAULT changes {fc.default!r} -> {tc.default!r}")
            if _non_check(fc.sig) != _non_check(tc.sig):
                errors.append(f"column {table}.{name} definition changes {list(fc.sig)} -> {list(tc.sig)}")
            elif fc.sig != tc.sig:
                reviews.append(f"column {table}.{name} constraints change {list(fc.sig)} -> {list(tc.sig)}")
        added = [name for name in to_cols if name not in from_cols]
        for name in added:
            errors.extend(new_column_errors(table, to_cols[name], set(from_cols) | set(to_cols)))
            reviews.extend(new_column_reviews(table, to_cols[name]))
        if to_constraints is not None and fd.columns and to_constraints != fd.constraints:
            if _non_check(fd.constraints) != _non_check(to_constraints):
                errors.append(f"table {table} non-CHECK constraints change {list(fd.constraints)} -> {list(to_constraints)}")
            else:
                reviews.append(f"table {table} CHECK constraints change {list(fd.constraints)} -> {list(to_constraints)}")
        if to_options is not None and fd.columns and to_options != fd.options:
            errors.append(f"table {table} options change {fd.options!r} -> {to_options!r}")
        differs = bool(errors or reviews or added)
        if best is None or (len(errors), len(reviews)) < (len(best[0]), len(best[1])):
            best = (errors, reviews, differs)
    assert best is not None
    return best


def check_columns(col: ColumnDef, others: set[str]) -> list[str]:
    """Other columns named inside the column's CHECK clause(s)."""
    toks = sql_tokens(col.text)
    named: set[str] = set()
    for k, tok in enumerate(toks):
        if tok == "check" and toks[k + 1 : k + 2] == ["("]:
            end = _close_paren(toks, k + 1)
            named |= {t for t in toks[k + 2 : end] if t in others and t != col.name}
    return sorted(named)


def new_column_errors(table: str, col: ColumnDef, others: set[str] | None = None) -> list[str]:
    errors = []
    if col.default is not None:
        dtoks = sql_tokens(col.default)
        calls = sorted({
            t for k, t in enumerate(dtoks[:-1]) if dtoks[k + 1] == "(" and IDENT_RE.fullmatch(t)
        } | {t for t in dtoks if t in ("->", "->>")})
        if calls:
            errors.append(f"new column {table}.{col.name} has a DEFAULT that calls {calls}: old binaries' writes evaluate it")
    toks = sql_tokens(col.text)
    for k, tok in enumerate(toks[:-1]):
        if tok == "collate" and toks[k + 1] not in BUILTIN_COLLATIONS:
            errors.append(f"new column {table}.{col.name} uses collation {toks[k + 1]!r}, which old binaries lack")
    named = check_columns(col, others or set())
    if named:
        errors.append(f"new column {table}.{col.name} has a CHECK naming other column(s) {named}")
    if col.notnull and col.default is None:
        errors.append(f"new column {table}.{col.name} is NOT NULL without DEFAULT")
    if col.pk:
        errors.append(f"new column {table}.{col.name} is a PRIMARY KEY")
    if "generated" in col.kinds or "as" in col.kinds:
        errors.append(f"new column {table}.{col.name} is generated")
    for k in ("references", "unique"):
        if k in col.kinds:
            errors.append(f"new column {table}.{col.name} carries {k.upper()} (a new key on an existing table)")
    if "check" in col.kinds and col.default is not None and default_violates_check(col):
        errors.append(f"new column {table}.{col.name} has a CHECK that rejects its own DEFAULT")
    return errors


def default_violates_check(col: ColumnDef) -> bool:
    """Evaluate the column alone in an in-memory SQLite database: True only when
    inserting the DEFAULT provably fails its CHECK (other columns referenced,
    runtime placeholders or unsupported syntax: not evaluated)."""
    import sqlite3

    if PLACEHOLDER in col.text:
        return False
    db = sqlite3.connect(":memory:")
    try:
        db.execute(f"CREATE TABLE t ({col.text})")
        db.execute("INSERT INTO t DEFAULT VALUES")
    except sqlite3.IntegrityError as exc:
        return "CHECK" in str(exc).upper()
    except sqlite3.Error:
        return False
    finally:
        db.close()
    return False


def _non_check(items: tuple[str, ...]) -> tuple[str, ...]:
    """Constraint texts without CHECK ones (`check(...)`, `constraint x check(...)`)."""
    return tuple(t for t in items if not re.match(r"^(?:constraint \S+ )?check\b", t))


def new_column_reviews(table: str, col: ColumnDef) -> list[str]:
    # A CHECK on a new column can reject rows old binaries write.
    return [f"new column {table}.{col.name} carries CHECK"] if "check" in col.kinds else []


# Keywords followed by "(" that are not function calls (same set as the updater's runtime check).
SQL_NON_FUNCS = {"in", "and", "or", "not", "exists", "between", "like", "is", "case"}


def index_shape(toks: list[str]) -> str:
    """"" unless the index key or WHERE predicate calls a function (an identifier
    followed by "("), which old binaries' writes then evaluate and which can
    raise; plain columns and comparisons with literals stay ok (the updater's
    runtime check draws the same line)."""
    if "on" not in toks or "(" not in toks[toks.index("on"):]:
        return "an unparsed key"
    start = toks.index("(", toks.index("on"))
    calls = set()
    for k, tok in enumerate(toks[start + 1 :], start + 1):
        if toks[k + 1 : k + 2] == ["("] and IDENT_RE.fullmatch(tok) and tok not in SQL_NON_FUNCS:
            calls.add(tok)
        elif tok in ("->", "->>", "regexp", "match"):
            calls.add(tok)  # JSON operators and user functions in disguise
        elif tok == "collate" and toks[k + 1 : k + 2] and toks[k + 1] not in BUILTIN_COLLATIONS:
            calls.add(f"collate {toks[k + 1]}")
        elif tok == "escape" and toks[k + 1 : k + 2]:
            lit = toks[k + 1]
            if not (lit.startswith("'") and len(lit[1:-1].replace("''", "'")) == 1):
                calls.add(f"escape {lit}")  # raises at evaluation unless exactly one character
    return f"a function call in its key or WHERE clause ({', '.join(sorted(calls))})" if calls else ""


BUILTIN_COLLATIONS = {"binary", "nocase", "rtrim"}


def review_context(model: TreeModel, table: str | None, readers: bool = False) -> str:
    """table_context plus the tree's normalized DML that writes the table, so an
    ack also stops covering a FROM whose writers differ."""
    base = table_context(model, table)
    if not table or table == "*":
        return base
    names = set(table.split(", "))
    writes = sorted({s.norm for s in model.statements if s.tokens[0] in ("insert", "replace", "update", "delete", "with")
                     and (_dml_target(s.tokens) in names or (s.tokens[0] == "with" and names & set(s.tokens)))})
    out = base + ("\n-- writers --\n" + "\n".join(writes) if writes else "")
    if readers:
        reads = sorted({s.norm for s in model.statements if s.norm not in writes and names & set(_table_refs(_collapse(s.tokens)))})
        out += "\n-- readers --\n" + "\n".join(reads) if reads else ""
    return out


def table_context(model: TreeModel, table: str | None) -> str:
    """Normalized CREATE TABLE / ADD COLUMN / index / trigger statements of the table(s) in one tree."""
    if not table or table == "*":
        return ""
    return "\n".join(sorted(n for name in table.split(", ") for n in model.table_ctx.get(name, ())))


def review_hash(kind: str, table: str | None, statement: str, from_ctx: str, to_ctx: str) -> str:
    payload = {
        "format": "station-schema-compat.review.v2",
        "kind": kind,
        "table": table,
        "statement": statement,
        "from_context": from_ctx,
        "to_context": to_ctx,
    }
    return sha256_text(json.dumps(payload, sort_keys=True))


SITE_KINDS = ("data_migration", "unanalyzable", "reused")


def item(
    classification: str,
    kind: str,
    table: str | None,
    norm: str,
    files: list[str],
    detail: list[str] | str,
    *,
    from_ctx: str = "",
    to_ctx: str = "",
    key: str | None = None,
    site: str = "",
) -> dict:
    # Data migrations and unanalyzable items are reviewed per call site: the
    # same text in another function or file needs its own ack.
    if site and kind in SITE_KINDS:
        key = f"{site}\n{key or norm}"
    return {
        "classification": classification,
        "kind": kind,
        "table": table,
        "statement_sha256": sha256_text(key or norm),
        "review_sha256": review_hash(kind, table, key or norm, from_ctx, to_ctx),
        "statement": norm if len(norm) <= 240 else norm[:237] + "...",
        "files": files,
        "detail": detail if isinstance(detail, list) else [detail],
    }


def _add_column_placeholder(ddl: Ddl) -> bool:
    toks = ddl.stmt.tokens
    if "add" not in toks or toks[0] not in ("alter", "add"):
        return False
    return PLACEHOLDER in toks[toks.index("add") + 1 :]


def _enclosing_func(text: str, offset: int) -> str | None:
    start = text.rfind("\nfunc ", 0, offset)
    end = text.find("\n}\n", offset)
    if start < 0 or end < 0:
        return None
    return text[start + 1 : end + 3]


def _package_decl(text: str, name: str) -> str | None:
    m = re.search(rf"(?m)^(\t?)(?:var\s+)?{re.escape(name)}\s*=", text)
    if m is None:
        return None
    close = "\n" + m.group(1) + "}\n"
    end = text.find(close, m.end())
    return None if end < 0 else text[m.start() : end + len(close)]


def placeholder_source_unchanged(path: str, offset: int, frm: TreeModel, to: TreeModel) -> bool:
    """True when the function around a placeholder ADD COLUMN chain, and every
    package-level slice it ranges over, are byte-identical in FROM's same file."""
    from_bytes = frm.contents.get(path)
    if from_bytes is None:
        return False
    to_text = to.contents[path].decode("utf-8", "replace")
    from_text = from_bytes.decode("utf-8", "replace")
    func = _enclosing_func(to_text, offset)
    if func is None or func not in from_text:
        return False
    for expr in re.findall(r"\brange\s+([^{\n]+?)\s*\{", func):
        expr = expr.strip()
        if expr.startswith(("[]", "map[")):
            continue  # inline composite literal: part of the function text
        if re.fullmatch(r"[A-Za-z_]\w*", expr):
            if re.search(rf"(?:\b{re.escape(expr)}\s*:=|\bvar\s+{re.escape(expr)}\b)", func):
                continue
            if _package_decl_unchanged(path, expr, frm, to):
                continue
            return False
        call = re.fullmatch(r"([A-Za-z_]\w*)\(\s*\)", expr)
        if call and _package_func_unchanged(path, call.group(1), frm, to):
            continue
        return False  # selector, method call, call with arguments, ...
    return True


def _package_go_files(path: str, contents: dict[str, bytes]) -> list[str]:
    directory = str(PurePosixPath(path).parent)
    return [
        other for other in sorted(contents)
        if other.endswith(".go") and not FP.is_test_path(other) and str(PurePosixPath(other).parent) == directory
    ]


def _package_func_unchanged(path: str, name: str, frm: TreeModel, to: TreeModel) -> bool:
    """The package function name is byte-identical in FROM's file at the same path."""
    for other in _package_go_files(path, to.contents):
        text = to.contents[other].decode("utf-8", "replace")
        m = re.search(rf"(?m)^func {re.escape(name)}\(", text)
        if m is None:
            continue
        end = text.find("\n}\n", m.start())
        old = frm.contents.get(other)
        return end >= 0 and old is not None and text[m.start() : end + 3] in old.decode("utf-8", "replace")
    return False


def _package_decl_unchanged(path: str, name: str, frm: TreeModel, to: TreeModel) -> bool:
    """The package-level declaration of name (any non-test Go file in the same
    directory) is byte-identical in FROM's file at the same path."""
    for other in _package_go_files(path, to.contents):
        decl = _package_decl(to.contents[other].decode("utf-8", "replace"), name)
        if decl is None:
            continue
        old = frm.contents.get(other)
        return old is not None and decl in old.decode("utf-8", "replace")
    return False


EMBED_RE = re.compile(r"(?m)^//go:embed[ \t]+([^\n]+)\n(?:[ \t]*//[^\n]*\n)*[ \t]*var[ \t]+(\w+)")


def _line_bounds(text: str, pos: int) -> tuple[int, int]:
    start = text.rfind("\n", 0, pos) + 1
    end = text.find("\n", pos)
    return start, (len(text) if end < 0 else end)


def decl_at(model: TreeModel, path: str, pos: int) -> tuple[str, int, str] | None:
    """(declared name, start of its `=` line, that line) of the package-level
    const/var declaration containing pos, any form: typed or not, grouped,
    or an element of a composite literal."""
    import bisect

    text, toks, positions, _spans = model.go[path]
    k = bisect.bisect_left(positions, pos)
    depth = 0
    for j in range(k - 1, -1, -1):
        tok = toks[j]
        if tok[0] == "op" and tok[1] in ")]}":
            depth += 1
        elif tok[0] == "op" and tok[1] in "([{":
            depth -= 1
        elif tok == ("op", "=") and depth <= 0:
            ls, le = _line_bounds(text, positions[j])
            m = j
            while m > 0 and positions[m - 1] >= ls:
                m -= 1
            for t2 in toks[m:j]:
                if t2[0] == "ident" and t2[1] not in ("const", "var"):
                    return t2[1], ls, text[ls:le]
            return None
        elif tok[0] == "ident" and tok[1] == "func" and depth <= 0:
            return None
    return None


def site_of(model: TreeModel, path: str, pos: int) -> tuple[tuple[str, str, str], str | None]:
    """(path, scope, sha256 of the site text) for a reference at pos, and the
    declared name when the site is a package-level declaration."""
    text, _toks, _positions, spans = model.go[path]
    for start, end, name in spans:
        if start <= pos < end:
            return (path, "func " + name, sha256_text(text[start:end])), None
    found = decl_at(model, path, pos)
    ls = found[1] if found else _line_bounds(text, pos)[0]
    return (path, "package", sha256_text(text[ls : _line_bounds(text, pos)[1]])), (found[0] if found else None)


def ref_closure(model: TreeModel, name: str, home: str, depth: int = 0) -> frozenset:
    """Every site (with its text digest) that references the package-level
    name declared in file home: same-package unqualified uses, and qualified
    `pkg.Name` uses anywhere in the same module; package-level referencing
    declarations are followed (3 levels)."""
    cache_key = (name, home)
    if cache_key in model.closure_cache:
        return model.closure_cache[cache_key]
    model.closure_cache[cache_key] = frozenset()  # cycle guard
    home_dir = str(PurePosixPath(home).parent)
    module = home.split("/", 1)[0]
    home_text = model.go[home][0] if home in model.go else ""
    sites: set = set()
    for path, pos, qualified in model.idents.get(name, []):
        if path.split("/", 1)[0] != module:
            continue
        same_dir = str(PurePosixPath(path).parent) == home_dir
        if qualified and not name[:1].isupper():
            continue  # pkg.name only reaches exported names
        if not qualified and not same_dir:
            continue
        if path == home:
            ls, le = _line_bounds(home_text, pos)
            if re.match(rf"[ \t]*(?:(?:const|var)[ \t]+)?{re.escape(name)}\b(?:[^=\n]*[^=!<>:\n])?=(?!=)", home_text[ls:le]) \
                    or re.match(rf"[ \t]*var[ \t]+{re.escape(name)}\b", home_text[ls:le]):
                if scope_at(model.go[path][3], pos) == "package":
                    continue  # the declaration itself (or an embed var's)
        site, declared = site_of(model, path, pos)
        sites.add(site)
        if declared and declared not in (name, "_") and depth < 3:
            sites.add(("via", declared, path))
            sites |= ref_closure(model, declared, path, depth + 1)
    result = frozenset(sites)
    model.closure_cache[cache_key] = result
    return result


def embed_closure(model: TreeModel, sql_path: str) -> frozenset:
    sites: set = set()
    for gopath, patterns, var, var_pos, block in model.embeds:
        directory = PurePosixPath(gopath).parent
        try:
            rel = str(PurePosixPath(sql_path).relative_to(directory))
        except ValueError:
            continue
        if any(fnmatch.fnmatchcase(rel, pat.strip('"`')) or rel.startswith(pat.strip('"`').rstrip("/") + "/")
               for pat in patterns):
            sites.add((gopath, "embed", sha256_text(block)))
            sites |= ref_closure(model, var, gopath)
    return frozenset(sites)


def is_old(stmt: Stmt, frm: TreeModel, to: TreeModel) -> bool:
    """True only when FROM already ran this statement the same way: its file
    exists in FROM; its enclosing function is byte-identical in FROM; at
    package level its declaration line and text are identical and every site
    referencing the declared name (module-wide, followed through package-level
    declarations) is identical with the same set in FROM; a .sql file is
    byte-identical and embedded by identical //go:embed sites. For a
    statement in a function F, every site referencing F (one level: callers,
    method values, initializers) must also exist in FROM; a changed caller
    body is reported separately (classify_changed_callers)."""
    old = frm.contents.get(stmt.path)
    if old is None:
        return False
    if stmt.path.endswith(".sql"):
        return old == to.contents[stmt.path] and embed_closure(to, stmt.path) == embed_closure(frm, stmt.path)
    if stmt.scope.startswith("func "):
        name = stmt.scope[5:]
        text, _t, _p, spans = to.go[stmt.path]
        mine = [text[a:b] for a, b, n in spans if n == name and a <= stmt.offset < b]
        if not mine or mine[0] not in frm.func_texts.get((stmt.path, name), set()):
            return False
        old_sites = {site[:2] for site in caller_sites(frm, stmt.path, name)}
        return all(site[:2] in old_sites for site in caller_sites(to, stmt.path, name))
    if not stmt.decl:
        return False
    header = decl_at(to, stmt.path, stmt.offset)
    if header is None or (stmt.path, stmt.decl, stmt.norm, header[2]) not in frm.pkg_stmts:
        return False
    if stmt.decl not in {d for (p, d, _n, _h) in frm.pkg_stmts if p == stmt.path}:
        return False
    return ref_closure(to, stmt.decl, stmt.path) == ref_closure(frm, stmt.decl, stmt.path)


def caller_sites(model: TreeModel, path: str, name: str) -> frozenset:
    """(path, scope, text digest) of every site referencing the function or
    method name declared in path: unqualified in the same package directory,
    `.name` in the same directory (method calls and values, matched by name),
    and `pkg.name` anywhere in the module for an exported plain function."""
    cache_key = ("func", name, path)
    if cache_key in model.closure_cache:
        return model.closure_cache[cache_key]
    home_dir = str(PurePosixPath(path).parent)
    module = path.split("/", 1)[0]
    text = model.go[path][0] if path in model.go else ""
    is_method = bool(re.search(rf"(?m)^func\s*\([^)]*\)\s*{re.escape(name)}\s*[(\[]", text))
    sites: set = set()
    for other, pos, qualified in model.idents.get(name, []):
        if other.split("/", 1)[0] != module or other not in model.go:
            continue
        same_dir = str(PurePosixPath(other).parent) == home_dir
        if not same_dir and not (qualified and not is_method and name[:1].isupper()):
            continue
        otext = model.go[other][0]
        ls, _le = _line_bounds(otext, pos)
        if re.fullmatch(r"func\s*(?:\([^)]*\)\s*)?", otext[ls:pos]):
            continue  # the declaration itself
        site, _declared = site_of(model, other, pos)
        sites.add(site)
    result = frozenset(sites)
    model.closure_cache[cache_key] = result
    return result


def classify_changed_callers(frm: TreeModel, to: TreeModel) -> list[dict]:
    """DDL or row-rewriting DML in a function F that is byte-identical in FROM
    and has the same set of callers, but where a caller's body changed (it may
    have removed a guard around the call): needs_review (`reused`) per
    (statement site, changed caller)."""
    items: list[dict] = []
    seen: set = set()
    rebuild_inserts = {id(r.insert) for r in to.rebuilds}
    ddl_ids = {id(st) for st, _d in to.ddl_list}
    candidates = [st for st, _d in to.ddl_list] + [
        st for st in to.statements
        if id(st) not in ddl_ids and id(st) not in rebuild_inserts and dml_rewrite(st.tokens) is not None
    ]
    for stmt in candidates:
        if not stmt.scope.startswith("func ") or not is_old(stmt, frm, to):
            continue
        name = stmt.scope[5:]
        old = {site[:2]: site[2] for site in caller_sites(frm, stmt.path, name)}
        for cpath, cscope, digest in sorted(caller_sites(to, stmt.path, name)):
            if old.get((cpath, cscope)) == digest or (stmt.key, cpath, cscope) in seen:
                continue
            seen.add((stmt.key, cpath, cscope))
            ddl = to.ddl_at.get((stmt.path, stmt.norm))
            table = ddl.table if ddl is not None else (dml_rewrite(stmt.tokens) or (None, None))[1]
            items.append(item(
                "needs_review", "reused", table, stmt.norm, [stmt.path, cpath],
                f"statement in unchanged {stmt.scope} ({stmt.path}) whose caller {cscope} ({cpath}) changed",
                from_ctx=review_context(frm, table if table not in (None, "*") else None),
                site=f"{stmt.path}\n{stmt.scope}\n{cpath}\n{cscope}",
            ))
    return items


def func_unchanged(path: str, offset: int, frm: TreeModel, to: TreeModel) -> bool:
    """The Go function around offset (or, at package level, its source line)
    is byte-identical in FROM's file at the same path."""
    old = frm.contents.get(path)
    if old is None:
        return False
    text = to.contents[path].decode("utf-8", "replace")
    old_text = old.decode("utf-8", "replace")
    span = _func_span(text, offset)
    if span is None:
        start = text.rfind("\n", 0, offset) + 1
        end = text.find("\n", offset)
        return text[start : end if end >= 0 else len(text)] in old_text
    return text[span[0] : span[1]] in old_text


def classify_fragments(frm: TreeModel, to: TreeModel) -> list[dict]:
    items: list[dict] = []
    seen: set[tuple[str, str, str]] = set()
    for path, offset, scope, reason in to.fragments:
        if (path, scope, reason) in seen or func_unchanged(path, offset, frm, to):
            continue
        seen.add((path, scope, reason))
        text = to.contents[path].decode("utf-8", "replace")
        span = _func_span(text, offset)
        to_sha = sha256_text(text[span[0] : span[1]] if span else text)
        # Bound to FROM's version of the same function (whole file at package level).
        old = frm.contents.get(path, b"").decode("utf-8", "replace")
        from_sha = hashlib.sha256(old.encode()).hexdigest()
        if span is not None:
            m = re.search(rf"(?m)^func\s*(?:\([^)]*\)\s*)?{re.escape(span[2])}\(", old)
            old_span = _func_span(old, m.end()) if m else None
            from_sha = sha256_text(old[old_span[0] : old_span[1]]) if old_span else sha256_text("")
        items.append(item(
            "needs_review", "unanalyzable", None, f"{scope} in {path}", [path],
            f"{reason} in a changed {scope}: the statement it completes cannot be analyzed",
            from_ctx=from_sha, key=f"{path}\n{scope}\n{reason}\n{to_sha}",
        ))
    return items


def in_rebuild_chain(stmt: Stmt, ddl: Ddl, to: TreeModel) -> bool:
    return any(r.create.chain == stmt.chain and r.table == ddl.table for r in to.rebuilds)


def reuse_downgrade(items: list[dict], mark: int, stmt: Stmt, ddl: Ddl, frm: TreeModel, to: TreeModel) -> None:
    """A changed-site statement FROM also has, either at the same site (same
    file, function or declared constant, same rebuild membership) or as an
    identical CREATE anywhere, would be an error or "unchanged" by the
    per-statement rules; whether FROM actually ran it cannot be decided
    statically, so it is reviewed per call site instead (kind `reused`).
    The updater's runtime schema check still compares the live schemas."""
    same_site = any(
        st.norm == stmt.norm and (st.path, st.scope, st.decl) == (stmt.path, stmt.scope, stmt.decl)
        and (id(st) in frm.rebuild_of) == (id(stmt) in to.rebuild_of)
        for st, _d in frm.ddl_list
    )
    idempotent_create = ddl.op.startswith("create_") and any(stmt.norm == n for (_p, n) in frm.ddl_at)
    if not (same_site or idempotent_create):
        return  # a FROM drop/rename/alter reused from another site stays an error
    site = f"{stmt.path}\n{stmt.scope}"
    for k in range(mark, len(items)):
        it = items[k]
        if it["kind"] == "unchanged" and in_rebuild_chain(stmt, ddl, to):
            items[k] = item("ok", "unchanged", it["table"], stmt.norm, it["files"],
                            f"recreated identically to FROM within the rebuild of {ddl.table}")
            continue
        if it["kind"] == "unchanged" and ddl.op == "create_index" and not index_shape(ddl.stmt.tokens):
            items[k] = item("ok", "index", it["table"], stmt.norm, it["files"], "non-unique index on plain columns")
            continue
        if it["classification"] == "error" or it["kind"] == "unchanged":
            where = stmt.scope.replace("func ", "function ", 1)
            items[k] = item(
                "needs_review", "reused", it["table"], stmt.norm, it["files"],
                [f"statement FROM also has, run from a changed or new site ({where}, {stmt.path})"] + it["detail"],
                from_ctx=review_context(frm, it["table"] if it["table"] not in (None, "*") else None), site=site,
            )


def classify_added(frm: TreeModel, to: TreeModel) -> tuple[list[dict], set[str]]:
    items: list[dict] = []
    changed: set[str] = set()
    from_tables = set(frm.table_defs)
    done_rebuilds: set[int] = set()
    from_named: dict[tuple[str, str | None, bool], set[str]] = {}
    for (fpath, fnorm), fddl in frm.ddl_at.items():
        if fddl.op in ("create_index", "create_unique_index", "create_trigger", "create_view"):
            from_named.setdefault((fddl.op, fddl.name, is_postgres_path(fpath)), set()).add(fnorm)
    emitted: set[tuple[str, str, str]] = set()
    for stmt, ddl in [(st, d) for st, d in to.ddl_list if not is_old(st, frm, to)]:
        mark = len(items)
        try:
            rebuild = to.rebuild_of.get(id(stmt))
            if stmt.key in emitted and rebuild is None:
                continue
            emitted.add(stmt.key)
            path, norm = stmt.path, stmt.norm
            site = f"{stmt.path}\n{stmt.scope}"
            files = [path]
            ctx = review_context(frm, ddl.table)
            if rebuild is not None:
                if id(rebuild) in done_rebuilds:
                    continue
                done_rebuilds.add(id(rebuild))
                items.append(classify_rebuild(rebuild, frm, to, files))
                changed.add(rebuild.table)
                continue
            op = ddl.op
            if op == "schema_write":
                items.append(item("needs_review", "unanalyzable", ddl.table, norm, files, "statement writes the schema table directly", from_ctx=ctx, site=site))
                continue
            if PRINTF_RE.search(ddl.stmt.raw) or (PLACEHOLDER in (ddl.table, ddl.name) and op != "add_column"):
                items.append(item("needs_review", "unanalyzable", ddl.table, norm, files, "printf verb or runtime-built object name", from_ctx=ctx, site=site))
                continue
            if op == "create_table":
                if ddl.table not in from_tables:
                    parents = referenced_tables(ddl.stmt.tokens) & (from_tables | set(frm.add_columns))
                    if parents:
                        items.append(item("error", "references", ddl.table, norm, files,
                                          f"new table references FROM table(s) {sorted(parents)}: old deletes fail or cascade"))
                    else:
                        items.append(item("ok", "new_table", ddl.table, norm, files, "table not defined in FROM"))
                    continue
                assert ddl.tdef is not None
                errors, reviews, differs = compare_columns(
                    ddl.tdef.columns, ddl.tdef.constraints, ddl.tdef.options, ddl.table, frm, to, prefer_path=path
                )
                if differs:
                    changed.add(ddl.table)
                if errors:
                    items.append(item("error", "column_change", ddl.table, norm, files, errors + reviews, from_ctx=ctx))
                elif reviews:
                    items.append(item("needs_review", "constraints", ddl.table, norm, files, reviews, from_ctx=ctx))
                else:
                    items.append(item("ok", "existing_table", ddl.table, norm, files, "every FROM column kept; new columns nullable or defaulted"))
            elif op == "add_column":
                items.append(classify_add_column(ddl, norm, files, frm, to, changed, site))
            elif op in ("create_index", "create_unique_index", "create_trigger", "create_view") and \
                    (ddl.op, ddl.name, is_postgres_path(path)) in from_named and norm not in from_named[(ddl.op, ddl.name, is_postgres_path(path))]:
                kind = op.removeprefix("create_").replace("_", " ")
                items.append(item("error", "changed_" + op.removeprefix("create_"), ddl.table, norm, files,
                                  f"{kind} {ddl.name} already exists in FROM with a different definition"))
            elif op in ("create_index", "create_unique_index", "create_trigger", "create_view") and \
                    (ddl.op, ddl.name, is_postgres_path(path)) in from_named:
                items.append(item("ok", "unchanged", ddl.table, norm, files, "identical to FROM's definition of the same name"))
            elif op == "create_index":
                shape = index_shape(ddl.stmt.tokens)
                if ddl.table in from_tables and shape:
                    items.append(item("error", "index", ddl.table, norm, files,
                                      f"index on a FROM table with {shape}: writes by old binaries evaluate it"))
                else:
                    items.append(item("ok", "index", ddl.table, norm, files, "non-unique index on plain columns"))
            elif op == "create_unique_index":
                if ddl.table in from_tables:
                    items.append(item("error", "unique_index", ddl.table, norm, files, "new unique key on a FROM table"))
                else:
                    items.append(item("ok", "index", ddl.table, norm, files, "unique index on a new table"))
            elif op == "create_trigger":
                body = ddl.stmt.tokens[ddl.stmt.tokens.index("begin") + 1 :] if "begin" in ddl.stmt.tokens else ddl.stmt.tokens
                named = sorted(set(body) & (from_tables | set(frm.add_columns)))
                if ddl.table in from_tables:
                    items.append(item("error", "trigger", ddl.table, norm, files, "new trigger on a FROM table"))
                elif named:
                    items.append(item("error", "trigger", ddl.table, norm, files, f"new trigger whose body names FROM table(s) {named}"))
                else:
                    items.append(item("ok", "trigger", ddl.table, norm, files, "trigger on a new table touching only new tables"))
            elif op == "create_view":
                items.append(item("needs_review", "view", ddl.table, norm, files, "new view", from_ctx=ctx))
            elif op in ("drop_table", "drop_index", "drop_view", "drop_trigger", "rename_table", "rename_column", "drop_column"):
                items.append(item("error", op, ddl.table or ddl.name, norm, files, f"{op.replace('_', ' ')} outside a recognized rebuild"))
            else:
                items.append(item("needs_review", "unanalyzable", ddl.table, norm, files, "DDL this tool cannot analyze", from_ctx=ctx, site=site))
        finally:
            reuse_downgrade(items, mark, stmt, ddl, frm, to)

    for path, text in sql_sources(to.contents):
        if frm.contents.get(path) == to.contents[path]:
            continue
        from_sha = hashlib.sha256(frm.contents.get(path, b"")).hexdigest()
        to_sha = hashlib.sha256(to.contents[path]).hexdigest()
        # Direct sqlite_master edits.
        if "writable_schema" in text.lower():
            items.append(item(
                "needs_review", "unanalyzable", "*", f"file {path}", [path],
                "changed file edits sqlite_master through writable_schema",
                from_ctx=from_sha, key=f"file {path} {to_sha}",
            ))
    # ADD COLUMN chains whose column comes from runtime data (a struct slice
    # that may live in any file of the package): checked whichever file changed.
    for (path, norm), ddl in to.ddl_at.items():
        if not path.endswith(".go") or (path, norm) not in frm.ddl_at or not _add_column_placeholder(ddl):
            continue
        if all(placeholder_source_unchanged(path, off, frm, to) for off in to.ddl_offsets[(path, norm)]):
            continue
        from_sha = hashlib.sha256(frm.contents.get(path, b"")).hexdigest()
        to_sha = hashlib.sha256(to.contents[path]).hexdigest()
        items.append(item(
            "needs_review", "unanalyzable", ddl.table, norm, [path],
            "ADD COLUMN built from runtime values in a changed function or column list",
            from_ctx=from_sha, key=f"{path}\n{norm}\n{to_sha}",
            site=path + "\n" + ",".join(sorted({st.scope for st, _d in to.ddl_list if st.path == path and st.norm == norm})),
        ))
    items.extend(classify_data_migrations(frm, to))
    items.extend(classify_removed(frm, to))
    items.extend(classify_fragments(frm, to))
    items.extend(classify_changed_callers(frm, to))
    return items, changed


FUNC_NAME_RE = re.compile(r"^func\s*(?:\([^)]*\)\s*)?(\w+)")


def dml_rewrite(toks: list[str]) -> tuple[str, str | None] | None:
    """(verb, target) for statements that rewrite existing rows: UPDATE, DELETE,
    INSERT ... SELECT, REPLACE / INSERT OR REPLACE. Plain INSERT ... VALUES is not one."""
    i = 0
    if toks[0] == "with":
        depth = 0
        for k, tok in enumerate(toks):
            depth += tok == "("
            depth -= tok == ")"
            if depth == 0 and tok in ("insert", "replace", "update", "delete"):
                i = k
                break
        else:
            return None
    t = toks[i:]
    verb = t[0]
    if verb == "update":
        return "update", _dml_target(t)
    if verb == "delete" and t[1:2] == ["from"]:
        return "delete", _dml_target(t)
    if verb == "replace" or (verb == "insert" and t[1:3] == ["or", "replace"]):
        return "replace", _dml_target(t)
    if verb == "insert":
        target, _cols, source = parse_insert(t)
        if any(t[k : k + 2] == ["do", "update"] for k in range(len(t) - 1)):
            return "upsert", target
        depth = 0
        for tok in t:
            depth += tok == "("
            depth -= tok == ")"
            if depth == 0 and tok == "select":
                return "insert_select", target
        return None
    return None


def _func_span(text: str, offset: int) -> tuple[int, int, str] | None:
    """(start, end, name) of the top-level function containing offset, or None
    when offset is at package level. Functions start with `func` at column 0;
    the body is found by brace matching on Go tokens."""
    start = text.rfind("\nfunc ", 0, offset)
    if start < 0:
        return None
    start += 1
    positions: list[int] = []
    toks = go_tokens(text[start:], positions)
    parens = braces = type_braces = 0
    body = False
    prev: tuple[str, str] = ("", "")
    for tok, pos in zip(toks, positions):
        last, prev = prev, tok
        if tok[0] != "op":
            continue
        if not body and (type_braces or (tok[1] == "{" and last in (("ident", "struct"), ("ident", "interface")))):
            # A struct/interface type in the signature, not the body.
            type_braces += (tok[1] == "{") - (tok[1] == "}")
            continue
        if tok[1] in "([":
            parens += 1
        elif tok[1] in ")]":
            parens -= 1
        elif tok[1] == "{":
            if parens == 0 and not body:
                body = True
            braces += 1
        elif tok[1] == "}":
            braces -= 1
            if body and braces == 0:
                end = start + pos + 1
                if end < offset:
                    return None
                m = FUNC_NAME_RE.match(text[start:])
                return start, end, (m.group(1) if m else "")
    return None

def classify_removed(frm: TreeModel, to: TreeModel) -> list[dict]:
    """A SQLite index, trigger or view FROM defines and TO no longer defines
    anywhere: the updater's runtime check rejects the missing object."""
    kinds = ("create_index", "create_unique_index", "create_trigger", "create_view")
    to_names = {(d.op, d.name, is_postgres_path(p)) for (p, _n), d in to.ddl_at.items() if d.op in kinds}
    items: list[dict] = []
    seen: set[tuple[str, str | None]] = set()
    for (path, norm), d in sorted(frm.ddl_at.items()):
        if d.op not in kinds or is_postgres_path(path) or path.endswith(".sql") or not d.name:
            continue
        if (d.op, d.name, False) in to_names or (d.op, d.name) in seen:
            continue
        seen.add((d.op, d.name))
        items.append(item("error", "removed_" + d.op.removeprefix("create_"), d.table, norm, [path],
                          f"{d.op.removeprefix('create_').replace('_', ' ')} {d.name} is no longer defined in TO"))
    return items


def classify_data_migrations(frm: TreeModel, to: TreeModel) -> list[dict]:
    """Every new occurrence (per file and enclosing function) of a row-rewriting
    statement on a FROM table in a changed file. The tool cannot prove a call
    site is request-path only, so none is exempt; the detail names the scope.
    A rewrite whose target is built at runtime, or that does not parse, is
    unanalyzable."""
    from_tables = set(frm.table_defs) | set(frm.add_columns)
    rebuild_inserts = {id(r.insert) for r in to.rebuilds}
    ddl_ids = {id(st) for st, _d in to.ddl_list}
    items: list[dict] = []
    seen: set[tuple[str, str, str]] = set()
    for stmt in to.statements:
        key = stmt.key
        site = f"{stmt.path}\n{stmt.scope}"
        if key in seen or id(stmt) in ddl_ids or id(stmt) in rebuild_inserts:
            continue
        if stmt.tokens[0] not in ("update", "delete", "replace", "insert", "with"):
            continue
        if is_old(stmt, frm, to):
            continue
        where = {"sql": "SQL file", "package": "package level"}.get(stmt.scope, stmt.scope.replace("func ", "function ", 1))
        rewrite = dml_rewrite(stmt.tokens)
        writes = stmt.tokens[0] in ("update", "delete", "replace") or (
            stmt.tokens[0] == "with" and any(t in ("update", "delete", "replace", "insert") for t in stmt.tokens))
        if rewrite is None and not writes:
            continue
        verb, table = rewrite if rewrite is not None else (stmt.tokens[0], None)
        if table is None or PLACEHOLDER in (table or "") or PRINTF_RE.search(stmt.raw) or not IDENT_RE.fullmatch(table or ""):
            seen.add(key)
            items.append(item(
                "needs_review", "unanalyzable", table, stmt.norm, [stmt.path],
                f"new {verb} whose target table is built at runtime or does not parse ({where})",
                from_ctx=hashlib.sha256(frm.contents.get(stmt.path, b"")).hexdigest(), site=site,
            ))
            continue
        if table not in from_tables or table in SCHEMA_TABLES:
            continue
        seen.add(key)
        items.append(item(
            "needs_review", "data_migration", table, stmt.norm, [stmt.path],
            f"new {verb} rewrites existing {table} rows ({where})",
            from_ctx=review_context(frm, table, readers=True), to_ctx=table_context(to, table), site=site,
        ))
    return items

def classify_add_column(
    ddl: Ddl, norm: str, files: list[str], frm: TreeModel, to: TreeModel, changed: set[str], site: str = ""
) -> dict:
    col = ddl.column
    assert col is not None
    if ddl.table and col.name in frm.add_columns.get(ddl.table, {}) and \
            strip_checks(frm.add_columns[ddl.table][col.name].text) == strip_checks(col.text) and \
            frm.add_columns[ddl.table][col.name].text == col.text:
        return item("ok", "add_column", ddl.table, norm, files, "ADD COLUMN identical to FROM's (column already exists there)")
    if _add_column_placeholder(ddl):
        return item("needs_review", "unanalyzable", ddl.table, norm, files, "ADD COLUMN whose column is built at runtime",
                    from_ctx=review_context(frm, ddl.table), site=site)
    tables = [ddl.table] if ddl.table and ddl.table != PLACEHOLDER else []
    if not tables:
        for name, defs in to.table_defs.items():
            if any(col.name in d.columns for d in defs) and name in frm.table_defs and not any(
                col.name in d.columns for d in frm.table_defs[name]
            ) and col.name not in frm.add_columns.get(name, {}):
                tables.append(name)
    others: set[str] = set()
    for t in tables:
        others |= columns_of(frm, t) | columns_of(to, t)
    errors = new_column_errors(", ".join(tables) or "?", col, others)
    reviews = new_column_reviews(", ".join(tables) or "?", col)
    table = ", ".join(sorted(tables)) or None
    changed.update(tables)
    ctx = review_context(frm, table)
    if errors:
        return item("error", "add_column", table, norm, files, errors)
    if not tables:
        return item("needs_review", "unanalyzable", None, norm, files, "ADD COLUMN on a table this tool cannot resolve", site=site)
    if reviews:
        return item("needs_review", "constraints", table, norm, files, reviews, from_ctx=ctx)
    return item("ok", "add_column", table, norm, files, "added column is nullable or defaulted")


def fk_actions(toks: list[str], parent: str) -> list[str]:
    """ON DELETE action of every REFERENCES parent in a CREATE TABLE: "cascade",
    "set null", "set default" or "restrict" (also NO ACTION / none)."""
    out = []
    for k, tok in enumerate(toks):
        if tok != "references":
            continue
        name, j = _name(toks, k + 1)
        if name != parent:
            continue
        depth = 0
        action = "restrict"
        while j < len(toks):
            t = toks[j]
            if t == "(":
                depth += 1
            elif t == ")":
                if depth == 0:
                    break
                depth -= 1
            elif t == "," and depth == 0:
                break
            elif toks[j : j + 2] == ["on", "delete"]:
                nxt = toks[j + 2 : j + 4]
                if nxt[:1] == ["cascade"]:
                    action = "cascade"
                elif nxt in (["set", "null"], ["set", "default"]):
                    action = " ".join(nxt)
            j += 1
        out.append(action)
    return out


def referencing_tables(frm: TreeModel, to: TreeModel, parent: str, skip: str | None) -> set[tuple[str, str]]:
    """(child table, ON DELETE action) for FROM tables, and TO tables that exist
    in FROM, whose definition references parent."""
    found: set[tuple[str, str]] = set()
    for model in (frm, to):
        for (_path, _norm), d in model.ddl_at.items():
            if d.op not in ("create_table", "add_column") or d.table in (None, skip):
                continue
            if model is to and d.table not in frm.table_defs and d.table not in frm.add_columns:
                continue
            for action in fk_actions(d.stmt.tokens, parent):
                found.add((d.table, action))
    return found


def referenced_tables(toks: list[str]) -> set[str]:
    out = set()
    for k, tok in enumerate(toks):
        if tok == "references":
            name, _ = _name(toks, k + 1)
            if name:
                out.add(name)
    return out


def strip_checks(text: str) -> str:
    """A column definition without its CHECK clauses (and their CONSTRAINT
    names), normalized; clause order and NULL keywords are kept."""
    toks = sql_tokens(text)
    out: list[str] = []
    k = 0
    while k < len(toks):
        if toks[k] == "constraint" and toks[k + 2 : k + 4] == ["check", "("]:
            k = _close_paren(toks, k + 3) + 1
            continue
        if toks[k] == "check" and toks[k + 1 : k + 2] == ["("]:
            k = _close_paren(toks, k + 1) + 1
            continue
        out.append(toks[k])
        k += 1
    return join_tokens(out)


def classify_rebuild(rebuild: Rebuild, frm: TreeModel, to: TreeModel, files: list[str]) -> dict:
    norm = rebuild.norm
    table = rebuild.table
    ctx = review_context(frm, table)
    if rebuild.tdef is None:
        return item("error", "rebuild", table, norm, files, "rebuild target definition does not parse")
    errors, reviews, _ = compare_columns(
        rebuild.tdef.columns, rebuild.tdef.constraints, rebuild.tdef.options, table, frm, to, prefer_path=rebuild.path
    )
    from_cols: set[str] = set(frm.add_columns.get(table, {}))
    for d in _preferred(frm.table_defs.get(table, []), rebuild.path):
        from_cols |= set(d.columns)
    from_texts: dict[str, set[str]] = {}
    for d in _preferred(frm.table_defs.get(table, []), rebuild.path):
        for c, cd in d.columns.items():
            from_texts.setdefault(c, set()).add(strip_checks(cd.text))
    for c, cd in frm.add_columns.get(table, {}).items():
        from_texts.setdefault(c, set()).add(strip_checks(cd.text))
    for c, cd in rebuild.tdef.columns.items():
        if c in from_texts and from_texts[c] != {strip_checks(cd.text)}:
            errors.append(f"column {table}.{c} definition changes beyond its CHECK: "
                          f"{sorted(from_texts[c])} -> {strip_checks(cd.text)!r}")
    missing_copy = sorted(c for c in from_cols if c in rebuild.tdef.columns and c not in rebuild.insert_cols)
    if missing_copy:
        errors.append(f"rebuild does not copy FROM column(s) {missing_copy}")
    if table not in frm.table_defs:
        errors.append(f"rebuild of {table}, which FROM does not define")
    chain_norms = {s.norm for s in to.statements if s.chain == rebuild.create.chain}
    module = rebuild.path.split("/", 1)[0]
    lost = sorted(
        norm_
        for (path, norm_), d in frm.ddl_at.items()
        if d.op in ("create_index", "create_unique_index", "create_trigger")
        and d.table == table
        and path.split("/", 1)[0] == module
        and not path.endswith(".sql")
        and not is_postgres_path(path)
        and norm_ not in chain_norms
    )
    notes = [f"rebuild of {table} via {rebuild.new}; copies {len(rebuild.insert_cols)} columns"] + reviews
    # DROP TABLE runs an implicit DELETE under foreign_keys=ON.
    refs = referencing_tables(frm, to, table, rebuild.new)
    destructive = sorted(f"{child} ({action})" for child, action in refs if action != "restrict")
    plain = sorted({child for child, action in refs if action == "restrict"})
    if destructive:
        errors.append(f"rebuild drops {table}, which {destructive} reference with a rewriting ON DELETE action")
    if plain:
        notes.append(f"tables referencing {table} (no rewriting ON DELETE action): {plain}")
        ctx += "\n-- referenced by --\n" + "\n".join(plain)
    if lost:
        errors.append(f"FROM indexes/triggers on {table} not recreated identically in the rebuild: {sorted(set(lost))}")
    if errors:
        return item("error", "rebuild", table, norm, files, errors + notes)
    return item("needs_review", "rebuild", table, norm, files, notes, from_ctx=ctx)


IDENT_RE = re.compile(r"[a-z_][a-z0-9_$]*")


def _collapse(toks: list[str]) -> list[str]:
    """Drop `main.` / `temp.` schema prefixes and parentheses around a bare table name."""
    out: list[str] = []
    i = 0
    while i < len(toks):
        if toks[i] in ("main", "temp") and toks[i + 1 : i + 2] == ["."] and i + 2 < len(toks):
            i += 2
            continue
        if (
            toks[i] == "("
            and i + 2 < len(toks)
            and toks[i + 2] == ")"
            and IDENT_RE.fullmatch(toks[i + 1])
            and out
            and out[-1] in ("from", "join", ",")
        ):
            out.append(toks[i + 1])
            i += 3
            continue
        out.append(toks[i])
        i += 1
    return out


def columns_of(model: TreeModel, table: str) -> set[str]:
    cols = set(model.add_columns.get(table, {}))
    for d in model.table_defs.get(table, []):
        cols |= set(d.columns)
    return cols


def added_columns(frm: TreeModel, to: TreeModel, tables: set[str]) -> dict[str, set[str]]:
    return {t: columns_of(to, t) - columns_of(frm, t) for t in tables}


def _table_refs(toks: list[str]) -> list[str]:
    """Every table reference: after FROM/JOIN/INTO/UPDATE, and comma-joined
    tables inside a FROM list (subqueries are not references themselves)."""
    refs: list[str] = []
    depth_at = []
    depth = 0
    for tok in toks:
        depth_at.append(depth)
        depth += tok == "("
        depth -= tok == ")"
    for k, tok in enumerate(toks):
        if tok in ("from", "join", "into", "update") and k + 1 < len(toks):
            name, _ = _name(toks, k + 1)
            if name is not None and name not in ("select", "or"):
                refs.append(name)
            if tok == "from":
                m = k + 1
                while m < len(toks) and depth_at[m] >= depth_at[k]:
                    if depth_at[m] == depth_at[k]:
                        if toks[m] in CLAUSE_END or toks[m] in ("join", ")"):
                            break
                        if toks[m] == ",":
                            other, _ = _name(toks, m + 1)
                            if other is not None:
                                refs.append(other)
                    m += 1
    return refs


def ambiguity(toks: list[str], table: str, new_cols: set[str]) -> str | None:
    """Why a FROM statement may break once table gains new_cols, or None."""
    refs = _table_refs(toks)
    if table not in refs:
        return None
    if "natural" in toks:
        return f"NATURAL JOIN with {table}, which gains column(s) {sorted(new_cols)}"
    if "using" in toks and "join" in toks:
        return f"JOIN ... USING with {table}, which gains column(s) {sorted(new_cols)}"
    if len(refs) < 2:
        return None
    unqualified = sorted({
        tok for k, tok in enumerate(toks)
        if tok in new_cols and (k == 0 or toks[k - 1] != ".") and toks[k + 1 : k + 2] != ["."]
    })
    if unqualified:
        return f"unqualified {unqualified} in a statement over several tables; {table} gains that column"
    return None


def lint_from(frm: TreeModel, to: TreeModel, tables: set[str], new_cols: dict[str, set[str]] | None = None) -> list[dict]:
    hits: list[dict] = []
    seen: set[tuple[str, str, str]] = set()
    new_cols = new_cols or {}
    # Views over a changed table: `SELECT * FROM view` changes shape too.
    views: dict[str, str] = {}
    for (_path, _norm), ddl in frm.ddl_at.items():
        if ddl.op == "create_view" and ddl.name:
            body = set(ddl.stmt.tokens)
            for table in tables:
                if table in body:
                    views[ddl.name] = table
    for stmt in frm.statements:
        toks = _collapse(stmt.tokens)
        norm = stmt.norm
        for view, base in sorted(views.items()):
            if view in toks and select_star_reads(toks, view):
                key = ("select_star", view, norm)
                if key not in seen:
                    seen.add(key)
                    hits.append(item("error", "select_star", base, norm, [stmt.path], f"star select reads view {view} over {base}",
                                     to_ctx=table_context(to, base)))
        for table in sorted(tables):
            if table not in toks:
                continue
            found: list[tuple[str, str, str]] = []
            if new_cols.get(table):
                why = ambiguity(toks, table, new_cols[table])
                if why:
                    found.append(("needs_review", "ambiguous_column", why))
            if toks[0] in ("insert", "replace", "with"):
                for idx in [k for k, tok in enumerate(toks) if tok == "into"]:
                    target, j = _name(toks, idx + 1)
                    if target != table:
                        continue
                    if toks[j : j + 1] == ["as"]:
                        j += 2
                    nxt = toks[j : j + 1]
                    if nxt in (["values"], ["select"]):
                        found.append(("error", "positional_insert", f"insert into {table} without a column list"))
                    head = toks[max(0, idx - 3) : idx]
                    if (toks[0] == "replace" and idx == 1) or head[-2:] == ["or", "replace"]:
                        found.append(("needs_review", "replace", f"REPLACE on {table} resets columns it does not list"))
            if select_star_reads(toks, table):
                found.append(("error", "select_star", f"star select reads {table}"))
            if "returning" in toks and toks[toks.index("returning") + 1 : toks.index("returning") + 2] == ["*"] and \
                    _dml_target(toks) == table:
                found.append(("error", "select_star", f"RETURNING * on {table}"))
            for classification, kind, detail in found:
                key = (kind, table, norm)
                if key in seen:
                    continue
                seen.add(key)
                # Bound to TO's definition of the table: a later column change needs a new review.
                hits.append(item(classification, kind, table, norm, [stmt.path], detail, to_ctx=table_context(to, table)))
    return hits


def _dml_target(toks: list[str]) -> str | None:
    if toks[0] in ("insert", "replace") and "into" in toks:
        return _name(toks, toks.index("into") + 1)[0]
    if toks[0] == "update":
        return _name(toks, 1 if toks[1:2] != ["or"] else 3)[0]
    if toks[0] == "delete" and toks[1:2] == ["from"]:
        return _name(toks, 2)[0]
    return None


CLAUSE_END = {"where", "group", "order", "limit", "union", "except", "intersect", "having", "window", "returning", "on", "using"}


def select_star_reads(toks: list[str], table: str) -> bool:
    aliases = {table}
    for k, tok in enumerate(toks):
        if tok in ("from", "join", ",") and k + 1 < len(toks) and toks[k + 1] == table:
            j = k + 2
            if toks[j : j + 1] == ["as"]:
                j += 1
            if j < len(toks) and re.fullmatch(r"[a-z_][a-z0-9_]*", toks[j]) and toks[j] not in CLAUSE_END | {
                "join", "left", "inner", "cross", "natural", "full", "right", "outer", "where", "set", "values", "select",
            }:
                aliases.add(toks[j])
    for k in range(len(toks) - 2):
        if toks[k + 1] == "." and toks[k + 2] == "*" and toks[k] in aliases:
            return True
    depth_at = []
    depth = 0
    for tok in toks:
        depth_at.append(depth)
        depth += tok == "("
        depth -= tok == ")"
    for k, tok in enumerate(toks):
        if tok != "select":
            continue
        d = depth_at[k]
        m = k + 1
        star = False
        while m < len(toks) and not (toks[m] == "from" and depth_at[m] == d):
            if depth_at[m] < d:
                break
            # A bare `*` select item (not `a * b`, not `count(*)`, not `x.*`).
            if toks[m] == "*" and depth_at[m] == d and toks[m - 1] in ("select", "distinct", "all", ",") and \
                    toks[m + 1 : m + 2] in ([","], ["from"]):
                star = True
            m += 1
        if not star or m >= len(toks) or toks[m] != "from":
            continue
        m += 1
        expect = True
        while m < len(toks) and depth_at[m] >= d:
            tok = toks[m]
            if depth_at[m] == d:
                if tok in CLAUSE_END or tok == ")":
                    break
                if expect and tok == table:
                    return True
                expect = tok in (",", "join")
            m += 1
    return False


def check_gates(frm: TreeModel, to: TreeModel) -> list[dict]:
    out = []
    for label, model in (("FROM", frm), ("TO", to)):
        for problem in model.gate_problems:
            out.append(item("error", "version_gate", None, f"{label} {problem}", [], f"{label}: {problem}; cannot compare version gates"))
    for group, value in sorted(to.gates.items()):
        old = frm.gates.get(group)
        if old is not None and value > old:
            out.append(item("error", "version_gate", None, f"{group} {old} -> {value}", [], f"{group} rises {old} -> {value}: FROM binaries refuse the migrated database"))
    floor_limit = frm.gate_names.get("billingCompatContract", frm.gates.get("billingCompatContract"))
    for path, where, const in to.floor_args:
        if const is None:
            out.append(item("error", "version_gate", None, where, [path], f"{where}: compat floor argument is not a gate constant"))
            continue
        value = to.gate_names.get(const)
        if value is None:
            out.append(item("error", "version_gate", None, f"{where} {const}", [path], f"{const} does not resolve in TO"))
        elif floor_limit is not None and value > floor_limit:
            out.append(item("error", "version_gate", None, f"{where} {const}", [path],
                            f"TO records billing compat floor {const}={value} above FROM's contract {floor_limit}"))
    schema_limit = frm.gates.get("maxKnownSchemaVersion")
    for stmt in to.gate_writes:
        out.extend(check_gate_write(stmt, to, floor_limit, schema_limit))
    return out


GATE_COLUMN = {"billing_compat_floor": ("contract", 1), "schema_migrations": ("version", 0)}


SET_END = {"where", "returning", "from", "on", "order", "limit"}


def _set_values(toks: list[str], start: int, column: str) -> list[str] | None:
    """Values assigned to column by the SET list starting at toks[start]."""
    end = start
    depth = 0
    while end < len(toks):
        depth += toks[end] == "("
        depth -= toks[end] == ")"
        if depth == 0 and toks[end] in SET_END:
            break
        end += 1
    values: list[str] = []
    for assign in _split_top(toks[start:end]):
        if assign[0] == "(":  # row value: (a, b) = (x, y)
            close = _close_paren(assign, 0)
            cols = [c[0] if len(c) == 1 else "" for c in _split_top(assign[1:close])]
            if column not in cols:
                continue
            rest = assign[close + 1 :]
            if rest[:2] != ["=", "("]:
                return None
            vals = _split_top(rest[2 : _close_paren(rest, 1)])
            index = cols.index(column)
            if index >= len(vals) or len(vals[index]) != 1:
                return None
            values.append(vals[index][0])
            continue
        if assign[0] != column:
            continue
        if assign[1:2] != ["="] or len(assign) < 3:
            return None
        values.append(join_tokens(assign[2:]))
    return values


def _written_values(toks: list[str], table: str) -> list[str] | None:
    """Values written to the gate column of table, or None when not analyzable.
    `excluded.<column>` stands for the inserted value (upsert)."""
    column, default_index = GATE_COLUMN[table]
    if toks[0] == "update":
        if "set" not in toks:
            return None
        return _set_values(toks, toks.index("set") + 1, column)
    if toks[0] not in ("insert", "replace") or "into" not in toks:
        return None
    i = toks.index("into") + 1
    _target, i = _name(toks, i)
    if toks[i : i + 1] == ["as"]:
        i += 2
    index: int | None = default_index
    if toks[i : i + 1] == ["("]:
        end = _close_paren(toks, i)
        cols = [c[0] for c in _split_top(toks[i + 1 : end])]
        index = cols.index(column) if column in cols else None
        i = end + 1
    if toks[i : i + 1] != ["values"]:
        return None
    values: list[str] = []
    i += 1
    while toks[i : i + 1] == ["("]:
        end = _close_paren(toks, i)
        row = _split_top(toks[i + 1 : end])
        if index is not None:
            if index >= len(row) or len(row[index]) != 1:
                return None
            values.append(row[index][0])
        i = end + 1
        if toks[i : i + 1] == [","]:
            i += 1
    if not values and index is not None:
        return None
    rest = toks[i:]
    while rest[:2] == ["on", "conflict"]:
        if "do" not in rest:
            return None
        k = rest.index("do")
        if rest[k + 1 : k + 2] == ["nothing"]:
            rest = rest[k + 2 :]
            continue
        if rest[k + 1 : k + 3] != ["update", "set"]:
            return None
        assigned = _set_values(rest, k + 3, column)
        if assigned is None:
            return None
        values.extend(assigned)
        nxt = [j for j in range(k + 3, len(rest) - 1) if rest[j : j + 2] == ["on", "conflict"]]
        rest = rest[nxt[0] :] if nxt else []
    if rest and rest[0] not in ("returning",) and not (rest[0] == "where"):
        return None
    return values


def check_gate_write(stmt: Stmt, to: TreeModel, floor_limit: int | None, schema_limit: int | None) -> list[dict]:
    toks = stmt.tokens
    table = _dml_target(toks) if toks[0] != "with" else None
    if table not in GATE_TABLES:
        return [item("error", "version_gate", None, stmt.norm, [stmt.path], "unanalyzable write to a version-gate table")]
    values = _written_values(toks, table)
    if values is None:
        return [item("error", "version_gate", table, stmt.norm, [stmt.path], f"cannot read the value written to {table}")]
    limit = floor_limit if table == "billing_compat_floor" else schema_limit
    out = []
    column = GATE_COLUMN[table][0]
    for value in values:
        if value == f"excluded.{column}":
            continue  # the upsert writes the inserted value, checked as a VALUES entry
        if re.fullmatch(r"\d+", value):
            if limit is not None and int(value) > limit:
                out.append(item("error", "version_gate", table, stmt.norm, [stmt.path],
                                f"TO writes {table} {value}, above what FROM accepts ({limit})"))
            continue
        if table == "billing_compat_floor" and value.startswith(("?", "$", ":", "@")):
            span = _func_span(to.contents[stmt.path].decode("utf-8", "replace"), stmt.offset)
            if span is not None and span[2] in FLOOR_FUNCS:
                continue  # value comes from the writer's argument, checked at every call site
        out.append(item("error", "version_gate", table, stmt.norm, [stmt.path], f"{table} value {value!r} is not a checkable literal"))
    return out


# --------------------------------------------------------------------------
# Reviewed acknowledgements

REVIEWED_KEYS = {"table", "kind", "review_sha256", "reason"}


def load_reviewed(path: Path) -> list[dict]:
    try:
        data = json.loads(path.read_text(encoding="utf-8"))
    except FileNotFoundError:
        return []
    except (OSError, ValueError) as exc:
        raise InputError(f"cannot read reviewed file {path}: {exc}") from exc
    if not isinstance(data, list):
        raise InputError(f"reviewed file {path} must hold a JSON list")
    for n, entry in enumerate(data):
        if not isinstance(entry, dict) or set(entry) != REVIEWED_KEYS:
            raise InputError(f"reviewed entry {n} must have exactly {', '.join(sorted(REVIEWED_KEYS))}")
        if entry["kind"] not in REVIEW_KINDS:
            raise InputError(f"reviewed entry {n} has unknown kind {entry['kind']!r}")
        if entry["table"] is not None and not isinstance(entry["table"], str):
            raise InputError(f"reviewed entry {n} table must be a string or null")
        if not isinstance(entry["review_sha256"], str) or not SHA_RE.fullmatch(entry["review_sha256"]):
            raise InputError(f"reviewed entry {n} review_sha256 must be 64 lowercase hex characters")
        reason = entry["reason"]
        if not isinstance(reason, str) or not reason.strip() or "\n" in reason:
            raise InputError(f"reviewed entry {n} needs a one-line reason")
    return data


def prove(frm: TreeModel, to: TreeModel, reviewed: list[dict]) -> dict:
    added, changed = classify_added(frm, to)
    lint = lint_from(frm, to, changed, added_columns(frm, to, changed))
    gates = check_gates(frm, to)
    acks = {(e["kind"], e["table"], e["review_sha256"]): e for e in reviewed}
    violations, acknowledged = [], []
    for entry in added + lint + gates:
        if entry["classification"] == "error":
            violations.append(entry)
        elif entry["classification"] == "needs_review":
            ack = acks.get((entry["kind"], entry["table"], entry["review_sha256"]))
            if ack is not None:
                entry["acknowledged"] = ack["reason"]
                acknowledged.append(entry)
            else:
                violations.append(entry)
    return {
        "compatible": not violations,
        "from": frm.commit,
        "to": to.commit,
        "changed_tables": sorted(changed),
        "added_ddl": added,
        "lint": lint,
        "version_gates": gates,
        "acknowledged": [{"kind": e["kind"], "table": e["table"], "review_sha256": e["review_sha256"]} for e in acknowledged],
        "violations": violations,
    }


def read_tree(repo: str, rev: str) -> tuple[str, dict[str, bytes]]:
    try:
        commit = FP.git(repo, "rev-parse", "--verify", f"{rev}^{{commit}}").decode("ascii").strip()
        return commit, FP.tracked_blobs(repo, commit)
    except SystemExit as exc:
        raise InputError(str(exc.code)) from None


def explain(verdict: dict) -> None:
    for v in verdict["violations"]:
        print(f"{v['classification'].upper()} [{v['kind']}] table={v['table']} files={','.join(v['files'])}", file=sys.stderr)
        for line in v["detail"]:
            print(f"    {line}", file=sys.stderr)
        print(f"    statement: {v['statement']}", file=sys.stderr)
        if v["classification"] == "needs_review":
            suggestion = {"table": v["table"], "kind": v["kind"], "review_sha256": v["review_sha256"], "reason": "<one line>"}
            print(f"    acknowledge after review with: {json.dumps(suggestion)}", file=sys.stderr)


def main(argv: list[str]) -> int:
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    parser.add_argument("--repo", default=".", help="git checkout to read (default: .)")
    parser.add_argument("--from", dest="from_rev", help="earlier (live) commit")
    parser.add_argument("--to", dest="to_rev", required=False, help="candidate commit")
    parser.add_argument("--candidates", nargs="+", metavar="TAG", help="list fingerprints of compatible candidate tags")
    parser.add_argument("--reviewed", default=str(DEFAULT_REVIEWED), help="acknowledgement file")
    parser.add_argument("--json", action="store_true", help="print only the JSON verdict")
    try:
        args = parser.parse_args(argv)
    except SystemExit as exc:
        return 2 if exc.code else 0
    if not args.to_rev or bool(args.from_rev) == bool(args.candidates):
        print("usage: give --to with exactly one of --from or --candidates", file=sys.stderr)
        return 2
    try:
        reviewed = load_reviewed(Path(args.reviewed))
        to_commit, to_contents = read_tree(args.repo, args.to_rev)
        to = build_model(to_commit, to_contents)
        if args.candidates:
            return candidates_mode(args, to, reviewed)
        from_commit, from_contents = read_tree(args.repo, args.from_rev)
        frm = build_model(from_commit, from_contents)
    except InputError as exc:
        print(f"station-schema-compat: {exc}", file=sys.stderr)
        return 2
    verdict = prove(frm, to, reviewed)
    print(json.dumps(verdict, indent=2, sort_keys=True))
    if not args.json:
        explain(verdict)
    return 0 if verdict["compatible"] else 1


def candidates_mode(args: argparse.Namespace, to: TreeModel, reviewed: list[dict]) -> int:
    try:
        to_fp = FP.fingerprint(to.contents, FP.fingerprint_inputs(to.contents))
    except SystemExit as exc:
        raise InputError(str(exc.code)) from None
    out: list[str] = []
    for tag in args.candidates:
        try:
            commit, contents = read_tree(args.repo, tag)
            fp = FP.fingerprint(contents, FP.fingerprint_inputs(contents))
        except (InputError, SystemExit) as exc:
            print(f"skip {tag}: tree unreadable ({exc})", file=sys.stderr)
            continue
        if fp == to_fp or fp in out:
            print(f"skip {tag}: fingerprint equals TO or an earlier candidate", file=sys.stderr)
            continue
        verdict = prove(build_model(commit, contents), to, reviewed)
        if verdict["compatible"]:
            out.append(fp)
            print(f"compatible {tag} {fp}", file=sys.stderr)
        else:
            kinds = sorted({v["kind"] for v in verdict["violations"]})
            print(f"incompatible {tag}: {len(verdict['violations'])} violation(s) {kinds}", file=sys.stderr)
        if len(out) >= 64:
            break
    print(json.dumps(out))
    return 0


if __name__ == "__main__":
    raise SystemExit(main(sys.argv[1:]))
