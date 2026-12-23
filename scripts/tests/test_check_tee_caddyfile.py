#!/usr/bin/env python3
"""Tests for scripts/check_tee_caddyfile.py. No docker is run: the docker CLI is a stub."""
from __future__ import annotations

import contextlib
import io
import sys
import tempfile
import unittest
from pathlib import Path

REPO_ROOT = Path(__file__).resolve().parents[2]
sys.path.insert(0, str(REPO_ROOT / "scripts"))
import check_tee_caddyfile as ctf  # noqa: E402


def _run(argv: list[str]) -> tuple[int, str, str]:
    out, err = io.StringIO(), io.StringIO()
    with contextlib.redirect_stdout(out), contextlib.redirect_stderr(err):
        code = ctf.main(argv)
    return code, out.getvalue(), err.getvalue()


def _stub_docker(td: Path, exit_code: int) -> tuple[Path, Path, Path]:
    """A docker stand-in that records its arguments and the mounted Caddyfile."""
    log = td / "docker-args.txt"
    copy = td / "seen-Caddyfile"
    stub = td / "docker-stub"
    stub.write_text(
        "#!/usr/bin/env bash\n"
        f'printf \'%s\\n\' "$@" > "{log}"\n'
        'for a in "$@"; do case "$a" in *:/etc/caddy:ro) cat "${a%%:*}/Caddyfile" > "' + str(copy) + '" ;; esac; done\n'
        f'if [ {exit_code} -ne 0 ]; then echo "adapt: example parse error" >&2; fi\n'
        f"exit {exit_code}\n",
        encoding="utf-8",
    )
    stub.chmod(0o755)
    return stub, log, copy


class CheckTeeCaddyfileTest(unittest.TestCase):
    def test_committed_templates_render_without_placeholders(self) -> None:
        for compose in ctf.DEFAULT_COMPOSES:
            with self.subTest(compose.name):
                texts = []
                for key in ctf.template_keys(compose):
                    template, image = ctf.load_caddy(compose, key)
                    self.assertIn("@sha256:", image)
                    texts.append(ctf.render(template, compose.name))
                    self.assertNotIn("@@", texts[-1])
                self.assertEqual(sum("http://:8080 {" in text for text in texts), 1)
        self.assertEqual(ctf.template_keys(ctf.DEFAULT_COMPOSES[0]), ["caddyfile", "ops_caddyfile"])
        prod = ctf.render(ctf.load_caddy(ctf.DEFAULT_COMPOSES[0])[0])
        self.assertIn("tee-check.example.com:8443 {", prod)
        self.assertIn("import gateway_upstream", prod)

    def test_unknown_placeholder_is_refused(self) -> None:
        with self.assertRaises(ctf.CheckError):
            ctf.render("http://:8080 {\n    respond @@NEW_NAME@@\n}\n")

    def test_runs_caddy_adapt_in_the_pinned_image(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            stub, log, copy = _stub_docker(Path(tmp), 0)
            compose = ctf.DEFAULT_COMPOSES[0]
            code, out, err = _run(["--docker", str(stub), "--require-docker", "--compose", str(compose)])
            self.assertEqual(code, 0, err)
            self.assertIn("docker-compose.prod.yaml: parsed by caddy:", out)
            self.assertIn("docker-compose.prod.yaml (ops_caddyfile): parsed by caddy:", out)
            args = log.read_text(encoding="utf-8").splitlines()
            _, image = ctf.load_caddy(compose)
            self.assertEqual(args[:7], ["run", "--rm", "--network", "none", "--read-only", "--cap-drop", "ALL"])
            self.assertEqual(args[7:11], ["--cap-add", "NET_BIND_SERVICE", "--security-opt", "no-new-privileges"])
            self.assertEqual(args[-7:], ["caddy", image, "adapt", "--config", "/etc/caddy/Caddyfile",
                                         "--adapter", "caddyfile"])
            self.assertEqual(copy.read_text(encoding="utf-8"), ctf.render(ctf.load_caddy(compose, "ops_caddyfile")[0]))

    def test_adapt_failure_fails_the_check(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            stub, _, _ = _stub_docker(Path(tmp), 1)
            code, _, err = _run(["--docker", str(stub)])
            self.assertEqual(code, 1)
            self.assertIn("docker-compose.prod.yaml: caddy adapt failed (exit 1)", err)
            self.assertIn("docker-compose.standby.yaml: caddy adapt failed (exit 1)", err)
            self.assertIn("example parse error", err)

    def test_missing_docker_skips_or_fails(self) -> None:
        code, out, _ = _run(["--docker", "no-such-docker-binary-for-this-test"])
        self.assertEqual(code, 0)
        self.assertIn("SKIPPED", out)
        code, _, err = _run(["--docker", "no-such-docker-binary-for-this-test", "--require-docker"])
        self.assertEqual(code, 1)
        self.assertIn("--require-docker", err)

    def test_unpinned_image_or_missing_template_is_refused(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            bad = Path(tmp) / "compose.yaml"
            bad.write_text("x-malibu-templates:\n  caddyfile: |\n    http://:8080 {\n    }\n"
                           "services:\n  caddy:\n    image: caddy:latest\n", encoding="utf-8")
            code, _, err = _run(["--compose", str(bad)])
            self.assertEqual(code, 1)
            self.assertIn("not pinned by digest", err)
            bad.write_text("services: {}\n", encoding="utf-8")
            code, _, err = _run(["--compose", str(bad)])
            self.assertEqual(code, 1)
            self.assertIn("no x-malibu-templates.caddyfile", err)


if __name__ == "__main__":
    unittest.main()
