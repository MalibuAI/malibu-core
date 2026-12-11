#!/usr/bin/env python3
"""Hermetic unit tests for MLX quantization precision floor & quality gate (#73)."""
from __future__ import annotations

import copy
import hashlib
import importlib.util
import json
import pathlib
import subprocess
import sys
import tempfile
import unittest

ROOT = pathlib.Path(__file__).resolve().parents[2]
GATE_SCRIPT = ROOT / "scripts" / "mlx_admission_gate.py"
CATALOG_SCRIPT = ROOT / "scripts" / "catalog-release.py"
CORPUS_PATH = ROOT / "scripts" / "tests" / "fixtures" / "artifact_feed_conformance.json"


def _load(name: str, path: pathlib.Path):
    spec = importlib.util.spec_from_file_location(name, path)
    mod = importlib.util.module_from_spec(spec)
    sys.modules[name] = mod
    spec.loader.exec_module(mod)
    return mod


gate = _load("mlx_admission_gate_test_mod", GATE_SCRIPT)
cr = _load("catalog_release_for_mlx_gate", CATALOG_SCRIPT)

HASH_A = "11" * 32
HASH_B = "22" * 32
HASH_C = "33" * 32
REV_A = "a" * 40
REV_B = "b" * 40


def make_mlx_artifact(
    quant: str,
    h: str,
    repo_id: str = "mlx-community/Test-Model-4bit",
    rev: str = REV_A,
    status: str = "verified",
) -> dict:
    return {
        "allowed_runtime_sources": ["mlx_cache"],
        "hash": h,
        "hash_algorithm": "macprovider.snapshot-manifest.v1",
        "min_ram_gb": 16,
        "quantization": quant,
        "runtime_format": "mlx_safetensors",
        "size_bytes": 1000000,
        "source_ref": {
            "kind": "huggingface_revision",
            "repo_id": repo_id,
            "revision": rev,
        },
        "verification_status": status,
        "verified_at": "2026-12-10" if status == "verified" else None,
    }


def make_gate_doc(model_floors: dict | None = None, records: dict | None = None) -> dict:
    return {
        "schema_version": gate.SCHEMA_VERSION,
        "default_policy": {
            "min_effective_bits": 4.0,
            "max_perplexity_delta_pct": 2.5,
            "max_kl_divergence": 0.05,
            "require_tool_conformance": True,
            "require_json_conformance": True,
        },
        "model_floors": model_floors or {},
        "records": records or {},
    }


def make_passing_record(
    *,
    artifact_hash: str = HASH_B,
    quantization: str = "8bit",
    effective_bits: float = 8.0,
    ref_id: str = "mlx-4bit",
    ref_hash: str = HASH_A,
    ref_ppl: float = 6.40,
    cand_ppl: float = 6.35,
    kl_div: float = 0.012,
) -> dict:
    delta = round(((cand_ppl - ref_ppl) / ref_ppl) * 100.0, 4)
    return {
        "artifact_hash": artifact_hash,
        "hash_algorithm": "macprovider.snapshot-manifest.v1",
        "quantization": quantization,
        "effective_bits": effective_bits,
        "reference_artifact_id": ref_id,
        "reference_artifact_hash": ref_hash,
        "evaluated_at": "2026-12-11T00:00:00Z",
        "eval_dataset_id": "malibu-mlx-gate-v1",
        "eval_sample_count": 128,
        "metrics": {
            "reference_perplexity": ref_ppl,
            "candidate_perplexity": cand_ppl,
            "perplexity_delta_pct": delta,
            "kl_divergence": kl_div,
        },
        "conformance": {
            "tool_call_pass_rate": 1.0,
            "tool_call_samples": 10,
            "tool_call_passed": True,
            "json_schema_pass_rate": 1.0,
            "json_schema_samples": 10,
            "json_schema_passed": True,
        },
        "verdict": "pass",
    }


