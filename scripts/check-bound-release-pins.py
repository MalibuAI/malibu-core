#!/usr/bin/env python3
"""Bind each pinned Package.resolved copy to the provider repository.

`catalog/autotune/bound-release-package-resolved/<commit>.json` stands in for
`phase3-binary/Package.resolved` at a malibu-apple commit this repository does
not have (scripts/catalog-release.py reads it for the native-MTP runtime pin).
This check downloads that file at that commit and requires byte equality,
and proves the commit is on malibu-apple's main through the GitHub compare API
(`compare/main...<commit>` must be `behind` or `identical`). A malformed name,
a symlink, a download or API failure, a commit off main, or any byte
difference fails.

Usage: scripts/check-bound-release-pins.py [--base-url URL] [--api-url URL] [--pins-dir DIR]

--base-url defaults to the public raw URL of malibu-apple; the file fetched is
<base-url>/<commit>/phase3-binary/Package.resolved. --api-url defaults to the
GitHub API URL of malibu-apple. GITHUB_TOKEN, when set, authenticates the API
call. Tests pass file:// URLs.
"""

from __future__ import annotations

import argparse
import json
import os
import pathlib
import re
import sys
import urllib.error
import urllib.parse
import urllib.request

ROOT = pathlib.Path(__file__).resolve().parents[1]
DEFAULT_PINS_DIR = ROOT / "catalog" / "autotune" / "bound-release-package-resolved"
DEFAULT_BASE_URL = "https://raw.githubusercontent.com/MalibuAI/malibu-apple"
DEFAULT_API_URL = "https://api.github.com/repos/MalibuAI/malibu-apple"
MAIN_BRANCH = "main"
# compare/main...<commit>: "behind" (main has commits the pin lacks, none the
# other way) or "identical" means the commit is on main.
ON_MAIN_STATUSES = ("behind", "identical")
SOURCE_PATH = "phase3-binary/Package.resolved"
MAX_BYTES = 1 << 20
MAX_API_BYTES = 16 << 20
TIMEOUT_SECONDS = 30


AUTH_HOST = "api.github.com"


class _StripAuthOnRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, req, fp, code, msg, headers, newurl):
        redirected = super().redirect_request(req, fp, code, msg, headers, newurl)
        if redirected is not None:
            redirected.remove_header("Authorization")
            redirected.unredirected_hdrs.pop("Authorization", None)
        return redirected


_OPENER = urllib.request.build_opener(_StripAuthOnRedirect())


def _allows_auth(url: str) -> bool:
    parsed = urllib.parse.urlparse(url)
    return parsed.scheme == "https" and parsed.hostname == AUTH_HOST


def fetch(url: str, headers: dict[str, str] | None = None, limit: int = MAX_BYTES) -> bytes:
    req_headers = {"User-Agent": "bound-release-pin-check", **(headers or {})}
    if not _allows_auth(url):
        req_headers.pop("Authorization", None)
    request = urllib.request.Request(url, headers=req_headers)
    with _OPENER.open(request, timeout=TIMEOUT_SECONDS) as response:
        status = getattr(response, "status", None)
        if status not in (None, 200):
            raise OSError(f"HTTP {status}")
        body = response.read(limit + 1)
    if len(body) > limit:
        raise OSError(f"response larger than {limit} bytes")
    return body


def compare_url(api_url: str, commit: str) -> str:
    base = api_url.rstrip("/")
    if base.startswith("file:"):
        # Test fixtures: <api>/compare/<main>...<commit>.json
        return f"{base}/compare/{MAIN_BRANCH}...{commit}.json"
    return f"{base}/compare/{MAIN_BRANCH}...{commit}?per_page=1"


def on_main_problem(api_url: str, commit: str, token: str | None) -> str | None:
    """None when the commit is on main; otherwise the reason it is not proven."""
    headers = {"Accept": "application/vnd.github+json"}
    if token:
        headers["Authorization"] = f"Bearer {token}"
    url = compare_url(api_url, commit)
    try:
        body = json.loads(fetch(url, headers, MAX_API_BYTES))
    except (OSError, urllib.error.URLError, ValueError) as error:
        return f"cannot prove {commit} is on {MAIN_BRANCH}: {url}: {error}"
    status = body.get("status") if isinstance(body, dict) else None
    if status not in ON_MAIN_STATUSES:
        return f"{commit} is not on {MAIN_BRANCH} (compare status {status!r})"
    return None


def check(pins_dir: pathlib.Path, base_url: str, api_url: str = DEFAULT_API_URL, token: str | None = None) -> list[str]:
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
        problem = on_main_problem(api_url, commit, token)
        if problem is not None:
            problems.append(f"{name}: {problem}")
            continue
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
    parser.add_argument("--api-url", default=DEFAULT_API_URL)
    parser.add_argument("--pins-dir", type=pathlib.Path, default=DEFAULT_PINS_DIR)
    args = parser.parse_args(argv)
    problems = check(args.pins_dir, args.base_url, args.api_url, os.environ.get("GITHUB_TOKEN") or None)
    for problem in problems:
        print(f"check-bound-release-pins: FAIL {problem}", file=sys.stderr)
    if problems:
        return 1
    count = len(list(args.pins_dir.iterdir()))
    print(f"check-bound-release-pins: ok: {count} pinned cop{'y' if count == 1 else 'ies'} byte-equal to {SOURCE_PATH} and on {MAIN_BRANCH}")
    return 0


if __name__ == "__main__":
    sys.exit(main())
