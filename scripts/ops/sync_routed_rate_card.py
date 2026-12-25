#!/usr/bin/env python3
"""Safely compare and additively sync billing.routed_rate_card between YAML files.

Stdlib-only (no PyYAML dependency). Mirrors the strict grammar and invariants
of scripts/catalog-release.py:parse_coordinator_routed_rate_card and
coordinator/internal/config/routed_rate_card.go. Existing live rows are never
overwritten; divergent existing rows are reported for operator visibility.
"""

from __future__ import annotations

import argparse
import hashlib
import json
import os
import pathlib
import re
import stat
import sys

ALLOWED_RATE_KEYS = frozenset(
    {
        "prompt_credits_per_mtok",
        "prompt_cache_hit_credits_per_mtok",
        "completion_credits_per_mtok",
    }
)
# catalog-release.py requires all three credit fields explicitly spelled.
REQUIRED_RATE_KEYS = ALLOWED_RATE_KEYS
KEY_ORDER = (
    "prompt_credits_per_mtok",
    "prompt_cache_hit_credits_per_mtok",
    "completion_credits_per_mtok",
)
# Exact parity with scripts/catalog-release.py:ROUTED_RATE_CARD_KEY.
MODEL_ID_RE = re.compile(r"^[a-z0-9][a-z0-9._/+-]{0,255}\Z")
INT_RE = re.compile(r"0|[1-9][0-9]*")
INT64_MAX = (1 << 63) - 1
BAD_LINE_CHARS = ("\r", "\x0b", "\x0c", "\x1c", "\x1d", "\x1e", "\x85", "\u2028", "\u2029")
ROUTED_LINE_RE = re.compile(r"^\s*[\"']?routed_rate_card[\"']?\s*:")
ROUTED_ANY_RE = re.compile(r"""(^|[\s{,])["']?routed_rate_card["']?\s*:""")
COMMENT_RE = re.compile(r"(?:(?<=\s)|^)#.*$")


def _split_lf_lines(text: str, source: str) -> tuple[list[str], str]:
    for ch in BAD_LINE_CHARS:
        if ch in text:
            raise ValueError(f"{source}: disallowed line separator {ch!r}")
    trailing_nl = "\n" if text.endswith("\n") else ""
    body = text[:-1] if trailing_nl else text
    return (body.split("\n") if body else []), trailing_nl


def _strip_yaml_comment(line: str) -> str:
    return COMMENT_RE.sub("", line).rstrip()


def _fsync_dir(directory: pathlib.Path) -> None:
    try:
        dfd = os.open(str(directory), os.O_RDONLY)
        try:
            os.fsync(dfd)
        finally:
            os.close(dfd)
    except OSError:
        pass