class ParseMLXQuantizationTests(unittest.TestCase):
    def test_approved_formats(self) -> None:
        cases = [
            ("4bit", "bit", 4.0),
            ("8bit", "bit", 8.0),
            ("2bit", "bit", 2.0),
            ("1.58bit", "bit", 1.58),
            ("bf16", "bf16", 16.0),
            ("fp16", "fp16", 16.0),
            ("fp8", "fp8", 8.0),
            ("mxfp8", "mxfp8", 8.0),
            ("mxfp4", "mxfp4", 4.0),
            ("nvfp4", "nvfp4", 4.0),
            ("MXFP4-Q8", "mxfp4", 4.0),
            ("affine-4bit-g64", "affine", 4.0),
            ("affine-8bit-g128", "affine", 8.0),
            ("q4_0", "q", 4.0),
            ("q8_0", "q", 8.0),
            ("mxfp4-experts-mxfp8-attention-g32", "mxfp4", 4.0),
            ("oq4e-mixed-4-8bit-g64", "oq", 4.0),
            ("oq4e-mixed-4-5-6-8bit-g64", "oq", 4.0),
            ("oq4e-nvfp4-experts-affine4-affine8-mixed", "oq", 4.0),
            ("oq3e-affine3-g64-mxfp8-mixed", "oq", 3.0),
        ]
        for raw, family, bits in cases:
            with self.subTest(quant=raw):
                parsed = gate.parse_mlx_quantization(raw)
                self.assertEqual(parsed.family, family)
                self.assertEqual(parsed.effective_bits, bits)

    def test_malformed_quantizations_rejected(self) -> None:
        bad = [
            "",
            "   ",
            " 4bit",
            "4bit ",
            "0bit",
            "17bit",
            "fast-quant",
            "auto",
            "4bit;drop",
            "affine-4bit-g17",
            "oq4e-mixed-2-8bit-g64",
            "oq4e-unknown-g64",
            "oq4e-",
            "oq4e--g64",
            None,
            4,
        ]
        for raw in bad:
            with self.subTest(quant=raw):
                with self.assertRaises(gate.MLXAdmissionGateError):
                    gate.parse_mlx_quantization(raw)


