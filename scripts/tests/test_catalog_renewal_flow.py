"""The freshness renewal flow, driven through the real catalog-release.py code.

`scripts/renew-autotune-static-feed.sh` restamps, generates, signs and verifies
a release. `RenewalFlowTest` runs that restamp -> generate -> sign -> generate
-> verify sequence against `HermeticRelease`, a temporary copy of the release
inputs with a throwaway Ed25519 keyring (OpenSSL), in both the CB-policy-bound
and the artifact-bound states. The only stubs are `verify_tier2_signature`
(Go-backed, orthogonal here) and `base_release_ledger`, whose git baseline
cannot be resolved from a temporary tree.

Carved from malibu-apple's scripts/tests/test_catalog_artifact_feed.py
(RenewalFlowTest, HermeticRelease and the module fixtures they use).
"""

from __future__ import annotations

import base64
import contextlib
import copy
import re
import importlib.util
import io
import json
import math
import pathlib
import shutil
import subprocess
import sys
import tempfile
import unittest
from datetime import datetime, timedelta, timezone
from decimal import Decimal, ROUND_HALF_UP
from unittest.mock import Mock, patch


ROOT = pathlib.Path(__file__).resolve().parents[2]
CATALOG = ROOT / "catalog" / "autotune"
COORDINATOR_YAML = ROOT / "coordinator" / "dist" / "coordinator.yaml"


def _load(name: str, relative: str):
    spec = importlib.util.spec_from_file_location(name, ROOT / relative)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


catalog_release = _load("catalog_release", "scripts/catalog-release.py")
buyer_ux = _load("buyer_ux_conformance_for_catalog", "scripts/buyer_ux_conformance.py")
_BUYER_UX_TMP = tempfile.TemporaryDirectory()
BUYER_UX_PASSING = pathlib.Path(_BUYER_UX_TMP.name) / "buyer-ux-conformance.json"


def write_buyer_ux_records(path: pathlib.Path, keys, failing=(), model=None) -> None:
    """SPEC-023 §16.11: a conformance record per key for the key's served
    model (the candidate row's model_id); `failing` checks fail."""
    records = {}
    for key in keys:
        checks = {name: {"status": "fail" if name in failing else "pass", "detail": "fixture"} for name in buyer_ux.ALL_CHECKS}
        served = model or (CANDIDATE_OBJ["rows"].get(key) or {}).get("model_id") or key
        records[key] = {"model": served, "gateway": "https://api.malibu.tech/v1", "checked_at": "2026-10-22T00:00:00Z",
                        "checks": checks, "capabilities": buyer_ux.capabilities_from_checks(checks)}
    path.write_text(json.dumps({"schema_version": buyer_ux.SCHEMA, "records": records}, indent=2, sort_keys=True))


def setUpModule():
    write_buyer_ux_records(BUYER_UX_PASSING, ["qwen3-8b"])
    global _BUYER_UX_SAVED
    _BUYER_UX_SAVED = catalog_release.BUYER_UX_CONFORMANCE_PATH
    catalog_release.BUYER_UX_CONFORMANCE_PATH = BUYER_UX_PASSING


def tearDownModule():
    catalog_release.BUYER_UX_CONFORMANCE_PATH = _BUYER_UX_SAVED
SCRIPTS = ROOT / "scripts"
if str(SCRIPTS) not in sys.path:
    sys.path.insert(0, str(SCRIPTS))
import openrouter_pricing_engine  # noqa: E402

CANDIDATE_BYTES = (CATALOG / "autotune-candidates.json").read_bytes()
DEMAND_BYTES = (CATALOG / "demand-rank.json").read_bytes()
RATE_CARD_BYTES = (CATALOG / "rate-card.json").read_bytes()
CB_POLICY_BYTES = (CATALOG / "continuous-batching-policy.json").read_bytes()
RATE_CARD_SOURCE_BYTES = (CATALOG / "rate-card-source.json").read_bytes()
ARTIFACT_SOURCE_BYTES = (CATALOG / "autotune-artifacts-source.json").read_bytes()
CANDIDATE_OBJ = catalog_release.validate_candidate(CANDIDATE_BYTES)
# Recommendable keys priced only through their declared rate class (no explicit
# source row). Every expansion of the committed candidate catalog must carry
# them, or the §3.3.1 rule 7 check fails on them instead of the case under test.
# #2189: MiniMax M3.1-Flash is recommendable at the class-120b-moe class rate.
CLASS_ONLY_RECOMMENDABLE = {"minimaxai/minimax-m3.1-flash": "class-120b-moe"}
NORMALIZE_CASES_PATH = ROOT / "scripts" / "tests" / "fixtures" / "normalize_model_key_cases.json"
ROUNDING_CASES_PATH = ROOT / "scripts" / "tests" / "fixtures" / "rate_global_rounding_cases.json"

# A fixture-only measured size used when a test needs uniform synthetic values.
FIXTURE_SIZE_BYTES = 4_900_000_000
GGUF_HASH = "b" * 64


def canonical(value: dict) -> bytes:
    return catalog_release.canonical_sorted_bytes(value)


def artifact_source() -> dict:
    """The committed operator source with fixture byte counts filled in."""
    source = json.loads(ARTIFACT_SOURCE_BYTES)
    for model in source["models"].values():
        for artifact in model["artifacts"].values():
            artifact["size_bytes"] = FIXTURE_SIZE_BYTES
    return source


def feed_from(source: dict) -> dict:
    """Materialise a published feed object without running the validators."""
    return {
        "candidate_catalog_sha256": catalog_release.sha256(CANDIDATE_BYTES),
        "generated_at": CANDIDATE_OBJ["generated_at"],
        "models": source["models"],
        "policy_version": CANDIDATE_OBJ["policy_version"],
        "release_id": CANDIDATE_OBJ["version"],
        "source": "operator_curated_autotune_artifact_catalog",
        "version": CANDIDATE_OBJ["version"],
    }


def gguf_artifact(hash_hex: str = GGUF_HASH) -> dict:
    return {
        "runtime_format": "gguf",
        "quantization": "Q4_K_M",
        "source_ref": {
            "kind": "ollama_library_tag",
            "library_tag": "qwen3:8b",
            "digest": "sha256:" + hash_hex,
        },
        "hash_algorithm": "macprovider.gguf-file.v1",
        "hash": hash_hex,
        "size_bytes": FIXTURE_SIZE_BYTES,
        "min_ram_gb": 12,
        "allowed_runtime_sources": ["ollama_loopback", "llamacpp_loopback"],
        "verification_status": "declared",
        "verified_at": None,
    }


