#!/usr/bin/env python3
"""scripts/check-bound-release-pins.py against a local file:// fake of the
provider repository: the comparison logic, without network."""

from __future__ import annotations

import contextlib
import importlib.util
import io
import json
import os
import pathlib
import tempfile
import unittest
from unittest import mock

REPO = pathlib.Path(__file__).resolve().parents[2]
SCRIPT = REPO / "scripts" / "check-bound-release-pins.py"

_spec = importlib.util.spec_from_file_location("check_bound_release_pins_test", SCRIPT)
assert _spec is not None and _spec.loader is not None
pins = importlib.util.module_from_spec(_spec)
_spec.loader.exec_module(pins)

A = "a" * 40
B = "b" * 40
BODY = b'{\n  "pins" : [ ],\n  "version" : 3\n}\n'


class CheckBoundReleasePinsTest(unittest.TestCase):
    def setUp(self) -> None:
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.root = pathlib.Path(tmp.name)
        self.upstream = self.root / "upstream"
        self.pins_dir = self.root / "pins"
        self.pins_dir.mkdir()
        self.base_url = self.upstream.as_uri()
        self.api = self.root / "api"
        (self.api / "compare").mkdir(parents=True)
        self.api_url = self.api.as_uri()

    def compare(self, commit: str, status: str | None) -> None:
        path = self.api / "compare" / f"main...{commit}.json"
        if status is None:
            path.unlink(missing_ok=True)
        else:
            path.write_text(json.dumps({"status": status, "ahead_by": 0, "behind_by": 3}))

    def publish(self, commit: str, body: bytes, status: str | None = "behind") -> None:
        path = self.upstream / commit / "phase3-binary" / "Package.resolved"
        path.parent.mkdir(parents=True)
        path.write_bytes(body)
        self.compare(commit, status)

    def pin(self, name: str, body: bytes) -> pathlib.Path:
        path = self.pins_dir / name
        path.write_bytes(body)
        return path

    def run_main(self) -> tuple[int, str]:
        err = io.StringIO()
        with contextlib.redirect_stderr(err), contextlib.redirect_stdout(io.StringIO()):
            rc = pins.main(["--base-url", self.base_url, "--api-url", self.api_url, "--pins-dir", str(self.pins_dir)])
        return rc, err.getvalue()

    def test_byte_equal_copies_pass(self) -> None:
        self.publish(A, BODY)
        self.publish(B, BODY + b" ")
        self.pin(f"{A}.json", BODY)
        self.pin(f"{B}.json", BODY + b" ")
        self.assertEqual(pins.check(self.pins_dir, self.base_url, self.api_url), [])
        self.assertEqual(self.run_main()[0], 0)

    def test_any_byte_difference_fails(self) -> None:
        self.publish(A, BODY)
        self.pin(f"{A}.json", BODY.rstrip(b"\n"))
        rc, err = self.run_main()
        self.assertEqual(rc, 1)
        self.assertIn(f"{A}.json: differs", err)

    def test_download_failure_fails(self) -> None:
        self.compare(A, "behind")
        self.pin(f"{A}.json", BODY)
        rc, err = self.run_main()
        self.assertEqual(rc, 1)
        self.assertIn("cannot download", err)

    def test_one_bad_copy_fails_the_whole_check(self) -> None:
        self.publish(A, BODY)
        self.publish(B, BODY)
        self.pin(f"{A}.json", BODY)
        self.pin(f"{B}.json", b"{}")
        problems = pins.check(self.pins_dir, self.base_url, self.api_url)
        self.assertEqual(len(problems), 1)
        self.assertIn(B, problems[0])

    def test_malformed_names_fail(self) -> None:
        self.pin("ABC.json", BODY)
        self.pin(f"{A}.txt", BODY)
        self.assertEqual(len(pins.check(self.pins_dir, self.base_url, self.api_url)), 2)

    def test_symlinked_copy_fails(self) -> None:
        self.publish(A, BODY)
        target = self.root / "elsewhere.json"
        target.write_bytes(BODY)
        os.symlink(target, self.pins_dir / f"{A}.json")
        problems = pins.check(self.pins_dir, self.base_url, self.api_url)
        self.assertEqual(len(problems), 1)
        self.assertIn("not a regular file", problems[0])

    def test_empty_or_missing_directory_fails(self) -> None:
        self.assertTrue(pins.check(self.pins_dir, self.base_url, self.api_url))
        self.assertTrue(pins.check(self.root / "absent", self.base_url, self.api_url))

    def test_oversized_response_fails(self) -> None:
        big = b"x" * (pins.MAX_BYTES + 1)
        self.publish(A, big)
        self.pin(f"{A}.json", big)
        problems = pins.check(self.pins_dir, self.base_url, self.api_url)
        self.assertEqual(len(problems), 1)
        self.assertIn("larger than", problems[0])

    def test_identical_to_main_passes(self) -> None:
        self.publish(A, BODY, status="identical")
        self.pin(f"{A}.json", BODY)
        self.assertEqual(pins.check(self.pins_dir, self.base_url, self.api_url), [])

    def test_a_commit_off_main_fails_even_when_bytes_match(self) -> None:
        for status in ("diverged", "ahead", None, "weird"):
            with self.subTest(status=status):
                self.publish(A, BODY, status="behind")
                self.compare(A, status)
                self.pin(f"{A}.json", BODY)
                problems = pins.check(self.pins_dir, self.base_url, self.api_url)
                self.assertEqual(len(problems), 1, problems)
                self.assertRegex(problems[0], "not on main|cannot prove")
                (self.upstream / A).rename(self.root / f"gone-{status}")

    def test_malformed_compare_answer_fails(self) -> None:
        self.publish(A, BODY)
        (self.api / "compare" / f"main...{A}.json").write_text("not json")
        self.pin(f"{A}.json", BODY)
        self.assertIn("cannot prove", pins.check(self.pins_dir, self.base_url, self.api_url)[0])

    def test_the_api_call_names_main_and_carries_the_token(self) -> None:
        seen = []
        def fake_fetch(url, headers=None, limit=pins.MAX_BYTES):
            seen.append((url, dict(headers or {})))
            if "/compare/" in url:
                return json.dumps({"status": "behind"}).encode()
            return BODY
        self.pin(f"{A}.json", BODY)
        with mock.patch.object(pins, "fetch", side_effect=fake_fetch):
            self.assertEqual(pins.check(self.pins_dir, pins.DEFAULT_BASE_URL, pins.DEFAULT_API_URL, "tok"), [])
        api_url, api_headers = seen[0]
        self.assertEqual(api_url, f"{pins.DEFAULT_API_URL}/compare/main...{A}?per_page=1")
        self.assertEqual(api_headers.get("Authorization"), "Bearer tok")
        self.assertEqual(seen[1][0], f"{pins.DEFAULT_BASE_URL}/{A}/phase3-binary/Package.resolved")

    def test_default_source_is_the_public_provider_repository(self) -> None:
        self.assertEqual(pins.DEFAULT_BASE_URL, "https://raw.githubusercontent.com/MalibuAI/malibu-apple")
        self.assertEqual(pins.DEFAULT_PINS_DIR, REPO / "catalog" / "autotune" / "bound-release-package-resolved")

    def test_fetch_sends_auth_only_to_api_github_com(self) -> None:
        self.assertTrue(pins._allows_auth("https://api.github.com/repos/MalibuAI/malibu-apple/compare/main...abc"))
        self.assertFalse(pins._allows_auth("http://api.github.com/repos/MalibuAI/malibu-apple/compare/main...abc"))
        self.assertFalse(pins._allows_auth("https://evil.example/compare/main...abc"))
        self.assertFalse(pins._allows_auth("https://raw.githubusercontent.com/MalibuAI/malibu-apple/abc/f"))

    def test_redirect_strips_authorization(self) -> None:
        import urllib.request
        handler = pins._StripAuthOnRedirect()
        req = urllib.request.Request(
            "https://api.github.com/repos/MalibuAI/malibu-apple/compare/main...abc",
            headers={"Authorization": "Bearer secret-tok", "Accept": "application/vnd.github+json"},
        )
        redir = handler.redirect_request(req, None, 302, "Found", {}, "https://other.example/target")
        self.assertIsNotNone(redir)
        self.assertIsNone(redir.get_header("Authorization"))
        self.assertNotIn("Authorization", redir.unredirected_hdrs)


if __name__ == "__main__":
    unittest.main()
