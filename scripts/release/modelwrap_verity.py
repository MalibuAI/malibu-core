#!/usr/bin/env python3
"""Deterministic dm-verity model weight packaging & manifest generator (#18).

Modeled on the MIT-licensed modelwrap pattern:
- Computes a deterministic SHA-256 Merkle root hash over a model weight
  directory (4096-byte blocks, sorted POSIX relative paths, symlinks rejected).
- Optionally builds a reproducible squashfs image (`mksquashfs -all-time 0
  -mkfs-time 0 -all-root -no-xattrs`) and formats a dm-verity hash tree
  (`veritysetup format`) on Linux GPU-TEE build hosts.
- Emits canonical `malibu.model-weight-manifest.v1` JSON ready for Ed25519
  release signing and binding into `/v1/ehbp/attestation`.

Zero external dependencies (Python 3 stdlib only).
"""

from __future__ import annotations

import argparse
import hashlib
import json
import re
import shutil
import subprocess
import sys
from pathlib import Path
from typing import Any

BLOCK_SIZE = 4096
HEX_REVISION_RE = re.compile(r"^[0-9a-fA-F]{7,40}$")
DETERMINISTIC_VERITY_SALT = "00" * 32


def _merkle_root(leaves: list[bytes]) -> bytes:
    """Compute a deterministic binary SHA-256 Merkle root over 32-byte leaves."""
    if not leaves:
        raise ValueError("cannot compute Merkle root of empty leaf set")
    level = list(leaves)
    while len(level) > 1:
        nxt: list[bytes] = []
        for i in range(0, len(level), 2):
            left = level[i]
            right = level[i + 1] if i + 1 < len(level) else left
            nxt.append(hashlib.sha256(b"\x01" + left + right).digest())
        level = nxt
    return level[0]


def scan_model_directory(model_dir: Path, block_size: int = BLOCK_SIZE) -> tuple[str, list[dict[str, Any]], int]:
    """Walk model_dir deterministically, reject symlinks, and return
    (merkle_root_hex, file_entries, total_bytes).
    """
    if model_dir.is_symlink():
        raise ValueError(f"model directory must not be a symlink: {model_dir}")
    if not model_dir.is_dir():
        raise FileNotFoundError(f"model directory does not exist: {model_dir}")

    files: list[Path] = []
    for p in sorted(model_dir.rglob("*")):
        if p.is_symlink():
            raise ValueError(f"symlink not permitted in model weight directory: {p}")
        if p.is_file():
            files.append(p)
    if not files:
        raise ValueError(f"model directory contains no regular files: {model_dir}")

    # Sort deterministically by POSIX relative path
    files.sort(key=lambda p: p.relative_to(model_dir).as_posix())

    leaves: list[bytes] = []
    entries: list[dict[str, Any]] = []
    total_bytes = 0

    for fp in files:
        rel = fp.relative_to(model_dir).as_posix()
        file_hasher = hashlib.sha256()
        file_size = 0
        with fp.open("rb") as fh:
            block_idx = 0
            while True:
                chunk = fh.read(block_size)
                if not chunk:
                    break
                file_hasher.update(chunk)
                file_size += len(chunk)
                leaf = hashlib.sha256(
                    b"\x00" + rel.encode("utf-8") + b"\x00" + block_idx.to_bytes(8, "big") + chunk
                ).digest()
                leaves.append(leaf)
                block_idx += 1
        if file_size == 0:
            leaves.append(hashlib.sha256(b"\x00" + rel.encode("utf-8") + b"\x00empty").digest())
        total_bytes += file_size
        entries.append({
            "path": rel,
            "sha256": file_hasher.hexdigest(),
            "size_bytes": file_size,
        })

    return _merkle_root(leaves).hex(), entries, total_bytes


