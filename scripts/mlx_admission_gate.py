#!/usr/bin/env python3
"""Deterministic MLX quantization precision floor & automated quality gate (#73).

Enforces two admission invariants for multi-variant MLX canonical model keys
(`1 canonical_model_key -> N MLX hashes` sharing one buyer rate-card price):

1. Quantization precision floor:
   - Every `mlx_safetensors` artifact must declare a well-formed, approved MLX
     quantization descriptor whose effective bit-width is parsed deterministically.
   - Any canonical model key with multiple `mlx_safetensors` artifacts must enforce
     a minimum effective precision floor of at least `4.0` bits (and at least the
     primary artifact's effective precision unless an explicit per-model floor
     `>= 4.0` is configured in `catalog/autotune/mlx-admission-gate.json`).
   - Sub-floor checkpoints (e.g., 2-bit/3-bit targeting a 4-bit canonical key) are
     rejected with clear reasons and must use a separate canonical model key with
     distinct buyer pricing.

2. Automated MLX admission quality gate:
   - Before signing any non-primary `mlx_safetensors` artifact into
     `autotune-artifacts.json`, a passing quality-gate record bound to the exact
     `(artifact_hash, hash_algorithm, quantization, effective_bits,
     reference_artifact_id, reference_artifact_hash)` must exist in
     `catalog/autotune/mlx-admission-gate.json`.
   - The record must satisfy deterministic perplexity delta, KL-divergence vs
     reference, and tool-calling / JSON-schema conformance thresholds.

CLI subcommands:
  parse-quant  Parse one MLX quantization string into family and effective bits
  check        Validate the committed gate file against an artifact catalog
  evaluate     Evaluate candidate metrics & conformance samples into a gate verdict
"""
from __future__ import annotations

import argparse
import dataclasses
import datetime as _dt
import json
import math
import pathlib
import re
import sys
from typing import Any

ROOT = pathlib.Path(__file__).resolve().parents[1]
GATE_PATH = ROOT / "catalog" / "autotune" / "mlx-admission-gate.json"
ARTIFACT_SOURCE_PATH = ROOT / "catalog" / "autotune" / "autotune-artifacts-source.json"
SCHEMA_VERSION = "macprovider.mlx-admission-gate.v1"

DEFAULT_MIN_EFFECTIVE_BITS = 4.0
MIN_MULTI_VARIANT_FLOOR_BITS = 4.0
MAX_EFFECTIVE_BITS = 16.0
DEFAULT_MAX_PERPLEXITY_DELTA_PCT = 2.5
MAX_ALLOWED_PERPLEXITY_DELTA_PCT = 50.0
DEFAULT_MAX_KL_DIVERGENCE = 0.05
MAX_ALLOWED_KL_DIVERGENCE = 1.0
PERPLEXITY_DELTA_TOLERANCE_PCT = 0.01

MLX_RUNTIME_FORMAT = "mlx_safetensors"
MLX_HASH_ALGORITHM = "macprovider.snapshot-manifest.v1"

ALLOWED_QUANT_FAMILIES = frozenset({
    "bit",
    "affine",
    "mxfp4",
    "mxfp8",
    "nvfp4",
    "fp4",
    "fp8",
    "fp16",
    "bf16",
    "q",
    "oq",
})

_HEX64 = re.compile(r"^[0-9a-f]{64}$")
_MODEL_KEY = re.compile(r"^[a-z0-9][a-z0-9._/-]{0,127}$")
_ARTIFACT_ID = re.compile(r"^[a-z0-9][a-z0-9-]{0,63}$")
_RFC3339_TS = re.compile(r"^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:Z|[+-]\d{2}:\d{2})$")

_VALID_CHARS = re.compile(r"^[a-z0-9._-]+$")
_EXACT_FORMATS: dict[str, tuple[str, float]] = {
    "bf16": ("bf16", 16.0),
    "fp16": ("fp16", 16.0),
    "f16": ("fp16", 16.0),
    "fp8": ("fp8", 8.0),
    "f8": ("fp8", 8.0),
    "e4m3": ("fp8", 8.0),
    "e5m2": ("fp8", 8.0),
    "mxfp8": ("mxfp8", 8.0),
    "mxfp4": ("mxfp4", 4.0),
    "nvfp4": ("nvfp4", 4.0),
    "fp4": ("fp4", 4.0),
    "mxfp4-q8": ("mxfp4", 4.0),
}
_INT_BIT_RE = re.compile(r"^([1-9]|1[0-6])bit$")
_DEC_BIT_RE = re.compile(r"^([1-9]\.[0-9]{1,2})bit$")
_Q_FORMAT_RE = re.compile(r"^q([1-9]|1[0-6])(?:_[a-z0-9]+)?$")
_AFFINE_RE = re.compile(r"^affine-?([1-9]|1[0-6])(?:bit)?(?:-g(32|64|128|256))?$")
_MXFP4_EXPERTS_RE = re.compile(r"^mxfp4-experts-mxfp8-attention(?:-g(32|64|128|256))?$")
_OQ_RE = re.compile(r"^oq([1-9]|1[0-6])e-([a-z0-9-]+)$")

_OQ_STATIC_TOKENS: dict[str, float | None] = {
    "mixed": None,
    "experts": None,
    "attention": None,
    "g32": None,
    "g64": None,
    "g128": None,
    "g256": None,
    "nvfp4": 4.0,
    "mxfp4": 4.0,
    "fp4": 4.0,
    "mxfp8": 8.0,
    "fp8": 8.0,
    "bf16": 16.0,
    "fp16": 16.0,
}
_OQ_AFFINE_TOKEN_RE = re.compile(r"^affine([1-9]|1[0-6])$")
_OQ_BIT_TOKEN_RE = re.compile(r"^([1-9]|1[0-6])(?:bit)?$")


class MLXAdmissionGateError(Exception):
    """Raised when an MLX quantization floor or quality-gate check fails."""