class PrecisionFloorTests(unittest.TestCase):
    def test_passing_multi_variant_models(self) -> None:
        models = {
            "org/model-a": {
                "primary_artifact_id": "mlx-4bit",
                "artifacts": {
                    "mlx-4bit": make_mlx_artifact("4bit", HASH_A),
                    "mlx-8bit": make_mlx_artifact("8bit", HASH_B, "mlx-community/Test-Model-8bit", REV_B),
                    "mlx-bf16": make_mlx_artifact("bf16", HASH_C, "mlx-community/Test-Model-bf16", REV_B),
                },
            },
            "org/model-2bit-isolated": {
                "primary_artifact_id": "mlx-2bit",
                "artifacts": {
                    "mlx-2bit": make_mlx_artifact("2bit", HASH_A),
                },
            },
        }
        parsed = gate.validate_mlx_precision_floors(models)
        self.assertEqual(parsed["org/model-a"]["mlx-8bit"].effective_bits, 8.0)
        self.assertEqual(parsed["org/model-2bit-isolated"]["mlx-2bit"].effective_bits, 2.0)

    def test_rejects_below_floor_quants_targeting_higher_precision_key(self) -> None:
        for bad_quant in ("2bit", "3bit", "1.58bit", "affine-3bit-g64", "oq3e-affine3-g64-mxfp8-mixed"):
            with self.subTest(quant=bad_quant):
                models = {
                    "org/model-a": {
                        "primary_artifact_id": "mlx-4bit",
                        "artifacts": {
                            "mlx-4bit": make_mlx_artifact("4bit", HASH_A),
                            "mlx-low": make_mlx_artifact(bad_quant, HASH_B, "mlx-community/Test-Model-Low", REV_B),
                        },
                    }
                }
                with self.assertRaises(gate.MLXAdmissionGateError) as ctx:
                    gate.validate_mlx_precision_floors(models)
                self.assertIn("below the precision floor (4-bit)", str(ctx.exception))
                self.assertIn("separate canonical model key", str(ctx.exception))

    def test_rejects_4bit_targeting_8bit_primary_even_with_lower_explicit_floor(self) -> None:
        models = {
            "org/model-8bit": {
                "primary_artifact_id": "mlx-8bit",
                "artifacts": {
                    "mlx-8bit": make_mlx_artifact("8bit", HASH_A),
                    "mlx-4bit": make_mlx_artifact("4bit", HASH_B, "mlx-community/Test-Model-4bit", REV_B),
                },
            }
        }
        with self.assertRaises(gate.MLXAdmissionGateError) as ctx:
            gate.validate_mlx_precision_floors(models)
        self.assertIn("below the precision floor (8-bit)", str(ctx.exception))

        # Explicit per-model floor cannot weaken below the primary artifact's precision.
        with self.assertRaises(gate.MLXAdmissionGateError) as ctx2:
            gate.validate_mlx_precision_floors(
                models,
                model_floors={"org/model-8bit": {"min_effective_bits": 4.0}},
            )
        self.assertIn("cannot be lower than primary artifact", str(ctx2.exception))

        # Explicit per-model floor CAN tighten a 4-bit primary's floor (e.g., requiring >= 8-bit).
        models_4bit = {
            "org/model-tight": {
                "primary_artifact_id": "mlx-4bit",
                "artifacts": {
                    "mlx-4bit": make_mlx_artifact("4bit", HASH_A),
                    "mlx-8bit": make_mlx_artifact("8bit", HASH_B, "mlx-community/Test-Model-8bit", REV_B),
                },
            }
        }
        with self.assertRaises(gate.MLXAdmissionGateError) as ctx3:
            gate.validate_mlx_precision_floors(
                models_4bit,
                model_floors={"org/model-tight": {"min_effective_bits": 8.0}},
            )
        self.assertIn("below the precision floor (8-bit)", str(ctx3.exception))

    def test_rejects_explicit_sub_4bit_floor_on_multi_variant_key(self) -> None:
        models = {
            "org/model-low": {
                "primary_artifact_id": "mlx-3bit",
                "artifacts": {
                    "mlx-3bit": make_mlx_artifact("3bit", HASH_A),
                    "mlx-4bit": make_mlx_artifact("4bit", HASH_B, "mlx-community/Test-Model-4bit", REV_B),
                },
            }
        }
        with self.assertRaises(gate.MLXAdmissionGateError) as ctx:
            gate.validate_mlx_precision_floors(
                models,
                model_floors={"org/model-low": {"min_effective_bits": 3.0}},
            )
        self.assertIn("below the 4-bit minimum", str(ctx.exception))

    def test_enforces_allowed_quantization_families(self) -> None:
        models = {
            "org/model-fam": {
                "primary_artifact_id": "mlx-4bit",
                "artifacts": {
                    "mlx-4bit": make_mlx_artifact("4bit", HASH_A),
                    "mlx-mxfp4": make_mlx_artifact("mxfp4", HASH_B, "mlx-community/Test-Model-mxfp4", REV_B),
                },
            }
        }
        with self.assertRaises(gate.MLXAdmissionGateError) as ctx:
            gate.validate_mlx_precision_floors(
                models,
                model_floors={
                    "org/model-fam": {
                        "min_effective_bits": 4.0,
                        "allowed_quantization_families": ["bit", "bf16"],
                    }
                },
            )
        self.assertIn("not in allowed_quantization_families", str(ctx.exception))