def parse_routed_rate_card(
    text: str,
    *,
    source: str = "<yaml>",
    allow_missing: bool = False,
) -> tuple[dict[str, dict[str, int]], int | None, bool]:
    """Return (entries, insert_line_idx, is_flow_empty) for billing.routed_rate_card.

    When allow_missing=True (used only for older release commits predating
    billing.routed_rate_card), an absent billing: or routed_rate_card: returns
    ({}, None, False). When is_flow_empty=True, insert_line_idx points to the
    `routed_rate_card: {}` line that must be expanded when adding rows.
    """
    lines, _ = _split_lf_lines(text, source)

    billing_count = 0
    in_billing = False
    in_routed = False
    routed_found = 0
    spelled_total = 0
    is_flow_empty = False
    insert_line_idx: int | None = None
    entries: dict[str, dict[str, int]] = {}
    current_model: str | None = None

    for idx, raw in enumerate(lines):
        if raw.startswith(("---", "...", "%")):
            raise ValueError(f"{source}:{idx + 1}: multi-document markers and directives are refused")
        cleaned = _strip_yaml_comment(raw)
        spelled_total += len(ROUTED_ANY_RE.findall(cleaned))
        if not cleaned.strip():
            continue
        if "\t" in cleaned:
            if in_routed or raw.startswith("\t"):
                raise ValueError(f"{source}:{idx + 1}: tabs are not permitted")
            continue
        indent = len(cleaned) - len(cleaned.lstrip(" "))
        body = cleaned.strip()

        if indent == 0:
            in_routed = False
            current_model = None
            if body.startswith("billing:") or re.match(r"""^["']billing["']\s*:""", body):
                if body != "billing:":
                    raise ValueError(f"{source}:{idx + 1}: unexpected inline value or quoting on billing:")
                billing_count += 1
                if billing_count > 1:
                    raise ValueError(f"{source}:{idx + 1}: duplicate top-level billing: section")
                in_billing = True
            else:
                in_billing = False
            continue

        if in_billing and indent == 2:
            in_routed = False
            current_model = None
            if ROUTED_LINE_RE.match(body):
                routed_found += 1
                if routed_found > 1:
                    raise ValueError(f"{source}:{idx + 1}: duplicate billing.routed_rate_card section")
                if not body.startswith("routed_rate_card:"):
                    raise ValueError(f"{source}:{idx + 1}: quoted routed_rate_card key is not supported")
                rhs = body.split(":", 1)[1].strip()
                if rhs == "{}":
                    is_flow_empty = True
                    insert_line_idx = idx
                    continue
                if rhs:
                    raise ValueError(f"{source}:{idx + 1}: routed_rate_card must be a block mapping or {{}}, got {rhs!r}")
                in_routed = True
                insert_line_idx = idx
            elif any(ch in cleaned for ch in ("&", "*", "!", "\\")):
                raise ValueError(f"{source}:{idx + 1}: YAML anchors, aliases, tags, and escapes are forbidden in billing:")
            continue

        if not in_routed:
            continue

        if any(ch in cleaned for ch in ("&", "*", "!", "\\")):
            raise ValueError(f"{source}:{idx + 1}: YAML anchors, aliases, tags, and escapes are forbidden")

        if indent == 4:
            if not body.endswith(":") or (len(body) >= 2 and body[-2].isspace()):
                raise ValueError(f"{source}:{idx + 1}: invalid model entry header: {body!r}")
            model = body[:-1]
            if len(model) >= 2 and model[0] == model[-1] and model[0] in ("'", '"'):
                raise ValueError(f"{source}:{idx + 1}: quoted model keys are not supported: {model!r}")
            if not MODEL_ID_RE.match(model) or model == "default" or model.startswith("malibu/"):
                raise ValueError(f"{source}:{idx + 1}: invalid model key {model!r}")
            if model in entries:
                raise ValueError(f"{source}:{idx + 1}: duplicate model key {model!r}")
            entries[model] = {}
            current_model = model
            insert_line_idx = idx
        elif indent == 6:
            if current_model is None:
                raise ValueError(f"{source}:{idx + 1}: rate field outside model entry")
            key, sep, raw_val = body.partition(":")
            if not sep or key != key.strip():
                raise ValueError(f"{source}:{idx + 1}: invalid rate field: {body!r}")
            val_s = raw_val.strip()
            if key not in ALLOWED_RATE_KEYS:
                raise ValueError(f"{source}:{idx + 1}: unsupported rate key {key!r} on {current_model!r}")
            if key in entries[current_model]:
                raise ValueError(f"{source}:{idx + 1}: duplicate rate key {key!r} on {current_model!r}")
            if not INT_RE.fullmatch(val_s):
                raise ValueError(f"{source}:{idx + 1}: {key} must be a non-negative integer without leading zeros")
            val = int(val_s)
            if val > INT64_MAX:
                raise ValueError(f"{source}:{idx + 1}: {key} exceeds int64 range")
            entries[current_model][key] = val
            insert_line_idx = idx
        else:
            raise ValueError(f"{source}:{idx + 1}: unexpected indentation ({indent}) in routed_rate_card")

    if spelled_total != routed_found or routed_found > 1:
        raise ValueError(
            f"{source}: billing.routed_rate_card must appear at most once as a 2-space child of column-0 billing:"
        )

    if billing_count == 0 or routed_found == 0:
        if allow_missing:
            return {}, None, False
        if billing_count == 0:
            raise ValueError(f"{source}: missing top-level billing: section")
        raise ValueError(f"{source}: missing billing.routed_rate_card section")

    for model, rates in entries.items():
        missing = REQUIRED_RATE_KEYS - set(rates)
        if missing:
            raise ValueError(f"{source}: model {model!r} missing required rate key(s): {sorted(missing)}")
        prompt = rates["prompt_credits_per_mtok"]
        cache = rates["prompt_cache_hit_credits_per_mtok"]
        completion = rates["completion_credits_per_mtok"]
        if prompt < 0 or cache < 0 or completion < 0:
            raise ValueError(f"{source}: model {model!r} has negative rate")
        if cache > prompt:
            raise ValueError(
                f"{source}: model {model!r} prompt_cache_hit_credits_per_mtok ({cache}) > prompt_credits_per_mtok ({prompt})"
            )

    return entries, insert_line_idx, is_flow_empty


