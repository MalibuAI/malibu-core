#!/usr/bin/env python3
"""Content-derived identity, build context and pins of the TEE staging images.

image-inputs-id = sha256 of the exact bytes printed by

    git --no-replace-objects ls-tree -r -z --full-tree <commit> -- <IMAGE_INPUTS...>

i.e. one NUL-terminated `<mode> blob <object id>\\t<path>` record per input
file, in git's tree order. Every entry must be a regular-file blob (100644 or
100755): symlinks and submodules are rejected. It depends only on the paths
and contents of the inputs, never on commit hashes, authors or times, so any
commit whose inputs have the same contents (a squash, a rebase, an unrelated
later commit) has the same id and builds the same image digests.

The build context is exported from exactly those blobs (`export`, via `git
cat-file --batch`, each blob re-hashed against its object id): raw object
bytes, so no .gitattributes filter, eol conversion, replace ref, ignored or
untracked file can change what is built. What is hashed is what is built.

Pins (deploy/tee/docker-compose.staging.yaml, when `pinned`): each Malibu
image carries `# image-source-commit: <commit>` (a commit whose inputs the
pinned images were built from, normally a main commit) and
`# image-inputs-id: <id>`. The pins stay valid while main moves on: they are
checked by rebuilding from the pinned source commit, not from HEAD.

Usage:
  image_inputs.py paths                          # one input path per line
  image_inputs.py id [--rev REV]                 # print the image-inputs-id (REV's own input list)
  image_inputs.py export DEST [--rev REV]        # write the build context (new dir)
  image_inputs.py buildkit [--file F]            # print the pinned BuildKit image
  image_inputs.py source-date-epoch
  image_inputs.py pin-source --compose FILE --base REF   # print the pinned source commit, or "unpinned"
  image_inputs.py pins --compose FILE --base REF --out DIR [--previous REV]
                                                 # rebuild the source with ITS OWN tooling, compare
  image_inputs.py changes --base REV [--head REV]  # images=0|1 / pins=0|1 for CI
  image_inputs.py show --rev REV --path PATH         # regular-file blob (symlinks refused)
  image_inputs.py check-public (--compose FILE | --state FILE)   # anonymous GHCR pull check
  image_inputs.py state-write --state FILE ...   # build phase -> push phase
  image_inputs.py state-load --state FILE --source C --inputs-id ID --proof-file FILE
"""

from __future__ import annotations

import argparse
import ast
import hashlib
import json
import os
import re
import shutil
import subprocess
import sys
import urllib.error
import urllib.request
from pathlib import Path
from typing import Any

REPO_ROOT = Path(__file__).resolve().parent.parent.parent
COMPOSE_PATH = "deploy/tee/docker-compose.staging.yaml"
BUILDKIT_FILE = REPO_ROOT / "deploy" / "tee" / "buildkit-image.txt"

# Everything the image bytes are derived from. The base images are pinned by
# digest inside the Dockerfiles; BuildKit is pinned in buildkit-image.txt.
IMAGE_INPUTS = (
    "gateway",
    "ehbp",
    "relayblind",
    "ss58",
    ".dockerignore",
    "deploy/tee/Dockerfile.gateway",
    "deploy/tee/Dockerfile.tee-router",
    "deploy/tee/build-images.sh",
    "deploy/tee/buildkit-image.txt",
    "deploy/tee/image_inputs.py",
    "scripts/release/verify_binary_zdr.py",
)
# A change under these paths (or to an image input) makes CI build the images.
BUILD_TRIGGER_PATHS = (*IMAGE_INPUTS, "deploy/tee", "scripts/check_tee_compose.py", "security/confinement",
                       ".github/workflows/ci.yml", ".github/workflows/tee-images.yml",
                       "scripts/ci/classify_pr_changes.py")

# 1980-01-01T00:00:00Z: a fixed, content-independent timestamp (the earliest
# date ZIP-style formats can represent), never a commit time.
SOURCE_DATE_EPOCH = 315532800

BUILDKIT_RE = re.compile(r"^moby/buildkit:[A-Za-z0-9._-]+@sha256:[0-9a-f]{64}\Z")
HEX40 = re.compile(r"^[0-9a-f]{40}\Z")
HEX64 = re.compile(r"^[0-9a-f]{64}\Z")
DIGEST = re.compile(r"^sha256:[0-9a-f]{64}\Z")
REGULAR_MODES = (b"100644", b"100755")
GIT_ENV = {**os.environ, "GIT_NO_REPLACE_OBJECTS": "1"}


