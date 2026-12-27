#!/usr/bin/env python3
"""Hermetic tests for scripts/ops/enclave_release_gate.mjs. Throwaway keys only; loopback HTTP."""
from __future__ import annotations

import hashlib
import json
import os
import re
import shutil
import subprocess
import tempfile
import unittest
from pathlib import Path

from scripts.tests.enclave_manifest_fixture import (
    CONFINEMENT,
    STUB_SIGNER,
    INSTANCE,
    MANIFEST,
    REFERENCE_PATH,
    ManifestFixture,
    app_compose_bytes,
    attestation_bundle,
    fake_malibu,
    phala_cvm_attestation,
    publish_stubs,
    release,
    worker_info,
)

REPO_ROOT = Path(__file__).resolve().parents[2]
_PINNED = (REPO_ROOT / "scripts" / "ops" / "enclave_release_gate.mjs").read_text()
RELEASE_PUBLIC_KEY_HEX = re.search(r"RELEASE_PUBLIC_KEY_HEX = '([0-9a-f]{64})'", _PINNED).group(1)
DENYLIST_PUBLIC_KEY_HEX = re.search(r"DENYLIST_PUBLIC_KEY_HEX = '([0-9a-f]{64})'", _PINNED).group(1)
HELPER = REPO_ROOT / "scripts" / "ops" / "enclave_release_gate.mjs"