def _render_entry_lines(model: str, rates: dict[str, int]) -> list[str]:
    out = [f"    {model}:"]
    for key in KEY_ORDER:
        out.append(f"      {key}: {rates[key]}")
    return out


def compute_sync(release_text: str, live_text: str) -> dict[str, object]:
    rel_entries, _, _ = parse_routed_rate_card(release_text, source="release", allow_missing=True)
    # Older release commits without billing.routed_rate_card (e.g. emergency rollbacks)
    # must never be blocked by live YAML parsing; skip immediately as a no-op.
    if not rel_entries:
        return {
            "release_count": 0,
            "live_count": None,
            "additive_models": [],
            "divergent_models": [],
            "additive_count": 0,
            "divergent_count": 0,
            "insert_line_idx": None,
            "is_flow_empty": False,
            "rel_entries": {},
        }
    live_entries, insert_line_idx, is_flow_empty = parse_routed_rate_card(live_text, source="live", allow_missing=False)

    additive = sorted(m for m in rel_entries if m not in live_entries)
    divergent = sorted(m for m in rel_entries if m in live_entries and rel_entries[m] != live_entries[m])
    return {
        "release_count": len(rel_entries),
        "live_count": len(live_entries),
        "additive_models": additive,
        "divergent_models": divergent,
        "additive_count": len(additive),
        "divergent_count": len(divergent),
        "insert_line_idx": insert_line_idx,
        "is_flow_empty": is_flow_empty,
        "rel_entries": rel_entries,
    }


def apply_additive_sync(release_text: str, live_text: str) -> tuple[str, dict[str, object]]:
    info = compute_sync(release_text, live_text)
    additive: list[str] = info["additive_models"]  # type: ignore[assignment]
    summary = {k: v for k, v in info.items() if k not in ("insert_line_idx", "is_flow_empty", "rel_entries")}
    if not additive:
        return live_text, summary

    rel_entries: dict[str, dict[str, int]] = info["rel_entries"]  # type: ignore[assignment]
    insert_line_idx: int = info["insert_line_idx"]  # type: ignore[assignment]
    is_flow_empty: bool = bool(info["is_flow_empty"])

    lines, trailing_nl = _split_lf_lines(live_text, "live")
    new_block: list[str] = []
    for model in additive:
        new_block.extend(_render_entry_lines(model, rel_entries[model]))

    if is_flow_empty:
        # Preserve any inline comment on `  routed_rate_card: {}  # comment`.
        raw_hdr = lines[insert_line_idx]
        m = re.match(r"^(  routed_rate_card:)\s*\{\}(.*)$", raw_hdr)
        if not m:
            raise ValueError("unexpected empty flow routed_rate_card header")
        expanded_hdr = m.group(1) + m.group(2)
        merged_lines = lines[:insert_line_idx] + [expanded_hdr] + new_block + lines[insert_line_idx + 1 :]
    else:
        merged_lines = lines[: insert_line_idx + 1] + new_block + lines[insert_line_idx + 1 :]

    merged_text = "\n".join(merged_lines) + trailing_nl

    # Verify the merged output parses cleanly and contains every additive row identically.
    verify_entries, _, _ = parse_routed_rate_card(merged_text, source="merged", allow_missing=False)
    for model in additive:
        if verify_entries.get(model) != rel_entries[model]:
            raise ValueError(f"post-merge verification failed for {model!r}")

    return merged_text, summary