class QualityGateValidationTests(unittest.TestCase):
    def _multi_models(self) -> dict:
        return {
            "org/model-a": {
                "primary_artifact_id": "mlx-4bit",
                "artifacts": {
                    "mlx-4bit": make_mlx_artifact("4bit", HASH_A),
                    "mlx-8bit": make_mlx_artifact("8bit", HASH_B, "mlx-community/Test-Model-8bit", REV_B),
                },
            }
        }

    def test_passing_quality_gate_record(self) -> None:
        doc = make_gate_doc(records={"org/model-a": {"mlx-8bit": make_passing_record()}})
        gate.require_mlx_admission_quality_gate(self._multi_models(), doc)

    def test_missing_quality_gate_record_rejected(self) -> None:
        doc = make_gate_doc()
        with self.assertRaises(gate.MLXAdmissionGateError) as ctx:
            gate.require_mlx_admission_quality_gate(self._multi_models(), doc)
        self.assertIn("missing MLX admission quality-gate record", str(ctx.exception))

    def test_hash_and_reference_mismatches_rejected(self) -> None:
        base_rec = make_passing_record()
        for field, bad_val, want in [
            ("artifact_hash", HASH_C, "does not match artifact hash"),
            ("reference_artifact_hash", HASH_C, "does not match primary artifact hash"),
            ("reference_artifact_id", "mlx-other", "does not match primary_artifact_id"),
            ("quantization", "bf16", "does not match artifact quantization"),
        ]:
            with self.subTest(field=field):
                rec = copy.deepcopy(base_rec)
                rec[field] = bad_val
                if field == "quantization":
                    rec["effective_bits"] = 16.0
                doc = make_gate_doc(records={"org/model-a": {"mlx-8bit": rec}})
                with self.assertRaises(gate.MLXAdmissionGateError) as ctx:
                    gate.require_mlx_admission_quality_gate(self._multi_models(), doc)
                self.assertIn(want, str(ctx.exception))

    def test_metric_and_conformance_failures_rejected(self) -> None:
        # Perplexity delta exceeds 2.5%
        rec = make_passing_record(ref_ppl=6.0, cand_ppl=6.3)
        with self.assertRaises(gate.MLXAdmissionGateError) as ctx:
            gate.require_mlx_admission_quality_gate(
                self._multi_models(),
                make_gate_doc(records={"org/model-a": {"mlx-8bit": rec}}),
            )
        self.assertIn("perplexity_delta_pct", str(ctx.exception))

        # Fabricated perplexity delta disagrees with raw perplexities
        rec_fab = make_passing_record(ref_ppl=6.0, cand_ppl=6.3)
        rec_fab["metrics"]["perplexity_delta_pct"] = 0.5
        with self.assertRaises(gate.MLXAdmissionGateError) as ctx:
            gate.require_mlx_admission_quality_gate(
                self._multi_models(),
                make_gate_doc(records={"org/model-a": {"mlx-8bit": rec_fab}}),
            )
        self.assertIn("disagrees with recomputed", str(ctx.exception))

        # KL divergence exceeds 0.05
        rec_kl = make_passing_record(kl_div=0.09)
        with self.assertRaises(gate.MLXAdmissionGateError) as ctx:
            gate.require_mlx_admission_quality_gate(
                self._multi_models(),
                make_gate_doc(records={"org/model-a": {"mlx-8bit": rec_kl}}),
            )
        self.assertIn("kl_divergence", str(ctx.exception))

        # Tool conformance failed
        rec_tool = make_passing_record()
        rec_tool["conformance"]["tool_call_pass_rate"] = 0.9
        rec_tool["conformance"]["tool_call_passed"] = False
        with self.assertRaises(gate.MLXAdmissionGateError) as ctx:
            gate.require_mlx_admission_quality_gate(
                self._multi_models(),
                make_gate_doc(records={"org/model-a": {"mlx-8bit": rec_tool}}),
            )
        self.assertIn("tool-calling conformance failed", str(ctx.exception))

        # JSON conformance failed
        rec_json = make_passing_record()
        rec_json["conformance"]["json_schema_pass_rate"] = 0.8
        rec_json["conformance"]["json_schema_passed"] = False
        with self.assertRaises(gate.MLXAdmissionGateError) as ctx:
            gate.require_mlx_admission_quality_gate(
                self._multi_models(),
                make_gate_doc(records={"org/model-a": {"mlx-8bit": rec_json}}),
            )
        self.assertIn("JSON-schema conformance failed", str(ctx.exception))

    def test_malformed_gate_documents_rejected(self) -> None:
        # Duplicate JSON key
        with self.assertRaises(gate.MLXAdmissionGateError):
            gate.validate_quality_gate_document(b'{"schema_version":"a","schema_version":"b"}')
        # Non-finite JSON constant
        with self.assertRaises(gate.MLXAdmissionGateError):
            gate.validate_quality_gate_document(b'{"x":NaN}')
        # Unexpected top-level field
        bad_doc = make_gate_doc()
        bad_doc["extra"] = True
        with self.assertRaises(gate.MLXAdmissionGateError):
            gate.validate_quality_gate_document(bad_doc)
        # Default floor below 4-bit
        bad_floor = make_gate_doc()
        bad_floor["default_policy"]["min_effective_bits"] = 3.0
        with self.assertRaises(gate.MLXAdmissionGateError):
            gate.validate_quality_gate_document(bad_floor)


