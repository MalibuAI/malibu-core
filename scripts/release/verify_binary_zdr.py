#!/usr/bin/env python3
"""Confined ZDR Tier 3 prototype binary-level ZDR verification CI gate (#15).

Inspects a compiled Linux ELF64 (or macOS Mach-O) enclave binary and verifies:
1. Static linking (`CGO_ENABLED=0`, zero `PT_INTERP` dynamic linker on Linux ELF)
   when `--require-static` is enabled.
2. Zero linked symbols matching forbidden persistence, SQLite, shell-exec,
   dynamic plugin, or ptrace APIs (configurable per-binary policy).
3. Emits a deterministic `malibu.binary-zdr-proof.v1` JSON artifact suitable
   for attachment to `malibu.confinement-manifest.v1` and Ed25519 signing.

Zero external dependencies (Python 3 stdlib + `go tool nm` / `nm` when available).
"""

from __future__ import annotations

import argparse
import hashlib
import json
import shutil
import struct
import subprocess
import sys
from pathlib import Path
from typing import Any

ELF_MAGIC = b"\x7fELF"
ELF_CLASS_64 = 2
PT_INTERP = 3

# Symbols that must never be linked into a stateless Confined ZDR enclave
# binary such as `tee-router`.
DEFAULT_BANNED_SYMBOL_PREFIXES = (
    "database/sql.",
    "modernc.org/sqlite.",
    "os/exec.Command",
    "plugin.Open",
    "syscall.PtraceAttach",
    "syscall.PtracePoke",
    "os.Mkdir",
    "os.MkdirAll",
    "os.CreateTemp",
    "os.WriteFile",
    # Write-only filesystem entry points. Each is absent from the zdr_ramonly
    # tee-router today, so banning them keeps the gate zero-exception while
    # closing the most direct alternatives to os.WriteFile. Generic
    # os.OpenFile is still linked (os.Open needs it); write-flag use of it is
    # rejected at source level by scripts/golden/lint_guards.py.
    "os.Create",
    "os.Rename",
    "os.Truncate",
    "os.Chmod",
    "os.Chtimes",
    "os.Link",
    "os.Symlink",
    "syscall.Creat",
    "syscall.Rename",
    "syscall.Ftruncate",
    "syscall.Mknod",
)


def sha256_and_size(path: Path) -> tuple[str, int]:
    h = hashlib.sha256()
    total = 0
    with path.open("rb") as fh:
        for chunk in iter(lambda: fh.read(65536), b""):
            h.update(chunk)
            total += len(chunk)
    return h.hexdigest(), total


def inspect_elf_static(path: Path) -> dict[str, Any]:
    """Parse ELF64 program headers to detect format and PT_INTERP dynamic linker."""
    raw_hdr = path.read_bytes()[:64]
    if len(raw_hdr) < 64 or raw_hdr[:4] != ELF_MAGIC:
        return {"format": "non-elf", "is_elf64": False, "is_static": False}

    ei_class = raw_hdr[4]
    ei_data = raw_hdr[5]
    if ei_class != ELF_CLASS_64 or ei_data != 1:
        return {"format": "elf-other", "is_elf64": False, "is_static": False}

    e_phoff = struct.unpack_from("<Q", raw_hdr, 32)[0]
    e_phentsize = struct.unpack_from("<H", raw_hdr, 54)[0]
    e_phnum = struct.unpack_from("<H", raw_hdr, 56)[0]

    has_interp = False
    with path.open("rb") as fh:
        fh.seek(e_phoff)
        ph_table = fh.read(e_phentsize * e_phnum)
        for i in range(e_phnum):
            off = i * e_phentsize
            if off + 4 > len(ph_table):
                break
            p_type = struct.unpack_from("<I", ph_table, off)[0]
            if p_type == PT_INTERP:
                has_interp = True
                break

    return {
        "format": "elf64-le",
        "is_elf64": True,
        "is_static": not has_interp,
        "has_pt_interp": has_interp,
    }


