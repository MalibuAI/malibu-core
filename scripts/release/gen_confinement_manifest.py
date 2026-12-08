#!/usr/bin/env python3
"""Generate a deterministic confinement & reproducible-binary SHA-256 manifest.

Produces canonical sorted JSON suitable for Ed25519 signing in Malibu release
pipelines (Tier 2 Confined ZDR, #14). Zero external dependencies.
"""

from __future__ import annotations

import argparse
import hashlib
import json
import sys
from pathlib import Path
from typing import Any


def sha256_file(path: Path) -> str:
    h = hashlib.sha256()
    with path.open("rb") as fh:
        for chunk in iter(lambda: fh.read(65536), b""):
            h.update(chunk)
    return h.hexdigest()


def build_manifest(
    *,
    release_version: str,
    git_commit: str,
    artifacts: list[tuple[str, Path]],
    confinement_profiles: list[tuple[str, Path]],
    zdr_spec_path: Path | None = None,
) -> dict[str, Any]:
    artifact_entries = []
    for name, path in sorted(artifacts, key=lambda item: item[0]):
        artifact_entries.append({
            "name": name,
            "sha256": sha256_file(path),
            "size_bytes": path.stat().st_size,
        })

    profile_entries = []
    for name, path in sorted(confinement_profiles, key=lambda item: item[0]):
        profile_entries.append({
            "name": name,
            "sha256": sha256_file(path),
            "size_bytes": path.stat().st_size,
        })

    manifest: dict[str, Any] = {
        "schema": "malibu.confinement-manifest.v1",
        "release_version": release_version,
        "git_commit": git_commit,
        "reproducible_build_flags": [
            "CGO_ENABLED=0",
            "-trimpath",
            "-buildvcs=false",
        ],
        "artifacts": artifact_entries,
        "confinement_profiles": profile_entries,
    }
    if zdr_spec_path is not None:
        manifest["zdr_formal_spec"] = {
            "path": zdr_spec_path.name,
            "sha256": sha256_file(zdr_spec_path),
        }
    return manifest


def parse_named_path(spec: str) -> tuple[str, Path]:
    if "=" in spec:
        name, raw = spec.split("=", 1)
        p = Path(raw)
        return name.strip(), p
    p = Path(spec)
    return p.name, p


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description="Generate Confined ZDR release manifest.")
    parser.add_argument("--release-version", required=True)
    parser.add_argument("--git-commit", required=True)
    parser.add_argument("--artifact", action="append", default=[], help="[name=]path to reproducible binary")
    parser.add_argument("--profile", action="append", default=[], help="[name=]path to confinement profile")
    parser.add_argument("--zdr-spec", type=Path, default=None, help="Path to zdr-confinement.spec.json")
    parser.add_argument("--out", type=Path, default=None, help="Write manifest JSON to path (default stdout)")
    args = parser.parse_args(argv)

    artifacts = [parse_named_path(a) for a in args.artifact]
    profiles = [parse_named_path(p) for p in args.profile]
    for _, p in artifacts + profiles:
        if not p.is_file():
            print(f"missing input file: {p}", file=sys.stderr)
            return 2
    if args.zdr_spec is not None and not args.zdr_spec.is_file():
        print(f"missing zdr spec file: {args.zdr_spec}", file=sys.stderr)
        return 2

    manifest = build_manifest(
        release_version=args.release_version,
        git_commit=args.git_commit,
        artifacts=artifacts,
        confinement_profiles=profiles,
        zdr_spec_path=args.zdr_spec,
    )
    rendered = json.dumps(manifest, indent=2, sort_keys=True) + "\n"
    if args.out is not None:
        args.out.parent.mkdir(parents=True, exist_ok=True)
        args.out.write_text(rendered, encoding="utf-8")
    else:
        sys.stdout.write(rendered)
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