@dataclasses.dataclass(frozen=True)
class ParsedQuantization:
    raw: str
    normalized: str
    family: str
    effective_bits: float


def _finite_number(value: object) -> bool:
    return isinstance(value, (int, float)) and not isinstance(value, bool) and math.isfinite(value)


def _exact_keys(obj: dict[str, Any], allowed: set[str], required: set[str], label: str) -> None:
    keys = set(obj.keys())
    missing = sorted(required - keys)
    extra = sorted(keys - allowed)
    if missing:
        raise MLXAdmissionGateError(f"{label}: missing required field(s): {', '.join(missing)}")
    if extra:
        raise MLXAdmissionGateError(f"{label}: unexpected field(s): {', '.join(extra)}")


def _parse_rfc3339(value: object, label: str) -> _dt.datetime:
    if not isinstance(value, str) or not _RFC3339_TS.fullmatch(value):
        raise MLXAdmissionGateError(
            f"{label}: must be an RFC3339 timestamp at seconds precision with an explicit timezone"
        )
    try:
        return _dt.datetime.fromisoformat(value.replace("Z", "+00:00"))
    except ValueError as exc:
        raise MLXAdmissionGateError(f"{label}: invalid timestamp {value!r}: {exc}") from exc


def parse_mlx_quantization(quantization: object, label: str = "quantization") -> ParsedQuantization:
    """Parse an MLX quantization descriptor into its canonical family and effective bit-width.

    Fails closed on empty, whitespace-padded, unknown, or internally inconsistent
    descriptors so malformed metadata cannot bypass precision-floor enforcement.
    """
    if not isinstance(quantization, str) or not quantization:
        raise MLXAdmissionGateError(f"{label}: quantization must be a non-empty string")
    if quantization != quantization.strip():
        raise MLXAdmissionGateError(f"{label}: quantization {quantization!r} must not have leading or trailing whitespace")
    normalized = quantization.lower()
    if not _VALID_CHARS.fullmatch(normalized):
        raise MLXAdmissionGateError(
            f"{label}: malformed MLX quantization {quantization!r} (must match ^[A-Za-z0-9._-]+$)"
        )

    if normalized in _EXACT_FORMATS:
        family, bits = _EXACT_FORMATS[normalized]
        return ParsedQuantization(quantization, normalized, family, bits)

    m = _INT_BIT_RE.fullmatch(normalized)
    if m:
        return ParsedQuantization(quantization, normalized, "bit", float(int(m.group(1))))

    m = _DEC_BIT_RE.fullmatch(normalized)
    if m:
        bits = float(m.group(1))
        if not (1.0 <= bits <= MAX_EFFECTIVE_BITS):
            raise MLXAdmissionGateError(
                f"{label}: MLX quantization {quantization!r} effective bits {bits} outside [1, {MAX_EFFECTIVE_BITS}]"
            )
        return ParsedQuantization(quantization, normalized, "bit", bits)

    m = _Q_FORMAT_RE.fullmatch(normalized)
    if m:
        return ParsedQuantization(quantization, normalized, "q", float(int(m.group(1))))

    m = _AFFINE_RE.fullmatch(normalized)
    if m:
        return ParsedQuantization(quantization, normalized, "affine", float(int(m.group(1))))

    if _MXFP4_EXPERTS_RE.fullmatch(normalized):
        return ParsedQuantization(quantization, normalized, "mxfp4", 4.0)

    m = _OQ_RE.fullmatch(normalized)
    if m:
        declared_bits = float(int(m.group(1)))
        tokens = m.group(2).split("-")
        if not tokens or any(not tok for tok in tokens):
            raise MLXAdmissionGateError(f"{label}: malformed OQ MLX quantization {quantization!r}")
        min_component_bits = declared_bits
        for tok in tokens:
            if tok in _OQ_STATIC_TOKENS:
                tok_bits = _OQ_STATIC_TOKENS[tok]
                if tok_bits is not None:
                    min_component_bits = min(min_component_bits, tok_bits)
                continue
            am = _OQ_AFFINE_TOKEN_RE.fullmatch(tok)
            if am:
                min_component_bits = min(min_component_bits, float(int(am.group(1))))
                continue
            bm = _OQ_BIT_TOKEN_RE.fullmatch(tok)
            if bm:
                min_component_bits = min(min_component_bits, float(int(bm.group(1))))
                continue
            raise MLXAdmissionGateError(
                f"{label}: unrecognized token {tok!r} in OQ MLX quantization {quantization!r}"
            )
        if min_component_bits < declared_bits:
            raise MLXAdmissionGateError(
                f"{label}: OQ MLX quantization {quantization!r} declares {declared_bits:g}-bit "
                f"but includes a lower {min_component_bits:g}-bit component"
            )
        return ParsedQuantization(quantization, normalized, "oq", declared_bits)

    raise MLXAdmissionGateError(
        f"{label}: unsupported or malformed MLX quantization {quantization!r}; "
        "expected an approved MLX quantization descriptor (e.g. 4bit, 8bit, mxfp4, fp8, bf16, affine-4bit-g64, oq4e-...)"
    )


