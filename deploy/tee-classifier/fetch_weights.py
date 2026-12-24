#!/usr/bin/env python3
"""Fetch the pinned Llama Guard 3 1B files for the classifier image build.

Run inside the weights stage of deploy/tee-classifier/Dockerfile:

    fetch_weights.py --token-file /run/secrets/hf_token --out /w/hf

Every file is pinned by revision, size and sha256 below; a file that does not
match is deleted and the build fails. The token is read from the BuildKit
secret mount (never an argument, env value or layer), sent only to
huggingface.co, and never printed. Redirects may only go to Hugging Face
hosts over https; the Authorization header is dropped on any redirect away
from huggingface.co itself (the signed CDN URL needs no token).

Standard library only.
"""
from __future__ import annotations

import argparse
import hashlib
import sys
import urllib.error
import urllib.parse
import urllib.request
from pathlib import Path

REPO = "meta-llama/Llama-Guard-3-1B"
REVISION = "acf7aafa60f0410f8f42b1fa35e077d705892029"
# name -> (size in bytes, sha256)
FILES: dict[str, tuple[int, str]] = {
    "config.json": (877, "0c7f2b62a403a06611c5b7a564b60e4f0d3f1fc3d6a6614f8b65cbaaf286c11a"),
    "generation_config.json": (189, "88effbb63300dbbc7390143fbbdd9d9fa50587b37e8bfd16c8c90d4970a74a36"),
    "special_tokens_map.json": (296, "6f38c73729248f6c127296386e3cdde96e254636cc58b4169d3fd32328d9a8ec"),
    "tokenizer.json": (9085657, "79e3e522635f3171300913bb421464a87de6222182a0570b9b2ccba2a964b2b4"),
    "tokenizer_config.json": (53195, "da61c6851f404fe032c3015e165c5880147dc29026c7b320d0b9f5c5e2aeffd5"),
    "LICENSE.txt": (7712, "0b4284c1f87029e67654c7953afa16279961632cf73dcfe33374c4c2f298fa35"),
    "USE_POLICY.md": (6021, "40e2777d7faa6beaf98400654170f414d8ab29b921b5163ad4ea0a1d39894201"),
    "model.safetensors": (2996982344, "e010146ce3209c8e1485021cbea5462f3f04461be924a066b6c0d80085b17957"),
}
ORIGIN_HOST = "huggingface.co"
ALLOWED_REDIRECT_SUFFIXES = (".huggingface.co", ".hf.co")
CHUNK = 1 << 20


def allowed_host(host: str | None) -> bool:
    if not host:
        return False
    host = host.lower()
    return host == ORIGIN_HOST or host.endswith(ALLOWED_REDIRECT_SUFFIXES)


class StripAuthRedirect(urllib.request.HTTPRedirectHandler):
    """Follow redirects only to Hugging Face hosts, without the token."""

    def redirect_request(self, req, fp, code, msg, headers, newurl):
        parsed = urllib.parse.urlsplit(newurl)
        if parsed.scheme != "https" or not allowed_host(parsed.hostname):
            raise urllib.error.HTTPError(newurl, code, "redirect to a host that is not allowed", headers, fp)
        new = super().redirect_request(req, fp, code, msg, headers, newurl)
        if new is not None and parsed.hostname.lower() != ORIGIN_HOST:
            for h in list(new.headers):
                if h.lower() == "authorization":
                    del new.headers[h]
            new.unredirected_hdrs.pop("Authorization", None)
        return new


def file_url(name: str) -> str:
    return f"https://{ORIGIN_HOST}/{REPO}/resolve/{REVISION}/{urllib.parse.quote(name)}"


def read_token(path: Path) -> str:
    raw = path.read_bytes().strip()
    if not raw or len(raw) > 4096 or any(c < 0x21 or c > 0x7E for c in raw):
        raise SystemExit("token file is empty or not a single printable token")
    return raw.decode("ascii")


def fetch(opener, name: str, token: str, dest: Path) -> None:
    size, want = FILES[name]
    req = urllib.request.Request(file_url(name), headers={"Authorization": f"Bearer {token}"})
    h = hashlib.sha256()
    got = 0
    tmp = dest.with_name(dest.name + ".part")
    try:
        with opener.open(req, timeout=120) as resp, open(tmp, "wb") as out:
            while True:
                block = resp.read(CHUNK)
                if not block:
                    break
                got += len(block)
                if got > size:
                    raise SystemExit(f"{name}: more than the pinned {size} bytes")
                h.update(block)
                out.write(block)
        if got != size:
            raise SystemExit(f"{name}: {got} bytes, pinned {size}")
        if h.hexdigest() != want:
            raise SystemExit(f"{name}: sha256 {h.hexdigest()} does not match the pin {want}")
        tmp.replace(dest)
    except urllib.error.HTTPError as e:
        # Never echo the request (it carries the token); the status is enough.
        raise SystemExit(f"{name}: HTTP {e.code} from Hugging Face (is the token approved for {REPO}?)") from None
    finally:
        tmp.unlink(missing_ok=True)


def verify_dir(out: Path) -> None:
    for name, (size, want) in FILES.items():
        p = out / name
        h = hashlib.sha256()
        with open(p, "rb") as f:
            for block in iter(lambda: f.read(CHUNK), b""):
                h.update(block)
        if p.stat().st_size != size or h.hexdigest() != want:
            raise SystemExit(f"{name}: does not match its pin after download")


def main(argv: list[str] | None = None) -> int:
    ap = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    ap.add_argument("--token-file", type=Path, required=True)
    ap.add_argument("--out", type=Path, required=True)
    args = ap.parse_args(argv)
    token = read_token(args.token_file)
    args.out.mkdir(parents=True, exist_ok=True)
    opener = urllib.request.build_opener(StripAuthRedirect())
    for name in FILES:
        fetch(opener, name, token, args.out / name)
        print(f"{name}: ok ({FILES[name][0]} bytes, sha256 {FILES[name][1]})")
    verify_dir(args.out)
    return 0


if __name__ == "__main__":
    sys.exit(main())