def _read_regular_nofollow(path: pathlib.Path) -> tuple[bytes, os.stat_result]:
    nofollow = getattr(os, "O_NOFOLLOW", 0)
    fd = os.open(str(path), os.O_RDONLY | nofollow)
    try:
        st = os.fstat(fd)
        if not stat.S_ISREG(st.st_mode):
            raise ValueError(f"refusing non-regular file: {path}")
        chunks: list[bytes] = []
        while True:
            chunk = os.read(fd, 1 << 20)
            if not chunk:
                break
            chunks.append(chunk)
        return b"".join(chunks), st
    finally:
        os.close(fd)


def _write_exclusive_nofollow(path: pathlib.Path, data: bytes, uid: int, gid: int, mode: int, *, unlink_existing: bool = True) -> None:
    nofollow = getattr(os, "O_NOFOLLOW", 0)
    if unlink_existing:
        try:
            os.lstat(str(path))
            os.unlink(str(path))
        except FileNotFoundError:
            pass
    fd = os.open(str(path), os.O_WRONLY | os.O_CREAT | os.O_EXCL | nofollow, 0o600)
    try:
        os.fchown(fd, uid, gid)
        os.fchmod(fd, mode)
        view = memoryview(data)
        while view:
            written = os.write(fd, view)
            view = view[written:]
        os.fsync(fd)
    except BaseException:
        os.close(fd)
        try:
            os.unlink(str(path))
        except OSError:
            pass
        raise
    os.close(fd)


def _sha256_bytes(data: bytes) -> str:
    return hashlib.sha256(data).hexdigest()


def cmd_diff(args: argparse.Namespace) -> int:
    rel_bytes, _ = _read_regular_nofollow(args.release)
    live_bytes, _ = _read_regular_nofollow(args.live)
    info = compute_sync(rel_bytes.decode("utf-8"), live_bytes.decode("utf-8"))
    summary = {k: v for k, v in info.items() if k not in ("insert_line_idx", "is_flow_empty", "rel_entries")}
    print(json.dumps(summary, sort_keys=True))
    return 0


def cmd_stage(args: argparse.Namespace) -> int:
    rel_bytes, _ = _read_regular_nofollow(args.release)
    live_bytes, st = _read_regular_nofollow(args.live)
    merged_text, summary = apply_additive_sync(rel_bytes.decode("utf-8"), live_bytes.decode("utf-8"))
    if summary["additive_count"] == 0:
        summary["staged"] = False
        print(json.dumps(summary, sort_keys=True))
        return 0

    mode = st.st_mode & 0o777
    merged_bytes = merged_text.encode("utf-8")
    if args.staged is not None:
        _write_exclusive_nofollow(args.staged, merged_bytes, st.st_uid, st.st_gid, mode)
    summary["staged"] = args.staged is not None
    summary["orig_uid"] = st.st_uid
    summary["orig_gid"] = st.st_gid
    summary["orig_mode"] = f"{mode:04o}"
    summary["orig_sha256"] = _sha256_bytes(live_bytes)
    summary["merged_sha256"] = _sha256_bytes(merged_bytes)
    print(json.dumps(summary, sort_keys=True))
    return 0