def validate_mlx_precision_floors(
    models: dict[str, Any],
    label: str = "autotune-artifacts",
    *,
    model_floors: dict[str, dict[str, Any]] | None = None,
    default_min_bits: float = DEFAULT_MIN_EFFECTIVE_BITS,
) -> dict[str, dict[str, ParsedQuantization]]:
    """Enforce deterministic MLX quantization grammar and per-model precision floors.

    Returns `{model_key: {artifact_id: ParsedQuantization}}` for all `mlx_safetensors`
    artifacts. Raises `MLXAdmissionGateError` on the first violation.
    """
    if not _finite_number(default_min_bits) or default_min_bits < MIN_MULTI_VARIANT_FLOOR_BITS or default_min_bits > MAX_EFFECTIVE_BITS:
        raise MLXAdmissionGateError(
            f"{label}: default_min_bits must be in [{MIN_MULTI_VARIANT_FLOOR_BITS}, {MAX_EFFECTIVE_BITS}]"
        )
    floors = model_floors or {}
    parsed_by_model: dict[str, dict[str, ParsedQuantization]] = {}

    for model_key in sorted(models):
        model_entry = models[model_key]
        artifacts = model_entry["artifacts"]
        primary_id = model_entry["primary_artifact_id"]
        mlx_parsed: dict[str, ParsedQuantization] = {}

        for artifact_id in sorted(artifacts):
            artifact = artifacts[artifact_id]
            if artifact.get("runtime_format") != MLX_RUNTIME_FORMAT:
                continue
            art_label = f"{label} model {model_key} artifact {artifact_id}"
            mlx_parsed[artifact_id] = parse_mlx_quantization(artifact.get("quantization"), art_label)

        parsed_by_model[model_key] = mlx_parsed
        if not mlx_parsed:
            continue

        floor_cfg = floors.get(model_key)
        explicit_floor: float | None = None
        allowed_families: set[str] | None = None
        if floor_cfg is not None:
            explicit_floor = float(floor_cfg["min_effective_bits"])
            if "allowed_quantization_families" in floor_cfg:
                allowed_families = set(floor_cfg["allowed_quantization_families"])

        if len(mlx_parsed) > 1:
            primary_parsed = mlx_parsed.get(primary_id)
            if primary_parsed is None:
                raise MLXAdmissionGateError(
                    f"{label} model {model_key}: primary_artifact_id {primary_id!r} is not an mlx_safetensors artifact"
                )
            if explicit_floor is not None:
                if explicit_floor < MIN_MULTI_VARIANT_FLOOR_BITS:
                    raise MLXAdmissionGateError(
                        f"{label} model {model_key}: multi-variant MLX precision floor "
                        f"{explicit_floor:g}-bit is below the {MIN_MULTI_VARIANT_FLOOR_BITS:g}-bit minimum; "
                        "lower-precision checkpoints must use a separate canonical model key with distinct buyer pricing"
                    )
                if explicit_floor < primary_parsed.effective_bits:
                    raise MLXAdmissionGateError(
                        f"{label} model {model_key}: configured multi-variant precision floor "
                        f"{explicit_floor:g}-bit cannot be lower than primary artifact {primary_id!r} "
                        f"({primary_parsed.effective_bits:g}-bit)"
                    )
                effective_floor = max(float(default_min_bits), primary_parsed.effective_bits, explicit_floor)
            else:
                effective_floor = max(float(default_min_bits), primary_parsed.effective_bits)

            for artifact_id in sorted(mlx_parsed):
                pq = mlx_parsed[artifact_id]
                if pq.effective_bits < effective_floor:
                    raise MLXAdmissionGateError(
                        f"{label} model {model_key} artifact {artifact_id}: MLX quantization {pq.raw!r} "
                        f"(effective {pq.effective_bits:g}-bit) is below the precision floor "
                        f"({effective_floor:g}-bit) for canonical model key {model_key!r}; "
                        "lower-precision checkpoints must use a separate canonical model key with distinct buyer pricing"
                    )
                if allowed_families is not None and pq.family not in allowed_families:
                    raise MLXAdmissionGateError(
                        f"{label} model {model_key} artifact {artifact_id}: MLX quantization family {pq.family!r} "
                        f"({pq.raw!r}) is not in allowed_quantization_families {sorted(allowed_families)}"
                    )
        elif floor_cfg is not None:
            # Explicit per-model floor applies even to single-variant models.
            for artifact_id in sorted(mlx_parsed):
                pq = mlx_parsed[artifact_id]
                if explicit_floor is not None and pq.effective_bits < explicit_floor:
                    raise MLXAdmissionGateError(
                        f"{label} model {model_key} artifact {artifact_id}: MLX quantization {pq.raw!r} "
                        f"(effective {pq.effective_bits:g}-bit) is below the configured precision floor "
                        f"({explicit_floor:g}-bit) for canonical model key {model_key!r}"
                    )
                if allowed_families is not None and pq.family not in allowed_families:
                    raise MLXAdmissionGateError(
                        f"{label} model {model_key} artifact {artifact_id}: MLX quantization family {pq.family!r} "
                        f"({pq.raw!r}) is not in allowed_quantization_families {sorted(allowed_families)}"
                    )

    return parsed_by_model


