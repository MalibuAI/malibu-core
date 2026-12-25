"""Tests for deploy/tee/image_inputs.py (content-derived image identity)."""

from __future__ import annotations

import io
import os
import re
import shlex
import subprocess
import sys
import unittest
from contextlib import redirect_stderr, redirect_stdout
from pathlib import Path
from tempfile import TemporaryDirectory
from unittest import mock

ROOT = Path(__file__).resolve().parents[2]
sys.path.insert(0, str(ROOT / "deploy" / "tee"))

import image_inputs as ii  # noqa: E402

GATEWAY = "sha256:" + "1" * 64
TEE_ROUTER = "sha256:" + "2" * 64
PROOF = "3" * 64
INPUTS = "4" * 64


def git(repo: Path, *args: str, date: str = "2001-01-01T00:00:00Z") -> str:
    env = {
        "PATH": os.environ["PATH"],
        "HOME": str(repo),
        "GIT_CONFIG_NOSYSTEM": "1",
        "GIT_AUTHOR_NAME": "t",
        "GIT_AUTHOR_EMAIL": "t@example.invalid",
        "GIT_COMMITTER_NAME": "t",
        "GIT_COMMITTER_EMAIL": "t@example.invalid",
        "GIT_AUTHOR_DATE": date,
        "GIT_COMMITTER_DATE": date,
    }
    return subprocess.run(["git", *args], cwd=repo, env=env, check=True, capture_output=True, text=True).stdout.strip()


def make_repo(root: Path, extra: dict[str, str] | None = None) -> Path:
    root.mkdir()
    git(root, "init", "-q")
    for path in ii.IMAGE_INPUTS:
        target = root / path / "main.go" if "." not in Path(path).name else root / path
        target.parent.mkdir(parents=True, exist_ok=True)
        target.write_text(f"content of {path}\n")
    # The source commit's own input list is read from here (ast, never executed).
    (root / "deploy/tee/image_inputs.py").write_text(f"# content of deploy/tee/image_inputs.py\nIMAGE_INPUTS = {ii.IMAGE_INPUTS!r}\n")
    (root / "README.md").write_text("not an input\n")
    for path, text in (extra or {}).items():
        (root / path).parent.mkdir(parents=True, exist_ok=True)
        (root / path).write_text(text)
    git(root, "add", "-A")
    return root


SOURCE = "c" * 40


def pinned_compose(source: str = SOURCE, inputs: str = INPUTS, gateway: str = GATEWAY,
                   tee_router: str = TEE_ROUTER, proof: str = PROOF) -> str:
    return ii.pin_block(source, inputs, gateway, tee_router, proof)