def build_dm_verity_image(model_dir: Path, image_out: Path, hash_out: Path) -> str:
    """Build a reproducible squashfs image + dm-verity hash tree on Linux and
    return the kernel dm-verity Root hash (64-hex lowercase).
    """
    mksquashfs = shutil.which("mksquashfs")
    veritysetup = shutil.which("veritysetup")
    if not mksquashfs or not veritysetup:
        raise RuntimeError("mksquashfs and veritysetup are required for --build-image (Linux GPU-TEE host)")

    image_out.parent.mkdir(parents=True, exist_ok=True)
    hash_out.parent.mkdir(parents=True, exist_ok=True)
    if image_out.exists():
        image_out.unlink()

    subprocess.run(
        [
            mksquashfs,
            str(model_dir),
            str(image_out),
            "-noappend",
            "-all-root",
            "-all-time", "0",
            "-mkfs-time", "0",
            "-no-xattrs",
            "-comp", "zstd",
        ],
        check=True,
        capture_output=True,
        text=True,
    )

    res = subprocess.run(
        [
            veritysetup,
            "format",
            f"--data-block-size={BLOCK_SIZE}",
            f"--hash-block-size={BLOCK_SIZE}",
            "--hash=sha256",
            f"--salt={DETERMINISTIC_VERITY_SALT}",
            str(image_out),
            str(hash_out),
        ],
        check=True,
        capture_output=True,
        text=True,
    )
    for line in res.stdout.splitlines():
        if line.lower().startswith("root hash:"):
            root_hex = line.split(":", 1)[1].strip().lower()
            if len(root_hex) == 64:
                return root_hex
    raise RuntimeError("veritysetup format succeeded but did not emit a 64-hex Root hash")


def build_weight_manifest(
    *,
    model_id: str,
    hf_revision: str,
    model_dir: Path,
    dm_verity_root_hash: str | None = None,
) -> dict[str, Any]:
    mid = model_id.strip()
    rev = hf_revision.strip().lower()
    if not mid:
        raise ValueError("model_id must be non-empty")
    if not HEX_REVISION_RE.match(rev):
        raise ValueError(f"hf_revision must be 7-40 hex characters, got {hf_revision!r}")

    merkle_root, entries, total_bytes = scan_model_directory(model_dir)
    root_hash = (dm_verity_root_hash or merkle_root).strip().lower()
    if len(root_hash) != 64 or not all(c in "0123456789abcdef" for c in root_hash):
        raise ValueError("verity_root_hash must be 64 lowercase hex characters")

    return {
        "schema": "malibu.model-weight-manifest.v1",
        "model_id": mid,
        "hf_revision": rev,
        "block_size": BLOCK_SIZE,
        "verity_salt": DETERMINISTIC_VERITY_SALT,
        "merkle_root_hash": merkle_root,
        "verity_root_hash": root_hash,
        "dm_verity_image_built": dm_verity_root_hash is not None,
        "file_count": len(entries),
        "total_bytes": total_bytes,
        "files": entries,
    }


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description="Generate reproducible dm-verity model weight manifest.")
    parser.add_argument("--model-id", required=True, help="Canonical model ID (e.g. deepseek/deepseek-v4.1-flash-uncensored-tee)")
    parser.add_argument("--hf-revision", required=True, help="Pinned HuggingFace git commit SHA (7-40 hex)")
    parser.add_argument("--model-dir", required=True, type=Path, help="Directory containing model weights")
    parser.add_argument("--build-image", action="store_true", help="Also build squashfs + dm-verity hash tree (Linux)")
    parser.add_argument("--image-out", type=Path, default=None, help="Output squashfs image path (with --build-image)")
    parser.add_argument("--hash-out", type=Path, default=None, help="Output dm-verity hash tree path (with --build-image)")
    parser.add_argument("--out", type=Path, default=None, help="Write manifest JSON to path (default stdout)")
    args = parser.parse_args(argv)

    try:
        dm_root: str | None = None
        if args.build_image:
            if args.image_out is None or args.hash_out is None:
                raise ValueError("--image-out and --hash-out are required with --build-image")
            dm_root = build_dm_verity_image(args.model_dir, args.image_out, args.hash_out)
        manifest = build_weight_manifest(
            model_id=args.model_id,
            hf_revision=args.hf_revision,
            model_dir=args.model_dir,
            dm_verity_root_hash=dm_root,
        )
    except (ValueError, FileNotFoundError, RuntimeError, subprocess.CalledProcessError) as exc:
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