def _validate_policy_block(policy: object, label: str, *, is_default: bool) -> None:
    if not isinstance(policy, dict):
        raise MLXAdmissionGateError(f"{label}: must be an object")
    if is_default:
        allowed = {
            "min_effective_bits",
            "max_perplexity_delta_pct",
            "max_kl_divergence",
            "require_tool_conformance",
            "require_json_conformance",
        }
        _exact_keys(policy, allowed, allowed, label)
        min_bits = policy["min_effective_bits"]
        if not _finite_number(min_bits) or not (MIN_MULTI_VARIANT_FLOOR_BITS <= min_bits <= MAX_EFFECTIVE_BITS):
            raise MLXAdmissionGateError(
                f"{label}.min_effective_bits: must be a number in [{MIN_MULTI_VARIANT_FLOOR_BITS}, {MAX_EFFECTIVE_BITS}]"
            )
        if not isinstance(policy["require_tool_conformance"], bool) or not policy["require_tool_conformance"]:
            raise MLXAdmissionGateError(f"{label}.require_tool_conformance: must be true")
        if not isinstance(policy["require_json_conformance"], bool) or not policy["require_json_conformance"]:
            raise MLXAdmissionGateError(f"{label}.require_json_conformance: must be true")
    else:
        allowed = {
            "min_effective_bits",
            "allowed_quantization_families",
            "max_perplexity_delta_pct",
            "max_kl_divergence",
            "require_tool_conformance",
            "require_json_conformance",
            "notes",
        }
        _exact_keys(policy, allowed, {"min_effective_bits"}, label)
        min_bits = policy["min_effective_bits"]
        if not _finite_number(min_bits) or not (1.0 <= min_bits <= MAX_EFFECTIVE_BITS):
            raise MLXAdmissionGateError(
                f"{label}.min_effective_bits: must be a number in [1, {MAX_EFFECTIVE_BITS}]"
            )
        if "allowed_quantization_families" in policy:
            fams = policy["allowed_quantization_families"]
            if not isinstance(fams, list) or not fams or not all(isinstance(f, str) for f in fams):
                raise MLXAdmissionGateError(
                    f"{label}.allowed_quantization_families: must be a non-empty array of strings"
                )
            if len(set(fams)) != len(fams):
                raise MLXAdmissionGateError(f"{label}.allowed_quantization_families: duplicate family")
            unknown = sorted(set(fams) - ALLOWED_QUANT_FAMILIES)
            if unknown:
                raise MLXAdmissionGateError(
                    f"{label}.allowed_quantization_families: unknown family {unknown} "
                    f"(permitted: {sorted(ALLOWED_QUANT_FAMILIES)})"
                )
        if "require_tool_conformance" in policy and not isinstance(policy["require_tool_conformance"], bool):
            raise MLXAdmissionGateError(f"{label}.require_tool_conformance: must be a boolean")
        if "require_json_conformance" in policy and not isinstance(policy["require_json_conformance"], bool):
            raise MLXAdmissionGateError(f"{label}.require_json_conformance: must be a boolean")
        if "notes" in policy and (not isinstance(policy["notes"], str) or not policy["notes"].strip()):
            raise MLXAdmissionGateError(f"{label}.notes: must be a non-empty string")

    if "max_perplexity_delta_pct" in policy:
        val = policy["max_perplexity_delta_pct"]
        if not _finite_number(val) or not (0.0 <= val <= MAX_ALLOWED_PERPLEXITY_DELTA_PCT):
            raise MLXAdmissionGateError(
                f"{label}.max_perplexity_delta_pct: must be a number in [0, {MAX_ALLOWED_PERPLEXITY_DELTA_PCT}]"
            )
    if "max_kl_divergence" in policy:
        val = policy["max_kl_divergence"]
        if not _finite_number(val) or not (0.0 <= val <= MAX_ALLOWED_KL_DIVERGENCE):
            raise MLXAdmissionGateError(
                f"{label}.max_kl_divergence: must be a number in [0, {MAX_ALLOWED_KL_DIVERGENCE}]"
            )


def _validate_quality_record(record: object, label: str) -> None:
    if not isinstance(record, dict):
        raise MLXAdmissionGateError(f"{label}: record must be an object")
    required = {
        "artifact_hash",
        "hash_algorithm",
        "quantization",
        "effective_bits",
        "reference_artifact_id",
        "reference_artifact_hash",
        "evaluated_at",
        "eval_dataset_id",
        "eval_sample_count",
        "metrics",
        "conformance",
        "verdict",
    }
    _exact_keys(record, required | {"notes"}, required, label)

    if not isinstance(record["artifact_hash"], str) or not _HEX64.fullmatch(record["artifact_hash"]):
        raise MLXAdmissionGateError(f"{label}.artifact_hash: must be lowercase 64-hex")
    if record["hash_algorithm"] != MLX_HASH_ALGORITHM:
        raise MLXAdmissionGateError(f"{label}.hash_algorithm: must be {MLX_HASH_ALGORITHM!r}")
    parsed = parse_mlx_quantization(record["quantization"], f"{label}.quantization")
    eff = record["effective_bits"]
    if not _finite_number(eff) or abs(float(eff) - parsed.effective_bits) > 1e-9:
        raise MLXAdmissionGateError(
            f"{label}.effective_bits: {eff!r} does not match parsed quantization {parsed.raw!r} ({parsed.effective_bits:g})"
        )
    if not isinstance(record["reference_artifact_id"], str) or not _ARTIFACT_ID.fullmatch(record["reference_artifact_id"]):
        raise MLXAdmissionGateError(f"{label}.reference_artifact_id: invalid artifact_id")
    if not isinstance(record["reference_artifact_hash"], str) or not _HEX64.fullmatch(record["reference_artifact_hash"]):
        raise MLXAdmissionGateError(f"{label}.reference_artifact_hash: must be lowercase 64-hex")
    if record["artifact_hash"] == record["reference_artifact_hash"]:
        raise MLXAdmissionGateError(f"{label}: artifact_hash must differ from reference_artifact_hash")
    _parse_rfc3339(record["evaluated_at"], f"{label}.evaluated_at")
    if not isinstance(record["eval_dataset_id"], str) or not record["eval_dataset_id"].strip():
        raise MLXAdmissionGateError(f"{label}.eval_dataset_id: must be a non-empty string")
    samples = record["eval_sample_count"]
    if not isinstance(samples, int) or isinstance(samples, bool) or samples < 1:
        raise MLXAdmissionGateError(f"{label}.eval_sample_count: must be an integer >= 1")

    metrics = record["metrics"]
    if not isinstance(metrics, dict):
        raise MLXAdmissionGateError(f"{label}.metrics: must be an object")
    metric_keys = {"reference_perplexity", "candidate_perplexity", "perplexity_delta_pct", "kl_divergence"}
    _exact_keys(metrics, metric_keys, metric_keys, f"{label}.metrics")
    ref_ppl = metrics["reference_perplexity"]
    cand_ppl = metrics["candidate_perplexity"]
    delta_pct = metrics["perplexity_delta_pct"]
    kl_div = metrics["kl_divergence"]
    if not _finite_number(ref_ppl) or ref_ppl <= 0:
        raise MLXAdmissionGateError(f"{label}.metrics.reference_perplexity: must be a finite number > 0")
    if not _finite_number(cand_ppl) or cand_ppl <= 0:
        raise MLXAdmissionGateError(f"{label}.metrics.candidate_perplexity: must be a finite number > 0")
    if not _finite_number(delta_pct):
        raise MLXAdmissionGateError(f"{label}.metrics.perplexity_delta_pct: must be a finite number")
    expected_delta = ((float(cand_ppl) - float(ref_ppl)) / float(ref_ppl)) * 100.0
    if abs(float(delta_pct) - expected_delta) > PERPLEXITY_DELTA_TOLERANCE_PCT:
        raise MLXAdmissionGateError(
            f"{label}.metrics.perplexity_delta_pct: recorded {delta_pct} disagrees with "
            f"recomputed {expected_delta:.4f} from reference_perplexity={ref_ppl} and candidate_perplexity={cand_ppl}"
        )
    if not _finite_number(kl_div) or kl_div < 0:
        raise MLXAdmissionGateError(f"{label}.metrics.kl_divergence: must be a finite number >= 0")

    conf = record["conformance"]
    if not isinstance(conf, dict):
        raise MLXAdmissionGateError(f"{label}.conformance: must be an object")
    conf_keys = {
        "tool_call_pass_rate",
        "tool_call_samples",
        "tool_call_passed",
        "json_schema_pass_rate",
        "json_schema_samples",
        "json_schema_passed",
    }
    _exact_keys(conf, conf_keys, conf_keys, f"{label}.conformance")
    for prefix in ("tool_call", "json_schema"):
        rate = conf[f"{prefix}_pass_rate"]
        cnt = conf[f"{prefix}_samples"]
        passed = conf[f"{prefix}_passed"]
        if not _finite_number(rate) or not (0.0 <= rate <= 1.0):
            raise MLXAdmissionGateError(f"{label}.conformance.{prefix}_pass_rate: must be in [0, 1]")
        if not isinstance(cnt, int) or isinstance(cnt, bool) or cnt < 1:
            raise MLXAdmissionGateError(f"{label}.conformance.{prefix}_samples: must be an integer >= 1")
        if not isinstance(passed, bool):
            raise MLXAdmissionGateError(f"{label}.conformance.{prefix}_passed: must be a boolean")
        if passed and rate < 1.0:
            raise MLXAdmissionGateError(
                f"{label}.conformance.{prefix}_passed: cannot be true when {prefix}_pass_rate={rate} < 1.0"
            )
        if not passed and rate == 1.0:
            raise MLXAdmissionGateError(
                f"{label}.conformance.{prefix}_passed: false disagrees with {prefix}_pass_rate=1.0"
            )

    if record["verdict"] not in ("pass", "fail"):
        raise MLXAdmissionGateError(f"{label}.verdict: must be 'pass' or 'fail'")
    if "notes" in record and not isinstance(record["notes"], str):
        raise MLXAdmissionGateError(f"{label}.notes: must be a string")