class InputsIdTest(unittest.TestCase):
    def test_simulated_squash_keeps_the_id(self) -> None:
        with TemporaryDirectory() as tmp:
            # Branch history: two commits, inputs end in the same state.
            a = make_repo(Path(tmp) / "branch")
            git(a, "commit", "-q", "-m", "first", date="2001-01-01T00:00:00Z")
            (a / "README.md").write_text("docs only\n")
            git(a, "commit", "-qam", "second", date="2002-02-02T00:00:00Z")
            # Squash-merged on main: one commit, other message, time and parent.
            b = make_repo(Path(tmp) / "main", {"README.md": "docs only\n"})
            git(b, "commit", "-q", "-m", "squash", date="2030-03-03T00:00:00Z")
            self.assertNotEqual(git(a, "rev-parse", "HEAD"), git(b, "rev-parse", "HEAD"))
            self.assertEqual(ii.inputs_id(a), ii.inputs_id(b))
            # Rebuilding the earlier commit of the branch also gives the same id
            # (README is not an input).
            self.assertEqual(ii.inputs_id(a, "HEAD~1"), ii.inputs_id(a))

    def test_input_content_changes_the_id(self) -> None:
        with TemporaryDirectory() as tmp:
            a = make_repo(Path(tmp) / "a")
            git(a, "commit", "-q", "-m", "a")
            before = ii.inputs_id(a)
            (a / "deploy/tee/build-images.sh").write_text("changed\n")
            git(a, "commit", "-qam", "b")
            self.assertNotEqual(ii.inputs_id(a), before)
            (a / "gateway/new.go").write_text("new file\n")
            git(a, "add", "-A")
            git(a, "commit", "-qm", "c")
            self.assertNotEqual(ii.inputs_id(a, "HEAD"), ii.inputs_id(a, "HEAD~1"))

    def test_missing_input_fails(self) -> None:
        with TemporaryDirectory() as tmp:
            a = make_repo(Path(tmp) / "a")
            git(a, "rm", "-qf", "deploy/tee/buildkit-image.txt")
            git(a, "commit", "-q", "-m", "a")
            with self.assertRaises(SystemExit):
                ii.inputs_id(a)

    def test_export_writes_exactly_the_hashed_blobs(self) -> None:
        with TemporaryDirectory() as tmp:
            a = make_repo(Path(tmp) / "a")
            (a / "gateway/run.sh").write_text("#!/bin/sh\n")
            (a / "gateway/run.sh").chmod(0o755)
            (a / "gateway/crlf.txt").write_bytes(b"x\r\n")
            # A filter that would rewrite the checkout must not affect the export.
            (a / ".gitattributes").write_text("*.txt eol=lf\n*.go export-ignore\n")
            (a / "gateway/ignored.local").write_text("not committed\n")
            git(a, "add", "gateway/run.sh", "gateway/crlf.txt", ".gitattributes")
            git(a, "commit", "-q", "-m", "a")
            dest = Path(tmp) / "ctx"
            count = ii.export(a, dest)
            files = sorted(str(p.relative_to(dest)) for p in dest.rglob("*") if p.is_file())
            listed = sorted(line.split(b"\t", 1)[1].decode() for line in ii.ls_tree(a).split(b"\0") if line)
            self.assertEqual(files, listed)
            self.assertEqual(count, len(listed))
            for rel in listed:
                blob = subprocess.run(["git", "cat-file", "blob", f"HEAD:{rel}"], cwd=a, check=True,
                                      capture_output=True).stdout
                self.assertEqual((dest / rel).read_bytes(), blob, rel)
            # Working-tree edits and checkout-side attributes never reach the context.
            (a / ".gitattributes").write_text("*.txt eol=crlf\n")
            (a / "gateway/crlf.txt").write_bytes(b"tampered\r\n")
            ii.export(a, Path(tmp) / "ctx2")
            self.assertEqual((Path(tmp) / "ctx2/gateway/crlf.txt").read_bytes(), b"x\n")
            self.assertTrue((dest / "gateway/main.go").exists())
            self.assertFalse((dest / "gateway/ignored.local").exists())
            self.assertEqual((dest / "gateway/run.sh").stat().st_mode & 0o777, 0o755)
            self.assertEqual((dest / "gateway/main.go").stat().st_mode & 0o777, 0o644)
            with self.assertRaises(FileExistsError):
                ii.export(a, dest)

    def test_symlink_input_rejected(self) -> None:
        with TemporaryDirectory() as tmp:
            a = make_repo(Path(tmp) / "a")
            os.symlink("/etc/passwd", a / "gateway/link")
            git(a, "add", "-A")
            git(a, "commit", "-q", "-m", "a")
            with self.assertRaises(SystemExit) as ctx:
                ii.inputs_id(a)
            self.assertIn("only regular files", str(ctx.exception))

    def test_source_date_epoch_is_a_constant(self) -> None:
        self.assertEqual(ii.SOURCE_DATE_EPOCH, 315532800)

    def test_buildkit_file_is_pinned(self) -> None:
        self.assertRegex(ii.buildkit_image(), ii.BUILDKIT_RE)
        for path in ("deploy/tee/buildkit-image.txt", "deploy/tee/build-images.sh", "deploy/tee/image_inputs.py"):
            self.assertIn(path, ii.IMAGE_INPUTS)


class CompareTest(unittest.TestCase):
    VALUES = (SOURCE, INPUTS, GATEWAY, TEE_ROUTER, PROOF)

    def test_unpinned_is_not_compared(self) -> None:
        self.assertEqual(ii.compare("x-malibu-pin-state: unpinned\n", *self.VALUES), [])

    def test_pinned_match(self) -> None:
        self.assertEqual(ii.compare(pinned_compose(), *self.VALUES), [])

    def test_pinned_mismatches(self) -> None:
        cases = {
            "image-source-commit": pinned_compose(source="d" * 40),
            "image-inputs-id": pinned_compose(inputs="5" * 64),
            "gateway": pinned_compose(gateway="sha256:" + "6" * 64),
            "tee-router": pinned_compose(tee_router="sha256:" + "7" * 64),
            "proof": pinned_compose(proof="8" * 64),
        }
        for field, compose in cases.items():
            with self.subTest(field):
                bad = ii.compare(compose, *self.VALUES)
                self.assertEqual(len(bad), 1)
                self.assertTrue(bad[0].startswith(field + ":"))

    def test_pin_block_matches_compose_layout(self) -> None:
        compose = (ROOT / "deploy/tee/docker-compose.staging.yaml").read_text()
        pins = ii.read_pins(compose)
        values = tuple(pins[k][0] for k in ("image-source-commit", "image-inputs-id", "gateway", "tee-router", "proof"))
        block = ii.pin_block(*values)
        for line in block.splitlines()[1:]:
            self.assertIn(line + "\n", compose)
        self.assertIn(f"    # image-source-commit: {values[0]}\n    # image-inputs-id: {values[1]}\n    image: &gateway_image ghcr.io/malibuai/malibu-core-gateway@", compose)
        # db-import runs the same image through the alias, so there is one gateway pin.
        self.assertEqual(len(pins["gateway"]), 1)
        self.assertIn("    image: *gateway_image\n", compose)

    def test_read_pins_accepts_the_unanchored_gateway_line(self) -> None:
        # Compose files of earlier reviewed commits carry no `&gateway_image` anchor.
        old = pinned_compose().replace("image: &gateway_image ghcr.io", "image: ghcr.io")
        self.assertNotEqual(old, pinned_compose())
        self.assertEqual(ii.read_pins(old)["gateway"], [GATEWAY])
        self.assertEqual(ii.compare(old, *self.VALUES), [])


