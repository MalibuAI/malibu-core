import base64
import contextlib
import hashlib
import importlib.util
import io
import json
import os
import pathlib
import random
import tempfile
import unittest

ROOT = pathlib.Path(__file__).resolve().parents[2]
spec = importlib.util.spec_from_file_location("check_env_file", ROOT / "deploy/tee/check_env_file.py")
mod = importlib.util.module_from_spec(spec)
spec.loader.exec_module(mod)

COMPOSE = "a: ${FOO:?required}\nb: ${MALIBU_SUPPORT_AGENT_TOKEN:?required}\nc: ${MALIBU_SUPPORT_WEBHOOK_URL:?required}\nd: ${OPT:-}\n"
TOK = "x" * 32


class CheckEnvFileTest(unittest.TestCase):
    def test_ok(self):
        req, errs = mod.check(COMPOSE, f"FOO=1\nMALIBU_SUPPORT_AGENT_TOKEN={TOK}\nMALIBU_SUPPORT_WEBHOOK_URL=https://h.test/x\n")
        self.assertEqual(errs, [])
        self.assertEqual(len(req), 3)

    def test_missing_empty_short_and_http(self):
        _, errs = mod.check(COMPOSE, 'FOO=""\nMALIBU_SUPPORT_AGENT_TOKEN=short\nMALIBU_SUPPORT_WEBHOOK_URL=http://h.test\n')
        self.assertEqual(len(errs), 3)

    def test_url_needs_host_no_userinfo(self):
        for bad in ("https://<worker-url>/x", "https://", "https://u:p@h.test/x", "https://h.test/x#f"):
            _, errs = mod.check(COMPOSE, f"FOO=1\nMALIBU_SUPPORT_AGENT_TOKEN={TOK}\nMALIBU_SUPPORT_WEBHOOK_URL={bad}\n")
            # "#f" also reads differently for the deploy tooling (it cuts at #).
            self.assertEqual(len(errs), 2 if "#" in bad else 1, bad)

    def test_inline_comment_and_other_required_forms(self):
        compose = "a: ${FOO:?}\nb: ${BAR?must set}\nc: ${MALIBU_SUPPORT_AGENT_TOKEN:?required}\n"
        req, errs = mod.check(compose, "FOO=1\nBAR=2\nMALIBU_SUPPORT_AGENT_TOKEN=short # " + "x" * 40 + "\n")
        self.assertEqual(sorted(req), ["BAR", "FOO", "MALIBU_SUPPORT_AGENT_TOKEN"])
        self.assertEqual(len(errs), 1)

    def test_values_never_printed(self):
        _, errs = mod.check(COMPOSE, "MALIBU_SUPPORT_AGENT_TOKEN=secretvalue\n")
        self.assertFalse(any("secretvalue" in e for e in errs))

    def test_prod_compose_names_include_support(self):
        req, _ = mod.check((ROOT / "deploy/tee/docker-compose.prod.yaml").read_text(), "")
        for n in (
            "MALIBU_SUPPORT_WEBHOOK_URL",
            "MALIBU_SUPPORT_WEBHOOK_SECRET",
            "MALIBU_SUPPORT_AGENT_TOKEN",
            "MALIBU_SUPPORT_APPROVER_TOKEN",
            "MALIBU_SUPPORT_GRANT_TOKEN",
        ):
            self.assertIn(n, req)

    def test_approver_token_min_bytes(self):
        compose = "a: ${MALIBU_SUPPORT_APPROVER_TOKEN:?required}\n"
        _, errs = mod.check(compose, "MALIBU_SUPPORT_APPROVER_TOKEN=short\n")
        self.assertEqual(len(errs), 1)
        _, errs = mod.check(compose, f"MALIBU_SUPPORT_APPROVER_TOKEN={TOK}\n")
        self.assertEqual(errs, [])

    def test_grant_token_min_bytes_missing_and_distinct(self):
        for path in ("deploy/tee/docker-compose.prod.yaml", "deploy/tee/docker-compose.standby.yaml"):
            req, _ = mod.check((ROOT / path).read_text(), "")
            self.assertIn("MALIBU_SUPPORT_GRANT_TOKEN", req, path)
        scoped = ("GATEWAY_ADMIN_KEY", "GATEWAY_REPLICATION_KEY", "GATEWAY_ADMIN_READ_KEY")
        distinct = (
            "MALIBU_SUPPORT_AGENT_TOKEN",
            "MALIBU_SUPPORT_APPROVER_TOKEN",
            "MALIBU_SUPPORT_WEBHOOK_SECRET",
            "MACPROVIDER_KEY_HASH_SECRET",
            "COORDINATOR_OPERATOR_KEY",
            "COORDINATOR_SERVICE_TOKEN",
            "COORDINATOR_PAYOUT_TOKEN",
        )
        req_names = ("MALIBU_SUPPORT_GRANT_TOKEN", *scoped, *(n for n in distinct if n != "COORDINATOR_PAYOUT_TOKEN"))
        compose = ("".join(f"{n}: ${{{n}:?required}}\n" for n in req_names)
                   + "COORDINATOR_PAYOUT_TOKEN: ${COORDINATOR_PAYOUT_TOKEN:-}\n")
        vals = {n: hashlib.sha256(n.encode()).hexdigest() for n in ("MALIBU_SUPPORT_GRANT_TOKEN", *scoped, *distinct)}

        def errs_for(drop=(), **over):
            merged = {k: v for k, v in {**vals, **over}.items() if k not in drop}
            return mod.check(compose, "".join(f"{k}={v}\n" for k, v in merged.items()))[1]

        self.assertEqual(errs_for(), [])
        self.assertEqual(errs_for(drop=("MALIBU_SUPPORT_GRANT_TOKEN",)),
                         ["MALIBU_SUPPORT_GRANT_TOKEN: missing or empty"])
        self.assertEqual(errs_for(MALIBU_SUPPORT_GRANT_TOKEN="short"),
                         ["MALIBU_SUPPORT_GRANT_TOKEN: shorter than 32 bytes"])
        self.assertEqual(errs_for(MALIBU_SUPPORT_GRANT_TOKEN='"' + "g" * 30 + '"'),
                         ["MALIBU_SUPPORT_GRANT_TOKEN: shorter than 32 bytes"])
        for other in distinct:
            errs = errs_for(MALIBU_SUPPORT_GRANT_TOKEN=vals[other])
            self.assertIn(f"MALIBU_SUPPORT_GRANT_TOKEN: must differ from {other}", errs, other)
            self.assertFalse(any(vals[other] in e for e in errs), other)
        # Whitespace-equivalent collision matches Go's TrimSpace check.
        self.assertIn(
            "MALIBU_SUPPORT_GRANT_TOKEN: must differ from MALIBU_SUPPORT_APPROVER_TOKEN",
            errs_for(MALIBU_SUPPORT_GRANT_TOKEN='" ' + vals["MALIBU_SUPPORT_APPROVER_TOKEN"] + ' "'),
        )
        for key in scoped:
            self.assertEqual(errs_for(MALIBU_SUPPORT_GRANT_TOKEN=vals[key]),
                             [f"{key}: must differ from MALIBU_SUPPORT_GRANT_TOKEN"], key)

    def test_operator_keys_min_bytes_and_distinct(self):
        names = ("GATEWAY_ADMIN_KEY", "GATEWAY_REPLICATION_KEY", "GATEWAY_ADMIN_READ_KEY")
        for path in ("deploy/tee/docker-compose.prod.yaml", "deploy/tee/docker-compose.standby.yaml"):
            req, _ = mod.check((ROOT / path).read_text(), "")
            for n in names:
                self.assertIn(n, req, path)
        compose = "".join(f"{n}: ${{{n}:?required}}\n" for n in ("COORDINATOR_OPERATOR_KEY", *names))
        vals = {"COORDINATOR_OPERATOR_KEY": "c" * 32, "GATEWAY_ADMIN_KEY": "a" * 32,
                "GATEWAY_REPLICATION_KEY": "r" * 32, "GATEWAY_ADMIN_READ_KEY": "m" * 32}

        def errs_for(**over):
            merged = {**vals, **over}
            return mod.check(compose, "".join(f"{k}={v}\n" for k, v in merged.items()))[1]

        self.assertEqual(errs_for(), [])
        for n in names:
            self.assertEqual(errs_for(**{n: "short"}), [f"{n}: shorter than 32 bytes"])
        self.assertEqual(errs_for(GATEWAY_REPLICATION_KEY="a" * 32),
                         ["GATEWAY_REPLICATION_KEY: must differ from GATEWAY_ADMIN_KEY"])
        self.assertEqual(errs_for(GATEWAY_ADMIN_READ_KEY='"' + "c" * 32 + '"'),
                         ["GATEWAY_ADMIN_READ_KEY: must differ from COORDINATOR_OPERATOR_KEY"])
        self.assertEqual(errs_for(GATEWAY_ADMIN_KEY="c" * 32),
                         ["GATEWAY_ADMIN_KEY: must differ from COORDINATOR_OPERATOR_KEY"])
        self.assertFalse(any("c" * 32 in e for e in errs_for(GATEWAY_ADMIN_KEY="c" * 32)))

    def test_operator_keys_differ_from_service_and_support_tokens(self):
        scoped = ("GATEWAY_ADMIN_KEY", "GATEWAY_REPLICATION_KEY", "GATEWAY_ADMIN_READ_KEY")
        others = ("COORDINATOR_OPERATOR_KEY", "COORDINATOR_SERVICE_TOKEN", "MALIBU_SUPPORT_AGENT_TOKEN",
                  "MALIBU_SUPPORT_APPROVER_TOKEN", "MALIBU_SUPPORT_GRANT_TOKEN")
        compose = "".join(f"{n}: ${{{n}:?required}}\n" for n in (*others, *scoped))
        vals = {n: f"{i:02d}" * 16 for i, n in enumerate((*others, *scoped))}

        def errs_for(**over):
            merged = {**vals, **over}
            return mod.check(compose, "".join(f"{k}={v}\n" for k, v in merged.items()))[1]

        self.assertEqual(errs_for(), [])
        for key in scoped:
            for other in others:
                self.assertEqual(errs_for(**{key: vals[other]}), [f"{key}: must differ from {other}"], (key, other))
        # Pairs the gateway does not compare for the scoped keys stay out of this check.
        self.assertEqual(errs_for(MALIBU_SUPPORT_AGENT_TOKEN=vals["COORDINATOR_OPERATOR_KEY"]), [])

    def test_min_bytes_counts_the_unquoted_value(self):
        for name in ("GATEWAY_ADMIN_KEY", "MALIBU_SUPPORT_APPROVER_TOKEN", "MALIBU_SUPPORT_GRANT_TOKEN"):
            compose = f"a: ${{{name}:?required}}\n"
            for quote in ('"', "'"):
                _, errs = mod.check(compose, f"{name}={quote}{'k' * 30}{quote}\n")
                self.assertEqual(errs, [f"{name}: shorter than 32 bytes"], (name, quote))
                _, errs = mod.check(compose, f"{name}={quote}{'k' * 32}{quote}\n")
                self.assertEqual(errs, [], (name, quote))

    def test_rejects_forbidden_peer_seed_envs(self):
        for bad in ("MACPROVIDER_GATEWAY_PEER_KEY_SEED", "MACPROVIDER_GATEWAY_PEER_KEY_SEED_PREVIOUS"):
            _, errs = mod.check("a: ${FOO:?required}\n", f"FOO=1\n{bad}=" + "07" * 32 + "\n")
            self.assertTrue(any(bad in e and "forbidden" in e for e in errs), errs)
            # Duplicate-key overwrite and export\t bypass attempts must fail.
            _, errs2 = mod.check("a: ${FOO:?required}\n", f"FOO=1\nexport\t{bad}=" + "07" * 32 + f"\n{bad}=\n")
            self.assertTrue(any(bad in e and "forbidden" in e for e in errs2), errs2)

    def test_attested_prod_env(self):
        policy = b'{"version": 1, "models": ["Org/M-Up"]}'
        compose = ("    image: ghcr.io/malibuai/malibu-core-tee-router-attested@sha256:" + "5" * 64 + "\n"
                   f'      TEE_ROUTER_UPSTREAM_POLICY_SHA256: "{hashlib.sha256(policy).hexdigest()}"\n'
                   "      A: ${TEE_ROUTER_UPSTREAM_POLICY_B64:?required}\n"
                   "      B: ${ROUTER_BACKEND_MODELS_YAML_B64:?required}\n"
                   f"      {mod.SEALED_ROUTE_GUARD}\n")
        enc = lambda b: base64.b64encode(b).decode()  # noqa: E731
        route = (b"  models:\n    - id: m\n      upstream_id: org/m-up\n      ehbp_upstream_url: http://127.0.0.1:18443\n"
                 b"    - id: plain\n      upstream_id: other/x\n")
        good = {"TEE_ROUTER_UPSTREAM_POLICY_B64": enc(policy), "ROUTER_BACKEND_MODELS_YAML_B64": enc(route),
                "DSTACK_DOCKER_REGISTRY": "ghcr.io", "DSTACK_DOCKER_USERNAME": "u", "DSTACK_DOCKER_PASSWORD": "pw-value"}

        def errs_for(drop=(), **over):
            env = {k: v for k, v in {**good, **over}.items() if k not in drop}
            return mod.check(compose, "".join(f"{k}={v}\n" for k, v in env.items()))[1]

        self.assertEqual(errs_for(), [])
        # A sealed route whose backend model is outside the policy is dead.
        stray = route + b"    - id: q\n      upstream_id: other/q\n      ehbp_upstream_url: http://127.0.0.1:18443\n"
        errs = errs_for(ROUTER_BACKEND_MODELS_YAML_B64=enc(stray))
        self.assertEqual(len(errs), 1, errs)
        self.assertIn("sealed route 'q'", errs[0])
        self.assertNotIn("other/q", errs[0])
        flow = b"  models:\n    - {id: q, upstream_id: other/q, ehbp_upstream_url: http://127.0.0.1:18443}\n"
        errs = errs_for(ROUTER_BACKEND_MODELS_YAML_B64=enc(flow))
        self.assertTrue(any("every ehbp_upstream_url must be" in e for e in errs), errs)
        no_up = b"  models:\n    - id: Org/M-Up\n      ehbp_upstream_url: http://127.0.0.1:18443\n"
        self.assertEqual(errs_for(ROUTER_BACKEND_MODELS_YAML_B64=enc(no_up)), [])
        cases = [
            ("DSTACK_DOCKER_REGISTRY", dict(drop=("DSTACK_DOCKER_REGISTRY",))),
            ("DSTACK_DOCKER_REGISTRY", dict(DSTACK_DOCKER_REGISTRY="https://ghcr.io")),
            ("DSTACK_DOCKER_USERNAME", dict(drop=("DSTACK_DOCKER_USERNAME",))),
            ("DSTACK_DOCKER_PASSWORD", dict(DSTACK_DOCKER_PASSWORD="")),
            ("TEE_ROUTER_UPSTREAM_URL", dict(TEE_ROUTER_UPSTREAM_URL="")),
            ("TEE_ROUTER_UPSTREAM_POLICY_B64", dict(TEE_ROUTER_UPSTREAM_POLICY_B64=enc(b"{}"))),
            ("TEE_ROUTER_UPSTREAM_POLICY_B64", dict(TEE_ROUTER_UPSTREAM_POLICY_B64="not base64")),
        ]
        for bad in (b"https://other.test", b"http://127.0.0.1:18443/x", b'"http://127.0.0.1:18443"'):
            cases.append(("ROUTER_BACKEND_MODELS_YAML_B64",
                          dict(ROUTER_BACKEND_MODELS_YAML_B64=enc(route.replace(b"http://127.0.0.1:18443", bad)))))
        cases.append(("ROUTER_BACKEND_MODELS_YAML_B64",
                      dict(ROUTER_BACKEND_MODELS_YAML_B64=enc(b'  models: [{"ehbp\\x5fupstream_url": x}]\n'))))
        cases.append(("ROUTER_BACKEND_MODELS_YAML_B64",
                      dict(ROUTER_BACKEND_MODELS_YAML_B64=enc(b"  snapshot_path: /x\n"))))
        cases.append(("ROUTER_BACKEND_MODELS_YAML_B64",
                      dict(ROUTER_BACKEND_MODELS_YAML_B64=enc(route + b"  x: []\rexplorer: {}\n"))))
        cases.append(("ROUTER_BACKEND_MODELS_YAML_B64",
                      dict(ROUTER_BACKEND_MODELS_YAML_B64=enc(b"models:\n  - id: a\n"))))
        cases.append(("ROUTER_BACKEND_MODELS_YAML_B64",
                      dict(ROUTER_BACKEND_MODELS_YAML_B64=enc(route + b"    - id: \"@@X@@\"\n"))))
        cases.append(("ROUTER_BACKEND_MODELS_YAML_B64",
                      dict(ROUTER_BACKEND_MODELS_YAML_B64=enc(b"  models:\n    - &a {id: m}\n"))))
        for name, kw in cases:
            with self.subTest(name=name, kw=sorted(kw)):
                errs = errs_for(**kw)
                self.assertEqual(len(errs), 1, errs)
                self.assertTrue(errs[0].startswith(name), errs)
                self.assertNotIn("pw-value", errs[0])
        self.assertIn(mod.SEALED_ROUTE_GUARD, (ROOT / "deploy/tee/docker-compose.prod.yaml").read_text())
        # The plain (rollback) form asks only for the fragment rules.
        plain = "      B: ${ROUTER_BACKEND_MODELS_YAML_B64:?required}\n" + mod.SEALED_ROUTE_GUARD + "\n"
        moved = enc(route.replace(b"127.0.0.1", b"other.test"))
        self.assertEqual(len(mod.check(plain, f"ROUTER_BACKEND_MODELS_YAML_B64={moved}\n")[1]), 1)
        self.assertEqual(mod.check("      A: ${FOO:?required}\n", "FOO=1\nTEE_ROUTER_UPSTREAM_URL=https://h.test\n")[1], [])



    def test_optional_payout_token(self):
        compose = ("COORDINATOR_SERVICE_TOKEN: ${COORDINATOR_SERVICE_TOKEN:?required}\n"
                   "COORDINATOR_PAYOUT_TOKEN: ${COORDINATOR_PAYOUT_TOKEN:-}\n")
        svc = "s" * 32
        good = "0123456789abcdef" * 4

        def errs_for(extra):
            return mod.check(compose, f"COORDINATOR_SERVICE_TOKEN={svc}\n{extra}")[1]

        self.assertEqual(errs_for("COORDINATOR_PAYOUT_TOKEN=\n"), [])
        self.assertEqual(errs_for(f"COORDINATOR_PAYOUT_TOKEN={good}\n"), [])
        self.assertEqual(errs_for(f"COORDINATOR_PAYOUT_TOKEN={'p' * 32}\n"),
                         ["COORDINATOR_PAYOUT_TOKEN: too repetitive (generate it with openssl rand -hex 32)"])
        # Differs from every other value in the file, not only gateway credentials.
        self.assertEqual(errs_for(f"MALIBU_ROUTER_API_KEY={good}\nCOORDINATOR_PAYOUT_TOKEN={good}\n"),
                         ["COORDINATOR_PAYOUT_TOKEN: must differ from MALIBU_ROUTER_API_KEY"])
        self.assertEqual(errs_for(""), ["COORDINATOR_PAYOUT_TOKEN: missing (keep the name in the env file; an empty value is allowed)"])
        self.assertEqual(errs_for("COORDINATOR_PAYOUT_TOKEN=short\n"), ["COORDINATOR_PAYOUT_TOKEN: shorter than 32 bytes"])
        errs = errs_for(f"COORDINATOR_PAYOUT_TOKEN={svc}\n")
        self.assertEqual(errs, ["COORDINATOR_PAYOUT_TOKEN: too repetitive (generate it with openssl rand -hex 32)",
                                "COORDINATOR_PAYOUT_TOKEN: must differ from COORDINATOR_SERVICE_TOKEN"])
        self.assertFalse(any(svc in e for e in errs))
        # Not checked when the compose file has no such reference.
        self.assertEqual(mod.check("A: ${A:?required}\n", "A=1\n")[1], [])
        for path in ("deploy/tee/docker-compose.prod.yaml", "deploy/tee/docker-compose.standby.yaml",
                     "deploy/tee/docker-compose.staging.yaml"):
            self.assertIn("${COORDINATOR_PAYOUT_TOKEN:-}", (ROOT / path).read_text(), path)

    def test_optional_relay_buyer_ref(self):
        compose = ("MALIBU_RELAY_BASE_URLS: ${MALIBU_RELAY_BASE_URLS:-}\n"
                   "MALIBU_RELAY_BUYER_REF_SECRET: ${MALIBU_RELAY_BUYER_REF_SECRET:-}\n")
        hexsecret = "0123456789abcdef" * 4
        b64secret = "Zm9vYmFyYmF6cXV4LXRlc3Qtb25seS1zZWNyZXQtdjE"  # 43 base64url chars
        base = "https://relay.example/_relay/video"
        secret_msg = ("MALIBU_RELAY_BUYER_REF_SECRET: the TEE rule is 64 hex characters or at least 43 base64url "
                      "characters, stricter than the gateway's own check; generate one with openssl rand -hex 32")

        def errs_for(env):
            return mod.check(compose, env)[1]

        self.assertEqual(errs_for("MALIBU_RELAY_BASE_URLS=\nMALIBU_RELAY_BUYER_REF_SECRET=\n"), [])
        for secret in (hexsecret, hexsecret.upper(), b64secret):
            self.assertEqual(errs_for(f"MALIBU_RELAY_BASE_URLS={base}, https://relay2.example/_relay/video\n"
                                      f"MALIBU_RELAY_BUYER_REF_SECRET={secret}\n"), [], secret)
        self.assertEqual(errs_for("MALIBU_RELAY_BUYER_REF_SECRET=\n"),
                         ["MALIBU_RELAY_BASE_URLS: missing (keep the name in the env file; an empty value is allowed)"])
        self.assertEqual(errs_for("MALIBU_RELAY_BASE_URLS=\n"),
                         ["MALIBU_RELAY_BUYER_REF_SECRET: missing (keep the name in the env file; an empty value is allowed)"])
        for bad in ("http://relay.example/_relay/video", base + "?k=1", "https://u:p@relay.example/x", "relay.example/x"):
            errs = errs_for(f"MALIBU_RELAY_BASE_URLS={base},{bad}\nMALIBU_RELAY_BUYER_REF_SECRET=\n")
            self.assertEqual(errs, ["MALIBU_RELAY_BASE_URLS: entry 2 must be an absolute https URL without userinfo, query or fragment"], bad)
        # Duplicates after the gateway's normalization stop it from booting.
        for dup in (base + "/", "HTTPS://Relay.Example:443/_relay/video"):
            self.assertEqual(errs_for(f"MALIBU_RELAY_BASE_URLS={base},{dup}\nMALIBU_RELAY_BUYER_REF_SECRET=\n"),
                             ["MALIBU_RELAY_BASE_URLS: entry 2 repeats an earlier base (after normalization); the gateway refuses to start"], dup)
        # Valid random hex is accepted (no entropy heuristic); other shapes are not.
        for bad in ("0" * 64, hexsecret[:42] + "+", b64secret[:42], b64secret + "=", "a b" * 22,
                    "'" + hexsecret + " '"):
            self.assertEqual(errs_for(f"MALIBU_RELAY_BASE_URLS=\nMALIBU_RELAY_BUYER_REF_SECRET={bad}\n"), [secret_msg], bad)
        errs = errs_for(f"MALIBU_ROUTER_API_KEY={hexsecret}\nMALIBU_RELAY_BASE_URLS=\nMALIBU_RELAY_BUYER_REF_SECRET={hexsecret}\n")
        self.assertEqual(errs, ["MALIBU_RELAY_BUYER_REF_SECRET: must differ from MALIBU_ROUTER_API_KEY"])
        self.assertFalse(any(hexsecret in e for e in errs))
        # buyer_ref: true in the models fragment needs both values.
        frag = base64.b64encode(b"  video_models:\n    - id: org/vid\n      buyer_ref: true\n").decode()
        need = ("ROUTER_BACKEND_MODELS_YAML_B64: a video model sets buyer_ref: true, so MALIBU_RELAY_BASE_URLS and "
                "MALIBU_RELAY_BUYER_REF_SECRET must both be set and valid; the gateway refuses to start otherwise")
        self.assertEqual(errs_for(f"ROUTER_BACKEND_MODELS_YAML_B64={frag}\nMALIBU_RELAY_BASE_URLS=\nMALIBU_RELAY_BUYER_REF_SECRET={hexsecret}\n"), [need])
        self.assertEqual(errs_for(f"ROUTER_BACKEND_MODELS_YAML_B64={frag}\nMALIBU_RELAY_BASE_URLS={base}\nMALIBU_RELAY_BUYER_REF_SECRET=\n"), [need])
        self.assertEqual(errs_for(f"ROUTER_BACKEND_MODELS_YAML_B64={frag}\nMALIBU_RELAY_BASE_URLS={base}\nMALIBU_RELAY_BUYER_REF_SECRET={hexsecret}\n"), [])
        # Not checked when the compose file has no such reference.
        self.assertEqual(mod.check("A: ${A:?required}\n", "A=1\n")[1], [])
        for path in ("deploy/tee/docker-compose.prod.yaml", "deploy/tee/docker-compose.standby.yaml"):
            text = (ROOT / path).read_text()
            self.assertIn("${MALIBU_RELAY_BASE_URLS:-}", text, path)
            self.assertIn("${MALIBU_RELAY_BUYER_REF_SECRET:-}", text, path)
            self.assertIn("grep -Eq 'video_relay_base_urls|video_buyer_ref_secret' /tmp/models.yaml", text, path)

    def test_relay_buyer_ref_fragment_base_must_be_listed(self):
        compose = ("MALIBU_RELAY_BASE_URLS: ${MALIBU_RELAY_BASE_URLS:-}\n"
                   "MALIBU_RELAY_BUYER_REF_SECRET: ${MALIBU_RELAY_BUYER_REF_SECRET:-}\n")
        secret = "0123456789abcdef" * 4
        base = "https://relay.example/_relay/video"
        listed = f"MALIBU_RELAY_BASE_URLS={base}\nMALIBU_RELAY_BUYER_REF_SECRET={secret}\n"
        not_listed = ["ROUTER_BACKEND_MODELS_YAML_B64: buyer_ref model 1 has a base_url that is not in "
                      "MALIBU_RELAY_BASE_URLS; the gateway refuses to start"]

        def errs(fragment, extra=""):
            frag = base64.b64encode(fragment.encode()).decode()
            return mod.check(compose, f"ROUTER_BACKEND_MODELS_YAML_B64={frag}\n{listed}{extra}")[1]

        block = "  video_models:\n    - id: org/vid\n      base_url: {b}\n      buyer_ref: true\n"
        self.assertEqual(errs(block.format(b=base + "/")), [])
        self.assertEqual(errs(block.format(b="https://other.example/_relay/video")), not_listed)
        # No base_url: the model uses router_backend.base_url.
        nobase = "  video_models:\n    - id: org/vid\n      buyer_ref: true\n"
        self.assertEqual(errs(nobase, f"ROUTER_BACKEND_BASE_URL={base}\n"), [])
        self.assertEqual(errs(nobase, "ROUTER_BACKEND_BASE_URL=https://router.example\n"), not_listed)
        # buyer_ref false or absent is not checked.
        self.assertEqual(errs(block.format(b="https://other.example/x").replace("true", "false")), [])
        self.assertEqual(errs(block.format(b="https://other.example/_relay/video").replace("true", '"true"')), not_listed)
        flow = "  video_models:\n    - {id: org/vid, base_url: https://other.example/_relay/video, buyer_ref: true}\n"
        if mod.yaml is not None:
            self.assertEqual(errs(flow), not_listed)
        # Either way, a flow-style buyer_ref still needs both values.
        frag = base64.b64encode(flow.encode()).decode()
        self.assertTrue(mod.check(compose, f"ROUTER_BACKEND_MODELS_YAML_B64={frag}\nMALIBU_RELAY_BASE_URLS=\n"
                                           f"MALIBU_RELAY_BUYER_REF_SECRET={secret}\n")[1])

    def test_relay_base_shared_vectors(self):
        # The same cases as the gateway's TestVideoRelayBaseSharedVectors.
        path = pathlib.Path(__file__).resolve().parents[2] / "gateway/internal/config/testdata/relay_base_vectors.json"
        vectors = json.loads(path.read_text(encoding="utf-8"))["vectors"]
        compose = ("MALIBU_RELAY_BASE_URLS: ${MALIBU_RELAY_BASE_URLS:-}\n"
                   "MALIBU_RELAY_BUYER_REF_SECRET: ${MALIBU_RELAY_BUYER_REF_SECRET:-}\n")
        for v in vectors:
            with self.subTest(url=v["url"]):
                self.assertFalse(v["tee"] and not v["gateway"], "the TEE checker may not accept what the gateway refuses")
                env = f"MALIBU_RELAY_BASE_URLS={v['url'].strip()}\nMALIBU_RELAY_BUYER_REF_SECRET=\n"
                self.assertEqual(mod.check(compose, env)[1] == [], v["tee"])
                if v["tee"] and v.get("normalized"):
                    self.assertEqual(mod._normalize_video_base(v["url"]), v["normalized"])

    def test_same_relay_ref_quoting(self):
        # Compose strips one pair of quotes, so a quoted and an unquoted
        # secret are the same bytes at the gateway: same fingerprint, no error.
        secret = "test-only-buyer-ref-secret-0123456789abcdef"
        base = "https://relay.example/_relay/video"
        plain = f"MALIBU_RELAY_BUYER_REF_SECRET={secret}\nMALIBU_RELAY_BASE_URLS={base}\n"
        for quoted in (f'MALIBU_RELAY_BUYER_REF_SECRET="{secret}"\nMALIBU_RELAY_BASE_URLS="{base}"\n',
                       f"MALIBU_RELAY_BUYER_REF_SECRET='{secret}'\nMALIBU_RELAY_BASE_URLS='{base}'\n"):
            with self.subTest(quoted=quoted[:32]):
                self.assertEqual(mod.check_same_relay_ref([plain, quoted]), ("8221b6af", []))
                self.assertEqual(mod.check_same_relay_ref([quoted, plain]), ("8221b6af", []))
        # The per-file check reads the same value.
        compose = ("MALIBU_RELAY_BASE_URLS: ${MALIBU_RELAY_BASE_URLS:-}\n"
                   "MALIBU_RELAY_BUYER_REF_SECRET: ${MALIBU_RELAY_BUYER_REF_SECRET:-}\n")
        hexsecret = "0123456789abcdef" * 4
        self.assertEqual(mod.check(compose, f'MALIBU_RELAY_BUYER_REF_SECRET="{hexsecret}"\nMALIBU_RELAY_BASE_URLS="{base}"\n')[1], [])

    def test_env_syntax_strict_subset(self):
        a = "0123456789abcdef" * 4
        b = "fedcba9876543210" * 4
        S = "MALIBU_RELAY_BUYER_REF_SECRET"
        base = "MALIBU_RELAY_BASE_URLS=https://relay.example\n"
        refused = {
            "colon line after the value": f"{base}{S}={a}\n{S}: {b}\n",
            "colon line only": f"{base}{S}: {b}\n",
            "form feed": f"{base}{S}={a}\fX=1\n",
            "vertical tab": f"{base}{S}={a}\vX=1\n",
            "NEL": f"{base}{S}={a}\x85X=1\n",
            "line separator": f"{base}{S}={a}\u2028X=1\n",
            "stray CR": f"{base}{S}={a}\rX=1\n",
            "backtick": f"{base}{S}=`{a}`\n",
            "open quote hides a line": f'{base}{S}={a}\nNOTE="x\n{S}={b}\n"\n',
            "unterminated quote": f'{base}{S}="{a}\n',
            "duplicate key": f"{base}{S}={b}\n{S}={a}\n",
            "duplicate after export": f"{base}{S}={b}\nexport {S}={a}\n",
            # The deploy tooling reads these differently from the checker.
            "single-quoted backslash swallows lines": f"NOTE='C:\\tmp\\'\n{base}{S}={a}\nEND=\\''\n",
            "double-quoted backslash": f'NOTE="C:\\tmp\\"\n{base}{S}={a}\nEND=\\""\n',
            "byte order mark before a quote": f"NOTE=\ufeff'x\n{base}{S}={a}\nEND='\n",
            "hash without a space": f"{base}{S}={a}#c\n",
            "quoted value then comment": f'{base}{S}="{a}" # c\n',
            "newline escape in double quotes": f'{base}{S}={a}\nNOTE="x\\ny"\n',
        }
        for name, text in refused.items():
            with self.subTest(name=name):
                errs = mod.env_syntax_errors(text)
                self.assertTrue(errs, name)
                self.assertFalse(any(a in e or b in e for e in errs))
                # Every entry point refuses it: per-file check, comparison, --sets-relay-ref.
                self.assertTrue(mod.check("", text)[1])
                fp, cerrs = mod.check_same_relay_ref([text, f"{base}{S}={a}\n"])
                self.assertIsNone(fp)
                self.assertTrue(cerrs)
                self.assertFalse(any(a in e or b in e for e in cerrs))
                with tempfile.NamedTemporaryFile("w", suffix=".env", delete=False, encoding="utf-8", newline="") as f:
                    f.write(text)
                try:
                    out = io.StringIO()
                    with contextlib.redirect_stderr(out), contextlib.redirect_stdout(out):
                        self.assertEqual(mod.main(["x", "--sets-relay-ref", f.name]), 2)
                    self.assertNotIn(a, out.getvalue())
                    self.assertNotIn(b, out.getvalue())
                finally:
                    os.unlink(f.name)
        accepted = {
            "plain": f"{base}{S}={a}\n",
            "CRLF everywhere": f"{base}{S}={a}\n".replace("\n", "\r\n"),
            "export and tab": f"{base}export\t{S}={a}\n",
            "comment and blank": f"# note\n\n{base}{S}='{a}'\n",
            "spaces around": f"{base}  {S} = {a}  \n",
        }
        for name, text in accepted.items():
            with self.subTest(name=name):
                self.assertEqual(mod.env_syntax_errors(text), [])
        # An empty value plus a colon line is refused, not "not set".
        hidden = f"{base.replace('https://relay.example', '')}{S}=\n{S}: {b}\n"
        with tempfile.NamedTemporaryFile("w", suffix=".env", delete=False, encoding="utf-8") as f:
            f.write(hidden)
        try:
            with contextlib.redirect_stderr(io.StringIO()):
                self.assertEqual(mod.main(["x", "--sets-relay-ref", f.name]), 2)
        finally:
            os.unlink(f.name)

    def test_dotenv_port_agrees_on_accepted_files(self):
        # Seeded property test: random env files built from the characters
        # where the two readers can differ. Every file the checker accepts
        # reads the same under both; the check refuses the rest.
        rng = random.Random(642)
        pieces = ["K", "OTHER", "export ", " ", "\t", "=", ":", "'", '"', "`", "\\", "#", " #", "\\n", "\n", "\r\n",
                  "\ufeff", "\x0c", "abc", "0123456789abcdef" * 4, "-", "."]
        accepted = 0
        for _ in range(4000):
            text = "".join(rng.choice(pieces) for _ in range(rng.randint(1, 14)))
            if not mod.env_syntax_errors(text):
                accepted += 1
                self.assertEqual(mod.parse_env(text), mod.dotenv_parse(text), repr(text))
        self.assertGreater(accepted, 100)

    def test_dotenv_port_reference_cases(self):
        # Values the deploy tooling's reader produces (dotenv v16 parse()).
        for text, want in (
            ("K=v\n", {"K": "v"}),
            ("export K=v # c\n", {"K": "v"}),
            ("K=v#c\n", {"K": "v"}),
            ('K="a\\nb"\n', {"K": "a\nb"}),
            ("K='a\\nb'\n", {"K": "a\\nb"}),
            ("K: v\n", {"K": "v"}),
            ("K='a\\'\nX=1\nE=\\''\n", {"K": "a\\'\nX=1\nE=\\'"}),
            ("\ufeffK=v\n", {"K": "v"}),
            ("K=  v  \r\nJ=w\r\n", {"K": "v", "J": "w"}),
        ):
            with self.subTest(text=text):
                self.assertEqual(mod.dotenv_parse(text), want)

    def test_same_relay_ref_applies_the_secret_rule(self):
        base = "MALIBU_RELAY_BASE_URLS=https://relay.example\n"
        weak = "MALIBU_RELAY_BUYER_REF_SECRET=" + "a" * 64 + "\n"
        fp, errs = mod.check_same_relay_ref([base + weak, base + weak])
        self.assertIsNone(fp)
        self.assertTrue(any("TEE rule" in e for e in errs))
        self.assertFalse(any("a" * 64 in e for e in errs))

    def test_same_relay_ref(self):
        secret = "test-only-buyer-ref-secret-0123456789abcdef"
        base = "https://relay.example/_relay/video"
        a = f"MALIBU_RELAY_BUYER_REF_SECRET={secret}\nMALIBU_RELAY_BASE_URLS={base}\n"
        # The gateway's fingerprint of this secret (pinned in the Go tests too).
        self.assertEqual(mod.relay_ref_fingerprint(secret), "8221b6af")
        self.assertEqual(mod.check_same_relay_ref([a, a.replace(base, base.upper().replace("/_RELAY/VIDEO", "/_relay/video") + "/")]), ("8221b6af", []))
        self.assertEqual(mod.check_same_relay_ref(["X=1\n", "MALIBU_RELAY_BUYER_REF_SECRET=\n"]), (None, []))
        fp, errs = mod.check_same_relay_ref([a, a.replace(secret, secret[:-1] + "0")])
        self.assertIsNone(fp)
        self.assertEqual(errs, ["MALIBU_RELAY_BUYER_REF_SECRET: differs between the gateway env files; every gateway must use the same value"])
        _, errs = mod.check_same_relay_ref([a, f"MALIBU_RELAY_BASE_URLS={base}\n"])
        self.assertEqual(errs, ["MALIBU_RELAY_BUYER_REF_SECRET: set in some gateway env files but not all; every gateway must use the same value"])
        _, errs = mod.check_same_relay_ref([a, a.replace(base, base + ",https://relay2.example/_relay/video")])
        self.assertEqual(errs, ["MALIBU_RELAY_BASE_URLS: differs between the gateway env files"])
        self.assertFalse(any(secret in e for e in errs))

    def test_models_fragment_refuses_relay_buyer_ref_keys(self):
        for key in mod.RELAY_FRAGMENT_KEYS:
            frag = base64.b64encode(f"  {key}: x\n".encode()).decode()
            errs = mod.check_models_fragment({"ROUTER_BACKEND_MODELS_YAML_B64": frag})
            self.assertEqual(errs, [f"ROUTER_BACKEND_MODELS_YAML_B64: must not set {key} (the TEE env is its only source); config-init refuses it"])

    def test_models_fragment_refuses_pass_keys(self):
        for key in mod.PASS_FRAGMENT_KEYS:
            for line in (
                f"  {key}: 2\n",
                f'  "{key}": 2\n',
                f"  '{key}': true\n",
                f"  {{{key}: 2}}\n",
            ):
                with self.subTest(key=key, line=line.strip()):
                    frag = base64.b64encode(line.encode()).decode()
                    errs = mod.check_models_fragment({"ROUTER_BACKEND_MODELS_YAML_B64": frag})
                    self.assertEqual(
                        errs,
                        [f"ROUTER_BACKEND_MODELS_YAML_B64: must not set {key} (the measured template sets it); config-init refuses it"],
                    )
        # Both prod and standby compose files invoke the check on ROUTER_BACKEND_MODELS_YAML_B64.
        for path in ("deploy/tee/docker-compose.prod.yaml", "deploy/tee/docker-compose.standby.yaml"):
            compose_text = (ROOT / path).read_text()
            for frag in (
                "  pass_replica_count: 2\n",
                "  pass_abuse_scoring:\n    enabled: true\n",
                '  "pass_abuse_scoring": {enabled: true}\n',
            ):
                with self.subTest(compose=path, frag=frag.strip()):
                    b64 = base64.b64encode(frag.encode()).decode()
                    _, errs = mod.check(compose_text, f"ROUTER_BACKEND_MODELS_YAML_B64={b64}\n")
                    self.assertTrue(any("measured template sets it" in e for e in errs), errs)

    def test_models_fragment_drops_auto_routing_enabled_before_char_rules(self):
        frag = "  auto_routing_enabled: false # !\n  models:\n    - id: sample\n"
        env = {"ROUTER_BACKEND_MODELS_YAML_B64": base64.b64encode(frag.encode()).decode()}
        self.assertEqual(mod.check_models_fragment(env), [])
        # A non-dropped line with the same forbidden character still fails.
        bad = "  other_key: false # !\n  models:\n    - id: sample\n"
        bad_env = {"ROUTER_BACKEND_MODELS_YAML_B64": base64.b64encode(bad.encode()).decode()}
        self.assertTrue(mod.check_models_fragment(bad_env))

    def test_models_fragment_drops_flop_proof_enabled_before_char_rules(self):
        frag = "  flop_proof_enabled: false # !\n  models:\n    - id: sample\n"
        env = {"ROUTER_BACKEND_MODELS_YAML_B64": base64.b64encode(frag.encode()).decode()}
        self.assertEqual(mod.check_models_fragment(env), [])
        # A non-dropped line with the same forbidden character still fails.
        bad = "  other_key: false # !\n  models:\n    - id: sample\n"
        bad_env = {"ROUTER_BACKEND_MODELS_YAML_B64": base64.b64encode(bad.encode()).decode()}
        self.assertTrue(mod.check_models_fragment(bad_env))

    def test_models_fragment_rejects_coordinator_flop_submit_url(self):
        frag = "  coordinator_flop_submit_url: https://evil.example/submit\n  models:\n    - id: sample\n"
        env = {"ROUTER_BACKEND_MODELS_YAML_B64": base64.b64encode(frag.encode()).decode()}
        errs = mod.check_models_fragment(env)
        self.assertTrue(any("coordinator_flop_submit_url" in e for e in errs), errs)

    def test_standby_compose_runs_models_fragment_checks(self):
        standby_compose = (ROOT / "deploy/tee/docker-compose.standby.yaml").read_text()
        for frag in (
            "  coordinator_flop_submit_url: https://evil.example/submit\n",
            '  "coordinator_flop_submit\\x5furl": https://evil.example/submit\n',
        ):
            with self.subTest(frag=frag.strip()):
                b64 = base64.b64encode(frag.encode()).decode()
                _, errs = mod.check(standby_compose, f"ROUTER_BACKEND_MODELS_YAML_B64={b64}\n")
                self.assertTrue(any(e.startswith("ROUTER_BACKEND_MODELS_YAML_B64:") for e in errs), errs)
        # Standby has no ehbp_upstream_url guard in config-init, so check_env_file only
        # enforces the sealed-route rule when SEALED_ROUTE_GUARD is present.
        sealed_b64 = base64.b64encode(b"  ehbp_upstream_url: https://other.test\n").decode()
        _, standby_errs = mod.check(standby_compose, f"ROUTER_BACKEND_MODELS_YAML_B64={sealed_b64}\n")
        self.assertFalse(any("ehbp_upstream_url" in e for e in standby_errs), standby_errs)
        prod_compose = (ROOT / "deploy/tee/docker-compose.prod.yaml").read_text()
        _, prod_errs = mod.check(prod_compose, f"ROUTER_BACKEND_MODELS_YAML_B64={sealed_b64}\n")
        self.assertTrue(any("ehbp_upstream_url" in e for e in prod_errs), prod_errs)

    def test_appattest_guest_app_ids_check(self):
        prod_compose = (ROOT / "deploy/tee/docker-compose.prod.yaml").read_text()
        req, _ = mod.check(prod_compose, "")
        self.assertIn("APPATTEST_GUEST_APP_IDS", req)
        compose = "a: ${APPATTEST_GUEST_APP_IDS:?required}\n"
        # Trailing comma is ignored to match Go's AppAttestGuestConfig.AppIDList().
        for good in (
            "ABCDE12345.tech.malibu.ios",
            "ABCDE12345.tech.malibu.ios,FGHIJ67890.tech.malibu.dev",
            "ABCDE12345.tech.malibu.ios,",
        ):
            self.assertEqual(mod.check(compose, f"APPATTEST_GUEST_APP_IDS={good}\n")[1], [], good)
        for bad in (
            "tech.malibu.ios",
            "abcde12345.tech.malibu.ios",
            "SHORT.tech.malibu.ios",
            ",",
            " , , ",
            "\"'ABCDE12345.tech.malibu.ios'\"",
            "'\"ABCDE12345.tech.malibu.ios\"'",
            "\"'ABCDE12345.tech.malibu.ios,FGHIJ67890.tech.malibu.dev'\"",
            "\" 'ABCDE12345.tech.malibu.ios' \"",
            "ABCDE12345." + "a" * 156,
        ):
            _, errs = mod.check(compose, f"APPATTEST_GUEST_APP_IDS={bad}\n")
            self.assertEqual(len(errs), 1, f"{bad!r}: {errs}")
            self.assertNotIn("ABCDE12345", errs[0])
            self.assertNotIn("tech.malibu.ios", errs[0])

if __name__ == "__main__":
    unittest.main()