def validate_quality_gate_document(raw_or_obj: bytes | dict[str, Any], label: str = "mlx-admission-gate") -> dict[str, Any]:
    """Validate a `macprovider.mlx-admission-gate.v1` document (closed schema)."""
    if isinstance(raw_or_obj, (bytes, bytearray)):
        try:
            def reject_dups(pairs: list[tuple[str, Any]]) -> dict[str, Any]:
                out: dict[str, Any] = {}
                for k, v in pairs:
                    if k in out:
                        raise MLXAdmissionGateError(f"{label}: duplicate JSON key {k!r}")
                    out[k] = v
                return out

            def reject_const(tok: str) -> None:
                raise MLXAdmissionGateError(f"{label}: non-finite JSON constant {tok!r}")

            obj = json.loads(raw_or_obj.decode("utf-8"), object_pairs_hook=reject_dups, parse_constant=reject_const)
        except MLXAdmissionGateError:
            raise
        except Exception as exc:
            raise MLXAdmissionGateError(f"{label}: invalid JSON: {exc}") from exc
    else:
        obj = raw_or_obj

    if not isinstance(obj, dict):
        raise MLXAdmissionGateError(f"{label}: top-level value must be a JSON object")
    top = {"schema_version", "default_policy", "model_floors", "records"}
    _exact_keys(obj, top, top, label)
    if obj["schema_version"] != SCHEMA_VERSION:
        raise MLXAdmissionGateError(f"{label}: schema_version must be {SCHEMA_VERSION!r}")

    _validate_policy_block(obj["default_policy"], f"{label}.default_policy", is_default=True)

    model_floors = obj["model_floors"]
    if not isinstance(model_floors, dict):
        raise MLXAdmissionGateError(f"{label}.model_floors: must be an object")
    for model_key, floor_cfg in sorted(model_floors.items()):
        if not isinstance(model_key, str) or not _MODEL_KEY.fullmatch(model_key) or "//" in model_key:
            raise MLXAdmissionGateError(f"{label}.model_floors: invalid model key {model_key!r}")
        _validate_policy_block(floor_cfg, f"{label}.model_floors[{model_key!r}]", is_default=False)

    records = obj["records"]
    if not isinstance(records, dict):
        raise MLXAdmissionGateError(f"{label}.records: must be an object")
    for model_key, model_records in sorted(records.items()):
        if not isinstance(model_key, str) or not _MODEL_KEY.fullmatch(model_key) or "//" in model_key:
            raise MLXAdmissionGateError(f"{label}.records: invalid model key {model_key!r}")
        if not isinstance(model_records, dict):
            raise MLXAdmissionGateError(f"{label}.records[{model_key!r}]: must be an object")
        for artifact_id, record in sorted(model_records.items()):
            if not isinstance(artifact_id, str) or not _ARTIFACT_ID.fullmatch(artifact_id):
                raise MLXAdmissionGateError(f"{label}.records[{model_key!r}]: invalid artifact_id {artifact_id!r}")
            _validate_quality_record(record, f"{label}.records[{model_key!r}][{artifact_id!r}]")

    return obj