FAKE_BUILD = """#!/usr/bin/env bash
# Test stand-in for build-images.sh: records which tooling ran and writes a build state.
set -eu
cd "$(dirname "$0")/../.."
mkdir -p "$OUT_DIR"
python3 - "$OUT_DIR" "$(git rev-parse HEAD)" "$(python3 deploy/tee/image_inputs.py id)" <<'PY'
import json, sys
out, source, inputs = sys.argv[1:]
json.dump({"source": source, "inputs_id": inputs, "gateway": "sha256:" + "1" * 64,
           "tee_router": "sha256:" + "2" * 64, "proof": "3" * 64, "bin_sha": "4" * 64,
           "extractor": "TOOLING"}, open(out + "/build-state.json", "w"))
PY
"""
REAL_II = (ROOT / "deploy/tee/image_inputs.py").read_text()


def tooling_repo(root: Path) -> Path:
    """A repo whose deploy/tee holds a working image_inputs.py and a fake build-images.sh."""
    return make_repo(root, {
        "deploy/tee/image_inputs.py": REAL_II,
        "deploy/tee/build-images.sh": FAKE_BUILD.replace("TOOLING", "source-tooling"),
    })


class PinSourceTest(unittest.TestCase):
    """Pins name a reviewed (first-parent main) source commit and stay valid while main moves."""

    def test_pins_from_an_older_commit_stay_valid(self) -> None:
        with TemporaryDirectory() as tmp:
            a = make_repo(Path(tmp) / "a")
            git(a, "commit", "-q", "-m", "pinned build")
            old = git(a, "rev-parse", "HEAD")
            old_id = ii.inputs_id(a, old)
            (a / "gateway/main.go").write_text("newer gateway\n")
            git(a, "commit", "-qam", "gateway change")
            (a / "README.md").write_text("docs\n")
            git(a, "commit", "-qam", "docs")
            self.assertNotEqual(ii.inputs_id(a, "HEAD"), old_id)
            self.assertEqual(ii.pin_source(a, pinned_compose(source=old, inputs=old_id), "HEAD"), old)

    def test_pin_with_wrong_inputs_id_fails(self) -> None:
        with TemporaryDirectory() as tmp:
            a = make_repo(Path(tmp) / "a")
            git(a, "commit", "-q", "-m", "a")
            head = git(a, "rev-parse", "HEAD")
            with self.assertRaises(SystemExit) as ctx:
                ii.pin_source(a, pinned_compose(source=head, inputs="9" * 64), "HEAD")
            self.assertIn("the pins do not describe that commit", str(ctx.exception))

    def test_pin_source_must_exist_and_agree(self) -> None:
        with TemporaryDirectory() as tmp:
            a = make_repo(Path(tmp) / "a")
            git(a, "commit", "-q", "-m", "a")
            with self.assertRaises(SystemExit) as ctx:
                ii.pin_source(a, pinned_compose(source="1" * 40), "HEAD")
            self.assertIn("is not a commit", str(ctx.exception))
            two = pinned_compose().replace("image-source-commit: " + SOURCE, "image-source-commit: " + "2" * 40, 1)
            with self.assertRaises(SystemExit):
                ii.pin_source(a, two, "HEAD")
            self.assertIsNone(ii.pin_source(a, "x-malibu-pin-state: unpinned\n", "HEAD"))

    def history(self, tmp: str) -> dict[str, str]:
        """main: base -> (PR squash) -> merge of a side branch. Returns named commits."""
        a = make_repo(Path(tmp) / "a")
        git(a, "checkout", "-qb", "main")
        git(a, "commit", "-q", "-m", "base")
        c = {"repo": str(a), "base": git(a, "rev-parse", "HEAD")}
        git(a, "checkout", "-qb", "pr")
        (a / "gateway/main.go").write_text("pr step 1\n")
        git(a, "commit", "-qam", "pr intermediate")
        c["pr_intermediate"] = git(a, "rev-parse", "HEAD")
        (a / "gateway/main.go").write_text("pr final\n")
        git(a, "commit", "-qam", "pr final")
        git(a, "checkout", "-q", "main")
        git(a, "merge", "-q", "--squash", "pr")
        git(a, "commit", "-qm", "squash of pr")
        c["squash"] = git(a, "rev-parse", "HEAD")
        git(a, "checkout", "-qb", "side")
        (a / "ehbp/main.go").write_text("side\n")
        git(a, "commit", "-qam", "side")
        c["side"] = git(a, "rev-parse", "HEAD")
        git(a, "checkout", "-q", "main")
        (a / "README.md").write_text("main\n")
        git(a, "commit", "-qam", "main work")
        git(a, "merge", "-q", "--no-ff", "--no-edit", "side")
        c["merge"] = git(a, "rev-parse", "HEAD")
        git(a, "checkout", "-qb", "unmerged", c["base"])
        (a / "ss58/main.go").write_text("never merged\n")
        git(a, "commit", "-qam", "unmerged")
        c["unmerged"] = git(a, "rev-parse", "HEAD")
        git(a, "checkout", "-q", "main")
        return c

    def test_source_must_be_on_the_first_parent_chain(self) -> None:
        with TemporaryDirectory() as tmp:
            c = self.history(tmp)
            a = Path(c["repo"])
            for name in ("base", "squash", "merge"):
                with self.subTest(name):
                    compose = pinned_compose(source=c[name], inputs=ii.inputs_id(a, c[name]))
                    self.assertEqual(ii.pin_source(a, compose, "main"), c[name])
            for name in ("pr_intermediate", "side", "unmerged"):
                with self.subTest(name):
                    compose = pinned_compose(source=c[name], inputs=ii.inputs_id(a, c[name]))
                    with self.assertRaises(SystemExit) as ctx:
                        ii.pin_source(a, compose, "main")
                    self.assertIn("not on the first-parent chain of main", str(ctx.exception))
            # The side commit is reachable from main (an ancestor), yet refused.
            self.assertEqual(subprocess.run(["git", "merge-base", "--is-ancestor", c["side"], "main"],
                                            cwd=a).returncode, 0)

    def test_repin_to_an_older_source_is_flagged(self) -> None:
        with TemporaryDirectory() as tmp:
            c = self.history(tmp)
            a = Path(c["repo"])
            previous = pinned_compose(source=c["merge"])
            self.assertIn("ANCESTOR", ii.older_repin(a, previous, c["squash"]) or "")
            self.assertIsNone(ii.older_repin(a, pinned_compose(source=c["base"]), c["squash"]))
            self.assertIsNone(ii.older_repin(a, previous, c["merge"]))
            self.assertIsNone(ii.older_repin(a, None, c["squash"]))
            self.assertIsNone(ii.older_repin(a, "x-malibu-pin-state: unpinned\n", c["squash"]))