def extract_symbols(path: Path) -> tuple[str, list[str]]:
    """Extract linked symbol names via `go tool nm` (preferred for Go binaries)
    with fallback to system `nm`.
    """
    go_bin = shutil.which("go")
    if go_bin:
        res = subprocess.run([go_bin, "tool", "nm", str(path)], capture_output=True, text=True)
        if res.returncode == 0 and res.stdout.strip():
            syms = []
            for line in res.stdout.splitlines():
                parts = line.strip().split()
                if len(parts) >= 3:
                    syms.append(parts[2])
            return "go-tool-nm", syms

    nm_bin = shutil.which("nm")
    if nm_bin:
        res = subprocess.run([nm_bin, str(path)], capture_output=True, text=True)
        if res.returncode == 0 and res.stdout.strip():
            syms = []
            for line in res.stdout.splitlines():
                parts = line.strip().split()
                if parts:
                    syms.append(parts[-1])
            return "nm", syms

    raise RuntimeError("unable to extract symbols (neither `go tool nm` nor `nm` succeeded; binary may be stripped — verify pre-strip binary)")


def verify_binary(
    *,
    binary_path: Path,
    binary_name: str,
    require_static: bool = True,
    banned_prefixes: tuple[str, ...] = DEFAULT_BANNED_SYMBOL_PREFIXES,
    allowed_symbols: tuple[str, ...] = (),
    symbols_override: list[str] | None = None,
) -> dict[str, Any]:
    if binary_path.is_symlink():
        raise ValueError(f"binary path must not be a symlink: {binary_path}")
    if not binary_path.is_file():
        raise FileNotFoundError(f"missing binary file: {binary_path}")

    binary_sha256, binary_size = sha256_and_size(binary_path)
    elf_info = inspect_elf_static(binary_path)

    violations: list[str] = []
    if require_static:
        if not elf_info["is_elf64"]:
            violations.append(f"require_static enabled but binary format is {elf_info['format']} (expected elf64-le)")
        elif not elf_info["is_static"]:
            violations.append("ELF binary has PT_INTERP dynamic linker (must be built with CGO_ENABLED=0)")

    if symbols_override is not None:
        extractor = "override"
        symbols = list(symbols_override)
    else:
        extractor, symbols = extract_symbols(binary_path)

    allowed_set = set(allowed_symbols)
    matched_banned: list[str] = []
    for sym in symbols:
        if sym in allowed_set:
            continue
        for prefix in banned_prefixes:
            if sym.startswith(prefix):
                matched_banned.append(sym)
                break
    matched_banned = sorted(set(matched_banned))
    for sym in matched_banned:
        violations.append(f"forbidden symbol linked in binary: {sym}")

    passed = len(violations) == 0
    return {
        "schema": "malibu.binary-zdr-proof.v1",
        "verifier": "static-symbol-and-elf-gate-v1",
        "scope_note": "Static ELF linkage and banned persistence/exec/ptrace symbol audit (Tier 3 bridge ahead of full Bastion/provable-zdr machine-code proofs).",
        "binary_name": binary_name,
        "binary_sha256": binary_sha256,
        "binary_size_bytes": binary_size,
        "binary_format": elf_info["format"],
        "is_static_elf": elf_info["is_static"],
        "symbol_extractor": extractor,
        "symbols_scanned": len(symbols),
        "banned_prefixes": list(banned_prefixes),
        "allowed_exceptions": sorted(allowed_set),
        "violations": violations,
        "passed": passed,
    }


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description="Verify compiled enclave binary against Tier 3 ZDR symbol & linkage policy.")
    parser.add_argument("--binary", required=True, type=Path, help="Path to compiled (unstripped) enclave binary")
    parser.add_argument("--name", default=None, help="Logical binary name (default: filename)")
    parser.add_argument("--require-static", action="store_true", help="Require static ELF64 binary with no PT_INTERP")
    parser.add_argument("--allow-symbol", action="append", default=[], help="Explicit audited symbol exception (recorded in proof artifact)")
    parser.add_argument("--out", type=Path, default=None, help="Write proof JSON to path (default stdout)")
    args = parser.parse_args(argv)

    name = (args.name or args.binary.name).strip()
    try:
        proof = verify_binary(
            binary_path=args.binary,
            binary_name=name,
            require_static=args.require_static,
            allowed_symbols=tuple(args.allow_symbol),
        )
    except (ValueError, FileNotFoundError, RuntimeError) as exc:
        print(f"error: {exc}", file=sys.stderr)
        return 2

    rendered = json.dumps(proof, indent=2, sort_keys=True) + "\n"
    if args.out is not None:
        args.out.parent.mkdir(parents=True, exist_ok=True)
        args.out.write_text(rendered, encoding="utf-8")
    else:
        sys.stdout.write(rendered)

    return 0 if proof["passed"] else 1


if __name__ == "__main__":
    raise SystemExit(main())