def git(repo: Path, *args: str, check: bool = True) -> subprocess.CompletedProcess[bytes]:
    """git without replace refs (`--no-replace-objects`)."""
    return subprocess.run(["git", "--no-replace-objects", *args], cwd=repo, env=GIT_ENV, check=check, capture_output=True)


def resolve_commit(repo: Path, rev: str) -> str:
    r = git(repo, "rev-parse", "--verify", "--quiet", f"{rev}^{{commit}}", check=False)
    sha = r.stdout.decode().strip()
    if r.returncode != 0 or not HEX40.match(sha):
        raise SystemExit(f"{rev!r} is not a commit in this repository (fetch it first?)")
    return sha


def _entries(out: bytes) -> list[tuple[bytes, bytes, bytes]]:
    entries = []
    for record in out.split(b"\0"):
        if not record:
            continue
        meta, _, path = record.partition(b"\t")
        mode, kind, oid = meta.split(b" ")
        if kind != b"blob" or mode not in REGULAR_MODES:
            raise SystemExit(f"image input {path.decode()!r} is {kind.decode()} mode {mode.decode()}; only regular files are allowed")
        if path.startswith(b"/") or b"/../" in b"/" + path + b"/":
            raise SystemExit(f"unsafe path {path!r}")
        entries.append((mode, oid, path))
    return entries


def inputs_at(repo: Path, commit: str) -> tuple[str, ...]:
    """IMAGE_INPUTS as defined by `commit`'s own deploy/tee/image_inputs.py.

    Parsed with `ast` (a literal tuple of strings), never executed."""
    r = git(repo, "show", f"{commit}:deploy/tee/image_inputs.py", check=False)
    if r.returncode != 0:
        raise SystemExit(f"{commit} has no deploy/tee/image_inputs.py")
    for node in ast.parse(r.stdout.decode("utf-8")).body:
        if isinstance(node, ast.Assign) and [getattr(t, "id", None) for t in node.targets] == ["IMAGE_INPUTS"]:
            try:
                value = ast.literal_eval(node.value)
            except ValueError:
                break
            if isinstance(value, tuple) and value and all(isinstance(v, str) for v in value):
                return value
    raise SystemExit(f"{commit}: deploy/tee/image_inputs.py has no literal IMAGE_INPUTS tuple of strings")


def ls_tree(repo: Path, rev: str = "HEAD", inputs: tuple[str, ...] = IMAGE_INPUTS) -> bytes:
    out = git(repo, "ls-tree", "-r", "-z", "--full-tree", rev, "--", *inputs).stdout
    listed = {path.decode() for _, _, path in _entries(out)}
    for path in inputs:
        if not any(p == path or p.startswith(path + "/") for p in listed):
            raise SystemExit(f"image input {path!r} is not in {rev}")
    return out


def inputs_id(repo: Path = REPO_ROOT, rev: str = "HEAD", inputs: tuple[str, ...] = IMAGE_INPUTS) -> str:
    return hashlib.sha256(ls_tree(repo, rev, inputs)).hexdigest()


def _blob_oid(data: bytes, oid_len: int) -> bytes:
    header = b"blob %d\0" % len(data)
    algo = hashlib.sha1 if oid_len == 40 else hashlib.sha256
    return algo(header + data).hexdigest().encode()


def blob_at(repo: Path, rev: str, path: str) -> bytes:
    """Bytes of the REGULAR-FILE blob at rev:path (mode 100644/100755), re-hashed.

    A symlink, submodule, tree or missing path is refused: every read of a
    deployment file goes through the blob that git itself tracks at that path."""
    out = git(repo, "ls-tree", "-z", "--full-tree", rev, "--", path, check=False)
    records = [r for r in out.stdout.split(b"\0") if r]
    if out.returncode != 0 or len(records) != 1:
        raise SystemExit(f"{rev}:{path} not found")
    meta, _, got = records[0].partition(b"\t")
    mode, kind, oid = meta.split(b" ")
    if got.decode() != path or kind != b"blob" or mode not in REGULAR_MODES:
        raise SystemExit(f"{rev}:{path} must be a regular file (mode 100644/100755), found {kind.decode()} {mode.decode()}")
    data = git(repo, "cat-file", "blob", oid.decode()).stdout
    if _blob_oid(data, len(oid)) != oid:
        raise SystemExit(f"{rev}:{path} does not hash to its object id")
    return data


