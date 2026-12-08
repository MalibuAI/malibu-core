import json
import tempfile
import unittest
from pathlib import Path

from scripts.release.gen_confinement_manifest import build_manifest, main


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

    def test_missing_file_fails_closed(self) -> None:
        rc = main([
            "--release-version", "v1.2.3",
            "--git-commit", "deadbeef",
            "--profile", "/nonexistent/profile.json",
        ])
        self.assertEqual(rc, 2)


if __name__ == "__main__":
    unittest.main()
