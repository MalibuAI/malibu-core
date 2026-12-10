import json
import tempfile
import unittest
from pathlib import Path

from scripts.release.gen_confinement_manifest import build_manifest, main
from scripts.release.verify_binary_zdr import DEFAULT_BANNED_SYMBOL_PREFIXES


class TestConfinementManifest(unittest.TestCase):
    def test_deterministic_manifest_generation(self) -> None:
        with tempfile.TemporaryDirectory() as td:
            root = Path(td)
            bin_a = root / "tee-router-linux-amd64"
            bin_a.write_bytes(b"ELF-TEST-BINARY")
            prof_a = root / "gateway-tee.seccomp.json"
            prof_a.write_text('{"defaultAction":"SCMP_ACT_ERRNO"}\n', encoding="utf-8")
            spec_a = root / "zdr-confinement.spec.json"
            spec_a.write_text('{"id":"zdr-confinement"}\n', encoding="utf-8")
            out_path = root / "manifest.json"

            rc = main([
                "--release-version", "v1.2.3",
                "--git-commit", "0123456789abcdef",
                "--artifact", f"tee-router={bin_a}",
                "--profile", f"gateway-tee={prof_a}",
                "--zdr-spec", str(spec_a),
                "--out", str(out_path),
            ])
            self.assertEqual(rc, 0)
            data = json.loads(out_path.read_text(encoding="utf-8"))
            self.assertEqual(data["schema"], "malibu.confinement-manifest.v1")
            self.assertEqual(data["release_version"], "v1.2.3")
            self.assertEqual(len(data["artifacts"]), 1)
            self.assertEqual(len(data["artifacts"][0]["sha256"]), 64)
            self.assertEqual(len(data["confinement_profiles"]), 1)
            self.assertEqual(data["zdr_formal_spec"]["path"], "zdr-confinement.spec.json")

            # Re-running produces identical bytes
            out_path_2 = root / "manifest2.json"
            rc2 = main([
                "--release-version", "v1.2.3",
                "--git-commit", "0123456789abcdef",
                "--artifact", f"tee-router={bin_a}",
                "--profile", f"gateway-tee={prof_a}",
                "--zdr-spec", str(spec_a),
                "--out", str(out_path_2),
            ])
            self.assertEqual(rc2, 0)
            self.assertEqual(out_path.read_bytes(), out_path_2.read_bytes())

    def _write_proof(self, root: Path, binary: Path, **overrides: object) -> Path:
        import hashlib

        proof = {
            "schema": "malibu.binary-zdr-proof.v1",
            "binary_name": "tee-router",
            "binary_sha256": hashlib.sha256(binary.read_bytes()).hexdigest(),
            "allowed_exceptions": [],
            "banned_prefixes": list(DEFAULT_BANNED_SYMBOL_PREFIXES),
            "is_static_elf": True,
            "passed": True,
            "symbol_extractor": "go-tool-nm",
            "symbols_scanned": 10000,
            "violations": [],
        }
        proof.update(overrides)
        path = root / "proof.json"
        path.write_text(json.dumps(proof, sort_keys=True), encoding="utf-8")
        return path

    def test_binary_zdr_proof_zero_exceptions_attached(self) -> None:
        with tempfile.TemporaryDirectory() as td:
            root = Path(td)
            binary = root / "tee-router-linux-amd64"
            binary.write_bytes(b"ELF-TEST-BINARY")
            proof = self._write_proof(root, binary)
            manifest = build_manifest(
                release_version="v1.2.3",
                git_commit="0123456789abcdef",
                artifacts=[("tee-router", binary)],
                confinement_profiles=[],
                binary_zdr_proof_path=proof,
                build_tags=["zdr_ramonly"],
            )
            self.assertIn("-tags=zdr_ramonly", manifest["reproducible_build_flags"])
            entry = manifest["binary_zdr_proof"]
            self.assertEqual(entry["allowed_exceptions"], [])
            self.assertTrue(entry["is_static_elf"])
            self.assertEqual(entry["binary_sha256"], manifest["artifacts"][0]["sha256"])

    def test_binary_zdr_proof_rejects_exceptions_dynamic_and_mismatch(self) -> None:
        cases = {
            "exceptions": {"allowed_exceptions": ["os.WriteFile"]},
            "missing_exceptions": {"allowed_exceptions": None},
            "dynamic": {"is_static_elf": False},
            "mismatch": {"binary_sha256": "0" * 64},
            "failed": {"passed": False},
            "violations": {"violations": ["forbidden symbol linked in binary: os.WriteFile"]},
            "weakened_policy": {"banned_prefixes": []},
            "override_extractor": {"symbol_extractor": "override"},
            "no_symbols": {"symbols_scanned": 0},
            "bool_symbols": {"symbols_scanned": True},
            "name_mismatch": {"binary_name": "gateway"},
        }
        for label, overrides in cases.items():
            with self.subTest(label), tempfile.TemporaryDirectory() as td:
                root = Path(td)
                binary = root / "tee-router-linux-amd64"
                binary.write_bytes(b"ELF-TEST-BINARY")
                proof = self._write_proof(root, binary, **overrides)
                with self.assertRaises(ValueError):
                    build_manifest(
                        release_version="v1.2.3",
                        git_commit="0123456789abcdef",
                        artifacts=[("tee-router", binary)],
                        confinement_profiles=[],
                        binary_zdr_proof_path=proof,
                    )

    def test_binary_zdr_proof_requires_artifact(self) -> None:
        with tempfile.TemporaryDirectory() as td:
            root = Path(td)
            binary = root / "tee-router-linux-amd64"
            binary.write_bytes(b"ELF-TEST-BINARY")
            profile = root / "gateway-tee.seccomp.json"
            profile.write_text("{}\n", encoding="utf-8")
            proof = self._write_proof(root, binary)
            with self.assertRaises(ValueError):
                build_manifest(
                    release_version="v1.2.3",
                    git_commit="0123456789abcdef",
                    artifacts=[],
                    confinement_profiles=[("gateway-tee", profile)],
                    binary_zdr_proof_path=proof,
                )

    def test_missing_file_fails_closed(self) -> None:
        rc = main([
            "--release-version", "v1.2.3",
            "--git-commit", "deadbeef",
            "--profile", "/nonexistent/profile.json",
        ])
        self.assertEqual(rc, 2)


if __name__ == "__main__":
    unittest.main()