def export(repo: Path, dest: Path, rev: str = "HEAD", paths: tuple[str, ...] = IMAGE_INPUTS) -> int:
    """Write the input blobs of `rev` under `dest` (must not exist). Returns the file count."""
    entries = _entries(ls_tree(repo, rev, paths))
    dest.mkdir(parents=True)
    proc = subprocess.Popen(
        ["git", "--no-replace-objects", "cat-file", "--batch"],
        cwd=repo, env=GIT_ENV, stdin=subprocess.PIPE, stdout=subprocess.PIPE,
    )
    assert proc.stdin is not None and proc.stdout is not None
    try:
        for mode, oid, path in entries:
            proc.stdin.write(oid + b"\n")
            proc.stdin.flush()
            header = proc.stdout.readline().split()
            if len(header) != 3 or header[0] != oid or header[1] != b"blob":
                raise SystemExit(f"git cat-file: unexpected header {header!r} for {path!r}")
            data = proc.stdout.read(int(header[2]))
            proc.stdout.read(1)
            if _blob_oid(data, len(oid)) != oid:
                raise SystemExit(f"blob for {path.decode()!r} does not hash to its object id {oid.decode()}")
            target = dest / path.decode()
            target.parent.mkdir(parents=True, exist_ok=True)
            perm = 0o755 if mode == b"100755" else 0o644
            fd = os.open(target, os.O_WRONLY | os.O_CREAT | os.O_EXCL, perm)
            with os.fdopen(fd, "wb") as fh:
                fh.write(data)
            os.chmod(target, perm)
    finally:
        proc.stdin.close()
        proc.stdout.close()
        if proc.wait() != 0:
            raise SystemExit("git cat-file --batch failed")
    return len(entries)


def buildkit_image(path: Path = BUILDKIT_FILE) -> str:
    lines = [line.strip() for line in path.read_text().splitlines() if line.strip() and not line.startswith("#")]
    if len(lines) != 1 or not BUILDKIT_RE.match(lines[0]):
        raise SystemExit(f"{path}: exactly one moby/buildkit:<tag>@sha256:<64 hex> line is required")
    return lines[0]


# --- pins ------------------------------------------------------------------------------


def pin_block(source: str, inputs: str, gateway: str, tee_router: str, proof: str) -> str:
    """The compose lines a pin PR pastes (same indentation as the file)."""
    return (
        "x-malibu-pin-state: pinned\n"
        f"    # image-source-commit: {source}\n"
        f"    # image-inputs-id: {inputs}\n"
        f"    image: &gateway_image ghcr.io/malibuai/malibu-core-gateway@{gateway}\n"
        f"    # image-source-commit: {source}\n"
        f"    # image-inputs-id: {inputs}\n"
        f"    image: ghcr.io/malibuai/malibu-core-tee-router@{tee_router}\n"
        f"      TEE_ROUTER_BINARY_ZDR_PROOF_SHA256: {proof}\n"
    )


def read_pins(compose_text: str) -> dict[str, list[str]]:
    state = re.findall(r"^x-malibu-pin-state: (\S+)$", compose_text, re.M)
    return {
        "state": state,
        "image-source-commit": re.findall(r"^    # image-source-commit: (\S+)$", compose_text, re.M),
        "image-inputs-id": re.findall(r"^    # image-inputs-id: (\S+)$", compose_text, re.M),
        # `&gateway_image`: db-import runs the same image through a YAML alias.
        "gateway": re.findall(r"^    image: (?:&gateway_image )?ghcr\.io/malibuai/malibu-core-gateway@(\S+)$", compose_text, re.M),
        "tee-router": re.findall(r"^    image: ghcr\.io/malibuai/malibu-core-tee-router@(\S+)$", compose_text, re.M),
        "proof": re.findall(r"^      TEE_ROUTER_BINARY_ZDR_PROOF_SHA256: (\S+)$", compose_text, re.M),
    }


