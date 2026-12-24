#!/usr/bin/env python3
"""Check the layers that runtime adds on top of runtime-base.

    check_layers.py <oci-layout.tar> <number of runtime-base layers>

Reads the single image in an OCI layout tarball (docker buildx --output
type=oci, or `crane pull --format=oci` of a published digest, then tar). The
layers after the first N must hold only the two licence files, the model and
their parent directories, owned by root, files 0644 and directories 0755.

Each added layer is parsed here byte by byte, not with a tar library. Only
plain POSIX ustar headers are accepted: no pax or GNU extension headers (so no
xattrs and no long names), no links, devices or whiteouts, numeric fields as
octal digits followed by NUL or space, a valid checksum, and only zero bytes
after the end-of-archive marker. Any tar reader (Go's, Python's, GNU tar)
reads such a layer the same way, so what this lists is what the container
runtime unpacks.

Every blob read (manifest, config, layers) is checked against its digest, and
each unpacked layer against the config's diff_id. Prints the image digest,
then one line per member: mode uid gid size path. A path may appear once.
Exit 1 on any deviation.
Standard library only.
"""
import gzip
import hashlib
import json
import re
import sys
import tarfile

FILES = {
    "usr/share/doc/malibu-classifier/LICENSE.txt",
    "usr/share/doc/malibu-classifier/USE_POLICY.md",
    "models/llama-guard-3-1b-q8_0.gguf",
}
DIRS = {"/".join(f.split("/")[:i]) for f in FILES for i in range(1, f.count("/") + 1)}
NUMBER = re.compile(rb"^[0-7]+[ \0]*$")
NAME = re.compile(rb"^[A-Za-z0-9._/-]+$")
BLOCK = 512


class Bad(Exception):
    pass


def number(field: bytes, what: str) -> int:
    if not NUMBER.match(field):
        raise Bad(f"{what}: not a plain octal field: {field!r}")
    return int(field.rstrip(b" \0"), 8)


def blocks(stream):
    while True:
        b = stream.read(BLOCK)
        if not b:
            return
        if len(b) != BLOCK:
            raise Bad("layer is not a whole number of 512-byte blocks")
        yield b


def check_layer(stream) -> list:
    """Returns [(mode, uid, gid, size, path)]; raises Bad."""
    out = []
    it = blocks(stream)
    for h in it:
        if h == b"\0" * BLOCK:
            for rest in it:
                if rest != b"\0" * BLOCK:
                    raise Bad("data after the end-of-archive marker")
            return out
        if h[257:265] != b"ustar\x0000":
            raise Bad(f"not a POSIX ustar header: magic {h[257:265]!r}")
        if number(h[148:156], "chksum") != sum(h[:148]) + 8 * 32 + sum(h[156:]):
            raise Bad("bad header checksum")
        name = h[0:100].split(b"\0", 1)
        if len(name) != 2 or name[1].strip(b"\0") or h[345:500].strip(b"\0") or h[157:257].strip(b"\0"):
            raise Bad(f"name, prefix or linkname fields not plain: {h[0:100]!r}")
        if not NAME.match(name[0]) or name[0].startswith(b"/") or b".." in name[0].split(b"/"):
            raise Bad(f"bad member name {name[0]!r}")
        if h[500:512].strip(b"\0"):
            raise Bad("header padding not zero")
        kind = h[156:157]
        if name[0].endswith(b"/") and kind != b"5":
            raise Bad(f"non-directory name ending in /: {name[0]!r}")
        path = name[0].decode().rstrip("/")
        mode = number(h[100:108], "mode")
        uid, gid = number(h[108:116], "uid"), number(h[116:124], "gid")
        size = number(h[124:136], "size")
        number(h[136:148], "mtime")
        for f, what in ((h[329:337], "devmajor"), (h[337:345], "devminor")):
            if f.strip(b"\0") and number(f, what):
                raise Bad(f"{what} set")
        if h[265:297].rstrip(b"\0") not in (b"", b"root") or h[297:329].rstrip(b"\0") not in (b"", b"root"):
            raise Bad(f"{path}: owner names not root")
        base = path.rsplit("/", 1)[-1]
        if base.startswith(".wh."):
            raise Bad(f"whiteout {path}")
        if uid or gid:
            raise Bad(f"{path}: owned by {uid}:{gid}, not root")
        if kind == b"5":
            if path not in DIRS or size or mode & 0o7777 != 0o755 or mode & ~0o47777:
                raise Bad(f"unexpected directory {path} (mode {mode:o}, size {size})")
        elif kind == b"0":
            if path not in FILES or mode & 0o7777 != 0o644 or mode & ~0o107777:
                raise Bad(f"unexpected file {path} (mode {mode:o})")
            remaining = (size + BLOCK - 1) // BLOCK
            while remaining:
                chunk = stream.read(min(remaining, 2048) * BLOCK)
                if not chunk or len(chunk) % BLOCK:
                    raise Bad(f"{path}: truncated")
                remaining -= len(chunk) // BLOCK
        else:
            raise Bad(f"{path}: member type {kind!r} not allowed")
        out.append((mode & 0o7777, uid, gid, size, path))
    raise Bad("no end-of-archive marker")


