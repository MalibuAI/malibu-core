import json
import tempfile
import unittest
from pathlib import Path

from scripts.release.modelwrap_verity import build_weight_manifest, main


class TestModelwrapVerity(unittest.TestCase):
    def test_deterministic_merkle_root_and_manifest(self) -> None:
        with tempfile.TemporaryDirectory() as td:
            root = Path(td)
            model_dir = root / "weights"
            model_dir.mkdir()
            (model_dir / "config.json").write_text('{"arch":"llama"}\n', encoding="utf-8")
            (model_dir / "model-00001.safetensors").write_bytes(b"A" * 5000)

            out1 = root / "m1.json"
            out2 = root / "m2.json"
            rc1 = main([
                "--model-id", "deepseek/deepseek-v4.1-flash-uncensored-tee",
                "--hf-revision", "0123456789abcdef0123456789abcdef01234567",
                "--model-dir", str(model_dir),
                "--out", str(out1),
            ])
            rc2 = main([
                "--model-id", "deepseek/deepseek-v4.1-flash-uncensored-tee",
                "--hf-revision", "0123456789abcdef0123456789abcdef01234567",
                "--model-dir", str(model_dir),
                "--out", str(out2),
            ])
            self.assertEqual(rc1, 0)
            self.assertEqual(rc2, 0)
            self.assertEqual(out1.read_bytes(), out2.read_bytes())

            data = json.loads(out1.read_text(encoding="utf-8"))
            self.assertEqual(data["schema"], "malibu.model-weight-manifest.v1")
            self.assertEqual(len(data["verity_root_hash"]), 64)
            self.assertEqual(data["file_count"], 2)
            self.assertEqual(data["total_bytes"], 5000 + len('{"arch":"llama"}\n'))

            # Mutating 1 byte changes the Merkle root hash
            (model_dir / "model-00001.safetensors").write_bytes(b"B" + b"A" * 4999)
            m_mutated = build_weight_manifest(
                model_id="deepseek/deepseek-v4.1-flash-uncensored-tee",
                hf_revision="0123456789abcdef0123456789abcdef01234567",
                model_dir=model_dir,
            )
            self.assertNotEqual(data["verity_root_hash"], m_mutated["verity_root_hash"])

    def test_rejects_symlinks_and_empty_dir(self) -> None:
        with tempfile.TemporaryDirectory() as td:
            root = Path(td)
            empty_dir = root / "empty"
            empty_dir.mkdir()
            self.assertEqual(
                main(["--model-id", "m", "--hf-revision", "abcdef1", "--model-dir", str(empty_dir)]),
                2,
            )

            sym_dir = root / "with_sym"
            sym_dir.mkdir()
            target = root / "secret.txt"
            target.write_text("nope", encoding="utf-8")
            (sym_dir / "link.bin").symlink_to(target)
            self.assertEqual(
                main(["--model-id", "m", "--hf-revision", "abcdef1", "--model-dir", str(sym_dir)]),
                2,
            )


if __name__ == "__main__":
    unittest.main()