def on_first_parent_chain(repo: Path, commit: str, base: str) -> bool:
    chain = git(repo, "rev-list", "--first-parent", base, check=False)
    return chain.returncode == 0 and commit in chain.stdout.decode().split()


def pin_source(repo: Path, compose_text: str, base: str) -> str | None:
    """The pinned source commit (None if unpinned). It must be on the first-parent
    chain of `base` (reviewed main code: with squash-only merges, one merged PR per
    commit) and its inputs must hash to the pinned id."""
    pins = read_pins(compose_text)
    if pins["state"] != ["pinned"]:
        return None
    sources, ids = set(pins["image-source-commit"]), set(pins["image-inputs-id"])
    if len(pins["image-source-commit"]) != 2 or len(sources) != 1 or not HEX40.match(next(iter(sources))):
        raise SystemExit(f"pinned compose needs two equal `# image-source-commit: <40 hex>` lines, found {pins['image-source-commit']}")
    if len(pins["image-inputs-id"]) != 2 or len(ids) != 1:
        raise SystemExit(f"pinned compose needs two equal `# image-inputs-id:` lines, found {pins['image-inputs-id']}")
    source = resolve_commit(repo, next(iter(sources)))
    if not on_first_parent_chain(repo, source, base):
        raise SystemExit(
            f"pinned image-source-commit {source} is not on the first-parent chain of {base}: "
            "pins must name a reviewed main commit (not a PR-branch, side-branch or unmerged commit)"
        )
    # The id as the SOURCE commit defines it (its own input list), so a later
    # change to IMAGE_INPUTS on main does not invalidate existing pins.
    got = inputs_id(repo, source, inputs_at(repo, source))
    if got != next(iter(ids)):
        raise SystemExit(
            f"pinned image-source-commit {source} has image-inputs-id {got}, "
            f"but the compose pins {next(iter(ids))}: the pins do not describe that commit"
        )
    return source


def older_repin(repo: Path, previous_compose: str | None, source: str) -> str | None:
    """A warning if `source` is strictly older (an ancestor) than the previously pinned source."""
    if not previous_compose:
        return None
    old = set(read_pins(previous_compose)["image-source-commit"])
    if len(old) != 1 or not HEX40.match(next(iter(old))):
        return None
    old_source = next(iter(old))
    if old_source == source:
        return None
    if git(repo, "merge-base", "--is-ancestor", source, old_source, check=False).returncode == 0:
        return (f"WARNING: repin to {source}, an ANCESTOR of the previously pinned {old_source}: "
                "this rolls the images back; make sure that is intended")
    return None


def prepare_source_tree(repo: Path, source: str, dest: Path) -> Path:
    """A standalone checkout of `source` (its own build tooling and inputs) at `dest`.

    `git clone --shared --no-checkout` + detached checkout: a separate repository
    (objects borrowed via alternates), so the caller's checkout, index and
    worktree list are untouched and `rm -rf dest` cleans up."""
    if dest.exists():
        raise SystemExit(f"{dest} exists")
    subprocess.run(["git", "clone", "--quiet", "--shared", "--no-checkout", str(repo), str(dest)],
                   env=GIT_ENV, check=True, capture_output=True)
    git(dest, "-c", "advice.detachedHead=false", "checkout", "--quiet", "--detach", source)
    if git(dest, "rev-parse", "HEAD").stdout.decode().strip() != source:
        raise SystemExit(f"source tree is not at {source}")
    return dest


