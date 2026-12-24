import importlib.util
import pathlib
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
            self.assertEqual(len(errs), 1, bad)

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
        ):
            self.assertIn(n, req)

    def test_approver_token_min_bytes(self):
        compose = "a: ${MALIBU_SUPPORT_APPROVER_TOKEN:?required}\n"
        _, errs = mod.check(compose, "MALIBU_SUPPORT_APPROVER_TOKEN=short\n")
        self.assertEqual(len(errs), 1)
        _, errs = mod.check(compose, f"MALIBU_SUPPORT_APPROVER_TOKEN={TOK}\n")
        self.assertEqual(errs, [])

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
                  "MALIBU_SUPPORT_APPROVER_TOKEN")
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
        for name in ("GATEWAY_ADMIN_KEY", "MALIBU_SUPPORT_APPROVER_TOKEN"):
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

if __name__ == "__main__":
    unittest.main()
