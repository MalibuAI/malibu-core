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