def pins(repo: Path, compose_text: str, base: str, out: Path, previous_compose: str | None = None,
         runner: list[str] | None = None) -> tuple[int, list[str]]:
    """Rebuild the pinned source commit WITH ITS OWN build-images.sh and compare.

    Returns (exit code, report lines). HEAD's code only orchestrates: it checks the
    source commit, clones it, runs `<source>/deploy/tee/build-images.sh build`
    there, and compares the resulting build state with the pins."""
    source = pin_source(repo, compose_text, base)
    if source is None:
        return 0, ["pins: compose file is unpinned; nothing to compare"]
    report = [f"pins: image-source-commit {source} (on the first-parent chain of {base})"]
    warning = older_repin(repo, previous_compose, source)
    if warning:
        report.append(warning)
    out.mkdir(parents=True, exist_ok=True)
    for stale in ("source-tree", "source-build"):
        shutil.rmtree(out / stale, ignore_errors=True)
    tree = prepare_source_tree(repo, source, out / "source-tree")
    build_out = out / "source-build"
    env = {**os.environ, "OUT_DIR": str(build_out)}
    cmd = [*(runner or ["bash"]), str(tree / "deploy/tee/build-images.sh"), "build"]
    if subprocess.run(cmd, cwd=tree, env=env, check=False).returncode != 0:
        return 1, report + [f"pins: the source commit's own build-images.sh build failed"]
    state = json.loads((build_out / "build-state.json").read_text())
    values = tuple(str(state.get(k, "")) for k in ("source", "inputs_id", "gateway", "tee_router", "proof"))
    if values[0] != source:
        return 1, report + [f"pins: source build reported source {values[0]!r}, expected {source}"]
    bad = compare(compose_text, *values)
    if bad:
        return 1, report + [f"pin mismatch: {line}" for line in bad] + [
            "The pins do not match the images rebuilt by their own source commit. Values that build produced:",
            pin_block(*values).rstrip("\n"),
        ]
    return 0, report + ["pins: digests and proof equal the images rebuilt from the pinned source commit"]


MANIFEST_ACCEPT = ", ".join((
    "application/vnd.oci.image.manifest.v1+json",
    "application/vnd.oci.image.index.v1+json",
    "application/vnd.docker.distribution.manifest.v2+json",
    "application/vnd.docker.distribution.manifest.list.v2+json",
))
Fetch = Any


def _http(req: urllib.request.Request) -> tuple[int, bytes]:
    try:
        with urllib.request.urlopen(req, timeout=30) as resp:  # noqa: S310 (fixed https host)
            return resp.status, resp.read()
    except urllib.error.HTTPError as exc:
        return exc.code, b""


def check_public(images: list[tuple[str, str]], fetch: Fetch = _http) -> list[str]:
    """Errors unless every ghcr.io/<name>@<digest> is pullable WITHOUT credentials."""
    errors = []
    for name, digest in images:
        if not re.fullmatch(r"[a-z0-9._/-]+", name) or not DIGEST.match(digest):
            errors.append(f"malformed image {name}@{digest}")
            continue
        status, body = fetch(urllib.request.Request(f"https://ghcr.io/token?scope=repository:{name}:pull"))
        token = json.loads(body or b"{}").get("token") if status == 200 else None
        if not token:
            errors.append(f"ghcr.io/{name}: no anonymous pull token (HTTP {status}); is the package public?")
            continue
        req = urllib.request.Request(f"https://ghcr.io/v2/{name}/manifests/{digest}", method="HEAD",
                                     headers={"Authorization": f"Bearer {token}", "Accept": MANIFEST_ACCEPT})
        status, _ = fetch(req)
        if status != 200:
            errors.append(f"ghcr.io/{name}@{digest}: anonymous pull failed (HTTP {status}); make the package public")
    return errors


ATTESTED_IMAGE_LINE = re.compile(
    r"^    image: ghcr\.io/malibuai/malibu-core-tee-router-attested@sha256:[0-9a-f]{64}$", re.M)


def pinned_images(compose_text: str) -> list[tuple[str, str]]:
    """Exactly one gateway and one tee-router digest (db-import reuses the
    gateway's through the YAML alias); anything else fails. A prod file in
    attested-upstream mode (check_tee_compose.py checks its shape) pins a
    private tee-router image instead, so only the gateway is returned."""
    pins = read_pins(compose_text)
    kinds = ["gateway", "tee-router"]
    if ATTESTED_IMAGE_LINE.search(compose_text):
        if pins["tee-router"]:
            raise SystemExit("compose pins both the public and the attested tee-router image")
        kinds.remove("tee-router")
    for k in kinds:
        if len(pins[k]) != 1:
            raise SystemExit(f"compose needs exactly one pinned {k} image line, found {len(pins[k])}")
    return [(f"malibuai/malibu-core-{k}", pins[k][0]) for k in kinds]


def compare(compose_text: str, source: str, inputs: str, gateway: str, tee_router: str, proof: str) -> list[str]:
    """[] if unpinned or every pin equals this build; else mismatch lines."""
    pins = read_pins(compose_text)
    if pins["state"] != ["pinned"]:
        return []
    want = {
        "image-source-commit": [source, source],
        "image-inputs-id": [inputs, inputs],
        "gateway": [gateway],
        "tee-router": [tee_router],
        "proof": [proof],
    }
    return [f"{k}: compose pins {pins[k]}, this build produced {want[k]}" for k in want if pins[k] != want[k]]


