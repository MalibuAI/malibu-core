#!/usr/bin/env python3
"""Parse the TEE Caddyfile templates with the Caddy image the compose pins.

scripts/check_tee_compose.py reads the Caddyfile template as text. This check
hands the rendered file to the real Caddy: it fills the template's @@NAME@@
placeholders with fixed example values, the way config-init fills them from
the env file, and runs `caddy adapt` in the pinned image, without network and
without any secret. A file that Caddy cannot parse fails here, before a deploy.

    python3 scripts/check_tee_caddyfile.py                  # prod and standby
    python3 scripts/check_tee_caddyfile.py --require-docker  # CI: no skip

Exit 0: every file parsed, or docker is not available and --require-docker
was not given (a line says that the check was skipped). Exit 1: a file did
not parse, or the check could not run and --require-docker was given.

`caddy adapt` checks the syntax, the snippet imports, the matchers and the
directives. It does not load certificates or open listeners, so it does not
replace a request test against a running proxy.
"""
from __future__ import annotations

import argparse
import os
import shutil
import subprocess
import sys
import tempfile
from pathlib import Path

import yaml

REPO_ROOT = Path(__file__).resolve().parents[1]
DEFAULT_COMPOSES = (
    REPO_ROOT / "deploy" / "tee" / "docker-compose.prod.yaml",
    REPO_ROOT / "deploy" / "tee" / "docker-compose.standby.yaml",
)
# Example values for the placeholders config-init fills in the Caddyfile.
PLACEHOLDERS = {
    "@@TLS_DOMAIN@@": "tee-check.example.com",
    "@@UPSTREAM_ORIGIN_URL@@": "https://origin.example.com",
}
ADAPT_TIMEOUT_S = 300


class CheckError(Exception):
    pass


def load_caddy(compose_path: Path, key: str = "caddyfile") -> tuple[str, str]:
    """One Caddyfile template and the pinned Caddy image of one compose file."""
    try:
        doc = yaml.safe_load(compose_path.read_text(encoding="utf-8"))
    except (OSError, yaml.YAMLError) as exc:
        raise CheckError(f"{compose_path.name}: cannot read: {type(exc).__name__}") from exc
    try:
        template = doc["x-malibu-templates"][key]
        image = doc["services"]["caddy"]["image"]
    except (KeyError, TypeError) as exc:
        raise CheckError(f"{compose_path.name}: no x-malibu-templates.{key} or services.caddy.image") from exc
    if not isinstance(template, str) or not isinstance(image, str):
        raise CheckError(f"{compose_path.name}: caddyfile template and caddy image must be strings")
    if "@sha256:" not in image:
        raise CheckError(f"{compose_path.name}: the caddy image is not pinned by digest")
    return template, image


def template_keys(compose_path: Path) -> list[str]:
    """Every Caddyfile template of one compose file; "caddyfile" is always one."""
    try:
        doc = yaml.safe_load(compose_path.read_text(encoding="utf-8"))
        names = {k for k in doc["x-malibu-templates"] if isinstance(k, str) and k.endswith("caddyfile")}
    except (OSError, yaml.YAMLError, KeyError, TypeError):
        names = set()
    return ["caddyfile", *sorted(names - {"caddyfile"})]


def render(template: str, label: str = "Caddyfile") -> str:
    """Fill the placeholders; like config-init, refuse a file that still has one."""
    text = template
    for name, value in PLACEHOLDERS.items():
        text = text.replace(name, value)
    if "@@" in text:
        raise CheckError(f"{label}: unrendered placeholder in Caddyfile")
    return text


def adapt(rendered: str, image: str, docker: str, label: str) -> None:
    """Run `caddy adapt` on the rendered file inside the pinned image."""
    with tempfile.TemporaryDirectory(prefix="tee-caddyfile-") as tmp:
        # The file holds example values only; the container user must read it.
        os.chmod(tmp, 0o755)
        path = Path(tmp) / "Caddyfile"
        path.write_text(rendered, encoding="utf-8")
        os.chmod(path, 0o644)
        cmd = [
            docker, "run", "--rm", "--network", "none", "--read-only", "--cap-drop", "ALL",
            # The caddy binary carries a bind-service file capability and does not
            # start without it in the bounding set.
            "--cap-add", "NET_BIND_SERVICE", "--security-opt", "no-new-privileges",
            "-v", f"{tmp}:/etc/caddy:ro", "--entrypoint", "caddy", image,
            "adapt", "--config", "/etc/caddy/Caddyfile", "--adapter", "caddyfile",
        ]
        try:
            proc = subprocess.run(cmd, stdout=subprocess.DEVNULL, stderr=subprocess.PIPE, text=True,
                                  timeout=ADAPT_TIMEOUT_S, check=False)
        except (OSError, subprocess.TimeoutExpired) as exc:
            raise CheckError(f"{label}: could not run caddy adapt: {type(exc).__name__}") from exc
    if proc.returncode != 0:
        tail = "\n".join(proc.stderr.strip().splitlines()[-8:])
        raise CheckError(f"{label}: caddy adapt failed (exit {proc.returncode}):\n{tail}")


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__.split("\n\n")[0])
    parser.add_argument("--compose", action="append", type=Path, default=None,
                        help="Compose file to check (repeatable; default: prod and standby)")
    parser.add_argument("--docker", default="docker", help="Docker CLI executable (default: docker)")
    parser.add_argument("--require-docker", action="store_true",
                        help="Fail instead of skipping when docker is not available")
    args = parser.parse_args(argv)
    composes = args.compose or list(DEFAULT_COMPOSES)

    try:
        rendered = []
        for compose in composes:
            for key in template_keys(compose):
                template, image = load_caddy(compose, key)
                name = compose.name if key == "caddyfile" else f"{compose.name} ({key})"
                rendered.append((name, render(template, name), image))
    except CheckError as exc:
        print(f"check_tee_caddyfile: {exc}", file=sys.stderr)
        return 1

    docker = shutil.which(args.docker)
    if docker is None:
        if args.require_docker:
            print(f"check_tee_caddyfile: {args.docker} not found and --require-docker was given", file=sys.stderr)
            return 1
        print(f"check_tee_caddyfile: SKIPPED, {args.docker} not found; the Caddyfile was not parsed by Caddy")
        return 0

    failed = False
    for name, text, image in rendered:
        try:
            adapt(text, image, docker, name)
        except CheckError as exc:
            print(f"check_tee_caddyfile: {exc}", file=sys.stderr)
            failed = True
        else:
            print(f"check_tee_caddyfile: {name}: parsed by {image.split('@', 1)[0]}")
    return 1 if failed else 0


if __name__ == "__main__":
    sys.exit(main())
