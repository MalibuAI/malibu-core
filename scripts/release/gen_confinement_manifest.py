#!/usr/bin/env python3
"""Generate a deterministic confinement & reproducible-binary SHA-256 manifest.

Produces canonical sorted JSON suitable for Ed25519 signing in Malibu release
pipelines (Tier 2 Confined ZDR, #14). Zero external dependencies.
"""

from __future__ import annotations

import argparse
import hashlib
import json
import re
import sys
from pathlib import Path
from typing import Any

sys.path.insert(0, str(Path(__file__).resolve().parent))
from verify_binary_zdr import DEFAULT_BANNED_SYMBOL_PREFIXES  # noqa: E402

HEX_COMMIT_RE = re.compile(r"^[0-9a-fA-F]{7,40}$")


def hash_and_size_file(path: Path) -> tuple[str, int]:
    """Read path once in streaming chunks and return (sha256_hex, size_bytes)."""
    h = hashlib.sha256()
    size = 0
    with path.open("rb") as fh:
        for chunk in iter(lambda: fh.read(65536), b""):
            h.update(chunk)
            size += len(chunk)
    return h.hexdigest(), size


def _validate_entries(kind: str, items: list[tuple[str, Path]]) -> list[dict[str, Any]]:
    seen: set[str] = set()
    entries = []
    for name, path in sorted(items, key=lambda item: item[0]):
        if not name:
            raise ValueError(f"{kind} entry has empty name")
        if name in seen:
            raise ValueError(f"duplicate {kind} name: {name!r}")
        if path.is_symlink():
            raise ValueError(f"{kind} path must not be a symlink: {path}")
        if not path.is_file():
            raise FileNotFoundError(f"missing {kind} file: {path}")
        seen.add(name)
        digest, size = hash_and_size_file(path)
        entries.append({
            "name": name,
            "sha256": digest,
            "size_bytes": size,
        })
    return entries


def build_manifest(
    *,
    release_version: str,
    git_commit: str,
    artifacts: list[tuple[str, Path]],
    confinement_profiles: list[tuple[str, Path]],
    zdr_spec_path: Path | None = None,
    weight_manifest_path: Path | None = None,
    binary_zdr_proof_path: Path | None = None,
    build_tags: list[str] | None = None,
) -> dict[str, Any]:
    ver = release_version.strip()
    commit = git_commit.strip().lower()
    if not ver:
        raise ValueError("release_version must be non-empty")
    if not HEX_COMMIT_RE.match(commit):
        raise ValueError(f"git_commit must be 7-40 hex characters, got {git_commit!r}")
    if not artifacts and not confinement_profiles:
        raise ValueError("at least one --artifact or --profile is required")

    artifact_entries = _validate_entries("artifact", artifacts)
    profile_entries = _validate_entries("profile", confinement_profiles)

    manifest: dict[str, Any] = {
        "schema": "malibu.confinement-manifest.v1",
        "release_version": ver,
        "git_commit": commit,
        "reproducible_build_flags": [
            "CGO_ENABLED=0",
            "-trimpath",
            "-buildvcs=false",
        ] + ([f"-tags={','.join(sorted(set(build_tags)))}"] if build_tags else []),
        "artifacts": artifact_entries,
        "confinement_profiles": profile_entries,
    }
    if zdr_spec_path is not None:
        if zdr_spec_path.is_symlink():
            raise ValueError(f"zdr-spec path must not be a symlink: {zdr_spec_path}")
        if not zdr_spec_path.is_file():
            raise FileNotFoundError(f"missing zdr spec file: {zdr_spec_path}")
        spec_raw = zdr_spec_path.read_bytes()
        spec_json = json.loads(spec_raw.decode("utf-8"))
        if spec_json.get("id") != "zdr-confinement":
            raise ValueError("zdr-spec JSON must have id == 'zdr-confinement'")
        manifest["zdr_formal_spec"] = {
            "path": zdr_spec_path.name,
            "sha256": hashlib.sha256(spec_raw).hexdigest(),
        }
    if weight_manifest_path is not None:
        if weight_manifest_path.is_symlink():
            raise ValueError(f"weight-manifest path must not be a symlink: {weight_manifest_path}")
        if not weight_manifest_path.is_file():
            raise FileNotFoundError(f"missing weight manifest file: {weight_manifest_path}")
        wm_raw = weight_manifest_path.read_bytes()
        wm_json = json.loads(wm_raw.decode("utf-8"))
        if wm_json.get("schema") != "malibu.model-weight-manifest.v1":
            raise ValueError("weight-manifest schema must be 'malibu.model-weight-manifest.v1'")
        manifest["model_weight_integrity"] = {
            "model_id": wm_json.get("model_id", ""),
            "verity_root_hash": wm_json.get("verity_root_hash", ""),
            "manifest_sha256": hashlib.sha256(wm_raw).hexdigest(),
        }
    if binary_zdr_proof_path is not None:
        if binary_zdr_proof_path.is_symlink():
            raise ValueError(f"binary-zdr-proof path must not be a symlink: {binary_zdr_proof_path}")
        if not binary_zdr_proof_path.is_file():
            raise FileNotFoundError(f"missing binary ZDR proof file: {binary_zdr_proof_path}")
        bp_raw = binary_zdr_proof_path.read_bytes()
        bp_json = json.loads(bp_raw.decode("utf-8"))
        if bp_json.get("schema") != "malibu.binary-zdr-proof.v1" or bp_json.get("passed") is not True:
            raise ValueError("binary-zdr-proof must be a passing 'malibu.binary-zdr-proof.v1' document")
        # Release manifests only accept zero-exception proofs from a static
        # ELF, produced by the real symbol scan with the full banned policy and
        # bound by name and digest to an artifact in this manifest.
        if bp_json.get("allowed_exceptions") != []:
            raise ValueError("binary-zdr-proof must record zero allowed_exceptions")
        if bp_json.get("violations") != []:
            raise ValueError("binary-zdr-proof must record zero violations")
        if bp_json.get("is_static_elf") is not True:
            raise ValueError("binary-zdr-proof must attest a static ELF binary (--require-static)")
        proof_banned = bp_json.get("banned_prefixes")
        if not isinstance(proof_banned, list) or not set(DEFAULT_BANNED_SYMBOL_PREFIXES) <= set(proof_banned):
            raise ValueError("binary-zdr-proof banned_prefixes must include the full default banned policy")
        scanned = bp_json.get("symbols_scanned")
        if bp_json.get("symbol_extractor") in (None, "", "override") or not isinstance(scanned, int) or isinstance(scanned, bool) or scanned <= 0:
            raise ValueError("binary-zdr-proof must come from a real symbol scan of the binary")
        binary_name = str(bp_json.get("binary_name", ""))
        binary_sha = str(bp_json.get("binary_sha256", ""))
        if not any(e["name"] == binary_name and e["sha256"] == binary_sha for e in artifact_entries):
            raise ValueError("binary-zdr-proof binary_name/binary_sha256 must match a manifest --artifact")
        manifest["binary_zdr_proof"] = {
            "binary_name": binary_name,
            "binary_sha256": binary_sha,
            "allowed_exceptions": [],
            "is_static_elf": True,
            "proof_sha256": hashlib.sha256(bp_raw).hexdigest(),
        }
    return manifest