def cmd_commit(args: argparse.Namespace) -> int:
    live_bytes, st = _read_regular_nofollow(args.live)
    staged_bytes, staged_st = _read_regular_nofollow(args.staged)
    orig_sha = _sha256_bytes(live_bytes)
    if orig_sha != args.expected_orig_sha256:
        raise ValueError("live coordinator.yaml changed concurrently since staging")
    staged_sha = _sha256_bytes(staged_bytes)
    if staged_sha != args.expected_merged_sha256:
        raise ValueError("staged coordinator.yaml changed unexpectedly before commit")
    mode = st.st_mode & 0o777
    staged_mode = staged_st.st_mode & 0o777
    if (staged_st.st_uid, staged_st.st_gid, staged_mode) != (st.st_uid, st.st_gid, mode):
        raise ValueError("staged coordinator.yaml owner/mode drifted before commit")

    _write_exclusive_nofollow(args.backup, live_bytes, st.st_uid, st.st_gid, mode, unlink_existing=False)
    try:
        recheck_bytes, recheck_st = _read_regular_nofollow(args.live)
        if _sha256_bytes(recheck_bytes) != orig_sha or (
            recheck_st.st_uid,
            recheck_st.st_gid,
            recheck_st.st_mode & 0o777,
        ) != (st.st_uid, st.st_gid, mode):
            raise ValueError("live coordinator.yaml changed concurrently during backup")
        os.replace(str(args.staged), str(args.live))
    except BaseException:
        try:
            os.unlink(str(args.backup))
        except OSError:
            pass
        raise
    _fsync_dir(args.live.parent)
    print(json.dumps({"committed": True, "backup": str(args.backup), "orig_sha256": orig_sha, "orig_mode": f"{mode:04o}"}))
    return 0


def cmd_restore(args: argparse.Namespace) -> int:
    if not re.fullmatch(r"[0-7]{3,4}", args.mode):
        raise ValueError(f"invalid octal mode: {args.mode!r}")
    bak_bytes, _ = _read_regular_nofollow(args.backup)
    if _sha256_bytes(bak_bytes) != args.expected_orig_sha256:
        raise ValueError("coordinator.yaml backup SHA-256 verification failed")
    tmp = args.live.parent / f".{args.live.name}.restore.tmp"
    uid, gid = (int(x) for x in args.owner.split(":", 1))
    mode = int(args.mode, 8)
    _write_exclusive_nofollow(tmp, bak_bytes, uid, gid, mode)
    try:
        try:
            live_st = os.lstat(str(args.live))
        except FileNotFoundError:
            live_st = None
        if live_st is not None and not stat.S_ISREG(live_st.st_mode):
            raise ValueError(f"refusing restore: {args.live} is not a regular file")
        os.replace(str(tmp), str(args.live))
    except BaseException:
        try:
            os.unlink(str(tmp))
        except OSError:
            pass
        raise
    _fsync_dir(args.live.parent)
    print(json.dumps({"restored": True}))
    return 0


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description="Additive billing.routed_rate_card sync helper.")
    sub = parser.add_subparsers(dest="cmd", required=True)

    p_diff = sub.add_parser("diff")
    p_diff.add_argument("--release", type=pathlib.Path, required=True)
    p_diff.add_argument("--live", type=pathlib.Path, required=True)
    p_diff.set_defaults(func=cmd_diff)

    p_stage = sub.add_parser("stage")
    p_stage.add_argument("--release", type=pathlib.Path, required=True)
    p_stage.add_argument("--live", type=pathlib.Path, required=True)
    p_stage.add_argument("--staged", type=pathlib.Path, default=None)
    p_stage.set_defaults(func=cmd_stage)

    p_commit = sub.add_parser("commit")
    p_commit.add_argument("--live", type=pathlib.Path, required=True)
    p_commit.add_argument("--staged", type=pathlib.Path, required=True)
    p_commit.add_argument("--backup", type=pathlib.Path, required=True)
    p_commit.add_argument("--expected-orig-sha256", required=True)
    p_commit.add_argument("--expected-merged-sha256", required=True)
    p_commit.set_defaults(func=cmd_commit)

    p_restore = sub.add_parser("restore")
    p_restore.add_argument("--live", type=pathlib.Path, required=True)
    p_restore.add_argument("--backup", type=pathlib.Path, required=True)
    p_restore.add_argument("--owner", required=True)
    p_restore.add_argument("--mode", required=True)
    p_restore.add_argument("--expected-orig-sha256", required=True)
    p_restore.set_defaults(func=cmd_restore)

    args = parser.parse_args(argv)
    return args.func(args)


if __name__ == "__main__":
    try:
        raise SystemExit(main())
    except Exception as exc:
        print(f"sync_routed_rate_card failed: {exc}", file=sys.stderr)
        raise SystemExit(1)