def huggingface_gguf_artifact(file_path: str = "Test-Model-Q4_K_M.gguf") -> dict:
    artifact = gguf_artifact()
    artifact["source_ref"] = {
        "kind": "huggingface_revision",
        "repo_id": "bartowski/Test-Model-GGUF",
        "revision": "5ab33fa94d1d04e903623ae72c95d1696f09f9e8",
        "file_path": file_path,
    }
    artifact["allowed_runtime_sources"] = ["llamacpp_loopback"]
    return artifact


HISTORICAL_CB_POLICY_EXPIRES_AT = "2026-12-25T00:00:00Z"
# Rows a pricing release repriced after activation, at the rates the
# pre-activation release published. The rewind puts them back.
PRE_ACTIVATION_REPRICED_ROWS = {
    # published-2026-11-11-openrouter-reprice-v283 (OpenRouter median - 20%)
    "qwen3.5-27b": {"prompt_rate_per_mtok": 208000, "prompt_cache_hit_rate_per_mtok": 52000, "completion_rate_per_mtok": 1728000},
    "qwen3.5-35b-a3b": {"prompt_rate_per_mtok": 130000, "prompt_cache_hit_rate_per_mtok": 32500, "completion_rate_per_mtok": 1000000},
    "qwen3.6-35b-a3b": {"prompt_rate_per_mtok": 148800, "prompt_cache_hit_rate_per_mtok": 37200, "completion_rate_per_mtok": 800000},
    "qwen3.8-27b": {"prompt_rate_per_mtok": 192000, "prompt_cache_hit_rate_per_mtok": 48000, "completion_rate_per_mtok": 2000000},
    # published-2026-11-30-openrouter-reprice (OpenRouter median - 20%, mapped keys outside the cohort)
    "google-gemma-4-26b-a4b-it": {"prompt_rate_per_mtok": 60000, "prompt_cache_hit_rate_per_mtok": 15000, "completion_rate_per_mtok": 240000},
    "gemma-4-26b-a4b-it": {"prompt_rate_per_mtok": 60000, "prompt_cache_hit_rate_per_mtok": 15000, "completion_rate_per_mtok": 240000},
    "meta-llama/llama-3.1-8b-instruct": {"prompt_rate_per_mtok": 13500, "prompt_cache_hit_rate_per_mtok": 3375, "completion_rate_per_mtok": 27000},
    "openai/gpt-oss-120b": {"prompt_rate_per_mtok": 68000, "prompt_cache_hit_rate_per_mtok": 17000, "completion_rate_per_mtok": 136000},
    "openai/gpt-oss-20b": {"prompt_rate_per_mtok": 50000, "prompt_cache_hit_rate_per_mtok": 12500, "completion_rate_per_mtok": 100000},
    "qwen3-32b": {"prompt_rate_per_mtok": 110000, "prompt_cache_hit_rate_per_mtok": 27500, "completion_rate_per_mtok": 220000},
    "qwen3.6-27b": {"prompt_rate_per_mtok": 240000, "prompt_cache_hit_rate_per_mtok": 60000, "completion_rate_per_mtok": 2160000},
    # The rule 8 `default`.
    "default": {"prompt_rate_per_mtok": 500000, "prompt_cache_hit_rate_per_mtok": 125000, "completion_rate_per_mtok": 1000000},
}
# Demand rows a market-pegged release reweighted after activation (SPEC-023
# §3.3.2 rule 2 binds Score-A demand_weight to the proposal), at the weight and
# rank the pre-activation release published. Rows admitted later are dropped
# by the rewind before this applies.
PRE_ACTIVATION_REWEIGHTED_DEMAND_ROWS = {
    # published-2026-11-30-openrouter-reprice: cohort keys take the proposal
    # weight and rank; held and derived keys drop to rank null at
    # min(previous weight, lowest cohort weight).
    "deepseek/deepseek-v4-flash": {"demand_weight": 0.15, "rank": None},
    "deepseek/deepseek-v4-flash-abliterated": {"demand_weight": 0.15, "rank": None},
    "google-gemma-4-26b-a4b-it": {"demand_weight": 0.55, "rank": 22},
    "meta-llama/llama-3.1-8b-instruct": {"demand_weight": 0.45, "rank": 3},
    "meta-llama/llama-3.2-3b-instruct": {"demand_weight": 0.42, "rank": 4},
    "nvidia/nemotron-3-nano-30b-a3b": {"demand_weight": 0.3, "rank": 68},
    "openai/gpt-oss-120b": {"demand_weight": 0.5, "rank": 27},
    "openai/gpt-oss-20b": {"demand_weight": 0.6, "rank": 2},
    "qwen/qwen3-30b-a3b-instruct-2507": {"demand_weight": 0.42, "rank": 29},
    "qwen/qwen3.5-27b": {"demand_weight": 0.32, "rank": 31},
    "qwen/qwen3.5-35b-a3b": {"demand_weight": 0.3, "rank": 32},
    "qwen/qwen3.6-27b": {"demand_weight": 0.25, "rank": 34},
    "qwen/qwen3.6-35b-a3b": {"demand_weight": 0.45, "rank": 28},
    "qwen/qwen3.8-27b": {"demand_weight": 0.4, "rank": 30},
    "qwen2.5-coder-32b-instruct": {"demand_weight": 0.35, "rank": 6},
    "qwen3-32b": {"demand_weight": 0.4, "rank": 5},
    "qwen3-8b": {"demand_weight": 0.38, "rank": 18},
    "qwen3-coder-30b-a3b-instruct": {"demand_weight": 0.8, "rank": 1},
    "z-ai/glm-4.5-air": {"demand_weight": 0.25, "rank": 33},
    "zai-org/glm-5.3-flash": {"demand_weight": 0.25, "rank": None},
    "zai-org/glm-5.3-flash-uncensored": {"demand_weight": 0.15, "rank": None},
}
# #2688 router-backend Phase A/B rate rows added in v308/v309 without candidate rows.
PRE_ACTIVATION_NON_CANDIDATE_RATE_ROWS = {
    "deepseek/deepseek-v4.1-flash-uncensored",
    "moonshotai/kimi-k3.1-pro-uncensored",
    "qwen-4-35b-a3b-uncensored",
    "zai-org/glm-5.3-uncensored",
    "anthropic/claude-fable-5.2",
    "anthropic/claude-opus-5.5",
    "anthropic/claude-sonnet-5.5",
    "deepseek/deepseek-v4-pro-0813",
    "deepseek/deepseek-v4.1-flash",
    "deepseek/deepseek-v4.1-flash-1214",
    "deepseek/deepseek-v4.1-flash-uncensored-tee",
    "gemini-4-neon",
    "gpt-6.2-astra",
    "moonshotai/kimi-k3",
    "moonshotai/kimi-k3.1-pro",
    "z-ai/glm-5.2",
    "z-ai/glm-5.3",
    "deepseek/deepseek-v4.1-flash-1214-uncensored",
    "gpt-6.2-sol",
    "gpt-6.1-sol",
    "gpt-6-astra",
    "gpt-5.6-sol",
    "gemini-4-carbon",
    "gemini-4-argon",
    "anthropic/claude-sonnet-5",
    "anthropic/claude-fable-5.1",
    "x-ai/grok-4.7",
    "xiaomi/mimo-v2.6-pro",
    "moonshotai/kimi-k3.1-pro-highspeed",
    "deepseek/deepseek-v4-pro",
}