def changes(repo: Path, base: str, head: str = "HEAD") -> dict[str, bool]:
    """What a PR / push changed relative to its merge base. Unknown base: everything."""
    if not base or set(base) == {"0"} or git(repo, "cat-file", "-e", f"{base}^{{commit}}", check=False).returncode:
        return {"images": True, "pins": True}
    merge_base = git(repo, "merge-base", base, head, check=False).stdout.decode().strip()
    if not HEX40.match(merge_base):
        return {"images": True, "pins": True}
    # --no-renames: a move out of an input path lists the old path too.
    out = git(repo, "diff", "--no-renames", "--name-only", "-z", merge_base, head).stdout
    paths = [p.decode("utf-8", "surrogateescape") for p in out.split(b"\0")]
    paths = [p for p in paths if p]
    hit = lambda p, roots: any(p == r or p.startswith(r + "/") for r in roots)  # noqa: E731
    # A compose path that is not a regular file at head forces the pins step,
    # which refuses it (blob_at).
    try:
        blob_at(repo, head, COMPOSE_PATH)
        regular = True
    except SystemExit:
        regular = False
    return {
        "images": any(hit(p, BUILD_TRIGGER_PATHS) or p.rsplit("/", 1)[-1] == ".gitattributes" for p in paths),
        "pins": COMPOSE_PATH in paths or not regular,
    }


# --- build state (build phase -> push phase) ----------------------------------------------

STATE_FIELDS = {
    "source": HEX40, "inputs_id": HEX64, "gateway": DIGEST, "tee_router": DIGEST,
    "bin_sha": HEX64, "proof": HEX64, "extractor": re.compile(r"^[a-z-]+\Z"),
}


def state_write(path: Path, values: dict[str, str]) -> None:
    for key, pattern in STATE_FIELDS.items():
        if not pattern.match(values.get(key, "")):
            raise SystemExit(f"state: malformed {key} {values.get(key)!r}")
    path.write_text(json.dumps({k: values[k] for k in STATE_FIELDS}, sort_keys=True) + "\n")


def state_load(path: Path, source: str, inputs: str, proof_file: Path) -> dict[str, str]:
    if not path.is_file():
        raise SystemExit(f"push: {path} not found; run `build-images.sh build` with the same OUT_DIR first")
    values = json.loads(path.read_text())
    if set(values) != set(STATE_FIELDS) or any(not STATE_FIELDS[k].match(str(v)) for k, v in values.items()):
        raise SystemExit(f"push: {path} is malformed")
    if values["source"] != source:
        raise SystemExit(f"push: build state is for source {values['source']}, this push is for {source}")
    if values["inputs_id"] != inputs:
        raise SystemExit(f"push: build state is for image-inputs-id {values['inputs_id']}, checkout is {inputs}")
    if hashlib.sha256(proof_file.read_bytes()).hexdigest() != values["proof"]:
        raise SystemExit("push: proof file changed since the build phase")
    return values


