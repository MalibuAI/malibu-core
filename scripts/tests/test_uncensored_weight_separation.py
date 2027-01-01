"""Unit tests for #38 P0 uncensored/abliterated/heretic weight separation."""

import importlib.util
import json
import pathlib
import unittest

REPO_ROOT = pathlib.Path(__file__).resolve().parents[2]
CATALOG_RELEASE_PATH = REPO_ROOT / "scripts" / "catalog-release.py"


def _load_catalog_release():
    spec = importlib.util.spec_from_file_location("catalog_release_mod", CATALOG_RELEASE_PATH)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


CR = _load_catalog_release()


def _base_mlx(repo_id: str, notes: str = "Primary MLX artifact.") -> dict:
    return {
        "allowed_runtime_sources": ["mlx_cache"],
        "hash": "a" * 64,
        "hash_algorithm": "macprovider.snapshot-manifest.v1",
        "min_ram_gb": 16,
        "notes": notes,
        "quantization": "4bit",
        "runtime_format": "mlx_safetensors",
        "size_bytes": 123456,
        "source_ref": {
            "kind": "huggingface_revision",
            "repo_id": repo_id,
            "revision": "1" * 40,
        },
        "verification_status": "verified",
        "verified_at": "2026-09-01",
    }


def _base_gguf(repo_id: str, file_path: str, notes: str = "NVIDIA GGUF.") -> dict:
    return {
        "allowed_runtime_sources": ["llamacpp_loopback"],
        "hash": "b" * 64,
        "hash_algorithm": "macprovider.gguf-file.v1",
        "min_ram_gb": 16,
        "notes": notes,
        "quantization": "q4_k_m",
        "runtime_format": "gguf",
        "size_bytes": 654321,
        "source_ref": {
            "kind": "huggingface_revision",
            "repo_id": repo_id,
            "revision": "2" * 40,
            "file_path": file_path,
        },
        "verification_status": "verified",
        "verified_at": "2026-09-01",
    }


class UncensoredWeightSeparationTests(unittest.TestCase):
    def test_heretic_gguf_under_censored_model_rejected(self):
        models = {
            "qwen/qwen3.6-35b-a3b": {
                "primary_artifact_id": "mlx-4bit",
                "rate_class": "class-30b-moe",
                "artifacts": {
                    "mlx-4bit": _base_mlx("mlx-community/Qwen3.6-35B-A3B-4bit"),
                    "gguf-q4": _base_gguf(
                        "llmfan46/Qwen3.6-35B-A3B-uncensored-heretic-GGUF",
                        "Qwen3.6-35B-A3B-uncensored-heretic-Q4_K_M.gguf",
                    ),
                },
            }
        }
        with self.assertRaises(CR.CatalogError) as ctx:
            CR.validate_artifact_models(models, "test", allow_unmeasured_size=False)
        self.assertIn("uncensored/abliterated/heretic artifact may not be attached", str(ctx.exception))

    def test_abliterated_artifact_id_under_censored_model_rejected(self):
        models = {
            "test-model": {
                "primary_artifact_id": "mlx-4bit",
                "artifacts": {
                    "mlx-4bit": _base_mlx("mlx-community/Test-Model-4bit"),
                    "gguf-abliterated": _base_gguf("bartowski/Test-Model-GGUF", "Test-Model-Q4_K_M.gguf"),
                },
            }
        }
        with self.assertRaises(CR.CatalogError) as ctx:
            CR.validate_artifact_models(models, "test", allow_unmeasured_size=False)
        self.assertIn("uncensored/abliterated/heretic artifact may not be attached", str(ctx.exception))

    def test_heretic_notes_under_censored_model_rejected(self):
        models = {
            "test-model": {
                "primary_artifact_id": "mlx-4bit",
                "artifacts": {
                    "mlx-4bit": _base_mlx("mlx-community/Test-Model-4bit"),
                    "gguf-q4": _base_gguf("bartowski/Test-Model-GGUF", "Test-Model-Q4_K_M.gguf", notes="Heretic tune"),
                },
            }
        }
        with self.assertRaises(CR.CatalogError) as ctx:
            CR.validate_artifact_models(models, "test", allow_unmeasured_size=False)
        self.assertIn("uncensored/abliterated/heretic artifact may not be attached", str(ctx.exception))

    def test_censored_artifact_under_uncensored_model_rejected(self):
        models = {
            "qwen/qwen3.8-27b-uncensored": {
                "primary_artifact_id": "mlx-4bit",
                "artifacts": {
                    "mlx-4bit": _base_mlx("mlx-community/Qwen3.8-27B-4bit"),
                },
            }
        }
        with self.assertRaises(CR.CatalogError) as ctx:
            CR.validate_artifact_models(models, "test", allow_unmeasured_size=False)
        self.assertIn("uncensored/abliterated/heretic model_id requires", str(ctx.exception))

    def test_matching_censored_and_uncensored_models_accepted(self):
        models = {
            "test-model": {
                "primary_artifact_id": "mlx-4bit",
                "artifacts": {
                    "mlx-4bit": _base_mlx("mlx-community/Test-Model-4bit"),
                    "gguf-q4": _base_gguf(
                        "bartowski/Test-Model-GGUF",
                        "Test-Model-Q4_K_M.gguf",
                        notes="Standard base weights (not uncensored, not heretic).",
                    ),
                },
            },
            "test-model-uncensored": {
                "primary_artifact_id": "mlx-4bit",
                "artifacts": {
                    "mlx-4bit": _base_mlx("mlx-community/Test-Model-Uncensored-4bit"),
                    "gguf-q4": {
                        **_base_gguf("bartowski/Test-Model-Uncensored-GGUF", "Test-Model-Uncensored-Q4_K_M.gguf"),
                        "hash": "c" * 64,
                    },
                },
            },
        }
        CR.validate_artifact_models(models, "test", allow_unmeasured_size=False)

    def test_committed_artifact_feeds_enforce_uncensored_separation(self):
        for rel in (
            "catalog/autotune/autotune-artifacts-source.json",
            "catalog/autotune/autotune-artifacts.json",
            "catalog/static/autotune-artifacts.json",
        ):
            doc = json.loads((REPO_ROOT / rel).read_text())
            CR.validate_artifact_models(doc["models"], rel, allow_unmeasured_size=(rel.endswith("-source.json")))



