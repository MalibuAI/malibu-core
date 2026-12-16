"""Unit tests for #38 P1 Catalog v2 multi-format artifacts and CB engine_family scoping."""

import importlib.util
import pathlib
import unittest

REPO_ROOT = pathlib.Path(__file__).resolve().parents[2]
CATALOG_RELEASE_PATH = REPO_ROOT / "scripts" / "catalog-release.py"


def _load_catalog_release():
    spec = importlib.util.spec_from_file_location("catalog_release_v2_mod", CATALOG_RELEASE_PATH)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


CR = _load_catalog_release()


class CatalogV2MultiFormatTests(unittest.TestCase):
    def test_nvidia_only_safetensors_primary_and_gguf_split_accepted(self):
        models = {
            "meta-llama/llama-3.3-70b-instruct": {
                "primary_artifact_id": "fp8-vllm",
                "rate_class": "class-120b-moe",
                "artifacts": {
                    "fp8-vllm": {
                        "allowed_runtime_sources": ["vllm_loopback", "sglang_loopback"],
                        "hash": "a" * 64,
                        "hash_algorithm": "macprovider.safetensors-manifest.v1",
                        "kv_cache_dtype": "fp8",
                        "max_context_tokens": 131072,
                        "min_compute_capability": "8.9",
                        "min_memory_gb": 80,
                        "min_ram_gb": 80,
                        "quantization": "fp8",
                        "runtime_format": "safetensors_fp8",
                        "size_bytes": 70_000_000_000,
                        "source_ref": {
                            "kind": "huggingface_revision",
                            "repo_id": "meta-llama/Llama-3.3-70B-Instruct",
                            "revision": "1" * 40,
                        },
                        "verification_status": "verified",
                        "verified_at": "2026-12-16",
                    },
                    "gguf-split-q4": {
                        "allowed_runtime_sources": ["llamacpp_loopback"],
                        "hash": "b" * 64,
                        "hash_algorithm": "macprovider.gguf-split-manifest.v1",
                        "max_context_tokens": 32768,
                        "min_memory_gb": 48,
                        "min_ram_gb": 48,
                        "quantization": "q4_k_m",
                        "runtime_format": "gguf_split",
                        "size_bytes": 42_000_000_000,
                        "source_ref": {
                            "kind": "huggingface_revision",
                            "repo_id": "bartowski/Llama-3.3-70B-Instruct-GGUF",
                            "revision": "2" * 40,
                        },
                        "verification_status": "verified",
                        "verified_at": "2026-12-16",
                    },
                },
            }
        }
        CR.validate_artifact_models(models, "test-v2", allow_unmeasured_size=False)

    def test_invalid_per_artifact_hardware_fields_rejected(self):
        base = {
            "allowed_runtime_sources": ["vllm_loopback"],
            "hash": "c" * 64,
            "hash_algorithm": "macprovider.safetensors-manifest.v1",
            "min_ram_gb": 80,
            "quantization": "bf16",
            "runtime_format": "safetensors_bf16",
            "size_bytes": 140_000_000_000,
            "source_ref": {
                "kind": "huggingface_revision",
                "repo_id": "org/Test-70B",
                "revision": "3" * 40,
            },
            "verification_status": "verified",
            "verified_at": "2026-12-16",
        }
        for field, bad_val in [
            ("min_compute_capability", "sm_90"),
            ("kv_cache_dtype", "int2"),
            ("max_context_tokens", 0),
            ("min_memory_gb", -4),
        ]:
            entry = dict(base, **{field: bad_val})
            models = {"org/test-70b": {"primary_artifact_id": "bf16", "artifacts": {"bf16": entry}}}
            with self.assertRaises(CR.CatalogError):
                CR.validate_artifact_models(models, "test-bad", allow_unmeasured_size=False)


if __name__ == "__main__":
    unittest.main()