class HelperTest(unittest.TestCase):
    def setUp(self) -> None:
        self.fx = ManifestFixture()
        self.addCleanup(self.fx.close)
        self.tmp = Path(tempfile.mkdtemp())
        self.info, self.compose = worker_info()
        self.fx.extra["/prpc/Worker.Info"] = self.info

    def check(self, *target: str, keys: bool = True, url: str | None = None, ref: bool = True) -> subprocess.CompletedProcess:
        args = ["node", str(HELPER), "check", "--manifest-url", url or self.fx.manifest_url, *target]
        if ref:
            args += ["--reference", str(REFERENCE_PATH)]
        if keys:
            args += self.fx.helper_keys()
        return subprocess.run(args, capture_output=True, text=True, timeout=60)

    def target_url(self) -> tuple[str, str]:
        return "--target-url", f"{self.fx.origin}/prpc/Worker.Info"

    def test_listed_worker_info_passes(self) -> None:
        self.fx.publish([release("aa" * 32), release(self.compose, "previous")])
        proc = self.check(*self.target_url())
        self.assertEqual(proc.returncode, 0, proc.stderr + proc.stdout)
        self.assertIn(f"target compose_hash={self.compose} confinement_hash={CONFINEMENT}", proc.stdout)
        self.assertIn("listed (role previous)", proc.stdout)

    def test_unlisted_blocks(self) -> None:
        proc = self.check(*self.target_url())
        self.assertEqual(proc.returncode, 10, proc.stderr + proc.stdout)
        self.assertIn("compose_hash is not listed", proc.stderr)

    def test_listed_without_the_confinement_hash_blocks(self) -> None:
        self.fx.publish([release(self.compose, conf="d0" * 32)])
        proc = self.check(*self.target_url())
        self.assertEqual(proc.returncode, 10)
        self.assertIn("without this confinement hash", proc.stderr)

    def test_bad_signature_fails_closed(self) -> None:
        self.fx.publish([release(self.compose)], key=self.fx.deny_key)  # signed with the wrong key
        proc = self.check(*self.target_url())
        self.assertEqual(proc.returncode, 3)
        self.assertIn("does not verify under the pinned release-manifest key", proc.stderr)
        # Tampered bytes under a once-valid signature.
        self.fx.publish([release(self.compose)])
        f = self.fx.www / MANIFEST
        f.write_bytes(f.read_bytes().replace(b'"version":5', b'"version":6'))
        self.assertEqual(self.check(*self.target_url()).returncode, 3)
        # A short signature.
        self.fx.publish([release(self.compose)])
        (self.fx.www / f"{MANIFEST}.sig").write_bytes(b"x" * 63)
        self.assertEqual(self.check(*self.target_url()).returncode, 3)

    def test_wrong_schema_version_fails_closed(self) -> None:
        self.fx.publish([release(self.compose)], schema=2)
        proc = self.check(*self.target_url())
        self.assertEqual(proc.returncode, 3)
        self.assertIn("schema_version must be 1", proc.stderr)

    def test_fetch_failures_fail_closed(self) -> None:
        self.fx.publish([release(self.compose)])
        for missing, code in ((f"/.well-known/{MANIFEST}", 3), (f"/.well-known/{MANIFEST}.sig", 3),
                              ("/.well-known/malibu-enclave-denylist.json", 13), ("/.well-known/malibu-enclave-denylist.json.sig", 13)):
            with self.subTest(missing=missing):
                self.fx.missing = {missing}
                proc = self.check(*self.target_url())
                self.assertEqual(proc.returncode, code, proc.stderr + proc.stdout)
                self.assertIn("HTTP 404", proc.stderr)
        self.fx.missing = set()
        proc = self.check("--target-url", f"{self.fx.origin}/prpc/missing")
        self.assertEqual(proc.returncode, 14)
        proc = self.check(*self.target_url(), url="http://127.0.0.1:9/.well-known/" + MANIFEST)
        self.assertEqual(proc.returncode, 13)

    def test_revoked_compose_hash(self) -> None:
        self.fx.publish([release(self.compose)])
        self.fx.deny([self.compose])
        proc = self.check(*self.target_url())
        self.assertEqual(proc.returncode, 11)
        self.assertIn("REVOKED", proc.stderr)
        # Revocation is reported even when the manifest does not verify.
        (self.fx.www / f"{MANIFEST}.sig").write_bytes(bytes(64))
        self.assertEqual(self.check(*self.target_url()).returncode, 11)

    def test_manifest_rules_match_the_app(self) -> None:
        cases = {
            "future issued_at": dict(releases=[release(self.compose)], issued_at="2030-01-01T00:00:00Z"),
            "rolled-over date": dict(releases=[release(self.compose)], issued_at="2026-02-30T12:00:00Z"),
            "bad commit": dict(releases=[release(self.compose, commit="zz")]),
            "zero commit": dict(releases=[release(self.compose, commit="0" * 40)]),
            "duplicate compose": dict(releases=[release(self.compose), release(self.compose, "previous")]),
            "two current": dict(releases=[release(self.compose), release("ab" * 32)]),
        }
        for name, kw in cases.items():
            with self.subTest(name):
                self.fx.publish(**kw)
                proc = self.check(*self.target_url())
                self.assertEqual(proc.returncode, 3, proc.stderr + proc.stdout)

    def test_instance_binding_and_identity(self) -> None:
        self.fx.publish([release(self.compose)])
        proc = self.check(*self.target_url(), "--expect-instance-id", INSTANCE)
        self.assertEqual(proc.returncode, 0, proc.stderr + proc.stdout)
        self.assertIn(f"instance {INSTANCE}", proc.stdout)
        proc = self.check(*self.target_url(), "--expect-instance-id", "ef" * 20)
        self.assertEqual(proc.returncode, 14)
        self.assertIn("not the expected", proc.stderr)
        raw = self.tmp / "app_compose.json"
        raw.write_bytes(app_compose_bytes())
        self.assertEqual(self.check("--target-file", str(raw), "--expect-instance-id", INSTANCE).returncode, 14)
        for kw in (dict(app_id="12" * 20), dict(mrtd="34" * 48)):
            with self.subTest(**kw):
                info, compose = worker_info(**kw)
                self.fx.extra["/prpc/Worker.Info"] = info
                self.fx.publish([release(compose)])
                proc = self.check(*self.target_url())
                self.assertEqual(proc.returncode, 15, proc.stderr + proc.stdout)
                self.assertIn("app update", proc.stderr)

    def test_reference_accepts_all_listed_images(self) -> None:
        ref = json.loads(REFERENCE_PATH.read_text())
        for idx, img in enumerate(ref["images"]):
            with self.subTest(image_index=idx):
                info, compose = worker_info(mrtd=img["mrtd"], rtmr0=img["rtmr0"])
                self.fx.extra["/prpc/Worker.Info"] = info
                self.fx.publish([release(compose)])
                proc = self.check(*self.target_url())
                self.assertEqual(proc.returncode, 0, proc.stderr + proc.stdout)
        info, compose = worker_info(rtmr0="56" * 48)
        self.fx.extra["/prpc/Worker.Info"] = info
        self.fx.publish([release(compose)])
        proc = self.check(*self.target_url())
        self.assertEqual(proc.returncode, 15, proc.stderr + proc.stdout)
        self.assertIn("app update", proc.stderr)

    def test_reference_matches_full_image_tuples(self) -> None:
        ref = json.loads(REFERENCE_PATH.read_text())
        img_a = {
            "mrtd": "11" * 48,
            "rtmr0": "22" * 48,
            "rtmr1": ref["images"][0]["rtmr1"],
            "rtmr2": ref["images"][0]["rtmr2"],
        }
        img_b = {
            "mrtd": "33" * 48,
            "rtmr0": "44" * 48,
            "rtmr1": ref["images"][0]["rtmr1"],
            "rtmr2": ref["images"][0]["rtmr2"],
        }
        syn_ref = self.tmp / "synthetic-reference.json"
        syn_ref.write_text(json.dumps({**ref, "images": [img_a, img_b]}))

        def check_syn(mrtd: str, rtmr0: str) -> subprocess.CompletedProcess:
            info, compose = worker_info(mrtd=mrtd, rtmr0=rtmr0)
            self.fx.extra["/prpc/Worker.Info"] = info
            self.fx.publish([release(compose)])
            args = [
                "node", str(HELPER), "check",
                "--manifest-url", self.fx.manifest_url,
                *self.target_url(),
                "--reference", str(syn_ref),
                *self.fx.helper_keys(),
            ]
            return subprocess.run(args, capture_output=True, text=True, timeout=60)

        for label, img in (("img_a", img_a), ("img_b", img_b)):
            with self.subTest(valid=label):
                proc = check_syn(img["mrtd"], img["rtmr0"])
                self.assertEqual(proc.returncode, 0, proc.stderr + proc.stdout)
        for label, mrtd, rtmr0 in (
            ("a_mrtd_b_rtmr0", img_a["mrtd"], img_b["rtmr0"]),
            ("b_mrtd_a_rtmr0", img_b["mrtd"], img_a["rtmr0"]),
        ):
            with self.subTest(hybrid=label):
                proc = check_syn(mrtd, rtmr0)
                self.assertEqual(proc.returncode, 15, proc.stderr + proc.stdout)
                self.assertIn("app update", proc.stderr)

    def test_attestation_bundle_and_app_compose_sources(self) -> None:
        compose = "5e" * 32
        self.fx.publish([release(compose)])
        bundle = self.tmp / "bundle.json"
        bundle.write_bytes(attestation_bundle(compose))
        proc = self.check("--target-file", str(bundle))
        self.assertEqual(proc.returncode, 0, proc.stderr + proc.stdout)
        self.assertIn("from attestation bundle", proc.stdout)
        bundle.write_bytes(attestation_bundle(compose, bad_rtmr=True))
        proc = self.check("--target-file", str(bundle))
        self.assertEqual(proc.returncode, 14)
        self.assertIn("RTMR3 replay does not match the quote", proc.stderr)

        raw = self.tmp / "app_compose.json"
        raw.write_bytes(app_compose_bytes())
        self.fx.publish([release(self.compose)])
        proc = self.check("--target-file", str(raw))
        self.assertEqual(proc.returncode, 0, proc.stderr + proc.stdout)
        self.assertIn(f"target compose_hash={self.compose}", proc.stdout)
        self.assertIn("not checked for this source", proc.stdout)

    def test_worker_info_inconsistencies_fail(self) -> None:
        doc = json.loads(self.info)
        doc["compose_hash"] = "ff" * 32
        self.fx.extra["/prpc/Worker.Info"] = json.dumps(doc).encode()
        self.assertEqual(self.check(*self.target_url()).returncode, 14)
        doc = json.loads(self.info)
        doc["instance_id"] = "ef" * 20
        self.fx.extra["/prpc/Worker.Info"] = json.dumps(doc).encode()
        self.assertEqual(self.check(*self.target_url()).returncode, 14)
        doc = json.loads(self.info)
        doc["tcb_info"] = ""
        self.fx.extra["/prpc/Worker.Info"] = json.dumps(doc).encode()
        proc = self.check(*self.target_url())
        self.assertEqual(proc.returncode, 14)
        self.assertIn("public_tcbinfo", proc.stderr)
        self.fx.extra["/prpc/Worker.Info"] = b'{"a":1,"a":2}'
        self.assertEqual(self.check(*self.target_url()).returncode, 14)
        # The app-id comes only from the measured event log, never from the document's own field.
        self.fx.publish([release(self.compose)])
        doc = json.loads(self.info)
        tcb = json.loads(doc["tcb_info"])
        tcb["event_log"] = [e for e in tcb["event_log"] if e.get("event") != "app-id"]
        acc = bytes(48)
        for e in tcb["event_log"]:
            if e["imr"] == 3:
                acc = hashlib.sha384(acc + bytes.fromhex(e["digest"])).digest()
        tcb["rtmr3"] = acc.hex()
        doc["tcb_info"] = json.dumps(tcb)
        self.fx.extra["/prpc/Worker.Info"] = json.dumps(doc).encode()
        proc = self.check(*self.target_url())
        self.assertEqual(proc.returncode, 15, proc.stderr)

    def test_explicit_hash_and_compose_confinement(self) -> None:
        self.fx.publish([release("ab" * 32)])
        compose_file = self.tmp / "compose.yaml"
        compose_file.write_text(f"x:\n  TEE_ROUTER_CONFINEMENT_HASH: {CONFINEMENT}\n")
        proc = self.check("--target-compose-hash", "AB" * 32, "--confinement-from-compose", str(compose_file))
        self.assertEqual(proc.returncode, 0, proc.stderr + proc.stdout)
        compose_file.write_text(f"x:\n  TEE_ROUTER_CONFINEMENT_HASH: {CONFINEMENT}\n  TEE_ROUTER_CONFINEMENT_HASH: {'d1' * 32}\n")
        self.assertEqual(self.check("--target-compose-hash", "ab" * 32, "--confinement-from-compose", str(compose_file)).returncode, 14)
        compose_file.write_text(f"x:\n  # TEE_ROUTER_CONFINEMENT_HASH: {'d1' * 32}\n  TEE_ROUTER_CONFINEMENT_HASH: {CONFINEMENT}\n")
        self.assertEqual(self.check("--target-compose-hash", "ab" * 32, "--confinement-from-compose", str(compose_file)).returncode, 0)
        self.assertEqual(self.check("--target-compose-hash", "ab" * 32, "--target-confinement-hash", CONFINEMENT).returncode, 0)

    def test_usage_and_test_key_guard(self) -> None:
        for bad in ([], ["--target-compose-hash", "ab" * 32],
                    ["--target-url", "x", "--target-file", "y"],
                    ["--target-url", "http://example.com/prpc/Worker.Info"]):
            with self.subTest(bad=bad):
                self.assertEqual(self.check(*bad).returncode, 2)
        # Test keys never apply to a real manifest URL.
        proc = self.check(*self.target_url(), url="https://malibu.tech/.well-known/" + MANIFEST)
        self.assertEqual(proc.returncode, 2)
        self.assertIn("loopback", proc.stderr)
        # Plain http to a non-loopback host, or another https host, is refused.
        for url in ("http://malibu.tech/.well-known/" + MANIFEST, "https://example.com/.well-known/" + MANIFEST):
            proc = self.check(*self.target_url(), keys=False, url=url)
            self.assertEqual(proc.returncode, 2)
        # Only the exact live URL is accepted over https.
        for url in ("https://malibu.tech:444/.well-known/" + MANIFEST, "https://malibu.tech/old/" + MANIFEST):
            proc = self.check(*self.target_url(), keys=False, url=url)
            self.assertEqual(proc.returncode, 2)
            self.assertIn("must be https://malibu.tech/.well-known/", proc.stderr)
        # A loopback manifest never verifies with the pinned keys: a replayed older
        # signed manifest or deny list cannot stand in for the live one.
        self.fx.publish([release(self.compose)])
        proc = self.check(*self.target_url(), keys=False)
        self.assertEqual(proc.returncode, 2)
        self.assertIn("throwaway keys", proc.stderr)
        pinned = ["--test-release-pubkey-hex", RELEASE_PUBLIC_KEY_HEX, "--test-denylist-pubkey-hex", DENYLIST_PUBLIC_KEY_HEX]
        self.assertEqual(self.check(*self.target_url(), *pinned, keys=False).returncode, 2)
        # An http (loopback) target never goes with the live manifest.
        proc = self.check(*self.target_url(), keys=False, url="https://malibu.tech/.well-known/" + MANIFEST)
        self.assertEqual(proc.returncode, 2)
        self.assertIn("http:// --target-url is for tests only", proc.stderr)
        # Test hooks without throwaway keys are refused too (a target file is not fenced by URL).
        info = self.tmp / "info.json"
        info.write_bytes(self.info if isinstance(self.info, bytes) else self.info.encode())
        proc = self.check("--target-file", str(info), "--test-app-compose-verifier", "/usr/bin/true", keys=False)
        self.assertEqual(proc.returncode, 2)
        self.assertIn("throwaway keys", proc.stderr)
        proc = self.check("--target-file", str(info), "--test-app-compose-verifier", "/usr/bin/true", keys=False,
                          url="https://malibu.tech/.well-known/" + MANIFEST)
        self.assertEqual(proc.returncode, 2)
        self.assertIn("accepted only with a loopback --manifest-url", proc.stderr)