# --- CLI --------------------------------------------------------------------------------


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    sub = parser.add_subparsers(dest="cmd", required=True)
    sub.add_parser("paths")
    p = sub.add_parser("id")
    p.add_argument("--rev", default="HEAD")
    p = sub.add_parser("export")
    p.add_argument("dest", type=Path)
    p.add_argument("--rev", default="HEAD")
    p = sub.add_parser("buildkit")
    p.add_argument("--file", type=Path, default=BUILDKIT_FILE)
    sub.add_parser("source-date-epoch")
    p = sub.add_parser("resolve")
    p.add_argument("rev")
    p = sub.add_parser("pin-source")
    p.add_argument("--compose", type=Path, required=True)
    p.add_argument("--base", required=True, help="reviewed branch whose first-parent chain must contain the source")
    p = sub.add_parser("pins")
    p.add_argument("--compose", type=Path, required=True)
    p.add_argument("--base", required=True)
    p.add_argument("--previous", default="", help="rev whose compose file holds the previous pins (repin warning)")
    p.add_argument("--out", type=Path, required=True)
    p = sub.add_parser("changes")
    p.add_argument("--base", default="")
    p.add_argument("--head", default="HEAD")
    p = sub.add_parser("show", help="print the regular-file blob at REV:PATH (symlinks refused)")
    p.add_argument("--rev", required=True)
    p.add_argument("--path", required=True)
    p = sub.add_parser("check-public")
    g = p.add_mutually_exclusive_group(required=True)
    g.add_argument("--compose", type=Path, help="check the digests pinned in this compose file")
    g.add_argument("--state", type=Path, help="check the digests of this build state (publish job)")
    p = sub.add_parser("state-write")
    p.add_argument("--state", type=Path, required=True)
    for name in STATE_FIELDS:
        p.add_argument(f"--{name.replace('_', '-')}", required=True)
    p = sub.add_parser("state-load")
    p.add_argument("--state", type=Path, required=True)
    p.add_argument("--source", required=True)
    p.add_argument("--inputs-id", required=True)
    p.add_argument("--proof-file", type=Path, required=True)
    args = parser.parse_args(argv)

    if args.cmd == "paths":
        print("\n".join(IMAGE_INPUTS))
    elif args.cmd == "id":
        # The commit's own input list, as pin_source() uses.
        print(inputs_id(REPO_ROOT, args.rev, inputs_at(REPO_ROOT, args.rev)))
    elif args.cmd == "export":
        count = export(REPO_ROOT, args.dest, args.rev, inputs_at(REPO_ROOT, args.rev))
        print(f"exported {count} files to {args.dest}")
    elif args.cmd == "buildkit":
        print(buildkit_image(args.file))
    elif args.cmd == "source-date-epoch":
        print(SOURCE_DATE_EPOCH)
    elif args.cmd == "resolve":
        print(resolve_commit(REPO_ROOT, args.rev))
    elif args.cmd == "pin-source":
        print(pin_source(REPO_ROOT, args.compose.read_text(), args.base) or "unpinned")
    elif args.cmd == "pins":
        previous = None
        if args.previous and set(args.previous) != {"0"}:
            try:
                previous = blob_at(REPO_ROOT, args.previous, COMPOSE_PATH).decode()
            except SystemExit:
                previous = None
        rc, report = pins(REPO_ROOT, args.compose.read_text(), args.base, args.out, previous)
        summary = os.environ.get("GITHUB_STEP_SUMMARY")
        for line in report:
            print(line, file=sys.stderr if rc or line.startswith("WARNING") else sys.stdout)
        if summary:
            with open(summary, "a") as fh:
                fh.write("".join(f"- {line}\n" if "\n" not in line else f"```\n{line}\n```\n" for line in report))
        return rc
    elif args.cmd == "changes":
        for key, value in changes(REPO_ROOT, args.base, args.head).items():
            print(f"{key}={int(value)}")
    elif args.cmd == "show":
        sys.stdout.buffer.write(blob_at(REPO_ROOT, args.rev, args.path))
    elif args.cmd == "check-public":
        if args.compose:
            compose_text = args.compose.read_text()
            images = pinned_images(compose_text)
            if ATTESTED_IMAGE_LINE.search(compose_text):
                print("NOT checked: the attested tee-router image is private; the CVM pulls it with the registry login")
            if not images or any(not DIGEST.match(d) for _, d in images):
                print("check-public: compose file is not pinned", file=sys.stderr)
                return 1
        else:
            state = json.loads(args.state.read_text())
            images = [("malibuai/malibu-core-gateway", state["gateway"]),
                      ("malibuai/malibu-core-tee-router", state["tee_router"])]
        bad = check_public(images)
        for line in bad:
            print(f"check-public: {line}", file=sys.stderr)
        if bad:
            print("These GHCR packages must be PUBLIC (package settings -> visibility) before deploying: "
                  "the CVM pulls them without credentials.", file=sys.stderr)
            return 1
        for name, digest in images:
            print(f"anonymous pull OK: ghcr.io/{name}@{digest}")
    elif args.cmd == "state-write":
        state_write(args.state, {k: getattr(args, k) for k in STATE_FIELDS})
    elif args.cmd == "state-load":
        values = state_load(args.state, args.source, args.inputs_id, args.proof_file)
        for key in STATE_FIELDS:
            print(values[key])
    return 0


if __name__ == "__main__":
    sys.exit(main())
