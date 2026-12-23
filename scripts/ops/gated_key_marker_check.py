#!/usr/bin/env python3
"""Pre-ship check: no stored API key already starts with the gated-key marker.

A gated key is ``mp_`` followed by a fixed marker (``GatedKeyMarker`` in
``gateway/internal/auth/keys.go``, read from there so the marker has one
owner). The gateway stores the first 12 characters of every key in
``api_keys.key_hash_prefix``, which holds all of ``mp_`` plus the 9-character
marker. Before gated keys ship, run this against a read-only copy of every
gateway database; an active key that already starts with the marker means
another marker must be chosen.

Usage: gated_key_marker_check.py DB [DB ...]

Opens each database read-only and prints one JSON line per database with the
count of matching keys by status. Exit 0: no active key carries the marker.
Exit 1: at least one active key does. Exit 2: a database could not be read.
Key prefixes are never printed.
"""
from __future__ import annotations

import json
import re
import sqlite3
import sys
from pathlib import Path
from urllib.parse import quote

REPO = Path(__file__).resolve().parents[2]
KEYS_GO = REPO / "gateway" / "internal" / "auth" / "keys.go"
STORED_PREFIX_LEN = 12

_MARKER_RE = re.compile(r'^\s*GatedKeyMarker\s*=\s*"([A-Za-z0-9_-]+)"\s*$', re.MULTILINE)
_BASE_RE = re.compile(r'^\s*gatedKeyBase\s*=\s*"([A-Za-z0-9_-]+)"\s*$', re.MULTILINE)


def gated_prefix(keys_go: Path = KEYS_GO) -> str:
    src = keys_go.read_text(encoding="utf-8")
    marker = _MARKER_RE.findall(src)
    base = _BASE_RE.findall(src)
    if len(marker) != 1 or len(base) != 1:
        raise ValueError(f"cannot read one gated-key marker from {keys_go}")
    prefix = base[0] + marker[0]
    if len(prefix) > STORED_PREFIX_LEN:
        raise ValueError(f"gated prefix is {len(prefix)} characters; stored prefixes hold only {STORED_PREFIX_LEN}")
    return prefix


def count_matches(db_path: str, prefix: str) -> dict[str, int]:
    uri = f"file:{quote(db_path)}?mode=ro"
    conn = sqlite3.connect(uri, uri=True)
    try:
        conn.execute("PRAGMA query_only = ON")
        rows = conn.execute(
            "SELECT status, COUNT(*) FROM api_keys WHERE substr(key_hash_prefix, 1, ?) = ? GROUP BY status",
            (len(prefix), prefix),
        ).fetchall()
    finally:
        conn.close()
    return {str(status): int(n) for status, n in rows}


def main(argv: list[str]) -> int:
    if not argv:
        print(__doc__.strip().splitlines()[0], file=sys.stderr)
        print("usage: gated_key_marker_check.py DB [DB ...]", file=sys.stderr)
        return 2
    try:
        prefix = gated_prefix()
    except (OSError, ValueError) as exc:
        # Exit 2 (an error), never 1, which means a key carries the marker.
        print(json.dumps({"error": str(exc)}), file=sys.stderr)
        return 2
    worst = 0
    for db in argv:
        try:
            counts = count_matches(db, prefix)
        except sqlite3.Error as exc:
            print(json.dumps({"database": db, "error": type(exc).__name__}))
            worst = max(worst, 2)
            continue
        active = counts.get("active", 0)
        print(json.dumps({"database": db, "active_matches": active, "matches_by_status": counts, "ok": active == 0}, sort_keys=True))
        if active:
            worst = max(worst, 1)
    return worst


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