class PhalaCvmAttestationTest(unittest.TestCase):
    CVM_UUID_HYPHEN = "01234567-89AB-CDEF-0123-456789ABCDEF"
    CVM_UUID_HEX = "0123456789abcdef0123456789abcdef"
    API_PATH = f"/api/v1/cvms/{CVM_UUID_HEX}/attestation"

    def setUp(self) -> None:
        self.fx = ManifestFixture()
        self.addCleanup(self.fx.close)
        self.tmp = Path(tempfile.mkdtemp())
        self.addCleanup(lambda: shutil.rmtree(self.tmp, ignore_errors=True))
        self.att, self.compose = phala_cvm_attestation()
        self.fx.extra[self.API_PATH] = self.att
        self.fx.publish([release(self.compose)])
        self.token = "phala-secret-token-for-test-only-12345"
        self.creds = self.tmp / "credentials.json"
        self.creds.write_text(json.dumps({
            "current_profile": "prod",
            "profiles": {"prod": {"token": self.token}},
        }))
        self.creds.chmod(0o600)

    def run_gate(self, *extra: str, env: dict[str, str] | None = None, use_test_base: bool = True,
                 url: str | None = None, keys: bool = True, cvm_id: str | None = None) -> subprocess.CompletedProcess:
        args = ["node", str(HELPER), "check", "--manifest-url", url or self.fx.manifest_url,
                "--target-phala-cvm-id", self.CVM_UUID_HYPHEN if cvm_id is None else cvm_id,
                "--reference", str(REFERENCE_PATH)]
        if use_test_base:
            args += ["--test-phala-api-base-url", self.fx.origin]
        if keys:
            args += self.fx.helper_keys()
        args += list(extra)
        run_env = {**os.environ, "PHALA_CLOUD_API_KEY": ""}
        if env:
            run_env.update(env)
        return subprocess.run(args, capture_output=True, text=True, timeout=60, env=run_env)

    def last_api_headers(self) -> dict[str, str]:
        matches = [h for p, h in self.fx.request_headers if p == self.API_PATH]
        self.assertTrue(matches, f"no request seen for {self.API_PATH}: {self.fx.requests}")
        return matches[-1]

    def test_live_fetch_with_credentials_file_and_headers(self) -> None:
        proc = self.run_gate("--phala-credentials-file", str(self.creds), "--expect-instance-id", INSTANCE)
        self.assertEqual(proc.returncode, 0, proc.stderr + proc.stdout)
        self.assertIn("from Phala Cloud CVM attestation", proc.stdout)
        self.assertIn(f"instance {INSTANCE}", proc.stdout)
        self.assertNotIn(self.token, proc.stdout + proc.stderr)
        h = self.last_api_headers()
        self.assertEqual(h.get("x-api-key"), self.token)
        self.assertEqual(h.get("x-phala-version"), "2026-06-23")
        self.assertEqual(h.get("user-agent"), "phala-cli/1.3.1")
        self.assertEqual(h.get("accept"), "application/json")

    def test_live_fetch_default_home_credentials(self) -> None:
        fake_home = self.tmp / "home"
        default_dir = fake_home / ".phala-cloud"
        default_dir.mkdir(parents=True)
        default_creds = default_dir / "credentials.json"
        default_creds.write_bytes(self.creds.read_bytes())
        default_creds.chmod(0o600)
        proc = self.run_gate(env={"HOME": str(fake_home)})
        self.assertEqual(proc.returncode, 0, proc.stderr + proc.stdout)
        self.assertEqual(self.last_api_headers().get("x-api-key"), self.token)
        self.assertNotIn(self.token, proc.stdout + proc.stderr)

    def test_env_token_overrides_credentials_file(self) -> None:
        env_token = "phala-env-override-token-98765"
        bad_creds = self.tmp / "missing.json"
        proc = self.run_gate("--phala-credentials-file", str(bad_creds), env={"PHALA_CLOUD_API_KEY": f"  {env_token}  "})
        self.assertEqual(proc.returncode, 0, proc.stderr + proc.stdout)
        self.assertEqual(self.last_api_headers().get("x-api-key"), env_token)
        self.assertNotIn(env_token, proc.stdout + proc.stderr)

    def test_token_never_printed_on_http_error(self) -> None:
        del self.fx.extra[self.API_PATH]
        proc = self.run_gate("--phala-credentials-file", str(self.creds))
        self.assertEqual(proc.returncode, 14)
        self.assertIn("HTTP 404", proc.stderr)
        self.assertNotIn(self.token, proc.stdout + proc.stderr)

    def test_credential_and_uuid_validation(self) -> None:
        # Bad UUID formats
        for bad_uuid in ("not-a-uuid", "0123456789abcdef", "01234567-89ab-cdef0123-456789abcdef",
                         "01234567-89ab-cdef-0123-456789abcdeg"):
            with self.subTest(bad_uuid=bad_uuid):
                proc = self.run_gate("--phala-credentials-file", str(self.creds), cvm_id=bad_uuid)
                self.assertEqual(proc.returncode, 2)
        # Non-0600 permissions
        self.creds.chmod(0o644)
        proc = self.run_gate("--phala-credentials-file", str(self.creds))
        self.assertEqual(proc.returncode, 2)
        self.assertIn("chmod 600", proc.stderr)
        self.creds.chmod(0o600)
        # Symlink credentials file
        link = self.tmp / "creds-link.json"
        link.symlink_to(self.creds)
        proc = self.run_gate("--phala-credentials-file", str(link))
        self.assertEqual(proc.returncode, 2)
        # Missing profile / missing token / invalid env token
        bad_profile = self.tmp / "bad-profile.json"
        bad_profile.write_text(json.dumps({"current_profile": "other", "profiles": {"prod": {"token": self.token}}}))
        bad_profile.chmod(0o600)
        self.assertEqual(self.run_gate("--phala-credentials-file", str(bad_profile)).returncode, 2)
        proto_profile = self.tmp / "proto-profile.json"
        proto_profile.write_text(json.dumps({"current_profile": "__proto__", "profiles": {"prod": {"token": self.token}}}))
        proto_profile.chmod(0o600)
        self.assertEqual(self.run_gate("--phala-credentials-file", str(proto_profile)).returncode, 2)
        for bad_tok in ("tok\nheader", "tok with space", "   ", "tok\u0085x", "tok\u200bx"):
            with self.subTest(bad_tok=bad_tok):
                proc = self.run_gate(env={"PHALA_CLOUD_API_KEY": bad_tok})
                self.assertEqual(proc.returncode, 2)
                self.assertNotIn("tok", proc.stderr)
        # FIFO credentials file must fail fast (O_NONBLOCK), never hang.
        fifo = self.tmp / "creds.fifo"
        os.mkfifo(fifo)
        fifo.chmod(0o600)
        proc = self.run_gate("--phala-credentials-file", str(fifo))
        self.assertEqual(proc.returncode, 2)
        # --phala-credentials-file without --target-phala-cvm-id
        info, _ = worker_info()
        info_path = self.tmp / "info.json"
        info_path.write_bytes(info)
        proc = subprocess.run(["node", str(HELPER), "check", "--manifest-url", self.fx.manifest_url,
                               "--target-file", str(info_path), "--phala-credentials-file", str(self.creds),
                               *self.fx.helper_keys()], capture_output=True, text=True, timeout=60)
        self.assertEqual(proc.returncode, 2)
        # --test-phala-api-base-url guards
        for bad_base in ("https://example.com", "http://example.com", f"{self.fx.origin}/sub",
                         f"{self.fx.origin}?x=1", f"http://user:pass@127.0.0.1:{self.fx.srv.server_port}"):
            with self.subTest(bad_base=bad_base):
                proc = subprocess.run(["node", str(HELPER), "check", "--manifest-url", self.fx.manifest_url,
                                       "--target-phala-cvm-id", self.CVM_UUID_HEX,
                                       "--test-phala-api-base-url", bad_base,
                                       "--phala-credentials-file", str(self.creds),
                                       *self.fx.helper_keys()], capture_output=True, text=True, timeout=60)
                self.assertEqual(proc.returncode, 2)
        # --test-phala-api-base-url rejected with non-loopback manifest-url
        proc = self.run_gate("--phala-credentials-file", str(self.creds),
                             url="https://malibu.tech/.well-known/" + MANIFEST, keys=False)
        self.assertEqual(proc.returncode, 2)
        self.assertIn("loopback", proc.stderr)

    def test_inconsistencies_and_quote_checks_fail_closed(self) -> None:
        base = json.loads(self.att)

        def check_doc(doc: dict, expect_rc: int = 14) -> subprocess.CompletedProcess:
            self.fx.extra[self.API_PATH] = json.dumps(doc).encode()
            proc = self.run_gate("--phala-credentials-file", str(self.creds), "--expect-instance-id", INSTANCE)
            self.assertEqual(proc.returncode, expect_rc, proc.stderr + proc.stdout)
            return proc

        # Offline / missing is_online / error
        d = json.loads(json.dumps(base)); d["is_online"] = False; check_doc(d)
        d = json.loads(json.dumps(base)); del d["is_online"]; check_doc(d)
        d = json.loads(json.dumps(base)); d["error"] = "cvm unavailable"; check_doc(d)
        for bad_err in ({}, [], False, 0):
            with self.subTest(bad_err=bad_err):
                d = json.loads(json.dumps(base)); d["error"] = bad_err; check_doc(d)
        # Instance id mismatch
        d = json.loads(json.dumps(base)); d["instance_id"] = "ab" * 20; check_doc(d)
        # app_id mismatch (top-level and cert0, and when event_log lacks app-id)
        d = json.loads(json.dumps(base)); d["app_id"] = "12" * 20; check_doc(d)
        d = json.loads(json.dumps(base)); d["app_certificates"][0]["app_id"] = "12" * 20; check_doc(d)
        # compose_hash mismatch
        d = json.loads(json.dumps(base)); d["compose_hash"] = "ff" * 32; check_doc(d)
        d = json.loads(json.dumps(base)); d["tcb_info"]["compose_hash"] = "ff" * 32; check_doc(d)
        # Tampered app_compose
        d = json.loads(json.dumps(base)); d["tcb_info"]["app_compose"] = d["tcb_info"]["app_compose"] + " "; check_doc(d)
        # Tampered rtmr3
        d = json.loads(json.dumps(base)); d["tcb_info"]["rtmr3"] = "ee" * 48; check_doc(d)
        # Tampered rtmr0 / mrtd (fails quote check with 14)
        d = json.loads(json.dumps(base)); d["tcb_info"]["rtmr0"] = "56" * 48; check_doc(d)
        d = json.loads(json.dumps(base)); d["tcb_info"]["mrtd"] = "34" * 48; check_doc(d)
        # Missing quote via --target-phala-cvm-id fails closed (14)
        att_no_quote, compose_nq = phala_cvm_attestation(mrtd="34" * 48, include_quote=False)
        self.fx.publish([release(compose_nq)])
        self.fx.extra[self.API_PATH] = att_no_quote
        self.assertEqual(self.run_gate("--phala-credentials-file", str(self.creds)).returncode, 14)
        # --target-file without quote still reaches identity check (15) on check
        nq_path = self.tmp / "phala-no-quote.json"
        nq_path.write_bytes(att_no_quote)
        proc = subprocess.run(["node", str(HELPER), "check", "--manifest-url", self.fx.manifest_url,
                               "--target-file", str(nq_path), "--reference", str(REFERENCE_PATH),
                               *self.fx.helper_keys()], capture_output=True, text=True, timeout=60)
        self.assertEqual(proc.returncode, 15, proc.stderr + proc.stdout)
        # Restore valid manifest
        self.fx.publish([release(self.compose)])
        # Non-Phala shapes returned by the Phala endpoint fail closed (14)
        raw_compose = app_compose_bytes()
        self.fx.extra[self.API_PATH] = raw_compose
        self.assertEqual(self.run_gate("--phala-credentials-file", str(self.creds)).returncode, 14)
        wi, _ = worker_info()
        self.fx.extra[self.API_PATH] = wi
        self.assertEqual(self.run_gate("--phala-credentials-file", str(self.creds)).returncode, 14)
        # app_certificates structural checks and reordered chain
        d = json.loads(json.dumps(base)); d["app_certificates"] = {}; check_doc(d)
        d = json.loads(json.dumps(base)); d["app_certificates"] = []; check_doc(d)
        d = json.loads(json.dumps(base)); d["app_certificates"] = [None, base["app_certificates"][0]]; check_doc(d)
        d = json.loads(json.dumps(base)); d["app_certificates"] = [base["app_certificates"][0], {**base["app_certificates"][0]}]; check_doc(d)
        d = json.loads(json.dumps(base)); d["app_certificates"] = [{"position_in_chain": 1, "is_ca": True}, base["app_certificates"][0]]; check_doc(d, 0)
        d = json.loads(json.dumps(base)); d["app_certificates"] = [base["app_certificates"][0], {"position_in_chain": 1, "is_ca": True, "app_id": "12" * 20}]; check_doc(d)
        # Quote only on a non-leaf cert (leaf lacks quote) must fail closed (14)
        d = json.loads(json.dumps(base)); d["app_certificates"] = [{"position_in_chain": 0, "is_ca": False}, {"position_in_chain": 1, "is_ca": True, "quote": base["app_certificates"][0]["quote"]}]; check_doc(d)
        # Mixed positioned and unpositioned entries must fail closed (14)
        d = json.loads(json.dumps(base)); d["app_certificates"] = [base["app_certificates"][0], {"is_ca": True}]; check_doc(d)
        # Empty / malformed quote
        d = json.loads(json.dumps(base)); d["app_certificates"][0]["quote"] = ""; check_doc(d)
        d = json.loads(json.dumps(base)); d["app_certificates"][0]["quote"] = "zzzz"; check_doc(d)
        d = json.loads(json.dumps(base)); d["app_certificates"][0]["quote"] = "00" * 100; check_doc(d)
        # Mismatched quote MRTD / RTMR1 / RTMR2 / RTMR3
        for off in (48 + 136, 48 + 328 + 48, 48 + 328 + 96, 48 + 472):
            with self.subTest(quote_off=off):
                q = bytearray(bytes.fromhex(base["app_certificates"][0]["quote"]))
                q[off] ^= 0xff
                d = json.loads(json.dumps(base)); d["app_certificates"][0]["quote"] = bytes(q).hex(); check_doc(d)

    def test_publish_with_phala_cvm_id_does_not_leak_token_to_children(self) -> None:
        self.fx.publish([release("ab" * 32)])
        fake_malibu(self.fx, self.tmp)
        env_dump = self.tmp / "gh-env.txt"
        gh = self.tmp / "gh"
        gh.write_text(f"#!/usr/bin/env bash\nenv > '{env_dump}'\necho https://github.com/MalibuAI/malibu/pull/991\n")
        gh.chmod(0o755)
        verifier, stub_pins = publish_stubs(self.tmp, 0, STUB_SIGNER)
        args = ["node", str(HELPER), "publish", "--manifest-url", self.fx.manifest_url,
                "--target-phala-cvm-id", self.CVM_UUID_HYPHEN, "--test-phala-api-base-url", self.fx.origin,
                "--expect-instance-id", INSTANCE, "--reference", str(REFERENCE_PATH),
                "--commit", "2" * 40, "--malibu-repo", str(self.tmp / "malibu"),
                "--app-compose-verifier", str(verifier), "--test-app-compose-verifier", str(verifier),
                "--test-signer-pins", stub_pins, "--gh-bin", str(gh), "--no-wait",
                *self.fx.helper_keys()]
        env = {**os.environ, "MALIBU_RELEASE_SIGNING_KEY_FILE": str(self.fx.release_key),
               "PHALA_CLOUD_API_KEY": self.token}
        proc = subprocess.run(args, capture_output=True, text=True, timeout=120, env=env)
        self.assertEqual(proc.returncode, 10, proc.stderr + proc.stdout)
        self.assertIn("from Phala Cloud CVM attestation", proc.stdout)
        self.assertIn("signed manifest v6 lists the target as current", proc.stdout + proc.stderr)
        self.assertNotIn(self.token, proc.stdout + proc.stderr)
        self.assertNotIn("PHALA_CLOUD_API_KEY", env_dump.read_text())