def _effective_thresholds(gate_doc: dict[str, Any], model_key: str) -> dict[str, Any]:
    default_policy = gate_doc["default_policy"]
    floor_cfg = gate_doc["model_floors"].get(model_key, {})
    return {
        "max_perplexity_delta_pct": float(
            floor_cfg.get("max_perplexity_delta_pct", default_policy["max_perplexity_delta_pct"])
        ),
        "max_kl_divergence": float(
            floor_cfg.get("max_kl_divergence", default_policy["max_kl_divergence"])
        ),
        "require_tool_conformance": bool(
            floor_cfg.get("require_tool_conformance", default_policy["require_tool_conformance"])
        ),
        "require_json_conformance": bool(
            floor_cfg.get("require_json_conformance", default_policy["require_json_conformance"])
        ),
    }


def require_mlx_admission_quality_gate(
    models: dict[str, Any],
    gate_doc: dict[str, Any],
    label: str = "autotune-artifacts",
) -> None:
    """Enforce both precision floors and automated quality-gate records for all models.

    Every non-primary, non-blocked `mlx_safetensors` artifact in a multi-variant
    canonical model must have a passing quality-gate record bound to its exact
    hash, quantization, and primary reference artifact.
    """
    validated_gate = validate_quality_gate_document(gate_doc, f"{label} mlx-admission-gate")
    parsed_by_model = validate_mlx_precision_floors(
        models,
        label,
        model_floors=validated_gate["model_floors"],
        default_min_bits=float(validated_gate["default_policy"]["min_effective_bits"]),
    )

    records_by_model = validated_gate["records"]
    for model_key in sorted(models):
        model_entry = models[model_key]
        artifacts = model_entry["artifacts"]
        primary_id = model_entry["primary_artifact_id"]
        primary_artifact = artifacts[primary_id]
        mlx_parsed = parsed_by_model.get(model_key, {})
        if len(mlx_parsed) <= 1:
            continue

        thresholds = _effective_thresholds(validated_gate, model_key)
        model_records = records_by_model.get(model_key, {})

        for artifact_id in sorted(mlx_parsed):
            if artifact_id == primary_id:
                continue
            artifact = artifacts[artifact_id]
            if artifact.get("verification_status") == "blocked":
                continue
            pq = mlx_parsed[artifact_id]
            art_label = f"{label} model {model_key} artifact {artifact_id}"

            record = model_records.get(artifact_id)
            if record is None:
                raise MLXAdmissionGateError(
                    f"{art_label}: missing MLX admission quality-gate record in mlx-admission-gate.json; "
                    "run scripts/mlx_admission_gate.py evaluate before signing a multi-variant MLX artifact"
                )
            if record["artifact_hash"] != artifact["hash"]:
                raise MLXAdmissionGateError(
                    f"{art_label}: quality-gate record artifact_hash {record['artifact_hash']!r} "
                    f"does not match artifact hash {artifact['hash']!r}"
                )
            if record["hash_algorithm"] != artifact["hash_algorithm"]:
                raise MLXAdmissionGateError(
                    f"{art_label}: quality-gate record hash_algorithm {record['hash_algorithm']!r} "
                    f"does not match artifact hash_algorithm {artifact['hash_algorithm']!r}"
                )
            if record["quantization"] != artifact["quantization"]:
                raise MLXAdmissionGateError(
                    f"{art_label}: quality-gate record quantization {record['quantization']!r} "
                    f"does not match artifact quantization {artifact['quantization']!r}"
                )
            if abs(float(record["effective_bits"]) - pq.effective_bits) > 1e-9:
                raise MLXAdmissionGateError(
                    f"{art_label}: quality-gate record effective_bits {record['effective_bits']!r} "
                    f"does not match parsed {pq.effective_bits:g}"
                )
            if record["reference_artifact_id"] != primary_id:
                raise MLXAdmissionGateError(
                    f"{art_label}: quality-gate record reference_artifact_id {record['reference_artifact_id']!r} "
                    f"does not match primary_artifact_id {primary_id!r}"
                )
            if record["reference_artifact_hash"] != primary_artifact["hash"]:
                raise MLXAdmissionGateError(
                    f"{art_label}: quality-gate record reference_artifact_hash {record['reference_artifact_hash']!r} "
                    f"does not match primary artifact hash {primary_artifact['hash']!r}"
                )

            metrics = record["metrics"]
            recomputed_delta = (
                (float(metrics["candidate_perplexity"]) - float(metrics["reference_perplexity"]))
                / float(metrics["reference_perplexity"])
            ) * 100.0
            if recomputed_delta > thresholds["max_perplexity_delta_pct"]:
                raise MLXAdmissionGateError(
                    f"{art_label}: quality-gate perplexity_delta_pct {recomputed_delta:.4f}% "
                    f"exceeds maximum allowed {thresholds['max_perplexity_delta_pct']:g}%"
                )
            if float(metrics["kl_divergence"]) > thresholds["max_kl_divergence"]:
                raise MLXAdmissionGateError(
                    f"{art_label}: quality-gate kl_divergence {metrics['kl_divergence']} "
                    f"exceeds maximum allowed {thresholds['max_kl_divergence']:g}"
                )

            conf = record["conformance"]
            if thresholds["require_tool_conformance"] and (
                not conf["tool_call_passed"] or float(conf["tool_call_pass_rate"]) < 1.0
            ):
                raise MLXAdmissionGateError(
                    f"{art_label}: quality-gate tool-calling conformance failed "
                    f"(pass_rate={conf['tool_call_pass_rate']}, passed={conf['tool_call_passed']})"
                )
            if thresholds["require_json_conformance"] and (
                not conf["json_schema_passed"] or float(conf["json_schema_pass_rate"]) < 1.0
            ):
                raise MLXAdmissionGateError(
                    f"{art_label}: quality-gate JSON-schema conformance failed "
                    f"(pass_rate={conf['json_schema_pass_rate']}, passed={conf['json_schema_passed']})"
                )
            if record["verdict"] != "pass":
                raise MLXAdmissionGateError(
                    f"{art_label}: quality-gate verdict is {record['verdict']!r}, expected 'pass'"
                )