class SourceInputListTest(unittest.TestCase):
    def test_head_adding_an_input_path_keeps_existing_pins_valid(self) -> None:
        with TemporaryDirectory() as tmp:
            a = make_repo(Path(tmp) / "a")
            git(a, "commit", "-q", "-m", "pinned source")
            source = git(a, "rev-parse", "HEAD")
            pinned_id = ii.inputs_id(a, source)
            # main later adds an input path (and the list that names it).
            (a / "newlib").mkdir()
            (a / "newlib/x.go").write_text("x\n")
            (a / "deploy/tee/image_inputs.py").write_text(f"IMAGE_INPUTS = {(*ii.IMAGE_INPUTS, 'newlib')!r}\n")
            git(a, "add", "-A")
            git(a, "commit", "-qm", "add input")
            self.assertEqual(ii.inputs_at(a, "HEAD")[-1], "newlib")
            self.assertEqual(ii.inputs_at(a, source), ii.IMAGE_INPUTS)
            with mock.patch.object(ii, "IMAGE_INPUTS", (*ii.IMAGE_INPUTS, "newlib")):
                self.assertEqual(ii.pin_source(a, pinned_compose(source=source, inputs=pinned_id), "HEAD"), source)

    def test_input_list_is_parsed_not_executed(self) -> None:
        with TemporaryDirectory() as tmp:
            a = make_repo(Path(tmp) / "a")
            marker = Path(tmp) / "ran"
            (a / "deploy/tee/image_inputs.py").write_text(
                f"open({str(marker)!r}, 'w').write('x')\nIMAGE_INPUTS = tuple(['gateway'])\n")
            git(a, "commit", "-qam", "computed list")
            with self.assertRaises(SystemExit) as ctx:
                ii.inputs_at(a, "HEAD")
            self.assertIn("no literal IMAGE_INPUTS", str(ctx.exception))
            self.assertFalse(marker.exists())

    def test_submodule_inside_an_input_path_is_rejected(self) -> None:
        with TemporaryDirectory() as tmp:
            a = make_repo(Path(tmp) / "a")
            git(a, "commit", "-q", "-m", "a")
            git(a, "update-index", "--add", "--cacheinfo", f"160000,{git(a, 'rev-parse', 'HEAD')},gateway/vendored")
            git(a, "commit", "-qm", "submodule")
            with self.assertRaises(SystemExit) as ctx:
                ii.inputs_id(a)
            self.assertIn("only regular files are allowed", str(ctx.exception))


