#!/usr/bin/env python3
"""Bind each pinned Package.resolved copy to the provider repository.

`catalog/autotune/bound-release-package-resolved/<commit>.json` stands in for
`phase3-binary/Package.resolved` at a malibu-apple commit this repository does
not have (scripts/catalog-release.py reads it for the native-MTP runtime pin).
This check downloads that file at that commit and requires byte equality.
A malformed name, a symlink, a download failure or any difference fails.

Usage: scripts/check-bound-release-pins.py [--base-url URL] [--pins-dir DIR]

--base-url defaults to the public raw URL of malibu-apple; the file fetched is
<base-url>/<commit>/phase3-binary/Package.resolved. Tests pass a file:// URL.
"""

from __future__ import annotations

import argparse
import pathlib
import re
import sys
import urllib.error
import urllib.request

ROOT = pathlib.Path(__file__).resolve().parents[1]
DEFAULT_PINS_DIR = ROOT / "catalog" / "autotune" / "bound-release-package-resolved"
DEFAULT_BASE_URL = "https://raw.githubusercontent.com/MalibuAI/malibu-apple"
SOURCE_PATH = "phase3-binary/Package.resolved"
MAX_BYTES = 1 << 20
TIMEOUT_SECONDS = 30


def fetch(url: str) -> bytes:
    request = urllib.request.Request(url, headers={"User-Agent": "bound-release-pin-check"})
    with urllib.request.urlopen(request, timeout=TIMEOUT_SECONDS) as response:
        status = getattr(response, "status", None)
        if status not in (None, 200):
            raise OSError(f"HTTP {status}")
        body = response.read(MAX_BYTES + 1)
    if len(body) > MAX_BYTES:
        raise OSError(f"response larger than {MAX_BYTES} bytes")
    return body


def check(pins_dir: pathlib.Path, base_url: str) -> list[str]:
    """Return one problem per failing copy; an empty list means every copy matches."""
    problems: list[str] = []
    if not pins_dir.is_dir():
        return [f"{pins_dir} is not a directory"]
    entries = sorted(pins_dir.iterdir())
    if not entries:
        return [f"{pins_dir} holds no pinned copies"]
    base = base_url.rstrip("/")
    for path in entries:
        name = path.name
        match = re.fullmatch(r"([0-9a-f]{40})\.json", name)
        if match is None:
            problems.append(f"{name}: not <40-hex commit>.json")
            continue
        if path.is_symlink() or not path.is_file():
            problems.append(f"{name}: not a regular file")
            continue
        commit = match.group(1)
        url = f"{base}/{commit}/{SOURCE_PATH}"
        try:
            upstream = fetch(url)
        except (OSError, urllib.error.URLError, ValueError) as error:
            problems.append(f"{name}: cannot download {url}: {error}")
            continue
        if path.read_bytes() != upstream:
            problems.append(f"{name}: differs from {SOURCE_PATH} at {commit}")
    return problems


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    parser.add_argument("--base-url", default=DEFAULT_BASE_URL)
    parser.add_argument("--pins-dir", type=pathlib.Path, default=DEFAULT_PINS_DIR)
    args = parser.parse_args(argv)
    problems = check(args.pins_dir, args.base_url)
    for problem in problems:
        print(f"check-bound-release-pins: FAIL {problem}", file=sys.stderr)
    if problems:
        return 1
    count = len(list(args.pins_dir.iterdir()))
    print(f"check-bound-release-pins: ok: {count} pinned cop{'y' if count == 1 else 'ies'} byte-equal to {SOURCE_PATH}")
    return 0


if __name__ == "__main__":
    sys.exit(main())