def parse_named_path(spec: str) -> tuple[str, Path]:
    if "=" in spec:
        name, raw = spec.split("=", 1)
        return name.strip(), Path(raw)
    p = Path(spec)
    return p.name, p


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description="Generate Confined ZDR release manifest.")
    parser.add_argument("--release-version", required=True)
    parser.add_argument("--git-commit", required=True)
    parser.add_argument("--artifact", action="append", default=[], help="[name=]path to reproducible binary")
    parser.add_argument("--profile", action="append", default=[], help="[name=]path to confinement profile")
    parser.add_argument("--zdr-spec", type=Path, default=None, help="Path to zdr-confinement.spec.json")
    parser.add_argument("--weight-manifest", type=Path, default=None, help="Optional path to malibu.model-weight-manifest.v1 (#18)")
    parser.add_argument("--binary-zdr-proof", type=Path, default=None, help="Optional path to malibu.binary-zdr-proof.v1 (#15)")
    parser.add_argument("--build-tag", action="append", default=[], help="Go build tag used for the artifacts (recorded in reproducible_build_flags)")
    parser.add_argument("--out", type=Path, default=None, help="Write manifest JSON to path (default stdout)")
    args = parser.parse_args(argv)

    artifacts = [parse_named_path(a) for a in args.artifact]
    profiles = [parse_named_path(p) for p in args.profile]
    try:
        manifest = build_manifest(
            release_version=args.release_version,
            git_commit=args.git_commit,
            artifacts=artifacts,
            confinement_profiles=profiles,
            zdr_spec_path=args.zdr_spec,
            weight_manifest_path=args.weight_manifest,
            binary_zdr_proof_path=args.binary_zdr_proof,
            build_tags=args.build_tag,
        )
    except (ValueError, FileNotFoundError, json.JSONDecodeError) as exc:
        print(f"error: {exc}", file=sys.stderr)
        return 2

    rendered = json.dumps(manifest, indent=2, sort_keys=True) + "\n"
    if args.out is not None:
        args.out.parent.mkdir(parents=True, exist_ok=True)
        args.out.write_text(rendered, encoding="utf-8")
    else:
        sys.stdout.write(rendered)
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