class BlobAtTest(unittest.TestCase):
    def test_regular_files_only(self) -> None:
        with TemporaryDirectory() as tmp:
            a = make_repo(Path(tmp) / "a", {"deploy/tee/c.yaml": "c\n"})
            (a / "deploy/tee/link.yaml").symlink_to("c.yaml")
            git(a, "add", "-A")
            git(a, "commit", "-qm", "a")
            self.assertEqual(ii.blob_at(a, "HEAD", "deploy/tee/c.yaml"), b"c\n")
            for path, expect in (("deploy/tee/link.yaml", "must be a regular file"), ("deploy/tee", "must be a regular file"),
                                 ("deploy/tee/missing", "not found")):
                with self.subTest(path), self.assertRaises(SystemExit) as ctx:
                    ii.blob_at(a, "HEAD", path)
                self.assertIn(expect, str(ctx.exception))

    def test_show_cli(self) -> None:
        r = subprocess.run([sys.executable, str(ROOT / "deploy/tee/image_inputs.py"), "show", "--rev", "HEAD",
                            "--path", "deploy/tee/phala.toml"], cwd=ROOT, capture_output=True, check=False)
        self.assertEqual(r.returncode, 0)
        self.assertEqual(r.stdout, subprocess.run(["git", "show", "HEAD:deploy/tee/phala.toml"], cwd=ROOT,
                                                  capture_output=True, check=True).stdout)

    def test_patterns_reject_trailing_newline(self) -> None:
        for pattern, good in ((ii.HEX40, "a" * 40), (ii.HEX64, "a" * 64), (ii.DIGEST, GATEWAY)):
            self.assertTrue(pattern.match(good))
            self.assertFalse(pattern.match(good + "\n"))
        self.assertFalse(ii.STATE_FIELDS["extractor"].match("nm\n"))


class CheckPublicTest(unittest.TestCase):
    IMAGES = [("malibuai/malibu-core-gateway", GATEWAY)]

    @staticmethod
    def fetch(token_status: int = 200, manifest_status: int = 200):
        seen = []

        def fetch(req):
            seen.append(req)
            if "/token?" in req.full_url:
                return token_status, b'{"token": "anon"}' if token_status == 200 else b""
            return manifest_status, b""
        fetch.seen = seen  # type: ignore[attr-defined]
        return fetch

    def test_public_ok(self) -> None:
        f = self.fetch()
        self.assertEqual(ii.check_public(self.IMAGES, f), [])
        manifest = f.seen[1]
        self.assertEqual(manifest.get_method(), "HEAD")
        self.assertEqual(manifest.full_url, f"https://ghcr.io/v2/malibuai/malibu-core-gateway/manifests/{GATEWAY}")
        self.assertEqual(manifest.get_header("Authorization"), "Bearer anon")

    def test_private_or_missing_fails(self) -> None:
        self.assertIn("no anonymous pull token", ii.check_public(self.IMAGES, self.fetch(token_status=401))[0])
        self.assertIn("anonymous pull failed (HTTP 404)", ii.check_public(self.IMAGES, self.fetch(manifest_status=404))[0])
        self.assertIn("malformed", ii.check_public([("Bad Name", GATEWAY)], self.fetch())[0])

    def test_pinned_images(self) -> None:
        self.assertEqual(ii.pinned_images(pinned_compose()), [("malibuai/malibu-core-gateway", GATEWAY),
                                                              ("malibuai/malibu-core-tee-router", TEE_ROUTER)])

    def test_pinned_images_of_an_attested_prod_file(self) -> None:
        compose = pinned_compose()
        tr_line = next(line for line in compose.splitlines() if "malibu-core-tee-router@" in line)
        attested = "    image: ghcr.io/malibuai/malibu-core-tee-router-attested@sha256:" + "5" * 64
        text = compose.replace(tr_line, attested)
        self.assertEqual(ii.pinned_images(text), [("malibuai/malibu-core-gateway", GATEWAY)])
        with self.assertRaises(SystemExit):
            ii.pinned_images(compose + attested + "\n")

    def test_pinned_images_requires_exactly_one_digest_each(self) -> None:
        compose = pinned_compose()
        gw_line = next(line for line in compose.splitlines() if "malibu-core-gateway@" in line)
        tr_line = next(line for line in compose.splitlines() if "malibu-core-tee-router@" in line)
        cases = {
            "second gateway": compose + gw_line.replace("&gateway_image ", "") + "\n",
            "second tee-router": compose + tr_line + "\n",
            "no gateway": compose.replace(gw_line + "\n", ""),
            "no tee-router": compose.replace(tr_line + "\n", ""),
        }
        for name, text in cases.items():
            with self.subTest(name):
                self.assertNotEqual(text, compose)
                with self.assertRaises(SystemExit) as ctx:
                    ii.pinned_images(text)
                self.assertIn("exactly one pinned", str(ctx.exception))