class EvaluatorAndCLITests(unittest.TestCase):
    def test_evaluate_variant_quality_pass_and_fail(self) -> None:
        doc = make_gate_doc()
        rec, failures = gate.evaluate_variant_quality(
            model_key="org/model-a",
            artifact_id="mlx-8bit",
            artifact_hash=HASH_B,
            quantization="8bit",
            reference_artifact_id="mlx-4bit",
            reference_artifact_hash=HASH_A,
            reference_quantization="4bit",
            reference_perplexity=6.5,
            candidate_perplexity=6.45,
            kl_divergence=0.01,
            tool_call_results=[True, True, True],
            json_schema_results=[True, True, True],
            eval_dataset_id="malibu-mlx-gate-v1",
            eval_sample_count=64,
            gate_doc=doc,
            evaluated_at="2026-12-11T00:00:00Z",
        )
        self.assertEqual(failures, [])
        self.assertEqual(rec["verdict"], "pass")

        # Sub-floor 2bit + bad KL + failed tool call
        rec_fail, failures_fail = gate.evaluate_variant_quality(
            model_key="org/model-a",
            artifact_id="mlx-2bit",
            artifact_hash=HASH_B,
            quantization="2bit",
            reference_artifact_id="mlx-4bit",
            reference_artifact_hash=HASH_A,
            reference_quantization="4bit",
            reference_perplexity=6.5,
            candidate_perplexity=7.5,
            kl_divergence=0.25,
            tool_call_results=[True, False],
            json_schema_results=[True, True],
            eval_dataset_id="malibu-mlx-gate-v1",
            eval_sample_count=64,
            gate_doc=doc,
            evaluated_at="2026-12-11T00:00:00Z",
        )
        self.assertEqual(rec_fail["verdict"], "fail")
        self.assertEqual(len(failures_fail), 4)

    def test_cli_parse_quant_and_evaluate_write(self) -> None:
        proc = subprocess.run(
            [sys.executable, str(GATE_SCRIPT), "parse-quant", "oq4e-mixed-4-8bit-g64"],
            capture_output=True, text=True, check=False,
        )
        self.assertEqual(proc.returncode, 0, proc.stderr)
        self.assertEqual(json.loads(proc.stdout)["effective_bits"], 4.0)

        bad_proc = subprocess.run(
            [sys.executable, str(GATE_SCRIPT), "parse-quant", "not-a-quant"],
            capture_output=True, text=True, check=False,
        )
        self.assertNotEqual(bad_proc.returncode, 0)

        with tempfile.TemporaryDirectory() as td:
            td_path = pathlib.Path(td)
            gate_file = td_path / "gate.json"
            gate_file.write_text(json.dumps(make_gate_doc()), encoding="utf-8")
            inp = td_path / "eval.json"
            inp.write_text(json.dumps({
                "model_key": "org/model-a",
                "artifact_id": "mlx-8bit",
                "artifact_hash": HASH_B,
                "quantization": "8bit",
                "reference_artifact_id": "mlx-4bit",
                "reference_artifact_hash": HASH_A,
                "reference_quantization": "4bit",
                "reference_perplexity": 6.4,
                "candidate_perplexity": 6.38,
                "kl_divergence": 0.008,
                "tool_call_results": [True, True],
                "json_schema_results": [True, True],
                "eval_dataset_id": "malibu-mlx-gate-v1",
                "eval_sample_count": 32,
                "evaluated_at": "2026-12-11T00:00:00Z",
            }), encoding="utf-8")
            ev = subprocess.run(
                [sys.executable, str(GATE_SCRIPT), "evaluate", "--gate", str(gate_file), "--input", str(inp), "--write"],
                capture_output=True, text=True, check=False,
            )
            self.assertEqual(ev.returncode, 0, ev.stderr)
            written = gate.load_gate_document(gate_file)
            self.assertEqual(written["records"]["org/model-a"]["mlx-8bit"]["verdict"], "pass")


