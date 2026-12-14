#!/usr/bin/env python3
"""Fail-closed PR change classifier for strict pin-only TEE compose fast-paths.

Emits `pin_only=1` ONLY when all changed files between merge-base(base, head) and head
are strictly regular-file modifications to:
  - deploy/tee/docker-compose.staging.yaml
  - deploy/tee/docker-compose.prod.yaml
AND every changed file matches base byte-for-byte after normalizing only the 5 measured
pin patterns from scripts/check_tee_compose.py (exact match counts [1, 2, 2, 2, 1]).

Any error, non-regular mode, rename/add/delete, non-ASCII/CR/NUL byte, comment/whitespace
edit, template/env/hardening edit, or pattern count mismatch fails closed to `pin_only=0`.

NOTE: When executed via `git show "$BASE:scripts/ci/classify_pr_changes.py" | python3 -`,
`__file__` is `<stdin>`, so `--repo` defaults to the current working directory (`.`).
"""

from __future__ import annotations

import argparse
import os
from pathlib import Path
import re
import subprocess
import sys

ALLOWED_COMPOSE_PATHS = frozenset({
    "deploy/tee/docker-compose.staging.yaml",
    "deploy/tee/docker-compose.prod.yaml",
})

HEX40_RE = re.compile(r"^[0-9a-f]{40}\Z")
PIN_TOKEN = "<PIN>"

# Must stay identical to PIN_PATTERNS in scripts/check_tee_compose.py.
PIN_PATTERNS = [
    (re.compile(r"^(x-malibu-pin-state: )(pinned|unpinned)$", re.M), 1),
    (re.compile(r"^(    # image-source-commit: )(<pin>|[0-9a-f]{40})$", re.M), 2),
    (re.compile(r"^(    # image-inputs-id: )(<pin>|[0-9a-f]{64})$", re.M), 2),
    (
        re.compile(
            r"^(    image: (?:&gateway_image )?ghcr\.io/malibuai/malibu-core-(?:gateway|tee-router)@sha256:)(<pin>|[0-9a-f]{64})$",
            re.M,
        ),
        2,
    ),
    (re.compile(r"^(      TEE_ROUTER_BINARY_ZDR_PROOF_SHA256: )(<pin>|[0-9a-f]{64})$", re.M), 1),
]

GIT_ENV = {**os.environ, "GIT_NO_REPLACE_OBJECTS": "1"}


def _git(repo: Path, *args: str) -> subprocess.CompletedProcess[bytes]:
    return subprocess.run(
        ["git", "--no-replace-objects", *args],
        cwd=repo,
        env=GIT_ENV,
        check=False,
        capture_output=True,
    )


def _resolve_commit(repo: Path, rev: str) -> str | None:
    if not rev or rev.startswith("-") or re.fullmatch(r"0+", rev):
        return None
    r = _git(repo, "rev-parse", "--verify", "--quiet", f"{rev}^{{commit}}")
    sha = r.stdout.decode("ascii", errors="ignore").strip()
    if r.returncode != 0 or not HEX40_RE.match(sha):
        return None
    return sha


def _merge_base(repo: Path, base_sha: str, head_sha: str) -> str | None:
    r = _git(repo, "merge-base", base_sha, head_sha)
    sha = r.stdout.decode("ascii", errors="ignore").strip()
    if r.returncode != 0 or not HEX40_RE.match(sha):
        return None
    return sha


def _read_blob(repo: Path, oid: str) -> bytes | None:
    if not HEX40_RE.match(oid):
        return None
    t = _git(repo, "cat-file", "-t", oid)
    if t.returncode != 0 or t.stdout.strip() != b"blob":
        return None
    b = _git(repo, "cat-file", "blob", oid)
    if b.returncode != 0:
        return None
    return b.stdout


def canonicalize_compose_bytes(raw: bytes) -> str | None:
    """Validate strict ASCII/LF encoding + exact pin pattern counts and replace pins with <PIN>."""
    if not raw or b"\x00" in raw or b"\r" in raw:
        return None
    try:
        text = raw.decode("ascii")
    except UnicodeDecodeError:
        return None
    for pat, expected_count in PIN_PATTERNS:
        matches = pat.findall(text)
        if len(matches) != expected_count:
            return None
        text, sub_count = pat.subn(rf"\g<1>{PIN_TOKEN}", text)
        if sub_count != expected_count:
            return None
    return text


def _parse_diff_raw_z(raw_out: bytes) -> list[tuple[str, str, str, str, str, str]] | None:
    """Parse `git diff --raw --no-renames -z` output strictly."""
    if not raw_out:
        return []
    tokens = raw_out.split(b"\0")
    if tokens and tokens[-1] == b"":
        tokens.pop()
    entries: list[tuple[str, str, str, str, str, str]] = []
    i = 0
    while i < len(tokens):
        meta = tokens[i].decode("ascii", errors="strict")
        i += 1
        if not meta.startswith(":") or i >= len(tokens):
            return None
        path = tokens[i].decode("utf-8", errors="strict")
        i += 1
        parts = meta[1:].split(" ")
        if len(parts) != 5:
            return None
        old_mode, new_mode, old_oid, new_oid, status = parts
        entries.append((old_mode, new_mode, old_oid, new_oid, status, path))
    return entries


def is_pin_only_change(repo: Path, base_rev: str, head_rev: str) -> bool:
    """Return True iff every diff between merge-base(base_rev, head_rev) and head_rev is pin-only."""
    try:
        base_sha = _resolve_commit(repo, base_rev)
        head_sha = _resolve_commit(repo, head_rev)
        if not base_sha or not head_sha:
            return False
        mb_sha = _merge_base(repo, base_sha, head_sha)
        if not mb_sha:
            return False
        diff = _git(repo, "diff", "--raw", "--no-abbrev", "--no-renames", "-z", mb_sha, head_sha)
        if diff.returncode != 0:
            return False
        entries = _parse_diff_raw_z(diff.stdout)
        if not entries:
            return False

        for old_mode, new_mode, old_oid, new_oid, status, rel_path in entries:
            if status != "M":
                return False
            if old_mode != "100644" or new_mode != "100644":
                return False
            if rel_path not in ALLOWED_COMPOSE_PATHS:
                return False
            base_bytes = _read_blob(repo, old_oid)
            head_bytes = _read_blob(repo, new_oid)
            if base_bytes is None or head_bytes is None:
                return False
            base_canon = canonicalize_compose_bytes(base_bytes)
            head_canon = canonicalize_compose_bytes(head_bytes)
            if base_canon is None or head_canon is None or base_canon != head_canon:
                return False
        return True
    except Exception:
        return False


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description="Classify whether PR diff changes only TEE compose pin fields.")
    parser.add_argument("--base", required=True, help="Base commit SHA")
    parser.add_argument("--head", default="HEAD", help="Head commit SHA (default: HEAD)")
    parser.add_argument("--repo", default=".", help="Repository path (default: current directory)")
    args = parser.parse_args(argv)

    result = is_pin_only_change(Path(args.repo).resolve(), args.base, args.head)
    print(f"pin_only={1 if result else 0}")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