class PinsReproductionTest(unittest.TestCase):
    """`pins` rebuilds the source commit with the SOURCE's own build tooling."""

    def setUp(self) -> None:
        self.tmp = TemporaryDirectory()
        self.a = tooling_repo(Path(self.tmp.name) / "a")
        git(self.a, "commit", "-q", "-m", "pinned source")
        self.source = git(self.a, "rev-parse", "HEAD")
        self.inputs = ii.inputs_id(self.a, self.source)
        # HEAD later changes the build tooling (both build-images.sh and image_inputs.py).
        (self.a / "deploy/tee/build-images.sh").write_text(FAKE_BUILD.replace("TOOLING", "head-tooling")
                                                           .replace('"1" * 64', '"9" * 64'))
        (self.a / "deploy/tee/image_inputs.py").write_text(REAL_II + "\n# later change\n")
        git(self.a, "commit", "-qam", "change build tooling")

    def tearDown(self) -> None:
        self.tmp.cleanup()

    def compose(self, **kw: str) -> str:
        values = {"source": self.source, "inputs": self.inputs, "gateway": "sha256:" + "1" * 64,
                  "tee_router": "sha256:" + "2" * 64, "proof": "3" * 64}
        values.update(kw)
        return pinned_compose(**values)

    def test_later_tooling_change_does_not_break_a_valid_pin(self) -> None:
        out = Path(self.tmp.name) / "out"
        rc, report = ii.pins(self.a, self.compose(), "HEAD", out)
        self.assertEqual(rc, 0, report)
        state = (out / "source-build/build-state.json").read_text()
        self.assertIn("source-tooling", state)  # the source's own build-images.sh ran
        tree = out / "source-tree/deploy/tee"
        self.assertNotIn("later change", (tree / "image_inputs.py").read_text())
        self.assertNotIn("head-tooling", (tree / "build-images.sh").read_text())

    def test_mismatch_and_unreviewed_source_fail(self) -> None:
        rc, report = ii.pins(self.a, self.compose(gateway="sha256:" + "8" * 64), "HEAD", Path(self.tmp.name) / "o1")
        self.assertEqual(rc, 1)
        self.assertTrue(any(line.startswith("pin mismatch: gateway") for line in report), report)
        main = git(self.a, "rev-parse", "--abbrev-ref", "HEAD")
        git(self.a, "checkout", "-qb", "feature", self.source)
        (self.a / "gateway/main.go").write_text("unreviewed\n")
        git(self.a, "commit", "-qam", "unreviewed")
        feature = git(self.a, "rev-parse", "HEAD")
        compose = self.compose(source=feature, inputs=ii.inputs_id(self.a, feature))
        with self.assertRaises(SystemExit):
            ii.pins(self.a, compose, main, Path(self.tmp.name) / "o2")

    def test_unpinned_is_a_no_op(self) -> None:
        rc, report = ii.pins(self.a, "x-malibu-pin-state: unpinned\n", "HEAD", Path(self.tmp.name) / "o3")
        self.assertEqual((rc, report), (0, ["pins: compose file is unpinned; nothing to compare"]))