class HelperPublishTest(unittest.TestCase):
    """publish against a fake MalibuAI/malibu clone, a stub signer and a stub gh."""

    def setUp(self) -> None:
        self.fx = ManifestFixture()
        self.addCleanup(self.fx.close)
        self.info, self.compose = worker_info()
        self.fx.extra["/prpc/Worker.Info"] = self.info
        self.fx.publish([release("ab" * 32)])
        self.root = Path(tempfile.mkdtemp())
        self.gh_log = self.root / "gh.log"

    def gh(self, rc: int = 0) -> Path:
        gh = self.root / f"gh{rc}"
        gh.write_text(f"#!/usr/bin/env bash\nprintf '%s\\n' \"$*\" >> '{self.gh_log}'\n"
                      + ("echo https://github.com/MalibuAI/malibu/pull/990\n" if rc == 0 else f"exit {rc}\n"))
        gh.chmod(0o755)
        return gh

    def publish(self, signer: str = STUB_SIGNER, gh_rc: int = 0, pins: str | None = None) -> subprocess.CompletedProcess:
        verifier, stub_pins = publish_stubs(self.root, 0, signer)
        args = ["node", str(HELPER), "publish", "--manifest-url", self.fx.manifest_url,
                "--target-url", f"{self.fx.origin}/prpc/Worker.Info", "--expect-instance-id", INSTANCE,
                "--reference", str(REFERENCE_PATH), "--commit", "2" * 40, "--malibu-repo", str(self.root / "malibu"),
                "--app-compose-verifier", str(verifier), "--test-app-compose-verifier", str(verifier),
                "--test-signer-pins", pins or stub_pins, "--gh-bin", str(self.gh(gh_rc)), "--no-wait",
                *self.fx.helper_keys()]
        env = {**os.environ, "MALIBU_RELEASE_SIGNING_KEY_FILE": str(self.fx.release_key)}
        return subprocess.run(args, capture_output=True, text=True, timeout=120, env=env)

    def remote_branches(self) -> str:
        return subprocess.run(["git", "--git-dir", str(self.root / "origin.git"), "branch"],
                              capture_output=True, text=True).stdout

    def test_publish_signs_and_opens_a_pr(self) -> None:
        fake_malibu(self.fx, self.root)
        proc = self.publish()
        # --no-wait: the PR is open but the site does not list the target yet.
        self.assertEqual(proc.returncode, 10, proc.stderr + proc.stdout)
        self.assertIn("signed manifest v6 lists the target as current", proc.stdout + proc.stderr)
        self.assertIn("pr create -R MalibuAI/malibu", self.gh_log.read_text())
        self.assertIn("enclave-release/", self.remote_branches())
        self.assertNotIn(str(self.fx.release_key), proc.stdout + proc.stderr)

    def test_publish_refuses_a_signer_that_is_not_pinned(self) -> None:
        fake_malibu(self.fx, self.root)
        proc = self.publish(pins=f"scripts/sign-enclave-releases.mjs={'0' * 64}")
        self.assertEqual(proc.returncode, 12)
        self.assertIn("not the version pinned", proc.stderr)
        for loader in ("const m = await import('./x.mjs');\n", "import vm from 'node:vm';\n"):
            with self.subTest(loader=loader):
                shutil.rmtree(self.root / "malibu"); shutil.rmtree(self.root / "origin.git")
                fake_malibu(self.fx, self.root, loader + STUB_SIGNER)
                proc = self.publish(signer=loader + STUB_SIGNER)
                self.assertEqual(proc.returncode, 12)
                self.assertIn("refusing to hand it the signing key", proc.stderr)
        self.assertFalse(self.gh_log.exists())

    def test_publish_refuses_a_main_behind_the_site(self) -> None:
        fake_malibu(self.fx, self.root)
        self.fx.publish([release("ab" * 32)], version=9)
        proc = self.publish()
        self.assertEqual(proc.returncode, 12)
        self.assertIn("origin/main holds manifest v5 but the site serves v9", proc.stderr)

    def test_publish_refuses_a_signed_result_that_drops_the_live_current(self) -> None:
        dropping = STUB_SIGNER.replace("...rest];", "];")
        fake_malibu(self.fx, self.root, dropping)
        proc = self.publish(signer=dropping)
        self.assertEqual(proc.returncode, 12, proc.stderr)
        self.assertNotIn("enclave-release/", self.remote_branches())
        self.assertFalse(self.gh_log.exists())

    def test_publish_refuses_unexpected_changed_files(self) -> None:
        extra = STUB_SIGNER + "fs.writeFileSync(`${out}/extra.txt`, 'x');\n"
        fake_malibu(self.fx, self.root, extra)
        proc = self.publish(signer=extra)
        self.assertEqual(proc.returncode, 12, proc.stderr)
        self.assertNotIn("enclave-release/", self.remote_branches())

    def test_publish_deletes_the_pushed_branch_when_the_pr_fails(self) -> None:
        fake_malibu(self.fx, self.root)
        proc = self.publish(gh_rc=1)
        self.assertEqual(proc.returncode, 12, proc.stderr)
        self.assertNotIn("enclave-release/", self.remote_branches())
        wts = subprocess.run(["git", "-C", str(self.root / "malibu"), "worktree", "list"], capture_output=True, text=True).stdout
        self.assertEqual(len(wts.strip().splitlines()), 1, wts)


if __name__ == "__main__":
    unittest.main()