class RollbackSeparationGrandfatherTests(unittest.TestCase):
    """A pinned pre-#316 feed is waived only as a rollback target, only for its pins."""

    @staticmethod
    def _censored_model_with_heretic_gguf(artifact_id: str = "gguf-iq4-xs-16gb") -> dict:
        return {
            "google-gemma-4-26b-a4b-it": {
                "primary_artifact_id": "mlx-4bit",
                "rate_class": "class-30b-moe",
                "artifacts": {
                    "mlx-4bit": _base_mlx("mlx-community/gemma-4-26b-a4b-it-4bit"),
                    artifact_id: _base_gguf(
                        "example/gemma-4-26b-a4b-it-heretic-GGUF",
                        "gemma-4-26b-a4b-it-heretic-IQ4_XS.gguf",
                    ),
                },
            }
        }

    def _validate_with_waiver(self, models: dict, waiver: frozenset) -> None:
        token = CR._SEPARATION_WAIVER.set(waiver)
        try:
            CR.validate_artifact_models(models, "test", allow_unmeasured_size=False)
        finally:
            CR._SEPARATION_WAIVER.reset(token)

    def test_pinned_attachment_is_waived(self):
        pins = next(iter(CR.ROLLBACK_SEPARATION_GRANDFATHER.values()))
        self._validate_with_waiver(self._censored_model_with_heretic_gguf(), pins)

    def test_unpinned_attachment_still_rejected_under_waiver(self):
        pins = next(iter(CR.ROLLBACK_SEPARATION_GRANDFATHER.values()))
        with self.assertRaises(CR.CatalogError):
            self._validate_with_waiver(self._censored_model_with_heretic_gguf("gguf-new-heretic"), pins)

    def test_no_waiver_by_default(self):
        self.assertEqual(CR._SEPARATION_WAIVER.get(), frozenset())
        with self.assertRaises(CR.CatalogError):
            CR.validate_artifact_models(self._censored_model_with_heretic_gguf(), "test", allow_unmeasured_size=False)

    def test_pins_match_the_release_ledger(self):
        ledger = json.loads((REPO_ROOT / "catalog/autotune/release-ledger.json").read_text())["releases"]
        self.assertEqual(len(CR.ROLLBACK_SEPARATION_GRANDFATHER), len(CR.ROLLBACK_SEPARATION_GRANDFATHER_RELEASES))
        for release_id, digest in CR.ROLLBACK_SEPARATION_GRANDFATHER_RELEASES.items():
            self.assertIn(release_id, ledger)
            self.assertEqual(ledger[release_id]["feeds"]["autotune-artifacts.json"]["sha256"], digest, release_id)
            self.assertEqual(len(CR.ROLLBACK_SEPARATION_GRANDFATHER[digest]), 4)

    def test_pins_have_not_expired(self):
        import datetime

        expires = datetime.date.fromisoformat(CR.ROLLBACK_SEPARATION_GRANDFATHER_EXPIRES)
        self.assertLessEqual(
            datetime.date.today(),
            expires,
            "ROLLBACK_SEPARATION_GRANDFATHER has expired: remove the pins if their releases have left "
            "the retained window on the coordinator host, or renew the date with a reason",
        )

    def test_feed_waiver_needs_rollback_target_and_a_pinned_digest(self):
        """validate_artifact_feed sets the waiver only for rollback_target=True and a pinned digest."""
        feed = (REPO_ROOT / "catalog/static/autotune-artifacts.json").read_bytes()
        candidate = (REPO_ROOT / "catalog/static/autotune-candidates.json").read_bytes()
        candidate_obj = json.loads(candidate)
        pin = frozenset({("example/model", "example-artifact")})
        seen = []
        original_models = CR.validate_artifact_models
        original_pins = dict(CR.ROLLBACK_SEPARATION_GRANDFATHER)

        def spy(models, label, *, allow_unmeasured_size):
            seen.append(CR._SEPARATION_WAIVER.get())
            return original_models(models, label, allow_unmeasured_size=allow_unmeasured_size)

        CR.validate_artifact_models = spy
        try:
            CR.validate_artifact_feed(feed, candidate, candidate_obj, rollback_target=True)
            CR.ROLLBACK_SEPARATION_GRANDFATHER[CR.hashlib.sha256(feed).hexdigest()] = pin
            CR.validate_artifact_feed(feed, candidate, candidate_obj, rollback_target=False)
            CR.validate_artifact_feed(feed, candidate, candidate_obj, rollback_target=True)
        finally:
            CR.validate_artifact_models = original_models
            CR.ROLLBACK_SEPARATION_GRANDFATHER.clear()
            CR.ROLLBACK_SEPARATION_GRANDFATHER.update(original_pins)
        # unpinned + rollback, pinned + not rollback, pinned + rollback
        self.assertEqual(seen, [frozenset(), frozenset(), pin])
        self.assertEqual(CR._SEPARATION_WAIVER.get(), frozenset())

    def test_verify_directory_cli_has_rollback_target_flag(self):
        source = CATALOG_RELEASE_PATH.read_text()
        self.assertIn('"--rollback-target"', source)
        self.assertIn("args.rollback_target", source)
        lane = (REPO_ROOT / "scripts/catalog-content-release.sh").read_text()
        # $live_expiry_args is empty unless --allow-expired-live-tier2 opts in.
        self.assertIn('verify-directory --rollback-target $live_expiry_args --directory "$LIVE"', lane)
        self.assertIn('verify-directory --directory "$REL"', lane)  # incoming stays strict
        self.assertNotIn('$live_expiry_args --directory "$REL"', lane)
        # The deploy's live check and the pricing-recovery helper judge an
        # already-live release with --allow-expired-tier2, which implies it.
        self.assertIn("rollback_target=rollback_target or allow_expired_tier2", source)
        deploy = (REPO_ROOT / "coordinator/dist/deploy-station-vps.sh").read_text()
        self.assertIn("--allow-expired-tier2 >&2 || exit 4", deploy)
        recover = (REPO_ROOT / "coordinator/dist/coordinator-pricing-recover").read_text()
        self.assertIn('"verify-directory", "--allow-expired-tier2"', recover)

if __name__ == "__main__":
    unittest.main()