def evaluate_variant_quality(
    *,
    model_key: str,
    artifact_id: str,
    artifact_hash: str,
    quantization: str,
    reference_artifact_id: str,
    reference_artifact_hash: str,
    reference_quantization: str,
    reference_perplexity: float,
    candidate_perplexity: float,
    kl_divergence: float,
    tool_call_results: list[bool],
    json_schema_results: list[bool],
    eval_dataset_id: str,
    eval_sample_count: int,
    gate_doc: dict[str, Any],
    evaluated_at: str | None = None,
) -> tuple[dict[str, Any], list[str]]:
    """Deterministically evaluate a candidate MLX variant against precision floor & quality gate.

    Returns `(record, failures)`. When `failures` is empty, `record["verdict"] == "pass"`.
    """
    validated_gate = validate_quality_gate_document(gate_doc, "mlx-admission-gate")
    if not _MODEL_KEY.fullmatch(model_key) or "//" in model_key:
        raise MLXAdmissionGateError(f"invalid model_key {model_key!r}")
    if not _ARTIFACT_ID.fullmatch(artifact_id):
        raise MLXAdmissionGateError(f"invalid artifact_id {artifact_id!r}")
    if not _ARTIFACT_ID.fullmatch(reference_artifact_id):
        raise MLXAdmissionGateError(f"invalid reference_artifact_id {reference_artifact_id!r}")
    if not _HEX64.fullmatch(artifact_hash) or not _HEX64.fullmatch(reference_artifact_hash):
        raise MLXAdmissionGateError("artifact_hash and reference_artifact_hash must be lowercase 64-hex")
    if artifact_hash == reference_artifact_hash:
        raise MLXAdmissionGateError("artifact_hash must differ from reference_artifact_hash")
    if not _finite_number(reference_perplexity) or reference_perplexity <= 0:
        raise MLXAdmissionGateError("reference_perplexity must be a finite number > 0")
    if not _finite_number(candidate_perplexity) or candidate_perplexity <= 0:
        raise MLXAdmissionGateError("candidate_perplexity must be a finite number > 0")
    if not _finite_number(kl_divergence) or kl_divergence < 0:
        raise MLXAdmissionGateError("kl_divergence must be a finite number >= 0")
    if not tool_call_results or not all(isinstance(x, bool) for x in tool_call_results):
        raise MLXAdmissionGateError("tool_call_results must be a non-empty list of booleans")
    if not json_schema_results or not all(isinstance(x, bool) for x in json_schema_results):
        raise MLXAdmissionGateError("json_schema_results must be a non-empty list of booleans")
    if not isinstance(eval_dataset_id, str) or not eval_dataset_id.strip():
        raise MLXAdmissionGateError("eval_dataset_id must be a non-empty string")
    if not isinstance(eval_sample_count, int) or isinstance(eval_sample_count, bool) or eval_sample_count < 1:
        raise MLXAdmissionGateError("eval_sample_count must be an integer >= 1")

    cand_pq = parse_mlx_quantization(quantization, "candidate quantization")
    ref_pq = parse_mlx_quantization(reference_quantization, "reference quantization")
    thresholds = _effective_thresholds(validated_gate, model_key)

    failures: list[str] = []
    floor_cfg = validated_gate["model_floors"].get(model_key)
    base_floor = max(float(validated_gate["default_policy"]["min_effective_bits"]), ref_pq.effective_bits)
    if floor_cfg is not None:
        configured_floor = float(floor_cfg["min_effective_bits"])
        if configured_floor < MIN_MULTI_VARIANT_FLOOR_BITS:
            failures.append(
                f"configured multi-variant precision floor {configured_floor:g}-bit is below {MIN_MULTI_VARIANT_FLOOR_BITS:g}-bit minimum"
            )
        elif configured_floor < ref_pq.effective_bits:
            failures.append(
                f"configured multi-variant precision floor {configured_floor:g}-bit cannot be lower than reference {ref_pq.effective_bits:g}-bit"
            )
        floor_bits = max(base_floor, configured_floor)
        if "allowed_quantization_families" in floor_cfg and cand_pq.family not in set(floor_cfg["allowed_quantization_families"]):
            failures.append(
                f"quantization family {cand_pq.family!r} not in allowed_quantization_families"
            )
    else:
        floor_bits = base_floor

    if cand_pq.effective_bits < floor_bits:
        failures.append(
            f"effective precision {cand_pq.effective_bits:g}-bit ({cand_pq.raw!r}) is below floor {floor_bits:g}-bit"
        )

    delta_pct = round(((float(candidate_perplexity) - float(reference_perplexity)) / float(reference_perplexity)) * 100.0, 4)
    if delta_pct > thresholds["max_perplexity_delta_pct"]:
        failures.append(
            f"perplexity_delta_pct {delta_pct:.4f}% exceeds max {thresholds['max_perplexity_delta_pct']:g}%"
        )
    if float(kl_divergence) > thresholds["max_kl_divergence"]:
        failures.append(
            f"kl_divergence {kl_divergence} exceeds max {thresholds['max_kl_divergence']:g}"
        )

    tool_rate = round(sum(1 for x in tool_call_results if x) / len(tool_call_results), 4)
    tool_passed = all(tool_call_results)
    json_rate = round(sum(1 for x in json_schema_results if x) / len(json_schema_results), 4)
    json_passed = all(json_schema_results)

    if thresholds["require_tool_conformance"] and not tool_passed:
        failures.append(f"tool_call conformance failed (pass_rate={tool_rate})")
    if thresholds["require_json_conformance"] and not json_passed:
        failures.append(f"json_schema conformance failed (pass_rate={json_rate})")

    ts = evaluated_at or _dt.datetime.now(_dt.timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")
    _parse_rfc3339(ts, "evaluated_at")

    record: dict[str, Any] = {
        "artifact_hash": artifact_hash,
        "conformance": {
            "json_schema_pass_rate": json_rate,
            "json_schema_passed": json_passed,
            "json_schema_samples": len(json_schema_results),
            "tool_call_pass_rate": tool_rate,
            "tool_call_passed": tool_passed,
            "tool_call_samples": len(tool_call_results),
        },
        "effective_bits": cand_pq.effective_bits,
        "eval_dataset_id": eval_dataset_id,
        "eval_sample_count": eval_sample_count,
        "evaluated_at": ts,
        "hash_algorithm": MLX_HASH_ALGORITHM,
        "metrics": {
            "candidate_perplexity": float(candidate_perplexity),
            "kl_divergence": float(kl_divergence),
            "perplexity_delta_pct": delta_pct,
            "reference_perplexity": float(reference_perplexity),
        },
        "quantization": quantization,
        "reference_artifact_hash": reference_artifact_hash,
        "reference_artifact_id": reference_artifact_id,
        "verdict": "pass" if not failures else "fail",
    }
    return record, failures


def load_gate_document(path: pathlib.Path = GATE_PATH) -> dict[str, Any]:
    if not path.exists():
        raise MLXAdmissionGateError(f"MLX admission gate file not found: {path}")
    return validate_quality_gate_document(path.read_bytes(), str(path))


def _cmd_parse_quant(args: argparse.Namespace) -> int:
    try:
        parsed = parse_mlx_quantization(args.quantization)
    except MLXAdmissionGateError as exc:
        print(f"REJECT: {exc}", file=sys.stderr)
        return 1
    print(json.dumps({
        "effective_bits": parsed.effective_bits,
        "family": parsed.family,
        "normalized": parsed.normalized,
        "raw": parsed.raw,
    }, sort_keys=True))
    return 0


def _cmd_check(args: argparse.Namespace) -> int:
    gate_path = pathlib.Path(args.gate)
    artifacts_path = pathlib.Path(args.artifacts)
    try:
        gate_doc = load_gate_document(gate_path)
        artifacts_doc = json.loads(artifacts_path.read_bytes().decode("utf-8"))
        if not isinstance(artifacts_doc, dict) or not isinstance(artifacts_doc.get("models"), dict):
            raise MLXAdmissionGateError(f"{artifacts_path}: expected JSON object with 'models' map")
        require_mlx_admission_quality_gate(artifacts_doc["models"], gate_doc, str(artifacts_path))
    except MLXAdmissionGateError as exc:
        print(f"REJECT: {exc}", file=sys.stderr)
        return 1
    print(f"OK: {artifacts_path} passed MLX quantization floor and quality gate ({gate_path})")
    return 0


def _cmd_evaluate(args: argparse.Namespace) -> int:
    gate_path = pathlib.Path(args.gate)
    input_path = pathlib.Path(args.input)
    try:
        gate_doc = load_gate_document(gate_path)
        payload = json.loads(input_path.read_bytes().decode("utf-8"))
        if not isinstance(payload, dict):
            raise MLXAdmissionGateError(f"{input_path}: input must be a JSON object")
        record, failures = evaluate_variant_quality(
            model_key=payload["model_key"],
            artifact_id=payload["artifact_id"],
            artifact_hash=payload["artifact_hash"],
            quantization=payload["quantization"],
            reference_artifact_id=payload["reference_artifact_id"],
            reference_artifact_hash=payload["reference_artifact_hash"],
            reference_quantization=payload["reference_quantization"],
            reference_perplexity=payload["reference_perplexity"],
            candidate_perplexity=payload["candidate_perplexity"],
            kl_divergence=payload["kl_divergence"],
            tool_call_results=payload["tool_call_results"],
            json_schema_results=payload["json_schema_results"],
            eval_dataset_id=payload["eval_dataset_id"],
            eval_sample_count=payload["eval_sample_count"],
            gate_doc=gate_doc,
            evaluated_at=payload.get("evaluated_at"),
        )
    except (MLXAdmissionGateError, KeyError, json.JSONDecodeError) as exc:
        print(f"REJECT: {exc}", file=sys.stderr)
        return 1

    print(json.dumps({"failures": failures, "record": record}, indent=2, sort_keys=True))
    if failures:
        return 1
    if args.write:
        gate_doc["records"].setdefault(payload["model_key"], {})[payload["artifact_id"]] = record
        validate_quality_gate_document(gate_doc, str(gate_path))
        gate_path.write_text(json.dumps(gate_doc, indent=2, sort_keys=True) + "\n", encoding="utf-8")
    return 0


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description="MLX quantization precision floor and automated quality gate")
    sub = parser.add_subparsers(dest="cmd", required=True)

    p_parse = sub.add_parser("parse-quant", help="Parse an MLX quantization descriptor")
    p_parse.add_argument("quantization")
    p_parse.set_defaults(func=_cmd_parse_quant)

    p_check = sub.add_parser("check", help="Validate an artifact catalog against mlx-admission-gate.json")
    p_check.add_argument("--gate", default=str(GATE_PATH))
    p_check.add_argument("--artifacts", default=str(ARTIFACT_SOURCE_PATH))
    p_check.set_defaults(func=_cmd_check)

    p_eval = sub.add_parser("evaluate", help="Evaluate candidate MLX metrics/conformance from a JSON input")
    p_eval.add_argument("--gate", default=str(GATE_PATH))
    p_eval.add_argument("--input", required=True, help="JSON file with candidate evaluation inputs")
    p_eval.add_argument("--write", action="store_true", help="Write passing record into --gate")
    p_eval.set_defaults(func=_cmd_evaluate)

    args = parser.parse_args(argv)
    return int(args.func(args))


if __name__ == "__main__":
    raise SystemExit(main())
