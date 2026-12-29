#!/usr/bin/env python3
"""Tests for scripts/check_tee_caddyfile.py. No docker is run: the docker CLI is a stub."""
from __future__ import annotations

import contextlib
import io
import json
import sys
import tempfile
import unittest
from pathlib import Path

REPO_ROOT = Path(__file__).resolve().parents[2]
sys.path.insert(0, str(REPO_ROOT / "scripts"))
import check_tee_caddyfile as ctf  # noqa: E402

# `caddy adapt` output of the committed prod Caddyfile, rendered with the
# example placeholder values, from Caddy v2.11.9 (the pinned image's version).
# Regenerate after a prod Caddyfile change: render it (ctf.render) and run
# `caddy adapt --adapter caddyfile` on it with that Caddy version.
ADAPTED_PROD = REPO_ROOT / "scripts" / "tests" / "fixtures" / "prod-caddyfile-adapted.json"
ADAPTED_OPS = REPO_ROOT / "scripts" / "tests" / "fixtures" / "prod-ops-caddyfile-adapted.json"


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
        'if grep -q "sg.api.malibu.tech" "' + str(copy) + '"; then cat "' + str(ADAPTED_PROD) + '"; '
        'elif grep -q "http://:8080 {" "' + str(copy) + '"; then cat "' + str(ADAPTED_OPS) + '"; else echo "{}"; fi\n'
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
        # The regional site is a literal hostname, rendered beside the TLS site.
        self.assertIn("sg.api.malibu.tech:8443 {", prod)
        self.assertIn("import malibu_regional_routes", prod)
        self.assertIn("import gateway_upstream", prod)
        self.assertIn("import gateway_upstream_regional", prod)
        self.assertIn("header_up -X-Malibu-Ingress", prod)
        self.assertIn("header_up X-Malibu-Ingress regional", prod)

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

    def test_adapted_prod_fixture_passes_and_matches_template(self) -> None:
        adapted = ADAPTED_PROD.read_text(encoding="utf-8")
        self.assertEqual(ctf.check_adapted_prod(adapted), [])
        # The fixture is the current template: its regional path list is the pinned one.
        self.assertIn(json.dumps(ctf.PROD_REGIONAL_GATEWAY_PATHS), json.dumps(json.loads(adapted)))

    def test_adapted_prod_mutations_fail(self) -> None:
        base = json.loads(ADAPTED_PROD.read_text(encoding="utf-8"))

        def mutate(fn):
            doc = json.loads(json.dumps(base))
            fn(doc)
            return ctf.check_adapted_prod(json.dumps(doc))

        def server(doc):
            return doc["apps"]["http"]["servers"]["srv0"]

        def regional(doc):
            return next(r for r in server(doc)["routes"] if r["match"] == [{"host": ["sg.api.malibu.tech"]}])

        def gateway_proxies(doc):
            return [h for h, _ in ctf._proxies(server(doc)["routes"])
                    if [u["dial"] for u in h["upstreams"]] == [ctf.PROD_GATEWAY_UPSTREAM]]

        def widen(doc):
            text = json.dumps(doc).replace('"/privacy"]', '"/privacy", "/v1/auth/*"]')
            doc.clear()
            doc.update(json.loads(text))

        def drop_regional_match(doc):
            def walk(node):
                if isinstance(node, dict):
                    if node.get("match") == [{"path": ctf.PROD_REGIONAL_GATEWAY_PATHS}]:
                        del node["match"]
                    for v in list(node.values()):
                        walk(v)
                elif isinstance(node, list):
                    for v in node:
                        walk(v)
            walk(regional(doc))

        cases = [
            ("strict_sni_host missing", lambda d: server(d).pop("strict_sni_host"), "strict_sni_host"),
            ("strict_sni_host false", lambda d: server(d).update(strict_sni_host=False), "strict_sni_host"),
            ("X-Real-IP not set", lambda d: gateway_proxies(d)[0]["headers"]["request"]["set"].pop("X-Real-Ip"),
             "X-Real-IP and X-Forwarded-For"),
            ("X-Real-IP replaced from a client header", lambda d: gateway_proxies(d)[0]["headers"]["request"].update(
                replace={"X-Real-Ip": [{"search_regexp": "^.*$", "replace": "{http.request.header.X-Spoof}"}]}),
             "X-Real-IP and X-Forwarded-For"),
            ("X-Real-IP deleted", lambda d: gateway_proxies(d)[0]["headers"]["request"]["delete"].append("X-Real-Ip"),
             "X-Real-IP and X-Forwarded-For"),
            ("X-Real-IP added", lambda d: gateway_proxies(d)[0]["headers"]["request"].update(
                add={"X-Real-Ip": ["1.2.3.4"]}), "X-Real-IP and X-Forwarded-For"),
            ("bare gateway proxy in error routes", lambda d: server(d).update(errors={"routes": [{"handle": [
                {"handler": "reverse_proxy", "upstreams": [{"dial": ctf.PROD_GATEWAY_UPSTREAM}]}]}]}),
             "X-Real-IP and X-Forwarded-For"),
            ("main site sets X-Malibu-Ingress", lambda d: gateway_proxies(d)[0]["headers"]["request"]["set"].update(
                {"X-Malibu-Ingress": ["regional"]}), "X-Malibu-Ingress stripped"),
            ("main site stops stripping X-Malibu-Ingress", lambda d: gateway_proxies(d)[0]["headers"]["request"]["delete"].remove(
                "X-Malibu-Ingress"), "X-Malibu-Ingress stripped"),
            ("regional site drops X-Malibu-Ingress", lambda d: gateway_proxies(d)[-1]["headers"]["request"]["set"].pop(
                "X-Malibu-Ingress"), "X-Malibu-Ingress=regional"),
            ("regional site sets wrong X-Malibu-Ingress", lambda d: gateway_proxies(d)[-1]["headers"]["request"]["set"].update(
                {"X-Malibu-Ingress": ["other"]}), "X-Malibu-Ingress=regional"),
            ("client X-Forwarded-For passed", lambda d: gateway_proxies(d)[-1]["headers"]["request"]["set"]
             .update({"X-Forwarded-For": ["{http.request.header.X-Forwarded-For}"]}), "X-Malibu-Ingress=regional"),
            ("internal header kept", lambda d: gateway_proxies(d)[0]["headers"]["request"]["delete"].pop(),
             "X-Real-IP and X-Forwarded-For"),
            ("regional allowlist widened", widen, "not exactly the PROD_REGIONAL_GATEWAY_PATHS"),
            ("regional path matcher dropped", drop_regional_match, "not exactly the PROD_REGIONAL_GATEWAY_PATHS"),
            ("route without host", lambda d: server(d)["routes"].append({"handle": []}), "single-host matcher"),
            ("regional route removed", lambda d: server(d)["routes"].remove(regional(d)),
             "exactly one sg.api.malibu.tech route"),
            ("second server", lambda d: d["apps"]["http"]["servers"].update(srv1={"listen": [":9000"]}),
             "exactly one server"),
            ("gateway by another address", lambda d: gateway_proxies(d)[0]["upstreams"][0].update(
                dial="[::ffff:172.30.250.3]:9443"), "only 172.30.250.3:9443 or the origin"),
            ("extra main-site gateway route", lambda d: next(r for r in server(d)["routes"] if r is not regional(d))
             ["handle"][0]["routes"].append({"match": [{"method": ["GET"]}], "handle": [json.loads(json.dumps(
                 gateway_proxies(d)[0]))]}), "adapted main site proxies"),
            ("origin route widened", lambda d: d.update(json.loads(json.dumps(d).replace(
                '"/ws/provider"]', '"/ws/provider", "/admin/*"]'))), "adapted main site proxies"),
        ]
        for label, fn, want in cases:
            with self.subTest(label):
                errs = mutate(fn)
                self.assertTrue(any(want in e for e in errs), errs)
        self.assertTrue(ctf.check_adapted_prod("not json"))

    def test_adapted_content_rules(self) -> None:
        self.assertEqual(ctf.check_adapted_content(ADAPTED_PROD.read_text(encoding="utf-8"), ADAPTED_PROD.name, allow_regional_proxy=True), [])
        self.assertEqual(ctf.check_adapted_content(ADAPTED_OPS.read_text(encoding="utf-8"), ADAPTED_OPS.name, allow_regional_proxy=False), [])
        # ops Caddyfile must reject the regional proxy header even if structurally valid.
        ops_with_reg = json.loads(ADAPTED_OPS.read_text(encoding="utf-8"))
        for h in ctf._handlers(ops_with_reg):
            if h.get("handler") == "reverse_proxy":
                h["headers"]["request"] = ctf.REGIONAL_GATEWAY_REQUEST_HEADERS
        self.assertTrue(ctf.check_adapted_content(json.dumps(ops_with_reg), ADAPTED_OPS.name, allow_regional_proxy=False))
        base = json.loads(ADAPTED_PROD.read_text(encoding="utf-8"))

        def mutate(fn):
            doc = json.loads(json.dumps(base))
            fn(doc)
            return ctf.check_adapted_content(json.dumps(doc), "prod", allow_regional_proxy=True)

        def srv(doc):
            return doc["apps"]["http"]["servers"]["srv0"]

        def handlers(doc, kind):
            return [h for h in ctf._handlers(doc) if h.get("handler") == kind]

        def text_sub(old, new):
            def fn(doc):
                t = json.dumps(doc)
                assert old in t, old
                doc.clear()
                doc.update(json.loads(t.replace(old, new, 1)))
            return fn

        cases = [
            ("file placeholder in the 404 body", lambda d: handlers(d, "static_response")[0].update(
                body="{file./etc/caddy/gateway.yaml}"), "placeholders outside"),
            ("env placeholder in a header", lambda d: handlers(d, "headers")[0]["response"]["set"].update(
                {"X-Trace": ["{env.HOME}"]}), "placeholders outside"),
            ("client header placeholder", lambda d: handlers(d, "headers")[0]["response"]["set"].update(
                {"X-Echo": ["{http.request.header.Authorization}"]}), "placeholders outside"),
            ("log to the network", lambda d: d["logging"]["logs"]["log0"].update(
                writer={"output": "net", "address": "tcp/198.51.100.1:9"}), "must write only to discard"),
            ("default log to a file", lambda d: d["logging"]["logs"]["default"].update(
                writer={"output": "file", "filename": "/tmp/x"}), "must write only to discard"),
            ("credentials logged", lambda d: srv(d)["logs"].update(should_log_credentials=True),
             "no credentials"),
            ("trusted proxies option", lambda d: srv(d).update(trusted_proxies={"source": "static"}),
             "server options outside"),
            ("file server handler", lambda d: handlers(d, "subroute")[0]["routes"].append(
                {"handle": [{"handler": "file_server", "root": "/etc"}]}), "'file_server' is not allowed"),
            ("gateway proxy rewrite", lambda d: [h for h in handlers(d, "reverse_proxy")
                                                 if h["upstreams"] == [{"dial": ctf.PROD_GATEWAY_UPSTREAM}]][0]
             .update(rewrite={"uri": "{http.request.header.X-Path}"}), "exactly the committed gateway_upstream"),
            ("gateway proxy handle_response", lambda d: [h for h in handlers(d, "reverse_proxy")
                                                         if h["upstreams"] == [{"dial": ctf.PROD_GATEWAY_UPSTREAM}]][-1]
             .update(handle_response=[{"routes": []}]), "exactly the committed gateway_upstream"),
            ("origin proxy without client cert", text_sub('"client_certificate_key_file": "/etc/caddy-mtls/client.key"',
                                                         '"client_certificate_key_file": "/tmp/k"'),
             "origin proxy differs"),
            ("static 200", lambda d: handlers(d, "static_response")[0].update(status_code=200),
             "only adapted static response"),
            ("admin on", lambda d: d.update(admin={"listen": "localhost:2019"}), "admin endpoint"),
            ("pki app", lambda d: d["apps"].update(pki={}), "only admin, logging"),
            ("PROXY protocol ignored", lambda d: srv(d)["listener_wrappers"][0].update(fallback_policy="IGNORE"),
             "options must be exactly"),
            ("h3 enabled", lambda d: srv(d).update(protocols=["h1", "h2", "h3"]), "options must be exactly"),
        ]
        for label, fn, want in cases:
            with self.subTest(label):
                errs = mutate(fn)
                self.assertTrue(any(want in e for e in errs), errs)
        tls_errs = ctf.check_adapted_prod(json.dumps(dict(base, apps=dict(base["apps"], tls={"automation": {
            "policies": [{"on_demand": True}]}}))))
        self.assertTrue(any("adapted tls app must be exactly" in e for e in tls_errs), tls_errs)

    def test_adapted_prod_errors_fail_main(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            bad = Path(tmp) / "adapted.json"
            doc = json.loads(ADAPTED_PROD.read_text(encoding="utf-8"))
            doc["apps"]["http"]["servers"]["srv0"].pop("strict_sni_host")
            bad.write_text(json.dumps(doc), encoding="utf-8")
            stub, _, _ = _stub_docker(Path(tmp), 0)
            stub.write_text(stub.read_text(encoding="utf-8").replace(str(ADAPTED_PROD), str(bad)), encoding="utf-8")
            code, _, err = _run(["--docker", str(stub), "--require-docker", "--compose", str(ctf.DEFAULT_COMPOSES[0])])
            self.assertEqual(code, 1)
            self.assertIn("must set strict_sni_host", err)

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