class ChangesTest(unittest.TestCase):
    def repo(self, tmp: str) -> tuple[Path, str]:
        a = make_repo(Path(tmp) / "a", {ii.COMPOSE_PATH: "x-malibu-pin-state: unpinned\n"})
        git(a, "commit", "-q", "-m", "base")
        return a, git(a, "rev-parse", "HEAD")

    def test_changes_relative_to_merge_base(self) -> None:
        with TemporaryDirectory() as tmp:
            a, base = self.repo(tmp)
            (a / "README.md").write_text("docs\n")
            git(a, "commit", "-qam", "docs")
            self.assertEqual(ii.changes(a, base), {"images": False, "pins": False})
            (a / "deploy/tee/docker-compose.staging.yaml").write_text("x\n")
            git(a, "add", "-A")
            git(a, "commit", "-qm", "compose")
            self.assertEqual(ii.changes(a, base), {"images": True, "pins": True})
            self.assertEqual(ii.changes(a, "0" * 40), {"images": True, "pins": True})
            self.assertEqual(ii.changes(a, ""), {"images": True, "pins": True})

    def test_input_change_builds_but_does_not_recheck_pins(self) -> None:
        with TemporaryDirectory() as tmp:
            a, base = self.repo(tmp)
            (a / "gateway/main.go").write_text("change\n")
            git(a, "commit", "-qam", "gateway")
            self.assertEqual(ii.changes(a, base), {"images": True, "pins": False})

    def test_compose_mode_and_symlink(self) -> None:
        with TemporaryDirectory() as tmp:
            a, base = self.repo(tmp)
            git(a, "update-index", "--chmod=+x", ii.COMPOSE_PATH)
            git(a, "commit", "-qm", "mode change")
            self.assertEqual(ii.changes(a, base), {"images": True, "pins": True})
        with TemporaryDirectory() as tmp:
            # The compose path becomes a symlink in an earlier commit; a later
            # edit of the target alone still forces the pins step (which refuses it).
            a, _ = self.repo(tmp)
            (a / "deploy/tee/real.yaml").write_text("x-malibu-pin-state: unpinned\n")
            (a / ii.COMPOSE_PATH).unlink()
            (a / ii.COMPOSE_PATH).symlink_to("real.yaml")
            git(a, "add", "-A")
            git(a, "commit", "-qm", "link")
            linked = git(a, "rev-parse", "HEAD")
            (a / "deploy/tee/real.yaml").write_text("x-malibu-pin-state: pinned\n")
            git(a, "commit", "-qam", "edit target")
            self.assertTrue(ii.changes(a, linked)["pins"])
            with self.assertRaises(SystemExit) as ctx:
                ii.blob_at(a, "HEAD", ii.COMPOSE_PATH)
            self.assertIn("must be a regular file", str(ctx.exception))

    def test_gitattributes_and_workflows_trigger_the_build(self) -> None:
        for path in (".gitattributes", "gateway/.gitattributes", "docs/.gitattributes",
                     ".github/workflows/ci.yml", ".github/workflows/tee-images.yml",
                     "scripts/ci/classify_pr_changes.py"):
            with self.subTest(path), TemporaryDirectory() as tmp:
                a, base = self.repo(tmp)
                (a / path).parent.mkdir(parents=True, exist_ok=True)
                (a / path).write_text("x\n")
                git(a, "add", "-A")
                git(a, "commit", "-qm", path)
                self.assertTrue(ii.changes(a, base)["images"])

    def test_cli_output_shape(self) -> None:
        # main()'s changes path, as CI runs it (subprocess, real repository).
        for base, want in (("HEAD", "images=0\npins=0\n"), ("", "images=1\npins=1\n")):
            with self.subTest(base=base):
                r = subprocess.run([sys.executable, str(ROOT / "deploy/tee/image_inputs.py"), "changes", "--base", base],
                                   cwd=ROOT, capture_output=True, text=True, check=False)
                self.assertEqual((r.returncode, r.stdout), (0, want), r.stderr)

    def test_moves_and_submodules(self) -> None:
        cases = {
            "move out of an input": lambda a: git(a, "mv", "gateway/main.go", "docs-main.go"),
            "move into an input": lambda a: git(a, "mv", "README.md", "ehbp/README.md"),
            "submodule in an input": lambda a: git(a, "update-index", "--add", "--cacheinfo",
                                                   f"160000,{git(a, 'rev-parse', 'HEAD')},relayblind/vendor-sub"),
        }
        for name, change in cases.items():
            with self.subTest(name), TemporaryDirectory() as tmp:
                a, base = self.repo(tmp)
                change(a)
                git(a, "commit", "-qm", name)
                self.assertEqual(ii.changes(a, base)["images"], True)