LAYER_TYPES = {
    "application/vnd.oci.image.layer.v1.tar+gzip": True,
    "application/vnd.oci.image.layer.v1.tar": False,
}


def main() -> int:
    if len(sys.argv) != 3:
        print(__doc__, file=sys.stderr)
        return 2
    oci, nbase = sys.argv[1], int(sys.argv[2])
    if nbase < 0:
        raise SystemExit("the number of runtime-base layers must be >= 0")
    t = tarfile.open(oci)

    def blob(digest):
        return t.extractfile("blobs/sha256/" + digest.split(":", 1)[1])

    def verified(digest):
        data = blob(digest).read()
        if "sha256:" + hashlib.sha256(data).hexdigest() != digest:
            raise SystemExit(f"blob {digest} does not hash to its digest")
        return json.loads(data)

    idx = json.load(t.extractfile("index.json"))
    if len(idx["manifests"]) != 1:
        raise SystemExit("expected one image in the OCI layout")
    mdigest = idx["manifests"][0]["digest"]
    manifest = verified(mdigest)
    config = verified(manifest["config"]["digest"])
    diff_ids = config["rootfs"]["diff_ids"]
    if len(manifest["layers"]) != nbase + 2 or len(diff_ids) != nbase + 2:
        raise SystemExit(f"expected {nbase} + 2 layers, found {len(manifest['layers'])}")
    print(f"# image {mdigest}")
    added = manifest["layers"][nbase:]
    seen = set()
    paths = set()
    for i, layer in enumerate(added, nbase):
        raw = blob(layer["digest"])
        h = hashlib.sha256()

        class Hashing:
            def read(self, n=-1):
                b = raw.read(n)
                h.update(b)
                return b

        mt = layer["mediaType"]
        if mt not in LAYER_TYPES:
            raise SystemExit(f"layer {i}: media type {mt} not supported")
        packed = gzip.GzipFile(fileobj=Hashing()) if LAYER_TYPES[mt] else Hashing()
        d = hashlib.sha256()

        class Unpacked:
            def read(self, n=-1):
                b = packed.read(n)
                d.update(b)
                return b

        stream = Unpacked()
        try:
            members = check_layer(stream)
            while stream.read(1 << 20):
                pass
        except (Bad, OSError, EOFError) as e:
            raise SystemExit(f"layer {i} ({layer['digest']}): {e}")
        if "sha256:" + h.hexdigest() != layer["digest"]:
            raise SystemExit(f"layer {i}: blob does not hash to its digest")
        if "sha256:" + d.hexdigest() != diff_ids[i]:
            raise SystemExit(f"layer {i}: unpacked layer does not match the config's diff_id")
        for mode, uid, gid, size, path in members:
            if path in paths:
                raise SystemExit(f"layer {i}: {path} appears twice")
            paths.add(path)
            print(f"{mode:04o} {uid} {gid} {size} {path}")
            if path in FILES:
                seen.add(path)
    if seen != FILES:
        raise SystemExit(f"added layers lack {sorted(FILES - seen)}")
    return 0


if __name__ == "__main__":
    sys.exit(main())