class HermeticRelease:
    """A throwaway copy of the release inputs the real `generate` can mutate.

    The activation defects this guards against only appear when `generate` is run
    for real, twice, across releases — the unit tests around the helpers were all
    green while the documented signing flow could not complete. Everything here
    is a temp directory and a runtime-generated Ed25519 key; the only stubs are
    `verify_tier2_signature` (Go-backed, orthogonal, covered by
    `scripts/test-catalog-release.sh`) and `base_release_ledger`, whose git
    baseline cannot be resolved for a path outside the repository.
    """

    KEY_ID = "test-hermetic-v1"
    # A SECOND concurrently trusted key, as a rotation bridge has. Its presence is
    # what makes "the keyring accepted this signature" and "one operator signed
    # this release" two different statements (SPEC-023 §3.7.2 / AC-CAT-1).
    ALT_KEY_ID = "test-hermetic-v2"
    SIGNED_FEEDS = (
        "autotune-candidates.json",
        "demand-rank.json",
        "rate-card.json",
        "continuous-batching-policy.json",
        "autotune-artifacts.json",
    )
    STAGED_FILES = (
        "release.json", "trusted-keys.json", "tier2-catalog.json",
        "autotune-candidates.json", "demand-rank.json", "rate-card.json",
        "continuous-batching-policy.json", "autotune-artifacts.json",
    )

    def __init__(self, root: pathlib.Path, openssl: str):
        self.root = root
        self.openssl = openssl
        self.catalog = root / "catalog"
        self.static = root / "static"
        self.key = root / "signing.pem"
        self.alt_key = root / "signing-alt.pem"
        shutil.copytree(CATALOG, self.catalog)
        # The rule-9 parity gate reads the coordinator config; a throwaway copy
        # lets a test drift it without touching the reviewed money-path file.
        shutil.copy2(COORDINATOR_YAML, root / "coordinator.yaml")
        self.static.mkdir()
        keys = {}
        for key_id, key_path in ((self.KEY_ID, self.key), (self.ALT_KEY_ID, self.alt_key)):
            subprocess.run(
                [openssl, "genpkey", "-algorithm", "ed25519", "-out", str(key_path)],
                check=True, capture_output=True,
            )
            der = subprocess.run(
                [openssl, "pkey", "-in", str(key_path), "-pubout", "-outform", "DER"],
                check=True, capture_output=True,
            ).stdout
            keys[key_id] = {
                "public_key_base64": base64.b64encode(der[-32:]).decode("ascii"),
                "status": "active",
            }
        (self.catalog / "trusted-keys.json").write_text(json.dumps({
            "schema_version": "macprovider.autotune-keys.v1",
            "keys": keys,
        }, indent=2, sort_keys=True) + "\n")
        self.rewind_to_pre_activation()
        self.baseline = (self.catalog / "release-ledger.json").read_bytes()
        self._saved: dict[str, object] = {}

    def rewind_to_pre_activation(self) -> None:
        """Start from the last release BEFORE the committed activation release.

        The harness drives the pre-activation -> activation -> post-activation
        sequence itself, so a repository that has already cut its activation
        release is rewound: the artifact-bound ledger rows are dropped, the
        published artifact feed is removed, and the stamp-derived fields are
        restored to the preceding release. The rewind must reproduce that
        release's ledger-bound feed bytes exactly, or it fails loudly."""
        ledger_path = self.catalog / "release-ledger.json"
        ledger = json.loads(ledger_path.read_text())
        bound = [
            release_id
            for release_id, row in ledger["releases"].items()
            if catalog_release.artifact_bound_row(row)
        ]
        if not bound:
            return
        # Rows the activation release did not bind were admitted after it, by
        # this or any later intake release.
        activation_id = min(
            bound, key=lambda rid: catalog_release.release_order_key(rid, ledger["releases"][rid])
        )
        activation_keys = {
            binding["model_key"] for binding in ledger["releases"][activation_id]["artifact_bindings"]
        }
        for release_id in bound:
            del ledger["releases"][release_id]
        ledger["schema_version"] = catalog_release.LEDGER_SCHEMA_V2
        ledger_path.write_bytes(catalog_release.ledger_bytes(ledger))
        release_id, row = max(
            ledger["releases"].items(),
            key=lambda item: catalog_release.release_order_key(item[0], item[1]),
        )
        generated_at = row["generated_at"]
        (self.catalog / "autotune-artifacts.json").unlink()
        # A native-MTP admission requires the artifact-bound feed set, so the
        # pre-activation state has no admission inputs either.
        for name in (
            "native-mtp-admission.json", "native-mtp-admission-tuple.json", "native-mtp-admission-release.json",
            "native-mtp-variants.json",
        ):
            (self.catalog / name).unlink(missing_ok=True)
        # The historical pre-activation release had no CB admission entries.
        # Rewind both the feed and its authoring source before regenerating it.
        for name in ("continuous-batching-policy.json", "continuous-batching-policy-source.json"):
            path = self.catalog / name
            if path.exists():
                obj = json.loads(path.read_text())
                obj["entries"] = []
                path.write_bytes(catalog_release.canonical_bytes(obj))
        # Rows admitted through the intake lane after activation did not exist
        # in the pre-activation release: drop them, with their artifact-source
        # and tier2-binding entries, and the intake decision that admitted them.
        # The committed intake decision names only the latest release's
        # admissions, so earlier intake releases' rows come from the ledger. A
        # later release that admits nothing carries no intake decision at all.
        intake_path = self.catalog / "intake-decision.json"
        admitted = set(json.loads((self.catalog / "autotune-candidates.json").read_text())["rows"]) - activation_keys
        if intake_path.exists():
            admitted |= {d["model_key"] for d in json.loads(intake_path.read_text())["decisions"]}
            intake_path.unlink()
        if admitted:
            candidates_path = self.catalog / "autotune-candidates.json"
            candidates = json.loads(candidates_path.read_text())
            for key in admitted:
                candidates["rows"].pop(key, None)
            candidates_path.write_bytes(catalog_release.canonical_bytes(candidates))
            source_path = self.catalog / "autotune-artifacts-source.json"
            source = json.loads(source_path.read_text())
            for key in admitted:
                source["models"].pop(key, None)
            source_path.write_text(json.dumps(source, indent=2, sort_keys=True) + "\n")
            binding_path = self.catalog / "tier2-identity-binding.json"
            binding = json.loads(binding_path.read_text())
            admitted_model_ids = {m["model_id"] for m in binding["models"] if m["catalog_key"] in admitted}
            binding["models"] = [m for m in binding["models"] if m["catalog_key"] not in admitted]
            binding_path.write_text(json.dumps(binding, indent=2, sort_keys=True) + "\n")
            # A promotion to recommendable also carried a demand row, a Tier-2
            # catalog entry, a rate row (rate-card source, published rate card,
            # coordinator rewards row) and the acknowledged move onto that row.
            demand_path = self.catalog / "demand-rank.json"
            demand = json.loads(demand_path.read_text())
            for key in admitted:
                demand["rows"].pop(key, None)
            demand_path.write_bytes(catalog_release.canonical_bytes(demand))
            self.strip_tier2_models(admitted_model_ids)
        self.strip_promoted_rate_rows(admitted | PRE_ACTIVATION_NON_CANDIDATE_RATE_ROWS)
        self.restore_pre_activation_rates()
        # #2548 item 4 (v300) lowered openai/gpt-oss-20b min_ram_gb 24 -> 20 and
        # appended a note; restore the 2026-09-25 pre-activation bytes.
        cand_path = self.catalog / "autotune-candidates.json"
        cand_obj = json.loads(cand_path.read_text())
        gptoss = cand_obj["rows"].get("openai/gpt-oss-20b")
        if isinstance(gptoss, dict) and gptoss.get("min_ram_gb") == 20:
            gptoss["min_ram_gb"] = 24
            suffix = " 2026-12-02 (#2548 item 4): min_ram_gb 24->20 so 24 GB Macs pass ram_gb-4 gate."
            if isinstance(gptoss.get("notes"), str) and gptoss["notes"].endswith(suffix):
                gptoss["notes"] = gptoss["notes"][:-len(suffix)]
            cand_path.write_bytes(catalog_release.canonical_bytes(cand_obj))
            art_src_path = self.catalog / "autotune-artifacts-source.json"
            art_src = json.loads(art_src_path.read_text())
            for a in art_src["models"].get("openai/gpt-oss-20b", {}).get("artifacts", {}).values():
                if isinstance(a, dict) and a.get("min_ram_gb") == 20:
                    a["min_ram_gb"] = 24
            art_src_path.write_text(json.dumps(art_src, indent=2, sort_keys=True) + "\n")
        self.bump(release_id, generated_at)

        def restamp(name: str, **fields) -> bytes:
            path = self.catalog / name
            obj = json.loads(path.read_text())
            obj.update(fields)
            path.write_bytes(catalog_release.canonical_bytes(obj))
            return path.read_bytes()

        candidate_sha = catalog_release.sha256((self.catalog / "autotune-candidates.json").read_bytes())
        rewound = {
            "autotune-candidates.json": (self.catalog / "autotune-candidates.json").read_bytes(),
            "demand-rank.json": (self.catalog / "demand-rank.json").read_bytes(),
            "rate-card.json": restamp("rate-card.json", generated_at=generated_at),
            "continuous-batching-policy.json": restamp(
                "continuous-batching-policy.json",
                release_id=release_id,
                generated_at=generated_at,
                candidate_catalog_sha256=candidate_sha,
                # Releases cut before #1947 carried this fixed expires_at; the
                # generator now writes the structural never-expires value.
                expires_at=HISTORICAL_CB_POLICY_EXPIRES_AT,
            ),
        }
        for name, body in rewound.items():
            if catalog_release.sha256(body) != row["feeds"][name]["sha256"]:
                raise AssertionError(f"pre-activation rewind does not reproduce {release_id} {name}")
        binding_path = self.catalog / "tier2-identity-binding.json"
        binding = json.loads(binding_path.read_text())
        binding.update(
            autotune_candidates_sha256=candidate_sha,
            generated_at=generated_at,
            release_id=release_id,
        )
        binding_path.write_text(json.dumps(binding, indent=2, sort_keys=True) + "\n")
        (self.catalog / "release.json").write_text(json.dumps({
            "feeds": row["feeds"],
            "generated_at": generated_at,
            "policy_version": row["policy_version"],
            "release_id": release_id,
            "schema_version": "macprovider.autotune-release.v1",
        }, indent=2, sort_keys=True) + "\n")

    def strip_tier2_models(self, model_ids: set[str]) -> None:
        """Drop Tier-2 entries added by an intake promotion. The envelope
        signature is not re-derived: `verify_tier2_signature` is stubbed here."""
        path = self.catalog / "tier2-catalog.json"
        tier2 = json.loads(path.read_text())
        tier2["models"] = [m for m in tier2["models"] if m["model_id"] not in model_ids]
        path.write_text(json.dumps(tier2, indent=2) + "\n")

    def restore_pre_activation_rates(self) -> None:
        """Put back the rates of rows repriced by a pricing release after
        activation (PRE_ACTIVATION_REPRICED_ROWS) in the rate-card source, the
        published card and the coordinator rewards rows."""
        source_path = self.catalog / "rate-card-source.json"
        source = json.loads(source_path.read_text())
        card_path = self.catalog / "rate-card.json"
        card = json.loads(card_path.read_text())
        yaml_path = self.root / "coordinator.yaml"
        yaml_text = yaml_path.read_text()
        for key, rates in PRE_ACTIVATION_REPRICED_ROWS.items():
            source["rows"][key].update(rates)
            card["rows"][key].update(rates)
            block = re.search(rf"(?m)^    {re.escape(key)}:.*\n((?:      .*\n)+)", yaml_text)
            body = block.group(1)
            for field, value in rates.items():
                credits = field.replace("_rate_per_mtok", "_credits_per_mtok")
                body = re.sub(rf"(?m)^(      {credits}: )\d+", rf"\g<1>{value}", body)
            yaml_text = yaml_text[:block.start(1)] + body + yaml_text[block.end(1):]
        source_path.write_text(json.dumps(source, indent=2, sort_keys=True) + "\n")
        card["version"] = catalog_release.rate_card_projection_hash(card)
        card_path.write_bytes(catalog_release.canonical_bytes(card))
        yaml_path.write_text(yaml_text)
        demand_path = self.catalog / "demand-rank.json"
        demand = json.loads(demand_path.read_text())
        for key, fields in PRE_ACTIVATION_REWEIGHTED_DEMAND_ROWS.items():
            if key in demand["rows"]:
                demand["rows"][key].update(fields)
        demand_path.write_bytes(catalog_release.canonical_bytes(demand))

    def strip_promoted_rate_rows(self, admitted: set[str]) -> None:
        """Drop the rate rows an admission introduced: the rows keyed by the
        admitted model itself, and those found through the acknowledged
        pricing move that let a promoted model resolve onto them."""
        source_path = self.catalog / "rate-card-source.json"
        source = json.loads(source_path.read_text())
        rows = {key for key in admitted if key in source["rows"]}
        card_path = self.catalog / "rate-card.json"
        card = json.loads(card_path.read_text())
        # A staged candidate can introduce a class-expanded rate without an
        # explicit source row. Rewind that materialized row as well.
        rows |= {catalog_release.normalize_model_key(key) for key in admitted
                 if catalog_release.normalize_model_key(key) in card["rows"]}
        acks_path = self.catalog / "acknowledged-pricing-moves.json"
        if acks_path.exists():
            acks = json.loads(acks_path.read_text())
            promoted = {key.lower() for key in admitted}
            moved = {m["to_row"] for m in acks["moves"] if m["model"].lower() in promoted}
            if moved:
                rows |= moved
                acks["moves"] = [m for m in acks["moves"] if m["to_row"] not in moved]
                acks_path.write_text(json.dumps(acks, indent=2) + "\n")
        if not rows:
            return
        for row in rows:
            source["rows"].pop(row, None)
        source_path.write_text(json.dumps(source, indent=2, sort_keys=True) + "\n")
        for row in rows:
            card["rows"].pop(row, None)
        card["version"] = catalog_release.rate_card_projection_hash(card)
        card_path.write_bytes(catalog_release.canonical_bytes(card))
        yaml_path = self.root / "coordinator.yaml"
        kept, skipping = [], False
        for line in yaml_path.read_text().splitlines(keepends=True):
            name = line.strip().split(":", 1)[0]
            if line.startswith("    ") and not line.startswith("     ") and name in rows:
                skipping = True
                continue
            if skipping and line.startswith("      "):
                continue
            skipping = False
            kept.append(line)
        yaml_path.write_text("".join(kept))

    # --- module patching -----------------------------------------------------

    PATHS = {
        "CATALOG_DIR": "catalog",
        "STATIC_DIR": "static",
        "KEYS_PATH": "catalog/trusted-keys.json",
        "MANIFEST_PATH": "catalog/release.json",
        "MANIFEST_SIGNATURE_PATH": "catalog/release.json.sig",
        "LEDGER_PATH": "catalog/release-ledger.json",
        "TIER2_BINDING_PATH": "catalog/tier2-identity-binding.json",
        "TIER2_CATALOG_PATH": "catalog/tier2-catalog.json",
        "ARTIFACT_FEED_PATH": "catalog/autotune-artifacts.json",
        "ARTIFACT_SOURCE_PATH": "catalog/autotune-artifacts-source.json",
        "CB_POLICY_FEED_PATH": "catalog/continuous-batching-policy.json",
        "CB_POLICY_SOURCE_PATH": "catalog/continuous-batching-policy-source.json",
        "NATIVE_MTP_TUPLE_INPUT_PATH": "catalog/native-mtp-admission-tuple.json",
        "NATIVE_MTP_RELEASE_INPUT_PATH": "catalog/native-mtp-admission-release.json",
        "NATIVE_MTP_VARIANTS_PATH": "catalog/native-mtp-variants.json",
        "RATE_CARD_SOURCE_PATH": "catalog/rate-card-source.json",
        "MARKET_PEG_BIND_PATH": "catalog/market-peg-bind.json",
        "INTAKE_DECISION_PATH": "catalog/intake-decision.json",
        "COORDINATOR_YAML_PATH": "coordinator.yaml",
        "SWIFT_GENERATED": "AutotuneCatalog.generated.swift",
        "GO_REJECTED_RELEASES_GENERATED": "rejected_release_ids.generated.go",
    }

    def __enter__(self):
        for name, relative in self.PATHS.items():
            self._saved[name] = getattr(catalog_release, name)
            setattr(catalog_release, name, self.root / relative)
        for name in ("verify_tier2_signature", "base_release_ledger", "keyring", "manifest"):
            self._saved[name] = getattr(catalog_release, name)
        catalog_release.verify_tier2_signature = lambda *args, **kwargs: "tier2-test-key"
        catalog_release.base_release_ledger = lambda: catalog_release.validate_release_ledger(self.baseline)
        # `keyring` and `manifest` bind KEYS_PATH / STATIC_DIR as DEFAULT
        # ARGUMENTS, evaluated at definition time, so rebinding the module
        # globals alone would still read the repository's own release inputs.
        original_keyring = self._saved["keyring"]
        catalog_release.keyring = lambda path=None: original_keyring(
            catalog_release.KEYS_PATH if path is None else path
        )
        original_manifest = self._saved["manifest"]

        def patched_manifest(*args, **kwargs):
            if len(args) < 9 and "sidecar_directory" not in kwargs:
                kwargs["sidecar_directory"] = catalog_release.STATIC_DIR
            return original_manifest(*args, **kwargs)

        catalog_release.manifest = patched_manifest
        return self

    def __exit__(self, *exc):
        for name, value in self._saved.items():
            setattr(catalog_release, name, value)
        return False

    # --- release operations --------------------------------------------------

    def measure_sizes(self) -> None:
        path = self.catalog / "autotune-artifacts-source.json"
        source = json.loads(path.read_text())
        for model in source["models"].values():
            for artifact in model["artifacts"].values():
                artifact["size_bytes"] = FIXTURE_SIZE_BYTES
        path.write_bytes(canonical(source))

    def unmeasure_one_size(self) -> None:
        path = self.catalog / "autotune-artifacts-source.json"
        source = json.loads(path.read_text())
        source["models"]["qwen3-8b"]["artifacts"]["mlx-4bit"]["size_bytes"] = None
        path.write_bytes(canonical(source))

    def bump(self, release_id: str, generated_at: str) -> None:
        for name in ("autotune-candidates.json", "demand-rank.json"):
            path = self.catalog / name
            obj = json.loads(path.read_text())
            obj["version"] = release_id
            obj["generated_at"] = generated_at
            path.write_bytes(catalog_release.canonical_bytes(obj))
        source_path = self.catalog / "rate-card-source.json"
        source = json.loads(source_path.read_text())
        source["generated_at"] = generated_at
        source_path.write_text(json.dumps(source, indent=2, sort_keys=True) + "\n")

    def sign_into(
        self,
        directory: pathlib.Path,
        name: str,
        body: bytes,
        key_id: str | None = None,
    ) -> None:
        """Sign `body` into `<name>.sig`. `key_id` selects the alternate trusted
        key, so a test can produce a sidecar that is genuinely valid under the
        keyring yet signed by a different operator key than its sibling feeds."""
        key_id = key_id or self.KEY_ID
        key_path = self.alt_key if key_id == self.ALT_KEY_ID else self.key
        message = directory / f".{name}.signing"
        message.write_bytes(body)
        signature = subprocess.run(
            [self.openssl, "pkeyutl", "-sign", "-rawin", "-inkey", str(key_path), "-in", str(message)],
            check=True, capture_output=True,
        ).stdout
        message.unlink()
        (directory / f"{name}.sig").write_bytes(json.dumps({
            "key_id": key_id,
            "alg": "ed25519",
            "signature": base64.b64encode(signature).decode("ascii"),
        }).encode())

    def sign(self) -> None:
        for name in self.SIGNED_FEEDS:
            path = self.static / name
            if path.exists():
                self.sign_into(self.static, name, path.read_bytes())

    def cut(self, **kwargs) -> None:
        """The documented flow: generate, sign, regenerate, verify."""
        catalog_release.generate(self.KEY_ID, **kwargs)
        self.sign()
        catalog_release.generate(self.KEY_ID, **kwargs)
        catalog_release.verify()

    def stage(self, destination: pathlib.Path) -> pathlib.Path:
        destination.mkdir(parents=True, exist_ok=True)
        for name in self.STAGED_FILES:
            source = self.catalog / name
            if source.exists():
                shutil.copy2(source, destination / name)
        for name in self.SIGNED_FEEDS:
            sidecar = self.static / f"{name}.sig"
            if sidecar.exists():
                shutil.copy2(sidecar, destination / f"{name}.sig")
        return destination

    def ledger(self) -> dict:
        return json.loads((self.catalog / "release-ledger.json").read_text())

    def manifest(self) -> dict:
        return json.loads((self.catalog / "release.json").read_text())