class StateTest(unittest.TestCase):
    VALUES = {"source": "c" * 40, "inputs_id": INPUTS, "gateway": GATEWAY, "tee_router": TEE_ROUTER,
              "bin_sha": "5" * 64, "proof": "", "extractor": "go-tool-nm"}

    def setUp(self) -> None:
        self.tmp = TemporaryDirectory()
        self.dir = Path(self.tmp.name)
        self.proof = self.dir / "proof.json"
        self.proof.write_text("{}")
        self.values = {**self.VALUES, "proof": __import__("hashlib").sha256(b"{}").hexdigest()}
        self.state = self.dir / "state.json"
        ii.state_write(self.state, self.values)

    def tearDown(self) -> None:
        self.tmp.cleanup()

    def test_round_trip(self) -> None:
        self.assertEqual(ii.state_load(self.state, "c" * 40, INPUTS, self.proof), self.values)

    def test_rejections(self) -> None:
        cases = {
            "missing": (lambda: self.state.unlink(), "c" * 40, INPUTS, "not found"),
            "other source": (lambda: None, "d" * 40, INPUTS, "build state is for source"),
            "other inputs": (lambda: None, "c" * 40, "6" * 64, "build state is for image-inputs-id"),
            "proof changed": (lambda: self.proof.write_text("{ }"), "c" * 40, INPUTS, "proof file changed"),
            "malformed": (lambda: self.state.write_text('{"source": "x"}'), "c" * 40, INPUTS, "is malformed"),
        }
        for name, (prep, source, inputs, expect) in cases.items():
            with self.subTest(name):
                ii.state_write(self.state, self.values)
                self.proof.write_text("{}")
                prep()
                with self.assertRaises(SystemExit) as ctx:
                    ii.state_load(self.state, source, inputs, self.proof)
                self.assertIn(expect, str(ctx.exception))
        with self.assertRaises(SystemExit):
            ii.state_write(self.state, {**self.values, "gateway": "sha256:x"})


class GitHardeningTest(unittest.TestCase):
    def test_replace_refs_are_ignored_and_blobs_rehashed(self) -> None:
        with TemporaryDirectory() as tmp:
            a = make_repo(Path(tmp) / "a")
            git(a, "commit", "-q", "-m", "a")
            before = ii.inputs_id(a)
            original = git(a, "rev-parse", "HEAD:gateway/main.go")
            evil = subprocess.run(["git", "hash-object", "-w", "--stdin"], cwd=a, input="evil\n", text=True,
                                  check=True, capture_output=True).stdout.strip()
            git(a, "replace", original, evil)
            self.assertEqual(git(a, "cat-file", "blob", "HEAD:gateway/main.go"), "evil")
            self.assertEqual(ii.inputs_id(a), before)
            dest = Path(tmp) / "ctx"
            ii.export(a, dest)
            self.assertEqual((dest / "gateway/main.go").read_text(), "content of gateway\n")

    def test_blob_oid(self) -> None:
        with TemporaryDirectory() as tmp:
            want = subprocess.run(["git", "hash-object", "--stdin"], cwd=tmp, input=b"abc\n", check=True,
                                  capture_output=True).stdout.strip()
            self.assertEqual(ii._blob_oid(b"abc\n", 40), want)
            self.assertNotEqual(ii._blob_oid(b"abd\n", 40), want)


class TeeRouterFlagParityTest(unittest.TestCase):
    """Dockerfile.tee-router builds with exactly the flags of build-tee-router.sh."""

    @staticmethod
    def _args(tokens: list[str]) -> list[str]:
        out, skip = [], False
        for tok in tokens:
            if skip:
                skip = False
            elif tok == "-o":
                skip = True
            else:
                out.append(tok)
        return out

    def test_env_and_go_build_flags_match(self) -> None:
        script = (ROOT / "gateway/scripts/build-tee-router.sh").read_text()
        tags = re.search(r'^BUILD_TAGS="([^"]+)"$', script, re.M).group(1)
        m = re.search(r"^((?:[A-Z_]+=\S+ )+)\\\n\s+go build (.+)$", script, re.M)
        self.assertIsNotNone(m, "go build line not found in build-tee-router.sh")
        script_env = dict(kv.split("=", 1) for kv in shlex.split(m.group(1)))
        script_args = self._args(shlex.split(m.group(2).replace('"$BUILD_TAGS"', tags)))

        docker = (ROOT / "deploy/tee/Dockerfile.tee-router").read_text()
        build_stage = docker.split("\nFROM ", 2)[1]
        env_block = re.search(r"^ENV (.+?)\n\n", build_stage, re.M | re.S).group(1)
        docker_env = dict(kv.split("=", 1) for kv in shlex.split(env_block.replace("\\\n", " ")))
        run = re.search(r"&& go build (.+)$", build_stage, re.M).group(1)
        docker_args = self._args(shlex.split(run))

        self.assertEqual(docker_args, script_args)
        self.assertEqual(script_env.get("GOFLAGS"), docker_env.get("GOFLAGS"))
        # The image may only add GOTOOLCHAIN=local (no toolchain download).
        self.assertEqual({k: v for k, v in docker_env.items() if k != "GOTOOLCHAIN"}, script_env)
        self.assertEqual(docker_env.get("GOTOOLCHAIN"), "local")
        self.assertIn("./cmd/tee-router", docker_args)
        self.assertIn("-trimpath", docker_args)
        self.assertNotIn("-ldflags", " ".join(docker_args))


if __name__ == "__main__":
    unittest.main()