class CatalogReleaseIntegrationTests(unittest.TestCase):
    def test_build_artifact_feed_enforces_quality_gate_and_tier2_binding(self) -> None:
        corpus = json.loads(CORPUS_PATH.read_text(encoding="utf-8"))
        candidate_obj = copy.deepcopy(corpus["candidate"])
        candidate_bytes = cr.canonical_bytes(candidate_obj)
        source_obj = {
            "schema_version": cr.ARTIFACT_SOURCE_SCHEMA,
            "source": cr.ARTIFACT_FEED_SOURCE_VALUE,
            "models": copy.deepcopy(corpus["feed"]["models"]),
        }
        primary_hash = source_obj["models"]["test-model"]["artifacts"]["mlx-4bit"]["hash"]
        source_obj["models"]["test-model"]["artifacts"]["mlx-8bit"] = make_mlx_artifact(
            "8bit", HASH_C, "mlx-community/Test-Model-8bit", REV_B,
        )

        # Without quality-gate record, build_artifact_feed must reject.
        with self.assertRaises(cr.CatalogError) as ctx:
            cr.build_artifact_feed(source_obj, candidate_bytes, candidate_obj, quality_gate_doc=make_gate_doc())
        self.assertIn("missing MLX admission quality-gate record", str(ctx.exception))

        # With passing quality-gate record, build_artifact_feed succeeds and tier2 binding passes.
        passing_gate = make_gate_doc(
            records={
                "test-model": {
                    "mlx-8bit": make_passing_record(
                        artifact_hash=HASH_C,
                        quantization="8bit",
                        effective_bits=8.0,
                        ref_id="mlx-4bit",
                        ref_hash=primary_hash,
                    )
                }
            }
        )
        feed_bytes = cr.build_artifact_feed(source_obj, candidate_bytes, candidate_obj, quality_gate_doc=passing_gate)
        parsed_feed = cr.validate_artifact_feed(feed_bytes, candidate_bytes, candidate_obj)
        self.assertIn("mlx-8bit", parsed_feed["models"]["test-model"]["artifacts"])

        # Multi-hash Tier-2 catalog carrying both variants binds cleanly.
        tier2_doc = {
            "catalog_id": "test-tier2",
            "issued_at": "2026-07-10T00:00:00Z",
            "expires_at": "2027-07-10T00:00:00Z",
            "version": 1,
            "models": [
                {
                    "artifact_kind": "mlx_snapshot",
                    "hash_scope": "snapshot_manifest_v1",
                    "model_id": "mlx-community/Test-Model-4bit",
                    "sha256": primary_hash,
                    "source": "huggingface",
                },
                {
                    "artifact_kind": "mlx_snapshot",
                    "hash_scope": "snapshot_manifest_v1",
                    "model_id": "mlx-community/Test-Model-8bit",
                    "sha256": HASH_C,
                    "source": "huggingface",
                },
            ],
        }
        cr.check_tier2_binding(candidate_bytes, json.dumps(tier2_doc).encode("utf-8"))

    def test_shared_artifact_feed_conformance_corpus_parity(self) -> None:
        """Every case in scripts/tests/fixtures/artifact_feed_conformance.json
        must yield the exact same accept/reject verdict in Python catalog-release.py
        as in Go coordinator TestCatalogArtifactsSharedConformanceCorpus."""
        corpus = json.loads(CORPUS_PATH.read_text(encoding="utf-8"))
        self.assertEqual(len(corpus["cases"]), corpus["case_count"])

        def apply_ops(obj: dict, ops: list[dict]) -> None:
            for op in ops:
                target = obj
                for key in op["path"][:-1]:
                    target = target[key]
                leaf = op["path"][-1]
                if op["op"] == "set":
                    target[leaf] = op["value"]
                elif op["op"] == "delete":
                    target.pop(leaf, None)
                else:
                    raise AssertionError(f"unknown op {op['op']!r}")

        for tc in corpus["cases"]:
            with self.subTest(case=tc["name"]):
                cand = copy.deepcopy(corpus["candidate"])
                apply_ops(cand, tc.get("candidate_ops", []))
                cand_bytes = json.dumps(cand, sort_keys=True, separators=(",", ":")).encode("utf-8")
                feed = copy.deepcopy(corpus["feed"])
                feed["candidate_catalog_sha256"] = hashlib.sha256(cand_bytes).hexdigest()
                apply_ops(feed, tc.get("ops", []))
                feed_bytes = json.dumps(feed, sort_keys=True, separators=(",", ":")).encode("utf-8")

                if tc["expect"] == "accept":
                    cr.validate_artifact_feed(feed_bytes, cand_bytes, cand)
                else:
                    with self.assertRaises(cr.CatalogError):
                        cr.validate_artifact_feed(feed_bytes, cand_bytes, cand)


if __name__ == "__main__":
    unittest.main()