class RenewalFlowTest(unittest.TestCase):
    """The scheduled freshness renewal, driven through the real code path.

    `scripts/renew-autotune-static-feed.sh` runs monthly against a production
    signing key: the signed feed carries a 30-day client freshness horizon, so a
    renewal that cannot complete strands every provider that restarts after the
    horizon. Its restamp is `catalog-release.py restamp`, and these tests run that
    restamp → generate → sign → generate → verify sequence in both the
    CB-policy-bound five-feed state and the artifact-bound six-feed state.
    """

    NOW = "2026-10-05T09:15:00Z"

    @classmethod
    def setUpClass(cls):
        cls.openssl = catalog_release.openssl_executable()

    @contextlib.contextmanager
    def harness(self):
        with tempfile.TemporaryDirectory() as raw:
            with HermeticRelease(pathlib.Path(raw) / "repo", self.openssl) as harness:
                yield harness

    def assert_atomic_release(self, harness, release_id: str, generated_at: str) -> dict:
        candidate = json.loads((harness.catalog / "autotune-candidates.json").read_text())
        demand = json.loads((harness.catalog / "demand-rank.json").read_text())
        rate_card = json.loads((harness.catalog / "rate-card.json").read_text())
        source = json.loads((harness.catalog / "rate-card-source.json").read_text())
        self.assertEqual(candidate["version"], release_id)
        self.assertEqual(demand["version"], release_id)
        for name, obj in (
            ("candidate", candidate), ("demand", demand),
            ("rate-card", rate_card), ("rate-card-source", source),
        ):
            self.assertEqual(obj["generated_at"], generated_at, name)
        return harness.ledger()["releases"][release_id]

    def test_pre_activation_renewal_restamps_generates_and_verifies(self):
        release_id = "published-2026-10-05-inband-provenance-v1"
        with self.harness() as harness:
            catalog_release.restamp(release_id, self.NOW)
            harness.cut()
            row = self.assert_atomic_release(harness, release_id, self.NOW)
            self.assertEqual(set(row["feeds"]), catalog_release.CB_POLICY_BOUND_LEDGER_FEEDS)

    def test_post_activation_renewal_restamps_generates_and_verifies(self):
        with self.harness() as harness:
            harness.measure_sizes()
            harness.bump("published-2026-09-26-activation-v1", "2026-09-26T00:00:00Z")
            harness.cut(activate_artifact_feed=True)
            previous = harness.stage(harness.root / "previous")

            release_id = "published-2026-10-05-inband-provenance-v1"
            catalog_release.restamp(release_id, self.NOW)
            harness.cut(previous_release_dir=previous)
            row = self.assert_atomic_release(harness, release_id, self.NOW)
            self.assertEqual(set(row["feeds"]), catalog_release.ARTIFACT_BOUND_LEDGER_FEEDS)
            feed = json.loads((harness.catalog / "autotune-artifacts.json").read_text())
            self.assertEqual(feed["release_id"], release_id)
            self.assertEqual(feed["generated_at"], self.NOW)

    def test_continuity_check_covers_the_artifact_feed_by_presence_and_content(self):
        """The freshness-only deploy guard in `renew-autotune-static-feed.sh`. A
        restamp changes only release-derived fields; a change confined to the
        artifact feed's `models` — or the feed appearing or disappearing — is a
        catalog release and must not ride the scheduled renewal."""
        restamped = "published-2026-10-05-inband-provenance-v1"
        with self.harness() as harness:
            harness.measure_sizes()
            harness.bump("published-2026-09-26-activation-v1", "2026-09-26T00:00:00Z")
            harness.cut(activate_artifact_feed=True)
            live = harness.stage(harness.root / "live")
            incoming = harness.stage(harness.root / "incoming")
            self.assertEqual(catalog_release.feed_continuity_drift(incoming, live), [])

            def rewrite(name: str, **fields) -> dict:
                path = incoming / name
                obj = json.loads(path.read_text())
                obj.update(fields)
                path.write_bytes(catalog_release.canonical_bytes(obj))
                return obj

            rewrite("autotune-candidates.json", version=restamped, generated_at=self.NOW)
            rewrite("demand-rank.json", version=restamped, generated_at=self.NOW)
            rewrite("rate-card.json", generated_at=self.NOW)
            feed = rewrite(
                "autotune-artifacts.json", version=restamped, release_id=restamped,
                generated_at=self.NOW, candidate_catalog_sha256="0" * 64,
            )
            self.assertEqual(catalog_release.feed_continuity_drift(incoming, live), [])
            catalog_release.cmd_continuity_check(incoming, live)

            feed["models"]["qwen3-8b"]["rate_class"] = "class-3b"
            (incoming / "autotune-artifacts.json").write_bytes(catalog_release.canonical_bytes(feed))
            self.assertEqual(catalog_release.feed_continuity_drift(incoming, live), ["autotune-artifacts.json"])
            with self.assertRaises(catalog_release.CatalogError) as caught:
                catalog_release.cmd_continuity_check(incoming, live)
            self.assertIn("autotune-artifacts.json", str(caught.exception))
            self.assertIn("freshness-only", str(caught.exception))

            (incoming / "autotune-artifacts.json").unlink()
            self.assertEqual(catalog_release.feed_continuity_drift(incoming, live), ["autotune-artifacts.json"])
            (live / "autotune-artifacts.json").unlink()
            self.assertEqual(catalog_release.feed_continuity_drift(incoming, live), [])
            (live / "autotune-artifacts.json").write_bytes(catalog_release.canonical_bytes(feed))
            self.assertEqual(catalog_release.feed_continuity_drift(incoming, live), ["autotune-artifacts.json"])

            (live / "autotune-artifacts.json").unlink()
            rewrite("autotune-candidates.json", policy_version="autotune-policy-v999")
            self.assertEqual(catalog_release.feed_continuity_drift(incoming, live), ["autotune-candidates.json"])

    def test_continuity_check_covers_tier2_content_and_the_keyring_bytes(self):
        """#1688 B1: the renewal copies tier2-catalog.json and trusted-keys.json
        from main, so a Tier-2 model change or any keyring byte change is a
        content release and must not ride the unattended freshness renewal. A
        Tier-2 re-sign that moves only its signing envelope stays freshness."""
        with self.harness() as harness:
            harness.measure_sizes()
            live = harness.stage(harness.root / "live")
            incoming = harness.stage(harness.root / "incoming")
            self.assertEqual(catalog_release.feed_continuity_drift(incoming, live), [])
            tier2_path = incoming / "tier2-catalog.json"
            original_tier2 = tier2_path.read_bytes()
            tier2 = json.loads(original_tier2)
            self.assertTrue(tier2["models"], "fixture must carry Tier-2 models")

            resigned = dict(tier2)
            resigned.update(
                issued_at="2099-01-01T00:00:00Z", expires_at="2099-02-01T00:00:00Z",
                signature="c2lnbmF0dXJl", catalog_id="tier2-resigned", version="tier2-resigned",
            )
            tier2_path.write_text(json.dumps(resigned))
            self.assertEqual(catalog_release.feed_continuity_drift(incoming, live), [])
            catalog_release.cmd_continuity_check(incoming, live)

            changed = json.loads(original_tier2)
            first = changed["models"][0]
            first["sha256"] = ("1" if first["sha256"][0] != "1" else "2") + first["sha256"][1:]
            tier2_path.write_text(json.dumps(changed))
            self.assertEqual(catalog_release.feed_continuity_drift(incoming, live), ["tier2-catalog.json"])
            with self.assertRaises(catalog_release.CatalogError) as caught:
                catalog_release.cmd_continuity_check(incoming, live)
            self.assertIn("tier2-catalog.json", str(caught.exception))
            self.assertIn(
                "content release — use the catalog-content lane, not freshness renewal", str(caught.exception)
            )
            tier2_path.write_bytes(original_tier2)

            keys_path = incoming / "trusted-keys.json"
            # Same JSON content, different bytes: the keyring is byte-compared.
            keys_path.write_text(json.dumps(json.loads(keys_path.read_text()), sort_keys=True))
            self.assertEqual(catalog_release.feed_continuity_drift(incoming, live), ["trusted-keys.json"])
            with self.assertRaises(catalog_release.CatalogError) as caught:
                catalog_release.cmd_continuity_check(incoming, live)
            self.assertIn("trusted-keys.json", str(caught.exception))
            self.assertIn("catalog-content lane", str(caught.exception))

    def test_continuity_ignores_cb_tuple_sha256_but_flags_an_entry_change(self):
        """A CB entry's `tuple_sha256` hashes the release stamps, so every
        re-stamp changes it; it is release-derived and must not read as drift.
        Any other entry field moving is content drift."""
        with self.harness() as harness:
            harness.measure_sizes()
            live = harness.stage(harness.root / "live")
            incoming = harness.stage(harness.root / "incoming")
            name = catalog_release.CB_POLICY_FEED_NAME
            entry = {"model_key": "qwen3-8b", "max_batch": 4, "tuple_sha256": "a" * 64}
            for directory in (live, incoming):
                obj = json.loads((directory / name).read_text())
                obj["entries"] = [dict(entry)]
                (directory / name).write_bytes(catalog_release.canonical_bytes(obj))
            obj = json.loads((incoming / name).read_text())
            obj.update(release_id="restamped-v2", generated_at=self.NOW, expires_at="2027-01-01T00:00:00Z",
                       candidate_catalog_sha256="0" * 64)
            obj["entries"][0]["tuple_sha256"] = "b" * 64
            (incoming / name).write_bytes(catalog_release.canonical_bytes(obj))
            self.assertEqual(catalog_release.feed_continuity_drift(incoming, live), [])

            obj["entries"][0]["max_batch"] = 8
            (incoming / name).write_bytes(catalog_release.canonical_bytes(obj))
            self.assertEqual(catalog_release.feed_continuity_drift(incoming, live), [name])

    def test_pricing_only_check_accepts_only_credit_rate_moves_of_existing_rows(self):
        """`pricing-only-check` lets the catalog-content lane skip the canary:
        it passes only when the credit rates of existing rate-card rows are the
        sole content drift vs live."""
        name = catalog_release.RATE_CARD_FEED_NAME
        with self.harness() as harness:
            harness.measure_sizes()
            live = harness.stage(harness.root / "live")
            incoming = harness.stage(harness.root / "incoming")
            original = (incoming / name).read_bytes()

            def card(mutate) -> None:
                obj = json.loads(original)
                obj.update(version="restamped-v2", generated_at=self.NOW)
                mutate(obj)
                (incoming / name).write_bytes(catalog_release.canonical_bytes(obj))

            def refused(fragment: str) -> None:
                with self.assertRaises(catalog_release.CatalogError) as caught:
                    catalog_release.cmd_pricing_only_check(incoming, live)
                self.assertIn(fragment, str(caught.exception))

            # No content drift at all is not a pricing release.
            refused("none")

            def reprice(obj):
                row = obj["rows"]["default"]
                row["prompt_rate_per_mtok"] += 1
                row["prompt_cache_hit_rate_per_mtok"] += 1
                row["completion_rate_per_mtok"] += 1

            card(reprice)
            out = io.StringIO()
            with contextlib.redirect_stdout(out):
                catalog_release.cmd_pricing_only_check(incoming, live)
            self.assertIn("1 existing rate-card row(s)", out.getvalue())

            def add_row(obj):
                reprice(obj)
                obj["rows"]["brand-new-model"] = dict(obj["rows"]["default"])

            card(add_row)
            refused("row set changed")

            def drop_row(obj):
                reprice(obj)
                obj["rows"].pop(next(k for k in obj["rows"] if k != "default"))

            card(drop_row)
            refused("row set changed")

            def share(obj):
                reprice(obj)
                obj["rows"]["default"]["provider_share_bps"] -= 1

            card(share)
            refused("provider_share_bps")

            def multiplier(obj):
                obj["rows"]["default"]["global_multiplier_ppm"] += 1

            card(multiplier)
            refused("global_multiplier_ppm")

            def usd(obj):
                reprice(obj)
                obj["usd_per_million_credits"] = 2.0

            card(usd)
            refused("usd_per_million_credits")

            # A rate move plus drift in any other feed is a full content release.
            card(reprice)
            demand = json.loads((incoming / "demand-rank.json").read_text())
            demand["policy_version"] = "autotune-policy-v999"
            (incoming / "demand-rank.json").write_bytes(catalog_release.canonical_bytes(demand))
            refused("demand-rank.json")

    def test_restamping_the_generated_rate_card_instead_of_its_source_aborts(self):
        """The regression this replaced. `rate-card.json` is MATERIALISED from
        `rate-card-source.json`, so re-dating the generated file is reverted by the
        very next `generate` and the atomic-release check then aborts the renewal
        on a rate card whose date no longer matches the candidate catalog."""
        release_id = "published-2026-10-05-inband-provenance-v1"
        with self.harness() as harness:
            for name in ("autotune-candidates.json", "demand-rank.json"):
                path = harness.catalog / name
                obj = json.loads(path.read_text())
                obj["version"] = release_id
                obj["generated_at"] = self.NOW
                path.write_bytes(catalog_release.canonical_bytes(obj))
            rate_card_path = harness.catalog / "rate-card.json"
            rate_card = json.loads(rate_card_path.read_text())
            rate_card["generated_at"] = self.NOW
            rate_card_path.write_bytes(catalog_release.canonical_bytes(rate_card))
            with self.assertRaises(catalog_release.CatalogError) as caught:
                catalog_release.generate(harness.KEY_ID)
            self.assertIn("rate-card generated_at", str(caught.exception))

    def test_restamp_falls_back_to_the_published_rate_card_without_a_source(self):
        """A checkout that predates the §3.3.1 authoring source has no
        `rate-card-source.json`; there `rate-card.json` IS the source of truth."""
        release_id = "published-2026-10-05-inband-provenance-v1"
        with self.harness() as harness:
            (harness.catalog / "rate-card-source.json").unlink()
            catalog_release.restamp(release_id, self.NOW)
            harness.cut()
            rate_card = json.loads((harness.catalog / "rate-card.json").read_text())
            self.assertEqual(rate_card["generated_at"], self.NOW)

    def test_restamp_rejects_a_malformed_timestamp(self):
        with self.harness() as harness:
            with self.assertRaises(catalog_release.CatalogError):
                catalog_release.restamp("published-2026-10-05-v1", "2026-10-05 09:15:00")
            with self.assertRaises(catalog_release.CatalogError):
                catalog_release.restamp("published-2026-10-05-v1", "2026-10-05T09:15:00")

    def test_the_renewal_script_delegates_the_restamp_to_the_generator(self):
        """The shell script must not hand-edit the release inputs: which files are
        SOURCES and which are GENERATED is the generator's knowledge, and a
        duplicate in shell is exactly how the two drifted apart."""
        script = (ROOT / "scripts" / "renew-autotune-static-feed.sh").read_text()
        self.assertIn("catalog-release.py restamp", script)
        restamp_block = script.split("catalog-release.py restamp", 1)[1].split("\n\n", 1)[0]
        self.assertIn("--release-id", restamp_block)
        self.assertIn("--generated-at", restamp_block)
        before_generate = script.split("catalog-release.py \"${GENERATE_ARGS[@]}\"", 1)[0]
        self.assertNotIn('rc = cat_dir / "rate-card.json"', before_generate)




if __name__ == "__main__":
    unittest.main()
